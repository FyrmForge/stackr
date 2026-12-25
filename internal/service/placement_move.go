package service

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// The move progress view reads these; moves start in placementmove.go.

// MoveStep is one line of the progress view. State is done, running or
// waiting.
type MoveStep struct {
	Label  string
	State  string
	Detail string
}

// MoveStatus is the newest move of an env, as the progress view shows it.
type MoveStatus struct {
	Move           EnvMove
	Path           string // org/stack/env
	From, To       string // node names
	Active         bool
	Steps          []MoveStep
	JobID          string
	NeedsAttention bool
	TargetMayWrite bool
	SourceTouched  bool
	BackupMove     bool
	CanCancel      bool
	Cancelled      bool
	FromPlacement  string
	ToPlacement    string
	FailureReason  string
	Cleanup        []MoveCleanupStatus
	MoveStep       string
	RecoveryAction BackupMoveRecoveryAction
	RecoveryReason string
	Repairing      bool
	Recovering     bool
	SourceRetained bool
	Promotion      *MovePromotionStatus
	Archive        *MoveArchiveStatus
	ArchiveHistory []MoveArchiveStatus
}

type MovePromotionStatus struct {
	ReleaseID string `json:"release_id"`
	Number    int    `json:"release_number,omitempty"`
	JobID     string `json:"job_id,omitempty"`
	State     string `json:"state"`
}

// ReleaseMoveStatus finds the newest combined operation for this release in
// the environment, even if a different move was subsequently reviewed.
func (o *Orchestrator) ReleaseMoveStatus(ctx context.Context, envID, releaseID string) (*MoveStatus, error) {
	rows, err := o.store.Moves.ListByEnv(ctx, envID)
	if err != nil {
		return nil, err
	}
	var newest EnvMove
	for _, m := range rows {
		if m.Format != store.EnvMoveBackup || !m.StartedAt.After(newest.StartedAt) {
			continue
		}
		state, err := decodeBackupMove(m)
		if err != nil {
			return nil, err
		}
		if state.Promote != nil && state.Promote.ReleaseID == releaseID {
			newest = m
		}
	}
	if newest.ID == "" {
		return nil, nil
	}
	return o.envMoveStatus(ctx, newest)
}

// EnvMoveStatus is the env's newest move, nil when it never moved.
func (o *Orchestrator) EnvMoveStatus(ctx context.Context, envID string) (*MoveStatus, error) {
	ms, err := o.store.Moves.ListByEnv(ctx, envID)
	if err != nil || len(ms) == 0 {
		return nil, err
	}
	m := slices.MaxFunc(ms, func(a, b store.EnvMove) int { return a.StartedAt.Compare(b.StartedAt) })
	return o.envMoveStatusWithArchiveHistory(ctx, m, ms)
}

// BackupEnvMoveStatus scopes progress to the requested environment and
// operation. An empty operation ID selects the latest reviewed backup move.
func (o *Orchestrator) BackupEnvMoveStatus(ctx context.Context, envID, moveID string) (*MoveStatus, error) {
	if moveID != "" {
		m, err := o.store.Moves.Get(ctx, moveID)
		if err != nil {
			return nil, err
		}
		if m.EnvID != envID || m.Format != store.EnvMoveBackup {
			return nil, errs.ErrNotFound
		}
		return o.envMoveStatus(ctx, m)
	}
	ms, err := o.store.Moves.ListByEnv(ctx, envID)
	if err != nil {
		return nil, err
	}
	ms = slices.DeleteFunc(ms, func(m store.EnvMove) bool { return m.Format != store.EnvMoveBackup })
	if len(ms) == 0 {
		return nil, nil
	}
	m := slices.MaxFunc(ms, func(a, b store.EnvMove) int { return a.StartedAt.Compare(b.StartedAt) })
	return o.envMoveStatusWithArchiveHistory(ctx, m, ms)
}

func (o *Orchestrator) envMoveStatusWithArchiveHistory(ctx context.Context, m EnvMove, rows []EnvMove) (*MoveStatus, error) {
	status, err := o.envMoveStatus(ctx, m)
	if err == nil {
		status.ArchiveHistory = o.moveBackupArchiveHistory(ctx, rows, m.ID, status.Archive)
	}
	return status, err
}

