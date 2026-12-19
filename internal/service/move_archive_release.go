package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// MoveArchiveReleasePlan identifies the exact recovery archives covered by a review.
type MoveArchiveReleasePlan struct {
	MoveID   string               `json:"move_id"`
	Archives []MoveArchiveRelease `json:"archives"`
	Review   string               `json:"review"`
}

type MoveArchiveRelease struct {
	RunID       string `json:"run_id"`
	Volume      string `json:"volume"`
	Destination string `json:"destination"`
}

type ConfirmMoveArchiveRelease struct {
	MoveID    string `json:"move_id"`
	Review    string `json:"review"`
	Confirmed bool   `json:"confirmed"`
}

// MoveArchiveStatus reports a move's archive protection without exposing storage keys.
type MoveArchiveStatus struct {
	MoveID     string     `json:"move_id"`
	StartedAt  time.Time  `json:"started_at"`
	ReleasedAt *time.Time `json:"released_at,omitempty"`
	CanReview  bool       `json:"can_review"`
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

func moveArchiveStatus(m EnvMove, state backupMoveOperation) *MoveArchiveStatus {
	if len(state.Plan.Volumes) == 0 {
		return nil
	}
	return &MoveArchiveStatus{MoveID: m.ID, StartedAt: m.StartedAt, ReleasedAt: state.ArchivesReleasedAt,
		CanReview: state.ArchivesReleasedAt == nil && archiveCleanupVerified(m, state)}
}

func moveBackupArchiveHistory(rows []EnvMove) []MoveArchiveStatus {
	var out []MoveArchiveStatus
	for _, m := range rows {
		if m.FinishedAt == nil || m.Format != store.EnvMoveBackup {
			continue
		}
		state, err := decodeBackupMove(m)
		if err != nil {
			continue // unreadable proof cannot be offered for release
		}
		if st := moveArchiveStatus(m, state); st != nil {
			out = append(out, *st)
		}
	}
	slices.SortFunc(out, func(a, b MoveArchiveStatus) int { return b.StartedAt.Compare(a.StartedAt) })
	return out
}

type reviewedMoveArchives struct {
	Plan  MoveArchiveReleasePlan
	Move  EnvMove
	State backupMoveOperation
	Runs  []store.BackupRun
}

func (o *Orchestrator) archiveReleaseReview(ctx context.Context, tables store.Tables, by *Principal, envID, moveID string) (reviewedMoveArchives, error) {
	m, state, err := loadBackupMove(ctx, tables.Moves, moveID)
	if err != nil {
		return reviewedMoveArchives{}, err
	}
	if m.EnvID != envID {
		return reviewedMoveArchives{}, errs.ErrNotFound
	}
	if state.ArchivesReleasedAt != nil {
		return reviewedMoveArchives{}, errs.Conflictf("This move's reviewed archives have already been released.")
	}
	if !archiveCleanupVerified(m, state) {
		return reviewedMoveArchives{}, errs.Conflictf("The archives stay protected until the move and source cleanup have been verified.")
	}
	pauses, err := tables.JobPauses.List(ctx)
	if err != nil {
		return reviewedMoveArchives{}, err
	}
	if slices.ContainsFunc(pauses, func(p store.JobPause) bool { return p.OperationID == m.ID }) {
		return reviewedMoveArchives{}, errs.Conflictf("The move still owns a recovery pause.")
	}
	dest, err := tables.BackupDests.Get(ctx, state.Plan.Destination)
	if err != nil {
		return reviewedMoveArchives{}, err
	}
	mac := hmac.New(sha256.New, []byte(o.cfg.SecretsKey))
	enc := json.NewEncoder(mac)
	if err := enc.Encode([]any{"move-archive-release-1", envID, moveID, by.User.ID, by.KeyID, m.FinishedAt,
		state.JobID, state.TargetVerified, state.Cleanup, o.backupDestinationFingerprint(dest)}); err != nil {
		return reviewedMoveArchives{}, err
	}
	plan := MoveArchiveReleasePlan{MoveID: m.ID}
	var runs []store.BackupRun
	volumes := make(map[string]string, len(state.Plan.Volumes))
	for _, v := range state.Plan.Volumes {
		volumes[v.ID] = v.Slug
	}
	if len(volumes) != len(state.Plan.Volumes) {
		return reviewedMoveArchives{}, errs.Conflictf("The original volume inventory is inconsistent.")
	}
	for _, id := range slices.Sorted(maps.Keys(volumes)) {
		run, err := tables.BackupRuns.Get(ctx, state.Backups[id])
		if errors.Is(err, errs.ErrNotFound) || err == nil && !validReleaseRun(m, state, id, run) {
			return reviewedMoveArchives{}, errs.Conflictf("A recorded move archive could not be verified from its backup record.")
		}
		if err != nil {
			return reviewedMoveArchives{}, err
		}
		if err := enc.Encode([]any{id, run.ID, run.DestID, run.ObjectKey, run.SizeBytes, run.FinishedAt}); err != nil {
			return reviewedMoveArchives{}, err
		}
		runs = append(runs, run)
		plan.Archives = append(plan.Archives, MoveArchiveRelease{RunID: run.ID, Volume: volumes[id], Destination: dest.Name})
	}
	plan.Review = hex.EncodeToString(mac.Sum(nil))
	return reviewedMoveArchives{Plan: plan, Move: m, State: state, Runs: runs}, nil
}

func validReleaseRun(m EnvMove, state backupMoveOperation, volumeID string, run store.BackupRun) bool {
	return backup.MovePinned(run) && run.Trigger == backup.MoveTrigger(m.ID) &&
		run.VolumeID != nil && *run.VolumeID == volumeID && run.DestID == state.Plan.Destination &&
		run.Status == backup.Done && run.FinishedAt != nil && !run.FinishedAt.After(*m.FinishedAt) && run.SizeBytes > 0 &&
		strings.HasPrefix(run.ObjectKey, backup.MovePrefix(state.Plan.OrgID, volumeID, m.ID)+"/") &&
		strings.HasSuffix(run.ObjectKey, ".tar.gz.age")
}

// PlanMoveArchiveRelease reviews every exact archive used by a completed move.
func (o *Orchestrator) PlanMoveArchiveRelease(ctx context.Context, by *Principal, envID, moveID string) (MoveArchiveReleasePlan, error) {
	if by == nil || by.User.ID == "" {
		return MoveArchiveReleasePlan{}, errs.ErrRefused
	}
	reviewed, err := o.archiveReleaseReview(ctx, o.store.Tables, by, envID, moveID)
	return reviewed.Plan, err
}

// ReleaseMoveArchives removes protection from the reviewed archives by recording
// retention metadata. It does not delete backup records or storage objects.
func (o *Orchestrator) ReleaseMoveArchives(ctx context.Context, by *Principal, envID string, in ConfirmMoveArchiveRelease) error {
	if by == nil || by.User.ID == "" {
		return errs.ErrRefused
	}
	if !in.Confirmed || in.Review == "" {
		return errs.Invalidf("review", "Review the exact archives and confirm their release.")
	}
	return o.store.Tx(ctx, func(tx store.Tx) error {
		reviewed, err := o.archiveReleaseReview(ctx, tx.Tables, by, envID, in.MoveID)
		if err != nil {
			return err
		}
		if !hmac.Equal([]byte(reviewed.Plan.Review), []byte(in.Review)) {
			return errs.Conflictf("The archive review changed. Review it again.")
		}
		now := time.Now().UTC()
		backups := backup.New(tx.BackupDests, tx.BackupSchedules, tx.BackupRuns)
		ids := make([]string, 0, len(reviewed.Runs))
		for _, run := range reviewed.Runs {
			if err := backups.ReleaseMoveArchive(ctx, run, now); err != nil {
				return err
			}
			ids = append(ids, run.ID)
		}
		reviewed.State.ArchivesReleasedAt = &now
		if err := setBackupMoveState(&reviewed.Move, reviewed.State); err != nil {
			return err
		}
		if err := tx.Moves.Update(ctx, reviewed.Move); err != nil {
			return err
		}
		return audit(tx).Append(ctx, securitylog.Event{Action: securitylog.MoveArchivesRelease,
			ActorID: by.User.ID, KeyID: by.KeyID, TargetKind: "env", TargetID: envID,
			Detail: "move " + reviewed.Move.ID + " archives " + strings.Join(ids, ", ")})
	})
}
