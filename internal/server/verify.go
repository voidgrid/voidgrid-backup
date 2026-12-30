package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/voidgrid/voidgrid-backup/internal/catalog"
	"github.com/voidgrid/voidgrid-backup/internal/engine"
	"github.com/voidgrid/voidgrid-backup/internal/repocfg"
)

const (
	// hashBatch and readBatch are how much one request covers. What is found is
	// saved after each, and other work on the agent gets its turn.
	hashBatch = 5 << 30
	readBatch = 2 << 30
	// confirmMax is how many packs whose checksum looks wrong are downloaded to
	// make sure.
	confirmMax = 100
	// usersMax is how many bad packs the affected backups are looked up for.
	usersMax = 1000
	// reportMax is how many bad packs, and affected folders, a report names.
	reportMax = 20
	// verifyTries is how often a part is tried when the connection breaks.
	verifyTries = 3
)

// verifyRetryWait is the pause before a part of a verify is tried again. Tests
// shorten it.
var verifyRetryWait = 20 * time.Second

func repoVerifyKey(repoID string) string        { return "verify:" + repoID }
func repoVerifyPercentKey(repoID string) string { return verifyPercentKey + ":" + repoID }
func repoETagMD5Key(repoID string) string       { return "etag_md5:" + repoID }

// VerifyRepository checks every pack the repository needs by comparing
// checksums, or with readAll by downloading everything. It blocks until done
// and records the run. Backups carry on meanwhile.
func (c *Controller) VerifyRepository(ctx context.Context, repoID string, readAll bool) (catalog.VerifyRun, error) {
	return c.verifyRepository(ctx, repoID, readAll, "manual", 0)
}

func (c *Controller) verifyRepository(ctx context.Context, repoID string, readAll bool, trigger string, attempt int) (catalog.VerifyRun, error) {
	key := repoVerifyKey(repoID)
	run := catalog.VerifyRun{RepositoryID: repoID, Kind: catalog.VerifyChecksums, Status: "ok", StartedAt: time.Now(),
		Trigger: trigger, Attempt: attempt}
	if readAll {
		run.Kind = catalog.VerifyReadAll
	}
	repo, err := c.Catalog.Repository(ctx, repoID)
	if err != nil {
		return run, err
	}
	if repo.InitializedAt.IsZero() {
		return run, ErrNotInitialized
	}
	if !c.inflight.start(key) {
		return run, ErrRunning
	}
	defer c.inflight.done(key)
	if c.IsRunning(repoWipeKey(repoID)) {
		return run, ErrRunning
	}
	rctx, endRun := c.beginRun(ctx, key)
	defer endRun()

	at, err := c.verifyPlace(ctx, repo)
	run.AgentID = at.ID
	v := newVerifier(c, repo, at, key, "")
	if err == nil {
		slog.Info("verify started", "repo", repo.ID, "on", at.Name, "kind", run.Kind)
		err = v.run(rctx, readAll)
	}
	err = cancelledErr(rctx, err)
	run.FinishedAt = time.Now()
	run.Packs, run.Bytes, run.Bad, run.Unconfirmed = v.packs, v.size, len(v.bad), v.unconfirmed
	run.BytesRead, run.Sampled, run.Method = v.bytesRead, v.sampled, strings.Join(v.method, "; ")
	run.Error = v.report()
	if err != nil {
		switch {
		case rctx.Err() != nil:
			run.Ended = catalog.VerifyCancelled
		case run.Error == "":
			run.Ended = catalog.VerifyUnable
		}
		run.Error = strings.TrimSpace(runError(err) + "\n" + run.Error)
	}
	if run.Error != "" {
		run.Status = "failed"
	}
	if serr := c.Catalog.AddVerifyRun(context.WithoutCancel(ctx), run); serr != nil {
		slog.Error("record verify", "repo", repo.ID, "err", serr)
	}
	slog.Info("verify finished", "repo", repo.ID, "status", run.Status, "packs", run.Packs, "bad", run.Bad, "err", run.Error)
	// Nobody needs to hear of a scheduled verify they cancelled, or of one that
	// is about to be tried again.
	if trigger == "schedule" && (run.Ended == catalog.VerifyCancelled || run.Ended == catalog.VerifyUnable && attempt < verifyAttempts) {
		return run, nil
	}
	status := catalog.RunSuccess
	if run.Status == "failed" {
		status = catalog.RunFailed
	}
	c.notifyOnFailure(context.WithoutCancel(ctx), repo.Name, catalog.Run{Kind: "verify", Trigger: trigger, Status: status,
		Summary: v.summary(), Error: run.Error})
	return run, nil
}

