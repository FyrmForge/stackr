package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/planfile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func TestServerFileReviewedRepointMovesStoredData(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n, req := backupMoveFixture(t, false)
	v, _, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: req.EnvID}, "data", nil)
	must(t, err)
	backupMoveTestStorage(t, n, v)
	file := []byte("version: 1\nplacements:\n  eu: {node: w1}\n")
	plan, err := n.orch.PlanServerFile(ctx, file)
	must(t, err)
	var preview planfile.Plan
	must(t, json.Unmarshal([]byte(plan.Plan), &preview))
	if preview.Blocked() || preview.AutoOK() || !strings.Contains(plan.Plan, "volume through") {
		t.Fatalf("missing review data or risk: %+v", preview)
	}
	if _, err := n.orch.ApproveServerPlan(WithActor(ctx, n.admin.User.ID, ""), plan.ID, ApproveOpts{}); err == nil {
		t.Fatal("approved a data move without confirming")
	}
	j, err := n.orch.ApproveServerPlan(WithActor(ctx, n.admin.User.ID, ""), plan.ID, ApproveOpts{Confirm: true})
	must(t, err)
	if j = n.wait(t, j); j.State != "done" {
		t.Fatalf("apply job failed: %+v", j)
	}
	waitRepoint(t, n, pmDone)
	rows, err := n.st.Moves.ListByEnv(ctx, req.EnvID)
	must(t, err)
	if len(rows) != 1 || rows[0].PlacementMoveID == nil || rows[0].Phase != move.Done {
		t.Fatalf("missing linked move: %+v", rows)
	}
	_, state, err := loadBackupMove(ctx, n.st.Moves, rows[0].ID)
	must(t, err)
	if len(state.Backups) != 1 || !state.Restored[v.ID] {
		t.Fatalf("storage did not move: %+v", state)
	}
}

func TestReviewedRepointDoesNotSettleBeforeCleanup(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n, _ := backupMoveFixture(t, false)
	must(t, n.st.Tiles.Delete(ctx, n.edgeT.ID))
	must(t, n.st.Environments.SetNode(ctx, n.edge.ID, n.ctl.ID))
	must(t, n.st.Environments.SetPlacement(ctx, n.edge.ID, n.eu.ID))
	plan, err := n.orch.ReviewPlacementMove(ctx, n.admin, "eu", "w1")
	must(t, err)
	if !plan.OK || plan.Review == "" || len(plan.Envs) != 2 {
		t.Fatalf("both environments need a review: %+v", plan)
	}
	n.orch.upgrading.Store(true)
	j, err := n.orch.MovePlacement(ctx, n.admin, "eu", "w1", "eu", false, plan.Review)
	must(t, err)
	row, state, err := loadBackupMove(ctx, n.st.Moves, j.OperationID)
	must(t, err)
	if _, err := n.orch.RetryPlacementMove(ctx, n.admin, "eu"); err == nil {
		t.Fatal("retry accepted while a child still holds the nodes")
	}
	must(t, n.st.Environments.SetNode(ctx, row.EnvID, "w1"))
	status, err := n.orch.PlacementMove(ctx, "eu")
	must(t, err)
	p, err := n.st.Placements.Get(ctx, n.eu.ID)
	must(t, err)
	if p.NodeID != n.ctl.ID || status.Done != 0 || status.All != 2 {
		t.Fatalf("a target node alone counted as a completed move: %+v %+v", p, status)
	}
	must(t, n.st.Environments.SetNode(ctx, row.EnvID, n.ctl.ID))
	must(t, n.orch.CancelBackupEnvMove(ctx, n.admin, row.EnvID, row.ID, state.JobID))
	n.orch.upgrading.Store(false)
	waitRepoint(t, n, pmFailed)
	_, err = n.orch.RetryPlacementMove(ctx, n.admin, "eu")
	must(t, err)
	waitRepoint(t, n, pmDone)
	for _, id := range []string{n.dev.ID, n.edge.ID} {
		e, err := n.st.Environments.Get(ctx, id)
		must(t, err)
		if e.NodeID != "w1" {
			t.Fatalf("%s stayed on %s", e.Slug, e.NodeID)
		}
	}
}

