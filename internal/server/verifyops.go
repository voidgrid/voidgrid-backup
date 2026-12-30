package server

import (
	"context"
	"time"

	"google.golang.org/grpc"

	"github.com/voidgrid/voidgrid-backup/internal/catalog"
	"github.com/voidgrid/voidgrid-backup/internal/engine"
	"github.com/voidgrid/voidgrid-backup/internal/proto/agentpb"
)

// bigReply allows the list of every pack in a very large repository, about 100
// bytes each.
const bigReply = 1 << 30

// packOps asks an agent, or the server's own engine, about a repository's
// packs. The caller holds the connection to the storage.
type packOps struct {
	c    *Controller
	at   catalog.Agent
	repo catalog.Repository
}

func (p packOps) list(ctx context.Context, snapshotID string) (packs []engine.PackInfo, problems []string, err error) {
	packs, err = runHeld(ctx, p.c, p.at, p.repo, runTimeout, func(ctx context.Context, r engine.Repo) (out []engine.PackInfo, err error) {
		out, problems, err = p.c.Engine.ListPacks(ctx, r, snapshotID)
		return out, err
	}, func(ctx context.Context, cl agentpb.AgentClient) ([]engine.PackInfo, error) {
		resp, err := cl.ListPacks(ctx, &agentpb.ListPacksRequest{Repository: toProtoRepo(p.repo, p.at.ID), SnapshotId: snapshotID}, grpc.MaxCallRecvMsgSize(bigReply))
		problems = resp.GetProblems()
		out := make([]engine.PackInfo, 0, len(resp.GetPacks()))
		for _, i := range resp.GetPacks() {
			out = append(out, engine.PackInfo{ID: i.GetId(), Needed: i.GetNeeded(), MinSize: i.GetMinSize(),
				Stored: i.GetStored(), Size: i.GetSize(), ETag: i.GetEtag(), Class: i.GetStorageClass()})
		}
		return out, err
	})
	return packs, problems, err
}

func (p packOps) hash(ctx context.Context, ids []string) (sums []engine.PackSum, unsupported string, err error) {
	sums, err = runHeld(ctx, p.c, p.at, p.repo, runTimeout, func(ctx context.Context, r engine.Repo) (out []engine.PackSum, err error) {
		out, unsupported, err = p.c.Engine.HashPacks(ctx, r, ids)
		return out, err
	}, func(ctx context.Context, cl agentpb.AgentClient) ([]engine.PackSum, error) {
		resp, err := cl.HashPacks(ctx, &agentpb.HashPacksRequest{Repository: toProtoRepo(p.repo, p.at.ID), PackIds: ids})
		unsupported = resp.GetUnsupported()
		return engineSums(resp.GetSums()), err
	})
	return sums, unsupported, err
}

func (p packOps) read(ctx context.Context, ids []string) ([]engine.PackSum, error) {
	return runHeld(ctx, p.c, p.at, p.repo, runTimeout, func(ctx context.Context, r engine.Repo) ([]engine.PackSum, error) {
		return p.c.Engine.ReadPacks(ctx, r, ids)
	}, func(ctx context.Context, cl agentpb.AgentClient) ([]engine.PackSum, error) {
		resp, err := cl.ReadPacks(ctx, &agentpb.ReadPacksRequest{Repository: toProtoRepo(p.repo, p.at.ID), PackIds: ids})
		return engineSums(resp.GetSums()), err
	})
}

func (p packOps) users(ctx context.Context, ids []string) ([]engine.PackUser, error) {
	return runHeld(ctx, p.c, p.at, p.repo, runTimeout, func(ctx context.Context, r engine.Repo) ([]engine.PackUser, error) {
		return p.c.Engine.PackUsers(ctx, r, ids)
	}, func(ctx context.Context, cl agentpb.AgentClient) ([]engine.PackUser, error) {
		resp, err := cl.PackUsers(ctx, &agentpb.PackUsersRequest{Repository: toProtoRepo(p.repo, p.at.ID), PackIds: ids})
		out := make([]engine.PackUser, 0, len(resp.GetUsers()))
		for _, u := range resp.GetUsers() {
			out = append(out, engine.PackUser{SnapshotID: u.GetSnapshotId(), Host: u.GetHost(), Path: u.GetPath(),
				Start: time.Unix(u.GetStartUnix(), 0), Example: u.GetExample()})
		}
		return out, err
	})
}

// folders reads every folder listing in the repository and test restores a
// small backup. It returns what was restored and what is wrong.
func (p packOps) folders(ctx context.Context) (restored string, problems []string, err error) {
	problems, err = runHeld(ctx, p.c, p.at, p.repo, runTimeout, func(ctx context.Context, r engine.Repo) ([]string, error) {
		res, err := p.c.Engine.Check(ctx, r, engine.CheckOptions{TestRestoreMaxBytes: checkTestRestoreMaxBytes})
		restored = res.TestRestore
		return checkProblems(res.Errors, res.TestRestore, res.TestRestoreError), err
	}, func(ctx context.Context, cl agentpb.AgentClient) ([]string, error) {
		res, err := cl.Check(ctx, &agentpb.CheckRequest{Repository: toProtoRepo(p.repo, p.at.ID), TestRestoreMaxBytes: checkTestRestoreMaxBytes})
		restored = res.GetTestRestore()
		return checkProblems(res.GetErrors(), res.GetTestRestore(), res.GetTestRestoreError()), err
	})
	return restored, problems, err
}

func checkProblems(errs []string, restored, restoreErr string) []string {
	if restoreErr != "" {
		return append(errs, "test restore of "+restored+": "+restoreErr)
	}
	return errs
}

func engineSums(in []*agentpb.PackSum) []engine.PackSum {
	out := make([]engine.PackSum, 0, len(in))
	for _, s := range in {
		out = append(out, engine.PackSum{ID: s.GetId(), Size: s.GetSize(), SHA256: s.GetSha256(), MD5: s.GetMd5(),
			Missing: s.GetMissing(), Problem: s.GetProblem()})
	}
	return out
}