// RunSnapshotCheck verifies one of the job's snapshots and nothing else in the
// repository: by checksum, or with readAll by downloading all of its data. It
// is recorded as a run of the job and shares its lock.
func (c *Controller) RunSnapshotCheck(ctx context.Context, jobID, snapshotID string, readAll bool) (catalog.Run, error) {
	snaps, err := c.Catalog.ListSnapshots(ctx, jobID)
	if err != nil {
		return catalog.Run{}, err
	}
	if !slices.ContainsFunc(snaps, func(s catalog.Snapshot) bool { return s.ID == snapshotID }) {
		return catalog.Run{}, errors.New("that snapshot is not in the job's list; refresh the list from the repository first")
	}
	if !c.inflight.start(jobID) {
		return catalog.Run{}, ErrRunning
	}
	defer c.inflight.done(jobID)
	job, repo, agent, err := c.jobContext(ctx, jobID)
	if err != nil {
		return catalog.Run{}, err
	}
	run := catalog.Run{JobID: jobID, Kind: "check", Trigger: "manual", StartedAt: time.Now()}
	if run.ID, err = c.Catalog.StartRun(ctx, jobID, run.Kind, run.Trigger, run.StartedAt); err != nil {
		return catalog.Run{}, err
	}
	slog.Info("check started", "job", jobID, "agent", agent.Name, "snapshot", snapshotID, "read_all", readAll)
	rctx, endRun := c.beginRun(ctx, jobID)
	defer endRun()
	v := newVerifier(c, repo, agent, jobID, snapshotID)
	err = cancelledErr(rctx, v.run(rctx, readAll))
	run.FinishedAt = time.Now()
	run.Bytes = v.bytesRead
	run.Status, run.Error = catalog.RunSuccess, v.report()
	if err != nil {
		run.Error = strings.TrimSpace(runError(err) + "\n" + run.Error)
	} else {
		run.Summary = "snapshot " + shortID(snapshotID) + " only: " + v.summary()
	}
	if run.Error != "" {
		run.Status = catalog.RunFailed
	}
	if ferr := c.finishRun(ctx, run); ferr != nil {
		slog.Error("record run", "job", jobID, "err", ferr)
	}
	slog.Info("check finished", "job", jobID, "status", run.Status, "summary", run.Summary, "err", run.Error)
	c.notifyOnFailure(context.WithoutCancel(ctx), job.Name, run)
	return run, nil
}

// verifyPlace is who verifies a repository: the server when it maintains it or
// no agent can, otherwise an agent that uses it.
func (c *Controller) verifyPlace(ctx context.Context, repo catalog.Repository) (catalog.Agent, error) {
	serverCan := c.ServerCanOpen(repo) == nil
	if serverCan && c.MaintainedBy(ctx, repo.ID) == MaintByServer {
		return serverAsAgent, nil
	}
	a, err := c.agentForRepo(ctx, repo.ID)
	if err != nil && serverCan {
		return serverAsAgent, nil
	}
	return a, err
}

// VerifyPercent is the share of a repository's data one verify downloads when
// its storage cannot compute checksums.
func (c *Controller) VerifyPercent(ctx context.Context, repoID string) int {
	// The second key is from when there was one figure for all repositories.
	for _, key := range []string{repoVerifyPercentKey(repoID), verifyPercentKey} {
		v, err := c.Catalog.GetSetting(ctx, key)
		if err != nil || v == "" {
			continue
		}
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= 100 {
			return n
		}
	}
	return defaultVerifyPercent
}

