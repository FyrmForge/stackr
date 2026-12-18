package service

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/mesh"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

// newPinMoveRig is the rehome rig with a mesh that knows both nodes, so a real
// move of a filled env runs.
func newPinMoveRig(t *testing.T, stackKeys, prodKeys string) *rehomeRig {
	t.Helper()
	root, gitOpt := testGit(t)
	return newPinMoveRigAt(t, root, gitOpt, stackKeys, prodKeys)
}

func newPinMoveRigAt(t *testing.T, root string, gitOpt Option, stackKeys, prodKeys string) *rehomeRig {
	t.Helper()
	setup := withSetup(func(o *Orchestrator) {
		m := newMeshSvc(o.store, func(string) (MeshNode, bool) { return nil, false })
		ctlID, err := o.controllerID(context.Background())
		must(t, err)
		facts := worker.Facts{Arch: "amd64", DiskFree: 500 << 30, DiskTotal: 1000 << 30, MemFree: 8 << 30}
		m.facts[ctlID], m.facts["w1"] = facts, facts
		o.mesh = m
		o.runMesh = func() {}
	})
	r := newRehomeRigWith(t, root, stackKeys, prodKeys, gitOpt, setup)
	ctx := context.Background()
	w1, err := r.st.Nodes.Get(ctx, "w1")
	must(t, err)
	w1.WGAddress = mesh.ControllerTransit.Next().Next().String()
	must(t, r.st.Nodes.Update(ctx, w1))
	// the move's helper reuses the run id: every start is a fresh container
	nets := map[string]string{}
	for _, e := range []Environment{r.n().dev, r.prod, r.qa} {
		nets[e.Network] = "10.209.0.2"
	}
	r.wFake.RunDetail = &docker.Detail{Running: true, Networks: nets}
	return r
}

func (r *rehomeRig) promoteJobs(t *testing.T) []Job {
	t.Helper()
	js, err := r.st.Jobs.ListByState(context.Background(), "queued", "running", "done", "failed", "waiting", "cancelled")
	must(t, err)
	var out []Job
	for _, j := range js {
		if j.Kind == string(kindPromote) {
			out = append(out, j)
		}
	}
	return out
}

// refs are the confirm refs of the plan's moves of the paths (all when none).
func (r *rehomeRig) refs(t *testing.T, envID string, paths ...string) []string {
	t.Helper()
	pp, err := r.orch.PlanPromote(context.Background(), adminP(), envID, r.rel)
	must(t, err)
	var out []string
	for _, m := range pp.Plan.Moves {
		if len(paths) == 0 || slices.Contains(paths, m.Path) {
			out = append(out, MoveRef(m))
		}
	}
	return out
}

func notOwner() *Principal {
	return &Principal{User: User{ID: "u-x"}, Access: authz.User{ID: "u-x", Active: true}}
}

// One click: the filled env moves first, then the promote deploys on the new
// node and writes the pin. A bare promote still blocks.
func TestPromoteMovingOneClick(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "", ", pin: w1pl")
	ctx := context.Background()
	r.volume(t, r.prod, false)
	pp, err := r.orch.PlanPromote(ctx, adminP(), r.prod.ID, r.rel)
	must(t, err)
	if len(pp.Plan.Moves) != 1 || pp.CanDeploy || len(pp.Plan.OtherBlockers()) != 0 {
		t.Fatalf("plan = moves %v can %v others %v", pp.Plan.Moves, pp.CanDeploy, pp.Plan.OtherBlockers())
	}
	if j := r.promote(t, adminP(), r.prod); j.State != job.Failed {
		t.Fatalf("bare promote = %s, want blocked", j.State)
	}
	if n := moveJobs(t, r.twoNodes); n != 0 {
		t.Fatalf("a bare promote queued %d moves", n)
	}
	j, err := r.orch.PromoteMoving(ctx, adminP(), r.prod.ID, r.rel, nil, r.refs(t, r.prod.ID, "shop/prod"))
	must(t, err)
	if j = r.wait(t, j); j.State != job.Done {
		t.Fatalf("promote = %s %q", j.State, j.Error)
	}
	e := r.env(t, r.prod.ID)
	if e.NodeID != "w1" || e.PinPlacementID == nil || *e.PinPlacementID != r.w1pl.ID || e.ReleaseID == nil || *e.ReleaseID != r.rel {
		t.Errorf("env = node %q pin %v release %v", e.NodeID, e.PinPlacementID, e.ReleaseID)
	}
	ms, err := r.st.Moves.ListByEnv(ctx, r.prod.ID)
	must(t, err)
	if len(ms) != 1 || ms[0].Phase != move.Done || ms[0].FinishedAt == nil || j.StartedAt == nil || j.StartedAt.Before(*ms[0].FinishedAt) {
		t.Errorf("the promote did not start after the move: %+v job %+v", ms, j)
	}
	st, err := r.orch.PromoteMoveStatus(ctx, r.prod.ID, r.rel)
	must(t, err)
	if st == nil || st.State != PromoteDone || len(st.Envs) != 1 || st.Envs[0].Path != "shop/prod" {
		t.Errorf("status = %+v", st)
	}
}

