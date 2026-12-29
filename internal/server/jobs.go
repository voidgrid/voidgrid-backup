package server

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/voidgrid/voidgrid-backup/internal/catalog"
	"github.com/voidgrid/voidgrid-backup/internal/engine"
	"github.com/voidgrid/voidgrid-backup/internal/guard"
	"github.com/voidgrid/voidgrid-backup/internal/notify"
	"github.com/voidgrid/voidgrid-backup/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-backup/internal/repocfg"
	"github.com/voidgrid/voidgrid-backup/internal/safeint"
	"github.com/voidgrid/voidgrid-backup/internal/tidy"
)

// Operation limits. Backups and restores are detached from the HTTP request
// that started them.
const (
	initTimeout   = 2 * time.Minute
	browseTimeout = 2 * time.Minute
	runTimeout    = 24 * time.Hour
)

// Check defaults. A full byte-for-byte verify of a large repository is
// expensive to run on demand, so this checks all snapshot metadata and blob
// existence (always done) plus a spot check of file contents (the operator's
// percentage), and test
// restores small sources in full.
const (
	defaultVerifyPercent     = 5
	verifyPercentKey         = "verify_percent"
	checkTestRestoreMaxBytes = 500 << 20 // 500 MiB
)

var (
	ErrRunning        = errors.New("this job is already running")
	ErrNotInitialized = errors.New("repository has not been initialized")
)

// running tracks jobs with a backup or restore in flight.
type running struct {
	mu   sync.Mutex
	jobs map[string]bool
}

func (r *running) start(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.jobs == nil {
		r.jobs = map[string]bool{}
	}
	if r.jobs[id] {
		return false
	}
	r.jobs[id] = true
	return true
}

func (r *running) done(id string) {
	r.mu.Lock()
	delete(r.jobs, id)
	r.mu.Unlock()
}

func (r *running) is(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.jobs[id]
}

// IsRunning reports whether a backup or restore of the job is in flight.
func (c *Controller) IsRunning(jobID string) bool { return c.inflight.is(jobID) }

// AddRepository records a repository and has agentID create it (or connect
// to an existing one). With no password a random one is generated and
// returned: it is the only key to the data and must be recorded.
func (c *Controller) AddRepository(ctx context.Context, name string, cfg repocfg.Config, password, agentID string) (catalog.Repository, string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return catalog.Repository{}, "", errors.New("name is required")
	}
	cfg = cfg.WithDefaultSizes()
	if err := cfg.Validate(); err != nil {
		return catalog.Repository{}, "", err
	}
	if err := cfg.ValidateNewSizes(); err != nil {
		return catalog.Repository{}, "", err
	}
	if err := c.checkLocationFree(ctx, cfg, ""); err != nil {
		return catalog.Repository{}, "", err
	}
	if _, err := c.Catalog.RepositoryByName(ctx, name); err == nil {
		return catalog.Repository{}, "", errors.New("a repository with that name already exists")
	} else if !errors.Is(err, catalog.ErrNotFound) {
		return catalog.Repository{}, "", err
	}
	fromServer := agentID == ServerHost
	var agent catalog.Agent
	var err error
	if fromServer {
		if c.Engine == nil {
			return catalog.Repository{}, "", errors.New("this server has no repository engine")
		}
	} else if agent, err = c.Catalog.Agent(ctx, agentID); err != nil {
		return catalog.Repository{}, "", fmt.Errorf("agent: %w", err)
	} else if !cfg.DefaultSizes() {
		// An older agent would ignore the sizes and create it with the defaults.
		if err := c.requireFeature(ctx, agent, repoSizesFeature, "create a repository with these chunk and pack sizes"); err != nil {
			return catalog.Repository{}, "", err
		}
	}
	generated := ""
	if password == "" {
		if password, err = newPassword(); err != nil {
			return catalog.Repository{}, "", err
		}
		generated = password
	}
	id, err := newAgentID()
	if err != nil {
		return catalog.Repository{}, "", err
	}
	r := catalog.Repository{ID: id, Name: name, Config: cfg, Password: password, CreatedAt: time.Now()}
	if fromServer {
		return c.initFromServer(ctx, r, generated)
	}
	if err := c.Catalog.AddRepository(ctx, r); err != nil {
		return catalog.Repository{}, "", err
	}

	resp, err := withAgent(c, agent, initTimeout, func(ctx context.Context, cl agentpb.AgentClient) (*agentpb.InitRepositoryResponse, error) {
		return cl.InitRepository(ctx, &agentpb.InitRepositoryRequest{Repository: toProtoRepo(r, agent.ID)})
	})
	if err != nil {
		if derr := c.Catalog.DeleteRepository(ctx, id); derr != nil {
			slog.Warn("remove failed repository record", "repo", id, "err", derr)
		}
		err = fmt.Errorf("initialize on %s: %w", agent.Name, err)
		if maybeCreated(err) {
			// The agent may have created it before the failure: a generated
			// password goes back with the error, since nothing else has it.
			return catalog.Repository{}, generated, err
		}
		return catalog.Repository{}, "", err
	}
	if resp.GetKnownHosts() != "" && r.Config.SFTP != nil {
		r.Config.SFTP.KnownHosts = resp.GetKnownHosts()
	}
	// The repository's own sizes, which differ from the chosen ones when it
	// already existed. An older agent does not report them; what it creates has
	// the defaults, which is all it can have been asked for.
	if chunk, pack := int(resp.GetChunkKib()), int(resp.GetPackMib()); chunk != 0 || pack != 0 || !resp.GetCreated() {
		r.Config.ChunkKiB, r.Config.PackMiB = chunk, pack
	}
	// From here on the repository exists in storage. Whatever fails next, a
	// generated password goes back with the error: it is the only key to what
	// was just created, and nothing else has it.
	r.InitializedAt = time.Now()
	if err := c.Catalog.MarkRepositoryInitialized(ctx, id, r.Config, r.InitializedAt); err != nil {
		return r, generated, fmt.Errorf("the repository was created at %s, but recording it here failed: %w", r.Config.Location(), err)
	}
	if err := c.Catalog.AssignAgent(ctx, id, agent.ID); err != nil {
		return r, generated, err
	}
	// Find out in the background whether the server can open it too, so the
	// Repositories page can warn when it cannot.
	if c.Engine != nil && c.ServerCanOpen(r) == nil {
		go c.checkServer(context.WithoutCancel(ctx), r) // outlives this call
	}
	return r, generated, nil
}

