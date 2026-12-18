package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func (n *pmFix) seedMove(t *testing.T, id, envID, phase string, live bool) EnvMove {
	t.Helper()
	m := EnvMove{ID: id, EnvID: envID, FromNode: n.ctl.ID, ToNode: "w1", Live: live, Phase: phase, StartedAt: time.Now().UTC()}
	if phase == move.Done || phase == move.RolledBack {
		now := time.Now().UTC()
		m.FinishedAt = &now
	}
	must(t, n.st.Moves.Create(context.Background(), m))
	return m
}

// seedJob is a move-env job of the move in the given state.
func (n *pmFix) seedJob(t *testing.T, m EnvMove, state string, was *string) string {
	t.Helper()
	b, _ := json.Marshal(moveJob{MoveID: m.ID, EnvID: m.EnvID, Was: was})
	j := store.Job{ID: uuid.NewString(), Kind: string(kindMoveEnv), State: state, LockSet: store.StringList{"env:" + m.EnvID}, Payload: string(b), CreatedAt: time.Now().UTC()}
	must(t, n.st.Jobs.Create(context.Background(), j))
	return j.ID
}

// A move that rolls back puts the env's placement back, keeps the pin, says
// so in the box, and Try again really moves it.
func TestRunsOnFailedRollbackAndRetry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	pw := n.placement(t, "pw", "w1")
	n.fillVolume(t, n.dev) // an env with nothing on it takes the pin with no move
	n.wFake.Err = map[string]error{"Run": context.DeadlineExceeded}
	js, err := n.orch.PinScope(ctx, n.admin, ScopeEnv, n.dev.ID, "pw", "dev")
	must(t, err)
	if j := n.wait(t, js[0]); j.State != job.Failed {
		t.Fatalf("move job = %s", j.State)
	}
	e, _ := n.orch.envs.Get(ctx, n.dev.ID)
	if e.NodeID != n.ctl.ID || e.PlacementID != n.eu.ID {
		t.Fatalf("env on %q in %q; want the controller in eu", e.NodeID, e.PlacementID)
	}
	if e.PinPlacementID == nil || *e.PinPlacementID != pw.ID {
		t.Fatalf("the pin is gone: %v", e.PinPlacementID)
	}
	v, err := n.orch.RunsOn(ctx, ScopeEnv, n.dev.ID)
	must(t, err)
	if v.State != RunsOnFailed || v.Target != "pw" || v.Still != "eu" || v.Reason == "" || v.Name != "eu" {
		t.Fatalf("box = %+v", v)
	}
	n.wFake.Err = nil
	n.wFake.RunDetail = &docker.Detail{Running: true, Networks: map[string]string{n.dev.Network: "10.209.0.2"}} // the volume's copy runs helpers first
	j, err := n.orch.RetryEnvMove(ctx, n.admin, n.dev.ID)
	must(t, err)
	if j = n.wait(t, j); j.State != job.Done {
		t.Fatalf("retry job = %s %q", j.State, j.Error)
	}
	e, _ = n.orch.envs.Get(ctx, n.dev.ID)
	if e.NodeID != "w1" || e.PlacementID != pw.ID {
		t.Fatalf("after retry env on %q in %q; want w1 in pw", e.NodeID, e.PlacementID)
	}
	if v, _ = n.orch.RunsOn(ctx, ScopeEnv, n.dev.ID); v.State != RunsOnRest || v.Name != "pw" || v.Own != "pw" {
		t.Fatalf("box after the move = %+v", v)
	}
	if _, err := n.orch.RetryEnvMove(ctx, n.admin, n.dev.ID); err == nil {
		t.Error("retried a move that finished")
	}
}

