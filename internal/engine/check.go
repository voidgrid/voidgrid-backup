package engine

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/snapshotfs"

	"github.com/voidgrid/voidgrid-backup/internal/tidy"
)

// CheckOptions controls a repository check.
type CheckOptions struct {
	// SnapshotID checks that snapshot alone; "" checks every snapshot.
	SnapshotID string
	// VerifyPercent of the packs holding file contents is downloaded whole,
	// and everything the snapshots use from them decrypted and hashed (0-100).
	// All snapshot metadata and directory listings are always checked, as is
	// the existence of every pack.
	VerifyPercent float64
	// TestRestoreMaxBytes caps the test restore: the newest snapshot of this
	// host's smallest source at or under the cap is restored to a scratch
	// directory and compared with its recorded counts. 0 skips it.
	TestRestoreMaxBytes int64
}

type CheckResult struct {
	Snapshots        int
	ObjectsChecked   int64
	FilesRead        int64 // files whose every piece was in a pack that was read
	PacksRead        int
	PacksTotal       int // packs of file contents the snapshots use
	BytesRead        int64
	Errors           []string // first verify errors
	TestRestore      string   // what was test-restored, "" if skipped
	TestRestoreError string
}

// OK reports whether the check found nothing wrong.
func (r CheckResult) OK() bool { return len(r.Errors) == 0 && r.TestRestoreError == "" }

// Check verifies the repository and, optionally, does a test restore.
func (e *Engine) Check(ctx context.Context, r Repo, opt CheckOptions) (CheckResult, error) {
	var res CheckResult
	prog := &checkProgress{start: time.Now()}
	defer e.track(ctx, prog.report)()
	rep, closeRep, err := e.openFresh(ctx, r)
	if err != nil {
		return res, err
	}
	defer closeRep()

	var ids []manifest.ID
	if opt.SnapshotID != "" {
		// Loaded on its own first: a missing snapshot must fail the check, not
		// leave nothing to verify.
		if _, err := snapshot.LoadSnapshot(ctx, rep, manifest.ID(opt.SnapshotID)); err != nil {
			return res, fmt.Errorf("load snapshot %s: %w", opt.SnapshotID, err)
		}
		ids = []manifest.ID{manifest.ID(opt.SnapshotID)}
	} else if ids, err = snapshot.ListSnapshotManifests(ctx, rep, nil, nil); err != nil {
		return res, err
	}
	mans, err := snapshot.LoadSnapshots(ctx, rep, ids)
	if err != nil {
		return res, err
	}
	res.Snapshots = len(mans)

	c := &packCheck{rep: rep, percent: opt.VerifyPercent, prog: prog, packs: map[blob.ID]*packPlan{}}
	if c.percent < 100 {
		// Packs that are not read are at least known to exist. Reading them all
		// proves that by itself, without the listing.
		if c.blobs, err = blob.ReadBlobMap(ctx, rep.BlobReader()); err != nil {
			return res, fmt.Errorf("read blob list: %w", err)
		}
	}
	if err := walkSnapshots(ctx, rep, mans, c.visit, &res); err != nil {
		return res, err
	}
	var problems []string
	res.PacksTotal = len(c.packs)
	res.PacksRead, res.BytesRead, problems = c.readPacks(ctx)
	res.Errors = append(res.Errors, problems...)
	res.ObjectsChecked, res.FilesRead = c.objects.Load(), c.files.Load()
	if err := ctx.Err(); err != nil {
		return res, err // cut short: neither good nor bad news
	}
	if len(res.Errors) > 10 {
		res.Errors = append(res.Errors[:10], fmt.Sprintf("... and %d more", len(res.Errors)-10))
	}

	if opt.TestRestoreMaxBytes > 0 {
		res.TestRestore, res.TestRestoreError = e.testRestore(ctx, rep, mans, opt.TestRestoreMaxBytes)
	}
	return res, nil
}

// walkSnapshots reads every folder listing of mans, handing each object to visit.
func walkSnapshots(ctx context.Context, rep repo.Repository, mans []*snapshot.Manifest, visit snapshotfs.EntryCallback, res *CheckResult) error {
	tw, err := snapshotfs.NewTreeWalker(ctx, snapshotfs.TreeWalkerOptions{
		EntryCallback: visit, Parallelism: verifyParallelism, MaxErrors: maxVerifyErrors})
	if err != nil {
		return err
	}
	defer tw.Close(ctx)
	for _, m := range mans {
		if m.RootEntry == nil {
			continue
		}
		root, err := snapshotfs.SnapshotRoot(rep, m)
		if err != nil {
			res.Errors = append(res.Errors, err.Error())
			continue
		}
		name := fmt.Sprintf("%v@%v", m.Source, m.StartTime.ToTime().Format(time.RFC3339))
		if err := tw.Process(ctx, root, name); err != nil {
			// Errors found while walking are already counted by the walker;
			// only a refusal before the walk starts (an entry with no object
			// ID) is news.
			if _, n := tw.GetErrors(); n == 0 {
				tw.ReportError(ctx, name, err)
			}
		}
	}
	errs, _ := tw.GetErrors()
	for _, err := range errs {
		res.Errors = append(res.Errors, err.Error())
	}
	return nil
}