// maybeCreated says whether a failed InitRepository call may have left a
// repository in storage: the agent said it created one before failing
// (Aborted), or the call ended without an answer (it timed out, was cancelled
// or the connection dropped), so what the agent did is not known.
func maybeCreated(err error) bool {
	var st interface{ GRPCStatus() *status.Status }
	if !errors.As(err, &st) {
		return false
	}
	switch st.GRPCStatus().Code() {
	case codes.Aborted, codes.DeadlineExceeded, codes.Canceled, codes.Unavailable:
		return true
	}
	return false
}

// JobInput is what the UI or API submits to create a job.
type JobInput struct {
	Name, AgentID, RepositoryID string
	Paths, Excludes             []string
	Stack                       *catalog.StackConfig // set for a stack job instead of Paths
	VM                          *catalog.VMConfig    // set for a VM job instead of Paths
	Schedule                    string
	Keep                        catalog.Retention
	Enabled                     bool
}

// maxKeep is the most snapshots of one kind a job may keep.
const maxKeep = 1_000_000

// validateJobBody checks and fills in what creating and editing a job share:
// what it backs up (paths, a stack or a VM), the schedule and the retention.
// It sets j.Kind from the shape of in.
func validateJobBody(in JobInput, j *catalog.Job) error {
	var err error
	switch {
	case in.Stack != nil && in.VM != nil:
		return errors.New("a job backs up a stack or a VM, not both")
	case in.Stack != nil:
		j.Kind = catalog.JobStack
		if j.Stack, err = validStack(*in.Stack); err != nil {
			return err
		}
	case in.VM != nil:
		j.Kind = catalog.JobVM
		if j.VM, err = validVM(*in.VM); err != nil {
			return err
		}
	default:
		j.Kind = catalog.JobPaths
		for _, p := range nonEmpty(in.Paths) {
			clean, err := guard.SourcePath(p)
			if err != nil {
				return err
			}
			j.Paths = append(j.Paths, clean)
		}
		if len(j.Paths) == 0 {
			return errors.New("at least one path is required")
		}
	}
	if j.Schedule != "" {
		if _, err := cron.ParseStandard(j.Schedule); err != nil {
			return fmt.Errorf("schedule: %w", err)
		}
	}
	k := j.Keep
	if k.Latest < 0 || k.Hourly < 0 || k.Daily < 0 || k.Weekly < 0 || k.Monthly < 0 || k.Annual < 0 {
		return errors.New("retention counts cannot be negative")
	}
	// An upper bound as well: the counts travel to the agent as 32-bit numbers,
	// and a huge one that wrapped would turn into a small count and have
	// retention delete snapshots the operator meant to keep.
	if k.Latest > maxKeep || k.Hourly > maxKeep || k.Daily > maxKeep || k.Weekly > maxKeep || k.Monthly > maxKeep || k.Annual > maxKeep {
		return fmt.Errorf("retention counts cannot be more than %d", maxKeep)
	}
	if k.Latest+k.Hourly+k.Daily+k.Weekly+k.Monthly+k.Annual == 0 {
		return errors.New("retention keeps nothing; set at least one count")
	}
	return nil
}

