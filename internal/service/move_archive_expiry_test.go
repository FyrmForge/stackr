package service

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func TestMoveArchiveExpirySchedulesAndDeletesExactVerifiedArchives(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n, req := backupMoveFixture(t, false)
	var vols []store.Volume
	for _, name := range []string{"documents", "uploads"} {
		v, _, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: req.EnvID}, name, nil)
		must(t, err)
		vols = append(vols, v)
	}
	backupMoveTestStorage(t, n, vols...)
	plan, err := n.orch.PlanBackupEnvMove(ctx, n.admin, req)
	must(t, err)
	j, err := n.orch.StartBackupEnvMove(ctx, n.admin, plan.BackupEnvMoveReview)
	must(t, err)
	m, state := waitBackupMove(t, n, j.OperationID, func(m EnvMove, state backupMoveOperation) bool {
		return m.FinishedAt != nil || state.State == moveNeedsAttention
	})
	if m.Phase != move.Done {
		t.Fatalf("fixture move = %+v", m)
	}
	deadline := m.FinishedAt.Add(7 * 24 * time.Hour)
	for _, v := range vols {
		id := state.Backups[v.ID]
		run, err := n.st.BackupRuns.Get(ctx, id)
		must(t, err)
		if run.MoveDeleteAfter == nil || !run.MoveDeleteAfter.Equal(deadline) || !backup.MovePinned(run) {
			t.Fatalf("scheduled archive = %+v", run)
		}
		dest, err := n.st.BackupDests.Get(ctx, run.DestID)
		must(t, err)
		archivePath := filepath.Join(dest.Endpoint, run.ObjectKey)
		must(t, n.orch.expireMoveArchive(ctx, id, deadline.Add(-time.Nanosecond)))
		must(t, n.orch.verifyMoveBackup(ctx, m.ID, v.ID, id, plan.DestinationID))
		must(t, n.orch.expireMoveArchive(ctx, id, deadline))
		must(t, n.orch.expireMoveArchive(ctx, id, deadline))
		if _, err := os.Stat(archivePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("exact archive object remains present: %v", err)
		}
		runs, err := n.orch.BackupRuns(ctx, v.ID)
		must(t, err)
		for _, listed := range runs {
			if listed.ID == id {
				t.Fatal("expired archive remains in ordinary backup history")
			}
		}
		run, err = n.st.BackupRuns.Get(ctx, id)
		must(t, err)
		if run.MoveDeletedAt == nil || run.ObjectKey != "" || run.Status == backup.Done {
			t.Fatalf("expired archive is still restorable: %+v", run)
		}
	}
	status, err := n.orch.BackupEnvMoveStatus(ctx, m.EnvID, m.ID)
	must(t, err)
	if status.Archive == nil || status.Archive.DeletedAt == nil || !status.Archive.DeletedAt.Equal(deadline) {
		t.Fatalf("archive status = %+v", status.Archive)
	}
}

