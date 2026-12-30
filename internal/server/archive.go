package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/voidgrid/voidgrid-backup/internal/catalog"
	"github.com/voidgrid/voidgrid-backup/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-backup/internal/safeint"
)

// ErrArchived refuses anything that would change or back up an archived job.
var ErrArchived = errors.New("this stack is archived; unarchive it first")

// What an agent reports in Ping when it can archive a stack, create a
// repository with chosen sizes, note pack checksums, and verify by them.
const (
	archiveFeature     = "archive"
	repoSizesFeature   = "repo-sizes"
	packRecordsFeature = "pack-records"
	verifyFeature      = "verify-checksums"
)

// Archive backs a stack job's stack up a last time to every target of the job, pins those snapshots and marks the
// targets archived with their schedules off, all or none. The stack is left
// stopped; after any failure it is started again. It blocks until done and
// records a run on the main job.
func (c *Controller) Archive(ctx context.Context, jobID string) (catalog.Run, error) {
	copies, err := c.Catalog.JobCopies(ctx, jobID)
	if err != nil {
		return catalog.Run{}, err
	}
	release, err := c.holdTargets(copies)
	if err != nil {
		return catalog.Run{}, err
	}
	defer release()
	return c.stackOp(ctx, jobID, "", false, "archive", func(rctx context.Context, _ catalog.Repository, agent catalog.Agent, job catalog.Job, run *catalog.Run) error {
		if job.CopyOf != "" {
			return errors.New("this is a further target; archive the job it belongs to")
		}
		return c.archiveTargets(rctx, append(copies, job), agent, job, run)
	})
}

// archiveTargets does the work of Archive. The main job is the last of targets.
func (c *Controller) archiveTargets(ctx context.Context, targets []catalog.Job, agent catalog.Agent, job catalog.Job, run *catalog.Run) (err error) {
	bg := context.WithoutCancel(ctx)
	repos := make([]catalog.Repository, len(targets))
	for i, t := range targets {
		if !t.ArchivedAt.IsZero() {
			return errors.New("this stack is already archived")
		}
		if repos[i], err = c.Catalog.Repository(ctx, t.RepositoryID); err != nil {
			return err
		}
	}
	defer func() {
		for _, r := range repos {
			c.collectPackRecords(ctx, r.ID, agent)
		}
	}()
	run.Summary = "archive stack " + job.Stack.Project
	// Asked first: an older agent would back up and start the stack again.
	ping, err := withAgentFrom(ctx, c, agent, browseTimeout, func(ctx context.Context, cl agentpb.AgentClient) (*agentpb.PingResponse, error) {
		return cl.Ping(ctx, &agentpb.PingRequest{})
	})
	if err != nil {
		return err
	}
	if !slices.Contains(ping.GetFeatures(), archiveFeature) {
		return fmt.Errorf("the agent on %s cannot archive; upgrade this agent first", agent.Name)
	}

	defer c.setStage(job.ID, "")
	var stopped []string // containers left stopped by the last backup
	defer func() {
		if err != nil {
			err = errors.Join(err, c.startContainers(bg, agent, stopped))
		}
	}()
	// In what a message says about one target, name it when there are several.
	where := func(i int) string {
		if len(targets) == 1 {
			return ""
		}
		return " in " + repos[i].Name
	}
	taken := make([]string, len(targets))
	for i, t := range targets {
		c.setStage(job.ID, "stopping and backing up"+where(i))
		// Only the last backup leaves the stack stopped: each one looks for the
		// databases to dump and the containers to stop among the running ones.
		resp, err := c.archiveBackup(ctx, t, repos[i], agent, job.ID, i == len(targets)-1)
		if err != nil && len(targets) > 1 {
			err = fmt.Errorf("back up%s: %w", where(i), err)
		}
		if err != nil {
			return err
		}
		stopped = resp.GetStoppedContainers()
		c.recordSnapshots(bg, t, resp.GetResults())
		c.recordRepoSizes(bg, repos[i], resp)
		var backup catalog.Run
		summarizeBackup(&backup, resp.GetResults())
		if backup.Status != catalog.RunSuccess || len(resp.GetResults()) != 1 {
			return fmt.Errorf("not archived, the backup%s did not fully succeed:\n%s", where(i), backup.Error)
		}
		run.Bytes, run.Files = backup.Bytes, backup.Files
		taken[i] = resp.GetResults()[0].GetSnapshotId()
	}

	c.setStage(job.ID, "pinning the snapshot")
	pinned := map[string]string{}
	defer func() {
		for i, t := range targets {
			id, ok := pinned[t.ID]
			if !ok {
				continue
			}
			if err != nil {
				if _, uerr := c.pinSnapshot(bg, repos[i], agent, id, false); uerr != nil {
					err = errors.Join(err, fmt.Errorf("snapshot %s%s stays pinned: %w", shortID(id), where(i), uerr))
				}
			}
			c.refreshAfterPin(bg, t)
		}
	}()
	for i, t := range targets {
		id, err := c.pinSnapshot(ctx, repos[i], agent, taken[i], true)
		if err != nil {
			return fmt.Errorf("not archived, the snapshot%s could not be pinned: %w", where(i), err)
		}
		pinned[t.ID] = id
	}
	if err := c.Catalog.SetJobsArchived(bg, time.Now(), pinned); err != nil {
		return err
	}
	run.Summary = fmt.Sprintf("archived stack %s as %s: %d files, %s; the stack is left stopped",
		job.Stack.Project, shortID(pinned[job.ID]), run.Files, HumanBytes(run.Bytes))
	if n := len(targets); n > 1 {
		run.Summary += fmt.Sprintf(", and %d targets have a copy", n)
	}
	return nil
}