func (c *Controller) AddJob(ctx context.Context, in JobInput) (catalog.Job, error) {
	j := catalog.Job{
		Name:         strings.TrimSpace(in.Name),
		AgentID:      in.AgentID,
		RepositoryID: in.RepositoryID,
		Excludes:     nonEmpty(in.Excludes),
		Schedule:     strings.TrimSpace(in.Schedule),
		Keep:         in.Keep,
		Enabled:      in.Enabled,
		CreatedAt:    time.Now(),
	}
	if j.Name == "" {
		return catalog.Job{}, errors.New("name is required")
	}
	if _, err := c.Catalog.JobByName(ctx, j.Name); err == nil {
		return catalog.Job{}, errors.New("a job with that name already exists")
	} else if !errors.Is(err, catalog.ErrNotFound) {
		return catalog.Job{}, err
	}
	if _, err := c.Catalog.Agent(ctx, j.AgentID); err != nil {
		return catalog.Job{}, fmt.Errorf("agent: %w", err)
	}
	repo, err := c.Catalog.Repository(ctx, j.RepositoryID)
	if err != nil {
		return catalog.Job{}, fmt.Errorf("repository: %w", err)
	}
	if repo.InitializedAt.IsZero() {
		return catalog.Job{}, ErrNotInitialized
	}
	if c.IsRunning(repoWipeKey(repo.ID)) {
		return catalog.Job{}, errors.New("this repository is being wiped; a job cannot be added to it")
	}
	if err := c.checkAssigned(ctx, repo.ID, j.AgentID); err != nil {
		return catalog.Job{}, err
	}
	if err := validateJobBody(in, &j); err != nil {
		return catalog.Job{}, err
	}
	if j.ID, err = newAgentID(); err != nil {
		return catalog.Job{}, err
	}
	return j, c.Catalog.AddJob(ctx, j)
}

// UpdateJob changes what an existing job backs up and how. Name, excludes,
// schedule, retention and enabled can change for any kind; paths for a path
// job, mounts/dumps/quiesce for a stack job, disks/quiesce for a VM job.
// Its kind, agent, repository, stack project and working dir, and VM name are
// fixed: they are what the job's snapshots are of, and in must have the shape
// of the job's kind. A running job is refused, since the edit would apply
// only from its next run while the current one records against the old config.
func (c *Controller) UpdateJob(ctx context.Context, id string, in JobInput) (catalog.Job, error) {
	if !c.inflight.start(id) {
		return catalog.Job{}, ErrRunning
	}
	defer c.inflight.done(id)
	old, err := c.Catalog.Job(ctx, id)
	if err != nil {
		return catalog.Job{}, err
	}
	if !old.ArchivedAt.IsZero() {
		return catalog.Job{}, ErrArchived
	}
	j := old
	j.Name = strings.TrimSpace(in.Name)
	j.Excludes = nonEmpty(in.Excludes)
	j.Schedule = strings.TrimSpace(in.Schedule)
	j.Keep = in.Keep
	j.Enabled = in.Enabled
	j.Paths, j.Stack, j.VM = nil, nil, nil
	if j.Name == "" {
		return catalog.Job{}, errors.New("name is required")
	}
	if other, err := c.Catalog.JobByName(ctx, j.Name); err == nil && other.ID != id {
		return catalog.Job{}, errors.New("a job with that name already exists")
	} else if err != nil && !errors.Is(err, catalog.ErrNotFound) {
		return catalog.Job{}, err
	}
	switch {
	case in.Stack != nil && old.Stack != nil:
		in.Stack.Project, in.Stack.WorkingDir = old.Stack.Project, old.Stack.WorkingDir
	case in.VM != nil && old.VM != nil:
		in.VM.Name = old.VM.Name
	}
	if err := validateJobBody(in, &j); err != nil {
		return catalog.Job{}, err
	}
	if j.Kind != old.Kind {
		return catalog.Job{}, fmt.Errorf("this is a %s job; its kind can't change", old.Kind)
	}
	return j, c.saveSchedule(ctx, j, old.Schedule, old.Enabled)
}

// SetSchedule changes a job's cron schedule and nothing else; blank means
// manual runs only.
func (c *Controller) SetSchedule(ctx context.Context, id, schedule string) error {
	if !c.inflight.start(id) {
		return ErrRunning
	}
	defer c.inflight.done(id)
	j, err := c.Catalog.Job(ctx, id)
	if err != nil {
		return err
	}
	if !j.ArchivedAt.IsZero() {
		return ErrArchived
	}
	was := j.Schedule
	j.Schedule = strings.TrimSpace(schedule)
	if j.Schedule != "" {
		if _, err := cron.ParseStandard(j.Schedule); err != nil {
			return fmt.Errorf("invalid schedule: %w", err)
		}
	}
	return c.saveSchedule(ctx, j, was, j.Enabled)
}

