package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
)

// A group move that half finished says which env did not move and which
// already did; a cut-off promote says the env moved; a resumed move keeps the
// button off.
func TestPromoteRunFailedStates(t *testing.T) {
	t.Parallel()
	envs := []PromoteMoveEnv{
		{Path: "shop/dev", Target: "eu-prod", State: "done"},
		{Path: "shop/prod", Target: "eu-prod", State: "failed", Reason: "The disk is full.", Still: "default"},
	}
	r := PromoteRunOf(&PromoteMoveStatus{State: PromoteFailed, Failed: "shop/prod", Number: 7, Envs: envs})
	want := "shop/prod did not move to eu-prod, so nothing was promoted. The disk is full. It still runs on default. shop/dev already moved and runs on eu-prod."
	if r.Failed != want || r.Held {
		t.Errorf("failed = %q held %v", r.Failed, r.Held)
	}
	cut := []PromoteMoveEnv{{Path: "shop/dev", Target: "eu-prod", State: "done"}}
	r = PromoteRunOf(&PromoteMoveStatus{State: PromoteFailed, MovesStopped: true, Number: 7, Envs: cut})
	if !strings.Contains(r.Failed, "was not promoted") || !strings.Contains(r.Failed, "shop/dev already moved and runs on eu-prod.") || r.Held {
		t.Errorf("cut off = %q", r.Failed)
	}
	live := []PromoteMoveEnv{{Path: "shop/dev", Target: "eu-prod", State: "moving", Step: 2, Steps: 5}}
	r = PromoteRunOf(&PromoteMoveStatus{State: PromoteFailed, MovesStopped: true, Number: 7, Envs: live})
	if !r.Held || !strings.Contains(r.Failed, "still moving to eu-prod") {
		t.Errorf("resumed = %q held %v", r.Failed, r.Held)
	}
}

// While the data copies back the line says where it goes, as the Runs on box
// does; an env that failed while another still moves reads failed with its
// reason, never "Waiting to move".
func TestPromoteRunLiveLines(t *testing.T) {
	t.Parallel()
	back := PromoteMoveEnv{Path: "shop/prod", Target: "eu-prod", State: RunsOnBack, Step: 2, Steps: 4, Back: "default"}
	r := PromoteRunOf(&PromoteMoveStatus{State: PromoteMoving, Envs: []PromoteMoveEnv{back}})
	if len(r.Lines) != 1 || r.Lines[0].Text != "Moving shop/prod back to default, step 2 of 4" {
		t.Errorf("copy back = %+v", r.Lines)
	}
	mixed := []PromoteMoveEnv{
		{Path: "shop/a", Target: "eu-prod", State: RunsOnFailed, Reason: "The disk is full.", Still: "default"},
		{Path: "shop/b", Target: "eu-prod", State: RunsOnMoving, Step: 1, Steps: 4},
	}
	r = PromoteRunOf(&PromoteMoveStatus{State: PromoteMoving, Envs: mixed})
	if len(r.Lines) != 2 || r.Lines[0].Text != "shop/a did not move to eu-prod. The disk is full. It still runs on default." || r.Lines[1].Text != "Moving shop/b to eu-prod, step 1 of 4" {
		t.Errorf("failed beside a move = %+v", r.Lines)
	}
}

// A copy back that stopped is not "copying back": the way out is Try again in
// Runs on; one that runs still is. Leftovers that stay say where it runs.
func TestPromoteRunStoppedAndCleaning(t *testing.T) {
	t.Parallel()
	stopped := PromoteMoveEnv{Path: "shop/prod", EnvPath: "acme/shop/prod", Target: "eu-prod", State: RunsOnStopped, Reason: "The node did not answer."}
	r := PromoteRunOf(&PromoteMoveStatus{State: PromoteFailed, Failed: "shop/prod", Envs: []PromoteMoveEnv{stopped}})
	if strings.Contains(r.Failed, "is copying back") || !strings.Contains(r.Failed, "The copy back stopped") || !strings.Contains(r.Failed, "Try again in Runs on.") || !r.Held || r.OpenEnvPath != "acme/shop/prod" {
		t.Errorf("stopped = %q held %v open %q", r.Failed, r.Held, r.OpenEnvPath)
	}
	running := stopped
	running.State = RunsOnBack
	if r = PromoteRunOf(&PromoteMoveStatus{State: PromoteFailed, Failed: "shop/prod", Envs: []PromoteMoveEnv{running}}); !strings.Contains(r.Failed, "Its data is copying back") {
		t.Errorf("copying back = %q", r.Failed)
	}
	clean := PromoteMoveEnv{Path: "shop/prod", EnvPath: "acme/shop/prod", Target: "eu-prod", State: RunsOnCleaning, Still: "default", Reason: "The disk is busy."}
	r = PromoteRunOf(&PromoteMoveStatus{State: PromoteFailed, Failed: "shop/prod", Envs: []PromoteMoveEnv{clean}})
	if !strings.Contains(r.Failed, "It runs on default. Leftovers on eu-prod could not be removed: The disk is busy.") || !r.Held || r.OpenEnvPath != "acme/shop/prod" {
		t.Errorf("cleaning = %q held %v open %q", r.Failed, r.Held, r.OpenEnvPath)
	}
}

