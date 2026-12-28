package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

const (
	backupMoveStop    = "stop-source"
	backupMoveArchive = "back-up"
	backupMoveRestore = "restore"
	backupMoveStart   = "start-target"
	backupMovePromote = "promote-release"
	backupMoveClean   = "clean-source"

	moveStepQueued     = "queued"
	moveStepRunning    = "running"
	moveStepSucceeded  = "succeeded"
	moveNeedsAttention = "needs_attention"
)

// BackupEnvMoveReview is the confirmation for one existing environment.
// Review binds its inputs and the server's plan, including the release and
// exact volume inventory. The actor authorizes this through the env pin verb.
type BackupEnvMoveReview struct {
	EnvID         string `json:"-"`
	Placement     string `json:"placement"`
	DestinationID string `json:"destination_id,omitempty"`
	KeepDNS       bool   `json:"keep_dns,omitempty"`
	Review        string `json:"review,omitempty"`
	// Pin also records Placement as the env's explicit pin when the target
	// starts. It is part of the review, so a plain move's review cannot pin.
	Pin      bool `json:"-"`
	scopePin bool
	sizes    map[string]int64
}

type BackupEnvMovePlan struct {
	BackupEnvMoveReview
	Volumes          []string `json:"volumes"`
	Stays            []string `json:"stays"` // kept volumes left on the source server
	DNS              DNSMove  `json:"dns"`
	FromPlacement    string   `json:"from_placement"`
	ToPlacement      string   `json:"to_placement"`
	DestinationLabel string   `json:"destination_label,omitempty"`
}

type BackupEnvMoveNeeded struct{ Placement string }

func (e *BackupEnvMoveNeeded) Error() string {
	return "Review this environment's backup move before moving it."
}

func (e *BackupEnvMoveNeeded) Unwrap() error { return errs.Conflictf("%s", e.Error()) }

type plannedBackupMove struct {
	PlacementFrom, ParentID  string
	StableRevision           bool
	ScopePin                 bool
	ExplicitPin              bool `json:",omitempty"` // omitted when false so earlier reviews keep their digests
	SourceContainers         []string
	EnvID, OrgID, StackID    string
	From, To                 string
	FromPlacement, Placement string
	FromName, ToName         string
	Destination, Revision    string
	DestinationRevision      string
	Release                  *string
	KeepDNS                  bool
	DNS                      DNSMove
	Tiles                    []string
	Running                  []string
	StoppedReplicas          []string
	Images                   map[string]string
	SourceStorage            map[string]string
	Volumes                  []store.Volume
}

type backupMoveOperation struct {
	Plan                     plannedBackupMove
	ActorID, KeyID           string
	JobID, Step              string
	VolumeID                 string
	State                    string
	Jobs                     []string
	Backups                  map[string]string
	Restored                 map[string]bool
	SourceTouched            bool
	TargetMayWrite           bool
	SourceContainers         []string
	Removed                  []string
	SourceImages             []string
	TargetVerified           string
	TargetRevision           string
	TargetStorage            map[string]string
	RestoreStorage           map[string]string
	Cleanup                  []backupMoveCleanupItem
	Recovery                 BackupMoveRecoveryAction
	PreserveSource           bool
	Cancelled                bool
	ArchivesReleasedAt       *time.Time `json:",omitempty"`
	ArchiveExpiryDeleteAfter *time.Time `json:"archive_expiry_delete_after,omitempty"`
	ArchiveExpiryDeletedAt   *time.Time `json:"archive_expiry_deleted_at,omitempty"`
	Promote                  *backupMovePromotion
	// Clear these flags durably before sending a write whose outcome may
	// become unknown. A queued attempt can be rechecked without replaying it.
	RestoreReady bool
	StartReady   bool
}

func (o *Orchestrator) PlanBackupEnvMove(ctx context.Context, by *Principal, req BackupEnvMoveReview) (BackupEnvMovePlan, error) {
	p, err := o.backupMovePlan(ctx, by, req)
	if err != nil {
		return BackupEnvMovePlan{}, err
	}
	req.DestinationID = p.Destination
	req.Review = o.backupMoveRevision(p, by.User.ID, by.KeyID)
	return o.presentBackupEnvMove(ctx, p, req)
}