func (o *Orchestrator) backupPlacementName(ctx context.Context, id string) string {
	if id != "" {
		if placement, err := o.store.Placements.Get(ctx, id); err == nil {
			return placement.Name
		}
	}
	return "Default placement"
}

func (o *Orchestrator) envMoveStatus(ctx context.Context, m EnvMove) (*MoveStatus, error) {
	name := o.nodeNamer(ctx)
	s := &MoveStatus{Move: m, From: name(m.FromNode), To: name(m.ToNode)}
	if e, err := o.store.Environments.Get(ctx, m.EnvID); err == nil {
		s.Path, _ = o.pmEnvPath(ctx, e)
	}
	// an old move closed at the upgrade keeps its phase, its finish time ends it
	s.Active = m.FinishedAt == nil && m.Phase != move.Done && m.Phase != move.RolledBack
	if m.Format == store.EnvMoveBackup {
		var state backupMoveOperation
		if err := json.Unmarshal([]byte(m.Operation), &state); err != nil {
			return nil, err
		}
		if m.Error != "" {
			s.FailureReason = safeBackupMoveFailure(state)
			s.Move.Error = s.FailureReason
		}
		s.backupProgress(state)
		s.backupPromotionProgress(state)
		s.backupRecoveryStatus(ctx, o, state)
		s.Archive = o.moveArchiveStatus(ctx, m, state)
		s.Cancelled = state.Cancelled
		if !s.Cancelled && m.FinishedAt != nil && m.Phase == move.RolledBack && !state.SourceTouched {
			// Read cancellations written before the operation recorded the
			// operator's decision separately from an untouched failure.
			current, err := o.jobs.Get(ctx, state.JobID)
			s.Cancelled = err == nil && current.State == job.Cancelled
		}
		s.BackupMove, s.SourceTouched = true, state.SourceTouched
		s.FromPlacement, s.ToPlacement = state.Plan.FromName, state.Plan.ToName
		if s.FromPlacement == "" {
			s.FromPlacement = o.backupPlacementName(ctx, state.Plan.FromPlacement)
		}
		if s.ToPlacement == "" {
			s.ToPlacement = o.backupPlacementName(ctx, state.Plan.Placement)
		}
		for _, item := range state.Cleanup {
			s.Cleanup = append(s.Cleanup, item.MoveCleanupStatus)
		}
		if s.Active && !state.SourceTouched && state.Step == backupMoveStop {
			current, err := o.jobs.Get(ctx, state.JobID)
			s.CanCancel = err == nil && (current.State == job.Queued || job.Terminal(current.State))
		}
		return s, nil
	}
	type stepDef struct{ phase, label string }
	defs := []stepDef{{move.Stopping, "Stop"}, {move.Copying, "Copy"}, {move.Starting, "Start on " + s.To}, {move.Cleaning, "Remove old containers"}}
	if m.Live {
		defs = []stepDef{{move.Syncing, "Copy while running"}, {move.Stopping, "Stop"}, {move.Final, "Final copy"}, {move.Starting, "Start on " + s.To}, {move.Cleaning, "Remove old containers"}}
	}
	cur := slices.IndexFunc(defs, func(d stepDef) bool { return d.phase == m.Phase })
	for i, d := range defs {
		st := MoveStep{Label: d.label, State: "waiting"}
		switch {
		case m.Phase == move.Done || cur >= 0 && i < cur:
			st.State = "done"
		case i == cur && m.FinishedAt != nil:
			st.State, st.Detail = "failed", m.Error
		case i == cur:
			st.State = "running"
			if m.Bytes > 0 && (d.phase == move.Syncing || d.phase == move.Copying || d.phase == move.Final) {
				st.Detail = HumanBytes(m.Bytes) + " copied"
			}
		}
		s.Steps = append(s.Steps, st)
	}
	return s, nil
}

func safeBackupMoveFailure(state backupMoveOperation) string {
	if !state.SourceTouched {
		return "The move stopped before changing the source. Review the plan before trying again."
	}
	if state.Step == backupMoveClean {
		return "Source cleanup stopped. Check the recorded cleanup results before doing more work."
	}
	if state.Step == backupMovePromote {
		return "The environment moved, but Stackr could not verify the approved release. The source and target copies are held for inspection."
	}
	if state.TargetMayWrite {
		return "The destination may have accepted writes. Both copies need inspection."
	}
	if state.Step == backupMoveRestore && !state.RestoreReady && !state.Restored[state.VolumeID] {
		return "The restore may have written to the destination. Inspect both nodes and the last job."
	}
	if state.Step == backupMoveStart && !state.StartReady {
		return "Stackr could not confirm the destination start. Inspect both nodes and the last job."
	}
	return "The move stopped before switching to the destination. The source data is still on the original node."
}

