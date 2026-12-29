package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/voidgrid/voidgrid-backup/internal/agent"
	"github.com/voidgrid/voidgrid-backup/internal/catalog"
	"github.com/voidgrid/voidgrid-backup/internal/notify"
	"github.com/voidgrid/voidgrid-backup/internal/repocfg"
	"github.com/voidgrid/voidgrid-backup/internal/s3test"
	"github.com/voidgrid/voidgrid-backup/internal/sftptest"
)

func init() { verifyRetryWait = time.Millisecond }

// packStore is the storage under a repository, as a test damages it.
type packStore interface {
	packs(t *testing.T) map[string][]byte
	put(t *testing.T, id string, b []byte) // nil deletes it
}

type dirStore string

func (d dirStore) each(t *testing.T, f func(id, path string)) {
	t.Helper()
	if err := filepath.WalkDir(string(d), func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(string(d), p)
		id, whole := strings.CutSuffix(strings.ReplaceAll(rel, string(filepath.Separator), ""), ".f")
		if whole && (id[0] == 'p' || id[0] == 'q') {
			f(id, p)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func (d dirStore) packs(t *testing.T) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	d.each(t, func(id, path string) {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		out[id] = b
	})
	return out
}

func (d dirStore) put(t *testing.T, id string, b []byte) {
	t.Helper()
	path := filepath.Join(string(d), id[:1], id[1:4], id[4:]+".f")
	d.each(t, func(have, p string) {
		if have == id {
			path = p
		}
	})
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if b != nil {
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

type s3Store struct{ *s3test.Server }

func (s s3Store) packs(*testing.T) map[string][]byte {
	out := map[string][]byte{}
	for k, b := range s.Objects() {
		if id := strings.TrimPrefix(k, "x/"); id[0] == 'p' || id[0] == 'q' {
			out[id] = b
		}
	}
	return out
}

func (s s3Store) put(_ *testing.T, id string, b []byte) { s.Put("x/"+id, b) }

type verifyFixture struct {
	c     *Controller
	a     *agent.Agent
	job   catalog.Job
	src   string
	store packStore
}

func newVerifyFixture(t *testing.T, cfg repocfg.Config, store packStore) *verifyFixture {
	t.Helper()
	ctx := context.Background()
	a, addr := startAgent(t, t.TempDir())
	a.SetParallel(3)
	c := newController(t)
	ag, err := enrollTestAgent(t, c, a, "box", addr)
	if err != nil {
		t.Fatal(err)
	}
	repo, _, err := c.AddRepository(ctx, "store", cfg, "", ag.ID)
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	job, err := c.AddJob(ctx, JobInput{Name: "docs", AgentID: ag.ID, RepositoryID: repo.ID, Paths: []string{src}, Keep: catalog.DefaultRetention, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	return &verifyFixture{c: c, a: a, job: job, src: src, store: store}
}

func (f *verifyFixture) backup(t *testing.T, name string) {
	t.Helper()
	b := make([]byte, 1<<20)
	rand.Read(b)
	if err := os.WriteFile(filepath.Join(f.src, name), b, 0o644); err != nil {
		t.Fatal(err)
	}
	if run, err := f.c.RunJob(context.Background(), f.job.ID, "manual"); err != nil || run.Status != catalog.RunSuccess {
		t.Fatalf("backup: %+v %v", run, err)
	}
}

// verify runs a verify and checks how many packs it finds bad.
func (f *verifyFixture) verify(t *testing.T, readAll bool, bad int, want ...string) catalog.VerifyRun {
	t.Helper()
	run, err := f.c.VerifyRepository(context.Background(), f.job.RepositoryID, readAll)
	if err != nil {
		t.Fatal(err)
	}
	if run.Bad != bad || (run.Status == "ok") != (bad == 0) || run.Packs == 0 || (bad == 0 && run.Error != "") {
		t.Fatalf("want %d bad packs: %+v", bad, run)
	}
	for _, w := range want {
		if !strings.Contains(run.Method+"\n"+run.Error, w) {
			t.Errorf("%q is not in %+v", w, run)
		}
	}
	return run
}

// dataPack is a pack with file contents.
func (f *verifyFixture) dataPack(t *testing.T) (string, []byte) {
	t.Helper()
	for id, b := range f.store.packs(t) {
		if id[0] == 'p' && len(b) > 1<<19 {
			return id, b
		}
	}
	t.Fatal("no data pack")
	return "", nil
}

func (f *verifyFixture) forget(t *testing.T) {
	t.Helper()
	var ids []string
	for id := range f.records(t) {
		ids = append(ids, id)
	}
	if err := f.c.Catalog.DeletePackRecords(context.Background(), f.job.RepositoryID, ids); err != nil {
		t.Fatal(err)
	}
}

func (f *verifyFixture) records(t *testing.T) map[string]catalog.PackRecord {
	t.Helper()
	recs, err := f.c.Catalog.PackRecords(context.Background(), f.job.RepositoryID)
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

func flipped(b []byte) []byte {
	b = bytes.Clone(b)
	b[len(b)/2] ^= 0xff
	return b
}

func sftpConfig(port int, key, dir string, ecc bool) repocfg.Config {
	return repocfg.Config{Kind: repocfg.KindSFTP, ECC: ecc, SFTP: &repocfg.SFTP{Host: "127.0.0.1", Port: port, User: "u", Path: dir, KeyFile: key}}
}

func s3Config(s *s3test.Server) repocfg.Config {
	return repocfg.Config{Kind: repocfg.KindS3, S3: &repocfg.S3{Endpoint: s.Endpoint, Bucket: "bucket", Prefix: "x/", Region: "us-east-1",
		AccessKeyID: "id", SecretAccessKey: "secret", Insecure: true}}
}

func same(cmd string) string { return cmd }

// Every way of verifying finds a changed, a cut-off and a deleted pack, says
// which backups use it, reports it each time, and is content once it is back.
func TestVerifyFindsBadPacks(t *testing.T) {
	bsd := func(cmd string) string {
		return `sha256() { for f; do s=$(sha256sum < "$f") && echo "SHA256 ($f) = ${s%% *}"; done; }; sha256sum() { [ $# = 0 ] && command sha256sum; }; ` + cmd
	}
	for _, tc := range []struct {
		name, method string
		cfg          func(t *testing.T) (repocfg.Config, packStore)
	}{
		{"disk", "read where they are stored", func(t *testing.T) (repocfg.Config, packStore) {
			dir := filepath.Join(t.TempDir(), "repo")
			return repocfg.Config{Kind: repocfg.KindFilesystem, ECC: true, Filesystem: &repocfg.Filesystem{Path: dir}}, dirStore(dir)
		}},
		{"commands", "server computed", func(t *testing.T) (repocfg.Config, packStore) {
			port, key := sftptest.StartShell(t, same)
			dir := filepath.Join(t.TempDir(), "it's a $repo")
			return sftpConfig(port, key, dir, true), dirStore(dir)
		}},
		{"bsd", "server computed", func(t *testing.T) (repocfg.Config, packStore) {
			port, key := sftptest.StartShell(t, bsd)
			dir := filepath.Join(t.TempDir(), "repo")
			return sftpConfig(port, key, dir, false), dirStore(dir)
		}},
		{"sftp only", "downloaded", func(t *testing.T) (repocfg.Config, packStore) {
			port, key := sftptest.Start(t)
			dir := filepath.Join(t.TempDir(), "repo")
			return sftpConfig(port, key, dir, true), dirStore(dir)
		}},
		{"s3", "provider's checksums with those from the upload", func(t *testing.T) (repocfg.Config, packStore) {
			s := s3test.Start(t, s3test.MD5)
			return s3Config(s), s3Store{s}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, store := tc.cfg(t)
			f := newVerifyFixture(t, cfg, store)
			if err := f.c.SetVerifyPercent(context.Background(), f.job.RepositoryID, "100"); err != nil {
				t.Fatal(err)
			}
			f.backup(t, "a")
			f.backup(t, "b")
			if run := f.verify(t, false, 0, tc.method); run.Unconfirmed != 0 || run.Packs != len(store.packs(t)) {
				t.Fatalf("%+v, %d packs stored", run, len(store.packs(t)))
			}
			id, b := f.dataPack(t)

			store.put(t, id, flipped(b))
			what := "checksum"
			if !cfg.ECC {
				what = "unreadable"
			}
			f.verify(t, false, 1, id, what, "Affected backups:", "box "+f.src)
			f.verify(t, false, 1, id)
			f.verify(t, true, 1, id)
			store.put(t, id, b[:len(b)-1000])
			f.verify(t, false, 1, id, "wrong size")
			store.put(t, id, nil)
			f.verify(t, false, 1, id, "missing", "box "+f.src)
			store.put(t, id, b)
			f.verify(t, false, 0)
			f.verify(t, true, 0, "test restored")
		})
	}
}

// Packs from before checksums were recorded get the storage's, are not
// confirmed until they are read, and are watched for changes from then on.
func TestVerifyPacksWithoutRecords(t *testing.T) {
	port, key := sftptest.StartShell(t, same)
	dir := filepath.Join(t.TempDir(), "repo")
	f := newVerifyFixture(t, sftpConfig(port, key, dir, false), dirStore(dir))
	f.backup(t, "a")
	f.forget(t)
	id, b := f.dataPack(t)

	run := f.verify(t, false, 0)
	if run.Unconfirmed != run.Packs || run.BytesRead != 0 {
		t.Fatalf("%+v", run)
	}
	f.store.put(t, id, flipped(b))
	f.verify(t, false, 1, id)
	f.store.put(t, id, b)
	f.verify(t, false, 0)
	if run = f.verify(t, true, 0); run.Unconfirmed != 0 || run.BytesRead < run.Bytes {
		t.Fatalf("after reading everything: %+v", run)
	}
	for id, stored := range f.store.packs(t) {
		sum := sha256.Sum256(stored)
		if r := f.records(t)[id]; r.Origin != catalog.PackRead || r.ReadAt.IsZero() || !bytes.Equal(r.SHA256, sum[:]) || len(r.MD5) != 16 {
			t.Errorf("%s: %+v", id, r)
		}
	}

	// Damaged before it was ever seen: reading finds it, checksums alone keep
	// reporting it, and a repaired pack is good again.
	f.forget(t)
	f.store.put(t, id, flipped(b))
	f.verify(t, false, 0)
	f.verify(t, true, 1, id, "unreadable")
	f.verify(t, false, 1, id)
	f.store.put(t, id, b)
	f.verify(t, false, 0)
}

// A record of a pack that is gone and not needed is dropped.
func TestVerifyDropsOldRecords(t *testing.T) {
	c, job, _ := setupJob(t)
	ctx := context.Background()
	if _, err := c.RunJob(ctx, job.ID, "manual"); err != nil {
		t.Fatal(err)
	}
	old := catalog.PackChange{PackRecord: catalog.PackRecord{ID: "pold", Size: 1, SHA256: []byte("x"), MD5: []byte("x"), Origin: catalog.PackUploaded, RecordedAt: time.Now()}}
	if err := c.Catalog.ApplyPackChanges(ctx, job.RepositoryID, []catalog.PackChange{old}); err != nil {
		t.Fatal(err)
	}
	run, err := c.VerifyRepository(ctx, job.RepositoryID, false)
	if err != nil || run.Status != "ok" {
		t.Fatalf("%+v %v", run, err)
	}
	recs, err := c.Catalog.PackRecords(ctx, job.RepositoryID)
	if _, there := recs["pold"]; err != nil || there || len(recs) != run.Packs {
		t.Fatalf("%v %v", recs, err)
	}
}

// A server whose checksums are wrong or unusable is not taken for damage.
func TestVerifyDistrustsOddCommands(t *testing.T) {
	small := `case "$*" in *kopia.repository.f*) command sha256sum "$@";; *) `
	for name, tc := range map[string]struct{ shell, method string }{
		"always wrong":     {`echo ` + strings.Repeat("0", 64) + `  /repo/kopia.repository.f; exit 0; `, "downloaded"},
		"chatter":          {`echo Welcome; exit 0; `, "downloaded"},
		"refused":          {`echo no commands here >&2; exit 1; `, "no commands here"},
		"wrong for packs":  {`sha256sum() { ` + small + `for f; do echo ` + strings.Repeat("0", 64) + `"  $f"; done;; esac; }; `, "server computed"},
		"silent for packs": {`sha256sum() { ` + small + `:;; esac; }; `, "server computed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			port, key := sftptest.StartShell(t, func(cmd string) string { return tc.shell + cmd })
			dir := filepath.Join(t.TempDir(), "repo")
			f := newVerifyFixture(t, sftpConfig(port, key, dir, false), dirStore(dir))
			f.backup(t, "a")
			f.verify(t, false, 0, tc.method)
			id, b := f.dataPack(t)
			f.store.put(t, id, flipped(b))
			if err := f.c.SetVerifyPercent(context.Background(), f.job.RepositoryID, "100"); err != nil {
				t.Fatal(err)
			}
			f.verify(t, false, 1, id)
		})
	}
}

// Commands that see another path than SFTP does work once that path is set.
func TestVerifyPathOverSSH(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	port, key := sftptest.StartShell(t, func(cmd string) string { return "cd " + root + " && " + cmd })
	dir := filepath.Join(root, "repo")
	cfg := sftpConfig(port, key, dir, false)
	cfg.SFTP.ShellPath = "/nowhere"
	f := newVerifyFixture(t, cfg, dirStore(dir))
	f.backup(t, "a")
	if run := f.verify(t, false, 0, "downloaded"); !run.Sampled {
		t.Fatalf("%+v", run)
	}
	p := "repo"
	if _, err := f.c.EditRepository(ctx, f.job.RepositoryID, RepoEdit{SFTPShellPath: &p}); err != nil {
		t.Fatal(err)
	}
	if run := f.verify(t, false, 0, "server computed"); run.Sampled {
		t.Fatalf("%+v", run)
	}
}

// Downloading a share gets through every pack in the end.
func TestVerifyShareRotates(t *testing.T) {
	port, key := sftptest.Start(t)
	dir := filepath.Join(t.TempDir(), "repo")
	f := newVerifyFixture(t, sftpConfig(port, key, dir, false), dirStore(dir))
	for i := range 5 {
		f.backup(t, strconv.Itoa(i))
	}
	f.forget(t)
	if err := f.c.SetVerifyPercent(context.Background(), f.job.RepositoryID, "25"); err != nil {
		t.Fatal(err)
	}
	packs := len(f.store.packs(t))
	for i := 1; ; i++ {
		run := f.verify(t, false, 0, "downloaded")
		if i == 1 && (run.Unconfirmed == 0 || run.BytesRead*2 > run.Bytes) {
			t.Fatalf("the first read too much: %+v", run)
		}
		if run.Unconfirmed == 0 {
			break
		}
		if i == packs {
			t.Fatalf("%d packs not read after %d verifies", run.Unconfirmed, i)
		}
	}
	// Then again, the longest unread first.
	oldest := func() time.Time {
		var first time.Time
		for _, r := range f.records(t) {
			if first.IsZero() || r.ReadAt.Before(first) {
				first = r.ReadAt
			}
		}
		return first
	}
	before := oldest()
	f.verify(t, false, 0)
	if !oldest().After(before) {
		t.Error("the packs unread for longest were not read")
	}
}

func TestVerifyS3ETags(t *testing.T) {
	other := func(b []byte) string { return s3test.MD5(append([]byte("key"), b...)) }
	t.Run("not MD5", func(t *testing.T) {
		s := s3test.Start(t, other)
		f := newVerifyFixture(t, s3Config(s), s3Store{s})
		f.backup(t, "a")
		reads := s.PackReads()
		f.verify(t, false, 0, "are not MD5")
		f.verify(t, false, 0)
		if s.PackReads() != reads {
			t.Error("packs were downloaded")
		}
		id, b := f.dataPack(t)
		f.store.put(t, id, flipped(b))
		f.verify(t, false, 1, id)
	})
	t.Run("no longer MD5", func(t *testing.T) {
		s := s3test.Start(t, s3test.MD5)
		f := newVerifyFixture(t, s3Config(s), s3Store{s})
		f.backup(t, "a")
		s.SetETag(other) // as when the bucket's encryption is changed
		f.backup(t, "b")
		if run := f.verify(t, false, 0); run.BytesRead == 0 {
			t.Fatalf("the differing packs were not read: %+v", run)
		}
		if run := f.verify(t, false, 0); run.BytesRead != 0 {
			t.Fatalf("they were read again: %+v", run)
		}
	})
	t.Run("without records", func(t *testing.T) {
		s := s3test.Start(t, s3test.MD5)
		f := newVerifyFixture(t, s3Config(s), s3Store{s})
		f.backup(t, "a")
		f.forget(t)
		if run := f.verify(t, false, 0, "reported first"); run.Unconfirmed != run.Packs {
			t.Fatalf("%+v", run)
		}
		id, b := f.dataPack(t)
		f.store.put(t, id, flipped(b))
		f.verify(t, false, 1, id)
	})
}

// Backups and maintenance that go on meanwhile raise no alarm.
func TestVerifyBesideBackups(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "repo")
	f := newVerifyFixture(t, repocfg.Config{Kind: repocfg.KindFilesystem, Filesystem: &repocfg.Filesystem{Path: dir}}, dirStore(dir))
	f.backup(t, "a")
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			b := make([]byte, 1<<20)
			rand.Read(b)
			if err := os.WriteFile(filepath.Join(f.src, "a"), b, 0o644); err != nil {
				t.Error(err)
			}
			if run, err := f.c.RunJob(ctx, f.job.ID, "manual"); err != nil || run.Status != catalog.RunSuccess {
				t.Errorf("backup: %+v %v", run, err)
			}
			if _, err := f.c.MaintainRepository(ctx, f.job.RepositoryID); err != nil {
				t.Error(err)
			}
		}
	})
	for i := range 6 {
		if run, err := f.c.VerifyRepository(ctx, f.job.RepositoryID, i%2 == 1); err != nil || run.Status != "ok" {
			t.Errorf("verify: %+v %v", run, err)
		}
	}
	close(stop)
	wg.Wait()
	if run := f.verify(t, false, 0); run.Unconfirmed != 0 {
		t.Errorf("%+v", run)
	}
}

func TestVerifyIsCancelled(t *testing.T) {
	ctx := context.Background()
	began := make(chan struct{}, 10)
	port, key := sftptest.StartShell(t, func(cmd string) string {
		if strings.Contains(cmd, "kopia.repository.f") {
			return cmd
		}
		began <- struct{}{}
		return "sleep 5; " + cmd
	})
	dir := filepath.Join(t.TempDir(), "repo")
	f := newVerifyFixture(t, sftpConfig(port, key, dir, false), dirStore(dir))
	f.backup(t, "a")
	hook := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("cancelling a scheduled verify sent a notification")
	}))
	defer hook.Close()
	if err := f.c.SetNotifyConfig(ctx, notify.Config{Discord: &notify.DiscordConfig{Enabled: true, WebhookURL: hook.URL}}); err != nil {
		t.Fatal(err)
	}
	done := make(chan catalog.VerifyRun)
	go func() {
		run, _ := f.c.verifyRepository(ctx, f.job.RepositoryID, false, "schedule", 1)
		done <- run
	}()
	<-began
	if _, err := f.c.VerifyRepository(ctx, f.job.RepositoryID, false); !errors.Is(err, ErrRunning) {
		t.Errorf("a second verify: %v", err)
	}
	if _, err := f.c.holdRepository(ctx, f.job.RepositoryID); !errors.Is(err, ErrRunning) {
		t.Errorf("the repository can be moved during a verify: %v", err)
	}
	at := time.Now()
	if err := f.c.CancelRun(repoVerifyKey(f.job.RepositoryID), "me"); err != nil {
		t.Fatal(err)
	}
	if run := <-done; run.Status != "failed" || run.Error != "cancelled by me" || run.Ended != catalog.VerifyCancelled || run.Bad != 0 || time.Since(at) > 3*time.Second {
		t.Fatalf("after %s: %+v", time.Since(at), run)
	}
}

