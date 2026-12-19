package service

import (
	"context"
	"fmt"
	"slices"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type BackupMoveRecoveryAction string

const (
	BackupMoveResume     BackupMoveRecoveryAction = "resume"
	BackupMoveKeepTarget BackupMoveRecoveryAction = "keep-target"
)

type BackupMoveRecovery struct {
	MoveID    string                   `json:"move_id"`
	JobID     string                   `json:"job_id"`
	Step      string                   `json:"step"`
	Action    BackupMoveRecoveryAction `json:"action"`
	Confirmed bool                     `json:"confirmed"`
}

// RecoverBackupEnvMove queues a check against one stopped attempt. An
// operator must inspect both nodes and the last job before confirming.
func (o *Orchestrator) RecoverBackupEnvMove(ctx context.Context, by *Principal, envID string, in BackupMoveRecovery) (Job, error) {
	if by == nil || !o.adminActor(ctx, by.User.ID, by.KeyID) {
		return Job{}, errs.ErrRefused
	}
	m, state, err := loadBackupMove(ctx, o.store.Moves, in.MoveID)
	if err != nil {
		return Job{}, err
	}
	if m.EnvID != envID {
		return Job{}, errs.ErrNotFound
	}
	if m.FinishedAt != nil || state.JobID != in.JobID || state.Step != in.Step {
		return Job{}, jobs.ErrPauseChanged
	}
	if in.Action == "" || state.recoveryAction() != in.Action {
		return Job{}, errs.Conflictf("This move has no safe recovery action for the current step.")
	}
	if !in.Confirmed {
		return Job{}, errs.Invalidf("confirmed", "Inspect both nodes and the last job before confirming recovery.")
	}
	return o.enqueueBackupMoveStep(ctx, m, state, state.Step, state.VolumeID, in.Action, by)
}

func (s backupMoveOperation) recoveryAction() BackupMoveRecoveryAction {
	if s.State != moveNeedsAttention || !s.SourceTouched {
		return ""
	}
	if s.TargetMayWrite {
		return BackupMoveKeepTarget
	}
	switch s.Step {
	case backupMoveStop, backupMoveArchive:
		return BackupMoveResume
	case backupMoveRestore:
		if s.RestoreReady || s.Restored[s.VolumeID] && s.RestoreStorage[s.VolumeID] != "" {
			return BackupMoveResume
		}
	case backupMoveStart:
		if s.StartReady {
			return BackupMoveResume
		}
	}
	return ""
}

func moveRestoredVolumeMatches(moveID string, v store.Volume, info docker.VolumeInfo) bool {
	return info.Name == v.Name && info.Created != "" && info.Driver == "local" && len(info.Options) == 0 &&
		info.Labels["stackr.move"] == moveID && info.Labels["stackr.volume"] == v.ID
}

func (o *Orchestrator) verifyBackupMoveResume(ctx context.Context, m EnvMove, state *backupMoveOperation, source move.SourceInventory) error {
	p := state.Plan
	if err := verifyBackupMovePlacement(ctx, o.store.Tables, p); err != nil {
		return err
	}
	revision, err := o.backupMoveConfigRevision(ctx, nil, p, state.ActorID, state.KeyID)
	if err != nil || revision != p.Revision {
		return errs.Conflictf("The approved environment configuration changed during the move.")
	}
	if err := o.verifyMoveSourceContainers(ctx, state, source); err != nil {
		return err
	}
	target := docker.WithNode(ctx, p.To)
	containers, err := o.docker.List(target, nil)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(containers, func(c docker.Container) bool { return slices.Contains(p.Tiles, c.Labels[tile.LabelTile]) }) {
		return errs.Conflictf("The destination already has containers for this environment.")
	}
	volumes, err := o.docker.ListVolumes(target, nil)
	if err != nil {
		return err
	}
	for _, v := range p.Volumes {
		if run := state.Backups[v.ID]; run != "" {
			if err := o.verifyMoveBackup(ctx, m.ID, v.ID, run, p.Destination); err != nil {
				return err
			}
		}
		i := slices.IndexFunc(volumes, func(info docker.VolumeInfo) bool { return info.Name == v.Name })
		if state.Restored[v.ID] {
			if i < 0 || !moveRestoredVolumeMatches(m.ID, v, volumes[i]) ||
				state.RestoreStorage[v.ID] != sourceVolumeIdentity(volumes[i]) ||
				len(volumes[i].UsedBy)+len(volumes[i].HeldBy) != 0 {
				return errs.Conflictf("The previously restored volume %s could not be verified.", v.Slug)
			}
		} else if i >= 0 {
			return errs.Conflictf("Unverified target volume %s needs manual inspection.", v.Slug)
		}
	}
	return nil
}

// Keep-target verifies both sides after the cutover and leaves every source
// object that is still present alone, even if a prior cleanup was interrupted.
func (o *Orchestrator) verifyBackupMoveKeepTarget(ctx context.Context, m EnvMove, state *backupMoveOperation) error {
	p := state.Plan
	if !state.TargetMayWrite {
		return jobs.ErrPauseChanged
	}
	if err := o.verifyMoveCurrentTarget(ctx, m, state); err != nil {
		return err
	}
	if err := move.CheckBackupSet(p.Volumes, state.Backups); err != nil {
		return err
	}
	if revision, err := o.moveDestinationRevision(ctx, p); err != nil || revision != p.DestinationRevision {
		return errs.Conflictf("The reviewed backup destination changed.")
	}
	for _, v := range p.Volumes {
		if err := o.verifyMoveBackup(ctx, m.ID, v.ID, state.Backups[v.ID], p.Destination); err != nil {
			return err
		}
	}
	tiles, volumes, err := o.moveSourceApprovalInventory(ctx, state)
	if err != nil {
		return err
	}
	if !slices.EqualFunc(p.Volumes, volumes, func(a, b store.Volume) bool {
		return a.ID == b.ID && a.Name == b.Name && a.ScopeID == b.ScopeID
	}) {
		return errs.Conflictf("The approved volume inventory changed during the move.")
	}
	source, err := o.moveSourceInventory(ctx, p.From)
	if err != nil {
		return err
	}
	remaining := make([]store.Volume, 0, len(volumes))
	for _, v := range volumes {
		i := slices.IndexFunc(source.Volumes, func(info docker.VolumeInfo) bool { return info.Name == v.Name })
		if i < 0 && moveMayHaveRemoved(state.Cleanup, "volume", v.ID) {
			continue
		}
		if i < 0 || !matchingSourceMoveVolume(state, v, source.Volumes[i]) {
			return errs.Conflictf("The original copy of volume %s changed.", v.Slug)
		}
		remaining = append(remaining, v)
	}
	if err := move.CheckSourceStopped(tiles, remaining, source); err != nil {
		return err
	}
	return o.verifyMoveSourceContainers(ctx, state, source)
}

func (o *Orchestrator) verifyMoveSourceContainers(ctx context.Context, state *backupMoveOperation, source move.SourceInventory) error {
	nctx := docker.WithNode(ctx, state.Plan.From)
	found := make(map[string]bool, len(state.SourceContainers))
	for _, c := range source.Containers {
		if !slices.Contains(state.Plan.Tiles, c.Labels[tile.LabelTile]) {
			continue
		}
		if !slices.Contains(state.SourceContainers, c.ID) || !moveContainerStopped(c) {
			return errs.Conflictf("The source container inventory changed or a container is still active.")
		}
		detail, err := o.docker.Inspect(nctx, c.ID)
		if err != nil {
			return fmt.Errorf("inspect source container %s: %w", c.Name, err)
		}
		if detail.ID != c.ID || detail.Running || !moveContainerStopped(docker.Container{State: detail.State}) || detail.RestartPolicy != "no" {
			return errs.Conflictf("Source container %s must be stopped with automatic restarts disabled.", c.Name)
		}
		found[c.ID] = true
	}
	for _, id := range state.SourceContainers {
		if !found[id] && !moveMayHaveRemoved(state.Cleanup, "container", id) {
			return errs.Conflictf("A recorded source container is missing.")
		}
	}
	return nil
}

func moveMayHaveRemoved(items []backupMoveCleanupItem, kind, id string) bool {
	return slices.ContainsFunc(items, func(item backupMoveCleanupItem) bool {
		return item.Kind == kind && item.ID == id && (item.Status == moveCleanupRemoved || item.Status == moveCleanupUnknown)
	})
}

func (o *Orchestrator) verifyBackupMoveRetained(ctx context.Context, tx store.Tx, state backupMoveOperation) error {
	p := state.targetPlan()
	env, err := tx.Environments.Get(ctx, p.EnvID)
	if err != nil || env.NodeID != p.To || env.PlacementID != p.Placement || !sameMoveRelease(env.ReleaseID, p.Release) {
		return errs.Conflictf("The environment no longer belongs to the verified target.")
	}
	placement, err := tx.Placements.Get(ctx, p.Placement)
	if err != nil || placement.NodeID != p.To {
		return errs.Conflictf("The reviewed placement no longer points to the target.")
	}
	revision, err := o.backupMoveConfigRevision(ctx, &tx, p, state.ActorID, state.KeyID)
	if err != nil || state.TargetRevision == "" || revision != state.TargetRevision {
		return errs.Conflictf("The target configuration or approval changed during verification.")
	}
	return nil
}

func (s *MoveStatus) backupRecoveryStatus(ctx context.Context, o *Orchestrator, state backupMoveOperation) {
	s.Recovering = s.Active && state.Recovery != "" && !s.NeedsAttention
	s.SourceRetained = !s.Active && s.Move.Phase == move.Done && state.PreserveSource
	s.MoveStep = state.Step
	if !s.NeedsAttention {
		return
	}
	action := state.recoveryAction()
	if action == "" {
		return
	}
	current, err := o.jobs.Get(ctx, state.JobID)
	if err == nil && current.FinishedAt != nil && job.Terminal(current.State) {
		s.RecoveryAction = action
	}
}
