package service

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// heldBackRig is an env whose move rolled back into a copy back with the
// given phase, and the notes that copy back keeps.
func heldBackRig(t *testing.T, backPhase string) (*twoNodes, EnvMove, EnvMove) {
	t.Helper()
	ctx := context.Background()
	n := newTwoNodes(t)
	m, err := n.orch.moveFlow().Begin(ctx, move.Request{EnvID: n.dev.ID, From: n.ctl.ID, To: "w1", Live: true})
	must(t, err)
	now := time.Now()
	m.Phase, m.FinishedAt, m.Error = move.RolledBack, &now, "the move failed while starting on the new node"
	must(t, n.st.Moves.Update(ctx, m))
	back := EnvMove{ID: move.BackID(m.ID), EnvID: m.EnvID, FromNode: "w1", ToNode: n.ctl.ID, Live: true,
		Phase: backPhase, StartedAt: now.Add(time.Millisecond)}
	if backPhase == move.Done {
		back.FinishedAt = &now
	}
	must(t, n.st.Moves.Create(ctx, back))
	must(t, n.orch.rememberSince(ctx, back.ID, now))
	must(t, n.orch.keepLanded(ctx, back.ID, "data"))
	return n, m, back
}

func finishEvents(t *testing.T, n *twoNodes) int {
	t.Helper()
	evs, err := n.orch.SecurityLog(context.Background(), SecurityFilter{Action: securitylog.MoveFinish})
	must(t, err)
	return len(evs)
}

// The notes a copy back keeps go when it is done, and the move's "finish"
// audit row is written once, then.
func TestFinishedCopyBackForgetsItsNotes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n, m, back := heldBackRig(t, move.Done)
	_ = n.orch.runMove(ctx, &jobs.Run{Log: io.Discard}, moveJob{MoveID: back.ID, EnvID: m.EnvID}) // returns the move's cause
	for _, k := range []string{sinceKeyPrefix, landedKeyPrefix} {
		if _, ok, _ := n.st.Settings.Get(ctx, k+back.ID); ok {
			t.Errorf("%s%s is still stored", k, back.ID)
		}
	}
	if got := finishEvents(t, n); got != 1 {
		t.Errorf("finish events = %d, want 1", got)
	}
}

// A cancelled copy back holds the env: no "finish" row, and its notes stay
// for the way out.
func TestCancelledCopyBackWritesNoFinishRowAndKeepsItsNotes(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancelCause(context.Background())
	n, m, back := heldBackRig(t, move.Copying)
	cancel(jobs.ErrCancelled)
	_ = n.orch.runMove(ctx, &jobs.Run{Log: io.Discard}, moveJob{MoveID: m.ID, EnvID: m.EnvID})
	if got := finishEvents(t, n); got != 0 {
		t.Errorf("finish events = %d while the env is held", got)
	}
	if _, ok, _ := n.st.Settings.Get(context.Background(), sinceKeyPrefix+back.ID); !ok {
		t.Error("the since note went while the copy back is open")
	}
}

// A move in cleaning has moved: the env runs on the target and only the old
// node's leftovers are to go. A promote waiting for it goes on.
func TestPromoteTreatsACleaningMoveAsMoved(t *testing.T) {
	t.Parallel()
	r, pj := queuedPromoteMove(t)
	ctx := context.Background()
	ms, err := r.st.Moves.ListByEnv(ctx, r.prod.ID)
	must(t, err)
	ms[0].Phase = move.Cleaning
	must(t, r.st.Moves.Update(ctx, ms[0]))
	var p promoteJob
	must(t, json.Unmarshal([]byte(pj.Payload), &p))
	if err := r.orch.promoteMovesDone(ctx, p); err != nil {
		t.Fatalf("promote stopped on a move in cleaning: %v", err)
	}
	st, err := r.orch.PromoteMoveStatus(ctx, r.prod.ID, r.rel)
	must(t, err)
	if st == nil || len(st.Envs) != 1 || st.Envs[0].State != "done" || st.State != PromotePromoting {
		t.Fatalf("status = %+v", st)
	}
}

