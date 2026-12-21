package service

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

const movePromoteWeb = "base:\n  tiles:\n    web: {image: nginx:1, port: 80}\n"

func seedMovePromoteImage(t *testing.T, n *pmFix, releaseID string) string {
	t.Helper()
	digest := "sha256:" + strings.Repeat("b", 64)
	must(t, n.st.ReleaseTiles.Create(t.Context(), store.ReleaseTile{
		ID: "pinned-web", ReleaseID: releaseID, Slug: "web", Repo: "nginx:1", Digest: digest,
	}))
	return "nginx@" + digest
}

func movePromoteFixture(t *testing.T, extra string, opts ...Option) (*pmFix, PromoteMoveReview, store.Volume, store.ReleaseTile) {
	t.Helper()
	ctx := t.Context()
	cfg := "version: 1\nstack: shop\nladder: [dev, edge]\nhead: main\nvolumes: {data: {}}\n" +
		"environments:\n  dev: {pin: backup-move-target, color: sky}\n  edge: {from: promote}\n" + extra
	n, req := backupMoveFixture(t, false, append(opts, withSetup(func(o *Orchestrator) {
		o.promote.Config = func(_ context.Context, _ store.Stack, _ string, _ io.Writer) ([]byte, promote.Fetcher, error) {
			return []byte(cfg), nil, nil
		}
	}))...)

	v, _, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: req.EnvID}, "data", nil)
	must(t, err)
	backupMoveTestStorage(t, n, v)
	rel := store.Release{ID: "promote-with-move", StackID: n.dev.StackID, Number: 90, CreatedAt: time.Now()}
	must(t, n.st.Releases.Create(ctx, rel))
	configPin := store.ReleaseTile{ID: "reviewed-config", ReleaseID: rel.ID, Slug: release.ConfigSlug, Repo: "acme/shop", CommitSHA: strings.Repeat("a", 40)}
	must(t, n.st.ReleaseTiles.Create(ctx, configPin))
	return n, PromoteMoveReview{EnvID: req.EnvID, ReleaseID: rel.ID}, v, configPin
}

func readyMovePromotion(t *testing.T, n *pmFix, ref string) {
	t.Helper()
	n.wFake.Locked(func() {
		n.wFake.ListRuns = true
		n.wFake.RunIDs = []string{"move-pause", "move-web"}
		n.wFake.RunDetail = &docker.Detail{Running: true}
		n.wFake.Digests = map[string]string{ref: strings.SplitN(ref, "@", 2)[1]}
		n.wFake.Details["move-pause"] = docker.Detail{Running: true, Networks: map[string]string{n.dev.Network: "10.209.0.3"}}
		n.wFake.Details["move-web"] = docker.Detail{Running: true, Networks: map[string]string{n.dev.Network: "10.209.0.4"}}
	})
}