// A list that is not the plan's, a non-owner and another blocker are refused
// before anything is queued.
func TestPromoteMovingRefusals(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "", ", pin: w1pl")
	ctx := context.Background()
	r.volume(t, r.prod, false)
	for name, c := range map[string]struct {
		by    *Principal
		moves []string
		conf  bool
	}{
		"changed list": {adminP(), []string{"shop/prod", "shop/qa"}, true},
		"empty list":   {adminP(), nil, true},
		"not an owner": {notOwner(), []string{"shop/prod"}, false},
	} {
		_, err := r.orch.PromoteMoving(ctx, c.by, r.prod.ID, r.rel, nil, c.moves)
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if _, ok := errs.IsConflict(err); c.conf && !ok {
			t.Errorf("%s: %v is not a conflict", name, err)
		}
	}
	if n := moveJobs(t, r.twoNodes) + len(r.promoteJobs(t)); n != 0 {
		t.Errorf("%d jobs queued by refused calls", n)
	}
}

// A move that fails: the promote never applies, the release pointer and the
// pin stay, the status says which env and why, and the same call again works
// once the cause is gone.
func TestPromoteMovingFailedMoveThenRetry(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "", ", pin: w1pl")
	ctx := context.Background()
	r.volume(t, r.prod, false)
	r.wFake.Err = map[string]error{"Run": errors.New("daemon down")}
	j, err := r.orch.PromoteMoving(ctx, adminP(), r.prod.ID, r.rel, nil, r.refs(t, r.prod.ID, "shop/prod"))
	must(t, err)
	if j = r.wait(t, j); j.State != job.Failed || !strings.Contains(j.Error, "so nothing was promoted") {
		t.Fatalf("promote = %s %q", j.State, j.Error)
	}
	e := r.env(t, r.prod.ID)
	if e.ReleaseID != nil || e.PinPlacementID != nil || e.NodeID == "w1" {
		t.Errorf("env after a failed move = release %v pin %v node %q", e.ReleaseID, e.PinPlacementID, e.NodeID)
	}
	st, err := r.orch.PromoteMoveStatus(ctx, r.prod.ID, r.rel)
	must(t, err)
	if st == nil || st.State != PromoteFailed || st.Failed != "shop/prod" || st.Reason == "" {
		t.Fatalf("status = %+v", st)
	}
	pp, err := r.orch.PlanPromote(ctx, adminP(), r.prod.ID, r.rel)
	must(t, err)
	if len(pp.Plan.Moves) != 1 {
		t.Fatalf("the plan no longer offers the move: %+v", pp.Plan)
	}
	r.wFake.Err = nil
	j, err = r.orch.PromoteMoving(ctx, adminP(), r.prod.ID, r.rel, nil, r.refs(t, r.prod.ID, "shop/prod"))
	must(t, err)
	if j = r.wait(t, j); j.State != job.Done {
		t.Fatalf("retry = %s %q", j.State, j.Error)
	}
	if e = r.env(t, r.prod.ID); e.NodeID != "w1" || e.ReleaseID == nil {
		t.Errorf("env after the retry = node %q release %v", e.NodeID, e.ReleaseID)
	}
}

// A stack pin that moves several envs lists all of them and the one promote
// waits for all; another env's queued promote is not cancelled.
func TestPromoteMovingStackPinSeveralEnvs(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "pin: w1pl\n", "")
	ctx := context.Background()
	r.volume(t, r.prod, false)
	r.volume(t, r.qa, false)
	pp, err := r.orch.PlanPromote(ctx, adminP(), r.n().dev.ID, r.rel)
	must(t, err)
	var paths []string
	for _, m := range pp.Plan.Moves {
		paths = append(paths, m.Path)
	}
	if !slices.Equal(paths, []string{"shop/prod", "shop/qa"}) {
		t.Fatalf("moves = %v", paths)
	}
	j, err := r.orch.PromoteMoving(ctx, adminP(), r.n().dev.ID, r.rel, nil, r.refs(t, r.n().dev.ID))
	must(t, err)
	for _, k := range []string{movingKey(r.prod.ID), movingKey(r.qa.ID)} {
		if !slices.Contains(j.LockSet, k) {
			t.Errorf("promote locks %v lack %s", j.LockSet, k)
		}
	}
	if slices.Contains(j.LockSet, "env:"+r.prod.ID) || slices.Contains(j.LockSet, "env:"+r.qa.ID) {
		t.Errorf("promote locks %v hold another env's key", j.LockSet)
	}
	if j = r.wait(t, j); j.State != job.Done {
		t.Fatalf("promote = %s %q", j.State, j.Error)
	}
	for _, e := range []Environment{r.prod, r.qa} {
		if got := r.env(t, e.ID); got.NodeID != "w1" {
			t.Errorf("%s on %q", e.Slug, got.NodeID)
		}
	}
}

// A promote of an env with a move that did not finish is refused plainly,
// with or without moves.
func TestPromoteRefusedWithUnfinishedMove(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "", "")
	ctx := context.Background()
	must(t, r.st.Moves.Create(ctx, EnvMove{ID: "stuck", EnvID: r.prod.ID, FromNode: r.ctl.ID, ToNode: "w1", Live: true, Phase: move.Copying}))
	_, err := r.orch.Promote(ctx, adminP(), r.prod.ID, r.rel)
	if _, ok := errs.IsConflict(err); !ok || !strings.Contains(err.Error(), "has not finished") {
		t.Errorf("promote = %v", err)
	}
}