// SetVerifyPercent keeps the share for this repository's later verifies.
func (c *Controller) SetVerifyPercent(ctx context.Context, repoID, percent string) error {
	n, err := strconv.Atoi(strings.TrimSpace(percent))
	if err != nil || n < 0 || n > 100 {
		return errors.New("the share of the data to verify must be a whole number from 0 to 100")
	}
	return c.Catalog.SetSetting(ctx, repoVerifyPercentKey(repoID), strconv.Itoa(n))
}

// verifier is one verify of a repository or of one snapshot.
type verifier struct {
	c          *Controller
	repo       catalog.Repository
	ops        packOps
	key        string // what its progress is kept under
	snapshotID string

	recs     map[string]catalog.PackRecord // as they were when it began
	suspects []engine.PackInfo             // checksums that do not fit, to be read
	gone     []string                      // listed, but not there when asked for

	added              map[string]bool // packs that got their first record
	addedBytes         int64
	packs, unconfirmed int
	size, bytesRead    int64
	sampled            bool
	method             []string
	bad                map[string]string // pack -> what is wrong
	problems           []string          // what is wrong beside packs
	affected           []string          // the backups that use the bad packs
}

func newVerifier(c *Controller, repo catalog.Repository, at catalog.Agent, key, snapshotID string) *verifier {
	return &verifier{c: c, repo: repo, ops: packOps{c: c, at: at, repo: repo}, key: key, snapshotID: snapshotID, bad: map[string]string{}, added: map[string]bool{}}
}

func (v *verifier) run(ctx context.Context, readAll bool) error {
	defer v.c.setStage(v.key, "")
	defer v.c.progress.clear(v.key)
	if v.ops.at.ID != ServerHost {
		if err := v.c.requireFeature(ctx, v.ops.at, verifyFeature, "verify by checksum"); err != nil {
			return err
		}
	}
	release, err := v.c.storageSlot(ctx, v.repo)
	if err != nil {
		return err
	}
	defer release()

	v.c.setStage(v.key, "verifying: listing packs")
	v.c.collectPackRecords(ctx, v.repo.ID, v.ops.at)
	if v.recs, err = v.c.Catalog.PackRecords(ctx, v.repo.ID); err != nil {
		return err
	}
	packs, problems, err := v.ops.list(ctx, v.snapshotID)
	if err != nil {
		return err
	}
	v.problems = problems
	defer v.noteClasses(packs)
	check := v.compareListing(packs)
	defer func() { v.c.packsNowRecorded(ctx, v.repo.ID, v.addedBytes) }()

	switch {
	case readAll:
		v.c.setStage(v.key, "verifying: reading all data")
		if err := v.read(ctx, check); err != nil {
			return err
		}
		v.method = append(v.method, "downloaded and decrypted all data, "+HumanBytes(v.bytesRead))
		if v.snapshotID == "" {
			v.c.progress.clear(v.key)
			v.c.setStage(v.key, "verifying: folder listings and a test restore")
			restored, problems, err := v.ops.folders(ctx)
			if err != nil {
				return err
			}
			v.problems = append(v.problems, problems...)
			if restored != "" {
				v.method = append(v.method, "test restored "+restored)
			}
		}
	case v.repo.Config.Kind == repocfg.KindS3:
		if err := v.compareETags(ctx, check); err != nil {
			return err
		}
	default:
		if err := v.compareSums(ctx, check); err != nil {
			return err
		}
	}
	if err := v.confirmSuspects(ctx); err != nil {
		return err
	}
	v.c.progress.clear(v.key)
	if err := v.checkGone(ctx); err != nil {
		return err
	}
	if err := v.tidyRecords(ctx, packs); err != nil {
		return err
	}
	if v.snapshotID == "" {
		v.c.storedAfterVerify(ctx, v.repo.ID, packs)
		v.addedBytes = 0
	}
	v.findAffected(ctx)
	return nil
}

