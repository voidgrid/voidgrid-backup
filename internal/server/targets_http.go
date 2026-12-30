package server

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/voidgrid/voidgrid-backup/internal/catalog"
)

// targetsView is the Targets section of a job's page.
type targetsView struct {
	Rows     []targetRow
	Current  int
	Main     *catalog.Job         // set on the page of a further target
	Repos    []catalog.Repository // that can be added
	Schedule string
	Keep     catalog.Retention
	Error    string
}

func (u *ui) targetsView(ctx context.Context, j catalog.Job, agents []catalog.Agent, repos []catalog.Repository) targetsView {
	v := targetsView{}
	rows, err := u.targetRows(ctx, j, agents, repos)
	if err != nil {
		v.Error = err.Error()
		return v
	}
	v.Rows = rows
	states := make([]string, len(rows))
	for i, r := range rows {
		states[i] = r.State
	}
	v.Current, _ = countCopies(states)
	main := rows[0].Job
	if j.CopyOf != "" {
		v.Main = &main
	}
	v.Schedule, v.Keep = main.Schedule, main.Keep
	offered, err := u.c.ReposFor(ctx, main.AgentID)
	if err != nil {
		v.Error = err.Error()
	}
	for _, r := range offered {
		if !r.InitializedAt.IsZero() && !slices.ContainsFunc(rows, func(t targetRow) bool { return t.RepositoryID == r.ID }) {
			v.Repos = append(v.Repos, r)
		}
	}
	return v
}

func (u *ui) addTarget(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f := r.PostForm
	in := TargetInput{RepositoryID: f.Get("repository"), Schedule: f.Get("schedule"), Enabled: f.Get("enabled") != ""}
	var job catalog.Job
	var err error
	if in.Keep, err = keepFromForm(f); err == nil {
		job, err = u.c.AddTarget(r.Context(), id, in)
	}
	switch {
	case errors.Is(err, catalog.ErrNotFound) && job.ID == "":
		redirectNotice(w, r, "/jobs", "Target not added: that job or repository does not exist.")
	case errors.Is(err, ErrRunning):
		redirectNotice(w, r, "/jobs/"+id, "Target not added: wait for the running backup or restore to finish.")
	case err != nil:
		redirectNotice(w, r, "/jobs/"+id, "Target not added: "+err.Error())
	default:
		redirectNotice(w, r, "/jobs/"+job.ID, "Added the target "+job.Name+". Its first backup uploads everything.")
	}
}