// A move row with no job is stuck, not moving; Try again queues the same row,
// carrying the placement to put back, and begins no new move.
func TestRunsOnStuckRetryKeepsRowAndWas(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	m := n.seedMove(t, "m1", n.dev.ID, move.Syncing, true)
	was := n.eu.ID
	n.seedJob(t, m, job.Cancelled, &was)
	v, err := n.orch.RunsOn(ctx, ScopeEnv, n.dev.ID)
	must(t, err)
	if v.State != RunsOnStuck {
		t.Fatalf("box = %+v, want stuck", v)
	}
	if ms, _ := n.orch.EnvMoveStatus(ctx, n.dev.ID); ms == nil || !ms.Active {
		t.Fatal("EnvMoveStatus.Active is the very thing that misleads")
	}
	j, err := n.orch.RetryEnvMove(ctx, n.admin, n.dev.ID)
	must(t, err)
	var p moveJob
	must(t, json.Unmarshal([]byte(j.Payload), &p))
	if p.MoveID != "m1" || p.Was == nil || *p.Was != was {
		t.Fatalf("payload = %+v, want the same row with Was", p)
	}
	if rows, _ := n.st.Moves.ListByEnv(ctx, n.dev.ID); len(rows) != 1 {
		t.Fatalf("moves = %d, a retry began a new one", len(rows))
	}
	if _, err := n.orch.RetryEnvMove(ctx, n.admin, n.dev.ID); err == nil {
		t.Error("retried a move that has a job")
	}
	_ = n.orch.jobs.Cancel(ctx, j.ID)
}

// The box counts the steps the progress view has; a queued move has none yet.
func TestRunsOnStepsEqualEnvMoveStatus(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	pw := n.placement(t, "pw", "w1")
	must(t, n.st.Environments.SetPlacement(ctx, n.dev.ID, pw.ID))
	pin := pw.ID
	dev, _ := n.orch.envs.Get(ctx, n.dev.ID)
	dev.PinPlacementID = &pin
	must(t, n.st.Environments.Update(ctx, dev))
	m := n.seedMove(t, "m1", n.dev.ID, move.Queued, true)
	n.seedJob(t, m, job.Queued, nil)
	if v, _ := n.orch.RunsOn(ctx, ScopeEnv, n.dev.ID); v.State != RunsOnQueued || v.Target != "pw" {
		t.Fatalf("queued box = %+v", v)
	}
	for _, ph := range []string{move.Syncing, move.Stopping, move.Final, move.Starting, move.Cleaning} {
		m.Phase = ph
		must(t, n.st.Moves.Update(ctx, m))
		ms, err := n.orch.EnvMoveStatus(ctx, n.dev.ID)
		must(t, err)
		want, total := 0, len(ms.Steps)
		for i, s := range ms.Steps {
			if s.State == "running" {
				want = i + 1
			}
		}
		v, err := n.orch.RunsOn(ctx, ScopeEnv, n.dev.ID)
		must(t, err)
		if v.State != RunsOnMoving || v.Step != want || v.Steps != total || v.JobID == "" || v.EnvPath != "acme/shop/dev" {
			t.Errorf("phase %s: box = %+v, want step %d of %d", ph, v, want, total)
		}
	}
}

// Under a stack, several envs moving read "n of m envs done".
func TestRunsOnStackManyEnvs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	m1 := n.seedMove(t, "m1", n.dev.ID, move.Copying, false)
	n.seedJob(t, m1, job.Running, nil)
	v, err := n.orch.RunsOn(ctx, ScopeStack, n.stack)
	must(t, err)
	if v.State != RunsOnMoving || v.EnvPath != "acme/shop/dev" {
		t.Fatalf("one env moving: box = %+v", v)
	}
	m2 := n.seedMove(t, "m2", n.edge.ID, move.Stopping, false)
	n.seedJob(t, m2, job.Running, nil)
	if v, _ = n.orch.RunsOn(ctx, ScopeStack, n.stack); v.State != RunsOnMany || v.Done != 0 || v.Total != 2 {
		t.Fatalf("two envs moving: box = %+v", v)
	}
	m2.Phase, m2.FinishedAt = move.Done, &m2.StartedAt
	fin := time.Now().UTC().Add(time.Second)
	m2.FinishedAt = &fin
	must(t, n.st.Moves.Update(ctx, m2))
	if v, _ = n.orch.RunsOn(ctx, ScopeStack, n.stack); v.State != RunsOnMany || v.Done != 1 || v.Total != 2 || v.Target == "" {
		t.Fatalf("one of two done: box = %+v", v)
	}
	if v, _ = n.orch.RunsOn(ctx, ScopeOrg, n.orgID(t)); v.State != RunsOnMany || v.Done != 1 {
		t.Fatalf("org box = %+v", v)
	}
}

