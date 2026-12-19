package service

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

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

func movePromoteFixture(t *testing.T, extra string) (*pmFix, PromoteMoveReview, store.Volume, store.ReleaseTile) {
	t.Helper()
	ctx := t.Context()
	cfg := "version: 1\nstack: shop\nladder: [dev, edge]\nhead: main\nvolumes: {data: {}}\n" +
		"environments:\n  dev: {pin: backup-move-target, color: sky}\n  edge: {from: promote}\n" + extra
	n, req := backupMoveFixture(t, false, withSetup(func(o *Orchestrator) {
		o.promote.Config = func(_ context.Context, _ store.Stack, _ string, _ io.Writer) ([]byte, promote.Fetcher, error) {
			return []byte(cfg), nil, nil
		}
	}))
	v, _, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: req.EnvID}, "data", nil)
	must(t, err)
	backupMoveTestStorage(t, n, v)
	rel := store.Release{ID: "promote-with-move", StackID: n.dev.StackID, Number: 90, CreatedAt: time.Now()}
	must(t, n.st.Releases.Create(ctx, rel))
	configPin := store.ReleaseTile{ID: "reviewed-config", ReleaseID: rel.ID, Slug: release.ConfigSlug, Repo: "acme/shop", CommitSHA: strings.Repeat("a", 40)}
	must(t, n.st.ReleaseTiles.Create(ctx, configPin))
	return n, PromoteMoveReview{EnvID: req.EnvID, ReleaseID: rel.ID}, v, configPin
}

func TestMoveAndPromoteWaitsForTheApprovedReleaseBeforeCleanup(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n, req, v, _ := movePromoteFixture(t, movePromoteWeb)
	ref := seedMovePromoteImage(t, n, req.ReleaseID)
	n.wFake.Locked(func() {
		n.wFake.ListRuns = true
		n.wFake.RunIDs = []string{"move-pause", "move-web"}
		n.wFake.RunDetail = &docker.Detail{Running: true}
		n.wFake.Digests = map[string]string{ref: strings.SplitN(ref, "@", 2)[1]}
		n.wFake.Details["move-pause"] = docker.Detail{Running: true, Networks: map[string]string{n.dev.Network: "10.209.0.3"}}
		n.wFake.Details["move-web"] = docker.Detail{Running: true, Networks: map[string]string{n.dev.Network: "10.209.0.4"}}
	})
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
	if env.NodeID != "w1" || env.ReleaseID == nil || *env.ReleaseID != req.ReleaseID || env.Color != "sky" {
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
	if m.FinishedAt != nil || state.Step != backupMovePromote || state.Promote.Applied != nil || len(state.Jobs) != 5 {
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
}

func TestMoveAndPromoteRequiresMatchingReleasePins(t *testing.T) {
	t.Parallel()
	n, req, _, _ := movePromoteFixture(t, movePromoteWeb)
	if _, err := n.orch.PlanPromoteMove(t.Context(), n.admin, req); !pmConflict(err) {
		t.Fatalf("unbound tag was approved for a combined move: %v", err)
	}
}