// An empty env pinned elsewhere is promoted although its current node is
// down; an unpinned env on a down node is still refused.
func TestPromoteRehomeSkipsOldNodeGate(t *testing.T) {
	t.Parallel()
	r := newRehomeRig(t, "", ", pin: ctlpl")
	ctx := context.Background()
	ctlpl := addPlacement(t, r.twoNodes, "ctlpl", r.ctl.ID, true)
	for _, e := range []Environment{r.prod, r.qa} {
		must(t, r.st.Environments.SetNode(ctx, e.ID, "w1"))
		must(t, r.st.Environments.SetPlacement(ctx, e.ID, r.w1pl.ID))
	}
	w1, err := r.st.Nodes.Get(ctx, "w1")
	must(t, err)
	w1.Status = node.StatusOffline
	must(t, r.st.Nodes.Update(ctx, w1))
	if _, err := r.orch.Promote(ctx, adminP(), r.qa.ID, r.rel); err == nil {
		t.Error("an unpinned env on a down node was queued")
	}
	j, err := r.orch.Promote(ctx, adminP(), r.prod.ID, r.rel)
	must(t, err)
	if j = r.wait(t, j); j.State != job.Done {
		t.Fatalf("promote = %s %q", j.State, j.Error)
	}
	if e := r.env(t, r.prod.ID); e.NodeID != r.ctl.ID || e.PlacementID != ctlpl.ID {
		t.Errorf("env on %q in %q", e.NodeID, e.PlacementID)
	}
}

// Another blocker refuses before any move is queued; an automatic promote
// (push, image watch) still blocks on the moves.
func TestPromoteMovingOtherBlockerAndAutomatic(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "", ", pin: w1pl, ingress: nowhere")
	ctx := context.Background()
	r.volume(t, r.prod, false)
	pp, err := r.orch.PlanPromote(ctx, adminP(), r.prod.ID, r.rel)
	must(t, err)
	if len(pp.Plan.Moves) != 1 || len(pp.Plan.OtherBlockers()) == 0 {
		t.Fatalf("plan = moves %v blockers %v", pp.Plan.Moves, pp.Plan.Blockers)
	}
	if _, err := r.orch.PromoteMoving(ctx, adminP(), r.prod.ID, r.rel, nil, r.refs(t, r.prod.ID, "shop/prod")); err == nil {
		t.Error("another blocker was not refused")
	}
	if n := moveJobs(t, r.twoNodes); n != 0 {
		t.Errorf("%d moves queued before the refusal", n)
	}
	r2 := newPinMoveRig(t, "", ", pin: w1pl")
	r2.volume(t, r2.prod, false)
	j, err := r2.orch.enqueuePromote(ctx, r2.prod.ID, r2.rel, false, false)
	must(t, err)
	if j = r2.wait(t, j); j.State != job.Failed || moveJobs(t, r2.twoNodes) != 0 {
		t.Errorf("automatic promote = %s, moves %d", j.State, moveJobs(t, r2.twoNodes))
	}
}

// Another env's queued promote is not cancelled by a Move and promote.
func TestPromoteMovingKeepsOtherQueuedPromote(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "", ", pin: w1pl")
	ctx := context.Background()
	r.volume(t, r.prod, false)
	qj, err := r.orch.enqueuePromote(ctx, r.qa.ID, r.rel, false, false)
	must(t, err)
	j, err := r.orch.PromoteMoving(ctx, adminP(), r.prod.ID, r.rel, nil, r.refs(t, r.prod.ID, "shop/prod"))
	must(t, err)
	r.wait(t, j)
	if got, err := r.orch.GetJob(ctx, qj.ID); err != nil || got.State == job.Cancelled {
		t.Errorf("the other env's promote = %v %v", got.State, err)
	}
}

// The promote job reads the move rows only: it applies nothing unless every
// move it carries is done, whatever the process did in between.
func TestPromoteMovesDoneReadsRows(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "", "")
	ctx := context.Background()
	must(t, r.st.Moves.Create(ctx, EnvMove{ID: "ok", EnvID: r.prod.ID, FromNode: r.ctl.ID, ToNode: "w1", Phase: move.Done}))
	must(t, r.st.Moves.Create(ctx, EnvMove{ID: "bad", EnvID: r.qa.ID, FromNode: r.ctl.ID, ToNode: "w1", Phase: move.RolledBack, Error: "the disk on w1 is full."}))
	if err := r.orch.promoteMovesDone(ctx, promoteJob{Moves: []promoteMove{{ID: "ok", Path: "shop/prod", To: "w1pl"}}}); err != nil {
		t.Errorf("done move: %v", err)
	}
	err := r.orch.promoteMovesDone(ctx, promoteJob{Moves: []promoteMove{{ID: "ok", Path: "shop/prod", To: "w1pl"}, {ID: "bad", Path: "shop/qa", To: "w1pl"}}})
	if err == nil || !strings.HasPrefix(err.Error(), "shop/qa did not move to w1pl, so nothing was promoted: ") || strings.Contains(err.Error(), "on w1 ") {
		t.Errorf("failed move: %v", err)
	}
	if err := r.orch.promoteMovesDone(ctx, promoteJob{Moves: []promoteMove{{ID: "gone", Path: "shop/qa", To: "w1pl"}}}); err != nil {
		t.Errorf("a move row that went with its deleted env refused: %v", err)
	}
}

