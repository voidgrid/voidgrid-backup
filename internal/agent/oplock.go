package agent

import (
	"context"
	"sync"

	"google.golang.org/grpc/status"
)

// opKind is what an operation may run beside.
type opKind int

const (
	// opRepo only uses a repository (checks, maintenance, deletes): it runs
	// beside anything but opAlone.
	opRepo opKind = iota
	// opBackup reads this host's data, and may stop the containers it is
	// about: not beside a restore, nor another backup with the same key.
	opBackup
	// opRestore changes this host's data: not beside a backup or a restore.
	opRestore
	// opAlone replaces or removes a whole repository: beside nothing.
	opAlone
)

type op struct {
	kind opKind
	key  string // the stack or VM an opBackup is about, "" for none
}

func (o op) clashes(with op) bool {
	switch {
	case o.kind == opAlone || with.kind == opAlone:
		return true
	case o.kind == opRepo || with.kind == opRepo:
		return false
	case o.kind == opRestore || with.kind == opRestore:
		return true
	}
	return o.key != "" && o.key == with.key
}

// opLock lets a limited number of operations run at once. Each uses one
// connection to its repository's storage. An operation waiting for its turn
// gives up when its context ends: a run the operator cancelled, or one that
// timed out on the server, must not start anyway once there is room for it.
type opLock struct {
	mu      sync.Mutex
	limit   int // 0 counts as 1
	running []*opTurn
	waiting []*opTurn // oldest first
}

type opTurn struct {
	op
	ready chan struct{} // closed when it may run
}

// setLimit sets how many operations may run at once, at least one.
func (l *opLock) setLimit(n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.limit = n
	l.admit()
}

// overlapping says whether more than one operation is running.
func (l *opLock) overlapping() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.running) > 1
}

// lock waits for o's turn and returns the func that ends it, or the context's
// error as a gRPC status if ctx ends first.
func (l *opLock) lock(ctx context.Context, o op) (unlock func(), err error) {
	if ctx.Err() != nil { // a context that is already over never takes a turn
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	t := &opTurn{op: o, ready: make(chan struct{})}
	l.mu.Lock()
	l.waiting = append(l.waiting, t)
	l.admit()
	l.mu.Unlock()
	select {
	case <-t.ready:
		return func() { l.remove(t) }, nil
	case <-ctx.Done():
		l.remove(t) // it may have been admitted this very moment
		return nil, status.FromContextError(ctx.Err()).Err()
	}
}

func (l *opLock) remove(t *opTurn) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.running = without(l.running, t)
	l.waiting = without(l.waiting, t)
	l.admit()
}

func without(in []*opTurn, t *opTurn) []*opTurn {
	out := in[:0:0]
	for _, x := range in {
		if x != t {
			out = append(out, x)
		}
	}
	return out
}

// admit starts whatever may run now. One that clashes with an operation that
// has waited longer waits behind it, so a restore is not put off for ever by
// backups that keep overlapping. l.mu is held.
func (l *opLock) admit() {
	var still []*opTurn
	for _, t := range l.waiting {
		if len(l.running) >= max(l.limit, 1) || clashesAny(t, l.running) || clashesAny(t, still) {
			still = append(still, t)
			continue
		}
		l.running = append(l.running, t)
		close(t.ready)
	}
	l.waiting = still
}

func clashesAny(t *opTurn, others []*opTurn) bool {
	for _, x := range others {
		if t.clashes(x.op) {
			return true
		}
	}
	return false
}