func TestMoveAndPromoteWaitsForTheApprovedReleaseBeforeCleanup(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n, req, v, _ := movePromoteFixture(t, movePromoteWeb)
	ref := seedMovePromoteImage(t, n, req.ReleaseID)
	readyMovePromotion(t, n, ref)
	ordinary, err := n.orch.PlanPromote(ctx, n.admin, req.EnvID, req.ReleaseID)
	must(t, err)
	if ordinary.CanDeploy {
		t.Fatal("plain promotion may not silently approve a move")
	}
	review, err := n.orch.PlanPromoteMove(ctx, n.admin, req)
	must(t, err)
	if review.Release.Release != 90 || len(review.Move.Volumes) != 1 || review.Review == "" {
		t.Fatalf("incomplete review: %+v", review)
	}
	wrong := review.PromoteMoveReview
	wrong.Ticked = []string{"not-a-reviewed-change"}
	if _, err := n.orch.StartPromoteMove(ctx, n.admin, wrong); !pmConflict(err) {
		t.Fatalf("unreviewed selection = %v", err)
	}
	j, err := n.orch.StartPromoteMove(ctx, n.admin, review.PromoteMoveReview)
	must(t, err)
	m, state := waitBackupMove(t, n, j.OperationID, func(m EnvMove, s backupMoveOperation) bool {
		return m.FinishedAt != nil || s.State == moveNeedsAttention
	})
	if m.Phase != move.Done || state.Promote == nil || state.Promote.Applied == nil || len(state.Jobs) != 6 {
		t.Fatalf("combined move and release = %s %s, jobs %v, promotion %+v", m.Phase, m.Error, state.Jobs, state.Promote)
	}
	env, err := n.st.Environments.Get(ctx, req.EnvID)
	must(t, err)
	if env.NodeID != "w1" || env.ReleaseID == nil || *env.ReleaseID != req.ReleaseID || env.Color != "sky" || env.PinPlacementID == nil || *env.PinPlacementID != env.PlacementID {
		t.Fatalf("approved release did not land on the reviewed target: %+v", env)
	}
	promotion, err := n.orch.GetJob(ctx, state.Promote.JobID)
	must(t, err)
	if promotion.State != job.Done || promotion.ReleaseID == nil || *promotion.ReleaseID != req.ReleaseID || state.Jobs[4] != promotion.ID {
		t.Fatalf("invalid promotion step: %+v", promotion)
	}
	if !sawCall(n.ctlFake, "RemoveVolume("+v.Name+")") {
		t.Fatal("successful verified release did not permit cleanup")
	}
	web, err := n.orch.tiles.GetBySlug(ctx, env.ID, "web")
	must(t, err)
	copies, err := n.orch.docker.List(docker.WithNode(ctx, "w1"), map[string]string{tile.LabelTile: web.ID, tile.LabelRole: "replica"})
	must(t, err)
	if len(copies) != 1 || copies[0].State != "running" || copies[0].Image != ref {
		t.Fatalf("approved pinned workload did not come up on B: %+v", copies)
	}
	status, err := n.orch.BackupEnvMoveStatus(ctx, req.EnvID, m.ID)
	must(t, err)
	if status.Promotion == nil || status.Promotion.State != "applied" {
		t.Fatalf("move history lost the release result: %+v", status)
	}
	must(t, n.orch.verifyMoveBackup(ctx, m.ID, v.ID, state.Backups[v.ID], review.Move.DestinationID))
}

func TestMoveAndPromoteRejectsChangedReleaseBeforeTouchingSource(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n, req, v, pin := movePromoteFixture(t, "")
	review, err := n.orch.PlanPromoteMove(ctx, n.admin, req)
	must(t, err)
	n.orch.upgrading.Store(true)
	j, err := n.orch.StartPromoteMove(ctx, n.admin, review.PromoteMoveReview)
	must(t, err)
	pin.CommitSHA = strings.Repeat("b", 40)
	must(t, n.st.ReleaseTiles.Update(ctx, pin))
	n.orch.upgrading.Store(false)
	m, state := waitBackupMove(t, n, j.OperationID, func(m EnvMove, _ backupMoveOperation) bool { return m.FinishedAt != nil })
	if m.Phase != move.RolledBack || state.SourceTouched || sawCall(n.ctlFake, "TarVolume("+v.Name+")") {
		t.Fatalf("changed release touched source: %s %s %+v", m.Phase, m.Error, state)
	}
}