// archiveBackup takes the last backup of a stack to one target. Its progress is
// shown on job opID.
func (c *Controller) archiveBackup(ctx context.Context, t catalog.Job, repo catalog.Repository, agent catalog.Agent, opID string, leaveStopped bool) (*agentpb.BackupResponse, error) {
	s := t.Stack
	req := &agentpb.BackupRequest{
		OpId:       opID,
		Repository: toProtoRepo(repo, agent.ID), Excludes: t.Excludes, LeaveStopped: leaveStopped,
		Stack: &agentpb.StackSpec{Project: s.Project, WorkingDir: s.WorkingDir,
			Include: s.Include, Exclude: s.Exclude, Dumps: s.Dumps, Quiesce: "stop"},
		Retention: &agentpb.Retention{
			KeepLatest: safeint.Int32(t.Keep.Latest), KeepHourly: safeint.Int32(t.Keep.Hourly),
			KeepDaily: safeint.Int32(t.Keep.Daily), KeepWeekly: safeint.Int32(t.Keep.Weekly),
			KeepMonthly: safeint.Int32(t.Keep.Monthly), KeepAnnual: safeint.Int32(t.Keep.Annual),
		},
	}
	if err := c.requireClasses(ctx, agent, repo.Config); err != nil {
		return nil, err
	}
	defer c.pollAgentProgress(opID, agent)()
	return withStorageSlot(ctx, c, repo, func() (*agentpb.BackupResponse, error) {
		return withAgentFrom(ctx, c, agent, runTimeout, func(ctx context.Context, cl agentpb.AgentClient) (*agentpb.BackupResponse, error) {
			return cl.Backup(ctx, req)
		})
	})
}

// Unarchive releases the pin and clears the mark of every target of the job.
// The schedules stay off. When one target fails the others are still released,
// and it can be run again.
func (c *Controller) Unarchive(ctx context.Context, jobID string) error {
	j, err := c.Catalog.Job(ctx, jobID)
	if err != nil {
		return err
	}
	targets, err := c.jobTargets(ctx, j)
	if err != nil {
		return err
	}
	release, err := c.holdTargets(targets)
	if err != nil {
		return err
	}
	defer release()
	done := false
	var errs []error
	for _, t := range targets {
		job, repo, agent, err := c.jobContext(ctx, t.ID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if job.ArchivedAt.IsZero() {
			continue
		}
		done = true
		if err := c.unarchiveTarget(ctx, job, repo, agent); err != nil {
			if len(targets) > 1 {
				err = fmt.Errorf("%s: %w", job.Name, err)
			}
			errs = append(errs, err)
		}
	}
	if !done && len(errs) == 0 {
		return errors.New("this job is not archived")
	}
	return errors.Join(errs...)
}

func (c *Controller) unarchiveTarget(ctx context.Context, job catalog.Job, repo catalog.Repository, agent catalog.Agent) error {
	defer c.collectPackRecords(ctx, repo.ID, agent)
	if _, err := c.pinSnapshot(ctx, repo, agent, job.ArchiveSnapshot, false); err != nil {
		return fmt.Errorf("release the snapshot: %w", err)
	}
	if err := c.Catalog.SetJobArchived(ctx, job.ID, time.Time{}, ""); err != nil {
		return err
	}
	c.refreshAfterPin(context.WithoutCancel(ctx), job)
	return nil
}

// refreshAfterPin brings the snapshot list up to date: pinning changes an ID.
// The caller holds the job, so nothing else is writing the list.
func (c *Controller) refreshAfterPin(ctx context.Context, job catalog.Job) {
	if err := c.RefreshSnapshots(ctx, job.ID); err != nil {
		slog.Warn("refresh snapshots after pinning", "job", job.Name, "err", err)
	}
}

func (c *Controller) pinSnapshot(ctx context.Context, repo catalog.Repository, agent catalog.Agent, snapshotID string, pinned bool) (string, error) {
	resp, err := withStorageSlot(ctx, c, repo, func() (*agentpb.PinSnapshotResponse, error) {
		return withAgentFrom(ctx, c, agent, browseTimeout, func(ctx context.Context, cl agentpb.AgentClient) (*agentpb.PinSnapshotResponse, error) {
			return cl.PinSnapshot(ctx, &agentpb.PinSnapshotRequest{Repository: toProtoRepo(repo, agent.ID), SnapshotId: snapshotID, Pinned: pinned})
		})
	})
	if err != nil {
		return "", err
	}
	return resp.GetSnapshotId(), nil
}

func (c *Controller) startContainers(ctx context.Context, agent catalog.Agent, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := withAgentFrom(ctx, c, agent, browseTimeout, func(ctx context.Context, cl agentpb.AgentClient) (*agentpb.StartContainersResponse, error) {
		return cl.StartContainers(ctx, &agentpb.StartContainersRequest{Ids: ids})
	})
	if err != nil {
		return fmt.Errorf("the stack could not be started again (%s): %w", strings.Join(ids, ", "), err)
	}
	return nil
}

// refuseArchived is ErrArchived for an archived job.
func (c *Controller) refuseArchived(ctx context.Context, jobID string) error {
	j, err := c.Catalog.Job(ctx, jobID)
	if err != nil {
		return err
	}
	if !j.ArchivedAt.IsZero() {
		return ErrArchived
	}
	return nil
}