// A connection that breaks for a moment does not end a verify; a storage that
// is gone does, without calling its packs bad.
func TestVerifyLosesTheStorage(t *testing.T) {
	var mu sync.Mutex
	failures := 0
	dir := filepath.Join(t.TempDir(), "repo")
	port, key := sftptest.StartShell(t, func(cmd string) string {
		mu.Lock()
		defer mu.Unlock()
		if !strings.Contains(cmd, "kopia.repository.f") && failures == 1 {
			failures = 2
			// The whole repository is out of reach from here on.
			return "mv " + dir + " " + dir + ".away; exit 1"
		}
		return cmd
	})
	f := newVerifyFixture(t, sftpConfig(port, key, dir, false), dirStore(dir))
	f.backup(t, "a")
	mu.Lock()
	failures = 1
	mu.Unlock()
	run, err := f.c.VerifyRepository(context.Background(), f.job.RepositoryID, false)
	if err != nil || run.Status != "failed" || run.Bad != 0 {
		t.Fatalf("%+v %v", run, err)
	}
	if err := os.RemoveAll(dir); err != nil { // Kopia may have made it again, empty
		t.Fatal(err)
	}
	if err := os.Rename(dir+".away", dir); err != nil {
		t.Fatal(err)
	}
	f.verify(t, false, 0)
}

