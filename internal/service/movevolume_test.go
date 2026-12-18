package service

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
)

func overlaps(a, b []string) bool {
	return slices.ContainsFunc(a, func(x string) bool { return slices.Contains(b, x) })
}

// A move shares a lock with the backup, restore and wipe of every volume of its env.
func TestMoveLocksOverlapTheJobsOfItsVolumes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	n.orch.upgrading.Store(true) // hold the queue: the jobs only queue
	vol := func(slug string) Volume {
		v, err := n.orch.DeclareVolume(ctx, VolumeScope{Kind: "env", ID: n.dev.ID}, slug)
		must(t, err)
		return v
	}
	vb, vw, vr := vol("b"), vol("w"), vol("r")
	m := n.seedMove(t, "mv", n.dev.ID, move.Queued, true)
	ml, err := n.orch.moveLockSet(ctx, m)
	must(t, err)
	bj, err := n.orch.BackupNow(ctx, vb.ID, "", "volume", "live")
	must(t, err)
	wj, err := n.orch.WipeVolume(ctx, vw.ID, false, false)
	must(t, err)
	rj, err := n.orch.queueRestore(ctx, "run", vr, vr)
	must(t, err)
	for name, j := range map[string]Job{"backup": bj, "wipe": wj, "restore": rj} {
		row, err := n.st.Jobs.Get(ctx, j.ID)
		must(t, err)
		if !overlaps(ml, row.LockSet) {
			t.Errorf("%s locks %v do not meet the move's %v", name, row.LockSet, ml)
		}
	}
}

// A move queued behind a running backup of its volume waits (the screen says
// queued) and starts only after the backup ended.
func TestMoveWaitsForARunningBackupOfItsVolume(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	v, err := n.orch.DeclareVolume(ctx, VolumeScope{Kind: "env", ID: n.dev.ID}, "data")
	must(t, err)
	_ = v
	started, release := make(chan struct{}), make(chan struct{})
	n.ctlFake.OnTar = func(string) {
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
	}
	bj, err := n.orch.BackupNow(ctx, v.ID, "", "volume", "live")
	must(t, err)
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the backup never ran")
	}
	mj, err := n.startMove(n.admin, n.dev.ID, "w1", true)
	must(t, err)
	time.Sleep(400 * time.Millisecond)
	ms, _ := n.st.Moves.ListByEnv(ctx, n.dev.ID)
	if len(ms) != 1 || ms[0].Phase != move.Queued {
		t.Fatalf("the move ran beside the backup: %+v", ms)
	}
	if view, err := n.orch.RunsOn(ctx, ScopeEnv, n.dev.ID); err != nil || view.State != RunsOnQueued {
		t.Fatalf("runs on = %+v %v, want queued", view, err)
	}
	close(release)
	if bj = n.wait(t, bj); bj.State != job.Done {
		t.Fatalf("backup = %s %q", bj.State, bj.Error)
	}
	n.wait(t, mj)
	if ms, _ = n.st.Moves.ListByEnv(ctx, n.dev.ID); ms[0].Phase == move.Queued {
		t.Fatalf("the move never started: %+v", ms)
	}
}

// A paused container (a backup's, or one it left behind) is unpaused and then
// stopped before the copy: Docker cannot end a paused process cleanly.
func TestMoveStopsAPausedContainer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	n.ctlFake.Containers = []docker.Container{
		{ID: "c1", Name: "c1", State: "paused", Image: "nginx:1", Labels: map[string]string{tile.LabelTile: n.devT.ID, tile.LabelRole: "replica"}},
		{ID: "c2", Name: "c2", State: "exited", Image: "nginx:1", Labels: map[string]string{tile.LabelTile: n.devT.ID, tile.LabelRole: "replica"}},
	}
	must(t, moveEnv{n.orch}.Stop(ctx, n.dev.ID))
	calls := callNames(n.ctlFake)
	up, st := slices.Index(calls, "Unpause(c1)"), slices.Index(calls, "Stop(c1)")
	if up < 0 || st < up {
		t.Fatalf("calls = %v, want Unpause(c1) then Stop(c1)", calls)
	}
	if slices.Contains(calls, "Stop(c2)") {
		t.Fatalf("an exited container was stopped: %v", calls)
	}
}

// A run role container (an inline function an on_deploy left running) is
// stopped before the copy like a replica: it writes the volume too.
func TestMoveStopsARunRoleContainer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	n.ctlFake.Containers = []docker.Container{
		{ID: "r1", Name: "r1", State: "running", Image: "nginx:1", Labels: map[string]string{tile.LabelTile: n.devT.ID, tile.LabelRole: "run"}},
	}
	must(t, moveEnv{n.orch}.Stop(ctx, n.dev.ID))
	if calls := callNames(n.ctlFake); !slices.Contains(calls, "Stop(r1)") {
		t.Fatalf("calls = %v, want Stop(r1)", calls)
	}
}