// compareListing finds the needed packs that are missing or have the wrong
// size, and returns the others.
func (v *verifier) compareListing(packs []engine.PackInfo) []engine.PackInfo {
	var check []engine.PackInfo
	for _, p := range packs {
		if !p.Needed {
			continue
		}
		v.packs++
		v.size += p.Size
		rec, known := v.recs[p.ID]
		switch {
		case !p.Stored:
			v.bad[p.ID] = "missing from the storage"
		case known && p.Size != rec.Size:
			v.bad[p.ID] = fmt.Sprintf("wrong size: %d bytes, should be %d", p.Size, rec.Size)
		case p.Size < p.MinSize:
			v.bad[p.ID] = fmt.Sprintf("cut short: %d bytes, needs at least %d", p.Size, p.MinSize)
		default:
			check = append(check, p)
		}
	}
	slices.SortFunc(check, func(a, b engine.PackInfo) int { return cmp.Compare(a.ID, b.ID) })
	return check
}

// compareSums has the storage compute checksums, and downloads a share of the
// packs when it cannot.
func (v *verifier) compareSums(ctx context.Context, packs []engine.PackInfo) error {
	v.c.setStage(v.key, "verifying: checksums")
	packs = v.setAsideProblems(packs)
	unsupported := ""
	left, err := v.inBatches(ctx, packs, hashBatch, func(ctx context.Context, batch []engine.PackInfo) (bool, error) {
		sums, why, err := v.ops.hash(ctx, packIDs(batch))
		if err != nil || why != "" {
			unsupported = why
			return false, err
		}
		return true, v.save(ctx, batch, sums, false)
	})
	if err != nil {
		return err
	}
	if len(left) < len(packs) || unsupported == "" {
		by := "the storage server computed the checksums"
		if v.repo.Config.Kind == repocfg.KindFilesystem {
			by = "the files were read where they are stored"
		}
		v.method = append(v.method, by)
	}
	if unsupported != "" {
		return v.sample(ctx, left, unsupported)
	}
	return nil
}

// sample downloads a share of the packs: first those never confirmed, then
// those read longest ago, so that repeated verifies get through them all.
func (v *verifier) sample(ctx context.Context, packs []engine.PackInfo, why string) error {
	v.sampled = true
	v.c.setStage(v.key, "verifying: reading a share of the data")
	packs = slices.Clone(packs)
	slices.SortStableFunc(packs, func(a, b engine.PackInfo) int {
		ra, rb := v.recs[a.ID], v.recs[b.ID]
		if ra.Confirmed() != rb.Confirmed() {
			if rb.Confirmed() {
				return -1
			}
			return 1
		}
		return ra.ReadAt.Compare(rb.ReadAt)
	})
	var total, chosen int64
	for _, p := range packs {
		total += p.Size
	}
	n, share := 0, int64(v.c.VerifyPercent(ctx, v.repo.ID))
	for n < len(packs) && chosen*100 < total*share {
		chosen += packs[n].Size
		n++
	}
	if err := v.read(ctx, packs[:n]); err != nil {
		return err
	}
	v.method = append(v.method, fmt.Sprintf("downloaded %d of %d packs (%s), because %s; the others were only checked for presence and size",
		n, len(packs), HumanBytes(chosen), why))
	return nil
}

