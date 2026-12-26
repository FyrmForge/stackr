package promote

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
)

// A promote that would take back a volume kept on another server is refused
// at plan time, before anything is applied.
func TestKeptVolumeOnAnotherServerBlocksThePlan(t *testing.T) {
	w := setup(t)
	w.f.D.Volumes.WithNode(func(context.Context, string, string) (string, error) { return "b", nil })
	v, _, err := w.f.D.Volumes.Declare(ctx, volume.Scope{Kind: "env", ID: w.dev.ID}, "data", nil)
	must(t, err)
	v, err = w.f.D.Volumes.Orphan(ctx, v)
	must(t, err)
	v.NodeID = "a"
	must(t, w.s.Volumes.Update(ctx, v))
	w.files["c1"] = shopFile
	p, err := w.f.Plan(ctx, w.dev.ID, w.release(t, "c1").ID, io.Discard)
	must(t, err)
	if !strings.Contains(strings.Join(p.Blockers, "\n"), "is kept on server a") {
		t.Errorf("blockers = %v", p.Blockers)
	}
}

// An operated tile added again takes its data volume back, which the file
// never names: the same refusal has to come at plan time.
func TestKeptVolumeOfADroppedDatabaseBlocksThePlan(t *testing.T) {
	w := setup(t)
	w.f.D.Volumes.WithNode(func(context.Context, string, string) (string, error) { return "b", nil })
	v, _, err := w.f.D.Volumes.Declare(ctx, volume.Scope{Kind: "env", ID: w.dev.ID}, "db-data", nil)
	must(t, err)
	v, err = w.f.D.Volumes.Orphan(ctx, v)
	must(t, err)
	v.NodeID = "a"
	must(t, w.s.Volumes.Update(ctx, v))
	w.files["c1"] = strings.Replace(shopFile, "base:\n  tiles:\n", "base:\n  tiles:\n    db: {engine: postgres}\n", 1)
	p, err := w.f.Plan(ctx, w.dev.ID, w.release(t, "c1").ID, io.Discard)
	must(t, err)
	if !strings.Contains(strings.Join(p.Blockers, "\n"), "db-data is kept on server a") {
		t.Errorf("blockers = %v", p.Blockers)
	}
}
