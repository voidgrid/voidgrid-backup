package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/voidgrid/voidgrid-backup/internal/catalog"
	"github.com/voidgrid/voidgrid-backup/internal/repocfg"
)

// recordsMatch compares the recorded packs with the repository's directory.
func recordsMatch(t *testing.T, c *Controller, repoID, dir string) int {
	t.Helper()
	recs, err := c.Catalog.PackRecords(context.Background(), repoID)
	if err != nil {
		t.Fatal(err)
	}
	stored := 0
	if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		id, whole := strings.CutSuffix(strings.ReplaceAll(rel, string(filepath.Separator), ""), ".f")
		if !whole || (id[0] != 'p' && id[0] != 'q') {
			return nil
		}
		stored++
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		if r := recs[id]; r.Size != int64(len(b)) || !bytes.Equal(r.SHA256, sum[:]) || r.Origin != catalog.PackUploaded || r.RecordedAt.IsZero() {
			t.Errorf("the record of %s does not match the stored file: %+v", id, r)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if stored == 0 || stored != len(recs) {
		t.Errorf("%d packs recorded, %d stored", len(recs), stored)
	}
	return stored
}

func TestPackChecksumsReachTheCatalog(t *testing.T) {
	ctx := context.Background()
	c, job, src := setupJob(t)
	repo, err := c.Catalog.Repository(ctx, job.RepositoryID)
	if err != nil {
		t.Fatal(err)
	}
	dir := repo.Config.Filesystem.Path
	backup := func() {
		t.Helper()
		b := make([]byte, 1<<20)
		rand.Read(b)
		if err := os.WriteFile(filepath.Join(src, "data"), b, 0o644); err != nil {
			t.Fatal(err)
		}
		if run, err := c.RunJob(ctx, job.ID, "manual"); err != nil || run.Status != catalog.RunSuccess {
			t.Fatalf("%+v %v", run, err)
		}
	}
	backup()
	first := recordsMatch(t, c, repo.ID, dir)

	if _, err := c.MaintainRepository(ctx, repo.ID); err != nil {
		t.Fatal(err)
	}
	recordsMatch(t, c, repo.ID, dir)

	backup()
	if n := recordsMatch(t, c, repo.ID, dir); n <= first {
		t.Errorf("%d packs after the second backup, %d after the first", n, first)
	}
	snaps, err := c.Catalog.ListSnapshots(ctx, job.ID)
	if err != nil || len(snaps) != 2 {
		t.Fatalf("%d snapshots, %v", len(snaps), err)
	}
	if err := c.DeleteSnapshot(ctx, job.ID, snaps[0].ID); err != nil {
		t.Fatal(err)
	}
	recordsMatch(t, c, repo.ID, dir)

	srv := httptest.NewServer(NewHandler(c))
	defer srv.Close()
	get(t, authedClient(t, c, srv), srv.URL+"/repositories", "recorded for ")
}

func TestOlderAgentBacksUpWithoutChecksums(t *testing.T) {
	ctx := context.Background()
	a, addr := startAgent(t, t.TempDir())
	features := a.Features
	a.Features = []string{archiveFeature}
	c := newController(t)
	ag, err := enrollTestAgent(t, c, a, "box", addr)
	if err != nil {
		t.Fatal(err)
	}
	dir, src := filepath.Join(t.TempDir(), "repo"), t.TempDir()
	repo, _, err := c.AddRepository(ctx, "r", fsRepoConfig(dir, 0, 0), "pw", ag.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	job, err := c.AddJob(ctx, JobInput{Name: "j", AgentID: ag.ID, RepositoryID: repo.ID, Paths: []string{src}, Keep: catalog.DefaultRetention, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	run := func() {
		t.Helper()
		if run, err := c.RunJob(ctx, job.ID, "manual"); err != nil || run.Status != catalog.RunSuccess {
			t.Fatalf("%+v %v", run, err)
		}
	}
	run()
	if n, err := c.Catalog.CountPackRecords(ctx, repo.ID); err != nil || n != 0 {
		t.Fatalf("%d records %v", n, err)
	}
	// What was not collected is collected the next time.
	a.Features = features
	run()
	recordsMatch(t, c, repo.ID, dir)
}

func TestServerCollectsItsOwnChecksums(t *testing.T) {
	ctx := context.Background()
	c, _, _ := setupJob(t)
	withServerEngine(t, c)
	dir := filepath.Join(t.TempDir(), "repo")
	repo, _, err := c.AddRepository(ctx, "srv", fsRepoConfig(dir, 0, 0), "pw", ServerHost)
	if err != nil {
		t.Fatal(err)
	}
	// A batch handed out whose acknowledgement was lost is saved once.
	batch, taken, _, err := c.Engine.TakePackRecords(repo.ID, 0, 100)
	if err != nil || batch == "" || len(taken) == 0 {
		t.Fatalf("%q %d %v", batch, len(taken), err)
	}
	c.collectPackRecords(ctx, repo.ID, serverAsAgent)
	if n := recordsMatch(t, c, repo.ID, dir); n != len(taken) {
		t.Errorf("%d recorded, %d noted", n, len(taken))
	}
	if _, err := c.MaintainRepository(ctx, repo.ID); err != nil {
		t.Fatal(err)
	}
	recordsMatch(t, c, repo.ID, dir)
}

func TestPackRecordsGoWithTheirPackAndRepository(t *testing.T) {
	ctx := context.Background()
	c := newController(t)
	if err := c.Catalog.AddRepository(ctx, catalog.Repository{ID: "r", Name: "r", Config: repocfg.Config{Kind: repocfg.KindFilesystem}}); err != nil {
		t.Fatal(err)
	}
	put := func(id string) catalog.PackChange {
		return catalog.PackChange{PackRecord: catalog.PackRecord{ID: id, Size: 1, SHA256: []byte{1}, MD5: []byte{2}, Origin: catalog.PackUploaded}}
	}
	gone := catalog.PackChange{Deleted: true, PackRecord: catalog.PackRecord{ID: "p1"}}
	for range 2 { // saving the same batch again changes nothing
		if err := c.Catalog.ApplyPackChanges(ctx, "r", []catalog.PackChange{put("p1"), put("p2"), gone}); err != nil {
			t.Fatal(err)
		}
		if n, err := c.Catalog.CountPackRecords(ctx, "r"); err != nil || n != 1 {
			t.Fatalf("%d records %v", n, err)
		}
	}
	if err := c.Catalog.DeleteRepository(ctx, "r"); err != nil {
		t.Fatal(err)
	}
	if n, err := c.Catalog.CountPackRecords(ctx, "r"); err != nil || n != 0 {
		t.Errorf("%d records left %v", n, err)
	}
}