// compareETags compares what an S3 provider lists for each pack with the MD5
// recorded at upload. For providers whose ETags are something else, and for
// packs without a record, it compares with the ETag seen first.
func (v *verifier) compareETags(ctx context.Context, packs []engine.PackInfo) error {
	packs = v.setAsideProblems(packs)
	isMD5, _ := v.c.Catalog.GetSetting(ctx, repoETagMD5Key(v.repo.ID))
	var good, other, differ []engine.PackInfo
	for _, p := range packs {
		md, err := hex.DecodeString(p.ETag)
		switch rec := v.recs[p.ID]; {
		case err != nil || len(md) != 16 || len(rec.MD5) != 16:
			other = append(other, p)
		case bytes.Equal(md, rec.MD5):
			good = append(good, p)
		case rec.ETag == p.ETag:
			other = append(other, p) // read since it was first seen to differ
		default:
			differ = append(differ, p)
		}
	}
	if len(good) > 0 && isMD5 == "" {
		isMD5 = "1"
		if err := v.c.Catalog.SetSetting(ctx, repoETagMD5Key(v.repo.ID), isMD5); err != nil {
			return err
		}
	}
	switch {
	case isMD5 != "":
		v.suspects = append(v.suspects, differ...)
		v.method = append(v.method, "compared the provider's checksums with those from the upload")
		if len(other) > 0 {
			v.method = append(v.method, fmt.Sprintf("%d packs without one from the upload were compared with what the provider reported first", len(other)))
		}
	default:
		if len(differ) > 0 {
			v.method = append(v.method, "this provider's checksums (ETags) are not MD5, so they cannot be compared with those from the upload")
		}
		other = append(other, differ...)
		v.method = append(v.method, "compared the provider's ETags with those it reported first")
	}
	v.method = append(v.method, "nothing was downloaded, so damage the provider has not noticed would not show")
	for _, p := range other {
		if rec := v.recs[p.ID]; rec.ETag != "" && rec.ETag != p.ETag {
			v.suspects = append(v.suspects, p)
		} else {
			good = append(good, p)
		}
	}
	checks := make([]catalog.PackCheck, 0, len(good))
	for _, p := range good {
		checks = append(checks, catalog.PackCheck{ID: p.ID, Size: p.Size, ETag: p.ETag})
	}
	return v.keepChecks(ctx, checks)
}

// keepChecks saves what was found out about packs.
func (v *verifier) keepChecks(ctx context.Context, checks []catalog.PackCheck) error {
	if err := v.c.Catalog.SavePackChecks(ctx, v.repo.ID, checks, time.Now()); err != nil {
		return err
	}
	for _, p := range checks {
		if _, known := v.recs[p.ID]; !known && !v.added[p.ID] {
			v.added[p.ID] = true
			v.addedBytes += p.Size
		}
	}
	return nil
}

// setAsideProblems moves the packs an earlier verify found damaged inside to
// the suspects: only reading them again says whether that is over.
func (v *verifier) setAsideProblems(packs []engine.PackInfo) (rest []engine.PackInfo) {
	for _, p := range packs {
		if v.recs[p.ID].Problem != "" {
			v.suspects = append(v.suspects, p)
		} else {
			rest = append(rest, p)
		}
	}
	return rest
}

// read downloads packs in full.
func (v *verifier) read(ctx context.Context, packs []engine.PackInfo) error {
	_, err := v.inBatches(ctx, packs, readBatch, func(ctx context.Context, batch []engine.PackInfo) (bool, error) {
		sums, err := v.ops.read(ctx, packIDs(batch))
		if err != nil {
			return false, err
		}
		return true, v.save(ctx, batch, sums, true)
	})
	return err
}

// inBatches calls f with parts of packs of about size bytes until it answers
// false, and returns those not dealt with. A part that fails is tried again.
func (v *verifier) inBatches(ctx context.Context, packs []engine.PackInfo, size int64, f func(context.Context, []engine.PackInfo) (bool, error)) ([]engine.PackInfo, error) {
	var total, done int64
	for _, p := range packs {
		total += p.Size
	}
	for len(packs) > 0 {
		n, part := 0, int64(0)
		for n < len(packs) && part < size {
			part += packs[n].Size
			n++
		}
		now := RunProgress{Path: "verify", HashedBytes: done, EstimatedBytes: total, At: time.Now()}
		if last, ok := v.c.progress.get(v.key); ok {
			now.Rate = rate(last, now)
		}
		v.c.progress.set(v.key, now)
		var more bool
		var err error
		for try := 1; ; try++ {
			if more, err = f(ctx, packs[:n]); err == nil || try == verifyTries || ctx.Err() != nil {
				break
			}
			slog.Warn("part of a verify failed, trying again", "repo", v.repo.ID, "err", err)
			select {
			case <-ctx.Done():
			case <-time.After(verifyRetryWait):
			}
		}
		if err != nil || !more {
			return packs, err
		}
		packs, done = packs[n:], done+part
	}
	return nil, nil
}

