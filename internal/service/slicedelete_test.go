package service_test

import (
	"context"
	"testing"
)

// The drawer showed keep; another tab made it drop. Delete sent keep, so it is
// refused at once and nothing is queued.
func TestSliceDeleteRefusesMovedMode(t *testing.T) {
	ctx := context.Background()
	r := newKVRig(t)
	ps, err := r.env.Store.Provisions.ListByInstance(ctx, r.m.ID)
	r.must(err)
	id := ps[0].TileID
	_, err = r.o.SetSliceOnRemove(ctx, id, "drop")
	r.must(err)
	before, err := r.o.TileJobs(ctx, []string{id}, 50)
	r.must(err)

	const want = "On remove is drop now. Look again before you delete it."
	_, err = r.o.DeleteTileAs(ctx, id, "keep")
	if err == nil || err.Error() != want {
		t.Fatalf("delete keep = %v, want %q", err, want)
	}
	after, err := r.o.TileJobs(ctx, []string{id}, 50)
	r.must(err)
	if len(after) != len(before) {
		t.Errorf("a refused delete queued a job: %d before, %d after", len(before), len(after))
	}
}

// A delete queued under keep refuses at run time when the tile is drop by then.
func TestSliceDeleteJobRefusesMovedMode(t *testing.T) {
	ctx := context.Background()
	r := newKVRig(t)
	ps, err := r.env.Store.Provisions.ListByInstance(ctx, r.m.ID)
	r.must(err)
	id := ps[0].TileID
	_, err = r.o.SetSliceOnRemove(ctx, id, "drop")
	r.must(err)

	const want = "On remove is drop now. Look again before you delete it."
	if err := r.o.RunDeleteForTest(ctx, id, "keep"); err == nil || err.Error() != want {
		t.Fatalf("run keep = %v, want %q", err, want)
	}
	if _, err := r.o.SliceOf(ctx, id); err != nil {
		t.Errorf("the refused job touched the slice: %v", err)
	}
}