// RunJob backs up a job now and records the run. It blocks until the backup
// finishes; callers that must not block run it in a goroutine.
func (c *Controller) RunJob(ctx context.Context, jobID, trigger string) (catalog.Run, error) {
	if !c.inflight.start(jobID) {
		return catalog.Run{}, ErrRunning
	}
	defer c.inflight.done(jobID)

	job, repo, agent, err := c.jobContext(ctx, jobID)
	if err != nil {
		return catalog.Run{}, err
	}
	if !job.ArchivedAt.IsZero() {
		return catalog.Run{}, ErrArchived
	}
	run := catalog.Run{JobID: jobID, Kind: "backup", Trigger: trigger, StartedAt: time.Now()}
	if run.ID, err = c.Catalog.StartRun(ctx, jobID, run.Kind, trigger, run.StartedAt); err != nil {
		return catalog.Run{}, err
	}

	req := &agentpb.BackupRequest{
		OpId:       jobID,
		Repository: toProtoRepo(repo, agent.ID),
		Paths:      job.Paths,
		Excludes:   job.Excludes,
		Retention: &agentpb.Retention{
			KeepLatest: safeint.Int32(job.Keep.Latest), KeepHourly: safeint.Int32(job.Keep.Hourly),
			KeepDaily: safeint.Int32(job.Keep.Daily), KeepWeekly: safeint.Int32(job.Keep.Weekly),
			KeepMonthly: safeint.Int32(job.Keep.Monthly), KeepAnnual: safeint.Int32(job.Keep.Annual),
		},
	}
	if s := job.Stack; s != nil {
		req.Paths = nil
		req.Stack = &agentpb.StackSpec{Project: s.Project, WorkingDir: s.WorkingDir,
			Include: s.Include, Exclude: s.Exclude, Dumps: s.Dumps, Quiesce: s.Quiesce}
	}
	if v := job.VM; v != nil {
		req.Paths = nil
		req.Vm = &agentpb.VMSpec{Name: v.Name, Disks: v.Disks, Quiesce: v.Quiesce}
	}
	slog.Info("backup started", "job", job.Name, "trigger", trigger, "agent", agent.Name)
	rctx, endRun := c.beginRun(ctx, jobID)
	defer endRun()
	stopProgress := c.pollAgentProgress(jobID, agent)
	resp, err := withStorageSlot(rctx, c, repo, func() (*agentpb.BackupResponse, error) {
		return withAgentFrom(rctx, c, agent, runTimeout, func(ctx context.Context, cl agentpb.AgentClient) (*agentpb.BackupResponse, error) {
			return cl.Backup(ctx, req)
		})
	})
	stopProgress()
	err = cancelledErr(rctx, err)
	run.FinishedAt = time.Now()
	if err != nil {
		run.Status, run.Error = catalog.RunFailed, runError(err)
	} else {
		run.Queued = time.Duration(resp.GetQueuedMs()) * time.Millisecond
		summarizeBackup(&run, resp.GetResults())
		c.recordSnapshots(context.WithoutCancel(ctx), job, resp.GetResults())
		c.recordRepoSizes(context.WithoutCancel(ctx), repo, resp)
	}
	if ferr := c.finishRun(ctx, run); ferr != nil {
		slog.Error("record run", "job", job.Name, "err", ferr)
	}
	c.collectPackRecords(ctx, repo.ID, agent)
	slog.Info("backup finished", "job", job.Name, "status", run.Status, "summary", run.Summary, "err", run.Error)
	c.notifyOnFailure(context.WithoutCancel(ctx), job.Name, run)
	return run, nil
}

// recordRepoSizes saves the sizes the agent read from a repository that was
// added before they were recorded.
func (c *Controller) recordRepoSizes(ctx context.Context, repo catalog.Repository, resp *agentpb.BackupResponse) {
	chunk, pack := int(resp.GetChunkKib()), int(resp.GetPackMib())
	if repo.Config.ChunkKiB != 0 || repo.Config.PackMiB != 0 || chunk == 0 || pack == 0 {
		return
	}
	if err := c.Catalog.RecordRepositorySizes(ctx, repo.ID, chunk, pack); err != nil {
		slog.Error("record the repository's chunk and pack size", "repo", repo.Name, "err", err)
	}
}

// notifyOnFailure sends run through whatever notification channels are
// configured. A scheduled run notifies only when it didn't fully succeed. A run
// somebody started by hand notifies whatever its outcome, success included:
// a restore or a check can run for hours, and nobody is expected to watch the
// page for that long. A missing or disabled configuration is a silent no-op,
// not an error.
func (c *Controller) notifyOnFailure(ctx context.Context, jobName string, run catalog.Run) {
	if run.Trigger == "schedule" && run.Status == catalog.RunSuccess {
		return
	}
	cfg, err := c.NotifyConfig(ctx)
	if err != nil {
		slog.Error("load notification settings", "err", err)
		return
	}
	if !cfg.Enabled() {
		return
	}
	ev := notify.Event{Job: jobName, Kind: run.Kind, Status: run.Status, Summary: run.Summary, Error: run.Error, JobID: run.JobID}
	for _, r := range notify.Send(ctx, cfg, ev) {
		if r.Err != nil {
			slog.Error("notify", "job", jobName, "channel", r.Channel, "err", r.Err)
		} else {
			slog.Info("notify", "job", jobName, "channel", r.Channel, "answer", r.Detail)
		}
	}
}

