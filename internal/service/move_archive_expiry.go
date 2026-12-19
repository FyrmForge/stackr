package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

const moveArchiveLifetime = 7 * 24 * time.Hour

// MoveArchiveStatus reports the verified temporary archives for one move.
type MoveArchiveStatus struct {
	MoveID      string     `json:"move_id"`
	StartedAt   time.Time  `json:"started_at"`
	ReleasedAt  *time.Time `json:"released_at,omitempty"`
	DeleteAfter *time.Time `json:"delete_after,omitempty"`
	DeletedAt   *time.Time `json:"deleted_at,omitempty"`
}

func archiveCleanupVerified(m EnvMove, s backupMoveOperation) bool {
	if m.FinishedAt == nil || m.Phase != move.Done || s.Step != backupMoveClean ||
		s.State != moveStepSucceeded || !s.SourceTouched || !s.TargetMayWrite ||
		s.TargetVerified == "" || s.PreserveSource || (s.Promote != nil && s.Promote.Applied == nil) ||
		len(s.Plan.Volumes) == 0 || len(s.Plan.Volumes) != len(s.Backups) {
		return false
	}
	removed := make(map[[2]string]bool, len(s.Cleanup))
	for _, item := range s.Cleanup {
		if item.Kind == "image" && item.Status == moveCleanupRetained &&
			digestOnly.MatchString(item.ID) && slices.Contains(s.SourceImages, item.ID) {
			continue // an identified shared or rebuildable image is not source data
		}
		if item.Status != moveCleanupRemoved {
			return false
		}
		removed[[2]string{item.Kind, item.ID}] = true
	}
	for _, id := range s.SourceContainers {
		if !removed[[2]string{"container", id}] {
			return false
		}
	}
	for _, v := range s.Plan.Volumes {
		if s.Backups[v.ID] == "" || !s.Restored[v.ID] || s.RestoreStorage[v.ID] == "" ||
			s.TargetStorage[v.ID] == "" || !removed[[2]string{"volume", v.ID}] {
			return false
		}
	}
	return true
}

