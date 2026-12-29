package agent

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/voidgrid/voidgrid-backup/internal/docker"
	"github.com/voidgrid/voidgrid-backup/internal/engine"
	"github.com/voidgrid/voidgrid-backup/internal/guard"
	"github.com/voidgrid/voidgrid-backup/internal/proto/agentpb"
)

func (a *Agent) dockerClient() (*docker.Client, error) {
	if a.docker == nil {
		return nil, status.Error(codes.FailedPrecondition, "this agent has no Docker socket configured (-docker)")
	}
	return a.docker, nil
}

func (a *Agent) ListStacks(ctx context.Context, _ *agentpb.ListStacksRequest) (*agentpb.ListStacksResponse, error) {
	dk, err := a.dockerClient()
	if err != nil {
		return nil, err
	}
	stacks, err := dk.Stacks(ctx)
	if err != nil {
		return nil, err
	}
	resp := &agentpb.ListStacksResponse{}
	for _, st := range stacks {
		ps := &agentpb.Stack{Project: st.Project, WorkingDir: st.WorkingDir, ConfigFiles: st.ConfigFiles}
		for _, svc := range st.Services {
			pv := &agentpb.Service{
				Name: svc.Name, Container: svc.Container, Image: svc.Image, State: svc.State,
				DumpKind: svc.DumpKind, SqliteFiles: svc.SQLiteFiles, DuckdbFiles: svc.DuckDBFiles,
			}
			for _, m := range svc.Mounts {
				ro, _ := guard.ReadOnly(m.Source)
				pv.Mounts = append(pv.Mounts, &agentpb.Mount{Type: m.Type, Source: m.Source, Destination: m.Destination, Rw: m.RW, AgentReadOnly: ro})
			}
			ps.Services = append(ps.Services, pv)
		}
		resp.Stacks = append(resp.Stacks, ps)
	}
	return resp, nil
}

func (a *Agent) backupStack(ctx context.Context, r engine.Repo, spec *agentpb.StackSpec, leaveStopped bool, keep engine.Retention) (*agentpb.BackupResponse, error) {
	dk, err := a.dockerClient()
	if err != nil {
		return nil, err
	}
	res, err := a.engine.BackupStack(ctx, r, dk, engine.StackSpec{
		Project:    spec.GetProject(),
		WorkingDir: spec.GetWorkingDir(),
		Include:    spec.GetInclude(),
		Exclude:    spec.GetExclude(),
		Dumps:      spec.GetDumps(),
		Quiesce:    spec.GetQuiesce(),

		LeaveStopped: leaveStopped,
	}, keep)
	if err != nil {
		return nil, err
	}
	return &agentpb.BackupResponse{Results: []*agentpb.PathResult{toPathResult(res)}, StoppedContainers: res.Stopped}, nil
}

// StartContainers starts what an archive stopped, when the archive failed.
func (a *Agent) StartContainers(ctx context.Context, req *agentpb.StartContainersRequest) (*agentpb.StartContainersResponse, error) {
	dk, err := a.dockerClient()
	if err != nil {
		return nil, err
	}
	// No turn to wait for: the stack is down until this is done.
	if err := engine.StartContainers(ctx, dk, req.GetIds()); err != nil {
		return nil, err
	}
	return &agentpb.StartContainersResponse{}, nil
}

// PinSnapshot keeps a snapshot from retention, or releases it.
func (a *Agent) PinSnapshot(ctx context.Context, req *agentpb.PinSnapshotRequest) (*agentpb.PinSnapshotResponse, error) {
	r, err := toRepo(req.GetRepository())
	if err != nil {
		return nil, err
	}
	unlock, lerr := a.opMu.lock(ctx, op{kind: opRepo})
	if lerr != nil {
		return nil, lerr
	}
	defer unlock()
	id, err := a.engine.PinSnapshot(ctx, r, req.GetSnapshotId(), req.GetPinned())
	if err != nil {
		return nil, err
	}
	return &agentpb.PinSnapshotResponse{SnapshotId: id}, nil
}

func (a *Agent) RestoreStack(ctx context.Context, req *agentpb.RestoreStackRequest) (*agentpb.RestoreResponse, error) {
	r, err := toRepo(req.GetRepository())
	if err != nil {
		return nil, err
	}
	// Docker is only needed to stop the stack for an in-place restore; a
	// restore into a directory also works on a host that has none.
	var dk *docker.Client
	if req.GetTargetRoot() == "" {
		if dk, err = a.dockerClient(); err != nil {
			return nil, err
		}
	}
	unlock, lerr := a.opMu.lock(ctx, op{kind: opRestore})
	if lerr != nil {
		return nil, lerr
	}
	defer unlock()
	logStarted("restore started", r.ID, "stack", req.GetSnapshotId(), "target", req.GetTargetRoot())
	st, err := a.engine.RestoreStack(ctx, r, dk, req.GetSnapshotId(), req.GetTargetRoot(), req.GetStopStack())
	if err != nil {
		return nil, err
	}
	return toRestoreResponse(st), nil
}

func (a *Agent) ImportDump(ctx context.Context, req *agentpb.ImportDumpRequest) (*agentpb.ImportDumpResponse, error) {
	r, err := toRepo(req.GetRepository())
	if err != nil {
		return nil, err
	}
	dk, err := a.dockerClient()
	if err != nil {
		return nil, err
	}
	unlock, lerr := a.opMu.lock(ctx, op{kind: opRestore})
	if lerr != nil {
		return nil, lerr
	}
	defer unlock()
	out, err := a.engine.ImportDump(ctx, r, dk, req.GetSnapshotId(), req.GetService())
	if err != nil {
		return nil, err
	}
	return &agentpb.ImportDumpResponse{Output: out}, nil
}
