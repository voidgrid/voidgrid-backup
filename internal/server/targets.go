package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/voidgrid/voidgrid-backup/internal/catalog"
	"github.com/voidgrid/voidgrid-backup/internal/guard"
)

// A job can back up to several repositories, its targets. The first is the job
// itself. Each further one is a job whose CopyOf is that job: what it backs up
// always follows the main job, everything else is its own.

const (
	// targetGrace is how late a scheduled target may be before its copy counts
	// as old, and manualBehind how much older than the newest copy one without
	// a schedule may be.
	targetGrace  = 24 * time.Hour
	manualBehind = 7 * 24 * time.Hour
	// sameAge is how close two backups are for the cheaper one to be offered first.
	sameAge = 24 * time.Hour
)

// States of a target's copy.
const (
	copyCurrent  = "current"
	copyWaiting  = "no backup yet"
	copyOld      = "out of date"
	copyArchived = "archived"
)

// sourceOf is the job whose source j backs up: itself, or its main job.
func sourceOf(j catalog.Job) string {
	if j.CopyOf != "" {
		return j.CopyOf
	}
	return j.ID
}

// jobTargets lists all targets of the job that j belongs to, the main job first.
func (c *Controller) jobTargets(ctx context.Context, j catalog.Job) ([]catalog.Job, error) {
	main := j
	if j.CopyOf != "" {
		var err error
		if main, err = c.Catalog.Job(ctx, j.CopyOf); err != nil {
			return nil, fmt.Errorf("main job: %w", err)
		}
	}
	copies, err := c.Catalog.JobCopies(ctx, main.ID)
	return append([]catalog.Job{main}, copies...), err
}

// holdTargets takes the job locks of all targets, or none and ErrRunning.
func (c *Controller) holdTargets(targets []catalog.Job) (release func(), err error) {
	var held []string
	release = func() {
		for _, id := range held {
			c.inflight.done(id)
		}
	}
	for _, t := range targets {
		if !c.inflight.start(t.ID) {
			release()
			return nil, ErrRunning
		}
		held = append(held, t.ID)
	}
	return release, nil
}

// takeSource waits until no other target of the job is using its source, so
// that a stack is not started by one backup while another one reads it.
func (c *Controller) takeSource(ctx context.Context, j catalog.Job) (release func(), waited time.Duration, err error) {
	turn := c.sources.slots(sourceOf(j), 1)
	release = func() { <-turn }
	select {
	case turn <- struct{}{}:
		return release, 0, nil
	default:
	}
	was := c.JobStage(j.ID)
	c.setStage(j.ID, "waiting for another target of this job")
	defer c.setStage(j.ID, was)
	from := time.Now()
	select {
	case turn <- struct{}{}:
		return release, time.Since(from), nil
	case <-ctx.Done():
		return nil, time.Since(from), ctx.Err()
	}
}

// overSource says whether restoring to target writes where the job reads.
func overSource(j catalog.Job, target string) bool {
	target = filepath.Clean(target)
	return slices.ContainsFunc(j.Paths, func(p string) bool { return guard.Within(target, p) || guard.Within(p, target) })
}

// TargetInput is what the UI submits to add a target to a job.
type TargetInput struct {
	RepositoryID string
	Schedule     string
	Keep         catalog.Retention
	Enabled      bool
}

// AddTarget has a job back up to one more repository. Nothing is copied there:
// its first backup, at the next scheduled start, uploads everything.
func (c *Controller) AddTarget(ctx context.Context, jobID string, in TargetInput) (catalog.Job, error) {
	j, err := c.Catalog.Job(ctx, jobID)
	if err != nil {
		return catalog.Job{}, err
	}
	mainID := sourceOf(j)
	if !c.inflight.start(mainID) {
		return catalog.Job{}, ErrRunning
	}
	defer c.inflight.done(mainID)
	main, err := c.Catalog.Job(ctx, mainID)
	if err != nil {
		return catalog.Job{}, err
	}
	if !main.ArchivedAt.IsZero() {
		return catalog.Job{}, ErrArchived
	}
	targets, err := c.jobTargets(ctx, main)
	if err != nil {
		return catalog.Job{}, err
	}
	if slices.ContainsFunc(targets, func(t catalog.Job) bool { return t.RepositoryID == in.RepositoryID }) {
		return catalog.Job{}, errors.New("the job already backs up to that repository")
	}
	repo, err := c.Catalog.Repository(ctx, in.RepositoryID)
	if err != nil {
		return catalog.Job{}, fmt.Errorf("repository: %w", err)
	}
	name := main.Name + " (" + repo.Name + ")"
	for i := 2; ; i++ {
		_, err := c.Catalog.JobByName(ctx, name)
		if errors.Is(err, catalog.ErrNotFound) {
			break
		}
		if err != nil {
			return catalog.Job{}, err
		}
		name = fmt.Sprintf("%s (%s %d)", main.Name, repo.Name, i)
	}
	return c.AddJob(ctx, JobInput{Name: name, AgentID: main.AgentID, RepositoryID: repo.ID, Paths: main.Paths, Excludes: main.Excludes,
		Stack: main.Stack, VM: main.VM, Schedule: in.Schedule, Keep: in.Keep, Enabled: in.Enabled, copyOf: main.ID})
}

