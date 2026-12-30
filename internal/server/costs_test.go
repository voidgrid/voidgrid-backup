package server

import (
	"context"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/voidgrid/voidgrid-backup/internal/catalog"
	"github.com/voidgrid/voidgrid-backup/internal/costs"
	"github.com/voidgrid/voidgrid-backup/internal/repocfg"
	"github.com/voidgrid/voidgrid-backup/internal/s3test"
)

func (f *verifyFixture) counted(t *testing.T) costs.Usage {
	t.Helper()
	ctx := context.Background()
	ag, err := f.c.Catalog.Agent(ctx, f.job.AgentID)
	if err == nil {
		err = f.c.Check(ctx, ag)
	}
	if err != nil {
		t.Fatal(err)
	}
	used, err := f.c.Catalog.Traffic(ctx, thisMonth())
	if err != nil {
		t.Fatal(err)
	}
	return used[f.job.RepositoryID].Usage
}

// What the agent counts is what the storage sent.
func TestTrafficIsCounted(t *testing.T) {
	ctx := context.Background()
	s := s3test.Start(t, s3test.MD5)
	f := newVerifyFixture(t, s3Config(s), s3Store{s})
	f.backup(t, "a")
	f.verify(t, false, 0)
	f.verify(t, true, 0)
	snaps, err := f.c.Catalog.ListSnapshots(ctx, f.job.ID)
	if err != nil || len(snaps) == 0 {
		t.Fatal(snaps, err)
	}
	if _, err := f.c.Restore(ctx, f.job.ID, "", snaps[0].ID, "", filepath.Join(t.TempDir(), "out"), false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.RefreshRepoStats(ctx, f.job.RepositoryID); err != nil {
		t.Fatal(err)
	}
	got, sent := f.counted(t), s.Sent()
	if got.Down != sent.Down || got.Down < 1<<20 {
		t.Errorf("counted %d bytes of %d", got.Down, sent.Down)
	}
	// Kopia's own look at a new storage may add a few requests.
	if want := sent.Lists + sent.Puts; got.Writes > want || got.Writes < want-10 {
		t.Errorf("counted %d uploads and listings of %d", got.Writes, want)
	}
	if got.Reads > sent.Gets+10 || got.Reads < sent.Gets-10 {
		t.Errorf("counted %d reads of %d", got.Reads, sent.Gets)
	}
	if again := f.counted(t); again != got {
		t.Errorf("collecting twice: %+v, then %+v", got, again)
	}
}

func TestTrafficRestartsAndMonths(t *testing.T) {
	ctx := context.Background()
	c, job, _ := setupJob(t)
	save := func(month, epoch string, down int64) {
		c.saveTraffic(ctx, job.RepositoryID, month, job.AgentID, epoch, costs.Traffic{Usage: costs.Usage{Down: down}})
	}
	save("2026-11", "one", 5)
	save("2026-12", "one", 10)
	save("2026-12", "one", 30) // the same start, later
	save("2026-12", "one", 20) // an answer that came late
	save("2026-12", "two", 7)  // after a restart
	save("2026-12", "two", -9)
	save("2026-13", "two", 9)
	c.saveTraffic(ctx, "gone", "2026-12", job.AgentID, "two", costs.Traffic{Usage: costs.Usage{Down: 1}})
	used, err := c.Catalog.Traffic(ctx, "2026-12")
	if err != nil || len(used) != 1 || used[job.RepositoryID].Down != 37 {
		t.Fatalf("%+v %v", used, err)
	}
	if used, _ := c.Catalog.Traffic(ctx, "2026-11"); used[job.RepositoryID].Down != 5 {
		t.Errorf("%+v", used)
	}
}

func TestOlderAgentCountsNothing(t *testing.T) {
	f := newVerifyFixture(t, fsRepoConfig(filepath.Join(t.TempDir(), "repo"), 0, 0), nil)
	f.a.Features = []string{archiveFeature}
	if got := f.counted(t); got != (costs.Usage{}) {
		t.Errorf("%+v", got)
	}
	account(t, f.c, f.job.RepositoryID, "disk", costs.Prices{Kind: costs.None})
	srv := httptest.NewServer(NewHandler(f.c))
	defer srv.Close()
	shows(t, authedClient(t, f.c, srv), srv.URL+"/costs", "Downloads by box are not counted")
}

// account puts a repository on a new account.
func account(t *testing.T, c *Controller, repoID, name string, p costs.Prices) catalog.StorageAccount {
	t.Helper()
	p.Currency, p.GB = "USD", costs.DecimalGB
	a, err := c.saveAccount(context.Background(), catalog.StorageAccount{Name: name, Prices: p}, false)
	if err == nil {
		err = c.Catalog.SetRepositoryAccount(context.Background(), repoID, a.ID)
	}
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func usd(t *testing.T, s string) *int64 {
	t.Helper()
	v, err := costs.ParseMoney(s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestCostHasToBeConfirmed(t *testing.T) {
	ctx := context.Background()
	c, job, _ := setupJob(t)
	if _, err := c.RunJob(ctx, job.ID, "manual"); err != nil {
		t.Fatal(err)
	}
	snaps, err := c.Catalog.ListSnapshots(ctx, job.ID)
	if err != nil || len(snaps) == 0 {
		t.Fatal(snaps, err)
	}
	// 5 bytes at the highest price there is, so that they cost something.
	a := account(t, c, job.RepositoryID, "dear", costs.Prices{Kind: costs.PerGB, Storage: usd(t, "1"), Download: usd(t, "1000000"), WarnAbove: usd(t, "0")})
	srv := httptest.NewServer(NewHandler(c))
	defer srv.Close()
	client := authedClient(t, c, srv)
	page := srv.URL + "/jobs/" + job.ID + "/snapshots/" + snaps[0].ID
	shows(t, client, page, "Estimated cost: under $0.01", "above your warning of $0.00", `name="cost_ok"`)
	est := c.restoreCost(ctx, job, snaps[0].ID)
	restores := func() int {
		runs, err := c.Catalog.ListRuns(ctx, job.ID, 50)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, r := range runs {
			if r.Kind == "restore" {
				n++
			}
		}
		return n
	}
	for _, ok := range []string{"", "0", "-1", "x", "1"} {
		_, body := postPage(t, client, page+"/restore", url.Values{"target": {filepath.Join(t.TempDir(), "o")}, "cost_ok": {ok}})
		if !strings.Contains(body, "Not started: it would cost") {
			t.Errorf("cost_ok=%q started it", ok)
		}
	}
	postPage(t, client, page+"/verify", url.Values{"all": {"1"}})
	if _, body := postPage(t, client, srv.URL+"/repositories/"+job.RepositoryID+"/stats", nil); body == "" {
		t.Fatal("no answer")
	}
	waitFor(t, "the measurement", func() bool { _, ok, _ := c.RepoStats(ctx, job.RepositoryID); return ok })
	if _, body := postPage(t, client, srv.URL+"/repositories/"+job.RepositoryID+"/verify", url.Values{"all": {"1"}}); !strings.Contains(body, "Not started: it would cost") {
		t.Error("Read all data started without asking")
	}
	if n := restores(); n != 0 {
		t.Fatalf("%d restores ran", n)
	}
	postPage(t, client, page+"/restore", url.Values{"target": {filepath.Join(t.TempDir(), "o")}, "cost_ok": {strconv.FormatInt(est.Micros, 10)}})
	waitFor(t, "the confirmed restore", func() bool { return restores() == 1 && !c.IsRunning(job.ID) })

	// Without a warning amount, or with an unknown price, nothing is asked.
	a.Prices.WarnAbove = nil
	if err := c.Catalog.SaveStorageAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	if e := c.restoreCost(ctx, job, snaps[0].ID); e.Above || !e.Show {
		t.Errorf("%+v", e)
	}
	a.Prices.WarnAbove, a.Prices.Download = usd(t, "0"), nil
	if err := c.Catalog.SaveStorageAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	if e := c.restoreCost(ctx, job, snaps[0].ID); e.Above || e.Text != "Unknown (not entered: download price)" {
		t.Errorf("%+v", e)
	}
}

func TestSharedAccount(t *testing.T) {
	ctx := context.Background()
	c, job, _ := setupJob(t)
	second, _, err := c.AddRepository(ctx, "second", repocfg.Config{Kind: repocfg.KindFilesystem, Filesystem: &repocfg.Filesystem{Path: filepath.Join(t.TempDir(), "r2")}}, "", job.AgentID)
	if err != nil {
		t.Fatal(err)
	}
	a := account(t, c, job.RepositoryID, "shared", costs.Prices{Kind: costs.PerGB, Storage: usd(t, "1"), Download: usd(t, "1"), FreeDownloadGB: 3})
	if err := c.Catalog.SetRepositoryAccount(ctx, second.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	c.saveTraffic(ctx, second.ID, thisMonth(), "x", "e", costs.Traffic{Usage: costs.Usage{Down: 2 * costs.DecimalGB}})
	// One of the three free GB is left for the first repository.
	repo, _ := c.Catalog.Repository(ctx, job.RepositoryID)
	p, err := c.pricing(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if e := p.Read(3 * costs.DecimalGB); e.Text != "$2.00" || !strings.Contains(e.Left, "of free downloads left") {
		t.Errorf("%+v", e)
	}
	srv := httptest.NewServer(NewHandler(c))
	defer srv.Close()
	client := authedClient(t, c, srv)
	shows(t, client, srv.URL+"/costs", "shared", "not measured yet", "local", "second")
	postPage(t, client, srv.URL+"/costs/assign", url.Values{"repo": {second.ID}, "account": {""}})
	shows(t, client, srv.URL+"/costs", "Repositories without an account")
	postPage(t, client, srv.URL+"/costs/delete", url.Values{"account": {a.ID}})
	if repos, _ := c.Catalog.ListRepositories(ctx); len(repos) != 2 {
		t.Error("deleting an account took a repository with it")
	}
	if _, err := c.Catalog.RepositoryAccount(ctx, job.RepositoryID); err == nil {
		t.Error("the repository is still on the deleted account")
	}
}

func TestNewRepositoryGetsPrices(t *testing.T) {
	ctx := context.Background()
	c := newController(t)
	add := func(name string, cfg repocfg.Config) catalog.Repository {
		r := catalog.Repository{ID: name, Name: name, Config: cfg, Password: "x", CreatedAt: time.Now()}
		if err := c.Catalog.AddRepository(ctx, r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	box := func(host, user string) repocfg.Config {
		return repocfg.Config{Kind: repocfg.KindSFTP, SFTP: &repocfg.SFTP{Host: host, Port: 23, User: user, Path: user, KeyFile: "/k"}}
	}
	one := add("one", box("u1.your-storagebox.de", "u1"))
	if _, err := c.Catalog.RepositoryAccount(ctx, "one"); err == nil {
		t.Error("a repository that was there got prices by itself")
	}
	c.accountForNew(ctx, one)
	a, err := c.Catalog.RepositoryAccount(ctx, "one")
	if err != nil || a.Prices.Kind != costs.Plan || a.Prices.Monthly != nil || a.Prices.PlanGB != 0 {
		t.Fatalf("the plan is not known from the address: %+v %v", a, err)
	}
	c.accountForNew(ctx, add("two", box("U1.your-storagebox.de", "u1-sub2")))
	if b, _ := c.Catalog.RepositoryAccount(ctx, "two"); b.ID != a.ID {
		t.Error("the same box became a second account")
	}
	c.accountForNew(ctx, add("three", box("u2.your-storagebox.de", "u2")))
	if b, _ := c.Catalog.RepositoryAccount(ctx, "three"); b.ID == a.ID || b.Name != a.Name+" 2" {
		t.Errorf("another box: %+v", b)
	}
	c.accountForNew(ctx, add("four", box("nas.lan", "me")))
	if _, err := c.Catalog.RepositoryAccount(ctx, "four"); err == nil {
		t.Error("prices for a provider that is not known")
	}
}

func TestPricesForm(t *testing.T) {
	ctx := context.Background()
	c, job, _ := setupJob(t)
	srv := httptest.NewServer(NewHandler(c))
	defer srv.Close()
	client := authedClient(t, c, srv)
	shows(t, client, srv.URL+"/repositories", "No prices entered")
	edit := srv.URL + "/costs/edit"
	shows(t, client, edit+"?repo="+job.RepositoryID, "Self-hosted, no provider charge")
	shows(t, client, edit+"?repo="+job.RepositoryID+"&use=aws-s3", `value="0.023"`, "Nothing is saved until you press Save")
	if all, _ := c.Catalog.ListStorageAccounts(ctx); len(all) != 0 {
		t.Fatal("looking at prices saved them")
	}
	s, _ := costs.ShippedByID("aws-s3")
	form := pricesForm("AWS", s.Prices)
	form.Set("repo", job.RepositoryID)
	for field, bad := range map[string]string{"storage": "-1", "download": "1e99", "free_gb": "-5", "minimum_gb": "99999999999999999999", "currency": "$",
		"url": "javascript:alert(1)", "kind": "x", "name": " ", "free_reads": "-1", "checked": "soon"} {
		f := url.Values{}
		for k, v := range form {
			f[k] = v
		}
		f.Set(field, bad)
		if code, body := postPage(t, client, edit, f); code != 400 || !strings.Contains(body, "Not saved") {
			t.Errorf("%s=%q: %d", field, bad, code)
		}
	}
	form.Set("storage", "0.5") // the operator's own price
	form.Set("checked", "2026-01-01")
	postPage(t, client, edit, form)
	a, err := c.Catalog.RepositoryAccount(ctx, job.RepositoryID)
	if err != nil || *a.Prices.Storage != 500_000 || a.Prices.GB != costs.BinaryGB || a.Prices.Provider != "aws-s3" {
		t.Fatalf("%+v %v", a, err)
	}
	shows(t, client, srv.URL+"/costs", "comes with newer prices", "AWS")
	shows(t, client, edit+"?account="+a.ID+"&use=aws-s3", `value="0.023"`, `value="AWS"`)
	if b, _ := c.Catalog.StorageAccount(ctx, a.ID); *b.Prices.Storage != 500_000 {
		t.Error("looking at newer prices replaced the saved ones")
	}
	form.Set("account", a.ID)
	form.Set("storage", "")
	postPage(t, client, edit, form)
	shows(t, client, srv.URL+"/costs", "Not entered: storage price", "Unknown")
	shows(t, client, srv.URL+"/repositories", "on <a href=\"/costs\">AWS</a>")
}
