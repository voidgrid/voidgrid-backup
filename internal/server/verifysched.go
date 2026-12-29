package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/voidgrid/voidgrid-backup/internal/catalog"
)

const (
	// verifyAgain is the wait after a scheduled verify that could not run, and
	// verifyAttempts how often it is tried in all.
	verifyAgain    = time.Hour
	verifyAttempts = 3
)

// VerifySchedule is when a repository verifies itself: at the times of a cron
// expression, never when that is empty.
type VerifySchedule struct {
	Cron string `json:"cron"`
	// Since is when it was set. Times before it are not made up for.
	Since time.Time `json:"since"`
}

func repoVerifySchedKey(repoID string) string { return "repo_verify_sched:" + repoID }

// VerifySchedule returns the repository's schedule, off unless one was set.
func (c *Controller) VerifySchedule(ctx context.Context, repoID string) VerifySchedule {
	v, err := c.Catalog.GetSetting(ctx, repoVerifySchedKey(repoID))
	var s VerifySchedule
	if err != nil || v == "" || json.Unmarshal([]byte(v), &s) != nil {
		return VerifySchedule{}
	}
	return s
}

// SetVerifySchedule saves when the repository verifies itself; "" turns it off.
func (c *Controller) SetVerifySchedule(ctx context.Context, repoID, expr string) error {
	if _, err := c.Catalog.Repository(ctx, repoID); err != nil {
		return err
	}
	s := VerifySchedule{Cron: strings.TrimSpace(expr), Since: time.Now()}
	if s.Cron == "" {
		return c.Catalog.SetSetting(ctx, repoVerifySchedKey(repoID), "")
	}
	sched, err := cron.ParseStandard(s.Cron)
	if err != nil {
		return fmt.Errorf("the schedule %q is not a valid cron expression: %w", s.Cron, err)
	}
	if sched.Next(s.Since).IsZero() {
		return fmt.Errorf("the schedule %q never comes", s.Cron)
	}
	if s.Cron == c.VerifySchedule(ctx, repoID).Cron {
		return nil
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return c.Catalog.SetSetting(ctx, repoVerifySchedKey(repoID), string(b))
}

// next is when the verify after last is due, zero when the schedule is off,
// and which attempt it is. last is nil before the first. Any verify counts,
// however it was started; missed times collapse into one.
func (s VerifySchedule) next(last *catalog.VerifyRun) (due time.Time, attempt int) {
	if s.Cron == "" {
		return time.Time{}, 0
	}
	from, again := s.Since, time.Time{}
	attempt = 1
	if last != nil && last.StartedAt.After(s.Since) {
		from = last.StartedAt
		if last.Trigger == "schedule" && last.Ended == catalog.VerifyUnable && last.Attempt < verifyAttempts {
			attempt, again = last.Attempt+1, last.FinishedAt.Add(verifyAgain)
		}
	}
	due, err := nextRun(s.Cron, from)
	if err != nil {
		return time.Time{}, 0
	}
	if !again.IsZero() && (due.IsZero() || again.Before(due)) {
		due = again
	}
	return due, attempt
}

// nextVerify is next for a repository, from its records.
func (c *Controller) nextVerify(ctx context.Context, repoID string) (due time.Time, attempt int, err error) {
	s := c.VerifySchedule(ctx, repoID)
	if s.Cron == "" {
		return time.Time{}, 0, nil
	}
	runs, err := c.Catalog.ListVerifyRuns(ctx, repoID, 1)
	if err != nil {
		return time.Time{}, 0, err
	}
	var last *catalog.VerifyRun
	if len(runs) > 0 {
		last = &runs[0]
	}
	due, attempt = s.next(last)
	return due, attempt, nil
}

// startVerifies starts the verify of every repository that is due. One that is
// already being verified, wiped or moved waits for a later tick.
func (c *Controller) startVerifies(ctx context.Context, now time.Time) {
	repos, err := c.Catalog.ListRepositories(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("scheduler: list repositories", "err", err)
		}
		return
	}
	for _, r := range repos {
		if r.InitializedAt.IsZero() || c.IsRunning(repoVerifyKey(r.ID)) || c.IsRunning(repoWipeKey(r.ID)) {
			continue
		}
		due, attempt, err := c.nextVerify(ctx, r.ID)
		if err != nil {
			slog.Error("scheduler: next verify", "repo", r.ID, "err", err)
			continue
		}
		if due.IsZero() || now.Before(due) {
			continue
		}
		go func() {
			if _, err := c.verifyRepository(context.WithoutCancel(ctx), r.ID, false, "schedule", attempt); err != nil && !errors.Is(err, ErrRunning) {
				slog.Error("scheduled verify", "repo", r.ID, "err", err)
			}
		}()
	}
}

// verifySlots lists the next scheduled verify of every repository, for the
// Schedule page. They are kept apart from maintenance because jobs need not
// make room for them.
func (c *Controller) verifySlots(ctx context.Context, now time.Time) ([]maintSlot, error) {
	repos, err := c.Catalog.ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	var out []maintSlot
	for _, r := range repos {
		due, _, err := c.nextVerify(ctx, r.ID)
		if err != nil {
			return nil, err
		}
		if due.IsZero() || r.InitializedAt.IsZero() || c.IsRunning(repoVerifyKey(r.ID)) {
			continue
		}
		at, err := c.verifyPlace(ctx, r)
		if err != nil {
			continue // nobody can run it; the run itself reports that
		}
		runs, err := c.Catalog.ListVerifyRuns(ctx, r.ID, 10)
		if err != nil {
			return nil, err
		}
		s := maintSlot{Repo: r.Name, Agent: at.Name, Start: due, Dur: overlapDefault, Guess: true, Verify: true}
		if due.Before(now) {
			s.Start = now
		}
		for _, v := range runs {
			if v.Status == "ok" && v.Kind == catalog.VerifyChecksums {
				s.Dur, s.Guess = max(v.Took(), overlapMin), false
				break
			}
		}
		out = append(out, s)
	}
	return out, nil
}