func (o *Orchestrator) presentBackupEnvMove(ctx context.Context, p plannedBackupMove, req BackupEnvMoveReview) (BackupEnvMovePlan, error) {
	out := BackupEnvMovePlan{BackupEnvMoveReview: req, DNS: p.DNS, Volumes: []string{}, Stays: []string{},
		FromPlacement: p.FromName, ToPlacement: p.ToName}
	if p.Destination != "" {
		dest, err := o.backups.For(ctx, p.OrgID, p.Destination)
		if err != nil {
			return BackupEnvMovePlan{}, err
		}
		out.DestinationLabel = dest.Name
	}
	for _, v := range p.Volumes {
		out.Volumes = append(out.Volumes, v.Slug)
	}
	rows, err := o.store.Volumes.ListByScope(ctx, "env", p.EnvID)
	if err != nil {
		return BackupEnvMovePlan{}, err
	}
	for _, v := range rows {
		if v.OrphanedAt != nil && !OldCopy(v) && (v.NodeID == "" || v.NodeID == p.From) {
			out.Stays = append(out.Stays, v.Slug)
		}
	}
	slices.Sort(out.Stays)
	return out, nil
}

// keptServer names the server a kept volume sits on; gone = it was forgotten.
func (o *Orchestrator) keptServer(ctx context.Context, nodeID string) (string, bool, error) {
	gone, err := o.pmForgotten(ctx, nodeID)
	if err != nil || !gone {
		return o.nodeName(ctx, nodeID), false, err
	}
	return o.forgottenName(ctx, nodeID), true, nil
}

func (o *Orchestrator) StartBackupEnvMove(ctx context.Context, by *Principal, req BackupEnvMoveReview) (Job, error) {
	p, err := o.backupMovePlan(ctx, by, req)
	if err != nil {
		return Job{}, err
	}
	if req.Review == "" || !hmac.Equal([]byte(req.Review), []byte(o.backupMoveRevision(p, by.User.ID, by.KeyID))) {
		return Job{}, errs.Conflictf("The environment move plan changed. Review it again.")
	}
	return o.beginBackupMove(ctx, by, p, nil)
}

func (o *Orchestrator) beginBackupMove(ctx context.Context, by *Principal, p plannedBackupMove, promotion *backupMovePromotion) (Job, error) {
	m := EnvMove{ID: uuid.NewString(), EnvID: p.EnvID, FromNode: p.From, ToNode: p.To,
		Phase: move.Queued, Format: store.EnvMoveBackup, StartedAt: time.Now().UTC()}
	if p.ParentID != "" {
		m.PlacementMoveID = &p.ParentID
	}
	state := backupMoveOperation{Plan: p, ActorID: by.User.ID, KeyID: by.KeyID, Promote: promotion,
		Backups: map[string]string{}, Restored: map[string]bool{}}
	return o.queueBackupMoveStep(ctx, m, state, backupMoveStop, "")
}

// CancelBackupEnvMove releases an idle move whose source was never touched.
// The caller supplies the step shown in the review to fence stale requests.
func (o *Orchestrator) CancelBackupEnvMove(ctx context.Context, by *Principal, envID, moveID, jobID string) error {
	if by == nil || by.User.ID == "" {
		return errs.ErrRefused
	}
	m, state, err := loadBackupMove(ctx, o.store.Moves, moveID)
	if err != nil {
		return err
	}
	if m.EnvID != envID {
		return errs.ErrNotFound
	}
	placement, err := o.store.Placements.Get(ctx, state.Plan.Placement)
	if err != nil {
		return err
	}
	if _, err := o.offers(ctx, by, state.Plan.OrgID, placement.Name); err != nil {
		return err
	}
	if m.FinishedAt != nil || state.JobID != jobID {
		return jobs.ErrPauseChanged
	}
	if state.SourceTouched || state.Step != backupMoveStop {
		return errs.Conflictf("The move may have changed the source. Inspect the current step before recovery.")
	}
	err = o.jobs.ResolveIdleWith(store.WithActor(ctx, by.User.ID, by.KeyID), m.ID, jobID, o.completeBackupMove(m.ID, jobID, move.RolledBack, true))
	if err == nil {
		o.dispatchRepointAfterStep(ctx, m.ID)
	}
	return err
}