// An env whose copy back finished but whose leftovers stay is a move that
// did not finish: the promote reads failed, not "waiting", and the view says so.
func TestPromoteMoveStatusCleaningIsFailed(t *testing.T) {
	t.Parallel()
	r, _ := queuedPromoteMove(t)
	ctx := context.Background()
	js, err := r.st.Jobs.ListByState(ctx, "queued", "waiting")
	must(t, err)
	for _, j := range js { // no job runs the move: its row is all there is
		if j.Kind == string(kindMoveEnv) {
			must(t, r.orch.jobRows.Finish(ctx, j, job.Failed, "x"))
		}
	}
	ms, err := r.st.Moves.ListByEnv(ctx, r.prod.ID)
	must(t, err)
	now := time.Now().UTC()
	ms[0].Phase, ms[0].FinishedAt, ms[0].Error = move.RolledBack, &now, "start failed"
	must(t, r.st.Moves.Update(ctx, ms[0]))
	must(t, r.st.Moves.Create(ctx, EnvMove{ID: move.BackID(ms[0].ID), EnvID: r.prod.ID, FromNode: ms[0].ToNode, ToNode: ms[0].FromNode, Live: true, Phase: move.Cleaning, StartedAt: ms[0].StartedAt.Add(time.Second), Error: "the disk is busy"}))
	st, err := r.orch.PromoteMoveStatus(ctx, r.prod.ID, r.rel)
	must(t, err)
	if st == nil || st.Failed != "shop/prod" || len(st.Envs) != 1 || st.Envs[0].State != RunsOnCleaning || st.Envs[0].Reason == "" {
		t.Fatalf("status = %+v", st)
	}
	v, err := r.orch.PromoteMoveView(ctx, r.prod.ID, r.rel)
	must(t, err)
	if v == nil || len(v.Lines) != 1 || !strings.Contains(v.Lines[0].Text, "Leftovers on") || strings.Contains(v.Lines[0].Text, "Waiting to move") {
		t.Errorf("view = %+v", v)
	}
}

// The review's mark follows where the stack's envs run and are pinned, read
// from rows: another tab that moves or repins a sibling env changes it.
func TestPromoteReviewMarkFollowsSiblingEnvs(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "", ", pin: w1pl")
	ctx := context.Background()
	mark := func() string {
		m, err := r.orch.PromoteReviewMark(ctx, r.prod.ID, r.rel)
		must(t, err)
		return m
	}
	before := mark()
	if mark() != before {
		t.Fatal("mark changes with nothing changed")
	}
	dev := r.env(t, r.prod.ID)
	es, err := r.orch.envs.List(ctx, dev.StackID)
	must(t, err)
	var sib *Environment
	for i := range es {
		if es[i].ID != r.prod.ID {
			sib = &es[i]
			break
		}
	}
	if sib == nil {
		t.Fatal("the rig has no sibling env: the check below would pass without checking")
	}
	must(t, r.st.Environments.SetPlacement(ctx, sib.ID, r.w1pl.ID)) // a sibling moves
	if mark() == before {
		t.Error("mark did not change when a sibling env moved")
	}
	repin := mark()
	must(t, r.st.Environments.SetPlacement(ctx, r.prod.ID, r.w1pl.ID))
	if mark() == repin {
		t.Error("mark did not change when the env itself moved")
	}
}
