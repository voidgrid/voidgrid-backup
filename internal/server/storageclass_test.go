package server

import (
	"context"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/voidgrid/voidgrid-backup/internal/catalog"
	"github.com/voidgrid/voidgrid-backup/internal/costs"
	"github.com/voidgrid/voidgrid-backup/internal/s3test"
)

func TestRepositoryWithAClass(t *testing.T) {
	ctx := context.Background()
	s := s3test.Start(t, s3test.MD5)
	f := newVerifyFixture(t, s3Config(s).WithDataClass("standard_ia"), s3Store{s})
	repo, err := f.c.Catalog.Repository(ctx, f.job.RepositoryID)
	if err != nil || repo.Config.DataClass() != "STANDARD_IA" {
		t.Fatalf("%q %v", repo.Config.DataClass(), err)
	}
	f.backup(t, "a")
	f.backup(t, "b")
	reads := s.PackReads()
	f.verify(t, false, 0)
	if s.PackReads() != reads {
		t.Error("a verify by checksum read data")
	}
	snaps, err := f.c.Catalog.ListSnapshots(ctx, f.job.ID)
	if err != nil || len(snaps) == 0 {
		t.Fatal(snaps, err)
	}
	if _, err := f.c.RunSnapshotCheck(ctx, f.job.ID, snaps[0].ID, false); err != nil {
		t.Fatal(err)
	}
	if n := s.PackReads() - reads; n != 0 {
		t.Errorf("a verify of one backup read %d data packs", n)
	}
	f.verify(t, true, 0, "downloaded and decrypted")
	out := filepath.Join(t.TempDir(), "out")
	if run, err := f.c.Restore(ctx, f.job.ID, "", snaps[0].ID, "", out, false); err != nil || run.Status != catalog.RunSuccess {
		t.Fatalf("%+v %v", run, err)
	}

	// A pack in another class is mentioned, and is no failure.
	id, _ := f.dataPack(t)
	s.Move("x/"+id, "STANDARD")
	f.verify(t, false, 0, "1 data pack is not in the class STANDARD_IA but in [STANDARD]")

	used := f.counted(t)
	all, err := f.c.Catalog.Traffic(ctx, thisMonth())
	if err != nil {
		t.Fatal(err)
	}
	if p := all[repo.ID].Packs; p.Down == 0 || p.Down >= used.Down || p.Reads == 0 || p.Writes == 0 || p.Writes >= used.Writes {
		t.Errorf("of %+v data packs were %+v", used, p)
	}

	// Estimates use the prices of the class.
	if _, err := f.c.RefreshRepoStats(ctx, repo.ID); err != nil {
		t.Fatal(err)
	}
	a := account(t, f.c, repo.ID, "cloud", costs.Prices{Kind: costs.PerGB, Storage: usd(t, "20"), Download: usd(t, "0"), Writes: usd(t, "0"), Reads: usd(t, "0")})
	srv := httptest.NewServer(NewHandler(f.c))
	defer srv.Close()
	client := authedClient(t, f.c, srv)
	shows(t, client, srv.URL+"/costs", "Unknown", "storage price of STANDARD_IA")
	a.Prices.Classes = map[string]costs.ClassPrices{"STANDARD_IA": {Storage: usd(t, "10"), Retrieval: usd(t, "1000"), Writes: usd(t, "0"), Reads: usd(t, "0"), MinDays: 30}}
	if _, err := f.c.saveAccount(ctx, a, false); err != nil {
		t.Fatal(err)
	}
	p, err := f.c.pricing(ctx, repo)
	if err != nil || len(p.use.Classes) != 1 || p.use.Classes[0].Stored == 0 || p.use.Classes[0].Stored >= p.use.Stored {
		t.Fatalf("%+v %v", p.use, err)
	}
	if e := p.Read(1_000_000); e.Micros != 1_000_000 {
		t.Errorf("reading a MB of a class at $1000 a GB is %+v", e)
	}
	if e := f.c.verifyCost(ctx, repo, p, false); e.Micros != 0 {
		t.Errorf("a verify is not in the class: %+v", e)
	}
	st, _, _ := f.c.RepoStats(ctx, repo.ID)
	if one, all := f.c.repoMonth(ctx, repo, p, *new(RepoStats)), p.use.month(p.Account.Prices); one.Micros != 0 || f.c.repoMonth(ctx, repo, p, st).Micros-all.Micros > 1 {
		t.Errorf("the only repository's share is not all: %+v %+v", one, all)
	}
	shows(t, client, srv.URL+"/costs", "in STANDARD_IA", "STANDARD_IA: files deleted within 30 days")
	shows(t, client, srv.URL+"/repositories", "Data in STANDARD_IA")
	shows(t, client, srv.URL+"/jobs/"+f.job.ID, "data in STANDARD_IA")

	// The settings form keeps the class.
	if _, err := f.c.EditRepository(ctx, repo.ID, RepoEdit{S3AccessKey: "other"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.c.Catalog.Repository(ctx, repo.ID); got.Config.S3.AccessKeyID != "other" || got.Config.DataClass() != "STANDARD_IA" {
		t.Errorf("after an edit: %+v", got.Config.S3)
	}
}

func TestClassNeedsANewAgent(t *testing.T) {
	ctx := context.Background()
	s := s3test.Start(t, s3test.MD5)
	f := newVerifyFixture(t, s3Config(s).WithDataClass("GLACIER_IR"), s3Store{s})
	f.backup(t, "a")
	features := f.a.Features
	f.a.Features = slices.DeleteFunc(slices.Clone(features), func(x string) bool { return x == storageClassFeature })
	want := "upgrade this agent first"
	if run, err := f.c.RunJob(ctx, f.job.ID, "manual"); err != nil || run.Status != catalog.RunFailed || !strings.Contains(run.Error, want) {
		t.Errorf("backup: %+v %v", run, err)
	}
	if _, err := f.c.MaintainRepository(ctx, f.job.RepositoryID); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("maintenance: %v", err)
	}
	if _, err := f.c.AssignAgent(ctx, f.job.RepositoryID, f.job.AgentID, ""); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("assigning: %v", err)
	}
	other := s3Config(s)
	other.S3.Prefix = "y/"
	n := len(s.Objects())
	if _, _, err := f.c.AddRepository(ctx, "y", other.WithDataClass("STANDARD_IA"), "", f.job.AgentID); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("creating: %v", err)
	}
	if len(s.Objects()) != n {
		t.Error("something was created")
	}
	// Without a class nothing changes for an older agent.
	if _, _, err := f.c.AddRepository(ctx, "y", other, "", f.job.AgentID); err != nil {
		t.Error(err)
	}
}