// gitAddCommit is a second commit in a repo gitCommit made.
func gitAddCommit(t *testing.T, root, repo string, files map[string]string) string {
	t.Helper()
	work := filepath.Join(root, "work", repo)
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = work
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	for name, body := range files {
		must(t, os.WriteFile(filepath.Join(work, name), []byte(body), 0o600))
	}
	git("add", "-A")
	git("commit", "-m", "second")
	git("push", "origin", "HEAD:refs/heads/main")
	return git("rev-parse", "HEAD")
}

// Two envs move, the first finishes and the second fails: nothing is
// promoted, every word says the first already runs on the new placement, its
// Runs on box says so with no origin, and Move and promote again lists only
// the one left.
func TestPromoteMovingSecondMoveFails(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "pin: w1pl\n", "")
	ctx := context.Background()
	r.volume(t, r.prod, false)
	r.volume(t, r.qa, false)
	r.wFake.Err = map[string]error{"CreateVolume(data-qa)": errors.New("disk full")}
	dev := r.n().dev
	j, err := r.orch.PromoteMoving(ctx, adminP(), dev.ID, r.rel, nil, r.refs(t, dev.ID, "shop/prod", "shop/qa"))
	must(t, err)
	j = r.wait(t, j)
	if j.State != job.Failed || !strings.Contains(j.Error, "shop/qa did not move to w1pl, so nothing was promoted") ||
		!strings.Contains(j.Error, "shop/prod already moved and runs on w1pl.") {
		t.Fatalf("promote = %s %q", j.State, j.Error)
	}
	if e := r.env(t, dev.ID); e.ReleaseID != nil {
		t.Error("the promote applied although a move failed")
	}
	if e := r.env(t, r.prod.ID); e.NodeID != "w1" {
		t.Errorf("prod on %q, want the first move kept", e.NodeID)
	}
	st, err := r.orch.PromoteMoveStatus(ctx, dev.ID, r.rel)
	must(t, err)
	states := map[string]string{}
	for _, e := range st.Envs {
		states[e.Path] = e.State
	}
	if st.State != PromoteFailed || st.Failed != "shop/qa" || states["shop/prod"] != "done" || states["shop/qa"] != RunsOnFailed {
		t.Fatalf("status = %+v", st)
	}
	v, err := r.orch.RunsOn(ctx, ScopeEnv, r.prod.ID)
	must(t, err)
	if v.State != RunsOnRest || v.Name != "w1pl" || v.From != "" {
		t.Errorf("prod box = %+v, want Runs on w1pl with no origin", v)
	}
	sv, err := r.orch.RunsOn(ctx, ScopeStack, r.stack)
	must(t, err)
	if sv.Own != "" || sv.Name == "w1pl" {
		t.Errorf("stack box = %+v: the stack's own pin was never written", sv)
	}
	pp, err := r.orch.PlanPromote(ctx, adminP(), dev.ID, r.rel)
	must(t, err)
	if len(pp.Plan.Moves) != 1 || pp.Plan.Moves[0].Path != "shop/qa" {
		t.Fatalf("plan after = %+v", pp.Plan.Moves)
	}
	if _, err := r.orch.PromoteMoving(ctx, adminP(), dev.ID, r.rel, nil, []string{"shop/prod", "shop/qa"}); err == nil {
		t.Error("the old list was accepted")
	}
	r.wFake.Err = nil
	j, err = r.orch.PromoteMoving(ctx, adminP(), dev.ID, r.rel, nil, r.refs(t, dev.ID, "shop/qa"))
	must(t, err)
	if j = r.wait(t, j); j.State != job.Done {
		t.Fatalf("retry = %s %q", j.State, j.Error)
	}
}

// Every env that moves is checked before anything is queued, a move in
// cleaning included; the promoted env that does not move may be cleaning.
func TestPromoteMovingRefusesCleaningBeforeAnyMove(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "pin: w1pl\n", "")
	ctx := context.Background()
	r.volume(t, r.prod, false)
	r.volume(t, r.qa, false)
	dev := r.n().dev
	must(t, r.st.Moves.Create(ctx, EnvMove{ID: "left", EnvID: r.qa.ID, FromNode: r.ctl.ID, ToNode: "w1", Live: true, Phase: move.Cleaning}))
	_, err := r.orch.PromoteMoving(ctx, adminP(), dev.ID, r.rel, nil, []string{"shop/prod", "shop/qa"})
	if _, ok := errs.IsConflict(err); !ok {
		t.Fatalf("err = %v", err)
	}
	if n := moveJobs(t, r.twoNodes) + len(r.promoteJobs(t)); n != 0 {
		t.Errorf("%d jobs queued before the refusal", n)
	}
	if e := r.env(t, r.prod.ID); e.PlacementID == r.w1pl.ID {
		t.Error("prod was given the new placement before the refusal")
	}
	// the promoted env itself, which does not move, may have leftovers
	must(t, r.st.Moves.Update(ctx, EnvMove{ID: "left", EnvID: r.qa.ID, FromNode: r.ctl.ID, ToNode: "w1", Live: true, Phase: move.Done}))
	must(t, r.st.Moves.Create(ctx, EnvMove{ID: "devleft", EnvID: dev.ID, FromNode: r.ctl.ID, ToNode: "w1", Live: true, Phase: move.Cleaning}))
	if err := r.orch.promoteBusy(ctx, dev.ID, true, false); err != nil {
		t.Errorf("a promoted env in cleaning that does not move = %v", err)
	}
	if err := r.orch.promoteBusy(ctx, dev.ID, true, true); err == nil {
		t.Error("an env that moves while cleaning was let through")
	}
}