func (s *MoveStatus) backupProgress(state backupMoveOperation) {
	s.JobID, s.TargetMayWrite = state.JobID, state.TargetMayWrite
	s.NeedsAttention = s.Active && state.State == moveNeedsAttention
	type stageDef struct{ id, label string }
	stages := []stageDef{{backupMoveStop, "Stop the source"}}
	if len(state.Plan.Volumes) > 0 {
		stages = append(stages, stageDef{backupMoveArchive, "Back up source volumes"}, stageDef{backupMoveRestore, "Restore on the destination"})
	}
	stages = append(stages, stageDef{backupMoveStart, "Start and verify the destination"})
	if state.Promote != nil {
		stages = append(stages, stageDef{backupMovePromote, "Promote the approved release"})
	}
	stages = append(stages, stageDef{backupMoveClean, "Clean up the source"})
	current := slices.IndexFunc(stages, func(stage stageDef) bool { return stage.id == state.Step })
	for i, stage := range stages {
		step := MoveStep{Label: stage.label, State: "waiting"}
		switch {
		case stage.id == backupMoveClean && s.Move.Phase == move.Done && state.PreserveSource:
			step.State, step.Detail = "retained", "No additional source cleanup"
		case stage.id == backupMovePromote && s.Move.Phase == move.Done && state.Promote.Applied == nil:
			step.State = "skipped"
		case i == current && s.Active && state.Recovery == BackupMoveKeepTarget:
			step.Label = "Verify and keep the destination"
			switch state.State {
			case moveNeedsAttention:
				step.State, step.Detail = "failed", s.Move.Error
			case moveStepRunning:
				step.State = "running"
			}
		case s.Move.Phase == move.Done || i < current || (i == current && state.State == moveStepSucceeded):
			step.State = "done"
		case i == current && state.State == moveNeedsAttention:
			step.State, step.Detail = "failed", s.Move.Error
		case i == current && state.State == moveStepRunning:
			step.State = "running"
		}
		if i == current && state.VolumeID != "" && step.Detail == "" {
			for _, v := range state.Plan.Volumes {
				if v.ID == state.VolumeID {
					step.Detail = v.Slug
					break
				}
			}
		}
		s.Steps = append(s.Steps, step)
	}
}

func (s *MoveStatus) backupPromotionProgress(state backupMoveOperation) {
	a := state.Promote
	if a == nil {
		return
	}
	status := "waiting"
	switch {
	case a.Applied != nil:
		status = "applied"
	case !s.Active:
		status = "not_applied"
	case state.Step == backupMovePromote && state.State == moveNeedsAttention:
		status = "needs_attention"
	case state.Step == backupMovePromote && state.State == moveStepRunning:
		status = "running"
	}
	s.Promotion = &MovePromotionStatus{ReleaseID: a.ReleaseID, Number: a.ReleaseNumber, JobID: a.JobID, State: status}
}

// HumanDuration reads like the panel's other spans: "0.4 s", "42 s",
// "1 min 1 s", "3 h 20 min".
func HumanDuration(d time.Duration) string {
	switch {
	case d < 10*time.Second:
		return fmt.Sprintf("%.1f s", d.Seconds())
	case d < time.Minute:
		return fmt.Sprintf("%.0f s", d.Seconds())
	case d < time.Hour:
		d = d.Round(time.Second)
		return fmt.Sprintf("%d min %d s", int(d/time.Minute), int(d%time.Minute/time.Second))
	}
	d = d.Round(time.Minute)
	return fmt.Sprintf("%d h %d min", int(d/time.Hour), int(d%time.Hour/time.Minute))
}

// HumanBytes is n in the largest decimal unit that keeps it above 1.
func HumanBytes(n int64) string {
	const k = 1000
	if n < k {
		return fmt.Sprintf("%d B", n)
	}
	f, u := float64(n), "kMGTP"
	for i := 0; ; i++ {
		f /= k
		if f < k || i == len(u)-1 {
			return fmt.Sprintf("%.1f %cB", f, u[i])
		}
	}
}