// A promote that ended superseded or skipped is not "promoting" for ever.
func TestPromoteMoveStatusEndsWhenThePromoteIsSupersededOrSkipped(t *testing.T) {
	t.Parallel()
	for _, state := range []string{job.Superseded, job.Skipped} {
		r, pj := queuedPromoteMove(t)
		ctx := context.Background()
		must(t, r.orch.jobRows.Finish(ctx, pj, state, ""))
		st, err := r.orch.PromoteMoveStatus(ctx, r.prod.ID, r.rel)
		must(t, err)
		if st == nil || st.State != PromoteFailed || st.Reason == "" {
			t.Errorf("%s: status = %+v", state, st)
		}
	}
}

// queuedPromoteMove is a Move and promote with both jobs held in the queue.
func queuedPromoteMove(t *testing.T) (*rehomeRig, Job) {
	t.Helper()
	r := newPinMoveRig(t, "", ", pin: w1pl")
	ctx := context.Background()
	r.volume(t, r.prod, false)
	r.orch.upgrading.Store(true) // hold the queue
	pj, err := r.orch.PromoteMoving(ctx, adminP(), r.prod.ID, r.rel, nil, r.refs(t, r.prod.ID, "shop/prod"))
	must(t, err)
	return r, pj
}

// A queued move job the user cancels settles its row and puts the placement
// back: a restart runs nothing, and the promote waiting for it ends with a
// plain sentence.
func TestCancelledQueuedMoveSettlesItsRowAndPlacement(t *testing.T) {
	t.Parallel()
	r, pj := queuedPromoteMove(t)
	ctx := context.Background()
	before := r.env(t, r.prod.ID)
	// the move job sets the placement to the target when it is queued
	if before.PlacementID != r.w1pl.ID {
		t.Fatalf("placement = %s, want the target %s", before.PlacementID, r.w1pl.ID)
	}
	js, err := r.st.Jobs.ListByState(ctx, "queued", "waiting")
	must(t, err)
	var mj Job
	for _, j := range js {
		if j.Kind == string(kindMoveEnv) {
			mj = j
		}
	}
	if mj.ID == "" {
		t.Fatal("no queued move job")
	}
	must(t, r.orch.CancelJob(ctx, mj.ID))
	ms, err := r.st.Moves.ListByEnv(ctx, r.prod.ID)
	must(t, err)
	if len(ms) != 1 || ms[0].Phase != move.RolledBack || ms[0].Error != "the move was cancelled" {
		t.Fatalf("rows after the cancel = %+v", ms)
	}
	after := r.env(t, r.prod.ID)
	if after.PlacementID == r.w1pl.ID || after.NodeID == "w1" {
		t.Errorf("the env still names the target: placement %s node %s", after.PlacementID, after.NodeID)
	}
	r.orch.upgrading.Store(false)
	must(t, r.orch.resumeMoves(ctx))
	j := r.wait(t, pj)
	if j.State != job.Failed || !strings.Contains(j.Error, "the move was cancelled") {
		t.Fatalf("promote = %s %q", j.State, j.Error)
	}
	if ms, _ = r.st.Moves.ListByEnv(ctx, r.prod.ID); ms[0].Phase != move.RolledBack || r.env(t, r.prod.ID).NodeID == "w1" {
		t.Errorf("a restart ran the cancelled move: %+v", ms)
	}
}

// A restart finds the move job still in the queue: it keeps its place ahead
// of the promote that waits for it, and its row is not settled.
func TestRestartKeepsAQueuedMoveAheadOfItsPromote(t *testing.T) {
	t.Parallel()
	r, pj := queuedPromoteMove(t)
	ctx := context.Background()
	must(t, r.orch.resumeMoves(ctx))
	js, err := r.st.Jobs.ListByState(ctx, "queued", "waiting")
	must(t, err)
	moves := 0
	for _, j := range js {
		if j.Kind == string(kindMoveEnv) {
			moves++
			if j.CreatedAt.After(pj.CreatedAt) {
				t.Error("the move now waits behind its promote")
			}
		}
	}
	ms, err := r.st.Moves.ListByEnv(ctx, r.prod.ID)
	must(t, err)
	if moves != 1 || len(ms) != 1 || ms[0].Phase != move.Queued {
		t.Fatalf("move jobs = %d, rows = %+v", moves, ms)
	}
}

