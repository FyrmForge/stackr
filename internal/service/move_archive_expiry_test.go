package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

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
	// A failed attempt has the same trigger as a successful retry. It stays
	// in history without masking the completed set or acquiring a deadline.
	failed := store.BackupRun{ID: uuid.NewString(), VolumeID: &vols[0].ID, Kind: backup.KindVolume, DestID: plan.DestinationID,
		Trigger: backup.MoveTrigger(m.ID), Status: backup.Failed, CreatedAt: m.StartedAt, FinishedAt: &m.StartedAt}
	must(t, n.st.BackupRuns.Create(ctx, failed))
	status, err := n.orch.BackupEnvMoveStatus(ctx, m.EnvID, m.ID)
	must(t, err)
	if archive := status.Archive; archive == nil || archive.State != "completed" || archive.Saved != 2 || archive.Failed != 1 ||
		archive.DeleteAfter == nil || !archive.DeleteAfter.Equal(deadline) {
		t.Fatalf("backup status after successful retry = %+v", archive)
	}
	purgedIDs := []string{failed.ID}
	for i, v := range vols {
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
		if i == 1 {
			// Storage may have lost the object or deleted it before a prior
			// expiry transaction wrote its tombstone.
			must(t, os.Remove(archivePath))
		}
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
		purgedIDs = append(purgedIDs, id)
	}
	failed, err = n.st.BackupRuns.Get(ctx, failed.ID)
	must(t, err)
	if failed.Status != backup.Failed || failed.MoveDeleteAfter != nil || failed.MoveDeletedAt != nil {
		t.Fatalf("failed attempt participated in expiry: %+v", failed)
	}
	assertDeleted := func(wantFailed int) {
		t.Helper()
		status, err := n.orch.BackupEnvMoveStatus(ctx, m.EnvID, m.ID)
		must(t, err)
		archive := status.Archive
		if archive == nil || archive.State != "deleted" || archive.Deleted != 2 || archive.Saved != 0 || archive.Failed != wantFailed ||
			archive.DeletedAt == nil || !archive.DeletedAt.Equal(deadline) {
			t.Fatalf("archive status = %+v", archive)
		}
	}
	assertDeleted(1)
	must(t, n.st.Tx(ctx, func(tx store.Tx) error {
		for _, id := range purgedIDs {
			// A destination purge discards the expired run rows before
			// deleting its destination, which has a keep-runs guard.
			if err := tx.BackupRuns.Delete(ctx, id); err != nil {
				return err
			}
		}
		return tx.BackupDests.Delete(ctx, plan.DestinationID)
	}))
	assertDeleted(0)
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
	must(t, n.orch.queueMoveArchiveExpiry(ctx))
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
	must(t, n.orch.expireMoveArchive(ctx, run.ID, deadline.Add(-time.Nanosecond)))
	heldRun, err := n.st.BackupRuns.Get(ctx, run.ID)
	must(t, err)
	if heldRun.MoveDeleteAfter == nil || !heldRun.MoveDeleteAfter.Equal(*deadline) || heldRun.MoveDeletedAt != nil || heldRun.ObjectKey != run.ObjectKey {
		t.Fatalf("environment deletion changed archive retention: %+v", heldRun)
	}
	must(t, n.orch.expireMoveArchive(ctx, run.ID, *deadline))
	expired, err := n.st.BackupRuns.Get(ctx, run.ID)
	must(t, err)
	if expired.MoveDeletedAt == nil || !expired.MoveDeletedAt.Equal(*deadline) || expired.ObjectKey != "" {
		t.Fatalf("archive did not expire at the original deadline: %+v", expired)
	}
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

