package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"

	"github.com/voidgrid/voidgrid-backup/internal/catalog"
)

// archiveStack archives a stack from its card: it creates the stack's job if
// there is none, records what the form ticked, and starts the archive.
func (u *ui) archiveStack(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("id")
	back := "/agents/" + agentID + "/stacks"
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f := r.PostForm
	sc := stackConfigFromForm(f)
	sc.Project, sc.WorkingDir, sc.Quiesce = f.Get("project"), f.Get("working_dir"), "stop"
	if f.Get("confirm") != sc.Project {
		redirectNotice(w, r, back, "Type the project name to confirm archiving; it stops the stack.")
		return
	}
	job, err := u.c.archiveJob(r.Context(), agentID, f.Get("repository"), sc)
	if err != nil {
		redirectNotice(w, r, back, "Not archived: "+err.Error())
		return
	}
	targets, err := u.c.jobTargets(r.Context(), job)
	if err != nil {
		redirectNotice(w, r, back, "Not archived: "+err.Error())
		return
	}
	if slices.ContainsFunc(targets, func(t catalog.Job) bool { return u.c.IsRunning(t.ID) }) {
		redirectNotice(w, r, back, ErrRunning.Error())
		return
	}
	ctx := context.WithoutCancel(r.Context()) // the archive outlives the request
	go func() {
		if _, err := u.c.Archive(ctx, job.ID); err != nil && !errors.Is(err, ErrRunning) {
			slog.Error("archive stack", "job", job.ID, "err", err)
		}
	}()
	to := "/jobs/" + job.ID
	if f.Get("from") == "archive" {
		to = "/archive"
	}
	redirectNotice(w, r, to, "Archiving "+sc.Project+". The stack is stopped while it is backed up and verified; the result appears under Runs.")
}

// archiveJob is the job an archive of the stack runs as: the one already
// backing it up, updated to the mounts and dumps chosen, or a new manual one.
func (c *Controller) archiveJob(ctx context.Context, agentID, repositoryID string, sc *catalog.StackConfig) (catalog.Job, error) {
	jobs, err := c.Catalog.ListJobs(ctx)
	if err != nil {
		return catalog.Job{}, err
	}
	for _, j := range jobs {
		if j.CopyOf != "" || j.AgentID != agentID || j.Stack == nil || j.Stack.Project != sc.Project {
			continue
		}
		return c.UpdateJob(ctx, j.ID, JobInput{Name: j.Name, Excludes: j.Excludes, Stack: sc,
			Schedule: j.Schedule, Keep: j.Keep, Enabled: j.Enabled})
	}
	name := sc.Project
	if _, err := c.Catalog.JobByName(ctx, name); err == nil {
		agent, aerr := c.Catalog.Agent(ctx, agentID)
		if aerr != nil {
			return catalog.Job{}, aerr
		}
		name += " (" + agent.Name + ")"
	}
	return c.AddJob(ctx, JobInput{Name: name, AgentID: agentID, RepositoryID: repositoryID, Stack: sc, Keep: catalog.DefaultRetention})
}

func (u *ui) unarchiveJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := u.c.Unarchive(r.Context(), id); err != nil {
		redirectNotice(w, r, "/jobs/"+id, "Not unarchived: "+err.Error())
		return
	}
	redirectNotice(w, r, "/jobs/"+id, "Unarchived. The schedule is off until you turn it on.")
}