// A rollback to a release whose file pins elsewhere moves first, then rolls
// back, in one call.
func TestRollbackMovingMovesThenRollsBack(t *testing.T) {
	t.Parallel()
	root, gitOpt := testGit(t)
	_ = root
	r := newPinMoveRigAt(t, root, gitOpt, "", ", pin: w1pl") // release 1 pins prod
	ctx := context.Background()
	sha2 := gitAddCommit(t, root, "acme/shop", map[string]string{"stackr-compose.yml": rehomeFile("", "")})
	st, err := r.st.Stacks.Get(ctx, r.stack)
	must(t, err)
	rel2, err := r.orch.releases.Create(ctx, r.stack, "test", []release.Pin{{Slug: release.ConfigSlug, Repo: st.ConfigRepo, CommitSHA: sha2}})
	must(t, err)
	if j := r.wait(t, mustJob(t)(r.orch.Promote(ctx, adminP(), r.prod.ID, rel2.ID))); j.State != job.Done {
		t.Fatalf("promote of the newer release = %s %q", j.State, j.Error)
	}
	r.volume(t, r.prod, false)
	pp, err := r.orch.PlanPromote(ctx, adminP(), r.prod.ID, r.rel)
	must(t, err)
	if len(pp.Plan.Moves) != 1 || !r.orch.IsRollback(ctx, r.prod.ID, r.rel) {
		t.Fatalf("plan = %+v", pp.Plan)
	}
	j, err := r.orch.RollbackMoving(ctx, adminP(), r.prod.ID, r.rel, r.refs(t, r.prod.ID, "shop/prod"))
	must(t, err)
	if j = r.wait(t, j); j.State != job.Done {
		t.Fatalf("rollback = %s %q", j.State, j.Error)
	}
	e := r.env(t, r.prod.ID)
	if e.NodeID != "w1" || e.ReleaseID == nil || *e.ReleaseID != r.rel {
		t.Errorf("env = node %q release %v, want w1 on release 1", e.NodeID, e.ReleaseID)
	}
}

func mustJob(t *testing.T) func(Job, error) Job {
	return func(j Job, err error) Job {
		t.Helper()
		must(t, err)
		return j
	}
}

// restartRunner is a panel restart: the job runner dies, a new one starts on
// the same rows and the unfinished moves are queued again.
func (r *rehomeRig) restartRunner(t *testing.T) {
	t.Helper()
	rn := jobs.New(r.orch.jobRows, r.orch.handlers(), t.TempDir(), jobs.Options{})
	must(t, rn.Start(context.Background()))
	t.Cleanup(rn.Close)
}

