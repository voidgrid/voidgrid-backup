package engine

import (
	"context"
	"io"
	"slices"
	"testing"
)

func TestStackLeaveStopped(t *testing.T) {
	ctx := context.Background()
	f := newStackFixture(t)
	spec := f.spec()
	spec.Quiesce, spec.LeaveStopped = QuiesceStop, true

	res, err := f.e.BackupStack(ctx, f.r, f.dk, spec, Retention{Latest: 3})
	if err != nil || res.Err != nil || len(res.Warnings) != 0 {
		t.Fatalf("backup: %+v %v", res, err)
	}
	// The app stops first, the dumped database only afterwards; the agent never.
	if calls := f.fake.Calls(); !slices.Equal(calls, []string{"stop app1", "stop db1"}) {
		t.Fatalf("calls: %v", calls)
	}
	if !slices.Equal(res.Stopped, []string{"app1", "db1"}) || f.fake.State("self") != "running" {
		t.Fatalf("stopped: %v", res.Stopped)
	}
}

func TestStackLeaveStoppedRestartsOnFailure(t *testing.T) {
	ctx := context.Background()
	f := newStackFixture(t)
	f.fake.Exec = func(string, []string, io.Reader, io.Writer, io.Writer) int { return 1 } // the dump fails
	spec := f.spec()
	spec.Quiesce, spec.LeaveStopped = QuiesceStop, true

	res, err := f.e.BackupStack(ctx, f.r, f.dk, spec, Retention{Latest: 3})
	if err != nil {
		t.Fatal(err)
	}
	if res.Err == nil && len(res.Warnings) == 0 {
		t.Fatalf("a failed dump went unreported: %+v", res)
	}
	if len(res.Stopped) != 0 || f.fake.State("app1") != "running" || f.fake.State("db1") != "running" {
		t.Fatalf("not started again: %v %v", res.Stopped, f.fake.Calls())
	}
}

func TestPinnedSnapshotSurvivesRetention(t *testing.T) {
	ctx := context.Background()
	f := newStackFixture(t)
	backup := func() PathResult {
		t.Helper()
		res, err := f.e.BackupStack(ctx, f.r, f.dk, f.spec(), Retention{Latest: 1})
		if err != nil || res.Err != nil {
			t.Fatalf("backup: %+v %v", res, err)
		}
		return res
	}
	has := func(id string) bool {
		t.Helper()
		list, err := f.e.ListSnapshotsOf(ctx, f.r, "host-a", []string{"/stacks/notes"})
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range list {
			if s.ID == id {
				return true
			}
		}
		return false
	}

	pinned, err := f.e.PinSnapshot(ctx, f.r, backup().SnapshotID, true)
	if err != nil {
		t.Fatal(err)
	}
	backup()
	backup()
	if !has(pinned) {
		t.Fatal("retention deleted the pinned snapshot")
	}
	released, err := f.e.PinSnapshot(ctx, f.r, pinned, false)
	if err != nil {
		t.Fatal(err)
	}
	backup()
	if has(released) {
		t.Fatal("retention kept a released snapshot")
	}
}

func TestCheckOneSnapshot(t *testing.T) {
	ctx := context.Background()
	f := newStackFixture(t)
	var last string
	for range 2 {
		res, err := f.e.BackupStack(ctx, f.r, f.dk, f.spec(), Retention{Latest: 5})
		if err != nil || res.Err != nil {
			t.Fatalf("backup: %+v %v", res, err)
		}
		last = res.SnapshotID
	}
	all, err := f.e.Check(ctx, f.r, CheckOptions{})
	if err != nil || all.Snapshots != 2 {
		t.Fatalf("whole repository: %+v %v", all, err)
	}
	one, err := f.e.Check(ctx, f.r, CheckOptions{SnapshotID: last, VerifyPercent: 100})
	if err != nil || one.Snapshots != 1 || one.FilesRead == 0 || !one.OK() {
		t.Fatalf("one snapshot: %+v %v", one, err)
	}
	if _, err := f.e.Check(ctx, f.r, CheckOptions{SnapshotID: "0123456789abcdef0123456789abcdef"}); err == nil {
		t.Fatal("a missing snapshot passed the check")
	}
}
