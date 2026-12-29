package agent

import (
	"context"

	"github.com/voidgrid/voidgrid-backup/internal/proto/agentpb"
)

// maxPackRecords keeps a reply well under gRPC's message limit.
const maxPackRecords = 20_000

// TakePackRecords hands out noted pack checksums. Like Progress it does not
// wait for the operation lock: the notes have their own.
func (a *Agent) TakePackRecords(_ context.Context, req *agentpb.TakePackRecordsRequest) (*agentpb.TakePackRecordsResponse, error) {
	batch, recs, next, err := a.engine.TakePackRecords(req.GetRepositoryId(), req.GetOffset(), maxPackRecords)
	if err != nil {
		return nil, err
	}
	resp := &agentpb.TakePackRecordsResponse{Batch: batch, NextOffset: next}
	for _, r := range recs {
		resp.Records = append(resp.Records, &agentpb.PackRecord{Id: r.ID, Deleted: r.Deleted, Size: r.Size,
			Sha256: r.SHA256, Md5: r.MD5, UnixTime: r.At.Unix()})
	}
	return resp, nil
}

func (a *Agent) AckPackRecords(_ context.Context, req *agentpb.AckPackRecordsRequest) (*agentpb.AckPackRecordsResponse, error) {
	return &agentpb.AckPackRecordsResponse{}, a.engine.AckPackRecords(req.GetRepositoryId(), req.GetBatch())
}