func TestMoveAndPromoteFailedReleasePreservesBothCopiesAndPause(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n, req, v, _ := movePromoteFixture(t, movePromoteWeb)
	seedMovePromoteImage(t, n, req.ReleaseID)
	n.wFake.Locked(func() { n.wFake.Err = map[string]error{"Run": errors.New("release container failed")} })
	review, err := n.orch.PlanPromoteMove(ctx, n.admin, req)
	must(t, err)
	j, err := n.orch.StartPromoteMove(ctx, n.admin, review.PromoteMoveReview)
	must(t, err)
	m, state := waitBackupMove(t, n, j.OperationID, func(m EnvMove, s backupMoveOperation) bool {
		return m.FinishedAt != nil || s.State == moveNeedsAttention
	})
	if m.FinishedAt != nil || state.Step != backupMovePromote || state.Promote.Applied != nil || state.Promote.Candidate != nil || len(state.Jobs) != 5 {
		t.Fatalf("failure didn't stop at release: %s %s, jobs %v", m.Phase, m.Error, state.Jobs)
	}
	n.wait(t, Job{ID: state.JobID})
	must(t, n.orch.fenceBackupMovesAtBoot(ctx))
	status, err := n.orch.BackupEnvMoveStatus(ctx, req.EnvID, m.ID)
	must(t, err)
	if status.Promotion == nil || status.Promotion.State != "needs_attention" || !status.TargetMayWrite {
		t.Fatalf("release failure was indistinguishable from a failed transfer: %+v", status)
	}
	env, err := n.st.Environments.Get(ctx, req.EnvID)
	must(t, err)
	if env.NodeID != "w1" {
		t.Fatalf("failure returned to the source: %+v", env)
	}
	for _, node := range []string{n.ctl.ID, "w1"} {
		info, err := n.orch.docker.InspectVolume(docker.WithNode(ctx, node), v.Name)
		must(t, err)
		if info.Name != v.Name {
			t.Fatalf("lost volume on %s: %+v", node, info)
		}
	}
	if sawCall(n.ctlFake, "RemoveVolume("+v.Name+")") || !errors.Is(n.orch.guardBackupMove(ctx, req.EnvID), jobs.ErrPaused) {
		t.Fatal("failed release deleted the source or released work")
	}
	_, after, err := loadBackupMove(ctx, n.st.Moves, m.ID)
	must(t, err)
	if !slices.Equal(after.Jobs, state.Jobs) {
		t.Fatal("restart replayed the transfer or release")
	}
	n.wFake.Locked(func() { n.wFake.Err = nil })
	if status.RecoveryAction != "" || !strings.Contains(status.RecoveryReason, "may have started") {
		t.Fatalf("uncertain start exposed a recovery action: %+v", status)
	}
	if _, err := n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, BackupMoveRecovery{
		MoveID: m.ID, JobID: state.JobID, Step: state.Step, Action: BackupMoveKeepTarget, Confirmed: true,
	}); !pmConflict(err) {
		t.Fatalf("keep-target accepted an incomplete release: %v", err)
	}
	if _, err := n.orch.PlanBackupMoveRepair(ctx, n.admin, req.EnvID, m.ID); !pmConflict(err) {
		t.Fatalf("repair accepted an uncertain start: %v", err)
	}
	if err := n.orch.guardBackupMove(ctx, req.EnvID); !errors.Is(err, jobs.ErrPaused) {
		t.Fatalf("incomplete release lost the pause: %v", err)
	}
}

type promotionVerificationDocker struct {
	*moveStorageDocker
	fail atomic.Bool
}

// Lose the volume inventory only at post-apply verification, after the
// successful rollout of web. The archive, restore and old release can finish.
func (d *promotionVerificationDocker) ListVolumes(ctx context.Context, labels map[string]string) ([]docker.VolumeInfo, error) {
	if labels["stackr.move"] != "" && d.fail.Load() {
		var promoted bool
		d.Locked(func() {
			promoted = slices.ContainsFunc(d.Containers, func(c docker.Container) bool { return c.Labels[tile.LabelRole] == "replica" })
		})
		if promoted {
			return nil, errors.New("cannot read target volume inventory")
		}
	}
	return d.moveStorageDocker.ListVolumes(ctx, labels)
}

