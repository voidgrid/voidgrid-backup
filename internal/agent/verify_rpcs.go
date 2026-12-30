package agent

import (
	"context"

	"github.com/voidgrid/voidgrid-backup/internal/engine"
	"github.com/voidgrid/voidgrid-backup/internal/proto/agentpb"
)

// verifyOp checks a request's repository and waits for the agent's turn. Each
// call takes its own, so backups get in between the parts of a long verify.
func (a *Agent) verifyOp(ctx context.Context, repo *agentpb.Repository, what string, packs int) (context.Context, engine.Repo, func(), error) {
	r, err := toRepo(repo)
	if err != nil {
		return nil, r, nil, err
	}
	unlock, err := a.opMu.lock(ctx, op{kind: opRepo})
	if err != nil {
		return nil, r, nil, err
	}
	logStarted(what, r.ID, "packs", packs)
	return engine.WithNetworkRetry(ctx), r, unlock, nil
}

func (a *Agent) ListPacks(ctx context.Context, req *agentpb.ListPacksRequest) (*agentpb.ListPacksResponse, error) {
	ctx, r, unlock, err := a.verifyOp(ctx, req.GetRepository(), "verify: list packs", 0)
	if err != nil {
		return nil, err
	}
	defer unlock()
	packs, problems, err := a.engine.ListPacks(ctx, r, req.GetSnapshotId())
	if err != nil {
		return nil, err
	}
	resp := &agentpb.ListPacksResponse{Problems: problems, Packs: make([]*agentpb.PackInfo, 0, len(packs))}
	for _, p := range packs {
		resp.Packs = append(resp.Packs, &agentpb.PackInfo{Id: p.ID, Needed: p.Needed, MinSize: p.MinSize,
			Stored: p.Stored, Size: p.Size, Etag: p.ETag, StorageClass: p.Class})
	}
	return resp, nil
}

func (a *Agent) HashPacks(ctx context.Context, req *agentpb.HashPacksRequest) (*agentpb.HashPacksResponse, error) {
	ctx, r, unlock, err := a.verifyOp(ctx, req.GetRepository(), "verify: checksums", len(req.GetPackIds()))
	if err != nil {
		return nil, err
	}
	defer unlock()
	sums, unsupported, err := a.engine.HashPacks(ctx, r, req.GetPackIds())
	if err != nil {
		return nil, err
	}
	return &agentpb.HashPacksResponse{Sums: protoSums(sums), Unsupported: unsupported}, nil
}

func (a *Agent) ReadPacks(ctx context.Context, req *agentpb.ReadPacksRequest) (*agentpb.ReadPacksResponse, error) {
	ctx, r, unlock, err := a.verifyOp(ctx, req.GetRepository(), "verify: read packs", len(req.GetPackIds()))
	if err != nil {
		return nil, err
	}
	defer unlock()
	sums, err := a.engine.ReadPacks(ctx, r, req.GetPackIds())
	if err != nil {
		return nil, err
	}
	return &agentpb.ReadPacksResponse{Sums: protoSums(sums)}, nil
}

func (a *Agent) PackUsers(ctx context.Context, req *agentpb.PackUsersRequest) (*agentpb.PackUsersResponse, error) {
	ctx, r, unlock, err := a.verifyOp(ctx, req.GetRepository(), "verify: find affected backups", len(req.GetPackIds()))
	if err != nil {
		return nil, err
	}
	defer unlock()
	users, err := a.engine.PackUsers(ctx, r, req.GetPackIds())
	if err != nil {
		return nil, err
	}
	resp := &agentpb.PackUsersResponse{}
	for _, u := range users {
		resp.Users = append(resp.Users, &agentpb.PackUser{SnapshotId: u.SnapshotID, Host: u.Host, Path: u.Path,
			StartUnix: u.Start.Unix(), Example: u.Example})
	}
	return resp, nil
}

func protoSums(sums []engine.PackSum) []*agentpb.PackSum {
	out := make([]*agentpb.PackSum, 0, len(sums))
	for _, s := range sums {
		out = append(out, &agentpb.PackSum{Id: s.ID, Size: s.Size, Sha256: s.SHA256, Md5: s.MD5, Missing: s.Missing, Problem: s.Problem})
	}
	return out
}