// save compares the checksums of packs with their records and saves those that
// fit. The others are bad when they were read, and suspects when not.
func (v *verifier) save(ctx context.Context, packs []engine.PackInfo, sums []engine.PackSum, read bool) error {
	byID := map[string]engine.PackSum{}
	for _, s := range sums {
		byID[s.ID] = s
	}
	var checks []catalog.PackCheck
	for _, p := range packs {
		s, answered := byID[p.ID]
		if s.Missing || !answered {
			v.gone = append(v.gone, p.ID)
			continue
		}
		problem := v.judge(s)
		check := catalog.PackCheck{ID: p.ID, Size: p.Size, SHA256: s.SHA256, MD5: s.MD5, ETag: p.ETag, Read: read}
		if read {
			v.bytesRead += s.Size
		}
		switch {
		case problem != "" && !read:
			v.suspects = append(v.suspects, p)
			continue
		case problem != "":
			v.bad[p.ID] = problem
			check.Read, check.ETag, check.Problem = false, "", problem
		}
		checks = append(checks, check)
	}
	return v.keepChecks(ctx, checks)
}

// judge says what is wrong with a pack, "" for nothing.
func (v *verifier) judge(s engine.PackSum) string {
	if s.Problem != "" {
		return s.Problem
	}
	rec, ok := v.recs[s.ID]
	if !ok || len(rec.SHA256) == 0 || bytes.Equal(rec.SHA256, s.SHA256) {
		return ""
	}
	if !rec.Confirmed() && rec.Problem != "" {
		return "" // the record is of the damaged pack
	}
	since := "at upload"
	if rec.Origin != catalog.PackUploaded {
		since = "on " + rec.RecordedAt.Local().Format("2006-01-02")
	}
	return "it changed: its checksum is not the one recorded " + since + ", though the data in it can still be read"
}

// confirmSuspects downloads packs whose checksum did not fit, since a server's
// checksum may be wrong while the pack is fine.
func (v *verifier) confirmSuspects(ctx context.Context) error {
	if len(v.suspects) == 0 {
		return nil
	}
	v.c.setStage(v.key, "verifying: reading packs that look damaged")
	// Those known to be damaged come first.
	slices.SortStableFunc(v.suspects, func(a, b engine.PackInfo) int {
		return -cmp.Compare(boolInt(v.recs[a.ID].Problem != ""), boolInt(v.recs[b.ID].Problem != ""))
	})
	n := min(confirmMax, len(v.suspects))
	before := len(v.bad) + len(v.gone)
	if err := v.read(ctx, v.suspects[:n]); err != nil {
		return err
	}
	rest := v.suspects[n:]
	if len(rest) == 0 {
		return nil
	}
	if len(v.bad)+len(v.gone) > before {
		for _, p := range rest {
			v.bad[p.ID] = "its checksum is not the one recorded (not downloaded to make sure: too many packs)"
		}
		return nil
	}
	v.method = append(v.method, fmt.Sprintf("the storage's checksums differ from the records, but %d such packs were downloaded and are all fine; %d more were only checked for presence and size", n, len(rest)))
	return nil
}

// checkGone looks again for packs that were listed but not found later:
// maintenance deletes packs whose data it moved.
func (v *verifier) checkGone(ctx context.Context) error {
	if len(v.gone) == 0 {
		return nil
	}
	packs, _, err := v.ops.list(ctx, v.snapshotID)
	if err != nil {
		return err
	}
	for _, p := range packs {
		if p.Needed && slices.Contains(v.gone, p.ID) {
			if p.Stored {
				v.bad[p.ID] = "the storage lists it but cannot find it"
			} else {
				v.bad[p.ID] = "missing from the storage"
			}
		}
	}
	return nil
}