func TestMoveAndPromoteKeepTargetVerifiesCompletedApplyWithoutReplay(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n, req, v, _ := movePromoteFixture(t, movePromoteWeb)
	ref := seedMovePromoteImage(t, n, req.ReleaseID)
	readyMovePromotion(t, n, ref)
	target := &promotionVerificationDocker{moveStorageDocker: &moveStorageDocker{Fake: n.wFake, volumes: map[string]docker.VolumeInfo{}}}
	target.fail.Store(true)
	n.orch.docker.(*DockerRouter).Set("w1", target)
	review, err := n.orch.PlanPromoteMove(ctx, n.admin, req)
	must(t, err)
	start, err := n.orch.StartPromoteMove(ctx, n.admin, review.PromoteMoveReview)
	must(t, err)
	m, state := waitBackupMove(t, n, start.OperationID, func(m EnvMove, s backupMoveOperation) bool {
		return m.FinishedAt != nil || s.State == moveNeedsAttention
	})
	n.wait(t, Job{ID: state.JobID})
	if state.Step != backupMovePromote || state.Promote.Candidate == nil || len(state.Promote.Candidate.Replicas) != 1 || state.Promote.Applied != nil ||
		!strings.Contains(m.Error, "cannot read target volume inventory") {
		t.Fatalf("the completed apply was not checkpointed: %+v, %s", state.Promote, m.Error)
	}
	must(t, n.orch.fenceBackupMovesAtBoot(ctx))
	approved := BackupMoveRecovery{MoveID: m.ID, JobID: state.JobID, Step: state.Step, Action: BackupMoveKeepTarget, Confirmed: true}
	target.fail.Store(false)
	originalReplica := state.Promote.Candidate.Replicas[0]
	n.wFake.Locked(func() {
		for i := range n.wFake.Containers {
			if n.wFake.Containers[i].ID == originalReplica {
				n.wFake.Containers[i].ID = "replacement"
			}
		}
	})
	rejected, err := n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, approved)
	must(t, err)
	if result := n.wait(t, rejected); result.State != job.Failed {
		t.Fatalf("accepted unfamiliar replica: %+v", result)
	}
	if err := n.orch.guardBackupMove(ctx, req.EnvID); !errors.Is(err, jobs.ErrPaused) {
		t.Fatalf("verification failure released the pause: %v", err)
	}
	n.wFake.Locked(func() {
		for i := range n.wFake.Containers {
			if n.wFake.Containers[i].ID == "replacement" {
				n.wFake.Containers[i].ID = originalReplica
			}
		}
	})
	if _, err := n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, approved); !errors.Is(err, jobs.ErrPauseChanged) {
		t.Fatalf("accepted stale recovery: %v", err)
	}
	approved.JobID = rejected.ID
	buildErr := func() error { return errors.New("proxy configuration cannot be read") }
	n.orch.buildErr.Store(&buildErr)
	proxyRejected, err := n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, approved)
	must(t, err)
	if result := n.wait(t, proxyRejected); result.State != job.Failed ||
		!strings.Contains(result.Error, "Could not refresh proxy configuration") {
		t.Fatalf("recovery accepted a failed proxy rebuild: %+v", result)
	}
	n.orch.buildErr.Store(nil)
	approved.JobID = proxyRejected.ID
	accepted, err := n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, approved)
	must(t, err)
	if result := n.wait(t, accepted); result.State != job.Done {
		t.Fatalf("could not verify completed apply: %+v", result)
	}
	m, state = waitBackupMove(t, n, m.ID, func(m EnvMove, _ backupMoveOperation) bool { return m.FinishedAt != nil })
	status, err := n.orch.BackupEnvMoveStatus(ctx, req.EnvID, m.ID)
	must(t, err)
	if m.Phase != move.Done || state.Promote.Applied == nil || state.Promote.Candidate != nil ||
		!status.SourceRetained || status.Promotion.State != "applied" {
		t.Fatalf("recovery did not retain source and verify the release: %+v", status)
	}
	must(t, n.orch.guardBackupMove(ctx, req.EnvID))
	if sawCall(n.ctlFake, "RemoveVolume("+v.Name+")") {
		t.Fatal("recovery cleaned up the source")
	}
	var runs int
	for _, call := range n.wFake.Calls() {
		if call.Method == "Run" {
			runs++
		}
	}
	if runs != 2 {
		t.Fatalf("recovery replayed target work: %d runs", runs)
	}
	must(t, n.orch.verifyMoveBackup(ctx, m.ID, v.ID, state.Backups[v.ID], review.Move.DestinationID))
}

func TestMoveAndPromoteRequiresMatchingReleasePins(t *testing.T) {
	t.Parallel()
	n, req, _, _ := movePromoteFixture(t, movePromoteWeb)
	if _, err := n.orch.PlanPromoteMove(t.Context(), n.admin, req); !pmConflict(err) {
		t.Fatalf("unbound tag was approved for a combined move: %v", err)
	}
}

type repairFixtureDocker struct {
	*moveStorageDocker
	failSecond        atomic.Bool
	starts            atomic.Int32
	failAfterReplicas atomic.Bool
}

func (d *repairFixtureDocker) Start(ctx context.Context, id string) error {
	if err := d.Fake.Start(ctx, id); err != nil {
		return err
	}
	if d.failSecond.Load() && d.starts.Add(1) == 2 {
		// The worker accepted the start. Only the panel's reply is lost.
		d.Locked(func() { d.StopExits = map[string]bool{id: true} })
		return errors.New("second replica start response was lost")
	}
	return nil
}

func (d *repairFixtureDocker) ListVolumes(ctx context.Context, labels map[string]string) ([]docker.VolumeInfo, error) {
	if labels["stackr.move"] != "" && d.failAfterReplicas.Load() {
		var running int
		d.Locked(func() {
			for _, c := range d.Containers {
				if c.Labels[tile.LabelRole] == "replica" && c.State == "running" {
					running++
				}
			}
		})
		if running == 2 {
			return nil, errors.New("target storage check temporarily unavailable")
		}
	}
	return d.moveStorageDocker.ListVolumes(ctx, labels)
}

