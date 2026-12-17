package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/vip"
)

// failRebuild is a node table whose rebuild fails: a node that answers rules
// one at a time but cannot take the whole table.
type failRebuild struct{ *vip.Table }

func (failRebuild) Rebuild(context.Context, map[string]vip.Entry, vip.Base) error {
	return errors.New("table down")
}

func (failRebuild) Merge(context.Context, map[string]vip.Entry, []string, vip.Base) error {
	return errors.New("table down")
}

// third adds an online worker with no VIP table: it is offline for the panel.
func (n *pmFix) third(t *testing.T) {
	t.Helper()
	must(t, n.st.Nodes.Create(context.Background(), store.Node{
		ID: "w2", Name: "w2", Slug: "w2", Role: node.Worker, Tags: "[]", RangeCIDR: "10.210.0.0/16",
		Status: node.StatusOnline, CreatedAt: time.Now(),
	}))
}

func (n *pmFix) breakTable(t *testing.T, nodeID string) {
	t.Helper()
	nv := n.orch.vip.(*nodeVIPs)
	nv.Attach(nodeID, failRebuild{nv.tables[nodeID].(*vip.Table)})
}

// moveJobDone runs the move's job to its end and gives the row and the job log.
func (n *pmFix) moveJobDone(t *testing.T, m EnvMove) (EnvMove, string) {
	t.Helper()
	ctx := context.Background()
	j, err := n.orch.enqueueMoveWas(ctx, m, "", "", nil)
	must(t, err)
	n.wait(t, j)
	got, err := n.st.Moves.Get(ctx, m.ID)
	must(t, err)
	_, l, err := n.orch.PollJob(ctx, j.ID, 0)
	must(t, err)
	return got, string(l.Chunk)
}

func (n *pmFix) dataTile(t *testing.T) {
	t.Helper()
	_, _, err := n.orch.volumes.Declare(context.Background(), volume.Scope{Kind: "env", ID: n.dev.ID}, "data", nil)
	must(t, err)
	tl := n.devT
	tl.Volumes = "data:/data"
	must(t, n.st.Tiles.Update(context.Background(), tl))
}

// A worker that is not part of the move, with no rule table, does not fail it.
func TestMoveIgnoresAnUnrelatedOfflineWorker(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	n.third(t)
	j, err := n.orch.MovePlacement(ctx, n.admin, "eu", "w1", "eu", false)
	must(t, err)
	if j = n.wait(t, j); j.State != job.Done {
		t.Fatalf("move job = %s %q", j.State, j.Error)
	}
}

// The source's table dying at the end, with the app already on the target, is
// not the target's failure either.
func TestMoveIgnoresTheSourceTableFailingAtTheEnd(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	n.breakTable(t, n.ctl.ID)
	j, err := n.orch.MovePlacement(ctx, n.admin, "eu", "w1", "eu", false)
	must(t, err)
	if j = n.wait(t, j); j.State != job.Done {
		t.Fatalf("move job = %s %q", j.State, j.Error)
	}
}

// A rollback starts the old side: the target's table being gone does not stop it.
func TestRollbackIgnoresTheTargetTableFailing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	n.breakTable(t, "w1")
	n.third(t)
	n.wFake.Err = map[string]error{"Run": context.DeadlineExceeded}
	j, err := n.startMove(n.admin, n.dev.ID, "w1", false)
	must(t, err)
	n.wait(t, j)
	ms, err := n.st.Moves.ListByEnv(ctx, n.dev.ID)
	must(t, err)
	if len(ms) != 1 || ms[0].Phase != move.RolledBack || strings.Contains(ms[0].Error, "rollback:") {
		t.Fatalf("rows = %+v", ms)
	}
	if e, _ := n.orch.envs.Get(ctx, n.dev.ID); e.NodeID != n.ctl.ID {
		t.Fatalf("env on %q", e.NodeID)
	}
}