func (n *pmFix) orgID(t *testing.T) string {
	t.Helper()
	st, err := n.st.Stacks.Get(context.Background(), n.stack)
	must(t, err)
	return st.OrgID
}

// A rest box names where it runs and where that comes from.
func TestRunsOnRestInherited(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	v, err := n.orch.RunsOn(ctx, ScopeEnv, n.dev.ID)
	must(t, err)
	if v.State != RunsOnRest || v.Name != "eu" || v.Own != "" || v.From != "" || v.Inherit != DefaultPlacement { // dev sits on eu while its pins give default: no origin
		t.Fatalf("env box = %+v", v)
	}
	must(t, n.orch.setPin(ctx, ScopeOrg, n.orgID(t), "eu", nil, true))
	if v, _ = n.orch.RunsOn(ctx, ScopeStack, n.stack); v.Name != "eu" || v.From != "org" || v.Own != "" {
		t.Fatalf("stack box = %+v", v)
	}
	if v, _ = n.orch.RunsOn(ctx, ScopeOrg, n.orgID(t)); v.Name != "eu" || v.Own != "eu" || v.From != "" {
		t.Fatalf("org box = %+v", v)
	}
	if v, _ = n.orch.RunsOn(ctx, ScopeEnv, n.dev.ID); v.From != "org" || v.Inherit != "eu" || v.InheritFrom != "org" {
		t.Fatalf("env box = %+v", v)
	}
}

// A copy back with no job before it started leaves the env stopped; in its
// clean up the env runs on the old side and the box is at rest.
func TestRunsOnBackRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	f := n.seedMove(t, "m1", n.dev.ID, move.RolledBack, true)
	f.Error = "start failed"
	must(t, n.st.Moves.Update(ctx, f))
	b := n.seedMove(t, "m1-back", n.dev.ID, move.Copying, true)
	b.StartedAt = f.StartedAt.Add(time.Second)
	must(t, n.st.Moves.Update(ctx, b))
	if v, _ := n.orch.RunsOn(ctx, ScopeEnv, n.dev.ID); v.State != RunsOnStopped || v.Reason != "start failed" || v.BackID != "m1-back" {
		t.Fatalf("no job: box = %+v", v)
	}
	pw := n.placement(t, "pw", "w1")
	must(t, n.st.Environments.SetPlacement(ctx, n.dev.ID, pw.ID)) // still the new one until the copy back ends
	was := n.eu.ID
	// the job that runs a copy back carries the ORIGINAL move id
	jid := n.seedJob(t, f, job.Running, &was)
	v, _ := n.orch.RunsOn(ctx, ScopeEnv, n.dev.ID)
	if v.State != RunsOnBack || v.Steps != 4 || v.Step != 2 || v.JobID != jid || v.Target != "eu" {
		t.Fatalf("copying back: box = %+v", v)
	}
	must(t, n.st.Jobs.Update(ctx, store.Job{ID: jid, Kind: string(kindMoveEnv), State: job.Done, LockSet: store.StringList{"env:" + n.dev.ID}, Payload: "{}", CreatedAt: time.Now().UTC()}))
	b.Phase = move.Cleaning
	must(t, n.st.Moves.Update(ctx, b))
	b.Error = "node w1 does not answer"
	must(t, n.st.Moves.Update(ctx, b))
	// the old side runs; removing the new side's containers did not finish and no job runs it
	v, _ = n.orch.RunsOn(ctx, ScopeEnv, n.dev.ID)
	if v.State != RunsOnCleaning || v.Reason == "" || v.Target == "" || v.Still == "" {
		t.Fatalf("cleaning: box = %+v, want a stuck cleaning with its reason and both places", v)
	}
	// Try again runs the cleaning of the same row
	j, err := n.orch.RetryEnvMove(ctx, n.admin, n.dev.ID)
	must(t, err)
	if !strings.Contains(j.Payload, b.ID) {
		t.Fatalf("retry job %q does not name the copy back row", j.Payload)
	}
}