func TestReviewedRepointRejectsNewSourceContainer(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n, _ := backupMoveFixture(t, true)
	plan, err := n.orch.ReviewPlacementMove(ctx, n.admin, "eu", "w1")
	must(t, err)
	if !plan.OK {
		t.Fatalf("review failed: %+v", plan.Checks)
	}
	n.ctlFake.Locked(func() {
		n.ctlFake.Containers = append(n.ctlFake.Containers, docker.Container{ID: "different",
			State: "exited", Labels: map[string]string{tile.LabelTile: n.devT.ID, tile.LabelRole: "replica"}})
	})
	if _, err := n.orch.MovePlacement(ctx, n.admin, "eu", "w1", "eu", false, plan.Review); !pmConflict(err) {
		t.Fatalf("old review accepted: %v", err)
	}
	p, err := n.st.Placements.Get(ctx, n.eu.ID)
	must(t, err)
	if p.NodeID != n.ctl.ID {
		t.Fatalf("stale review switched the node: %+v", p)
	}
}

func waitRepoint(t *testing.T, n *pmFix, want string) store.PlacementMove {
	t.Helper()
	for range 400 {
		p, err := n.st.PlacementMoves.Latest(context.Background(), n.eu.ID)
		must(t, err)
		if p.State == want {
			return p
		}
		if p.State == pmFailed {
			t.Fatalf("parent failed: %s", p.Error)
		}
		time.Sleep(10 * time.Millisecond)
	}
	p, _ := n.st.PlacementMoves.Latest(context.Background(), n.eu.ID)
	t.Fatalf("parent did not reach %s: %+v", want, p)
	return p
}

func twoEnvMoveStorage(t *testing.T, n *pmFix) *moveStorageDocker {
	t.Helper()
	ctx := t.Context()
	must(t, n.st.Tiles.Delete(ctx, n.edgeT.ID))
	must(t, n.st.Environments.SetNode(ctx, n.edge.ID, n.ctl.ID))
	must(t, n.st.Environments.SetPlacement(ctx, n.edge.ID, n.eu.ID))
	var volumes []store.Volume
	for _, id := range []string{n.dev.ID, n.edge.ID} {
		v, _, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: id}, "data", nil)
		must(t, err)
		volumes = append(volumes, v)
	}
	source, _ := backupMoveTestStorage(t, n, volumes...)
	return source
}