// scheduleVerifiedMoveArchives runs inside the successful cleanup transaction.
// A missing proof protects the whole set; a storage error rolls back the write.
func (o *Orchestrator) scheduleVerifiedMoveArchives(ctx context.Context, tx store.Tx, m EnvMove, s backupMoveOperation) error {
	if !archiveCleanupVerified(m, s) || m.EnvID != s.Plan.EnvID ||
		s.Plan.OrgID == "" || s.Plan.StackID == "" || s.Plan.DestinationRevision == "" {
		return nil
	}
	d, err := tx.BackupDests.Get(ctx, s.Plan.Destination)
	if errors.Is(err, errs.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if o.backupDestinationFingerprint(d) != s.Plan.DestinationRevision {
		return nil
	}
	type scheduledArchive struct{ id, prefix string }
	archives := make([]scheduledArchive, 0, len(s.Plan.Volumes))
	seen := make(map[string]bool, len(s.Plan.Volumes))
	for _, v := range s.Plan.Volumes {
		run, err := tx.BackupRuns.Get(ctx, s.Backups[v.ID])
		if errors.Is(err, errs.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		prefix := backup.MovePrefix(s.Plan.OrgID, v.ID, m.ID)
		if seen[run.ID] || run.VolumeID == nil || *run.VolumeID != v.ID ||
			run.DestID != s.Plan.Destination || run.MoveDeleteAfter != nil ||
			!backup.IsExactMoveArchive(run, prefix) || run.FinishedAt.After(*m.FinishedAt) {
			return nil
		}
		seen[run.ID] = true
		archives = append(archives, scheduledArchive{run.ID, prefix})
	}
	for _, archive := range archives {
		if err := tx.BackupRuns.ScheduleMoveExpiry(ctx, archive.id, m.EnvID, s.Plan.OrgID+"/"+s.Plan.StackID,
			archive.prefix, backup.MoveArchiveLocation(d), m.FinishedAt.Add(moveArchiveLifetime)); err != nil {
			return err
		}
	}
	return nil
}

func (o *Orchestrator) moveArchiveStatus(ctx context.Context, m EnvMove, state backupMoveOperation) *MoveArchiveStatus {
	if len(state.Plan.Volumes) == 0 {
		return nil
	}
	status := &MoveArchiveStatus{MoveID: m.ID, StartedAt: m.StartedAt, ReleasedAt: state.ArchivesReleasedAt}
	if state.ArchiveExpiryDeletedAt != nil && state.ArchiveExpiryDeleteAfter != nil {
		status.DeleteAfter, status.DeletedAt = state.ArchiveExpiryDeleteAfter, state.ArchiveExpiryDeletedAt
		return status
	}
	if !archiveCleanupVerified(m, state) {
		return status
	}
	var deadline, deleted *time.Time
	allDeleted := true
	for _, id := range state.Backups {
		row, err := o.store.BackupRuns.Get(ctx, id)
		if err != nil || row.MoveExpiryEnv != m.EnvID || row.Trigger != backup.MoveTrigger(m.ID) || row.MoveDeleteAfter == nil {
			return status
		}
		if deadline == nil || row.MoveDeleteAfter.After(*deadline) {
			deadline = row.MoveDeleteAfter
		}
		if row.MoveDeletedAt == nil {
			allDeleted = false
		} else if deleted == nil || row.MoveDeletedAt.After(*deleted) {
			deleted = row.MoveDeletedAt
		}
	}
	status.DeleteAfter = deadline
	if allDeleted {
		status.DeletedAt = deleted
	}
	return status
}

func (o *Orchestrator) moveBackupArchiveHistory(ctx context.Context, rows []EnvMove) []MoveArchiveStatus {
	var out []MoveArchiveStatus
	for _, m := range rows {
		if m.FinishedAt == nil || m.Format != store.EnvMoveBackup {
			continue
		}
		state, err := decodeBackupMove(m)
		if err != nil {
			continue
		}
		if st := o.moveArchiveStatus(ctx, m, state); st != nil {
			out = append(out, *st)
		}
	}
	slices.SortFunc(out, func(a, b MoveArchiveStatus) int { return b.StartedAt.Compare(a.StartedAt) })
	return out
}

var errMoveArchiveAlreadyQueued = errs.Conflictf("Temporary move archive cleanup is already queued")

func moveArchiveResource(run store.BackupRun) (job.Resource, error) {
	org, stack, ok := strings.Cut(run.MoveExpiryScope, "/")
	if !ok || org == "" || stack == "" || strings.Contains(stack, "/") || run.MoveExpiryEnv == "" {
		return job.Resource{}, errs.Conflictf("The recorded move archive scope could not be verified")
	}
	return job.Environment(org, stack, run.MoveExpiryEnv), nil
}

func moveArchiveDue(row store.BackupRun, now time.Time) bool {
	return row.MoveDeleteAfter != nil && row.MoveDeletedAt == nil &&
		row.MoveExpiryEnv != "" && !now.Before(*row.MoveDeleteAfter)
}

// queueMoveArchiveExpiry is called by the dedicated schedule and after an
// explicit environment deletion. The normal job runner applies pause and
// overlap rules using the original, durable environment ancestry.
func (o *Orchestrator) queueMoveArchiveExpiry(ctx context.Context, onlyEnv string) error {
	rows, err := o.store.BackupRuns.ListPendingMoveExpiry(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for _, row := range rows {
		if onlyEnv != "" && row.MoveExpiryEnv != onlyEnv {
			continue
		}
		if !moveArchiveDue(row, time.Now().UTC()) {
			continue
		}
		key := "move-archive:" + row.ID
		if _, err := o.enqueueExclusive(ctx, kindMoveArchiveExpiry, moveArchiveExpiryJob{RunID: row.ID},
			[]string{key}, errMoveArchiveAlreadyQueued, key); err != nil && !errors.Is(err, errMoveArchiveAlreadyQueued) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// expediteMoveArchiveExpiry is called only after an explicit environment
// deletion succeeded. The ordinary deadline still applies if this write fails.
func (o *Orchestrator) expediteMoveArchiveExpiry(ctx context.Context, envID string) error {
	if err := o.store.BackupRuns.ExpediteMoveExpiry(ctx, envID, time.Now().UTC()); err != nil {
		return err
	}
	return o.queueMoveArchiveExpiry(ctx, envID)
}

type moveArchiveExpiryJob struct{ RunID string }

func (o *Orchestrator) runMoveArchiveExpiry(ctx context.Context, _ *jobs.Run, p moveArchiveExpiryJob) error {
	row, err := o.store.BackupRuns.Get(ctx, p.RunID)
	if errors.Is(err, errs.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if !moveArchiveDue(row, now) {
		return nil
	}
	return o.expireMoveArchive(ctx, row.ID, now)
}

// expireMoveArchive records the tombstone and the move's aggregate status
// together. An already absent object is a safe retry after a DB error.
func (o *Orchestrator) expireMoveArchive(ctx context.Context, runID string, now time.Time) error {
	removed, err := o.backup.RemoveMoveArchiveObject(ctx, runID, now)
	if err != nil || !removed {
		return err
	}
	return o.store.Tx(ctx, func(tx store.Tx) error {
		run, err := tx.BackupRuns.Get(ctx, runID)
		if err != nil {
			return err
		}
		if run.MoveDeletedAt != nil {
			return nil
		}
		if err := tx.BackupRuns.SetMoveArchiveDeleted(ctx, runID, now); err != nil {
			return err
		}
		moveID, _ := strings.CutPrefix(run.Trigger, "move:")
		m, state, err := loadBackupMove(ctx, tx.Moves, moveID)
		if errors.Is(err, errs.ErrNotFound) {
			return nil // the environment and its move history were deleted
		}
		if err != nil {
			return err
		}
		if m.EnvID != run.MoveExpiryEnv || !archiveCleanupVerified(m, state) {
			return nil
		}
		var deadline, completed *time.Time
		for _, id := range state.Backups {
			row, err := tx.BackupRuns.Get(ctx, id)
			if errors.Is(err, errs.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if row.MoveDeletedAt == nil || row.MoveDeleteAfter == nil || row.MoveExpiryEnv != m.EnvID || row.Trigger != run.Trigger {
				return nil
			}
			if deadline == nil || row.MoveDeleteAfter.After(*deadline) {
				deadline = row.MoveDeleteAfter
			}
			if completed == nil || row.MoveDeletedAt.After(*completed) {
				completed = row.MoveDeletedAt
			}
		}
		state.ArchiveExpiryDeleteAfter, state.ArchiveExpiryDeletedAt = deadline, completed
		if err := setBackupMoveState(&m, state); err != nil {
			return err
		}
		return tx.Moves.Update(ctx, m)
	})
}
