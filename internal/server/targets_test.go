package server

import (
	"context"
	"errors"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/voidgrid/voidgrid-backup/internal/catalog"
	"github.com/voidgrid/voidgrid-backup/internal/costs"
)

// secondRepo adds another repository for the job's agent.
func secondRepo(t *testing.T, c *Controller, job catalog.Job, name string) (catalog.Repository, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	r, _, err := c.AddRepository(context.Background(), name, fsRepoConfig(dir, 0, 0), "", job.AgentID)
	if err != nil {
		t.Fatal(err)
	}
	return r, dir
}

func addTarget(t *testing.T, c *Controller, job catalog.Job, repo catalog.Repository, schedule string) catalog.Job {
	t.Helper()
	j, err := c.AddTarget(context.Background(), job.ID, TargetInput{RepositoryID: repo.ID, Schedule: schedule, Keep: catalog.Retention{Latest: 3}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func backupOK(t *testing.T, c *Controller, id string) catalog.Run {
	t.Helper()
	run, err := c.RunJob(context.Background(), id, "manual")
	if err != nil || run.Status != catalog.RunSuccess {
		t.Fatalf("backup: %+v %v", run, err)
	}
	return run
}

func TestTargetsBackUpSeparately(t *testing.T) {
	ctx := context.Background()
	c, job, src := setupJob(t)
	repo, dir := secondRepo(t, c, job, "offsite")
	far := addTarget(t, c, job, repo, "0 5 * * *")
	if far.Name != "docs (offsite)" || far.CopyOf != job.ID || !slices.Equal(far.Paths, job.Paths) || !slices.Equal(far.Excludes, job.Excludes) {
		t.Fatalf("%+v", far)
	}
	if next, err := NextRun(ctx, c.Catalog, far); err != nil || !next.After(time.Now()) {
		t.Errorf("a new target is due at once: %v %v", next, err)
	}
	backupOK(t, c, job.ID)
	if snaps, _ := c.Snapshots(ctx, far.ID); len(snaps) != 0 {
		t.Error("the main job's backup is listed for the other target")
	}
	backupOK(t, c, far.ID)

	// One target down does not stop the other.
	if err := os.Rename(dir, dir+".gone"); err != nil {
		t.Fatal(err)
	}
	if run, err := c.RunJob(ctx, far.ID, "manual"); err != nil || run.Status != catalog.RunFailed {
		t.Errorf("a target without its storage: %+v %v", run, err)
	}
	backupOK(t, c, job.ID)
	if err := os.Rename(dir+".gone", dir); err != nil {
		t.Fatal(err)
	}

	// Each copy restores by itself.
	for _, id := range []string{job.ID, far.ID} {
		snaps, err := c.Snapshots(ctx, id)
		if err != nil || len(snaps) == 0 {
			t.Fatal(snaps, err)
		}
		out := filepath.Join(t.TempDir(), "out")
		if run, err := c.Restore(ctx, id, "", snaps[0].ID, "", out, false); err != nil || run.Status != catalog.RunSuccess {
			t.Fatalf("restore: %+v %v", run, err)
		}
		want, _ := os.ReadFile(filepath.Join(src, "docs", "note.txt"))
		if got, err := os.ReadFile(filepath.Join(out, "docs", "note.txt")); err != nil || string(got) != string(want) || len(got) == 0 {
			t.Errorf("restored %q %v", got, err)
		}
	}
}

func TestTargetRefusals(t *testing.T) {
	ctx := context.Background()
	c, job, _ := setupJob(t)
	repo, _ := secondRepo(t, c, job, "offsite")
	in := TargetInput{RepositoryID: job.RepositoryID, Keep: catalog.DefaultRetention}
	if _, err := c.AddTarget(ctx, job.ID, in); err == nil {
		t.Error("the same repository twice")
	}
	in.RepositoryID = "nope"
	if _, err := c.AddTarget(ctx, job.ID, in); err == nil {
		t.Error("a repository that is not there")
	}
	in.RepositoryID = repo.ID
	in.Schedule = "whenever"
	if _, err := c.AddTarget(ctx, job.ID, in); err == nil {
		t.Error("a bad schedule")
	}
	far := addTarget(t, c, job, repo, "")
	in.Schedule = ""
	if _, err := c.AddTarget(ctx, far.ID, in); err == nil {
		t.Error("the same repository again, through the other target")
	}
	third, _ := secondRepo(t, c, job, "third")
	in.RepositoryID = third.ID
	if j, err := c.AddTarget(ctx, far.ID, in); err != nil || j.CopyOf != job.ID {
		t.Errorf("added on the other target's page: %+v %v", j, err)
	}
	if _, err := c.DeleteJob(ctx, job.ID, false); err == nil || !strings.Contains(err.Error(), "docs (offsite)") {
		t.Errorf("the main job was deleted from under its targets: %v", err)
	}
	if err := c.RemoveRepository(ctx, repo.ID); err == nil {
		t.Error("a repository in use as a target was removed")
	}
	if _, err := c.DeleteJob(ctx, far.ID, false); err != nil {
		t.Error(err)
	}
}

func TestEditingReachesAllTargets(t *testing.T) {
	ctx := context.Background()
	c, job, src := setupJob(t)
	repo, _ := secondRepo(t, c, job, "offsite")
	far := addTarget(t, c, job, repo, "0 5 * * *")
	in := JobInput{Name: "papers", Paths: []string{src + "/docs"}, Excludes: []string{"*.bak"}, Schedule: "0 1 * * *", Keep: catalog.Retention{Latest: 9}}
	if _, err := c.UpdateJob(ctx, job.ID, in); err != nil {
		t.Fatal(err)
	}
	got, err := c.Catalog.Job(ctx, far.ID)
	if err != nil || got.Name != "papers (offsite)" || !slices.Equal(got.Paths, []string{src + "/docs"}) || !slices.Equal(got.Excludes, []string{"*.bak"}) {
		t.Errorf("%+v %v", got, err)
	}
	if got.Schedule != "0 5 * * *" || got.Keep.Latest != 3 || !got.Enabled {
		t.Errorf("the target's own settings changed: %+v", got)
	}
	// Of the target only its own settings change, whatever is posted.
	if _, err := c.UpdateJob(ctx, far.ID, JobInput{Name: "x", Paths: []string{"/other"}, Schedule: "0 6 * * *", Keep: catalog.Retention{Latest: 4}}); err != nil {
		t.Fatal(err)
	}
	got, _ = c.Catalog.Job(ctx, far.ID)
	if got.Name != "papers (offsite)" || got.Paths[0] != src+"/docs" || got.Schedule != "0 6 * * *" || got.Keep.Latest != 4 || got.Enabled {
		t.Errorf("%+v", got)
	}
	c.inflight.start(far.ID)
	if _, err := c.UpdateJob(ctx, job.ID, in); !errors.Is(err, ErrRunning) {
		t.Errorf("edited while a target runs: %v", err)
	}
	c.inflight.done(far.ID)
}

func TestTargetsTakeTurns(t *testing.T) {
	ctx := context.Background()
	c, job, src := setupJob(t)
	repo, _ := secondRepo(t, c, job, "offsite")
	far := addTarget(t, c, job, repo, "")
	backupOK(t, c, job.ID)

	release, waited, err := c.takeSource(ctx, job) // as a running backup of the main job
	if err != nil || waited != 0 {
		t.Fatal(waited, err)
	}
	done := make(chan catalog.Run, 1)
	go func() {
		run, _ := c.RunJob(ctx, far.ID, "manual")
		done <- run
	}()
	waitFor(t, "the target to wait", func() bool { return strings.HasPrefix(c.JobStage(far.ID), "waiting") })
	// A restore elsewhere does not wait; one over the source would.
	snaps, _ := c.Snapshots(ctx, job.ID)
	if run, err := c.Restore(ctx, job.ID, "", snaps[0].ID, "", filepath.Join(t.TempDir(), "o"), false); err != nil || run.Status != catalog.RunSuccess {
		t.Errorf("restore: %+v %v", run, err)
	}
	for target, over := range map[string]bool{src: true, src + "/docs/": true, filepath.Dir(src): true, src + "-new": false, "/elsewhere": false} {
		if overSource(job, target) != over {
			t.Errorf("overSource(%s) is not %t", target, over)
		}
	}
	release()
	if run := <-done; run.Status != catalog.RunSuccess || run.Queued <= 0 {
		t.Errorf("after waiting: %+v", run)
	}

	// A waiting target can be cancelled, and leaves nothing held.
	release, _, _ = c.takeSource(ctx, job)
	go func() {
		run, _ := c.RunJob(ctx, far.ID, "manual")
		done <- run
	}()
	waitFor(t, "the target to wait", func() bool { return strings.HasPrefix(c.JobStage(far.ID), "waiting") })
	if err := c.CancelRun(far.ID, "someone"); err != nil {
		t.Fatal(err)
	}
	if run := <-done; run.Status != catalog.RunFailed || !strings.Contains(run.Error, "cancel") {
		t.Errorf("cancelled: %+v", run)
	}
	release()
	backupOK(t, c, far.ID)
}

func TestCopyStates(t *testing.T) {
	ctx := context.Background()
	c, job, _ := setupJob(t)
	repo, _ := secondRepo(t, c, job, "offsite")
	jobs := func() []catalog.Job {
		all, err := c.Catalog.ListJobs(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return all
	}
	if _, ok := c.copiesLine(ctx, jobs()); ok {
		t.Error("a Copies line without a second target")
	}
	far := addTarget(t, c, job, repo, "0 5 * * *")
	now := time.Now()
	states := func(at time.Time) []string {
		s, err := c.copyStates(ctx, []catalog.Job{job, far}, at)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	record := func(j catalog.Job, at time.Time, status string) {
		id, err := c.Catalog.StartRun(ctx, j.ID, "backup", "schedule", at)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Catalog.FinishRun(ctx, catalog.Run{ID: id, JobID: j.ID, Kind: "backup", Status: status, StartedAt: at, FinishedAt: at.Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	record(job, now, catalog.RunSuccess)
	if s := states(now); s[0] != copyCurrent || s[1] != copyWaiting {
		t.Errorf("new target: %v", s)
	}
	if line, ok := c.copiesLine(ctx, jobs()); !ok || line.Level != "ok" {
		t.Errorf("%+v", line)
	}
	if s := states(now.Add(72 * time.Hour)); s[1] != copyOld {
		t.Errorf("a target that never ran: %v", s)
	}
	record(far, now.Add(-100*time.Hour), catalog.RunPartial)
	record(far, now.Add(-time.Hour), catalog.RunFailed)
	if s := states(now); s[0] != copyCurrent || s[1] != copyOld {
		t.Errorf("failing for days: %v", s)
	}
	if line, _ := c.copiesLine(ctx, jobs()); line.Level != "warn" || !strings.Contains(line.Text, "docs: 1 of 2 copies current") {
		t.Errorf("%+v", line)
	}
	far.Enabled = false // by hand: compared with the newest copy
	if s := states(now); s[1] != copyCurrent {
		t.Errorf("four days behind, by hand: %v", s)
	}
	record(job, now.Add(8*24*time.Hour), catalog.RunSuccess)
	if s := states(now.Add(8 * 24 * time.Hour)); s[1] != copyOld {
		t.Errorf("twelve days behind, by hand: %v", s)
	}
}

func TestRestoreFirst(t *testing.T) {
	at := time.Now()
	row := func(age time.Duration, known bool, micros int64, cur string) targetRow {
		return targetRow{Newest: &Snapshot{Start: at.Add(-age)}, Cost: costEstimate{Known: known, Micros: micros}, price: cur}
	}
	for name, tc := range map[string]struct {
		rows []targetRow
		want int
	}{
		"nothing":                 {[]targetRow{{}, {}}, -1},
		"only one has a backup":   {[]targetRow{{}, row(0, false, 0, "")}, 1},
		"about as new, cheaper":   {[]targetRow{row(0, true, 5, "USD"), row(time.Hour, true, 0, "")}, 1},
		"cheaper but too old":     {[]targetRow{row(0, true, 5, "USD"), row(48*time.Hour, true, 0, "")}, 0},
		"unknown is not cheap":    {[]targetRow{row(0, true, 5, "USD"), row(time.Hour, false, 0, "USD")}, 0},
		"known before unknown":    {[]targetRow{row(0, false, 0, ""), row(time.Hour, true, 5, "USD")}, 1},
		"currencies not compared": {[]targetRow{row(0, true, 9, "USD"), row(time.Hour, true, 5, "EUR")}, 0},
	} {
		if got := restoreFirst(tc.rows); got != tc.want {
			t.Errorf("%s: %d", name, got)
		}
	}
}

func TestArchiveToAllTargets(t *testing.T) {
	ctx := context.Background()
	c, _, fake, job := newArchiveFixture(t)
	repo, dir := secondRepo(t, c, job, "offsite")
	far := addTarget(t, c, job, repo, "0 5 * * *")
	both := func(archived bool) {
		t.Helper()
		for _, id := range []string{job.ID, far.ID} {
			j, err := c.Catalog.Job(ctx, id)
			if err != nil || j.ArchivedAt.IsZero() == archived || (j.ArchiveSnapshot != "") != archived {
				t.Fatalf("archived is not %t: %+v %v", archived, j, err)
			}
			if !archived {
				continue
			}
			snaps, err := c.Snapshots(ctx, id)
			if err != nil || !slices.ContainsFunc(snaps, func(s Snapshot) bool { return s.ID == j.ArchiveSnapshot }) || j.Enabled {
				t.Fatalf("%+v %+v %v", j, snaps, err)
			}
		}
	}
	if run, err := c.Archive(ctx, far.ID); err != nil || run.Status != catalog.RunFailed {
		t.Errorf("archived from a further target: %+v %v", run, err)
	}

	// One target down: nothing is archived and the stack runs again.
	if err := os.Rename(dir, dir+".gone"); err != nil {
		t.Fatal(err)
	}
	if run, err := c.Archive(ctx, job.ID); err != nil || run.Status != catalog.RunFailed || !strings.Contains(run.Error, "offsite") {
		t.Fatalf("%+v %v", run, err)
	}
	both(false)
	if fake.State("app1") != "running" {
		t.Fatalf("the stack was left %s: %v", fake.State("app1"), fake.Calls())
	}
	if err := os.Rename(dir+".gone", dir); err != nil {
		t.Fatal(err)
	}

	run, err := c.Archive(ctx, job.ID)
	if err != nil || run.Status != catalog.RunSuccess || !strings.Contains(run.Summary, "2 targets") {
		t.Fatalf("%+v %v", run, err)
	}
	both(true)
	if fake.State("app1") != "exited" {
		t.Fatalf("the stack was not left stopped: %v", fake.Calls())
	}
	srv := httptest.NewServer(NewHandler(c))
	defer srv.Close()
	client := authedClient(t, c, srv)
	shows(t, client, srv.URL+"/archive", "offsite", "local")
	shows(t, client, srv.URL+"/jobs", "1 archived")
	if _, err := c.RunJob(ctx, far.ID, "manual"); !errors.Is(err, ErrArchived) {
		t.Errorf("a target of an archived job ran: %v", err)
	}
	if err := c.Unarchive(ctx, far.ID); err != nil {
		t.Fatal(err)
	}
	both(false)
}

func TestTargetPages(t *testing.T) {
	ctx := context.Background()
	c, job, _ := setupJob(t)
	repo, _ := secondRepo(t, c, job, "offsite")
	srv := httptest.NewServer(NewHandler(c))
	defer srv.Close()
	client := authedClient(t, c, srv)
	if page := get(t, client, srv.URL+"/jobs/"+job.ID, "Add a target"); strings.Contains(page, "Newest backup") {
		t.Error("a table of targets for a job with one")
	}
	if page := get(t, client, srv.URL+"/", ""); strings.Contains(page, "Copies") || strings.Contains(page, "further target") {
		t.Error("the Status page speaks of targets nobody added")
	}
	form := url.Values{"repository": {repo.ID}, "schedule": {"0 5 * * *"}, "enabled": {"on"}, "keep_latest": {"2"}, "keep_hourly": {"0"},
		"keep_daily": {"7"}, "keep_weekly": {"0"}, "keep_monthly": {"0"}, "keep_annual": {"0"}}
	postPage(t, client, srv.URL+"/jobs/"+job.ID+"/targets", form)
	copies, err := c.Catalog.JobCopies(ctx, job.ID)
	if err != nil || len(copies) != 1 || copies[0].Keep.Daily != 7 {
		t.Fatalf("%+v %v", copies, err)
	}
	postPage(t, client, srv.URL+"/jobs/"+job.ID+"/targets", form) // twice
	if copies, _ = c.Catalog.JobCopies(ctx, job.ID); len(copies) != 1 {
		t.Fatal("added twice")
	}
	backupOK(t, c, job.ID)
	account(t, c, job.RepositoryID, "disk", costs.Prices{Kind: costs.None})
	shows(t, client, srv.URL+"/jobs/"+job.ID, "Only one copy is current", "no backup yet", "use this one first", "free")
	shows(t, client, srv.URL+"/jobs/"+copies[0].ID, "This is a further target of", "Newest backup")
	shows(t, client, srv.URL+"/jobs", "another target of docs")
	shows(t, client, srv.URL+"/", "1 job · 1 further target", "1 job with several targets")
	edit := get(t, client, srv.URL+"/jobs/"+copies[0].ID+"/edit", "the main job")
	if strings.Contains(edit, `name="paths"`) || strings.Contains(edit, `name="excludes"`) || strings.Contains(edit, `name="name"`) {
		t.Error("the source can be edited on a further target")
	}
	form.Set("schedule", "0 6 * * *")
	postPage(t, client, srv.URL+"/jobs/"+copies[0].ID+"/edit", form)
	if j, _ := c.Catalog.Job(ctx, copies[0].ID); j.Schedule != "0 6 * * *" || len(j.Paths) == 0 {
		t.Errorf("%+v", j)
	}
	get(t, client, srv.URL+"/schedule", "")
}
