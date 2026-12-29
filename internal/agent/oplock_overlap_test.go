package agent

import (
	"context"
	"testing"
	"testing/synctest"
)

// started runs o in the background and returns a func that says whether it has
// its turn, and one that ends it.
func started(t *testing.T, l *opLock, o op) (has func() bool, end func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	got := make(chan func(), 1)
	go func() {
		if unlock, err := l.lock(ctx, o); err == nil {
			got <- unlock
		}
	}()
	synctest.Wait()
	return func() bool { synctest.Wait(); return len(got) == 1 }, func() {
		synctest.Wait()
		cancel()
		select {
		case unlock := <-got:
			unlock()
		default:
		}
		synctest.Wait()
	}
}

func TestOpLockOverlap(t *testing.T) {
	check, restore, alone := op{kind: opRepo}, op{kind: opRestore}, op{kind: opAlone}
	stack := func(n string) op { return op{kind: opBackup, key: "stack " + n} }
	paths := op{kind: opBackup}
	for _, tc := range []struct {
		name    string
		limit   int
		a, b    op
		overlap bool
	}{
		{"one at a time by default", 0, check, paths, false},
		{"backup during a check", 2, check, stack("a"), true},
		{"check during a backup", 2, stack("a"), check, true},
		{"two stacks", 2, stack("a"), stack("b"), true},
		{"the same stack", 2, stack("a"), stack("a"), false},
		{"two path jobs", 2, paths, paths, true},
		{"restore during a backup", 2, stack("a"), restore, false},
		{"backup during a restore", 2, restore, paths, false},
		{"restore during a check", 2, check, restore, true},
		{"wipe during a check", 2, check, alone, false},
		{"check during a move", 2, alone, check, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := &opLock{limit: tc.limit}
				hasA, endA := started(t, l, tc.a)
				hasB, endB := started(t, l, tc.b)
				if !hasA() || hasB() != tc.overlap {
					t.Fatalf("a=%v b=%v, want overlap %v", hasA(), hasB(), tc.overlap)
				}
				endA()
				if !hasB() {
					t.Fatal("the second never got its turn")
				}
				endB()
			})
		})
	}
}

func TestOpLockQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &opLock{limit: 2}
		_, end1 := started(t, l, op{kind: opBackup})
		hasRestore, endRestore := started(t, l, op{kind: opRestore})
		hasLater, endLater := started(t, l, op{kind: opBackup})
		hasCheck, endCheck := started(t, l, op{kind: opRepo})
		if hasRestore() || hasLater() || !hasCheck() {
			t.Fatal("a later backup overtook the waiting restore, or a check waited for it")
		}
		hasThird, endThird := started(t, l, op{kind: opRepo})
		if hasThird() {
			t.Fatal("three ran at once with a limit of two")
		}
		endThird()   // gives up while waiting
		endRestore() // likewise; the backup behind it needs a free place too
		endCheck()
		if !hasLater() {
			t.Fatal("cancelled operations still hold up the queue")
		}
		end1()
		endLater()
		if len(l.running)+len(l.waiting) != 0 {
			t.Fatalf("left over: %d running, %d waiting", len(l.running), len(l.waiting))
		}
	})
}