func (o *Orchestrator) backupMoveRevision(p plannedBackupMove, actor, key string) string {
	return o.moveReviewDigest("env-backup-move-2", p, actor, key)
}

func (o *Orchestrator) moveReviewDigest(version string, data any, actor, key string) string {
	mac := hmac.New(sha256.New, []byte(o.cfg.SecretsKey))
	_ = json.NewEncoder(mac).Encode([]any{version, data, actor, key})
	return hex.EncodeToString(mac.Sum(nil))
}

func backupMoveResources(p plannedBackupMove) []string {
	return job.ClaimSet(job.Environment(p.OrgID, p.StackID, p.EnvID), job.Node(p.From), job.Node(p.To))
}

func (o *Orchestrator) queueBackupMoveStep(ctx context.Context, m EnvMove, state backupMoveOperation, step, volumeID string) (Job, error) {
	return o.enqueueBackupMoveStep(ctx, m, state, step, volumeID, "", nil)
}

func (o *Orchestrator) enqueueBackupMoveStep(ctx context.Context, m EnvMove, state backupMoveOperation, step, volumeID string, recovery BackupMoveRecoveryAction, by *Principal) (Job, error) {
	prior := state.JobID
	locks := append([]string{"env:" + m.EnvID}, state.Plan.Tiles...)
	resources := backupMoveResources(state.Plan)
	payload, err := json.Marshal(moveJob{MoveID: m.ID, EnvID: m.EnvID, OrgID: state.Plan.OrgID, StackID: state.Plan.StackID})
	if err != nil {
		return Job{}, err
	}
	actor, key := state.ActorID, state.KeyID
	if by != nil {
		actor, key = by.User.ID, by.KeyID
	}
	var releaseID *string
	if step == backupMovePromote && state.Promote != nil && (recovery == "" || recovery == BackupMoveRepair) {
		releaseID = &state.Promote.ReleaseID
	}
	ctx = store.WithActor(ctx, actor, key)
	return o.jobs.EnqueueStep(ctx, jobs.Step{
		OperationID: m.ID, PreviousJobID: prior, Phase: step, Reason: "Environment move in progress",
		Resources: resources, Locks: locks, Kind: kindMoveEnv, Payload: string(payload), ReleaseID: releaseID,
		Record: func(ctx context.Context, tx store.Tx, j store.Job) error {
			if prior == "" {
				rows, err := tx.Moves.ListByEnv(ctx, m.EnvID)
				if err != nil {
					return err
				}
				for _, row := range rows {
					if row.FinishedAt == nil {
						return errs.Conflictf("This environment already has an unfinished move.")
					}
				}
				if err := verifyBackupMovePlacement(ctx, tx.Tables, state.Plan); err != nil {
					return err
				}
				digest, err := o.backupMoveConfigRevision(ctx, &tx, state.Plan, state.ActorID, state.KeyID)
				if err != nil || digest != state.Plan.Revision {
					return errors.Join(err, errs.Conflictf("The environment move plan changed. Review it again."))
				}
				if err := o.checkMovePromoteRevision(ctx, &tx, state, false); err != nil {
					return err
				}
			} else {
				row, current, err := loadBackupMove(ctx, tx.Moves, m.ID)
				if err != nil {
					return err
				}
				if row.FinishedAt != nil || current.JobID != prior {
					return jobs.ErrPauseChanged
				}
				if current.Plan.ParentID != "" {
					if err := verifyBackupMoveMapping(ctx, tx.Tables, current.Plan); err != nil {
						return err
					}
				}
				if recovery == "" {
					if current.State != moveStepSucceeded || !current.canAdvanceTo(step, prior) {
						return jobs.ErrPauseChanged
					}
				} else {
					if current.Step != step || current.recoveryAction() != recovery {
						return jobs.ErrPauseChanged
					}
					current.PreserveSource = true
					if current.Plan.ParentID != "" && current.Plan.StableRevision {
						// The recovering administrator authorizes the rest of
						// this child only. The parent keeps its original
						// approver for any sibling or settlement.
						current.ActorID, current.KeyID = actor, key
					}
					if err := audit(tx).Append(ctx, securitylog.Event{Action: securitylog.MoveStart,
						ActorID: actor, KeyID: key, TargetKind: "env", TargetID: m.EnvID,
						Detail: fmt.Sprintf("recover backup move %s step %s after job %s (%s)", m.ID, step, prior, recovery)}); err != nil {
						return err
					}
				}
				m, state = row, current
			}
			state.JobID, state.Step, state.VolumeID, state.State = j.ID, step, volumeID, moveStepQueued
			state.Recovery = recovery
			if step == backupMovePromote && recovery == "" {
				state.Promote.JobID = j.ID
			}
			if recovery == "" {
				state.RestoreReady = step == backupMoveRestore
				state.StartReady = step == backupMoveStart
			} else {
				m.Error = ""
				if m.PlacementMoveID != nil {
					if err := tx.PlacementMoves.SetRunningError(ctx, *m.PlacementMoveID, ""); err != nil {
						return err
					}
				}
			}
			state.Jobs = append(state.Jobs, j.ID)
			if err := setBackupMoveState(&m, state); err != nil {
				return err
			}
			if prior == "" {
				if err := tx.Moves.Create(ctx, m); err != nil {
					return err
				}
				return audit(tx).Append(ctx, securitylog.Event{Action: securitylog.MoveStart, ActorID: state.ActorID,
					KeyID: state.KeyID, TargetKind: "env", TargetID: m.EnvID, Detail: "backup move " + m.ID})
			}
			return tx.Moves.Update(ctx, m)
		},
	})
}