// A restart between the move and the promote: the move is done and the
// promote still queued, so the new runner promotes.
func TestRestartMoveDonePromoteQueued(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "", ", pin: w1pl")
	ctx := context.Background()
	r.volume(t, r.prod, false)
	r.orch.jobs.Close()
	h := r.orch.handlers()
	h[kindPromote] = func(ctx context.Context, _ *jobs.Run) error { <-ctx.Done(); return ctx.Err() } // the promote has not run
	first := jobs.New(r.orch.jobRows, h, t.TempDir(), jobs.Options{})
	must(t, first.Start(ctx))
	j, err := r.orch.PromoteMoving(ctx, adminP(), r.prod.ID, r.rel, nil, r.refs(t, r.prod.ID, "shop/prod"))
	must(t, err)
	for range 500 {
		ms, _ := r.st.Moves.ListByEnv(ctx, r.prod.ID)
		got, _ := r.orch.GetJob(ctx, j.ID)
		if len(ms) == 1 && ms[0].Phase == move.Done && got.State == job.Running {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	first.Close()
	row, err := r.st.Jobs.Get(ctx, j.ID)
	must(t, err)
	row.State, row.Error, row.StartedAt, row.FinishedAt = job.Queued, "", nil, nil // it never started
	must(t, r.st.Jobs.Update(ctx, row))
	if e := r.env(t, r.prod.ID); e.ReleaseID != nil {
		t.Fatal("applied before the restart")
	}
	r.restartRunner(t)
	if j = r.wait(t, j); j.State != job.Done {
		t.Fatalf("after the restart = %s %q", j.State, j.Error)
	}
	if e := r.env(t, r.prod.ID); e.NodeID != "w1" || e.ReleaseID == nil {
		t.Errorf("env = node %q release %v", e.NodeID, e.ReleaseID)
	}
}

// A restart that cuts the move off: the promote applies nothing, the resumed
// move finishes, and the status says the release was not promoted and that
// the env already moved; promoting again then works.
func TestRestartMoveInterrupted(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "", ", pin: w1pl")
	ctx := context.Background()
	r.volume(t, r.prod, false)
	r.orch.jobs.Close()
	h := r.orch.handlers()
	h[kindMoveEnv] = func(ctx context.Context, _ *jobs.Run) error { <-ctx.Done(); return ctx.Err() } // cut off at its start
	first := jobs.New(r.orch.jobRows, h, t.TempDir(), jobs.Options{})
	must(t, first.Start(ctx))
	j, err := r.orch.PromoteMoving(ctx, adminP(), r.prod.ID, r.rel, nil, r.refs(t, r.prod.ID, "shop/prod"))
	must(t, err)
	for range 500 {
		if js, _ := r.st.Jobs.ListByState(ctx, "running"); len(js) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	first.Close()
	must(t, r.orch.resumeMoves(ctx)) // what a boot does: nothing runs the move, so it ends on the old node
	r.restartRunner(t)
	if j = r.wait(t, j); j.State != job.Failed {
		t.Fatalf("promote = %s %q, want it to apply nothing", j.State, j.Error)
	}
	if e := r.env(t, r.prod.ID); e.ReleaseID != nil {
		t.Error("promote applied before the move was done")
	}
	for range 500 { // the move ends rolled back, waiting for Try again
		if ms, _ := r.st.Moves.ListByEnv(ctx, r.prod.ID); len(ms) == 1 && ms[0].Phase == move.RolledBack {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	st, err := r.orch.PromoteMoveStatus(ctx, r.prod.ID, r.rel)
	must(t, err)
	if st == nil || st.State != PromoteFailed || !st.MovesStopped || st.Envs[0].State != "failed" || !strings.Contains(st.Envs[0].Reason, "cut off") {
		t.Fatalf("status = %+v", st)
	}
	j2, err := r.orch.PromoteMoving(ctx, adminP(), r.prod.ID, r.rel, nil, r.refs(t, r.prod.ID, "shop/prod"))
	must(t, err)
	if j2 = r.wait(t, j2); j2.State != job.Done {
		t.Fatalf("promote again = %s %q", j2.State, j2.Error)
	}
}

// After a re-home the managed record points at the new node.
func TestRehomeManagedRecordFollowsNode(t *testing.T) {
	t.Parallel()
	f := &zoneFake{}
	root, gitOpt := testGit(t)
	dnsOpt := WithDNS(func(string, DNSCreds) (DNSProvider, error) { return f, nil })
	r := newRehomeRigWith(t, root, "", ", pin: w1pl", gitOpt, dnsOpt)
	ctx := context.Background()
	for id, ip := range map[string]string{r.ctl.ID: "198.51.100.1", "w1": "198.51.100.2"} {
		nd, err := r.st.Nodes.Get(ctx, id)
		must(t, err)
		nd.PublicIP = ip
		if id == "w1" {
			nd.Tags = `["storage","ingress"]`
		}
		must(t, r.st.Nodes.Update(ctx, nd))
	}
	c, err := r.orch.AddConnector(ctx, ConnectorAdd{OrgID: nil, Kind: "namecheap", Values: map[string]string{"user": "u", "key": "k", "client_ip": "203.0.113.7"}})
	must(t, err)
	_, err = r.orch.ManageDNSDomain(ctx, nil, c.Connector.ID, "acme.dev", nil)
	must(t, err)
	// a tile row from a first promote that failed; the file names it, so the promote keeps it
	tl, err := r.orch.CreateTile(ctx, Tile{StackID: r.stack, EnvironmentID: r.prod.ID, Name: "web-dev", Kind: tile.Image, ImageRef: "nginx:2", ContainerPort: 80})
	must(t, err)
	_ = tl
	file := strings.Replace(rehomeFile("", ", pin: w1pl"), "port: 80}", "port: 80, domains: [{host: shop.acme.dev}]}", 1)
	sha := gitAddCommit(t, root, "acme/shop", map[string]string{"stackr-compose.yml": file})
	st, err := r.st.Stacks.Get(ctx, r.stack)
	must(t, err)
	rel, err := r.orch.releases.Create(ctx, r.stack, "test", []release.Pin{{Slug: release.ConfigSlug, Repo: st.ConfigRepo, CommitSHA: sha}})
	must(t, err)
	r.rel = rel.ID
	j, err := r.orch.Promote(ctx, adminP(), r.prod.ID, r.rel)
	must(t, err)
	if j = r.wait(t, j); j.State != job.Done {
		t.Fatalf("promote = %s %q", j.State, j.Error)
	}
	r.orch.WaitDNS()
	if got := f.shop(); !slices.Equal(got, []string{"A 198.51.100.2"}) {
		t.Errorf("after the re-home = %v, want the new node's address", got)
	}
}

// A promote the gate refuses queues no move, and an env that moves off a full
// node is not held by that node's disk.
func TestPromoteMovingGateBeforeMoves(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "pin: ctlpl\n", "")
	ctx := context.Background()
	addPlacement(t, r.twoNodes, "ctlpl", r.ctl.ID, true)
	for _, e := range []Environment{r.n().dev, r.prod, r.qa} {
		must(t, r.st.Environments.SetNode(ctx, e.ID, "w1"))
		must(t, r.st.Environments.SetPlacement(ctx, e.ID, r.w1pl.ID))
	}
	r.volume(t, r.prod, false)
	r.volume(t, r.qa, false)
	small := worker.Facts{Arch: "amd64", DiskFree: 100 << 20, DiskTotal: 1000 << 30, MemFree: 8 << 30}
	r.orch.mesh.Report(ctx, "w1", small)
	paths := func(envID string) []string {
		pp, err := r.orch.PlanPromote(ctx, adminP(), envID, r.rel)
		must(t, err)
		var out []string
		for _, mv := range pp.Plan.Moves {
			out = append(out, MoveRef(mv))
		}
		return out
	}
	// dev stays where it is on the full node: refused, and nothing moved
	if _, err := r.orch.PromoteMoving(ctx, adminP(), r.n().dev.ID, r.rel, nil, paths(r.n().dev.ID)); err == nil {
		t.Fatal("a promote the disk gate refuses was queued")
	}
	if n := moveJobs(t, r.twoNodes); n != 0 {
		t.Errorf("%d moves queued before the refused promote", n)
	}
	// prod moves off the full node: that node's disk does not hold it
	r2 := newPinMoveRig(t, "", ", pin: ctlpl")
	addPlacement(t, r2.twoNodes, "ctlpl", r2.ctl.ID, true)
	must(t, r2.st.Environments.SetNode(ctx, r2.prod.ID, "w1"))
	must(t, r2.st.Environments.SetPlacement(ctx, r2.prod.ID, r2.w1pl.ID))
	r2.volume(t, r2.prod, false)
	r2.orch.mesh.Report(ctx, "w1", small)
	r2.ctlFake.RunDetail = r2.wFake.RunDetail
	j, err := r2.orch.PromoteMoving(ctx, adminP(), r2.prod.ID, r2.rel, nil, paths2(r2))
	must(t, err)
	if j = r2.wait(t, j); j.State != job.Done {
		t.Fatalf("promote = %s %q", j.State, j.Error)
	}
}

func paths2(r *rehomeRig) []string {
	pp, _ := r.orch.PlanPromote(context.Background(), adminP(), r.prod.ID, r.rel)
	var out []string
	for _, mv := range pp.Plan.Moves {
		out = append(out, MoveRef(mv))
	}
	return out
}

// The confirm names the move it was shown: a plain path, or a mark of an
// earlier plan (another node, another placement), confirms nothing.
func TestPromoteMovingRefusesStaleMark(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "", ", pin: w1pl")
	ctx := context.Background()
	r.volume(t, r.prod, false)
	ref := r.refs(t, r.prod.ID)[0]
	if !strings.HasPrefix(ref, "shop/prod@") || len(ref) <= len("shop/prod@") {
		t.Fatalf("ref = %q", ref)
	}
	if _, err := r.orch.PromoteMoving(ctx, adminP(), r.prod.ID, r.rel, nil, []string{"shop/prod"}); err == nil || !strings.Contains(err.Error(), "Update stkr: this panel needs the newer stkr to confirm moves.") {
		t.Errorf("bare path: %v", err)
	}
	for _, bad := range []string{"shop/prod@", "shop/prod@0123456789ab"} {
		_, err := r.orch.PromoteMoving(ctx, adminP(), r.prod.ID, r.rel, nil, []string{bad})
		if _, ok := errs.IsConflict(err); !ok || !strings.Contains(err.Error(), "What moves has changed") {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if n := moveJobs(t, r.twoNodes); n != 0 {
		t.Errorf("%d moves queued", n)
	}
	// another owner moved the env to another node meanwhile: the old ref no longer matches
	must(t, r.st.Environments.SetNode(ctx, r.prod.ID, "w2"))
	if got := r.refs(t, r.prod.ID); len(got) > 0 && got[0] == ref {
		t.Errorf("ref %q did not change with the node", ref)
	}
	must(t, r.st.Environments.SetNode(ctx, r.prod.ID, r.ctl.ID))
	if _, err := r.orch.PromoteMoving(ctx, adminP(), r.prod.ID, r.rel, nil, []string{ref}); err != nil {
		t.Errorf("the shown ref: %v", err)
	}
}

// A pin that read as "empty, no question" re-homes only: an env a promote is
// busy on is not moved with no question, the box asks.
func TestEnvPinOfABusyEmptyEnvAsksInsteadOfMoving(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "", "")
	ctx := context.Background()
	r.n().tile(t, r.prod)
	if !r.orch.envEmpty(ctx, r.prod.ID) {
		t.Fatal("rig: the env is not empty")
	}
	r.orch.upgrading.Store(true) // hold the queue: the promote stays queued
	if _, err := r.orch.enqueuePromote(ctx, r.prod.ID, r.rel, false, false); err != nil {
		t.Fatal(err)
	}
	_, err := r.orch.PinScope(ctx, adminP(), ScopeEnv, r.prod.ID, "w1pl", "")
	var mn *MoveNeeded
	if !errors.As(err, &mn) {
		t.Fatalf("err = %v, want the confirm", err)
	}
	if n := moveJobs(t, r.twoNodes); n != 0 {
		t.Errorf("%d moves queued with no question", n)
	}
	if e := r.env(t, r.prod.ID); e.NodeID == "w1" || e.PinPlacementID != nil {
		t.Errorf("env = node %q pin %v", e.NodeID, e.PinPlacementID)
	}
}

// An env that waits for a node needs no move, so no confirm: the pin gives it
// the target's node.
func TestEnvWithNoNodeTakesAPinWithNoConfirm(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "", "")
	ctx := context.Background()
	must(t, r.st.Environments.SetNode(ctx, r.qa.ID, ""))
	if _, err := r.orch.MoveEnvToPlacement(ctx, adminP(), r.qa.ID, "w1pl", ""); err != nil {
		t.Fatalf("a nodeless env asked for a confirm: %v", err)
	}
	if e := r.env(t, r.qa.ID); e.NodeID != "w1" || e.PlacementID != r.w1pl.ID {
		t.Errorf("env = node %q placement %q", e.NodeID, e.PlacementID)
	}
}

// A listed move that cannot be confirmed from the review (no node to copy
// from) is a plan blocker with the way out, not a move with a button.
func TestMoveWithNoNodeIsABlockerNotAMove(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "pin: w1pl\n", "")
	ctx := context.Background()
	must(t, r.st.Environments.SetNode(ctx, r.qa.ID, ""))
	must(t, r.st.Volumes.Create(ctx, store.Volume{ID: uuid.NewString(), ScopeKind: "env", ScopeID: r.qa.ID, Slug: "data", Name: "data-qa", NodeID: r.ctl.ID, CreatedAt: time.Now()}))
	pp, err := r.orch.PlanPromote(ctx, adminP(), r.n().dev.ID, r.rel)
	must(t, err)
	if len(pp.Plan.Moves) != 0 {
		t.Errorf("moves = %+v", pp.Plan.Moves)
	}
	want := "shop/qa cannot be moved from here. Use Runs on in its Placement settings."
	if !slices.ContainsFunc(pp.Plan.Blockers, func(b string) bool { return strings.Contains(b, want) }) {
		t.Errorf("blockers = %q, want %q", pp.Plan.Blockers, want)
	}
}

