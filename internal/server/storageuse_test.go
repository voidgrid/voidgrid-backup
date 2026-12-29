package server

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob/filesystem"
	"github.com/kopia/kopia/repo/maintenance"
	"github.com/kopia/kopia/snapshot/snapshotmaintenance"

	"github.com/voidgrid/voidgrid-backup/internal/catalog"
	"github.com/voidgrid/voidgrid-backup/internal/costs"
	"github.com/voidgrid/voidgrid-backup/internal/notify"
	"github.com/voidgrid/voidgrid-backup/internal/repocfg"
	"github.com/voidgrid/voidgrid-backup/internal/s3test"
)

// storedMatches compares what is kept up to date with what is on the disk.
func (f *verifyFixture) storedMatches(t *testing.T, dir, when string) {
	t.Helper()
	var want int64
	if err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".f") && (strings.HasPrefix(d.Name(), "p") || strings.HasPrefix(d.Name(), "q") || strings.Contains(p, "/p/") || strings.Contains(p, "/q/")) {
			fi, err := d.Info()
			if err != nil {
				return err
			}
			want += fi.Size()
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	st, ok, err := f.c.RepoStats(context.Background(), f.job.RepositoryID)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if got := st.StoredBytes - st.Other; got != want || want < 1<<20 {
		t.Errorf("%s: %d bytes of packs, the disk has %d", when, got, want)
	}
}

func TestStoredFollowsBackups(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "repo")
	f := newVerifyFixture(t, fsRepoConfig(dir, 0, 0), dirStore(dir))
	f.backup(t, "a")
	if _, err := f.c.RefreshRepoStats(ctx, f.job.RepositoryID); err != nil {
		t.Fatal(err)
	}
	f.storedMatches(t, dir, "measured")
	f.backup(t, "b")
	f.storedMatches(t, dir, "after a backup")
	if _, err := f.c.MaintainRepository(ctx, f.job.RepositoryID); err != nil {
		t.Fatal(err)
	}
	f.storedMatches(t, dir, "after maintenance")

	// Packs from before there were records, as in an older repository: they are
	// in the listing, and their first record must not count them again.
	recs, err := f.c.Catalog.PackRecords(ctx, f.job.RepositoryID)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for id := range recs {
		ids = append(ids, id)
	}
	if err := f.c.Catalog.DeletePackRecords(ctx, f.job.RepositoryID, ids); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.RefreshRepoStats(ctx, f.job.RepositoryID); err != nil {
		t.Fatal(err)
	}
	f.storedMatches(t, dir, "without records")
	snaps, err := f.c.Catalog.ListSnapshots(ctx, f.job.ID)
	if err != nil || len(snaps) == 0 {
		t.Fatal(snaps, err)
	}
	if _, err := f.c.RunSnapshotCheck(ctx, f.job.ID, snaps[0].ID, false); err != nil {
		t.Fatal(err)
	}
	f.storedMatches(t, dir, "after verifying one backup")
	f.verify(t, false, 0)
	f.storedMatches(t, dir, "after a verify")
	f.backup(t, "c")
	f.storedMatches(t, dir, "after one more backup")
}

