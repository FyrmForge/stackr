package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func TestMoveArchiveReleaseUsesExactVerifiedRuns(t *testing.T) {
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
	extra := store.BackupRun{ID: "old-failed-attempt", VolumeID: &vols[0].ID, DestID: plan.DestinationID,
		Kind: backup.KindVolume, Status: backup.Failed, Trigger: backup.MoveTrigger(m.ID), CreatedAt: time.Now()}
	must(t, n.st.BackupRuns.Create(ctx, extra))
	review, err := n.orch.PlanMoveArchiveRelease(ctx, n.admin, m.EnvID, m.ID)
	must(t, err)
	if len(review.Archives) != len(vols) || review.Review == "" {
		t.Fatalf("review = %+v", review)
	}
	reqRelease := ConfirmMoveArchiveRelease{MoveID: m.ID, Review: review.Review, Confirmed: true}
	other := *n.admin
	other.User.ID = "another-reviewer"
	if _, ok := errs.IsConflict(n.orch.ReleaseMoveArchives(ctx, &other, m.EnvID, reqRelease)); !ok {
		t.Fatal("review could be submitted by a different actor")
	}
	run, err := n.st.BackupRuns.Get(ctx, state.Backups[vols[0].ID])
	must(t, err)
	run.SizeBytes++
	must(t, n.st.BackupRuns.Update(ctx, run))
	if _, ok := errs.IsConflict(n.orch.ReleaseMoveArchives(ctx, n.admin, m.EnvID, reqRelease)); !ok {
		t.Fatal("release accepted changed archive metadata")
	}
	run.SizeBytes--
	must(t, n.st.BackupRuns.Update(ctx, run))

	// A lost response or double submit must record at most one decision.
	results := make(chan error, 2)
	var workers sync.WaitGroup
	for range 2 {
		workers.Go(func() {
			results <- n.orch.ReleaseMoveArchives(ctx, n.admin, m.EnvID, reqRelease)
		})
	}
	workers.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		} else if _, ok := errs.IsConflict(err); !ok {
			t.Fatalf("concurrent submission: %v", err)
		}
	}
	if successes != 1 {
		t.Fatalf("release successes = %d, want 1", successes)
	}
	for _, v := range vols {
		runID := state.Backups[v.ID]
		got, err := n.st.BackupRuns.Get(ctx, runID)
		must(t, err)
		if backup.MovePinned(got) || got.MoveReleasedAt == nil || got.Trigger != backup.MoveTrigger(m.ID) {
			t.Fatalf("releasing changed ownership or left protection intact for %s: %+v", runID, got)
		}
		must(t, n.orch.verifyMoveBackup(ctx, m.ID, v.ID, runID, plan.DestinationID))
	}
	got, err := n.st.BackupRuns.Get(ctx, extra.ID)
	must(t, err)
	if !backup.MovePinned(got) {
		t.Fatal("release removed protection from an unreviewed attempt")
	}
	events, err := n.orch.SecurityLog(ctx, SecurityFilter{Action: securitylog.MoveArchivesRelease, TargetID: m.EnvID})
	must(t, err)
	if len(events) != 1 || events[0].ActorID != n.admin.User.ID {
		t.Fatalf("audit = %+v", events)
	}

	newer := m
	newer.ID = "newer-move"
	newer.StartedAt = m.StartedAt.Add(time.Hour)
	must(t, n.st.Moves.Create(ctx, newer))
	status, err := n.orch.BackupEnvMoveStatus(ctx, m.EnvID, "")
	must(t, err)
	if status.Move.ID != newer.ID || len(status.ArchiveHistory) != 2 ||
		status.ArchiveHistory[1].MoveID != m.ID || status.ArchiveHistory[1].ReleasedAt == nil {
		t.Fatalf("history lost the older reviewed move: %+v", status.ArchiveHistory)
	}
}

func TestMoveArchiveReleaseRejectsIncompleteCleanupProof(t *testing.T) {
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

func TestMoveArchiveReleaseRequiresReview(t *testing.T) {
	n, req := backupMoveFixture(t, false)
	if _, ok := errs.IsInvalid(n.orch.ReleaseMoveArchives(context.Background(), n.admin, req.EnvID, ConfirmMoveArchiveRelease{
		MoveID: "unknown", Confirmed: true,
	})); !ok {
		t.Fatal("release did not require a review token")
	}
}
