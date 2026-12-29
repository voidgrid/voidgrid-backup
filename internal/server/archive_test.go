package server

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/voidgrid/voidgrid-backup/internal/agent"
	"github.com/voidgrid/voidgrid-backup/internal/catalog"
	"github.com/voidgrid/voidgrid-backup/internal/docker/dockertest"
	"github.com/voidgrid/voidgrid-backup/internal/repocfg"
)

func newArchiveFixture(t *testing.T) (*Controller, *agent.Agent, *dockertest.Fake, catalog.Job) {
	t.Helper()
	ctx := context.Background()
	workdir := filepath.Join(t.TempDir(), "notes")
	if err := os.MkdirAll(workdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workdir, "docker-compose.yaml"), []byte("services: {}"), 0o644); err != nil {
		t.Fatal(err)
	}
	fake := dockertest.New(t, dockertest.ComposeContainer("app1", "notes", workdir, "app", "notes:1", "running"))
	a, addr := startAgentWithDocker(t, t.TempDir(), fake.Socket)
	c := newController(t)
	ag, err := enrollTestAgent(t, c, a, "box", addr)
	if err != nil {
		t.Fatal(err)
	}
	repo, _, err := c.AddRepository(ctx, "local", repocfg.Config{Kind: repocfg.KindFilesystem,
		Filesystem: &repocfg.Filesystem{Path: filepath.Join(t.TempDir(), "repo")}}, "pw", ag.ID)
	if err != nil {
		t.Fatal(err)
	}
	job, err := c.archiveJob(ctx, ag.ID, repo.ID, &catalog.StackConfig{Project: "notes", WorkingDir: workdir, Quiesce: "stop"})
	if err != nil {
		t.Fatal(err)
	}
	return c, a, fake, job
}

func TestArchiveStack(t *testing.T) {
	ctx := context.Background()
	c, _, fake, job := newArchiveFixture(t)

	run, err := c.Archive(ctx, job.ID)
	if err != nil || run.Status != catalog.RunSuccess {
		t.Fatalf("archive: %+v %v", run, err)
	}
	if _, err := c.Catalog.LastRun(ctx, job.ID, "check"); err == nil {
		t.Fatal("archiving verified the snapshot")
	}
	if fake.State("app1") != "exited" {
		t.Fatalf("the stack was not left stopped: %v", fake.Calls())
	}
	got, err := c.Catalog.Job(ctx, job.ID)
	if err != nil || got.ArchivedAt.IsZero() || got.Enabled {
		t.Fatalf("job: %+v %v", got, err)
	}
	snaps, err := c.Snapshots(ctx, job.ID)
	if err != nil || len(snaps) != 1 || snaps[0].ID != got.ArchiveSnapshot {
		t.Fatalf("snapshots: %+v, archived %s, %v", snaps, got.ArchiveSnapshot, err)
	}

	srv := httptest.NewServer(NewHandler(c))
	defer srv.Close()
	client := authedClient(t, c, srv)
	page := get(t, client, srv.URL+"/archive", "Archived stacks")
	for _, want := range []string{"notes", "still present", "not yet", "/jobs/" + job.ID + "/snapshots/" + got.ArchiveSnapshot, "Unarchive"} {
		if !strings.Contains(page, want) {
			t.Fatalf("archive page lacks %q:\n%s", want, page)
		}
	}
	get(t, client, srv.URL+"/jobs", "1 archived")
	picked := get(t, client, srv.URL+"/archive?agent="+job.AgentID, "left to archive")
	if strings.Contains(picked, "Stop and archive") {
		t.Fatal("an archived stack is offered for archiving again")
	}

	if _, err := c.RunJob(ctx, job.ID, "manual"); !errors.Is(err, ErrArchived) {
		t.Fatalf("backup of an archived job: %v", err)
	}
	if err := c.SetJobEnabled(ctx, job.ID, true); !errors.Is(err, ErrArchived) {
		t.Fatalf("enable: %v", err)
	}
	if err := c.SetSchedule(ctx, job.ID, "0 3 * * *"); !errors.Is(err, ErrArchived) {
		t.Fatalf("schedule: %v", err)
	}
	if err := c.DeleteSnapshot(ctx, job.ID, got.ArchiveSnapshot); err == nil {
		t.Fatal("the archived snapshot could be deleted")
	}

	if err := c.Unarchive(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	got, err = c.Catalog.Job(ctx, job.ID)
	if err != nil || !got.ArchivedAt.IsZero() || got.ArchiveSnapshot != "" || got.Enabled {
		t.Fatalf("unarchived job: %+v %v", got, err)
	}
}

func TestArchiveRefusesAnOlderAgent(t *testing.T) {
	ctx := context.Background()
	c, a, fake, job := newArchiveFixture(t)
	a.Features = nil

	run, err := c.Archive(ctx, job.ID)
	if err != nil || run.Status != catalog.RunFailed || !strings.Contains(run.Error, "upgrade this agent") {
		t.Fatalf("archive: %+v %v", run, err)
	}
	if calls := fake.Calls(); len(calls) != 0 {
		t.Fatalf("the stack was touched: %v", calls)
	}
}

func TestVerifyPercentSetting(t *testing.T) {
	ctx := context.Background()
	c := newController(t)
	if got := c.VerifyPercent(ctx, "r"); got != 5 {
		t.Fatalf("default = %d", got)
	}
	if err := c.SetVerifyPercent(ctx, "r", "25"); err != nil || c.VerifyPercent(ctx, "r") != 25 || c.VerifyPercent(ctx, "other") != 5 {
		t.Fatalf("set: %d %v", c.VerifyPercent(ctx, "r"), err)
	}
	for _, bad := range []string{"101", "-1", "some"} {
		if err := c.SetVerifyPercent(ctx, "r", bad); err == nil {
			t.Fatalf("%q was accepted", bad)
		}
	}
}

func TestVerifyOneBackup(t *testing.T) {
	ctx := context.Background()
	c, a, _, job := newArchiveFixture(t)
	if run, err := c.RunJob(ctx, job.ID, "manual"); err != nil || run.Status != catalog.RunSuccess {
		t.Fatalf("backup: %+v %v", run, err)
	}
	snaps, err := c.Snapshots(ctx, job.ID)
	if err != nil || len(snaps) != 1 {
		t.Fatalf("snapshots: %+v %v", snaps, err)
	}

	srv := httptest.NewServer(NewHandler(c))
	defer srv.Close()
	get(t, authedClient(t, c, srv), srv.URL+"/jobs/"+job.ID, "/snapshots/"+snaps[0].ID+"/verify")

	run, err := c.RunSnapshotCheck(ctx, job.ID, snaps[0].ID, false)
	if err != nil || run.Status != catalog.RunSuccess || !strings.Contains(run.Summary, " packs OK") || run.Bytes != 0 {
		t.Fatalf("check: %+v %v", run, err)
	}
	if _, err := c.RunSnapshotCheck(ctx, job.ID, "0123456789abcdef", false); err == nil {
		t.Fatal("a snapshot that is not the job's was accepted")
	}
	a.Features = []string{archiveFeature}
	run, err = c.RunSnapshotCheck(ctx, job.ID, snaps[0].ID, true)
	if err != nil || run.Status != catalog.RunFailed || !strings.Contains(run.Error, "upgrade this agent") {
		t.Fatalf("older agent: %+v %v", run, err)
	}
}