// tidyRecords counts the packs that are not confirmed yet and, after looking at
// the whole repository, forgets those that neither exist nor are needed.
func (v *verifier) tidyRecords(ctx context.Context, packs []engine.PackInfo) error {
	now, err := v.c.Catalog.PackRecords(ctx, v.repo.ID)
	if err != nil {
		return err
	}
	seen := make(map[string]bool, len(packs))
	for _, p := range packs {
		seen[p.ID] = true
		if _, bad := v.bad[p.ID]; p.Needed && !bad && !now[p.ID].Confirmed() {
			v.unconfirmed++
		}
	}
	if v.snapshotID != "" {
		return nil
	}
	var old []string
	for id := range v.recs {
		if !seen[id] {
			old = append(old, id)
		}
	}
	return v.c.Catalog.DeletePackRecords(ctx, v.repo.ID, old)
}

// findAffected names the backups that use the bad packs.
func (v *verifier) findAffected(ctx context.Context) {
	if len(v.bad) == 0 {
		return
	}
	v.c.setStage(v.key, "verifying: finding the affected backups")
	ids := v.badIDs()
	users, err := v.ops.users(ctx, ids[:min(usersMax, len(ids))])
	if err != nil {
		v.affected = []string{"could not be found out: " + err.Error()}
		return
	}
	type source struct{ host, path string }
	bySource := map[source][]engine.PackUser{}
	var order []source
	for _, u := range users {
		s := source{u.Host, u.Path}
		if bySource[s] == nil {
			order = append(order, s)
		}
		bySource[s] = append(bySource[s], u)
	}
	slices.SortFunc(order, func(a, b source) int {
		return cmp.Or(cmp.Compare(a.host, b.host), cmp.Compare(a.path, b.path))
	})
	for _, s := range order {
		us := bySource[s]
		slices.SortFunc(us, func(a, b engine.PackUser) int { return a.Start.Compare(b.Start) })
		host := s.host
		if a, err := v.c.Catalog.Agent(ctx, host); err == nil {
			host = a.Name
		}
		first, last := us[0], us[len(us)-1]
		line := fmt.Sprintf("%s %s: the backup of %s", host, s.path, first.Start.Local().Format("2006-01-02 15:04"))
		if len(us) > 1 {
			line = fmt.Sprintf("%s %s: %d backups, %s to %s", host, s.path, len(us),
				first.Start.Local().Format("2006-01-02 15:04"), last.Start.Local().Format("2006-01-02 15:04"))
		}
		v.affected = append(v.affected, line+", for example "+last.Example)
	}
	if len(users) == 0 {
		v.affected = []string{"none: the data in these packs is not used by any backup"}
	}
}

func (v *verifier) badIDs() []string {
	ids := make([]string, 0, len(v.bad))
	for id := range v.bad {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// report lists everything that is wrong, "" for nothing.
func (v *verifier) report() string {
	var lines []string
	ids := v.badIDs()
	for _, id := range ids[:min(reportMax, len(ids))] {
		what := v.bad[id]
		if !strings.HasPrefix(what, "pack "+id) {
			what = "pack " + id + ": " + what
		}
		lines = append(lines, what)
	}
	if n := len(ids) - reportMax; n > 0 {
		lines = append(lines, fmt.Sprintf("... and %d more packs", n))
	}
	lines = append(lines, v.problems...)
	if len(v.affected) > 0 {
		lines = append(lines, "Affected backups:")
		lines = append(lines, v.affected[:min(reportMax, len(v.affected))]...)
		if n := len(v.affected) - reportMax; n > 0 {
			lines = append(lines, fmt.Sprintf("... and %d more", n))
		}
	}
	return strings.Join(lines, "\n")
}

func (v *verifier) summary() string {
	s := fmt.Sprintf("%d of %d packs OK", v.packs-len(v.bad), v.packs)
	if v.unconfirmed > 0 {
		s += fmt.Sprintf(", %d not yet confirmed", v.unconfirmed)
	}
	if len(v.method) > 0 {
		s += "; " + strings.Join(v.method, "; ")
	}
	return s
}

func packIDs(packs []engine.PackInfo) []string {
	ids := make([]string, 0, len(packs))
	for _, p := range packs {
		ids = append(ids, p.ID)
	}
	return ids
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