func TestClassForm(t *testing.T) {
	ctx := context.Background()
	s := s3test.Start(t, s3test.MD5)
	c, job, _ := setupJob(t)
	srv := httptest.NewServer(NewHandler(c))
	defer srv.Close()
	client := authedClient(t, c, srv)
	shows(t, client, srv.URL+"/repositories", "Glacier Instant Retrieval: $0.004 a GB per month, $0.03 a GB to read back, charged for at least 90 days",
		"One Zone-IA: price not known here, one location only", "Infrequent Access: $0.01 a GB per month")
	form := url.Values{"name": {"cold"}, "kind": {"s3"}, "agent": {job.AgentID}, "s3_endpoint": {s.Endpoint}, "s3_bucket": {"bucket"}, "s3_prefix": {"z/"},
		"s3_region": {"us-east-1"}, "s3_access_key": {"id"}, "s3_secret": {"secret"}, "s3_insecure": {"on"}, "s3_class": {"other"}}
	for class, endpoint := range map[string]string{"": s.Endpoint, "no spaces": s.Endpoint, "GLACIER": s.Endpoint, "deep_archive": s.Endpoint,
		"NEARLINE": "s3.us-east-1.amazonaws.com", "STANDARD_IA": "s3.wasabisys.com"} {
		form.Set("s3_class_other", class)
		form.Set("s3_endpoint", endpoint)
		if _, err := repoConfigFromForm(form); err == nil {
			cfg, _ := repoConfigFromForm(form)
			if _, _, err := c.AddRepository(ctx, "cold", cfg, "", job.AgentID); err == nil {
				t.Errorf("%q at %s was accepted", class, endpoint)
			}
		}
	}
	if len(s.Objects()) != 0 {
		t.Fatal("something was created")
	}
	form.Set("s3_endpoint", s.Endpoint)
	form.Set("s3_class_other", "cold_ir")
	postPage(t, client, srv.URL+"/repositories", form)
	repo, err := c.Catalog.RepositoryByName(ctx, "cold")
	if err != nil || repo.Config.DataClass() != "COLD_IR" {
		t.Fatalf("%q %v", repo.Config.DataClass(), err)
	}
	plain := repo.Config.WithDataClass("")
	if repo.Config.Fingerprint() != plain.Fingerprint() {
		t.Error("the class changes the fingerprint")
	}

	// The prices of a class are entered with the others.
	shows(t, client, srv.URL+"/costs/edit?repo="+repo.ID, "Storage class COLD_IR")
	shows(t, client, srv.URL+"/costs/edit?repo="+repo.ID+"&use=aws-s3", "Storage class Standard-IA", "Storage class COLD_IR", `value="0.0125"`)
	prices := url.Values{"repo": {repo.ID}, "name": {"cloud"}, "currency": {"USD"}, "kind": {"gb"}, "gb": {"1000"}, "storage": {"0.02"},
		"class": {"COLD_IR", "UNUSED"}, "class_storage_COLD_IR": {"0.004"}, "class_min_days_COLD_IR": {"90"}}
	for field, bad := range map[string]string{"class_storage_COLD_IR": "-1", "class_min_days_COLD_IR": "x", "class_reads_COLD_IR": "1e9"} {
		wrong := url.Values{}
		for k, v := range prices {
			wrong[k] = v
		}
		wrong.Set(field, bad)
		if _, err := pricesFromForm(wrong); err == nil {
			t.Errorf("%s = %s was accepted", field, bad)
		}
	}
	postPage(t, client, srv.URL+"/costs/edit", prices)
	a, err := c.Catalog.RepositoryAccount(ctx, repo.ID)
	if err != nil || len(a.Prices.Classes) != 1 || *a.Prices.Classes["COLD_IR"].Storage != 4000 || a.Prices.Classes["COLD_IR"].MinDays != 90 {
		t.Fatalf("%+v %v", a.Prices.Classes, err)
	}

	for keep, warns := range map[catalog.Retention]bool{{Latest: 10, Daily: 7}: true, {Daily: 90}: false, {Latest: 90}: false, {Hourly: 48}: true} {
		if got := earlyDeletion(keep, repo.Config, a.Prices); (got != "") != warns {
			t.Errorf("%+v: %q", keep, got)
		}
		if got := earlyDeletion(keep, plain, a.Prices); got != "" {
			t.Errorf("Standard: %q", got)
		}
	}
}