func movePromotionBeforeStartFailure(t *testing.T, opts ...Option) (*pmFix, PromoteMoveReview, store.Volume, EnvMove, backupMoveOperation, *repairFixtureDocker) {
	t.Helper()
	ctx := t.Context()
	yml := "base:\n  tiles:\n    web:\n      image: nginx:1\n      port: 80\n      replicas: 2\n      env: {TOKEN: '${{ params.app.token }}'}\n"
	n, req, v, _ := movePromoteFixture(t, yml, opts...)
	now := time.Now()
	must(t, n.st.Params.Create(ctx, store.Param{
		ID: "repair-secret", ScopeKind: "env", ScopeID: req.EnvID, Collection: "app", Name: "token",
		Kind: "secret", Value: "fixture-value", CreatedAt: now, UpdatedAt: now,
	}))
	ref := seedMovePromoteImage(t, n, req.ReleaseID)
	readyMovePromotion(t, n, ref)
	n.wFake.Locked(func() {
		n.wFake.Err = map[string]error{
			"LocalDigest(" + ref + ")": docker.ErrNotFound,
			"Pull(" + ref + ")":        errors.New("pinned image is temporarily unavailable"),
		}
	})
	target := &repairFixtureDocker{moveStorageDocker: &moveStorageDocker{Fake: n.wFake, volumes: map[string]docker.VolumeInfo{}}}
	n.orch.docker.(*DockerRouter).Set("w1", target)
	review, err := n.orch.PlanPromoteMove(ctx, n.admin, req)
	must(t, err)
	start, err := n.orch.StartPromoteMove(ctx, n.admin, review.PromoteMoveReview)
	must(t, err)
	m, state := waitBackupMove(t, n, start.OperationID, func(m EnvMove, s backupMoveOperation) bool {
		return m.FinishedAt != nil || s.State == moveNeedsAttention
	})
	n.wait(t, Job{ID: state.JobID})
	if !strings.Contains(m.Error, "temporarily unavailable") || state.Promote.Repair == nil {
		t.Fatalf("no recorded pre-start failure: %+v, %s", state.Promote, m.Error)
	}
	n.wFake.Locked(func() {
		n.wFake.Err = nil
		n.wFake.RunIDs = []string{"repair-web-1", "repair-web-2", "repair-pause"}
		n.wFake.Details["repair-web-1"] = docker.Detail{Running: true, Networks: map[string]string{n.dev.Network: "10.209.0.4"}}
		n.wFake.Details["repair-web-2"] = docker.Detail{Running: true, Networks: map[string]string{n.dev.Network: "10.209.0.5"}}
		n.wFake.Details["repair-pause"] = docker.Detail{Running: true, Networks: map[string]string{n.dev.Network: "10.209.0.6"}}
	})
	return n, req, v, m, state, target
}