func summarizeBackup(run *catalog.Run, results []*agentpb.PathResult) {
	var failed, pruned, fileErrs int
	var added int64
	var errs []string
	var tm agentpb.PhaseTimings
	for _, r := range results {
		t := r.GetTimings()
		tm.OpenMs += t.GetOpenMs()
		tm.PrepareMs += t.GetPrepareMs()
		tm.UploadMs += t.GetUploadMs()
		tm.RetentionMs += t.GetRetentionMs()
		tm.CommitMs += t.GetCommitMs()
		tm.SaveMs += t.GetSaveMs()
		tm.FlushMs += t.GetFlushMs()
		tm.CloseMs += t.GetCloseMs()
		tm.MaintenanceMs += t.GetMaintenanceMs()
		if r.GetError() != "" {
			failed++
			errs = append(errs, r.GetPath()+": "+r.GetError())
			continue
		}
		run.Bytes += r.GetBytes()
		added += r.GetAddedBytes()
		run.Files += int(r.GetFiles())
		pruned += int(r.GetPruned())
		if r.GetErrors() > 0 {
			fileErrs += int(r.GetErrors())
			errs = append(errs, fmt.Sprintf("%s: %d entries could not be read", r.GetPath(), r.GetErrors()))
		}
		for _, w := range r.GetWarnings() {
			fileErrs++
			errs = append(errs, r.GetPath()+": "+w)
		}
	}
	switch {
	case failed == len(results):
		run.Status = catalog.RunFailed
	case failed > 0 || fileErrs > 0:
		run.Status = catalog.RunPartial
	default:
		run.Status = catalog.RunSuccess
	}
	// Files counts what changed since the last snapshot; Bytes is the whole
	// source, not what this run added to the repository.
	addedText := ""
	if added > 0 { // 0 from an agent that predates the field
		addedText = ", " + HumanBytes(added) + " added to the repository"
	}
	run.Summary = fmt.Sprintf("%d of %d paths, %d changed files, %s in the source%s, %d old snapshots pruned%s",
		len(results)-failed, len(results), run.Files, HumanBytes(run.Bytes), addedText, pruned, phaseSummary(&tm))
	run.Error = strings.Join(errs, "\n")
}

// RunCheck verifies the job's repository: snapshot metadata, blob existence,
// a spot check of file contents, and (with ECC on) repairs bitrot found
// along the way. It blocks until the check finishes and records it as a run
// of the job, sharing the job's inflight lock with backups and restores.
func (c *Controller) RunCheck(ctx context.Context, jobID string) (catalog.Run, error) {
	return c.runCheck(ctx, jobID, "")
}

// RunSnapshotCheck is RunCheck for one of the job's snapshots and nothing else
// in the repository.
func (c *Controller) RunSnapshotCheck(ctx context.Context, jobID, snapshotID string) (catalog.Run, error) {
	snaps, err := c.Catalog.ListSnapshots(ctx, jobID)
	if err != nil {
		return catalog.Run{}, err
	}
	if !slices.ContainsFunc(snaps, func(s catalog.Snapshot) bool { return s.ID == snapshotID }) {
		return catalog.Run{}, errors.New("that snapshot is not in the job's list; refresh the list from the repository first")
	}
	return c.runCheck(ctx, jobID, snapshotID)
}

func (c *Controller) runCheck(ctx context.Context, jobID, snapshotID string) (catalog.Run, error) {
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
	percent := c.VerifyPercent(ctx)
	c.setStage(jobID, "verifying")
	defer c.setStage(jobID, "")
	slog.Info("check started", "job", jobID, "agent", agent.Name)
	rctx, endRun := c.beginRun(ctx, jobID)
	defer endRun()
	defer c.pollAgentProgress(jobID, agent)()
	req := &agentpb.CheckRequest{
		OpId:                jobID,
		Repository:          toProtoRepo(repo, agent.ID),
		VerifyPercent:       float64(percent),
		TestRestoreMaxBytes: checkTestRestoreMaxBytes,
	}
	if snapshotID != "" {
		// All of it, so there is nothing for a test restore to add but the
		// writing of files.
		req.SnapshotId, req.VerifyPercent, req.TestRestoreMaxBytes = snapshotID, 100, 0
		err = c.requireFeature(rctx, agent, verifyPacksFeature, "verify a single backup")
	}
	var resp *agentpb.CheckResponse
	if err == nil {
		resp, err = withStorageSlot(rctx, c, repo, func() (*agentpb.CheckResponse, error) {
			return withAgentFrom(rctx, c, agent, runTimeout, func(ctx context.Context, cl agentpb.AgentClient) (*agentpb.CheckResponse, error) {
				return cl.Check(ctx, req)
			})
		})
	}
	err = cancelledErr(rctx, err)
	run.FinishedAt = time.Now()
	if err != nil {
		run.Status, run.Error = catalog.RunFailed, runError(err)
	} else {
		summarizeCheck(&run, resp)
		if snapshotID == "" {
			run.Summary += fmt.Sprintf(" (%d%% sampled)", percent)
		} else {
			run.Summary = "snapshot " + shortID(snapshotID) + " only: " + run.Summary
		}
	}
	if ferr := c.finishRun(ctx, run); ferr != nil {
		slog.Error("record run", "job", jobID, "err", ferr)
	}
	slog.Info("check finished", "job", jobID, "status", run.Status, "summary", run.Summary, "err", run.Error)
	c.notifyOnFailure(context.WithoutCancel(ctx), job.Name, run)
	return run, nil
}