// testRestore restores the newest snapshot of this host's smallest source
// under maxBytes and checks the file count and total size match what the
// snapshot recorded. The scratch copy is always removed.
func (e *Engine) testRestore(ctx context.Context, rep repo.Repository, mans []*snapshot.Manifest, maxBytes int64) (what, problem string) {
	newest := map[snapshot.SourceInfo]*snapshot.Manifest{}
	for _, m := range mans {
		if m.Source.Host != e.hostname || m.RootEntry == nil || m.IncompleteReason != "" {
			continue
		}
		if cur := newest[m.Source]; cur == nil || m.StartTime.After(cur.StartTime) {
			newest[m.Source] = m
		}
	}
	var pick *snapshot.Manifest
	var pickSize int64
	for _, m := range newest {
		if _, size := recordedTotals(m); size > maxBytes {
			continue
		}
		if _, size := recordedTotals(m); pick == nil || size < pickSize {
			pick, pickSize = m, size
		}
	}
	if pick == nil {
		return "", ""
	}
	wantFiles, wantBytes := recordedTotals(pick)
	what = fmt.Sprintf("%s snapshot %s (%d files, %d bytes)", pick.Source.Path, shortManifest(pick), wantFiles, wantBytes)

	scratch := filepath.Join(e.dir, "test-restore-"+strconv.FormatInt(time.Now().UnixNano(), 36))
	defer tidy.RemoveAll(scratch)
	root, err := snapshotfs.SnapshotRoot(rep, pick)
	if err != nil {
		return what, err.Error()
	}
	if _, err := e.restoreTo(ctx, rep, root, scratch, false); err != nil {
		return what, "restore failed: " + err.Error()
	}
	files, bytes, err := countFiles(scratch)
	if err != nil {
		return what, err.Error()
	}
	if files != wantFiles || bytes != wantBytes {
		return what, fmt.Sprintf("restored %d files / %d bytes, snapshot recorded %d / %d",
			files, bytes, wantFiles, wantBytes)
	}
	return what, ""
}

// recordedTotals is the file count and size of everything in the snapshot.
// The manifest's Stats.TotalFileCount counts only the files this run did not
// take from the previous snapshot, so it is 0 for a backup where nothing
// changed; the root directory's summary counts the whole tree.
func recordedTotals(m *snapshot.Manifest) (files, bytes int64) {
	if m.RootEntry != nil && m.RootEntry.DirSummary != nil {
		return m.RootEntry.DirSummary.TotalFileCount, m.RootEntry.DirSummary.TotalFileSize
	}
	return int64(m.Stats.TotalFileCount), m.Stats.TotalFileSize
}

func countFiles(dir string) (files, bytes int64, err error) {
	err = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			fi, err := d.Info()
			if err != nil {
				return err
			}
			files++
			bytes += fi.Size()
		}
		return nil
	})
	return files, bytes, err
}

func shortManifest(m *snapshot.Manifest) string {
	id := string(m.ID)
	if len(id) > 8 {
		id = id[:8]
	}
	return id
}

// Recovery configures the engine for the standalone restore tool: the
// repository is opened read-only.
func (e *Engine) Recovery() { e.readOnly = true }

// HostSnapshot is a snapshot with the host it came from.
type HostSnapshot struct {
	Snapshot
	Host string
}

// ListAllSnapshots lists every snapshot in the repository, newest first.
func (e *Engine) ListAllSnapshots(ctx context.Context, r Repo) ([]HostSnapshot, error) {
	rep, err := e.open(ctx, r)
	if err != nil {
		return nil, err
	}
	defer tidy.CloseCtx(ctx, "repository", rep)
	ids, err := snapshot.ListSnapshotManifests(ctx, rep, nil, nil)
	if err != nil {
		return nil, err
	}
	mans, err := snapshot.LoadSnapshots(ctx, rep, ids)
	if err != nil {
		return nil, err
	}
	out := make([]HostSnapshot, 0, len(mans))
	for _, m := range mans {
		out = append(out, HostSnapshot{Host: m.Source.Host, Snapshot: Snapshot{
			ID: string(m.ID), Path: m.Source.Path,
			Start: m.StartTime.ToTime().Unix(), End: m.EndTime.ToTime().Unix(),
			Bytes: m.Stats.TotalFileSize, Files: int(m.Stats.TotalFileCount),
			Errors: int(m.Stats.ErrorCount), Incomplete: m.IncompleteReason,
		}})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start > out[j].Start })
	return out, nil
}
