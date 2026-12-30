package server

import (
	"context"
	"sync"
)

// repoConcurrency is how many interactive calls (browsing, refreshing the
// snapshot list, measuring) may use one repository's storage at once. A
// Hetzner Storage Box allows 10 simultaneous connections in total, shared by
// every agent and by scheduled backups, which are never held back by this.
const repoConcurrency = 2

type repoGate struct {
	mu sync.Mutex
	m  map[string]chan struct{}
}

// acquire waits for a free slot on the repository, or for ctx to end. The
// returned func gives the slot back.
func (g *repoGate) acquire(ctx context.Context, repoID string) (func(), error) {
	ch := g.slots(repoID, repoConcurrency)
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// slots is the channel of key, which holds n at once.
func (g *repoGate) slots(key string, n int) chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.m == nil {
		g.m = map[string]chan struct{}{}
	}
	ch := g.m[key]
	if ch == nil {
		ch = make(chan struct{}, n)
		g.m[key] = ch
	}
	return ch
}