// requireFeature fails unless the agent says it supports feature. An older
// agent would ignore the request's new field and do something else.
func (c *Controller) requireFeature(ctx context.Context, agent catalog.Agent, feature, what string) error {
	ping, err := withAgentFrom(ctx, c, agent, browseTimeout, func(ctx context.Context, cl agentpb.AgentClient) (*agentpb.PingResponse, error) {
		return cl.Ping(ctx, &agentpb.PingRequest{})
	})
	if err != nil {
		return err
	}
	if !slices.Contains(ping.GetFeatures(), feature) {
		return fmt.Errorf("the agent on %s cannot %s; upgrade this agent first", agent.Name, what)
	}
	return nil
}

// VerifyPercent is the share of the data a repository check reads back.
func (c *Controller) VerifyPercent(ctx context.Context) int {
	v, err := c.Catalog.GetSetting(ctx, verifyPercentKey)
	if err != nil || v == "" {
		return defaultVerifyPercent
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > 100 {
		return defaultVerifyPercent
	}
	return n
}

// SetVerifyPercent keeps the share for this and later verifications.
func (c *Controller) SetVerifyPercent(ctx context.Context, percent string) error {
	n, err := strconv.Atoi(strings.TrimSpace(percent))
	if err != nil || n < 0 || n > 100 {
		return errors.New("the share of the data to verify must be a whole number from 0 to 100")
	}
	return c.Catalog.SetSetting(ctx, verifyPercentKey, strconv.Itoa(n))
}

func summarizeCheck(run *catalog.Run, resp *agentpb.CheckResponse) {
	run.Bytes, run.Files = resp.GetBytesRead(), int(resp.GetFilesRead())
	var errs []string
	errs = append(errs, resp.GetErrors()...)
	if resp.GetTestRestoreError() != "" {
		errs = append(errs, "test restore of "+resp.GetTestRestore()+": "+resp.GetTestRestoreError())
	}
	switch {
	case len(errs) > 0:
		run.Status = catalog.RunPartial
	default:
		run.Status = catalog.RunSuccess
	}
	run.Summary = fmt.Sprintf("%d snapshots, %d objects checked, %d files read, %s",
		resp.GetSnapshots(), resp.GetObjectsChecked(), resp.GetFilesRead(), HumanBytes(resp.GetBytesRead()))
	if resp.GetPacksTotal() > 0 {
		run.Summary = fmt.Sprintf("%d snapshots, %d objects checked, %d of %d packs read, %s",
			resp.GetSnapshots(), resp.GetObjectsChecked(), resp.GetPacksRead(), resp.GetPacksTotal(), HumanBytes(resp.GetBytesRead()))
	}
	if resp.GetTestRestore() != "" && resp.GetTestRestoreError() == "" {
		run.Summary += "; test restored " + resp.GetTestRestore()
	}
	run.Error = strings.Join(errs, "\n")
}

// listRemoteSnapshots lists the job's snapshots from the repository itself,
// which opens a connection to its storage. The job's agent does it; when the
// agent cannot reach the repository and the server can, the server lists them
// through its own engine instead, and via says so.
func (c *Controller) listRemoteSnapshots(ctx context.Context, jobID string) (snaps []Snapshot, via string, err error) {
	job, repo, agent, err := c.jobContext(ctx, jobID)
	if err != nil {
		return nil, "", err
	}
	paths := job.Paths
	if job.Stack != nil {
		paths = []string{"/stacks/" + job.Stack.Project}
	}
	if job.VM != nil {
		paths = []string{"/vms/" + job.VM.Name}
	}
	resp, err := withStorageSlot(ctx, c, repo, func() (*agentpb.ListSnapshotsResponse, error) {
		return withAgent(c, agent, browseTimeout, func(ctx context.Context, cl agentpb.AgentClient) (*agentpb.ListSnapshotsResponse, error) {
			return cl.ListSnapshots(ctx, &agentpb.ListSnapshotsRequest{Repository: toProtoRepo(repo, agent.ID), Paths: paths})
		})
	})
	if err != nil {
		if c.ServerCanOpen(repo) != nil {
			return nil, "", err
		}
		er, serr := serverRepo(repo)
		if serr != nil {
			return nil, "", err
		}
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), browseTimeout)
		defer cancel()
		list, lerr := c.Engine.ListSnapshotsOf(sctx, er, job.AgentID, paths)
		if lerr != nil {
			return nil, "", fmt.Errorf("%w (and the server could not list them either: %v)", err, lerr)
		}
		slog.Warn("snapshots listed through the server", "job", job.Name, "agent", agent.Name, "agent_error", err)
		out := make([]Snapshot, 0, len(list))
		for _, s := range list {
			out = append(out, Snapshot{ID: s.ID, Path: s.Path, Start: time.Unix(s.Start, 0), End: time.Unix(s.End, 0),
				Bytes: s.Bytes, Files: s.Files, Errors: s.Errors, Incomplete: s.Incomplete})
		}
		return out, "the server", nil
	}
	out := make([]Snapshot, 0, len(resp.GetSnapshots()))
	for _, s := range resp.GetSnapshots() {
		out = append(out, Snapshot{
			ID: s.GetId(), Path: s.GetPath(),
			Start: time.Unix(s.GetStartUnix(), 0), End: time.Unix(s.GetEndUnix(), 0),
			Bytes: s.GetBytes(), Files: int(s.GetFiles()), Errors: int(s.GetErrors()), Incomplete: s.GetIncomplete(),
		})
	}
	return out, "", nil
}