func TestMoveArchiveExpiryRespectsPauseAndExplicitEnvironmentDeletion(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n, req := backupMoveFixture(t, false)
	v, _, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: req.EnvID}, "uploads", nil)
	must(t, err)
	backupMoveTestStorage(t, n, v)
	plan, err := n.orch.PlanBackupEnvMove(ctx, n.admin, req)
	must(t, err)
	j, err := n.orch.StartBackupEnvMove(ctx, n.admin, plan.BackupEnvMoveReview)
	must(t, err)
	m, s := waitBackupMove(t, n, j.OperationID, func(m EnvMove, state backupMoveOperation) bool {
		return m.FinishedAt != nil || state.State == moveNeedsAttention
	})
	if m.Phase != move.Done {
		t.Fatalf("fixture move = %+v", m)
	}
	run, err := n.st.BackupRuns.Get(ctx, s.Backups[v.ID])
	must(t, err)
	if run.MoveDeleteAfter == nil {
		t.Fatal("verified archive did not acquire a deadline")
	}
	claims := job.ClaimSet(job.Environment(s.Plan.OrgID, s.Plan.StackID, m.EnvID))
	pause := store.JobPause{Resource: claims[0], OperationID: "later-recovery", Phase: "inspection"}
	must(t, n.st.JobPauses.Acquire(ctx, []store.JobPause{pause}))
	if err := n.orch.DeleteEnv(ctx, req.EnvID); !errors.Is(err, jobs.ErrPaused) {
		t.Fatalf("environment deletion through pause = %v", err)
	}
	// Exercise the real scheduled enqueue while a later recovery owns the
	// environment. Restore the original deadline before leaving the pause.
	deadline := run.MoveDeleteAfter
	past := time.Now().Add(-time.Hour).UTC()
	run.MoveDeleteAfter = &past
	must(t, n.st.BackupRuns.Update(ctx, run))
	must(t, n.orch.queueMoveArchiveExpiry(ctx, ""))
	queued, err := job.New(n.st.Jobs).List(ctx, job.Queued)
	must(t, err)
	var held bool
	for _, queuedJob := range queued {
		if queuedJob.Kind == string(kindMoveArchiveExpiry) {
			held = jobs.BlockedBy(queuedJob, []store.JobPause{pause}) != ""
		}
	}
	if !held {
		t.Fatal("scheduled archive expiry did not honor the durable pause")
	}
	run.MoveDeleteAfter = deadline
	must(t, n.st.BackupRuns.Update(ctx, run))
	released, err := n.st.JobPauses.Release(ctx, pause.Resource, pause.OperationID)
	must(t, err)
	if !released {
		t.Fatal("fixture pause not released")
	}
	must(t, n.orch.DeleteEnv(ctx, req.EnvID))
	for until := time.Now().Add(5 * time.Second); time.Now().Before(until); time.Sleep(10 * time.Millisecond) {
		expired, err := n.st.BackupRuns.Get(ctx, run.ID)
		must(t, err)
		if expired.MoveDeletedAt != nil && expired.ObjectKey == "" &&
			expired.MoveDeletedAt.Before(*deadline) {
			return
		}
	}
	t.Fatal("explicit deletion did not expire its verified temporary archive")
}

func TestMoveArchiveExpiryRejectsIncompleteCleanupProof(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name string
		edit func(*EnvMove, *backupMoveOperation)
		want bool
	}{
		{name: "verified", want: true},
		{name: "failed move", edit: func(m *EnvMove, _ *backupMoveOperation) { m.Phase, m.FinishedAt = move.Cleaning, nil }},
		{name: "retained source", edit: func(_ *EnvMove, s *backupMoveOperation) { s.PreserveSource = true }},
		{name: "unknown cleanup", edit: func(_ *EnvMove, s *backupMoveOperation) { s.Cleanup[0].Status = moveCleanupUnknown }},
		{name: "missing volume cleanup", edit: func(_ *EnvMove, s *backupMoveOperation) { s.Cleanup = s.Cleanup[1:] }},
		{name: "missing container cleanup", edit: func(_ *EnvMove, s *backupMoveOperation) { s.SourceContainers = []string{"source-id"} }},
		{name: "identified retained image", want: true, edit: func(_ *EnvMove, s *backupMoveOperation) {
			id := "sha256:1111111111111111111111111111111111111111111111111111111111111111"
			s.SourceImages = []string{id}
			s.Cleanup = append(s.Cleanup, backupMoveCleanupItem{ID: id,
				MoveCleanupStatus: MoveCleanupStatus{Kind: "image", Status: moveCleanupRetained}})
		}},
		{name: "unidentified retained image", edit: func(_ *EnvMove, s *backupMoveOperation) {
			s.Cleanup = append(s.Cleanup, backupMoveCleanupItem{ID: "some-image",
				MoveCleanupStatus: MoveCleanupStatus{Kind: "image", Status: moveCleanupRetained}})
		}},
		{name: "promotion not verified", edit: func(_ *EnvMove, s *backupMoveOperation) { s.Promote = &backupMovePromotion{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := EnvMove{Phase: move.Done, FinishedAt: &now}
			s := backupMoveOperation{
				Plan: plannedBackupMove{Volumes: []store.Volume{{ID: "v"}}},
				Step: backupMoveClean, State: moveStepSucceeded, SourceTouched: true, TargetMayWrite: true, TargetVerified: "j",
				Backups: map[string]string{"v": "archive"}, Restored: map[string]bool{"v": true},
				RestoreStorage: map[string]string{"v": "restored"}, TargetStorage: map[string]string{"v": "target"},
				Cleanup: []backupMoveCleanupItem{{ID: "v", MoveCleanupStatus: MoveCleanupStatus{Kind: "volume", Status: moveCleanupRemoved}}},
			}
			if tc.edit != nil {
				tc.edit(&m, &s)
			}
			if got := archiveCleanupVerified(m, s); got != tc.want {
				t.Fatalf("verified = %t, want %t", got, tc.want)
			}
		})
	}
}