// A row v0.8.62 left at starting (the rollback failed on its last line) with the
// env on the old node: the upgrade ends it there with its own reason and never
// starts the target from the older copy.
func TestUpgradeEndsAFailedRollbackOfAnOlderBuild(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, withJob := range []bool{true, false} {
		n := newPMFix(t)
		pw := n.placement(t, "pw", "w1")
		m := n.seedMove(t, "m62", n.dev.ID, move.Starting, true)
		m.Error = "deploy web: boom; rollback: vip: node w2: down"
		must(t, n.st.Moves.Update(ctx, m))
		if withJob {
			n.seedJob(t, m, job.Failed, &n.eu.ID)
		}
		must(t, n.st.Environments.SetPlacement(ctx, n.dev.ID, pw.ID))
		must(t, n.orch.resumeMoves(ctx))
		got := waitMovePhase(t, n, m.ID, move.RolledBack)
		for range 300 { // the placement goes back right after the row ends
			if e, _ := n.orch.envs.Get(ctx, n.dev.ID); e.PlacementID == n.eu.ID || !withJob {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		e, _ := n.orch.envs.Get(ctx, n.dev.ID)
		if got.Error != "deploy web: boom" || e.NodeID != n.ctl.ID {
			t.Fatalf("job=%t: row = %+v, env on %q", withJob, got, e.NodeID)
		}
		if withJob && e.PlacementID != n.eu.ID {
			t.Fatalf("placement = %q, want eu", e.PlacementID)
		}
		if sawCall(n.wFake, "Run") {
			t.Fatalf("job=%t: something ran on the target: %v", withJob, callNames(n.wFake))
		}
	}
}

// The same row with its job live again (a Resume hook, a Try again): the env
// is stopped and copied again before anything starts on the target.
func TestAStartingRowOnTheOldNodeCopiesAgainBeforeTheTargetStarts(t *testing.T) {
	t.Parallel()
	n := newPMFix(t)
	m := n.seedMove(t, "m62r", n.dev.ID, move.Starting, true)
	got, log := n.moveJobDone(t, m)
	if got.Phase != move.Done || !strings.Contains(log, "m62r: final done") || strings.Index(log, "final done") > strings.Index(log, "starting done") {
		t.Fatalf("row = %+v, log:\n%s", got, log)
	}
}

// Env on the new node, no marks (an older build's rollback failed before it set
// the node back): the target's volume may hold the newest writes, so a failed
// start or a cancel before the first data tile copies back, never starts the
// old copy.
func TestOlderRollbackOnTheTargetCopiesBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, cancel := range []bool{false, true} {
		n := newPMFix(t)
		n.dataTile(t)
		m := n.seedMove(t, "m62t", n.dev.ID, move.Starting, true)
		must(t, n.st.Environments.SetNode(ctx, n.dev.ID, "w1"))
		if cancel {
			n.orch.markCancelled(ctx, m.ID)
		} else {
			n.wFake.Err = map[string]error{"Pull": context.DeadlineExceeded}
		}
		_, _ = n.moveJobDone(t, m)
		b, err := n.st.Moves.Get(ctx, move.BackID(m.ID))
		if err != nil {
			t.Fatalf("cancel=%t: no copy back row: %v", cancel, err)
		}
		if b.FromNode != "w1" {
			t.Fatalf("cancel=%t: back = %+v", cancel, b)
		}
	}
}

// This build: a start on the target that failed after a data tile ran (its
// marks are there) copies back first.
func TestAStartFailingAfterADataTileCopiesBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	n.dataTile(t)
	m := n.seedMove(t, "m63", n.dev.ID, move.Starting, true)
	must(t, n.st.Environments.SetNode(ctx, n.dev.ID, "w1"))
	must(t, n.st.Settings.Set(ctx, accessKeyPrefix+m.ID, ""))
	must(t, n.orch.markRan(ctx, m.ID))
	n.wFake.Err = map[string]error{"Pull": context.DeadlineExceeded}
	_, _ = n.moveJobDone(t, m)
	if _, err := n.st.Moves.Get(ctx, move.BackID(m.ID)); err != nil {
		t.Fatalf("no copy back row: %v", err)
	}
}