// A restart queues the unfinished move again with the placement to put back
// that its first job carried.
func TestResumeMovesKeepsWas(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	m := n.seedMove(t, "m1", n.dev.ID, move.Syncing, true)
	was := n.eu.ID
	n.seedJob(t, m, job.Failed, &was)
	must(t, n.orch.resumeMoves(ctx))
	js, err := n.st.Jobs.ListTouching(ctx, []string{"env:" + n.dev.ID}, string(kindMoveEnv), 10)
	must(t, err)
	var got int
	for _, j := range js {
		var p moveJob
		must(t, json.Unmarshal([]byte(j.Payload), &p))
		if j.State != job.Failed && p.Was != nil && *p.Was == was {
			got++
		}
	}
	if got != 1 {
		t.Errorf("resumed jobs carrying Was = %d, want 1", got)
	}
}

// While a move runs, queues, sticks or leaves the env stopped, its target is
// where the env's placement says it goes, with no pin row written yet.
func TestRunsOnTargetIsThePlacement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	pw := n.placement(t, "pw", "w1")
	must(t, n.st.Environments.SetPlacement(ctx, n.dev.ID, pw.ID))
	m := n.seedMove(t, "m1", n.dev.ID, move.Syncing, true)
	if v, _ := n.orch.RunsOn(ctx, ScopeEnv, n.dev.ID); v.State != RunsOnStuck || v.Target != "pw" {
		t.Fatalf("stuck box = %+v", v)
	}
	n.seedJob(t, m, job.Running, nil)
	if v, _ := n.orch.RunsOn(ctx, ScopeEnv, n.dev.ID); v.State != RunsOnMoving || v.Target != "pw" {
		t.Fatalf("moving box = %+v", v)
	}
}

// Under a stack every env that moves, is stuck or failed has a line; one
// target is named only when all moves share it; a retry reaches an env only
// through the stack it is under.
func TestRunsOnStackLines(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	pw, px := n.placement(t, "pw", "w1"), n.placement(t, "px", "w1")
	must(t, n.st.Environments.SetPlacement(ctx, n.dev.ID, pw.ID))
	must(t, n.st.Environments.SetPlacement(ctx, n.edge.ID, px.ID))
	m1 := n.seedMove(t, "m1", n.dev.ID, move.Copying, false)
	n.seedJob(t, m1, job.Running, nil)
	n.seedMove(t, "m2", n.edge.ID, move.Syncing, true) // no job: stuck
	v, err := n.orch.RunsOn(ctx, ScopeStack, n.stack)
	must(t, err)
	if v.State != RunsOnMoving || v.EnvPath != "acme/shop/dev" || len(v.Envs) != 1 || v.Envs[0].State != RunsOnStuck || v.Envs[0].Path != "shop/edge" || v.Envs[0].Target != "px" {
		t.Fatalf("one moving, one stuck: %+v", v)
	}
	m3 := n.seedMove(t, "m3", n.edge.ID, move.Copying, false)
	m3.StartedAt = m3.StartedAt.Add(time.Second)
	must(t, n.st.Moves.Update(ctx, m3))
	n.seedJob(t, m3, job.Running, nil)
	v, _ = n.orch.RunsOn(ctx, ScopeStack, n.stack)
	if v.State != RunsOnMany || v.Target != "" || v.Total != 2 || len(v.Envs) != 2 {
		t.Fatalf("two moves to two placements: %+v", v)
	}
	if _, err := n.orch.RetryEnvMoveBelow(ctx, n.admin, ScopeStack, "other-stack", n.dev.ID); err == nil {
		t.Error("retried an env that is not under the stack")
	}
}

