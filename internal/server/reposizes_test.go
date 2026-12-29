package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/voidgrid/voidgrid-backup/internal/catalog"
	"github.com/voidgrid/voidgrid-backup/internal/repocfg"
	"github.com/voidgrid/voidgrid-backup/internal/tidy"
)

func fsRepoConfig(dir string, chunk, pack int) repocfg.Config {
	return repocfg.Config{Kind: repocfg.KindFilesystem, ChunkKiB: chunk, PackMiB: pack,
		Filesystem: &repocfg.Filesystem{Path: dir, ServerPath: dir}}
}

func TestRepositorySizesAreRecorded(t *testing.T) {
	ctx := context.Background()
	c, job, _ := setupJob(t)
	withServerEngine(t, c)
	for i, on := range []string{job.AgentID, ServerHost} {
		name := []string{"by-agent", "by-server"}[i]
		dir := filepath.Join(t.TempDir(), "repo")
		repo, _, err := c.AddRepository(ctx, name, fsRepoConfig(dir, 1024, 60), "pw", on)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		saved, err := c.Catalog.Repository(ctx, repo.ID)
		if err != nil || saved.Config.ChunkKiB != 1024 || saved.Config.PackMiB != 60 {
			t.Fatalf("%s: saved %+v %v", name, saved.Config, err)
		}

		// Connecting to it with another choice records its own sizes.
		if err := c.Catalog.DeleteRepository(ctx, repo.ID); err != nil {
			t.Fatal(err)
		}
		again, _, err := c.AddRepository(ctx, name, fsRepoConfig(dir, 0, 0), "pw", on)
		if err != nil || again.Config.ChunkKiB != 1024 || again.Config.PackMiB != 60 {
			t.Fatalf("%s: connected %+v %v", name, again.Config, err)
		}
	}
}

func TestOlderAgentCreatesOnlyDefaultSizes(t *testing.T) {
	ctx := context.Background()
	a, addr := startAgent(t, t.TempDir())
	a.Features = []string{archiveFeature, verifyPacksFeature}
	c := newController(t)
	ag, err := enrollTestAgent(t, c, a, "box", addr)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "repo")
	if _, _, err := c.AddRepository(ctx, "r", fsRepoConfig(dir, 4096, 40), "pw", ag.ID); err == nil || !strings.Contains(err.Error(), "upgrade this agent first") {
		t.Fatalf("an older agent was asked for other sizes: %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("something was created: %v", err)
	}
	if _, err := c.Catalog.RepositoryByName(ctx, "r"); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("a refused repository left a record: %v", err)
	}
	if _, _, err := c.AddRepository(ctx, "r", fsRepoConfig(dir, 4096, 20), "pw", ag.ID); err != nil {
		t.Fatalf("the default sizes: %v", err)
	}
}