// Browse lists a directory of a snapshot on the job's agent, or on onID when
// that is set (the job's own agent may be gone).
func (c *Controller) Browse(ctx context.Context, jobID, onID, snapshotID, path string) ([]*agentpb.DirEntry, error) {
	_, repo, agent, err := c.jobContext(ctx, jobID)
	if err != nil {
		return nil, err
	}
	if agent, err = c.hostFor(ctx, agent, onID); err != nil {
		return nil, err
	}
	return c.browse.do(browseKey{repo.ID, snapshotID, path}, func() ([]*agentpb.DirEntry, error) {
		release, err := c.gate.acquire(ctx, repo.ID)
		if err != nil {
			return nil, err
		}
		defer release()
		resp, err := runOn(c, agent, repo, browseTimeout, func(ctx context.Context, er engine.Repo) (*agentpb.ListDirectoryResponse, error) {
			entries, err := c.Engine.ListDirectory(ctx, er, snapshotID, path)
			return dirEntries(entries), err
		}, func(ctx context.Context, cl agentpb.AgentClient) (*agentpb.ListDirectoryResponse, error) {
			return cl.ListDirectory(ctx, &agentpb.ListDirectoryRequest{Repository: toProtoRepo(repo, agent.ID), SnapshotId: snapshotID, Path: path})
		})
		if err != nil {
			return nil, err
		}
		return resp.GetEntries(), nil
	})
}

// Restore restores path from a snapshot into target on the job's agent, or on
// onID when that is set, and records it as a run of the job.
func (c *Controller) Restore(ctx context.Context, jobID, onID, snapshotID, path, target string, overwrite bool) (catalog.Run, error) {
	if _, err := guard.RestoreTarget(target); err != nil {
		return catalog.Run{}, err
	}
	if !c.inflight.start(jobID) {
		return catalog.Run{}, ErrRunning
	}
	defer c.inflight.done(jobID)

	job, repo, agent, err := c.jobContext(ctx, jobID)
	if err != nil {
		return catalog.Run{}, err
	}
	if agent, err = c.hostFor(ctx, agent, onID); err != nil {
		return catalog.Run{}, err
	}
	run := catalog.Run{JobID: jobID, Kind: "restore", Trigger: "manual", StartedAt: time.Now()}
	if run.ID, err = c.Catalog.StartRun(ctx, jobID, run.Kind, run.Trigger, run.StartedAt); err != nil {
		return catalog.Run{}, err
	}
	c.setStage(jobID, "restoring")
	defer c.setStage(jobID, "")
	rctx, endRun := c.beginRun(ctx, jobID)
	defer endRun()
	resp, err := runOnFrom(rctx, c, agent, repo, runTimeout, func(ctx context.Context, er engine.Repo) (*agentpb.RestoreResponse, error) {
		st, err := c.Engine.Restore(ctx, er, snapshotID, path, target, overwrite)
		return restoreResponse(st), err
	}, func(ctx context.Context, cl agentpb.AgentClient) (*agentpb.RestoreResponse, error) {
		return cl.Restore(ctx, &agentpb.RestoreRequest{
			Repository: toProtoRepo(repo, agent.ID), SnapshotId: snapshotID, Path: path, Target: target, Overwrite: overwrite,
		})
	})
	err = cancelledErr(rctx, err)
	run.FinishedAt = time.Now()
	what := "/" + strings.Trim(path, "/")
	if err != nil {
		run.Status, run.Error = catalog.RunFailed, runError(err)
		run.Summary = fmt.Sprintf("restore %s of %s to %s%s", what, shortID(snapshotID), target, onHost(job, agent))
	} else {
		run.Status = catalog.RunSuccess
		if w := resp.GetWarnings(); len(w) > 0 {
			run.Status, run.Error = catalog.RunPartial, strings.Join(w, "\n")
		}
		run.Bytes, run.Files = resp.GetBytes(), int(resp.GetFiles())
		run.Summary = withOwnershipNote(fmt.Sprintf("restored %s of %s to %s%s: %d files, %s", what, shortID(snapshotID), target, onHost(job, agent), run.Files, HumanBytes(run.Bytes)), resp, agent.Name)
	}
	if ferr := c.finishRun(ctx, run); ferr != nil {
		slog.Error("record run", "job", jobID, "err", ferr)
	}
	c.notifyOnFailure(context.WithoutCancel(ctx), job.Name, run)
	return run, nil
}

// ErrNeedsTarget is returned for a restore on another agent without a target
// directory: "original locations" only make sense on the host that was backed up.
var ErrNeedsTarget = errors.New("a restore on another agent needs a target directory")

