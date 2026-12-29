package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/voidgrid/voidgrid-backup/internal/catalog"
	"github.com/voidgrid/voidgrid-backup/internal/notify"
)

func TestVerifyScheduleNext(t *testing.T) {
	old := time.Local
	t.Cleanup(func() { time.Local = old })
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	time.Local = loc
	at := func(s string) time.Time {
		v, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	run := func(start, trigger, ended string, attempt int) *catalog.VerifyRun {
		return &catalog.VerifyRun{StartedAt: at(start).UTC(), FinishedAt: at(start).Add(10 * time.Minute).UTC(), Trigger: trigger, Ended: ended, Attempt: attempt}
	}
	const sunday = "0 12 * * 0"
	for name, tc := range map[string]struct {
		cron, since string
		last        *catalog.VerifyRun
		due         string
		attempt     int
	}{
		"off":                 {"", "2026-03-02 08:00", nil, "", 0},
		"just set":            {sunday, "2026-03-02 08:00", nil, "2026-03-08 12:00", 1},
		"older run":           {sunday, "2026-03-10 08:00", run("2026-03-01 12:00", "schedule", "", 1), "2026-03-15 12:00", 1},
		"older failed run":    {sunday, "2026-03-10 08:00", run("2026-03-01 12:00", "schedule", "unable", 1), "2026-03-15 12:00", 1},
		"after a manual run":  {sunday, "2026-03-02 08:00", run("2026-03-08 13:00", "manual", "", 0), "2026-03-15 12:00", 1},
		"manual, unable":      {sunday, "2026-03-02 08:00", run("2026-03-08 13:00", "manual", "unable", 0), "2026-03-15 12:00", 1},
		"unable":              {sunday, "2026-03-02 08:00", run("2026-03-08 12:00", "schedule", "unable", 1), "2026-03-08 13:10", 2},
		"unable three times":  {sunday, "2026-03-02 08:00", run("2026-03-08 14:20", "schedule", "unable", 3), "2026-03-15 12:00", 1},
		"cancelled":           {sunday, "2026-03-02 08:00", run("2026-03-08 12:00", "schedule", "cancelled", 1), "2026-03-15 12:00", 1},
		"found damage":        {sunday, "2026-03-02 08:00", run("2026-03-08 12:00", "schedule", "", 1), "2026-03-15 12:00", 1},
		"clocks go forward":   {sunday, "2026-03-02 08:00", run("2026-03-22 12:00", "schedule", "", 1), "2026-03-29 12:00", 1},
		"clocks go back":      {sunday, "2026-03-02 08:00", run("2026-10-18 12:00", "schedule", "", 1), "2026-10-25 12:00", 1},
		"sooner than a retry": {"*/30 * * * *", "2026-03-02 08:00", run("2026-03-08 12:00", "schedule", "unable", 1), "2026-03-08 12:30", 2},
	} {
		due, attempt := VerifySchedule{Cron: tc.cron, Since: at(tc.since)}.next(tc.last)
		got := ""
		if !due.IsZero() {
			got = due.In(loc).Format("2006-01-02 15:04")
		}
		if got != tc.due || attempt != tc.attempt {
			t.Errorf("%s: %q, try %d", name, got, attempt)
		}
	}
}

// tickVerify runs the scheduler's step at a given time and waits for what it
// started. It returns how many verifies are recorded.
func (f *verifyFixture) tickVerify(t *testing.T, now time.Time) []catalog.VerifyRun {
	t.Helper()
	ctx := context.Background()
	list := func() []catalog.VerifyRun {
		runs, err := f.c.Catalog.ListVerifyRuns(ctx, f.job.RepositoryID, 20)
		if err != nil {
			t.Fatal(err)
		}
		return runs
	}
	before := len(list())
	due, _, err := f.c.nextVerify(ctx, f.job.RepositoryID)
	if err != nil {
		t.Fatal(err)
	}
	f.c.startVerifies(ctx, now)
	if due.IsZero() || now.Before(due) {
		time.Sleep(50 * time.Millisecond)
		if f.c.IsRunning(repoVerifyKey(f.job.RepositoryID)) {
			t.Fatal("a verify that is not due was started")
		}
	} else {
		waitFor(t, "the scheduled verify", func() bool {
			return len(list()) > before && !f.c.IsRunning(repoVerifyKey(f.job.RepositoryID))
		})
	}
	return list()
}

func TestScheduledVerify(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "repo")
	f := newVerifyFixture(t, fsRepoConfig(dir, 0, 0), dirStore(dir))
	f.backup(t, "a")
	var posts atomic.Int32
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer hook.Close()
	if err := f.c.SetNotifyConfig(ctx, notify.Config{Discord: &notify.DiscordConfig{Enabled: true, WebhookURL: hook.URL}}); err != nil {
		t.Fatal(err)
	}
	// Runs are recorded at the real time, so each is due again a day later.
	tomorrow := time.Now().Add(25 * time.Hour)

	if runs := f.tickVerify(t, tomorrow); len(runs) != 0 {
		t.Fatalf("it runs without a schedule: %+v", runs)
	}
	for _, bad := range []string{"soon", "0 0 30 2 *"} {
		if err := f.c.SetVerifySchedule(ctx, f.job.RepositoryID, bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	if err := f.c.SetVerifySchedule(ctx, f.job.RepositoryID, "@daily"); err != nil {
		t.Fatal(err)
	}
	if runs := f.tickVerify(t, time.Now()); len(runs) != 0 {
		t.Fatalf("it ran as soon as it was set: %+v", runs)
	}
	runs := f.tickVerify(t, tomorrow)
	if len(runs) != 1 || runs[0].Status != "ok" || runs[0].Trigger != "schedule" || runs[0].Attempt != 1 || runs[0].Kind != catalog.VerifyChecksums {
		t.Fatalf("%+v", runs)
	}
	if posts.Load() != 0 {
		t.Error("a good run sent a notification")
	}

	// Another verify, or a wipe, is on: it waits.
	for _, key := range []string{repoVerifyKey(f.job.RepositoryID), repoWipeKey(f.job.RepositoryID)} {
		f.c.inflight.start(key)
		f.c.startVerifies(ctx, tomorrow)
		time.Sleep(50 * time.Millisecond)
		f.c.inflight.done(key)
		if now, _ := f.c.Catalog.ListVerifyRuns(ctx, f.job.RepositoryID, 20); len(now) != 1 {
			t.Fatalf("it did not wait for %s", key)
		}
	}

	// The storage is away for longer than the tries last.
	if err := os.Rename(dir, dir+".away"); err != nil {
		t.Fatal(err)
	}
	for try := 1; try <= verifyAttempts; try++ {
		runs = f.tickVerify(t, tomorrow)
		if runs[0].Status != "failed" || runs[0].Ended != catalog.VerifyUnable || runs[0].Attempt != try {
			t.Fatalf("try %d: %+v", try, runs[0])
		}
		if want := int32(try / verifyAttempts); posts.Load() != want {
			t.Fatalf("%d notifications after try %d", posts.Load(), try)
		}
	}
	if due, attempt, _ := f.c.nextVerify(ctx, f.job.RepositoryID); attempt != 1 || due.Hour() != 0 {
		t.Errorf("after the last try: %s, try %d", due, attempt)
	}
	if err := os.RemoveAll(dir); err != nil { // an empty one Kopia may have made
		t.Fatal(err)
	}
	if err := os.Rename(dir+".away", dir); err != nil {
		t.Fatal(err)
	}

	id, b := f.dataPack(t)
	f.store.put(t, id, flipped(b))
	runs = f.tickVerify(t, tomorrow)
	if runs[0].Bad != 1 || runs[0].Ended != "" || runs[0].Attempt != 1 || posts.Load() != 2 {
		t.Fatalf("a bad pack: %d notifications, %+v", posts.Load(), runs[0])
	}

	if err := f.c.SetVerifySchedule(ctx, f.job.RepositoryID, ""); err != nil {
		t.Fatal(err)
	}
	if again := f.tickVerify(t, tomorrow); len(again) != len(runs) {
		t.Error("it runs after it was turned off")
	}
}

func TestVerifySchedulePages(t *testing.T) {
	ctx := context.Background()
	c, job, _ := setupJob(t)
	srv := httptest.NewServer(NewHandler(c))
	defer srv.Close()
	client := authedClient(t, c, srv)
	form := srv.URL + "/repositories/" + job.RepositoryID + "/verify/schedule"
	if page := get(t, client, srv.URL+"/repositories", "Verify on a schedule"); strings.Contains(page, "next verify") {
		t.Error("a repository has a schedule from the start")
	}
	for _, bad := range []string{"nonsense", ""} {
		postPage(t, client, form, url.Values{"mode": {"at"}, "cron": {bad}})
		if c.VerifySchedule(ctx, job.RepositoryID).Cron != "" {
			t.Errorf("%q was saved", bad)
		}
	}
	postPage(t, client, form, url.Values{"mode": {"at"}, "cron": {" 0 * * * * "}})
	since := c.VerifySchedule(ctx, job.RepositoryID).Since
	shows(t, client, srv.URL+"/repositories", "next verify", "0 * * * *")
	shows(t, client, srv.URL+"/schedule", "verify: local")
	postPage(t, client, form, url.Values{"mode": {"at"}, "cron": {"0 * * * *"}})
	if s := c.VerifySchedule(ctx, job.RepositoryID); !s.Since.Equal(since) {
		t.Error("saving the same schedule again put the next verify off")
	}
	postPage(t, client, form, url.Values{"mode": {"off"}, "cron": {"0 * * * *"}})
	if c.VerifySchedule(ctx, job.RepositoryID).Cron != "" {
		t.Error("it was not turned off")
	}
	if page := get(t, client, srv.URL+"/schedule", ""); strings.Contains(page, "verify: local") {
		t.Error("still on the Schedule page")
	}
}

func TestVerifyBarsDoNotClash(t *testing.T) {
	now := time.Date(2026, 3, 8, 10, 0, 0, 0, time.Local)
	slots := []maintSlot{
		{Repo: "r", Agent: "a", Start: now.Add(time.Hour), Dur: time.Hour},
		{Repo: "r", Agent: "a", Start: now.Add(time.Hour), Dur: time.Hour, Verify: true},
	}
	lanes, _, _, _ := buildTimeline(nil, slots, "agent", now, tlView{From: now, Span: 24 * time.Hour})
	if len(lanes) != 1 || lanes[0].Rows != 2 {
		t.Fatalf("%+v", lanes)
	}
	for _, b := range lanes[0].Bars {
		if b.Clash {
			t.Errorf("%s clashes", b.Name)
		}
	}
}
