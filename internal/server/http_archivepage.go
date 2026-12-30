package server

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/voidgrid/voidgrid-backup/internal/catalog"
	"github.com/voidgrid/voidgrid-backup/internal/proto/agentpb"
)

// onHostTimeout is how long the Archive page waits for a host to say which
// stacks it still has, so one unreachable host does not hold up the page.
const onHostTimeout = 5 * time.Second

// archivedRow is one archived stack.
type archivedRow struct {
	Job      jobRow
	Size     int64 // of the pinned snapshot, 0 when the list does not have it
	Verified time.Time
	Cost     costEstimate // of Read all data
	OnHost   string       // "still present", "no containers" or "unknown"
}

type archivePage struct {
	base
	Agents []catalog.Agent
	// Agent is the host picked for "Archive a stack", and Stacks are its
	// stacks that are not archived.
	Agent       catalog.Agent
	Picked      bool
	Stacks      []stackView
	Repos       []catalog.Repository
	DefaultRepo string
	Running     []jobRow // archives in progress
	Rows        []archivedRow
}

// dict builds a map for a template that takes several values.
func dict(kv ...any) map[string]any {
	m := map[string]any{}
	for i := 0; i+1 < len(kv); i += 2 {
		if k, ok := kv[i].(string); ok {
			m[k] = kv[i+1]
		}
	}
	return m
}

func (u *ui) archivePage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p := archivePage{base: u.newBase("Archive", "archive", r)}
	jobs, err := u.c.Catalog.ListJobs(ctx)
	if err == nil {
		p.Agents, err = u.c.Catalog.ListAgents(ctx)
	}
	repos, rerr := u.c.Catalog.ListRepositories(ctx)
	if err == nil {
		err = rerr
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	for _, j := range jobs {
		if j.Stack == nil {
			continue
		}
		if j.ArchivedAt.IsZero() {
			if run, err := u.c.Catalog.LastRun(ctx, j.ID, "archive"); err == nil && run.Status == catalog.RunRunning {
				p.Running = append(p.Running, u.jobRow(ctx, j, p.Agents, repos))
			}
			continue
		}
		p.Rows = append(p.Rows, u.archivedRow(ctx, j, p.Agents, repos))
	}
	u.fillOnHost(ctx, p.Agents, p.Rows)

	if id := r.URL.Query().Get("agent"); id != "" {
		if p.Agent, err = u.c.Catalog.Agent(ctx, id); err != nil {
			http.NotFound(w, r)
			return
		}
		p.Picked = true
		if p.Repos, err = u.c.ReposFor(ctx, id); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		p.DefaultRepo = u.c.DefaultRepoFor(ctx, id, p.Repos)
		stacks, err := u.c.Stacks(ctx, id)
		if err != nil {
			p.Error = "Could not list stacks: " + err.Error()
		}
		p.Stacks = archivableStacks(id, stacks, jobs)
	}
	u.render(w, http.StatusOK, "archive", p)
}

// archivableStacks are the host's stacks that are not archived, each with the
// job that already backs it up and that job's dump choices.
func archivableStacks(agentID string, stacks []*agentpb.Stack, jobs []catalog.Job) []stackView {
	var out []stackView
next:
	for _, st := range stacks {
		v := buildStackView(st)
		for _, j := range jobs {
			if j.AgentID != agentID || j.Stack == nil || j.Stack.Project != st.GetProject() {
				continue
			}
			if j.CopyOf != "" {
				v.Copies++
				continue
			}
			if !j.ArchivedAt.IsZero() {
				continue next
			}
			v.Job = &j
			for i := range v.Dumps {
				if kind := j.Stack.Dumps[v.Dumps[i].Service]; kind != "" {
					v.Dumps[i].Default = kind
				} else {
					v.Dumps[i].Default = "none"
				}
			}
		}
		out = append(out, v)
	}
	return out
}

func (u *ui) archivedRow(ctx context.Context, j catalog.Job, agents []catalog.Agent, repos []catalog.Repository) archivedRow {
	row := archivedRow{Job: u.jobRow(ctx, j, agents, repos), OnHost: "unknown"}
	if snaps, err := u.c.Snapshots(ctx, j.ID); err == nil {
		for _, s := range snaps {
			if s.ID == j.ArchiveSnapshot {
				row.Size = s.Bytes
				row.Cost = u.c.pageCost(ctx, j.RepositoryID).Read(s.Bytes)
			}
		}
	}
	// Archiving does not verify, so only a check run since counts.
	if run, err := u.c.Catalog.LastRun(ctx, j.ID, "check"); err == nil && run.Status == catalog.RunSuccess && run.StartedAt.After(row.Verified) && covers(run, j.ArchiveSnapshot) {
		row.Verified = run.StartedAt
	}
	// So does a later verify of the whole repository.
	if runs, err := u.c.Catalog.ListVerifyRuns(ctx, j.RepositoryID, 1); err == nil && len(runs) > 0 && runs[0].Status == "ok" &&
		runs[0].StartedAt.After(j.ArchivedAt) && runs[0].StartedAt.After(row.Verified) {
		row.Verified = runs[0].StartedAt
	}
	return row
}

// covers says whether a check run looked at snapshot: a repository check does,
// a check of one other backup does not.
func covers(run catalog.Run, snapshot string) bool {
	return !strings.HasPrefix(run.Summary, "snapshot ") || strings.HasPrefix(run.Summary, "snapshot "+shortID(snapshot)+" ")
}

// fillOnHost asks each host that has archived stacks, all at once, whether
// their containers are still there. A host that does not answer stays unknown.
func (u *ui) fillOnHost(ctx context.Context, agents []catalog.Agent, rows []archivedRow) {
	var wg sync.WaitGroup
	for _, a := range agents {
		var mine []int
		for i := range rows {
			if rows[i].Job.AgentID == a.ID {
				mine = append(mine, i)
			}
		}
		if len(mine) == 0 {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := withAgentFrom(ctx, u.c, a, onHostTimeout, func(ctx context.Context, cl agentpb.AgentClient) (*agentpb.ListStacksResponse, error) {
				return cl.ListStacks(ctx, &agentpb.ListStacksRequest{})
			})
			if err != nil {
				return
			}
			present := map[string]bool{}
			for _, st := range resp.GetStacks() {
				present[st.GetProject()] = true
			}
			for _, i := range mine { // each row belongs to one host, so no two writers
				rows[i].OnHost = "no containers"
				if present[rows[i].Job.Stack.Project] {
					rows[i].OnHost = "still present"
				}
			}
		}()
	}
	wg.Wait()
}