func TestOrgFileReviewedPinMovesMultipleEnvironments(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root, git := testGit(t)
	n, req := backupMoveFixture(t, false, git)
	twoEnvMoveStorage(t, n)
	gitCommit(t, root, "acme/placing", map[string]string{"stackr-org.yml": "version: 1\norg: acme\npin: " + req.Placement + "\nenv_colors:\n  dev: green\n"})
	stack, err := n.st.Stacks.Get(ctx, n.stack)
	must(t, err)
	_, err = n.orch.SetOrgConfigRepo(ctx, stack.OrgID, "", "acme/placing", "", "", true)
	must(t, err)
	plans, err := n.orch.OrgPlans(ctx, stack.OrgID, 10)
	must(t, err)
	if len(plans) != 1 || plans[0].Status != "pending" || strings.Contains(plans[0].Plan, "blockers") {
		t.Fatalf("org plan should require manual review: %+v", plans)
	}
	j, err := n.orch.ApproveOrgPlan(WithActor(ctx, n.admin.User.ID, ""), plans[0].ID, ApproveOpts{Confirm: true})
	must(t, err)
	if j = n.wait(t, j); j.State != "done" {
		t.Fatalf("apply job failed: %+v", j)
	}
	for _, envID := range []string{n.dev.ID, n.edge.ID} {
		var rows []EnvMove
		for range 400 {
			rows, err = n.st.Moves.ListByEnv(ctx, envID)
			must(t, err)
			if len(rows) > 0 && rows[0].FinishedAt != nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		env, err := n.st.Environments.Get(ctx, envID)
		must(t, err)
		if env.PinPlacementID != nil {
			t.Fatalf("inherited org pin became an explicit pin on %s", envID)
		}
		if len(rows) != 1 || rows[0].Phase != move.Done {
			t.Fatalf("approved pin did not move %s: %+v", envID, rows)
		}
	}
}

func TestReviewedDispatchRecordsCancelledPreflight(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n, _ := backupMoveFixture(t, false)
	plan, err := n.orch.PlanPlacementMove(ctx, "eu", "w1")
	must(t, err)
	if !plan.OK {
		t.Fatalf("cannot start fixture move: %+v", plan.Checks)
	}
	payload, err := json.Marshal(plan.review)
	must(t, err)
	pm := store.PlacementMove{ID: "time-out", PlacementID: n.eu.ID, FromNode: n.ctl.ID, ToNode: "w1",
		State: pmRunning, By: n.admin.User.ID, StartedAt: time.Now().UTC(), Review: string(payload)}
	must(t, n.st.PlacementMoves.Create(ctx, pm))
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := n.orch.dispatchReviewedRepoint(cancelled, pm.ID, false); err == nil {
		t.Fatal("cancelled dispatch reported success")
	}
	failed, err := n.st.PlacementMoves.Get(ctx, pm.ID)
	must(t, err)
	if failed.State != pmFailed || failed.Error == "" {
		t.Fatalf("cancelled dispatch did not record failure: %+v", failed)
	}
	// A transient read failure can also leave a running parent without a child.
	must(t, n.st.PlacementMoves.SetState(ctx, pm.ID, pmRunning, "", nil))
	_, err = n.orch.RetryPlacementMove(ctx, n.admin, "eu")
	must(t, err)
	waitRepoint(t, n, pmDone)
}

func TestRepointCannotOverlapAnotherTargetOfPinBatch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n, req := backupMoveFixture(t, false)
	primary, err := n.st.Placements.GetByName(ctx, req.Placement)
	must(t, err)
	plan, err := n.orch.ReviewPlacementMove(ctx, n.admin, "eu", "w1")
	must(t, err)
	if !plan.OK || plan.Review == "" {
		t.Fatalf("cannot start fixture move: %+v", plan)
	}
	payload, err := json.Marshal(repointReview{Placements: []string{primary.ID, n.eu.ID}})
	must(t, err)
	must(t, n.st.PlacementMoves.Create(ctx, store.PlacementMove{ID: "pin-active", PlacementID: primary.ID,
		PinScope: "org:example", State: pmRunning, FromNode: "w1", ToNode: n.ctl.ID, By: n.admin.User.ID,
		StartedAt: time.Now().UTC(), Review: string(payload)}))
	if _, err := n.orch.MovePlacement(ctx, n.admin, "eu", "w1", "eu", false, plan.Review); !pmConflict(err) {
		t.Fatalf("repoint was admitted while another batch touches its placement: %v", err)
	}
	status, err := n.orch.PlacementMove(ctx, req.Placement)
	must(t, err)
	if status != nil {
		t.Fatalf("a pin batch appeared as a placement repoint: %+v", status)
	}
}

func TestReviewedRepointRetriesOnlyOutstandingChildren(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n, _ := backupMoveFixture(t, false)
	source := twoEnvMoveStorage(t, n)
	plan, err := n.orch.ReviewPlacementMove(ctx, n.admin, "eu", "w1")
	must(t, err)
	if !plan.OK || len(plan.review.Moves) != 2 {
		t.Fatalf("two environments should be ready: %+v", plan)
	}
	n.orch.upgrading.Store(true)
	_, err = n.orch.MovePlacement(ctx, n.admin, "eu", "w1", "eu", false, plan.Review)
	must(t, err)
	first, second := plan.review.Moves[0], plan.review.Moves[1]
	name := second.Volumes[0].Name
	source.mu.Lock()
	original := source.volumes[name]
	delete(source.volumes, name)
	source.mu.Unlock()
	n.orch.upgrading.Store(false)
	waitRepoint(t, n, pmFailed)

	progress, err := n.orch.PlacementMove(ctx, "eu")
	must(t, err)
	if progress.Done != 1 || progress.All != 2 {
		t.Fatalf("partial progress was lost: %+v", progress)
	}
	source.mu.Lock()
	source.volumes[name] = original
	source.mu.Unlock()
	_, err = n.orch.RetryPlacementMove(ctx, n.admin, "eu")
	must(t, err)
	waitRepoint(t, n, pmDone)
	finished, err := n.st.Moves.ListByEnv(ctx, first.EnvID)
	must(t, err)
	if len(finished) != 1 || finished[0].Phase != move.Done {
		t.Fatalf("completed child replayed: %+v", finished)
	}
}

func TestReviewedSetCannotSilentlyBecomeEmpty(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n, _ := backupMoveFixture(t, true)
	plan, err := n.orch.ReviewPlacementMove(ctx, n.admin, "eu", "w1")
	must(t, err)
	if !plan.OK || plan.Review == "" {
		t.Fatalf("review: %+v", plan.Checks)
	}
	must(t, n.st.Environments.SetNode(ctx, n.dev.ID, "w1"))
	if _, err := n.orch.MovePlacement(ctx, n.admin, "eu", "w1", "eu", false, plan.Review); !pmConflict(err) {
		t.Fatalf("changed set accepted: %v", err)
	}
	if _, err := acceptPinReview(WithPinMoveReview(ctx, "old"), nil, n.admin, ""); !pmConflict(err) {
		t.Fatalf("old pin review accepted: %v", err)
	}
}