// What a move wrote about nodes reaches a member as placement names, and a
// step label names a placement too.
func TestPlacementWording(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	w1, _ := n.st.Nodes.Get(ctx, "w1")
	pw := n.placement(t, "pw", "w1")
	in := "rsync to " + w1.Name + " failed: node " + w1.ID + " at " + w1.WGAddress + " did not answer; " + n.ctl.Name + " is fine"
	got := n.orch.PlacementWording(ctx, in)
	for _, bad := range []string{w1.Name, w1.WGAddress, n.ctl.Name} {
		if bad != "" && strings.Contains(got, bad) {
			t.Errorf("%q still in %q", bad, got)
		}
	}
	if !strings.Contains(got, pw.Name) || !strings.Contains(got, "default") {
		t.Errorf("no placement names in %q", got)
	}
	m := n.seedMove(t, "m1-back", n.dev.ID, move.Final, true)
	ms, err := n.orch.moveStatusOf(ctx, m)
	must(t, err)
	if len(ms.Steps) != 4 || ms.Steps[1].Label != "Copy data back to pw" || ms.Steps[1].State != "running" || strings.Contains(ms.Steps[0].Label, w1.Name) {
		t.Errorf("back steps = %+v", ms.Steps)
	}
}

// After a failed move, picking the placement the env still runs on saves at
// once, with no dialog and no job, and the box rests on it.
func TestRunsOnFailedThenStay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	n.placement(t, "pw", "w1")
	n.fillVolume(t, n.dev) // an env with nothing on it takes the pin with no move
	n.wFake.Err = map[string]error{"Run": context.DeadlineExceeded}
	js, err := n.orch.PinScope(ctx, n.admin, ScopeEnv, n.dev.ID, "pw", "dev")
	must(t, err)
	if j := n.wait(t, js[0]); j.State != job.Failed {
		t.Fatalf("move job = %s", j.State)
	}
	if v, _ := n.orch.RunsOn(ctx, ScopeEnv, n.dev.ID); v.State != RunsOnFailed {
		t.Fatalf("box = %+v, want failed", v)
	}
	js, err = n.orch.PinScope(ctx, n.admin, ScopeEnv, n.dev.ID, "eu", "")
	if err != nil || len(js) != 0 {
		t.Fatalf("staying put = %v, %v; want no dialog, no job", js, err)
	}
	v, err := n.orch.RunsOn(ctx, ScopeEnv, n.dev.ID)
	must(t, err)
	if v.State != RunsOnRest || v.Name != "eu" || v.Own != "eu" {
		t.Fatalf("box after staying = %+v", v)
	}
	if _, err := n.orch.RetryEnvMove(ctx, n.admin, n.dev.ID); err == nil {
		t.Error("a retry is still offered after staying")
	}
}

// v0.8.59 set the placement to the target, recorded no placement to put back,
// and left it there when the move failed. The box still names where the env
// runs, and a resumed move that rolls back here puts the placement right.
func TestFailedMoveOfAnOlderBuildNamesWhereTheEnvRuns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	pw := n.placement(t, "pw", "w1")
	must(t, n.st.Tx(ctx, func(tx store.Tx) error { return n.orch.setEnvPin(ctx, tx, n.dev.ID, &pw.ID) }))
	must(t, n.st.Environments.SetPlacement(ctx, n.dev.ID, pw.ID))
	m := n.seedMove(t, "m59", n.dev.ID, move.RolledBack, true)
	on := func(name string) bool {
		p, err := n.st.Placements.GetByName(ctx, name)
		return err == nil && p.NodeID == n.ctl.ID
	}
	v, err := n.orch.RunsOn(ctx, ScopeEnv, n.dev.ID)
	must(t, err)
	if v.State != RunsOnFailed || v.Target != "pw" || !on(v.Still) {
		t.Fatalf("box = %+v, want it to name a placement on the old node", v)
	}
	for _, was := range []*string{nil, &pw.ID} { // none recorded, or the leftover of an earlier failure
		must(t, n.st.Environments.SetPlacement(ctx, n.dev.ID, pw.ID))
		n.orch.restorePlacementAfterRollback(ctx, moveJob{MoveID: m.ID, EnvID: n.dev.ID, Was: was}, m)
		e, _ := n.orch.envs.Get(ctx, n.dev.ID)
		if !on(n.orch.placementName(ctx, e.PlacementID)) {
			t.Fatalf("was %v: placement = %s, want one on the old node", was, n.orch.placementName(ctx, e.PlacementID))
		}
	}
}

