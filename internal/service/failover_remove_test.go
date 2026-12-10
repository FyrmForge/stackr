package service

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	mflow "github.com/FyrmForge/stackr/internal/service/internal/flow/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/google/uuid"
)

// switchedRig is a rig after a switchover to w1, with a primary pooler running there.
func switchedRig(t *testing.T) (*failRig, Tile) {
	t.Helper()
	ctx := context.Background()
	r := newFailRig(t, false)
	_, err := r.n.orch.operated.SetPoolerPassword(ctx, r.inst, "pw")
	must(t, err)
	pt := r.tile()
	r.sims["ctl"].cs = append(r.sims["ctl"].cs, simCtr{Container: docker.Container{ID: "pool0", Name: "stackr-pooler", State: "running",
		Labels: map[string]string{tile.LabelTile: pt.ID, tile.LabelRole: mflow.PoolerRole}}})
	_, err = doSwitchover(r.n.orch, ctx, adminP(), r.inst.TileID, "w1")
	must(t, err)
	return r, pt
}

func (r *failRig) noPoolers(t *testing.T, pt Tile) {
	t.Helper()
	r.n.orch.vipAsync.Wait()
	for node, s := range r.sims {
		cs, _ := s.List(context.Background(), map[string]string{tile.LabelTile: pt.ID, tile.LabelRole: mflow.PoolerRole})
		if len(cs) != 0 {
			t.Errorf("a pooler is left on %s: %v", node, cs)
		}
	}
}

// Removing an instance after a switchover removes its pooler from the node
// the primary moved to, whichever job removes it.
func TestRemoveAfterSwitchoverLeavesNoPooler(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	run := &jobs.Run{Log: io.Discard}
	for name, remove := range map[string]func(*failRig, Tile) error{
		"tile delete": func(r *failRig, pt Tile) error {
			return r.n.orch.runDelete(ctx, run, tileJob{TileID: pt.ID})
		},
		"stack teardown": func(r *failRig, _ Tile) error {
			return r.n.orch.runStackTeardown(ctx, run, stackJob{StackID: r.n.stack})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, pt := switchedRig(t)
			_, old := r.members()
			must(t, r.n.orch.members.Delete(ctx, old))
			must(t, remove(r, pt))
			r.noPoolers(t, pt)
		})
	}
}

// A cascade takes the standbys first; a plain delete still refuses.
func TestStackTeardownRemovesStandbys(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	run := &jobs.Run{Log: io.Discard}

	r := newFailRig(t, false)
	err := r.n.orch.runDelete(ctx, run, tileJob{TileID: r.inst.TileID})
	if err == nil || !strings.Contains(err.Error(), "has standbys") {
		t.Fatalf("plain delete with a standby = %v, want the refusal", err)
	}

	r, _ = switchedRig(t)
	must(t, r.n.orch.runStackTeardown(ctx, run, stackJob{StackID: r.n.stack}))
	if ms, _ := r.n.orch.members.List(ctx, r.inst.ID); len(ms) != 0 {
		t.Errorf("member rows left: %v", ms)
	}
	r.n.orch.vipAsync.Wait()
	for node, s := range r.sims {
		if len(s.cs) != 0 {
			t.Errorf("containers left on %s: %v", node, s.cs)
		}
	}
}

// A database serving a slice outside the cascade refuses before its
// standbys are touched.
func TestCascadeChecksSlicesBeforeRemovingStandbys(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newFailRig(t, false)
	o := r.n.orch
	from := "shop:dev:" + r.tile().Slug
	sl, err := o.tiles.Create(ctx, store.Tile{StackID: r.n.stack, EnvironmentID: r.n.dev.ID, Name: "db", Kind: tile.Slice, ProvisionFrom: &from})
	must(t, err)
	must(t, r.n.st.Provisions.Create(ctx, store.Provision{ID: uuid.NewString(), TileID: sl.ID, InstanceID: r.inst.ID, DBName: "a", DBUser: "a", DBPassword: "x", CreatedAt: time.Now()}))
	if err := o.removeStandbysOf(ctx, []store.Tile{r.tile()}); err == nil {
		t.Fatal("want the slice refusal")
	}
	if _, rep := r.members(); rep.ID == "" {
		t.Error("the standby was removed before the refusal")
	}
}
