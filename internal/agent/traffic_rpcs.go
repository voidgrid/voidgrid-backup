package agent

import (
	"context"

	"github.com/voidgrid/voidgrid-backup/internal/proto/agentpb"
)

// Traffic hands out what was downloaded from each repository since the agent
// started. It does not wait for the operation lock.
func (a *Agent) Traffic(context.Context, *agentpb.TrafficRequest) (*agentpb.TrafficResponse, error) {
	resp := &agentpb.TrafficResponse{Epoch: a.epoch}
	for _, t := range a.engine.Traffic() {
		resp.Months = append(resp.Months, &agentpb.TrafficMonth{RepositoryId: t.RepoID, Month: t.Month,
			Down: t.Down, Writes: t.Writes, Reads: t.Reads,
			PackDown: t.PackDown, PackWrites: t.PackWrites, PackReads: t.PackReads})
	}
	return resp, nil
}