func TestMoveAndPromoteRepairsOnlyReviewedMissingReplicas(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n, req, v, m, state, _ := movePromotionBeforeStartFailure(t)
	must(t, n.orch.fenceBackupMovesAtBoot(ctx))
	admin := *n.admin
	admin.User.ID = "repair-admin"
	now := time.Now()
	must(t, n.st.Users.Create(ctx, store.User{ID: admin.User.ID, Email: "repair@example.com", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}))
	if _, err := n.orch.PlanBackupMoveRepair(ctx, &Principal{}, req.EnvID, m.ID); !errors.Is(err, errs.ErrRefused) {
		t.Fatalf("non-admin repair review = %v", err)
	}
	review, err := n.orch.PlanBackupMoveRepair(ctx, &admin, req.EnvID, m.ID)
	must(t, err)
	if review.JobID != state.JobID || review.Target != "backup-move-target" || review.ReleaseNumber != 90 ||
		len(review.Slots) != 1 || review.Slots[0].Tile != "web" || !slices.Equal(review.Slots[0].Ordinals, []int{1, 2}) {
		t.Fatalf("unexpected review: %+v", review)
	}
	input := BackupMoveRecovery{MoveID: m.ID, JobID: state.JobID, Step: state.Step, Action: BackupMoveRepair, Review: review.Review, Confirmed: true}
	if _, err := n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, input); !pmConflict(err) {
		t.Fatalf("a different admin reused the approval: %v", err)
	}
	tr := state.Promote.Repair.Tiles[0]
	unfamiliar := docker.Container{ID: "unfamiliar", State: "running", Image: tr.Image,
		Labels: map[string]string{tile.LabelTile: tr.ID, tile.LabelRole: "replica"}}
	n.wFake.Locked(func() { n.wFake.Containers = append(n.wFake.Containers, unfamiliar) })
	if _, err := n.orch.RecoverBackupEnvMove(ctx, &admin, req.EnvID, input); !pmConflict(err) {
		t.Fatalf("repair over an unfamiliar replica = %v", err)
	}
	staleStatus, err := n.orch.BackupEnvMoveStatus(ctx, req.EnvID, m.ID)
	must(t, err)
	if staleStatus.RecoveryAction != "" || staleStatus.RecoveryReason == "" {
		t.Fatalf("status advertised repair over an unfamiliar replica: %+v", staleStatus)
	}
	n.wFake.Locked(func() {
		n.wFake.Containers = slices.DeleteFunc(n.wFake.Containers, func(c docker.Container) bool { return c.ID == unfamiliar.ID })
	})
	repair, err := n.orch.RecoverBackupEnvMove(ctx, &admin, req.EnvID, input)
	must(t, err)
	if repair.ReleaseID == nil || *repair.ReleaseID != req.ReleaseID || repair.ActorID != admin.User.ID {
		t.Fatalf("repair job lost its author or release: %+v", repair)
	}
	if result := n.wait(t, repair); result.State != job.Done {
		t.Fatalf("repair failed: %+v", result)
	}
	m, after := waitBackupMove(t, n, m.ID, func(m EnvMove, _ backupMoveOperation) bool { return m.FinishedAt != nil })
	if m.Phase != move.Done || after.Promote.Applied == nil || len(after.Promote.Applied.Replicas) != 2 || !after.PreserveSource {
		t.Fatalf("repair did not verify two replicas and retain source: %+v %+v", m, after.Promote)
	}
	assertMoveRepairRoute(t, n, tr)
	for _, node := range []string{n.ctl.ID, "w1"} {
		_, err := n.orch.docker.InspectVolume(docker.WithNode(ctx, node), v.Name)
		must(t, err)
	}
	must(t, n.orch.verifyMoveBackup(ctx, m.ID, v.ID, after.Backups[v.ID], after.Plan.Destination))
	must(t, n.orch.guardBackupMove(ctx, req.EnvID))
}

func assertMoveRepairRoute(t *testing.T, n *pmFix, tr promotionRepairTile) {
	t.Helper()
	ctx := docker.WithNode(t.Context(), "w1")
	pauses, err := n.orch.docker.List(ctx, map[string]string{tile.LabelTile: tr.ID, tile.LabelRole: "pause"})
	must(t, err)
	if len(pauses) != 1 || pauses[0].State != "running" || pauses[0].Nets[n.dev.Network] != "10.209.0.6" {
		t.Fatalf("expected one running pause container on the target network: %+v", pauses)
	}
	var dnsAlias bool
	n.wFake.Locked(func() {
		dnsAlias = slices.ContainsFunc(n.wFake.Specs, func(s docker.ContainerSpec) bool {
			return s.Labels[tile.LabelTile] == tr.ID && s.Labels[tile.LabelRole] == "pause" &&
				slices.ContainsFunc(s.Networks, func(net docker.NetAttach) bool {
					return net.Name == n.dev.Network && slices.Equal(net.Aliases, []string{tr.Slug})
				})
		})
	})
	if !dnsAlias {
		t.Fatalf("the pause container did not claim the %s DNS alias", tr.Slug)
	}
	lock := n.orch.vipLock(ctx)
	lock.Lock()
	defer lock.Unlock()
	scripts := *n.wRS
	if len(scripts) == 0 {
		t.Fatal("no worker routing rules were applied")
	}
	for _, rule := range []string{"-d 10.209.0.6/32", "--to-destination 10.209.0.4", "--to-destination 10.209.0.5"} {
		if !strings.Contains(scripts[len(scripts)-1], rule) {
			t.Errorf("worker VIP rules did not include %q", rule)
		}
	}
}