func TestRepositorySizesThroughTheForm(t *testing.T) {
	ctx := context.Background()
	c, _, _ := setupJob(t)
	withServerEngine(t, c)
	srv := httptest.NewServer(NewHandler(c))
	defer srv.Close()
	client := authedClient(t, c, srv)

	page := get(t, client, srv.URL+"/repositories", "Add a repository")
	for _, want := range []string{`<option value="4096" selected>4 MiB (default)`, `<option value="20" selected>20 MiB (default)`, `>512 KiB</option>`} {
		if !strings.Contains(page, want) {
			t.Errorf("the add form lacks %q", want)
		}
	}

	dir := filepath.Join(t.TempDir(), "repo")
	form := url.Values{"name": {"sized"}, "kind": {"filesystem"}, "agent": {ServerHost}, "password": {"pw"},
		"fs_path": {dir}, "fs_server_path": {dir}, "chunk_kib": {"2048"}, "pack_mib": {"40"}}

	// A mistake elsewhere in the form keeps the choice.
	bad := url.Values{}
	for k, v := range form {
		bad[k] = v
	}
	bad.Set("fs_path", "relative")
	code, body := postPage(t, client, srv.URL+"/repositories", bad)
	if !strings.Contains(body, `<option value="2048" selected>`) || !strings.Contains(body, `<option value="40" selected>`) {
		t.Errorf("the form lost the chosen sizes (status %d)", code)
	}

	for field, v := range map[string]string{"chunk_kib": "128", "pack_mib": "many"} {
		odd := url.Values{}
		for k, v := range form {
			odd[k] = v
		}
		odd.Set(field, v)
		if code, body := postPage(t, client, srv.URL+"/repositories", odd); code != http.StatusBadRequest {
			t.Errorf("%s=%s: status %d\n%s", field, v, code, body)
		}
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused form created something: %v", err)
	}

	post(t, client, srv.URL+"/repositories", form)
	repo, err := c.Catalog.RepositoryByName(ctx, "sized")
	if err != nil || repo.Config.ChunkKiB != 2048 || repo.Config.PackMiB != 40 {
		t.Fatalf("%+v %v", repo.Config, err)
	}
	get(t, client, srv.URL+"/repositories", "2 MiB chunks, 40 MiB packs")

	// Editing cannot change them, whatever is sent.
	postPage(t, client, srv.URL+"/repositories/"+repo.ID+"/edit",
		url.Values{"on": {ServerHost}, "fs_path": {dir}, "chunk_kib": {"4096"}, "pack_mib": {"20"}})
	if got, err := c.Catalog.Repository(ctx, repo.ID); err != nil || got.Config.ChunkKiB != 2048 || got.Config.PackMiB != 40 {
		t.Fatalf("an edit changed the sizes: %+v %v", got.Config, err)
	}

	// Connecting to it again with the defaults says that it keeps its own.
	if err := c.Catalog.DeleteRepository(ctx, repo.ID); err != nil {
		t.Fatal(err)
	}
	form.Set("chunk_kib", "4096")
	form.Set("pack_mib", "20")
	if _, body := postPage(t, client, srv.URL+"/repositories", form); !strings.Contains(body, "keeps the sizes it was created with: 2 MiB chunks, 40 MiB packs") {
		t.Error("the page does not say that the repository keeps its own sizes")
	}
}

func TestBackupRecordsTheSizesOfAnOlderRepository(t *testing.T) {
	ctx := context.Background()
	c, job, _ := setupJob(t)
	repo, err := c.Catalog.Repository(ctx, job.RepositoryID)
	if err != nil {
		t.Fatal(err)
	}
	// As a repository from before the sizes were recorded.
	old := repo.Config
	old.ChunkKiB, old.PackMiB = 0, 0
	if err := c.Catalog.UpdateRepositoryConfig(ctx, repo.ID, old); err != nil {
		t.Fatal(err)
	}
	if run, err := c.RunJob(ctx, job.ID, "manual"); err != nil || run.Status != catalog.RunSuccess {
		t.Fatalf("backup: %+v %v", run, err)
	}
	got, err := c.Catalog.Repository(ctx, repo.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := old
	want.ChunkKiB, want.PackMiB = 4096, 20
	if !reflect.DeepEqual(got.Config, want) {
		t.Fatalf("config after the backup: %+v, want %+v", got.Config, want)
	}
	if got.Config.Fingerprint() != old.Fingerprint() {
		t.Error("the agent would connect again")
	}
	// Sizes that are recorded are left alone.
	if err := c.Catalog.RecordRepositorySizes(ctx, repo.ID, 512, 60); err != nil {
		t.Fatal(err)
	}
	if got, _ := c.Catalog.Repository(ctx, repo.ID); got.Config.ChunkKiB != 4096 || got.Config.PackMiB != 20 {
		t.Errorf("recorded sizes were replaced: %+v", got.Config)
	}
}

// postPage submits a form as the browser does and returns the page it ends on.
func postPage(t *testing.T, client *http.Client, u string, form url.Values) (int, string) {
	t.Helper()
	req, err := http.NewRequest("POST", u, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer tidy.Close(resp.Body)
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}