func TestReviewedPinRecoveryClearsAttention(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n, req := backupMoveFixture(t, true)
	n.ctlFake.Locked(func() {
		n.ctlFake.Containers = append(n.ctlFake.Containers, docker.Container{ID: "old-source", Name: "old-source", State: "running",
			Labels: map[string]string{tile.LabelTile: n.devT.ID, tile.LabelRole: "replica"}})
		n.ctlFake.Err = map[string]error{"Stop": errors.New("stop outcome unknown")}
	})
	plans, err := n.orch.PlanPin(ctx, n.admin, ScopeStack, n.stack, req.Placement)
	must(t, err)
	if len(plans) == 0 || plans[0].Review == "" {
		t.Fatalf("no reviewed moves: %+v", plans)
	}
	jobs, err := n.orch.PinScope(WithPinMoveReview(ctx, plans[0].Review), n.admin, ScopeStack, n.stack, req.Placement, "shop")
	must(t, err)
	j := n.wait(t, jobs[0])
	m, state := waitBackupMove(t, n, j.OperationID, func(_ EnvMove, s backupMoveOperation) bool {
		progress, err := n.orch.PinProgress(ctx, ScopeStack, n.stack)
		must(t, err)
		return s.State == moveNeedsAttention && progress.Attention
	})
	check := func(want string) {
		t.Helper()
		status, err := n.orch.PinStatus(ctx, ScopeStack, n.stack, jobs[0].PinMoveID)
		must(t, err)
		progress, err := n.orch.PinProgress(ctx, ScopeStack, n.stack)
		must(t, err)
		if status.State != want || !progress.Moving || progress.Attention != (want == moveNeedsAttention) {
			t.Fatalf("want %s: %+v %+v", want, status, progress)
		}
	}

	check(moveNeedsAttention)
	// Keep the recovery job queued so completion cannot mask a stale warning.
	n.orch.upgrading.Store(true)
	_, err = n.orch.RecoverBackupEnvMove(ctx, n.admin, m.EnvID, BackupMoveRecovery{MoveID: m.ID, JobID: state.JobID, Step: state.Step, Action: BackupMoveResume, Confirmed: true})
	must(t, err)
	check(pmRunning)
}

