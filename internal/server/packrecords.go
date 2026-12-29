package server

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/voidgrid/voidgrid-backup/internal/catalog"
	"github.com/voidgrid/voidgrid-backup/internal/proto/agentpb"
)

// packBatch is how many notes the server's own engine is asked for at once.
const packBatch = 20_000

// collectPackRecords moves the pack checksums that agent (or the server's own
// engine) has noted for repo into the catalog. It is called after every
// operation that writes to a repository, whether that worked or not. A failure
// is only logged: the notes stay where they are and the next call gets them.
func (c *Controller) collectPackRecords(ctx context.Context, repoID string, agent catalog.Agent) {
	// One at a time per place, so a batch is never saved again after a later one.
	m, _ := c.packLocks.LoadOrStore(agent.ID+" "+repoID, new(sync.Mutex))
	mu := m.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()

	ctx = context.WithoutCancel(ctx)
	var err error
	if agent.ID == ServerHost {
		err = c.collectFromServer(ctx, repoID)
	} else {
		err = c.collectFromAgent(ctx, repoID, agent)
	}
	if err != nil {
		slog.Warn("collect pack checksums; they are kept and collected next time", "repo", repoID, "from", agent.Name, "err", err)
	}
}

// collectAllPackRecords collects from everyone who may have written to repo.
func (c *Controller) collectAllPackRecords(ctx context.Context, repoID string) {
	c.collectPackRecords(ctx, repoID, serverAsAgent)
	ids, err := c.Catalog.RepositoryAgents(ctx, repoID)
	if err != nil {
		slog.Warn("collect pack checksums", "repo", repoID, "err", err)
		return
	}
	for _, id := range ids {
		if a, err := c.Catalog.Agent(ctx, id); err == nil && a.LastError == "" {
			c.collectPackRecords(ctx, repoID, a)
		}
	}
}

func (c *Controller) collectFromServer(ctx context.Context, repoID string) error {
	if c.Engine == nil {
		return nil
	}
	for offset := int64(0); ; {
		batch, recs, next, err := c.Engine.TakePackRecords(repoID, offset, packBatch)
		if err != nil || batch == "" {
			return err
		}
		changes := make([]catalog.PackChange, 0, len(recs))
		for _, r := range recs {
			changes = append(changes, catalog.PackChange{Deleted: r.Deleted, PackRecord: catalog.PackRecord{ID: r.ID, Size: r.Size,
				SHA256: r.SHA256, MD5: r.MD5, Origin: catalog.PackUploaded, RecordedAt: r.At}})
		}
		if err := c.Catalog.ApplyPackChanges(ctx, repoID, changes); err != nil {
			return fmt.Errorf("save them: %w", err)
		}
		if next == 0 {
			return c.Engine.AckPackRecords(repoID, batch)
		}
		offset = next
	}
}

func (c *Controller) collectFromAgent(ctx context.Context, repoID string, agent catalog.Agent) error {
	_, err := withAgentFrom(ctx, c, agent, browseTimeout, func(ctx context.Context, cl agentpb.AgentClient) (struct{}, error) {
		var none struct{}
		ping, err := cl.Ping(ctx, &agentpb.PingRequest{})
		if err != nil || !slices.Contains(ping.GetFeatures(), packRecordsFeature) {
			return none, err // an older agent notes nothing
		}
		for offset := int64(0); ; {
			resp, err := cl.TakePackRecords(ctx, &agentpb.TakePackRecordsRequest{RepositoryId: repoID, Offset: offset})
			if err != nil || resp.GetBatch() == "" {
				return none, err
			}
			changes := make([]catalog.PackChange, 0, len(resp.GetRecords()))
			for _, r := range resp.GetRecords() {
				changes = append(changes, catalog.PackChange{Deleted: r.GetDeleted(), PackRecord: catalog.PackRecord{ID: r.GetId(), Size: r.GetSize(),
					SHA256: r.GetSha256(), MD5: r.GetMd5(), Origin: catalog.PackUploaded, RecordedAt: time.Unix(r.GetUnixTime(), 0)}})
			}
			if err := c.Catalog.ApplyPackChanges(ctx, repoID, changes); err != nil {
				return none, fmt.Errorf("save them: %w", err)
			}
			if resp.GetNextOffset() == 0 {
				_, err := cl.AckPackRecords(ctx, &agentpb.AckPackRecordsRequest{RepositoryId: repoID, Batch: resp.GetBatch()})
				return none, err
			}
			offset = resp.GetNextOffset()
		}
	})
	return err
}