// targetRow is one target on a job's page.
type targetRow struct {
	jobRow
	State  string
	Newest *Snapshot // its newest complete backup
	Cost   costEstimate
	First  bool // the one to restore from first
	price  string
}

// targetRows says how each target of j's job is doing.
func (u *ui) targetRows(ctx context.Context, j catalog.Job, agents []catalog.Agent, repos []catalog.Repository) ([]targetRow, error) {
	targets, err := u.c.jobTargets(ctx, j)
	if err != nil {
		return nil, err
	}
	states, err := u.c.copyStates(ctx, targets, time.Now())
	if err != nil {
		return nil, err
	}
	rows := make([]targetRow, 0, len(targets))
	for i, t := range targets {
		row := targetRow{jobRow: u.jobRow(ctx, t, agents, repos), State: states[i]}
		snaps, err := u.c.Snapshots(ctx, t.ID)
		if err != nil {
			return nil, err
		}
		if n := slices.IndexFunc(snaps, func(s Snapshot) bool { return s.Incomplete == "" }); n >= 0 {
			row.Newest = &snaps[n]
			p := u.c.pageCost(ctx, t.RepositoryID)
			row.Cost, row.price = p.Restore(snaps[n].Bytes, snaps[n].Files), p.Account.Prices.Currency
		}
		rows = append(rows, row)
	}
	if n := restoreFirst(rows); n >= 0 && len(rows) > 1 {
		rows[n].First = true
	}
	return rows, nil
}

// restoreFirst picks the target to restore from: the newest backup, and among
// those about as new the cheapest one that is known to be cheaper.
func restoreFirst(rows []targetRow) int {
	best := -1
	for i, r := range rows {
		if r.Newest != nil && (best < 0 || r.Newest.Start.After(rows[best].Newest.Start)) {
			best = i
		}
	}
	if best < 0 {
		return -1
	}
	newest := rows[best].Newest.Start
	for i, r := range rows {
		if r.Newest != nil && newest.Sub(r.Newest.Start) <= sameAge && cheaper(r, rows[best]) {
			best = i
		}
	}
	return best
}

// cheaper compares two estimates. Currencies are never converted, and an
// unknown cost is not cheaper than anything but another unknown one.
func cheaper(a, b targetRow) bool {
	switch {
	case !a.Cost.Known:
		return false
	case !b.Cost.Known:
		return true
	case a.Cost.Micros == 0 || b.Cost.Micros == 0 || a.price == b.price:
		return a.Cost.Micros < b.Cost.Micros
	}
	return false
}

// copyStates says for each target of one job whether its copy is current.
func (c *Controller) copyStates(ctx context.Context, targets []catalog.Job, now time.Time) ([]string, error) {
	last := make([]time.Time, len(targets))
	var newest time.Time
	for i, t := range targets {
		run, err := c.Catalog.LastGoodBackup(ctx, t.ID)
		if errors.Is(err, catalog.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if last[i] = run.StartedAt; last[i].After(newest) {
			newest = last[i]
		}
	}
	out := make([]string, len(targets))
	for i, t := range targets {
		from, state := last[i], copyCurrent
		if from.IsZero() {
			from, state = t.CreatedAt, copyWaiting
			if at := scheduleChangedAt(ctx, c.Catalog, t.ID); at.After(from) {
				from = at
			}
		}
		if t.Enabled && t.Schedule != "" {
			due, err := nextRun(t.Schedule, from)
			if err != nil {
				return nil, err
			}
			if now.Sub(due) > targetGrace {
				state = copyOld
			}
		} else if !last[i].IsZero() && newest.Sub(last[i]) > manualBehind {
			state = copyOld
		}
		if !t.ArchivedAt.IsZero() {
			state = copyArchived
		}
		out[i] = state
	}
	return out, nil
}

// copiesLine is the Status page's line about jobs with several targets, false
// when there are none.
func (c *Controller) copiesLine(ctx context.Context, jobs []catalog.Job) (statusLine, bool) {
	line := statusLine{Label: "Copies", Href: "/jobs", Level: "ok"}
	groups := map[string][]catalog.Job{}
	for _, j := range jobs {
		if j.CopyOf != "" && j.ArchivedAt.IsZero() {
			groups[j.CopyOf] = append(groups[j.CopyOf], j)
		}
	}
	if len(groups) == 0 {
		return line, false
	}
	var old []string
	for _, main := range jobs {
		copies := groups[main.ID]
		if len(copies) == 0 {
			continue
		}
		targets := append([]catalog.Job{main}, copies...)
		states, err := c.copyStates(ctx, targets, time.Now())
		if err != nil {
			slog.Error("status: copies", "job", main.Name, "err", err)
			line.Level = "warn"
			old = append(old, main.Name+" could not be checked")
			continue
		}
		current, late := countCopies(states)
		if late > 0 {
			line.Level = "warn"
			old = append(old, fmt.Sprintf("%s: %d of %d copies current", main.Name, current, len(targets)))
		}
	}
	line.Text = plural(len(groups), "job") + " with several targets"
	if len(old) > 0 {
		line.Text += " · " + strings.Join(old, " · ")
	} else {
		line.Text += " · no copy out of date"
	}
	return line, true
}

func countCopies(states []string) (current, late int) {
	for _, s := range states {
		switch s {
		case copyCurrent:
			current++
		case copyOld:
			late++
		}
	}
	return current, late
}