// hostFor is the agent a browse or restore runs on: own (the job's agent),
// or the enrolled agent onID when that is set.
func (c *Controller) hostFor(ctx context.Context, own catalog.Agent, onID string) (catalog.Agent, error) {
	if onID == "" || onID == own.ID {
		return own, nil
	}
	if onID == ServerHost {
		return serverAsAgent, nil
	}
	a, err := c.Catalog.Agent(ctx, onID)
	if err != nil {
		return catalog.Agent{}, fmt.Errorf("agent: %w", err)
	}
	return a, nil
}

// onHost is the run-summary suffix naming the agent when it isn't the job's.
func onHost(job catalog.Job, a catalog.Agent) string {
	if a.ID == job.AgentID {
		return ""
	}
	return " on " + a.Name
}

func (c *Controller) jobContext(ctx context.Context, jobID string) (catalog.Job, catalog.Repository, catalog.Agent, error) {
	job, err := c.Catalog.Job(ctx, jobID)
	if err != nil {
		return catalog.Job{}, catalog.Repository{}, catalog.Agent{}, fmt.Errorf("job: %w", err)
	}
	repo, err := c.Catalog.Repository(ctx, job.RepositoryID)
	if err != nil {
		return catalog.Job{}, catalog.Repository{}, catalog.Agent{}, fmt.Errorf("repository: %w", err)
	}
	if repo.InitializedAt.IsZero() {
		return catalog.Job{}, catalog.Repository{}, catalog.Agent{}, ErrNotInitialized
	}
	agent, err := c.Catalog.Agent(ctx, job.AgentID)
	if err != nil {
		return catalog.Job{}, catalog.Repository{}, catalog.Agent{}, fmt.Errorf("agent: %w", err)
	}
	return job, repo, agent, nil
}

// withAgent dials the agent and runs call with its own deadline, detached
// from ctx's cancellation so a closed browser tab can't abort a backup.
func withAgent[T any](c *Controller, a catalog.Agent, timeout time.Duration, call func(context.Context, agentpb.AgentClient) (T, error)) (T, error) {
	return withAgentFrom(context.Background(), c, a, timeout, call)
}

// withAgentFrom is withAgent for a run that can be cancelled: the call ends
// when parent does.
func withAgentFrom[T any](parent context.Context, c *Controller, a catalog.Agent, timeout time.Duration, call func(context.Context, agentpb.AgentClient) (T, error)) (T, error) {
	var zero T
	conn, err := c.dialAgent(a)
	if err != nil {
		return zero, err
	}
	defer tidy.CloseWarn("connection to the agent", conn)
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	return call(ctx, agentpb.NewAgentClient(conn))
}

// runError is err as a run records it. A connection the agent dropped while
// the run was in progress means the agent stopped or restarted, which the raw
// gRPC text does not say.
func runError(err error) string {
	if st, ok := status.FromError(err); ok && st.Code() == codes.Unavailable {
		return "the agent stopped or lost its connection during the run (agent restarted?): " + err.Error()
	}
	return err.Error()
}

// withStorageSlot runs op holding one connection to the repository's SFTP host.
func withStorageSlot[T any](ctx context.Context, c *Controller, repo catalog.Repository, op func() (T, error)) (T, error) {
	release, err := c.storageSlot(ctx, repo)
	if err != nil {
		var zero T
		return zero, err
	}
	defer release()
	return op()
}

// toProtoRepo is the repository as agent agentID is sent it.
func toProtoRepo(r catalog.Repository, agentID string) *agentpb.Repository {
	cfg, _ := json.Marshal(r.Config.ForAgent(agentID)) // a repocfg.Config always marshals
	return &agentpb.Repository{Id: r.ID, ConfigJson: cfg, Password: r.Password}
}

func newPassword() (string, error) {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	s := strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
	// Groups of 4 are easier to copy onto paper.
	var parts []string
	for len(s) > 4 {
		parts, s = append(parts, s[:4]), s[4:]
	}
	return strings.Join(append(parts, s), "-"), nil
}

func nonEmpty(in []string) []string {
	var out []string
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// phaseSummary renders where a backup spent its time, ", open 3s, upload 40s,
// ...", leaving out phases that took under a second. "" if none did. An agent
// that predates the finer split reports only "commit" (save, flush and close
// together), which is shown when the three are all absent.
func phaseSummary(t *agentpb.PhaseTimings) string {
	var parts []string
	phases := []struct {
		name string
		ms   int64
	}{
		{"open", t.GetOpenMs()}, {"prepare", t.GetPrepareMs()}, {"upload", t.GetUploadMs()},
		{"retention", t.GetRetentionMs()}, {"save", t.GetSaveMs()}, {"flush", t.GetFlushMs()},
		{"close", t.GetCloseMs()}, {"maintenance", t.GetMaintenanceMs()},
	}
	if t.GetSaveMs()+t.GetFlushMs()+t.GetCloseMs() == 0 {
		phases = append(phases, struct {
			name string
			ms   int64
		}{"commit", t.GetCommitMs()})
	}
	for _, ph := range phases {
		if ph.ms >= 1000 {
			parts = append(parts, ph.name+" "+(time.Duration(ph.ms)*time.Millisecond).Round(time.Second).String())
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

// HumanBytes formats a byte count with binary units.
func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