func (s backupMoveOperation) canAdvanceTo(step, prior string) bool {
	switch step {
	case backupMovePromote:
		return s.Promote != nil && s.Step == backupMoveStart && s.TargetVerified == prior
	case backupMoveClean:
		return !s.PreserveSource && s.TargetVerified == prior &&
			(s.Step == backupMoveStart && s.Promote == nil ||
				s.Step == backupMovePromote && s.Promote != nil && s.Promote.Applied != nil)
	default:
		return true
	}
}

func loadBackupMove(ctx context.Context, moves store.MoveStore, id string) (EnvMove, backupMoveOperation, error) {
	m, err := moves.Get(ctx, id)
	if err != nil {
		return m, backupMoveOperation{}, err
	}
	state, err := decodeBackupMove(m)
	return m, state, err
}

func decodeBackupMove(m EnvMove) (backupMoveOperation, error) {
	var state backupMoveOperation
	if m.Format != store.EnvMoveBackup || json.Unmarshal([]byte(m.Operation), &state) != nil ||
		state.Plan.EnvID != m.EnvID || state.Plan.From != m.FromNode || state.Plan.To != m.ToNode ||
		(state.Plan.ParentID != "" && (m.PlacementMoveID == nil || *m.PlacementMoveID != state.Plan.ParentID)) {
		return state, jobs.ErrPauseChanged
	}
	return state, nil
}

func setBackupMoveState(m *EnvMove, state backupMoveOperation) error {
	data, err := json.Marshal(state)
	m.Operation = string(data)
	return err
}

func (o *Orchestrator) mutateBackupMove(ctx context.Context, id, jobID string, mutate func(context.Context, store.Tx, *EnvMove, *backupMoveOperation) error) error {
	return o.store.Tx(ctx, func(tx store.Tx) error {
		m, state, err := loadBackupMove(ctx, tx.Moves, id)
		if err != nil {
			return err
		}
		if state.JobID != jobID || m.FinishedAt != nil {
			return jobs.ErrPauseChanged
		}
		if err := mutate(ctx, tx, &m, &state); err != nil {
			return err
		}
		if err := setBackupMoveState(&m, state); err != nil {
			return err
		}
		return tx.Moves.Update(ctx, m)
	})
}