func TestVerifyNeedsANewAgent(t *testing.T) {
	c, job, _ := setupJob(t)
	ctx := context.Background()
	a, addr := startAgent(t, t.TempDir())
	a.Features = []string{"verify-packs", packRecordsFeature}
	ag, err := enrollTestAgent(t, c, a, "older", addr)
	if err != nil {
		t.Fatal(err)
	}
	repo, _, err := c.AddRepository(ctx, "old", fsRepoConfig(filepath.Join(t.TempDir(), "r"), 0, 0), "", ag.ID)
	if err != nil {
		t.Fatal(err)
	}
	run, err := c.VerifyRepository(ctx, repo.ID, false)
	if err != nil || run.Status != "failed" || !strings.Contains(run.Error, "upgrade this agent first") {
		t.Fatalf("%+v %v", run, err)
	}
	_ = job
}

// The server verifies what it maintains itself.
func TestVerifyOnTheServer(t *testing.T) {
	ctx := context.Background()
	c, job, _ := setupJob(t)
	if _, err := c.RunJob(ctx, job.ID, "manual"); err != nil {
		t.Fatal(err)
	}
	withServerEngine(t, c)
	mapRepoToServer(t, c, job.RepositoryID)
	if err := c.Catalog.SetSetting(ctx, repoMaintByKey(job.RepositoryID), MaintByServer); err != nil {
		t.Fatal(err)
	}
	for _, all := range []bool{false, true} {
		run, err := c.VerifyRepository(ctx, job.RepositoryID, all)
		if err != nil || run.Status != "ok" || run.AgentID != ServerHost || run.Packs == 0 {
			t.Fatalf("%+v %v", run, err)
		}
	}
}