// A move cancelled on v0.8.59 is left unfinished with its env stopped and no
// mark: the upgrade ends it on the old node, it never runs the move on.
func TestUpgradeEndsAMoveAnOlderBuildCancelled(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	m := n.seedMove(t, "m59c", n.dev.ID, move.Final, true)
	n.seedJob(t, m, job.Cancelled, nil)
	must(t, n.orch.resumeMoves(ctx))
	got := waitMovePhase(t, n, m.ID, move.RolledBack)
	if e, _ := n.orch.envs.Get(ctx, n.dev.ID); got.Error != "the move was cancelled" || e.NodeID != n.ctl.ID {
		t.Fatalf("row = %+v, env on %q; want it cancelled on the old node", got, e.NodeID)
	}
	// starting, but the env is still on the old node: its owner may have
	// started it there since, so it must not start from the copy
	late := n.seedMove(t, "m59s", n.dev.ID, move.Starting, true)
	j := n.seedJob(t, late, job.Cancelled, nil)
	if !n.orch.cancelledByOlder(ctx, late) {
		t.Fatal("a move that never switched the env would start it from the older copy")
	}
	must(t, n.st.Environments.SetNode(ctx, n.dev.ID, "w1")) // the env is on the new node: it finishes there
	if n.orch.cancelledByOlder(ctx, late) {
		t.Fatal("a move that started on the new node would be turned back")
	}
	must(t, n.st.Environments.SetNode(ctx, n.dev.ID, n.ctl.ID))
	// the job that does a cancel takes the cancelled one's created_at: still a cancel
	old, err := n.st.Jobs.Get(ctx, j)
	must(t, err)
	b, _ := json.Marshal(moveJob{MoveID: late.ID, EnvID: late.EnvID})
	must(t, n.st.Jobs.Create(ctx, store.Job{ID: uuid.NewString(), Kind: string(kindMoveEnv), State: job.Failed, LockSet: store.StringList{"env:" + late.EnvID}, Payload: string(b), CreatedAt: old.CreatedAt}))
	if !n.orch.cancelledByOlder(ctx, late) {
		t.Fatal("the failed cancel job hid the cancel")
	}
}

// After Start the old copy the old side runs: the box is at rest, not still
// "could not move" with the old cause. The same rows without the owner's
// choice (a copy back that ran to its end) still offer Try again.
func TestRunsOnRestAfterStartOldCopy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	n.placement(t, "pw", "w1")
	must(t, n.orch.setPin(ctx, ScopeEnv, n.dev.ID, "pw", nil, true))
	must(t, n.st.Environments.SetPlacement(ctx, n.dev.ID, n.eu.ID)) // the move rolled back: it runs where it did
	must(t, n.st.Environments.SetNode(ctx, n.dev.ID, n.ctl.ID))
	f := n.seedMove(t, "m1", n.dev.ID, move.RolledBack, true)
	f.Error = "deploy app: range of CPUs"
	must(t, n.st.Moves.Update(ctx, f))
	b := n.seedMove(t, "m1-back", n.dev.ID, move.Done, true)
	b.StartedAt = f.StartedAt.Add(time.Second)
	must(t, n.st.Moves.Update(ctx, b))
	if v, _ := n.orch.RunsOn(ctx, ScopeEnv, n.dev.ID); v.State != RunsOnFailed {
		t.Fatalf("copy back ran to its end: box = %+v", v)
	}
	must(t, n.st.Settings.Set(ctx, oldCopyKeyPrefix+b.ID, "1"))
	v, err := n.orch.RunsOn(ctx, ScopeEnv, n.dev.ID)
	must(t, err)
	if v.State != RunsOnRest || v.Reason != "" || v.Name == "" {
		t.Errorf("after the old copy: box = %+v", v)
	}
}
