package engine

import (
	"context"
	"strings"
	"time"

	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/content"

	"github.com/voidgrid/voidgrid-backup/internal/repocfg"
)

// Traffic is what the engine downloaded from one repository's storage in one
// calendar month (UTC) since it started. Requests are counted on S3 only,
// where they can cost money: Writes are uploads and listings.
type Traffic struct {
	RepoID, Month       string
	Down, Writes, Reads int64
	// The part of those that was data packs, which can be in a storage class
	// with its own prices.
	PackDown, PackWrites, PackReads int64
}

type trafficKey struct{}

// trafficCount adds to the counts of one repository.
type trafficCount struct {
	e        *Engine
	repoID   string
	requests bool
}

// countTraffic makes storage opened with the returned context count what is
// downloaded from it.
func (e *Engine) countTraffic(ctx context.Context, r Repo) context.Context {
	return context.WithValue(ctx, trafficKey{}, &trafficCount{e: e, repoID: r.ID, requests: r.Config.Kind == repocfg.KindS3})
}

// Traffic returns the counts since the engine started. They only ever grow.
func (e *Engine) Traffic() []Traffic {
	e.trafficMu.Lock()
	defer e.trafficMu.Unlock()
	out := make([]Traffic, 0, len(e.traffic))
	for _, t := range e.traffic {
		out = append(out, *t)
	}
	return out
}

// trafficFrom is the counter in a context, nil when there is none.
func trafficFrom(ctx context.Context) *trafficCount {
	c, _ := ctx.Value(trafficKey{}).(*trafficCount)
	return c
}

func (c *trafficCount) add(down, writes, reads int64) { c.addFor("", down, writes, reads) }

// addFor counts requests for one blob.
func (c *trafficCount) addFor(id blob.ID, down, writes, reads int64) {
	pack := strings.HasPrefix(string(id), string(content.PackBlobIDPrefixRegular))
	if c == nil {
		return
	}
	if !c.requests {
		writes, reads = 0, 0
	}
	key := [2]string{c.repoID, time.Now().UTC().Format("2006-01")}
	c.e.trafficMu.Lock()
	defer c.e.trafficMu.Unlock()
	t := c.e.traffic[key]
	if t == nil {
		if c.e.traffic == nil {
			c.e.traffic = map[[2]string]*Traffic{}
		}
		t = &Traffic{RepoID: key[0], Month: key[1]}
		c.e.traffic[key] = t
	}
	t.Down, t.Writes, t.Reads = t.Down+down, t.Writes+writes, t.Reads+reads
	if pack {
		t.PackDown, t.PackWrites, t.PackReads = t.PackDown+down, t.PackWrites+writes, t.PackReads+reads
	}
}

// counted wraps a storage when the context it is opened with has a counter.
func counted(ctx context.Context, st blob.Storage) blob.Storage {
	if c := trafficFrom(ctx); c != nil {
		c.add(0, 0, 1) // Kopia reads a settings file (.storageconfig) to open it
		return &countingStorage{Storage: st, c: c}
	}
	return st
}

type countingStorage struct {
	blob.Storage
	c *trafficCount
}

func (s *countingStorage) GetBlob(ctx context.Context, id blob.ID, offset, length int64, output blob.OutputBuffer) error {
	n := &countingBuffer{OutputBuffer: output}
	err := s.Storage.GetBlob(ctx, id, offset, length, n)
	s.c.addFor(id, n.n, 0, 1)
	return err
}

func (s *countingStorage) GetMetadata(ctx context.Context, id blob.ID) (blob.Metadata, error) {
	s.c.addFor(id, 0, 0, 1)
	return s.Storage.GetMetadata(ctx, id)
}

func (s *countingStorage) PutBlob(ctx context.Context, id blob.ID, data blob.Bytes, opts blob.PutOptions) error {
	s.c.addFor(id, 0, 1, 0)
	return s.Storage.PutBlob(ctx, id, data, opts)
}

func (s *countingStorage) ListBlobs(ctx context.Context, prefix blob.ID, f func(blob.Metadata) error) error {
	n := 0
	defer func() { s.c.add(0, listRequests(n), 0) }()
	return s.Storage.ListBlobs(ctx, prefix, func(bm blob.Metadata) error {
		n++
		return f(bm)
	})
}

// listRequests is how many requests list that many objects: 1000 come at once.
func listRequests(objects int) int64 { return int64(objects/1000) + 1 }

// countingBuffer counts all that arrives, also what a retry throws away.
type countingBuffer struct {
	blob.OutputBuffer
	n int64
}

func (b *countingBuffer) Write(p []byte) (int, error) {
	n, err := b.OutputBuffer.Write(p)
	b.n += int64(n)
	return n, err
}