// A stack pin that moves the promoted env also reaches the other envs. One
// with tile rows but nothing running or held takes the pin and node in one
// step: no move job, nothing deployed, and no confirm in its pin plan.
func TestEmptyEnvsTakeAPinWithNoMoveJob(t *testing.T) {
	t.Parallel()
	r := newRehomeRig(t, "pin: w1pl\n", "")
	ctx := context.Background()
	r.n().tile(t, r.qa)
	r.n().tile(t, r.prod)
	pl, err := r.orch.PlanEnvPin(ctx, r.qa.ID, "w1pl")
	must(t, err)
	if pmAsks([]PlacementMovePlan{pl}) {
		t.Errorf("the pin plan of an empty env asks for a confirm: %+v", pl.Envs)
	}
	if j := r.promote(t, adminP(), r.n().dev); j.State != job.Done {
		t.Fatalf("promote = %s %q", j.State, j.Error)
	}
	if n := moveJobs(t, r.twoNodes); n != 0 {
		t.Errorf("%d move jobs for envs with nothing on them", n)
	}
	for _, e := range []Environment{r.prod, r.qa} {
		x := r.env(t, e.ID)
		if x.NodeID != "w1" || x.PlacementID != r.w1pl.ID {
			t.Errorf("%s: node %q placement %q, want w1 and %s", e.Slug, x.NodeID, x.PlacementID, r.w1pl.ID)
		}
	}
}

// An env that gets something on it before the move runs goes the normal way,
// with its confirm.
func TestEnvThatIsNotEmptyAnyMoreAsksForItsConfirm(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "", "")
	ctx := context.Background()
	r.volume(t, r.prod, false)
	if _, err := r.orch.MoveEnvToPlacement(ctx, testAdmin(), r.prod.ID, r.w1pl.Name, ""); err == nil {
		t.Fatal("a filled env moved with no confirm")
	}
	if n := moveJobs(t, r.twoNodes); n != 0 {
		t.Fatalf("%d move jobs", n)
	}
}

// fill makes an env not empty: a stopped container of its tile sits on its
// node, so a pin moves it for real (an env with nothing on it takes a pin
// with no move).
func (n *twoNodes) fill(t *testing.T, e Environment) {
	t.Helper()
	ctx := context.Background()
	cur, err := n.st.Environments.Get(ctx, e.ID)
	must(t, err)
	ts, err := n.st.Tiles.ListByEnv(ctx, e.ID)
	must(t, err)
	tl := Tile{}
	if len(ts) > 0 {
		tl = ts[0]
	} else {
		tl = n.tile(t, e)
	}
	fake := n.wFake
	if cur.NodeID == n.ctl.ID {
		fake = n.ctlFake
	}
	id := "fill-" + e.ID
	fake.Containers = append(fake.Containers, docker.Container{
		ID: id, Name: id, State: "exited", Image: "nginx:1",
		Labels: map[string]string{tile.LabelTile: tl.ID, tile.LabelRole: "replica"},
	})
	if fake.Details == nil {
		fake.Details = map[string]docker.Detail{}
	}
	fake.Details[id] = docker.Detail{}
}

// fillVolume is fill with a volume row: data that stays when the env restarts.
func (n *twoNodes) fillVolume(t *testing.T, e Environment) {
	t.Helper()
	must(t, n.st.Volumes.Create(context.Background(), store.Volume{
		ID: "fill-" + e.ID, ScopeKind: "env", ScopeID: e.ID, Slug: "data", Name: "data-" + e.Slug, CreatedAt: time.Now(),
	}))
}