func (o *Orchestrator) backupMoveEnded(j store.Job) {
	if j.Kind != string(kindMoveEnv) || j.Lane != job.System || j.OperationID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	defer o.dispatchRepointAfterStep(ctx, j.OperationID)
	if err := o.advanceBackupMove(ctx, j); err != nil && !errors.Is(err, jobs.ErrPauseChanged) {
		slog.Warn("move step could not advance", "move", j.OperationID, "job", j.ID, "err", err)
		if err := o.markBackupMoveAttention(ctx, j.OperationID, j.ID); err != nil && !errors.Is(err, jobs.ErrPauseChanged) {
			slog.Warn("move paused status could not be recorded", "move", j.OperationID, "job", j.ID, "err", err)
		}
	}
}

func (o *Orchestrator) advanceBackupMove(ctx context.Context, j store.Job) error {
	m, v, err := loadBackupMove(ctx, o.store.Moves, j.OperationID)
	if err != nil {
		return err
	}
	if v.JobID != j.ID || m.FinishedAt != nil {
		return jobs.ErrPauseChanged
	}
	if j.State != job.Done || v.State != moveStepSucceeded {
		if !v.SourceTouched && v.Step == backupMoveStop {
			return o.finishBackupMove(ctx, m, j.ID, move.RolledBack)
		}
		return o.markBackupMoveAttention(ctx, m.ID, j.ID)
	}
	if v.Recovery == BackupMoveKeepTarget || v.Recovery == BackupMoveRepair || v.PreserveSource &&
		(v.Step == backupMoveStart && v.Promote == nil || v.Step == backupMovePromote) {
		return o.finishBackupMove(ctx, m, j.ID, move.Done)
	}
	for _, volume := range v.Plan.Volumes {
		if v.Backups[volume.ID] == "" {
			_, err := o.queueBackupMoveStep(ctx, m, v, backupMoveArchive, volume.ID)
			return err
		}
	}
	for _, volume := range v.Plan.Volumes {
		if !v.Restored[volume.ID] {
			_, err := o.queueBackupMoveStep(ctx, m, v, backupMoveRestore, volume.ID)
			return err
		}
	}
	switch v.Step {
	case backupMoveClean:
		return o.finishBackupMove(ctx, m, j.ID, move.Done)
	case backupMoveStart:
		if v.Promote != nil {
			_, err := o.queueBackupMoveStep(ctx, m, v, backupMovePromote, "")
			return err
		}
		_, err := o.queueBackupMoveStep(ctx, m, v, backupMoveClean, "")
		return err
	case backupMovePromote:
		_, err := o.queueBackupMoveStep(ctx, m, v, backupMoveClean, "")
		return err
	default:
		_, err := o.queueBackupMoveStep(ctx, m, v, backupMoveStart, "")
		return err
	}
}

func (o *Orchestrator) finishBackupMove(ctx context.Context, m EnvMove, currentJob, phase string) error {
	return o.jobs.ResolveWith(ctx, m.ID, currentJob, o.completeBackupMove(m.ID, currentJob, phase, false))
}