// A child left touched across a restart keeps its parent running even when
// the batch's approving key is gone, so an administrator can still recover
// it. Recovery finishes that child only: the sibling needs the original
// authority, so the batch stops instead of starting it.
func TestReviewedPinRecoversChildWithoutApproverKey(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n, req := backupMoveFixture(t, false)
	twoEnvMoveStorage(t, n)
	n.ctlFake.Locked(func() { n.ctlFake.Err = map[string]error{"TarVolume": errors.New("backup interrupted")} })
	plans, err := n.orch.PlanPin(ctx, n.admin, ScopeStack, n.stack, req.Placement)
	must(t, err)
	if len(plans) != 2 || plans[0].Review == "" {
		t.Fatalf("two environments should move: %+v", plans)
	}
	jobs, err := n.orch.PinScope(WithPinMoveReview(ctx, plans[0].Review), n.admin, ScopeStack, n.stack, req.Placement, "shop")
	must(t, err)
	parentID := jobs[0].PinMoveID
	m, state := waitBackupMove(t, n, jobs[0].OperationID, func(_ EnvMove, s backupMoveOperation) bool { return s.State == moveNeedsAttention })
	n.wait(t, Job{ID: state.JobID})
	if state.Step != backupMoveArchive || !state.SourceTouched {
		t.Fatalf("expected an interrupted archive: %+v", state)
	}
	// The approving key is removed before the controller restarts.
	_, err = n.st.DB().ExecContext(ctx, "UPDATE placement_moves SET key_id = ? WHERE id = ?", "removed-key", parentID)
	must(t, err)
	must(t, n.orch.mutateBackupMove(ctx, m.ID, state.JobID, func(_ context.Context, _ store.Tx, _ *EnvMove, s *backupMoveOperation) error {
		s.KeyID = "removed-key"
		return nil
	}))
	must(t, n.orch.fenceBackupMovesAtBoot(ctx))
	must(t, n.orch.resumeMoves(ctx))
	parent, err := n.st.PlacementMoves.Get(ctx, parentID)
	must(t, err)
	pauses, err := n.orch.jobs.Pauses(ctx)
	must(t, err)
	if parent.State != pmRunning || parent.Error == "" || len(pauses) != 3 {
		t.Fatalf("boot gave up on a recoverable child: %+v, %d pauses", parent, len(pauses))
	}
	review := BackupMoveRecovery{MoveID: m.ID, JobID: state.JobID, Step: state.Step, Action: BackupMoveResume, Confirmed: true}
	if _, err := n.orch.RecoverBackupEnvMove(ctx, ownerP("acme"), m.EnvID, review); err == nil {
		t.Fatal("a non-administrator recovered the move")
	}
	n.ctlFake.Locked(func() { delete(n.ctlFake.Err, "TarVolume") })
	_, err = n.orch.RecoverBackupEnvMove(ctx, n.admin, m.EnvID, review)
	must(t, err)
	m, _ = waitBackupMove(t, n, m.ID, func(m EnvMove, s backupMoveOperation) bool {
		return m.FinishedAt != nil || s.State == moveNeedsAttention
	})
	if m.Phase != move.Done {
		t.Fatalf("recovery could not finish the child: %+v", m)
	}
	for range 400 {
		if parent, err = n.st.PlacementMoves.Get(ctx, parentID); err != nil || parent.State != pmRunning {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	must(t, err)
	sibling := n.dev.ID
	if m.EnvID == sibling {
		sibling = n.edge.ID
	}
	rows, err := n.st.Moves.ListByEnv(ctx, sibling)
	must(t, err)
	pauses, err = n.orch.jobs.Pauses(ctx)
	must(t, err)
	if parent.State != pmFailed || len(rows) != 0 || len(pauses) != 0 {
		t.Fatalf("recovery approved the next environment: %+v, %d sibling moves, %d pauses", parent, len(rows), len(pauses))
	}
}

// A pin interrupted before the target starts saves nothing until an
// administrator resumes it; then the pin lands with the move.
func TestInterruptedExplicitEnvPinRecordsPinAfterRecovery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n, req := backupMoveFixture(t, false)
	v, _, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: req.EnvID}, "data", nil)
	must(t, err)
	backupMoveTestStorage(t, n, v)
	n.ctlFake.Locked(func() { n.ctlFake.Err = map[string]error{"TarVolume": errors.New("backup interrupted")} })
	pin, err := n.orch.ReviewEnvPin(ctx, n.admin, req.EnvID, req.Placement)
	must(t, err)
	jobs, err := n.orch.PinScope(WithPinMoveReview(ctx, pin.Review), n.admin, ScopeEnv, req.EnvID, req.Placement, n.dev.Slug)
	must(t, err)
	m, state := waitBackupMove(t, n, jobs[0].OperationID, func(_ EnvMove, s backupMoveOperation) bool { return s.State == moveNeedsAttention })
	n.wait(t, Job{ID: state.JobID})
	e, err := n.st.Environments.Get(ctx, req.EnvID)
	must(t, err)
	if state.Step != backupMoveArchive || e.PinPlacementID != nil {
		t.Fatalf("the pin was saved before the target started: %+v, %v", state, e.PinPlacementID)
	}
	must(t, n.orch.fenceBackupMovesAtBoot(ctx))
	n.ctlFake.Locked(func() { delete(n.ctlFake.Err, "TarVolume") })
	_, err = n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, BackupMoveRecovery{
		MoveID: m.ID, JobID: state.JobID, Step: state.Step, Action: BackupMoveResume, Confirmed: true,
	})
	must(t, err)
	m, _ = waitBackupMove(t, n, m.ID, func(m EnvMove, s backupMoveOperation) bool {
		return m.FinishedAt != nil || s.State == moveNeedsAttention
	})
	e, err = n.st.Environments.Get(ctx, req.EnvID)
	must(t, err)
	if m.Phase != move.Done || e.NodeID != m.ToNode || e.PlacementID != state.Plan.Placement || e.PinPlacementID == nil || *e.PinPlacementID != e.PlacementID {
		t.Fatalf("recovered pin: phase=%s node=%s placement=%s pin=%v", m.Phase, e.NodeID, e.PlacementID, e.PinPlacementID)
	}
}
