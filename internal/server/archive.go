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

// archiveFeature is what an agent reports when it can archive a stack, and
// verifySnapshotFeature when it can check one snapshot alone.
const (
	archiveFeature        = "archive"
	verifySnapshotFeature = "verify-snapshot"
)

// Archive backs a stack job's stack up a last time, checks that snapshot,
// pins the snapshot and marks the job archived with its schedule off. The
// stack is left stopped; after any failure it is started again. It blocks
// until done and records a run.
func (c *Controller) Archive(ctx context.Context, jobID string) (catalog.Run, error) {
	return c.stackOp(ctx, jobID, "", false, "archive", func(rctx context.Context, repo catalog.Repository, agent catalog.Agent, job catalog.Job, run *catalog.Run) (err error) {
		if !job.ArchivedAt.IsZero() {
			return errors.New("this stack is already archived")
		}
		run.Summary = "archive stack " + job.Stack.Project
		// Asked first: an older agent would back up and start the stack again.
		ping, err := withAgentFrom(rctx, c, agent, browseTimeout, func(ctx context.Context, cl agentpb.AgentClient) (*agentpb.PingResponse, error) {
			return cl.Ping(ctx, &agentpb.PingRequest{})
		})
		if err != nil {
			return err
		}
		if !slices.Contains(ping.GetFeatures(), archiveFeature) {
			return fmt.Errorf("the agent on %s cannot archive; upgrade this agent first", agent.Name)
		}

		s := job.Stack
		req := &agentpb.BackupRequest{
			Repository: toProtoRepo(repo, agent.ID), Excludes: job.Excludes, LeaveStopped: true,
			Stack: &agentpb.StackSpec{Project: s.Project, WorkingDir: s.WorkingDir,
				Include: s.Include, Exclude: s.Exclude, Dumps: s.Dumps, Quiesce: "stop"},
			Retention: &agentpb.Retention{
				KeepLatest: safeint.Int32(job.Keep.Latest), KeepHourly: safeint.Int32(job.Keep.Hourly),
				KeepDaily: safeint.Int32(job.Keep.Daily), KeepWeekly: safeint.Int32(job.Keep.Weekly),
				KeepMonthly: safeint.Int32(job.Keep.Monthly), KeepAnnual: safeint.Int32(job.Keep.Annual),
			},
		}
		defer c.setStage(job.ID, "")
		c.setStage(job.ID, "stopping and backing up")
		stopProgress := c.pollAgentProgress(job.ID, agent)
		resp, err := withStorageSlot(rctx, c, repo, func() (*agentpb.BackupResponse, error) {
			return withAgentFrom(rctx, c, agent, runTimeout, func(ctx context.Context, cl agentpb.AgentClient) (*agentpb.BackupResponse, error) {
				return cl.Backup(ctx, req)
			})
		})
		stopProgress()
		if err != nil {
			return err
		}
		c.recordSnapshots(context.WithoutCancel(rctx), job, resp.GetResults())
		// From here the stack is stopped; a failure starts it again.
		defer func() {
			if err != nil {
				err = errors.Join(err, c.startContainers(context.WithoutCancel(rctx), agent, resp.GetStoppedContainers()))
			}
		}()

		var backup catalog.Run
		summarizeBackup(&backup, resp.GetResults())
		if backup.Status != catalog.RunSuccess || len(resp.GetResults()) != 1 {
			return fmt.Errorf("not archived, the backup did not fully succeed:\n%s", backup.Error)
		}
		run.Bytes, run.Files = backup.Bytes, backup.Files

		// No file contents are read back (no sample, no test restore): that
		// takes hours on remote storage. Listings and the existence of every
		// blob they refer to are still checked.
		c.setStage(job.ID, "verifying")
		check, err := withStorageSlot(rctx, c, repo, func() (*agentpb.CheckResponse, error) {
			return withAgentFrom(rctx, c, agent, runTimeout, func(ctx context.Context, cl agentpb.AgentClient) (*agentpb.CheckResponse, error) {
				return cl.Check(ctx, &agentpb.CheckRequest{Repository: toProtoRepo(repo, agent.ID),
					SnapshotId: resp.GetResults()[0].GetSnapshotId(), VerifyPercent: 0, TestRestoreMaxBytes: 0})
			})
		})
		if err != nil {
			return fmt.Errorf("not archived, verifying failed: %w", err)
		}
		var verified catalog.Run
		summarizeCheck(&verified, check)
		if verified.Status != catalog.RunSuccess {
			return fmt.Errorf("not archived, verifying found problems:\n%s", verified.Error)
		}

		c.setStage(job.ID, "pinning the snapshot")
		id, err := c.pinSnapshot(rctx, repo, agent, resp.GetResults()[0].GetSnapshotId(), true)
		if err != nil {
			return fmt.Errorf("not archived, the snapshot could not be pinned: %w", err)
		}
		if err := c.Catalog.SetJobArchived(context.WithoutCancel(rctx), job.ID, time.Now(), id); err != nil {
			return err
		}
		c.refreshAfterPin(context.WithoutCancel(rctx), job)
		run.Summary = fmt.Sprintf("archived stack %s as %s: %d files, %s; the stack is left stopped; file contents were not read back",
			s.Project, shortID(id), run.Files, HumanBytes(run.Bytes))
		if !slices.Contains(ping.GetFeatures(), verifySnapshotFeature) {
			run.Summary += "; the whole repository was verified, upgrade the agent to verify only the archive"
		}
		return nil
	})
}

// Unarchive releases the pin and clears the mark. The schedule stays off.
func (c *Controller) Unarchive(ctx context.Context, jobID string) error {
	if !c.inflight.start(jobID) {
		return ErrRunning
	}
	defer c.inflight.done(jobID)
	job, repo, agent, err := c.jobContext(ctx, jobID)
	if err != nil {
		return err
	}
	if job.ArchivedAt.IsZero() {
		return errors.New("this job is not archived")
	}
	if _, err := c.pinSnapshot(ctx, repo, agent, job.ArchiveSnapshot, false); err != nil {
		return fmt.Errorf("release the snapshot: %w", err)
	}
	if err := c.Catalog.SetJobArchived(ctx, jobID, time.Time{}, ""); err != nil {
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
