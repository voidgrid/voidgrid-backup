package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/voidgrid/voidgrid-backup/internal/catalog"
)

// startVerify starts a verify of a repository in the background and goes back
// to the page it was asked for on.
func (u *ui) startVerify(w http.ResponseWriter, r *http.Request, repoID, back string, readAll bool) {
	rp, err := u.c.Catalog.Repository(r.Context(), repoID)
	switch {
	case err != nil:
		http.NotFound(w, r)
		return
	case rp.InitializedAt.IsZero():
		redirectNotice(w, r, back, rp.Name+" is not initialized yet.")
		return
	case u.c.IsRunning(repoVerifyKey(repoID)) || u.c.IsRunning(repoWipeKey(repoID)):
		redirectNotice(w, r, back, rp.Name+" is already being verified, or is being wiped.")
		return
	}
	if p, err := u.c.pricing(r.Context(), rp); err == nil {
		if why := costRefused(r, u.c.verifyCost(r.Context(), rp, p, readAll)); why != "" {
			if back != "/repositories" {
				why += " It is on the Repositories page."
			}
			redirectNotice(w, r, back, why)
			return
		}
	}
	ctx := context.WithoutCancel(r.Context()) // the verify outlives the request
	go func() {
		if _, err := u.c.VerifyRepository(ctx, repoID, readAll); err != nil && !errors.Is(err, ErrRunning) {
			slog.Error("verify", "repo", repoID, "err", err)
		}
	}()
	redirectNotice(w, r, back, "Verifying "+rp.Name+". Progress and the result are on the Repositories page.")
}

func (u *ui) verifyRepository(w http.ResponseWriter, r *http.Request) {
	u.startVerify(w, r, r.PathValue("id"), "/repositories", r.FormValue("all") == "1")
}

func (u *ui) cancelVerify(w http.ResponseWriter, r *http.Request) {
	who, _ := u.c.Auth().CurrentUser(r)
	if err := u.c.CancelRun(repoVerifyKey(r.PathValue("id")), who); err != nil {
		redirectNotice(w, r, "/repositories", "No verify is running on this repository.")
		return
	}
	redirectNotice(w, r, "/repositories", "Cancelling the verify. What it checked so far is kept.")
}

func (u *ui) setVerifyPercent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := u.c.Catalog.Repository(r.Context(), id); err != nil {
		http.NotFound(w, r)
		return
	}
	if err := u.c.SetVerifyPercent(r.Context(), id, r.FormValue("percent")); err != nil {
		redirectNotice(w, r, "/repositories", err.Error())
		return
	}
	redirectNotice(w, r, "/repositories", "Saved.")
}

func (u *ui) setVerifySchedule(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rp, err := u.c.Catalog.Repository(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	expr := ""
	if r.FormValue("mode") == "at" {
		if expr = strings.TrimSpace(r.FormValue("cron")); expr == "" {
			redirectNotice(w, r, "/repositories", "Not changed: enter a cron expression, or choose off.")
			return
		}
	}
	if err := u.c.SetVerifySchedule(r.Context(), id, expr); err != nil {
		redirectNotice(w, r, "/repositories", "Not changed: "+err.Error())
		return
	}
	msg := rp.Name + " no longer verifies itself."
	if due, _, err := u.c.nextVerify(r.Context(), id); err == nil && !due.IsZero() {
		msg = "The next verify of " + rp.Name + " is at " + whenStr(due) + "."
	}
	redirectNotice(w, r, "/repositories", msg)
}

func (u *ui) ackVerify(w http.ResponseWriter, r *http.Request) {
	run, err := strconv.ParseInt(r.PathValue("run"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := u.c.Catalog.AckVerifyRun(r.Context(), r.PathValue("id"), run, time.Now()); err != nil {
		redirectNotice(w, r, "/", "Nothing to acknowledge.")
		return
	}
	redirectNotice(w, r, "/", "Acknowledged. The next verify reports it again if it is still there.")
}

// checkJob verifies the whole repository the job backs up to.
func (u *ui) checkJob(w http.ResponseWriter, r *http.Request) {
	j, err := u.c.Catalog.Job(r.Context(), r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	u.startVerify(w, r, j.RepositoryID, "/jobs/"+j.ID, false)
}

func (u *ui) checkSnapshot(w http.ResponseWriter, r *http.Request) {
	id, sid, all := r.PathValue("id"), r.PathValue("sid"), r.FormValue("all") == "1"
	j, err := u.c.Catalog.Job(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if u.c.IsRunning(id) {
		redirectNotice(w, r, "/jobs/"+id, ErrRunning.Error())
		return
	}
	if size, _, ok := u.c.snapshotSize(r.Context(), id, sid); all && ok {
		if why := costRefused(r, u.c.pageCost(r.Context(), j.RepositoryID).Read(size)); why != "" {
			redirectNotice(w, r, "/jobs/"+id, why)
			return
		}
	}
	ctx := context.WithoutCancel(r.Context()) // the check outlives the request
	go func() {
		if _, err := u.c.RunSnapshotCheck(ctx, id, sid, all); err != nil && !errors.Is(err, ErrRunning) {
			slog.Error("snapshot check", "job", id, "err", err)
		}
	}()
	redirectNotice(w, r, "/jobs/"+id, "Verifying that backup. The result appears under Runs.")
}

// repoVerify is what a repository's card shows about verifying.
type repoVerify struct {
	Running  bool
	Stage    string
	Progress *RunProgress
	Runs     []catalog.VerifyRun // newest first
	Percent  int
	// ReadSize is about how much Read all data downloads, "" when not known.
	ReadSize string
	Cron     string    // its schedule, "" for off
	Next     time.Time // when that is next due
}

func (u *ui) repoVerify(ctx context.Context, repoID string, stats *RepoStats) repoVerify {
	key := repoVerifyKey(repoID)
	v := repoVerify{Running: u.c.IsRunning(key), Stage: u.c.JobStage(key), Percent: u.c.VerifyPercent(ctx, repoID)}
	if p, ok := u.c.JobProgress(key); ok {
		v.Progress = &p
	}
	v.Cron = u.c.VerifySchedule(ctx, repoID).Cron
	v.Next, _, _ = u.c.nextVerify(ctx, repoID)
	v.Runs, _ = u.c.Catalog.ListVerifyRuns(ctx, repoID, 10)
	switch {
	case len(v.Runs) > 0 && v.Runs[0].Bytes > 0:
		v.ReadSize = HumanBytes(v.Runs[0].Bytes)
	case stats != nil:
		v.ReadSize = HumanBytes(stats.StoredBytes)
	}
	return v
}

// Last is the latest verify, nil before the first.
func (v repoVerify) Last() *catalog.VerifyRun {
	if len(v.Runs) == 0 {
		return nil
	}
	return &v.Runs[0]
}