func TestVerifyOneBackupOnlyLooksAtItsPacks(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "repo")
	f := newVerifyFixture(t, fsRepoConfig(dir, 0, 0), dirStore(dir))
	f.backup(t, "a")
	old := f.store.packs(t)
	first, err := f.c.Snapshots(ctx, f.job.ID)
	if err != nil || len(first) != 1 {
		t.Fatalf("%+v %v", first, err)
	}
	f.backup(t, "a") // the first file is replaced, so only the first backup has it
	snaps, err := f.c.Snapshots(ctx, f.job.ID)
	if err != nil || len(snaps) != 2 {
		t.Fatalf("%+v %v", snaps, err)
	}
	if snaps[0].ID != first[0].ID { // the older one first; their times may be equal
		slices.Reverse(snaps)
	}
	for id, b := range old {
		if id[0] == 'p' && len(b) > 1<<19 {
			f.store.put(t, id, flipped(b))
		}
	}
	for i, want := range []string{catalog.RunFailed, catalog.RunSuccess} {
		for _, all := range []bool{false, true} {
			run, err := f.c.RunSnapshotCheck(ctx, f.job.ID, snaps[i].ID, all)
			if err != nil || run.Status != want || (run.Bytes > 0) != (all || i == 0) {
				t.Errorf("backup %d, all %v: %+v %v", i, all, run, err)
			}
		}
	}
}