func (o *Orchestrator) completeBackupMove(moveID, currentJob, phase string, cancelled bool) func(context.Context, store.Tx) error {
	return func(ctx context.Context, tx store.Tx) error {
		m, state, err := loadBackupMove(ctx, tx.Moves, moveID)
		if err != nil {
			return err
		}
		retainSource := state.Recovery == BackupMoveKeepTarget || state.Recovery == BackupMoveRepair || state.PreserveSource &&
			(state.Step == backupMoveStart && state.Promote == nil || state.Step == backupMovePromote && state.Promote != nil && state.Promote.Applied != nil)
		if m.FinishedAt != nil || state.JobID != currentJob ||
			(phase == move.Done && (state.State != moveStepSucceeded || (!retainSource && state.Step != backupMoveClean))) ||
			(phase == move.RolledBack && (state.Step != backupMoveStop || state.SourceTouched)) {
			return jobs.ErrPauseChanged
		}
		if phase == move.Done {
			if err := verifyBackupMoveMapping(ctx, tx.Tables, state.Plan); err != nil {
				return err
			}
		}
		if phase == move.Done && (state.TargetVerified == "" || (!retainSource && slices.ContainsFunc(state.Cleanup, func(item backupMoveCleanupItem) bool {
			return item.Status != moveCleanupRemoved && item.Status != moveCleanupRetained
		}))) {
			return errs.Conflictf("The move has unconfirmed source cleanup results.")
		}
		done := time.Now().UTC()
		m.Phase, m.FinishedAt = phase, &done
		if retainSource {
			if err := o.verifyBackupMoveRetained(ctx, tx, state); err != nil {
				return err
			}
			for i := range state.Cleanup {
				if state.Cleanup[i].Status == moveCleanupPending {
					state.Cleanup[i].Status = moveCleanupRetained
				}
			}
		}
		if phase == move.RolledBack && m.Error == "" {
			m.Error = "The move stopped before changing the source."
		}
		if cancelled {
			state.Cancelled, m.Error = true, ""
		}
		if err := setBackupMoveState(&m, state); err != nil {
			return err
		}
		if err := tx.Moves.Update(ctx, m); err != nil {
			return err
		}
		if !retainSource {
			if err := o.scheduleVerifiedMoveArchives(ctx, tx, m, state); err != nil {
				return err
			}
		}
		actor, key := store.ActorFrom(ctx)
		if actor == "" {
			actor, key = state.ActorID, state.KeyID
		}
		detail := phase
		if cancelled {
			detail = "cancelled"
		}
		return audit(tx).Append(ctx, securitylog.Event{Action: securitylog.MoveFinish, ActorID: actor,
			KeyID: key, TargetKind: "env", TargetID: m.EnvID, Detail: fmt.Sprintf("backup move %s: %s", m.ID, detail)})
	}
}

func (o *Orchestrator) markBackupMoveAttention(ctx context.Context, moveID, jobID string) error {
	return o.mutateBackupMove(ctx, moveID, jobID, func(ctx context.Context, tx store.Tx, row *EnvMove, state *backupMoveOperation) error {
		state.State = moveNeedsAttention
		markUnknownMoveCleanup(state.Cleanup)
		if row.Error == "" {
			row.Error = "The move stopped without a confirmed result. Inspect the current step before recovery."
		}
		pauses, err := tx.JobPauses.List(ctx)
		if err != nil {
			return err
		}
		for _, pause := range pauses {
			if pause.OperationID != moveID || pause.JobID != jobID {
				continue
			}
			pause.Reason = "Environment move needs attention"
			ok, err := tx.JobPauses.Update(ctx, pause, jobID)
			if err != nil {
				return err
			}
			if !ok {
				return jobs.ErrPauseChanged
			}
		}
		if row.PlacementMoveID != nil {
			return tx.PlacementMoves.SetRunningError(ctx, *row.PlacementMoveID, row.Error)
		}
		return nil
	})
}

// fenceBackupMovesAtBoot is called before starting the runner. Even a
// committed success that lost its continuation waits for an operator.
func (o *Orchestrator) fenceBackupMovesAtBoot(ctx context.Context) error {
	rows, err := o.store.Moves.ListUnfinished(ctx)
	if err != nil {
		return err
	}
	pauses, err := o.jobs.Pauses(ctx)
	if err != nil {
		return err
	}
	for _, m := range rows {
		if m.Format != store.EnvMoveBackup {
			continue
		}
		_, state, err := loadBackupMove(ctx, o.store.Moves, m.ID)
		if err != nil {
			return err
		}
		for _, resource := range backupMoveResources(state.Plan) {
			if !slices.ContainsFunc(pauses, func(p store.JobPause) bool {
				return p.OperationID == m.ID && p.JobID == state.JobID && p.Resource == resource
			}) {
				return fmt.Errorf("backup move %s lost a resource pause", m.ID)
			}
		}
		current, err := o.jobs.Get(ctx, state.JobID)
		if err != nil {
			return err
		}
		if job.Cancellable(current.State) {
			if err := o.jobs.Cancel(ctx, current.ID); err != nil {
				return err
			}
		}
		if err := o.markBackupMoveAttention(ctx, m.ID, state.JobID); err != nil {
			return err
		}
	}
	return nil
}