func TestMoveAndPromoteRepairNeverDeletesAStartedReplicaAfterLaterFailure(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n, req, v, m, state, target := movePromotionBeforeStartFailure(t)
	target.failSecond.Store(true)
	review, err := n.orch.PlanBackupMoveRepair(ctx, n.admin, req.EnvID, m.ID)
	must(t, err)
	repair, err := n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, BackupMoveRecovery{
		MoveID: m.ID, JobID: state.JobID, Step: state.Step, Action: BackupMoveRepair, Review: review.Review, Confirmed: true,
	})
	must(t, err)
	if result := n.wait(t, repair); result.State != job.Failed || !strings.Contains(result.Error, "second replica start") {
		t.Fatalf("unexpected repair outcome: %+v", result)
	}
	status, err := n.orch.BackupEnvMoveStatus(ctx, req.EnvID, m.ID)
	must(t, err)
	if status.RecoveryAction != "" || status.RecoveryReason == "" || !status.NeedsAttention {
		t.Fatalf("an uncertain repair became executable again: %+v", status)
	}
	rows, err := n.orch.docker.List(docker.WithNode(ctx, "w1"),
		map[string]string{tile.LabelTile: state.Promote.Repair.Tiles[0].ID, tile.LabelRole: "replica"})
	must(t, err)
	_, after, err := loadBackupMove(ctx, n.st.Moves, m.ID)
	must(t, err)
	created := after.Promote.Repair.Tiles[0].Created
	if len(created) != 2 || !slices.ContainsFunc(rows, func(c docker.Container) bool {
		return c.ID == created[0] && c.State == "running"
	}) || !slices.ContainsFunc(rows, func(c docker.Container) bool {
		return c.ID == created[1] && c.State == "exited"
	}) || !sawCall(n.wFake, "Stop("+created[1]+")") || sawCall(n.ctlFake, "RemoveVolume("+v.Name+")") {
		t.Fatalf("repair did not retain both worker replica IDs and isolate the uncertain replica: %+v, journal %v", rows, created)
	}
	for _, call := range n.wFake.Calls() {
		if strings.HasPrefix(call.Method, "Remove") || call.Method == "StopRemove" {
			t.Fatalf("repair removed a worker object after the lost reply: %+v", call)
		}
	}
	if err := n.orch.guardBackupMove(ctx, req.EnvID); !errors.Is(err, jobs.ErrPaused) {
		t.Fatalf("uncertain replica start released pause: %v", err)
	}
}

func TestMoveAndPromoteRepairRejectsChangedResolvedSecret(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n, req, _, m, state, _ := movePromotionBeforeStartFailure(t)
	review, err := n.orch.PlanBackupMoveRepair(ctx, n.admin, req.EnvID, m.ID)
	must(t, err)
	secret, err := n.st.Params.Get(ctx, "repair-secret")
	must(t, err)
	secret.Value = "rotated-value"
	// Preserve the row timestamp so the test exercises the resolver
	// fingerprint in addition to normal dispatch facts.
	must(t, n.st.Params.Update(ctx, secret))
	input := BackupMoveRecovery{MoveID: m.ID, JobID: state.JobID, Step: state.Step, Action: BackupMoveRepair, Review: review.Review, Confirmed: true}
	if _, err := n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, input); !pmConflict(err) {
		t.Fatalf("recovery accepted a changed secret: %v", err)
	}
	status, err := n.orch.BackupEnvMoveStatus(ctx, req.EnvID, m.ID)
	must(t, err)
	if status.RecoveryAction != "" || !status.NeedsAttention {
		t.Fatalf("changed secret left a repair action: %+v", status)
	}
}