func TestVerifyPages(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "repo")
	f := newVerifyFixture(t, fsRepoConfig(dir, 0, 0), dirStore(dir))
	f.backup(t, "a")
	srv := httptest.NewServer(NewHandler(f.c))
	defer srv.Close()
	client := authedClient(t, f.c, srv)
	repo := "/repositories/" + f.job.RepositoryID
	shows(t, client, srv.URL+"/repositories", "not verified yet", "Its size is not known yet")

	wait := func(n int) {
		t.Helper()
		waitFor(t, "the verify", func() bool {
			runs, err := f.c.Catalog.ListVerifyRuns(ctx, f.job.RepositoryID, 10)
			return err == nil && len(runs) == n && !f.c.IsRunning(repoVerifyKey(f.job.RepositoryID))
		})
	}
	postPage(t, client, srv.URL+"/jobs/"+f.job.ID+"/check", nil)
	wait(1)
	shows(t, client, srv.URL+"/repositories", "verified</span>", "packs OK", "That is about", "Verify history")

	id, b := f.dataPack(t)
	f.store.put(t, id, flipped(b))
	postPage(t, client, srv.URL+repo+"/verify", url.Values{"all": {"1"}})
	wait(2)
	shows(t, client, srv.URL+"/repositories", "1 bad", id, "Affected backups:")
	runs, _ := f.c.Catalog.ListVerifyRuns(ctx, f.job.RepositoryID, 1)
	ack := repo + "/verify/" + strconv.FormatInt(runs[0].ID, 10) + "/ack"
	shows(t, client, srv.URL+"/", "verify of store failed", ack)
	postPage(t, client, srv.URL+ack, nil)
	if page := get(t, client, srv.URL+"/", ""); strings.Contains(page, "verify of store failed") {
		t.Error("still on the Status page after it was acknowledged")
	}
	if code, _ := postPage(t, client, srv.URL+"/repositories/none/verify", nil); code != 404 {
		t.Errorf("an unknown repository: %d", code)
	}
}

func shows(t *testing.T, client *http.Client, u string, want ...string) {
	t.Helper()
	page := get(t, client, u, "")
	for _, w := range want {
		if !strings.Contains(page, w) {
			t.Errorf("%s does not show %q", u, w)
		}
	}
}