// A panel restart (Close) cuts a move job but does not end it: the row stays
// running, the next Start resumes it, and the move finishes on the target. A
// move whose job failed for a real reason ends on the old node at boot.
func TestGracefulRestartResumesAMoveAndAFailedJobEndsIt(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "", ", pin: w1pl")
	ctx := context.Background()
	r.volume(t, r.prod, false)
	r.orch.jobs.Close()
	h := r.orch.handlers()
	h[kindMoveEnv] = func(ctx context.Context, _ *jobs.Run) error { <-ctx.Done(); return ctx.Err() } // cut off at its start
	first := jobs.New(r.orch.jobRows, h, t.TempDir(), jobs.Options{Resume: r.orch.moveJobResumes})
	must(t, first.Start(ctx))
	_, err := r.orch.PromoteMoving(ctx, adminP(), r.prod.ID, r.rel, nil, r.refs(t, r.prod.ID, "shop/prod"))
	must(t, err)
	for range 500 {
		if js, _ := r.st.Jobs.ListByState(ctx, "running"); len(js) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	first.Close()
	if js, _ := r.st.Jobs.ListByState(ctx, job.Running); !slices.ContainsFunc(js, func(j store.Job) bool { return j.Kind == string(kindMoveEnv) }) {
		t.Fatal("the move job did not stay running through Close")
	}
	rn := jobs.New(r.orch.jobRows, r.orch.handlers(), t.TempDir(), jobs.Options{Resume: r.orch.moveJobResumes})
	must(t, rn.Start(ctx))
	t.Cleanup(rn.Close)
	must(t, r.orch.resumeMoves(ctx))
	for range 1000 {
		if ms, _ := r.st.Moves.ListByEnv(ctx, r.prod.ID); len(ms) == 1 && ms[0].Phase == move.Done {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	ms, _ := r.st.Moves.ListByEnv(ctx, r.prod.ID)
	t.Fatalf("the resumed move did not finish: %+v", ms)
}

// A confirmed move is queued from the plan entry that matched: when the target
// placement is repointed to another node, or the env left its node, after the
// plan was read, the gate refuses and nothing is queued.
func TestConfirmedMoveGateRefusesWhatChanged(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "", ", pin: w1pl")
	ctx := context.Background()
	r.volume(t, r.prod, false)
	pp, err := r.orch.PlanPromote(ctx, adminP(), r.prod.ID, r.rel)
	must(t, err)
	if len(pp.Plan.Moves) != 1 {
		t.Fatalf("moves = %+v", pp.Plan.Moves)
	}
	pm := pp.Plan.Moves[0]
	if _, err := r.orch.gateConfirmedMove(ctx, pm); err != nil {
		t.Fatalf("the plan's own move: %v", err)
	}
	must(t, r.st.Placements.SetNode(ctx, r.w1pl.ID, r.ctl.ID)) // eu-prod repointed after the plan
	_, err = r.orch.gateConfirmedMove(ctx, pm)
	if _, ok := errs.IsConflict(err); !ok || !strings.Contains(err.Error(), "What moves has changed") {
		t.Errorf("repointed target: %v", err)
	}
	must(t, r.st.Placements.SetNode(ctx, r.w1pl.ID, "w1"))
	must(t, r.st.Environments.SetPlacement(ctx, r.prod.ID, r.w1pl.ID)) // the env's own placement changed: same nodes, another mark
	_, err = r.orch.gateConfirmedMove(ctx, pm)
	if _, ok := errs.IsConflict(err); !ok || !strings.Contains(err.Error(), "What moves has changed") {
		t.Errorf("changed placement: %v", err)
	}
	if n := moveJobs(t, r.twoNodes); n != 0 {
		t.Errorf("%d moves queued", n)
	}
}