func TestMoveAndPromoteKeepsFullyRecordedRepairAfterVerificationFailure(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n, req, _, m, state, target := movePromotionBeforeStartFailure(t)
	review, err := n.orch.PlanBackupMoveRepair(ctx, n.admin, req.EnvID, m.ID)
	must(t, err)
	target.failAfterReplicas.Store(true)
	repair, err := n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, BackupMoveRecovery{
		MoveID: m.ID, JobID: state.JobID, Step: state.Step, Action: BackupMoveRepair, Review: review.Review, Confirmed: true,
	})
	must(t, err)
	if result := n.wait(t, repair); result.State != job.Failed ||
		!strings.Contains(result.Error, "target storage check temporarily unavailable") {
		t.Fatalf("unexpected recovery outcome: %+v", result)
	}
	_, after, err := loadBackupMove(ctx, n.st.Moves, m.ID)
	must(t, err)
	if after.Promote.Candidate != nil || !after.Promote.Repair.repaired() {
		t.Fatalf("fixture did not fail between repair and candidate: %+v", after.Promote)
	}
	target.failAfterReplicas.Store(false)
	status, err := n.orch.BackupEnvMoveStatus(ctx, req.EnvID, m.ID)
	must(t, err)
	if status.RecoveryAction != BackupMoveKeepTarget {
		t.Fatalf("completed replica records did not expose verification-only recovery: %+v", status)
	}
	countStarts := func() int {
		starts := 0
		for _, call := range n.wFake.Calls() {
			if call.Method == "Create" || call.Method == "Start" {
				starts++
			}
		}
		return starts
	}
	starts := countStarts()
	retry, err := n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, BackupMoveRecovery{
		MoveID: m.ID, JobID: repair.ID, Step: state.Step, Action: BackupMoveKeepTarget, Confirmed: true,
	})
	must(t, err)
	if result := n.wait(t, retry); result.State != job.Done {
		t.Fatalf("could not verify completed repair: %+v", result)
	}
	_, settled := waitBackupMove(t, n, m.ID, func(m EnvMove, _ backupMoveOperation) bool { return m.FinishedAt != nil })
	if !settled.PreserveSource || len(settled.Promote.Applied.Replicas) != 2 {
		t.Fatalf("completed repair did not preserve source: %+v", settled)
	}
	if got := countStarts(); got != starts {
		t.Fatalf("verification replayed replica starts: %d before and %d after", starts, got)
	}
}

func TestMoveAndPromoteRepairRejectsPreparedInputsAfterTemporarySecretChange(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	var beforeResolve, afterResolve atomic.Pointer[func(context.Context) error]
	n, req, _, m, state, _ := movePromotionBeforeStartFailure(t, withSetup(func(o *Orchestrator) {
		preflight, importImage := o.deploy.Preflight, o.deploy.Import
		o.deploy.Preflight = func(ctx context.Context, env store.Environment, log io.Writer) error {
			if change := beforeResolve.Load(); change != nil {
				if err := (*change)(ctx); err != nil {
					return err
				}
			}
			return preflight(ctx, env, log)
		}
		o.deploy.Import = func(ctx context.Context, orgID, ref string, cred store.Credential, log io.Writer) (string, bool, error) {
			if revert := afterResolve.Load(); revert != nil {
				if err := (*revert)(ctx); err != nil {
					return "", false, err
				}
			}
			return importImage(ctx, orgID, ref, cred, log)
		}
	}))
	review, err := n.orch.PlanBackupMoveRepair(ctx, n.admin, req.EnvID, m.ID)
	must(t, err)
	original, err := n.st.Params.Get(ctx, "repair-secret")
	must(t, err)
	transient := original
	transient.Value = "fixture-transient-secret"
	change := func(ctx context.Context) error { return n.st.Params.Update(ctx, transient) }
	revert := func(ctx context.Context) error { return n.st.Params.Update(ctx, original) }
	beforeResolve.Store(&change)
	afterResolve.Store(&revert)
	repair, err := n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, BackupMoveRecovery{
		MoveID: m.ID, JobID: state.JobID, Step: state.Step, Action: BackupMoveRepair, Review: review.Review, Confirmed: true,
	})
	must(t, err)
	result := n.wait(t, repair)
	if result.State != job.Failed || !strings.Contains(result.Error, "prepared replica inputs differ") {
		t.Fatalf("prepared inputs were not checked against the review: %+v", result)
	}
	log, err := os.ReadFile(result.LogPath)
	must(t, err)
	if strings.Contains(string(log), transient.Value) || strings.Contains(string(log), original.Value) {
		t.Fatal("repair exposed a resolved secret in its log")
	}
	for _, c := range n.wFake.Calls() {
		if c.Method == "Start" || c.Method == "Run" {
			t.Fatalf("a replica started with mismatched prepared inputs: %+v", c)
		}
	}
	_, after, err := loadBackupMove(ctx, n.st.Moves, m.ID)
	must(t, err)
	if after.Promote.Repair.Tiles[0].Attempted || len(after.Promote.Repair.Tiles[0].Created) != 0 {
		t.Fatal("mismatched prepared inputs crossed the start fence")
	}
}