func TestMoveArchiveHistoryUsesExactRunEvidence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n, req := backupMoveFixture(t, false)
	vol, _, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: req.EnvID}, "data", nil)
	must(t, err)
	other, _, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: req.EnvID}, "other", nil)
	must(t, err)
	env, err := n.st.Environments.Get(ctx, req.EnvID)
	must(t, err)
	stack, err := n.st.Stacks.Get(ctx, env.StackID)
	must(t, err)
	dests, err := n.st.BackupDests.ListByOrg(ctx, nil)
	must(t, err)
	dest := dests[0]
	now := time.Now().UTC()
	m := EnvMove{ID: uuid.NewString(), EnvID: req.EnvID, Format: store.EnvMoveBackup, StartedAt: now, Phase: move.Copying}
	state := backupMoveOperation{
		Step: backupMoveArchive, State: moveStepRunning,
		Plan: plannedBackupMove{EnvID: m.EnvID, OrgID: stack.OrgID, Destination: dest.ID, Volumes: []store.Volume{vol}},
	}
	writeMove := func() {
		t.Helper()
		must(t, setBackupMoveState(&m, state))
		must(t, n.st.Moves.Update(ctx, m))
	}
	must(t, n.st.Moves.Create(ctx, m))
	writeMove()
	archive := func(want string, saved int) {
		t.Helper()
		status, err := n.orch.BackupEnvMoveStatus(ctx, m.EnvID, m.ID)
		must(t, err)
		if want == "" {
			if status.Archive != nil {
				t.Fatalf("archive without a run: %+v", status.Archive)
			}
		} else if status.Archive == nil || status.Archive.State != want || status.Archive.Saved != saved || status.Archive.DeleteAfter != nil {
			t.Fatalf("archive = %+v, want %q and %d saved", status.Archive, want, saved)
		}
	}
	archive("", 0)
	m.Phase, m.FinishedAt, state.Cancelled = move.RolledBack, &now, true
	writeMove()
	cancelled, err := n.orch.BackupEnvMoveStatus(ctx, m.EnvID, "")
	must(t, err)
	if cancelled.Archive != nil || len(cancelled.ArchiveHistory) != 0 {
		t.Fatalf("cancelled move has archive history without an upload: %+v", cancelled)
	}
	m.Phase, m.FinishedAt, state.Cancelled = move.Copying, nil, false
	writeMove()

	run := store.BackupRun{ID: uuid.NewString(), VolumeID: &vol.ID, DestID: dest.ID, Trigger: backup.MoveTrigger(m.ID) + "-another",
		Kind: backup.KindVolume, Status: backup.Running, CreatedAt: now}
	must(t, n.st.BackupRuns.Create(ctx, run))
	archive("", 0)
	run.Trigger = backup.MoveTrigger(m.ID)
	must(t, n.st.BackupRuns.Update(ctx, run))
	archive("pending", 0)
	state.State = moveNeedsAttention
	writeMove()
	archive("unknown", 0)
	run.Status, run.FinishedAt = backup.Failed, &now
	must(t, n.st.BackupRuns.Update(ctx, run))
	archive("failed", 0)
	run.Status = backup.Done
	must(t, n.st.BackupRuns.Update(ctx, run))
	archive("unknown", 0) // status without a completed artifact
	run.SizeBytes = 50
	run.ObjectKey = backup.ObjectKey(backup.MovePrefix(stack.OrgID, vol.ID, m.ID), "backup-"+run.ID+".tar.gz.age", now)
	must(t, n.st.BackupRuns.Update(ctx, run))
	archive("completed", 1) // the coordinator never stored this run ID
	state.Plan.Volumes = append(state.Plan.Volumes, other)
	writeMove()
	archive("partial", 1)
	must(t, n.st.Volumes.Delete(ctx, vol.ID))
	archive("partial", 1) // the archive key still records the original volume

	st := *n.st
	st.BackupRuns = unreadableMoveArchiveRuns{st.BackupRuns}
	o := &Orchestrator{store: &st}
	got := o.moveArchiveStatus(ctx, m, state)
	if got == nil || got.State != "unknown" || got.Saved != 0 {
		t.Fatalf("archive read error = %+v", got)
	}

	m.Phase, m.FinishedAt = move.RolledBack, &now
	writeMove()
	m.ID, m.StartedAt, m.Phase = uuid.NewString(), now.Add(time.Second), move.Done
	state.Plan.Volumes = nil
	must(t, setBackupMoveState(&m, state))
	must(t, n.st.Moves.Create(ctx, m))
	status, err := n.orch.BackupEnvMoveStatus(ctx, m.EnvID, "")
	must(t, err)
	if status.Archive != nil || len(status.ArchiveHistory) != 1 || status.ArchiveHistory[0].State != "partial" {
		t.Fatalf("history should show only the previous move with recorded runs: %+v", status)
	}
	for _, step := range status.Steps {
		if step.Label == "Back up source volumes" || step.Label == "Restore on the destination" {
			t.Fatalf("volume-free move shows storage step: %+v", step)
		}
	}
}

type unreadableMoveArchiveRuns struct{ store.BackupRunStore }

func (unreadableMoveArchiveRuns) ListByTriggers(context.Context, []string) ([]store.BackupRun, error) {
	return nil, errors.New("backup run read failed")
}