// cleanUp runs a full maintenance that deletes replaced packs at once, where
// the app's own waits a day, and returns the packs it deleted and wrote. Data
// nothing needs moves to a new pack: Kopia keeps it for another day or more,
// whatever it is told.
func (f *verifyFixture) cleanUp(t *testing.T, dir string) (deleted, written []catalog.PackChange, freed int64) {
	t.Helper()
	ctx := context.Background()
	r, err := f.c.Catalog.Repository(ctx, f.job.RepositoryID)
	if err != nil {
		t.Fatal(err)
	}
	before := f.store.packs(t)
	st, err := filesystem.New(ctx, &filesystem.Options{Path: dir}, false)
	if err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(t.TempDir(), "repository.config")
	err = repo.Connect(ctx, cfg, st, r.Password, &repo.ConnectOptions{})
	if err := errors.Join(err, st.Close(ctx)); err != nil {
		t.Fatal(err)
	}
	rep, err := repo.Open(ctx, cfg, r.Password, &repo.Options{})
	if err != nil {
		t.Fatal(err)
	}
	err = repo.DirectWriteSession(ctx, rep.(repo.DirectRepository), repo.WriteSessionOptions{Purpose: "test"}, func(ctx context.Context, w repo.DirectRepositoryWriter) error {
		p, err := maintenance.GetParams(ctx, w)
		if err != nil {
			return err
		}
		p.Owner = w.ClientOptions().UsernameAtHost()
		if err := maintenance.SetParams(ctx, w, p); err != nil {
			return err
		}
		return snapshotmaintenance.Run(ctx, w, maintenance.ModeFull, true, maintenance.SafetyNone)
	})
	if err := errors.Join(err, rep.Close(ctx)); err != nil {
		t.Fatal(err)
	}
	after := f.store.packs(t)
	for id, b := range before {
		if _, ok := after[id]; !ok {
			deleted = append(deleted, catalog.PackChange{PackRecord: catalog.PackRecord{ID: id}, Deleted: true})
			freed += int64(len(b))
		}
	}
	for id, b := range after {
		if _, ok := before[id]; !ok {
			sum := sha256.Sum256(b)
			written = append(written, catalog.PackChange{PackRecord: catalog.PackRecord{ID: id, Size: int64(len(b)), SHA256: sum[:], MD5: []byte{}, Origin: catalog.PackUploaded, RecordedAt: time.Now()}})
		}
	}
	return deleted, written, freed
}

func TestStoredFollowsRetention(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "repo")
	f := newVerifyFixture(t, fsRepoConfig(dir, 0, 0), dirStore(dir))
	if _, err := f.c.UpdateJob(ctx, f.job.ID, JobInput{Name: f.job.Name, AgentID: f.job.AgentID, RepositoryID: f.job.RepositoryID,
		Paths: f.job.Paths, Keep: catalog.Retention{Latest: 1}, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	f.backup(t, "a")
	if _, err := f.c.RefreshRepoStats(ctx, f.job.RepositoryID); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.src, "a")); err != nil {
		t.Fatal(err)
	}
	f.backup(t, "b")
	if snaps, err := f.c.Catalog.ListSnapshots(ctx, f.job.ID); err != nil || len(snaps) != 1 {
		t.Fatalf("retention kept %d backups: %v", len(snaps), err)
	}
	f.storedMatches(t, dir, "after retention") // the first backup's packs are still there

	stored := func() int64 {
		st, _, err := f.c.RepoStats(ctx, f.job.RepositoryID)
		if err != nil {
			t.Fatal(err)
		}
		return st.StoredBytes
	}
	before := stored()
	deleted, written, freed := f.cleanUp(t, dir)
	if freed < 1<<20 || len(written) == 0 { // at least one backup's pack
		t.Fatalf("%d bytes of packs deleted, %d packs written", freed, len(written))
	}
	// The agent would have noted these; see the engine's record tests.
	if err := f.c.Catalog.ApplyPackChanges(ctx, f.job.RepositoryID, deleted); err != nil {
		t.Fatal(err)
	}
	if got := before - stored(); got != freed {
		t.Errorf("%d bytes taken off, %d were deleted", got, freed)
	}
	if err := f.c.Catalog.ApplyPackChanges(ctx, f.job.RepositoryID, written); err != nil {
		t.Fatal(err)
	}
	f.storedMatches(t, dir, "after its packs were deleted")
}

func TestReadingFromUnreachableAgent(t *testing.T) {
	ctx := context.Background()
	c, job, _ := setupJob(t)
	in := newInbox(t, c)
	a := account(t, c, job.RepositoryID, "disk", costs.Prices{Kind: costs.None})
	ag, err := c.Catalog.Agent(ctx, job.AgentID)
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0") // a port nobody listens on
	if err != nil {
		t.Fatal(err)
	}
	nobody := lis.Addr().String()
	if err := lis.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.Catalog.SetAgentAddress(ctx, ag.ID, nobody); err != nil {
		t.Fatal(err)
	}
	readings := func() int {
		r, err := c.Catalog.ListReadings(ctx, a.ID, 9)
		if err != nil {
			t.Fatal(err)
		}
		return len(r)
	}
	now := time.Now()
	c.startReadings(ctx, now)
	waitFor(t, "the failure", func() bool { _, failed := c.readingFailure(a.ID); return failed && !c.IsRunning(readingKey(a.ID)) })
	fail, _ := c.readingFailure(a.ID)
	if fail.why == "" || readings() != 0 || len(in.all()) != 0 {
		t.Fatalf("%+v, %d readings, sent %v", fail, readings(), in.all())
	}
	srv := httptest.NewServer(NewHandler(c))
	defer srv.Close()
	shows(t, authedClient(t, c, srv), srv.URL+"/costs", "The last try failed", "not measured yet")

	// It is back, but is asked again only after an hour.
	if err := c.Catalog.SetAgentAddress(ctx, ag.ID, ag.Address); err != nil {
		t.Fatal(err)
	}
	c.startReadings(ctx, now.Add(50*time.Minute))
	time.Sleep(200 * time.Millisecond)
	if again, _ := c.readingFailure(a.ID); c.IsRunning(readingKey(a.ID)) || again != fail || readings() != 0 {
		t.Error("tried again within the hour")
	}
	c.startReadings(ctx, now.Add(62*time.Minute))
	waitFor(t, "the reading", func() bool { return readings() == 1 && !c.IsRunning(readingKey(a.ID)) })
	if _, failed := c.readingFailure(a.ID); failed {
		t.Error("the failure is still shown")
	}
}

// inbox collects what is sent as notifications.
type inbox struct {
	mu   sync.Mutex
	msgs []string
}

func (i *inbox) all() []string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]string(nil), i.msgs...)
}

func newInbox(t *testing.T, c *Controller) *inbox {
	t.Helper()
	in := &inbox{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		in.mu.Lock()
		in.msgs = append(in.msgs, string(b))
		in.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	if err := c.SetNotifyConfig(context.Background(), notify.Config{Discord: &notify.DiscordConfig{Enabled: true, WebhookURL: srv.URL}}); err != nil {
		t.Fatal(err)
	}
	return in
}

func TestDailyReading(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "repo")
	f := newVerifyFixture(t, fsRepoConfig(dir, 0, 0), dirStore(dir))
	f.backup(t, "a")
	now := time.Now()
	f.c.startReadings(ctx, now) // no account: nothing to do
	a := account(t, f.c, f.job.RepositoryID, "disk", costs.Prices{Kind: costs.None})
	readings := func() []costs.Reading {
		r, err := f.c.Catalog.ListReadings(ctx, a.ID, 90)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	tick := func(at time.Time) {
		t.Helper()
		f.c.startReadings(ctx, at)
		waitFor(t, "the reading", func() bool { return !f.c.IsRunning(readingKey(a.ID)) })
	}
	f.c.startReadings(ctx, now)
	waitFor(t, "the first reading", func() bool { return len(readings()) == 1 && !f.c.IsRunning(readingKey(a.ID)) })
	r := readings()[0]
	if r.Total <= 0 || r.Used <= 0 || r.Used > r.Total || r.Ours < 1<<20 {
		t.Fatalf("%+v", r)
	}
	tick(now.Add(time.Minute))
	if got := readings(); len(got) != 1 || !got[0].At.Equal(r.At) {
		t.Errorf("read twice in a day: %+v", got)
	}

	// An older agent cannot tell: that is kept, and not asked again at once.
	f.a.Features = []string{archiveFeature}
	if err := f.c.ReadAccount(ctx, a.ID); err == nil {
		t.Fatal("an older agent told how full its storage is")
	}
	if fail, ok := f.c.readingFailure(a.ID); !ok || !strings.Contains(fail.why, "upgrade this agent") || fail.again.Before(now.Add(50*time.Minute)) {
		t.Errorf("%+v", fail)
	}
	srv := httptest.NewServer(NewHandler(f.c))
	defer srv.Close()
	client := authedClient(t, f.c, srv)
	shows(t, client, srv.URL+"/costs", "The last try failed", "upgrade this agent")
	if err := f.c.Catalog.DeleteStorageAccount(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if len(readings()) != 0 {
		t.Error("the readings outlive their account")
	}
}

// readingsOf makes an account's history: percent of 1000 GB, a day apart, the
// last one today.
func readingsOf(t *testing.T, c *Controller, a catalog.StorageAccount, percent ...float64) {
	t.Helper()
	for i, p := range percent {
		r := costs.Reading{At: time.Now().AddDate(0, 0, i-len(percent)+1), Total: 1000 * costs.DecimalGB, Used: int64(p * 10 * costs.DecimalGB)}
		if err := c.Catalog.AddReading(context.Background(), a.ID, r); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStorageWarnings(t *testing.T) {
	ctx := context.Background()
	c, job, _ := setupJob(t)
	in := newInbox(t, c)
	a := account(t, c, job.RepositoryID, "The box", costs.Prices{Kind: costs.Plan, PlanGB: 1000, Monthly: usd(t, "5")})
	srv := httptest.NewServer(NewHandler(c))
	defer srv.Close()
	client := authedClient(t, c, srv)
	step := func(percent float64, sent int, want string) {
		t.Helper()
		readingsOf(t, c, a, percent)
		c.warnAccount(ctx, a.ID)
		got := in.all()
		if len(got) != sent {
			t.Fatalf("at %v%%: %d notifications: %v", percent, len(got), got)
		}
		if want != "" && !strings.Contains(got[len(got)-1], want) {
			t.Errorf("at %v%%: %s", percent, got[len(got)-1])
		}
	}
	step(50, 0, "")
	shows(t, client, srv.URL+"/", "The box 50% full")
	step(83, 1, "The box storage: warning")
	step(84, 1, "")
	step(79, 1, "")
	step(81, 1, "")
	step(95, 2, "95% full: ")
	shows(t, client, srv.URL+"/", "The box 95% full", "need")
	step(60, 2, "")
	step(95, 3, "critical") // past both levels at once: one message

	// A higher limit clears it at once.
	form := pricesForm(a.Name, a.Prices)
	limitsForm(form, a.Limits)
	form.Set("account", a.ID)
	form.Set("size_gb", "5000")
	form.Set("source", costs.FromServer)
	postPage(t, client, srv.URL+"/costs/edit", form)
	waitFor(t, "the warning to clear", func() bool {
		got, err := c.Catalog.StorageAccount(ctx, a.ID)
		return err == nil && got.Warned.Space == 0
	})
	shows(t, client, srv.URL+"/", "The box 19% full")
	shows(t, client, srv.URL+"/costs", "is not the size entered")
	if len(in.all()) != 3 {
		t.Errorf("%v", in.all())
	}
}

func TestFillingUpAndGraph(t *testing.T) {
	ctx := context.Background()
	c, job, _ := setupJob(t)
	in := newInbox(t, c)
	a := account(t, c, job.RepositoryID, "box", costs.Prices{Kind: costs.Plan, PlanGB: 1000})
	var days []float64
	for i := range 20 {
		days = append(days, 40+float64(i)*2) // 78% now, 2 points a day: 11 days left
	}
	readingsOf(t, c, a, days...)
	c.warnAccount(ctx, a.ID)
	c.warnAccount(ctx, a.ID)
	if got := in.all(); len(got) != 1 || !strings.Contains(got[0], "full in about 11 days") {
		t.Fatalf("%v", got)
	}
	srv := httptest.NewServer(NewHandler(c))
	defer srv.Close()
	client := authedClient(t, c, srv)
	shows(t, client, srv.URL+"/costs", "full in about 11 days", "<polyline points=", "78%")
	shows(t, client, srv.URL+"/", "full in about 11 days")
}

func TestBudgetAndSilence(t *testing.T) {
	ctx := context.Background()
	s := s3test.Start(t, s3test.MD5)
	f := newVerifyFixture(t, s3Config(s), s3Store{s})
	f.backup(t, "a")
	in := newInbox(t, f.c)
	a := account(t, f.c, f.job.RepositoryID, "bucket", costs.Prices{Kind: costs.PerGB, Storage: usd(t, "0"), Monthly: usd(t, "8.5"), Download: usd(t, "0"), Writes: usd(t, "0"), Reads: usd(t, "0")})
	a.Limits.Budget = usd(t, "10")
	save := func() {
		t.Helper()
		if _, err := f.c.saveAccount(ctx, a, false); err != nil {
			t.Fatal(err)
		}
	}
	save()
	if err := f.c.ReadAccount(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if got := in.all(); len(got) != 1 || !strings.Contains(got[0], "$8.50, 85% of the budget of $10.00") {
		t.Fatalf("%v", got)
	}
	r, err := f.c.Catalog.ListReadings(ctx, a.ID, 9)
	if err != nil || len(r) != 1 || r[0].Total != 0 || r[0].Ours < 1<<20 {
		t.Fatalf("%+v %v", r, err)
	}
	srv := httptest.NewServer(NewHandler(f.c))
	defer srv.Close()
	client := authedClient(t, f.c, srv)
	shows(t, client, srv.URL+"/costs", "$8.50 of $10.00", "the storage does not report its use")
	a.Prices.Storage = nil
	save()
	shows(t, client, srv.URL+"/costs", "cannot be checked: storage price is not known")

	// Old numbers are not passed off as current.
	old := costs.Reading{At: time.Now().AddDate(0, 0, -4), Ours: 5}
	b := account(t, f.c, f.job.RepositoryID, "other", costs.Prices{Kind: costs.None})
	if err := f.c.Catalog.AddReading(ctx, b.ID, old); err != nil {
		t.Fatal(err)
	}
	shows(t, client, srv.URL+"/", "other not measured for 3 days")
}

func TestTwoRepositoriesOneBox(t *testing.T) {
	ctx := context.Background()
	c, job, _ := setupJob(t)
	second, _, err := c.AddRepository(ctx, "second", repocfg.Config{Kind: repocfg.KindFilesystem, Filesystem: &repocfg.Filesystem{Path: filepath.Join(t.TempDir(), "r2")}}, "", job.AgentID)
	if err != nil {
		t.Fatal(err)
	}
	a := account(t, c, job.RepositoryID, "disk", costs.Prices{Kind: costs.None})
	if err := c.Catalog.SetRepositoryAccount(ctx, second.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := c.ReadAccount(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	one, _, _ := c.RepoStats(ctx, job.RepositoryID)
	two, _, _ := c.RepoStats(ctx, second.ID)
	r, err := c.Catalog.ListReadings(ctx, a.ID, 1)
	if err != nil || len(r) != 1 || r[0].Ours != one.StoredBytes+two.StoredBytes || r[0].Note != "" {
		t.Fatalf("%+v %v", r, err)
	}
	// A disk in memory is a storage of another size.
	if fi, err := os.Stat("/dev/shm"); err == nil && fi.IsDir() {
		dir, err := os.MkdirTemp("/dev/shm", "vb-test-")
		if err != nil {
			t.Skip(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		third, _, err := c.AddRepository(ctx, "third", repocfg.Config{Kind: repocfg.KindFilesystem, Filesystem: &repocfg.Filesystem{Path: filepath.Join(dir, "r")}}, "", job.AgentID)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Catalog.SetRepositoryAccount(ctx, third.ID, a.ID); err != nil {
			t.Fatal(err)
		}
		if err := c.ReadAccount(ctx, a.ID); err != nil {
			t.Fatal(err)
		}
		if r, _ := c.Catalog.ListReadings(ctx, a.ID, 1); len(r) != 1 || !strings.Contains(r[0].Note, "separate accounts") {
			t.Errorf("%+v", r)
		}
	}
}

func TestLimitsForm(t *testing.T) {
	ctx := context.Background()
	c, job, _ := setupJob(t)
	a := account(t, c, job.RepositoryID, "x", costs.Prices{Kind: costs.PerGB, Storage: usd(t, "0.5")})
	srv := httptest.NewServer(NewHandler(c))
	defer srv.Close()
	client := authedClient(t, c, srv)
	form := pricesForm(a.Name, a.Prices)
	limitsForm(form, a.Limits)
	form.Set("account", a.ID)
	for field, bad := range map[string]string{"size_gb": "-1", "budget": "0", "warn1": "90", "warn2": "101", "source": "x"} {
		f := url.Values{}
		for k, v := range form {
			f[k] = v
		}
		f.Set(field, bad)
		if code, body := postPage(t, client, srv.URL+"/costs/edit", f); code != 400 || !strings.Contains(body, "Not saved") {
			t.Errorf("%s=%q: %d", field, bad, code)
		}
	}
	form.Set("size_gb", "2000")
	form.Set("budget", "12.5")
	form.Set("warn1", "60")
	postPage(t, client, srv.URL+"/costs/edit", form)
	got, err := c.Catalog.StorageAccount(ctx, a.ID)
	if err != nil || got.Limits.SizeGB != 2000 || *got.Limits.Budget != 12_500_000 || got.Limits.Levels() != [2]int{60, 90} || *got.Prices.Storage != 500_000 {
		t.Fatalf("%+v %v", got, err)
	}
	shows(t, client, srv.URL+"/costs/edit?account="+a.ID, `value="2000"`, `value="12.5"`, `value="60"`)
}
