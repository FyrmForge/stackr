package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/image"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type MoveCleanupStatus struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

type backupMoveCleanupItem struct {
	MoveCleanupStatus
	ID, TileID string
}

const (
	moveCleanupPending  = "pending"
	moveCleanupRemoving = "removing"
	moveCleanupRemoved  = "removed"
	moveCleanupRetained = "retained"
	moveCleanupUnknown  = "unknown"
)

func markUnknownMoveCleanup(items []backupMoveCleanupItem) {
	for i := range items {
		if items[i].Status == moveCleanupRemoving {
			items[i].Status = moveCleanupUnknown
		}
	}
}

func (o *Orchestrator) cleanBackupMoveSource(ctx context.Context, m EnvMove, state *backupMoveOperation, source move.SourceInventory, log io.Writer) error {
	if len(state.Cleanup) != 0 {
		return jobs.ErrPauseChanged // never replay an interrupted cleanup
	}
	if err := o.verifyMoveCleanupTarget(ctx, m, state); err != nil {
		return err
	}
	if err := move.CheckBackupSet(state.Plan.Volumes, state.Backups); err != nil {
		return err
	}
	for _, v := range state.Plan.Volumes {
		if err := o.verifyMoveBackup(ctx, m.ID, v.ID, state.Backups[v.ID], state.Plan.Destination); err != nil {
			return err
		}
	}
	items, err := planBackupMoveCleanup(state, source)
	if err != nil {
		return err
	}
	if err := o.mutateBackupMove(ctx, m.ID, state.JobID, func(_ context.Context, _ store.Tx, _ *EnvMove, row *backupMoveOperation) error {
		if row.Step != backupMoveClean || row.State != moveStepRunning || len(row.Cleanup) != 0 {
			return jobs.ErrPauseChanged
		}
		row.Cleanup = items
		return nil
	}); err != nil {
		return err
	}
	for i, item := range items {
		if item.Status != moveCleanupPending {
			continue
		}
		if err := o.verifyMoveCleanupTarget(ctx, m, state); err != nil {
			return err
		}
		if err := o.cleanBackupMoveItem(ctx, m, state, item, i, log); err != nil {
			return err
		}
	}
	return nil
}

func (o *Orchestrator) verifyMoveCleanupTarget(ctx context.Context, m EnvMove, state *backupMoveOperation) error {
	if !state.TargetMayWrite || state.TargetVerified == "" {
		return errs.Conflictf("Target startup was not durably verified. Source cleanup is paused.")
	}
	j, err := o.jobs.Get(ctx, state.TargetVerified)
	if err != nil || j.State != job.Done || j.FinishedAt == nil || j.Kind != string(kindMoveEnv) ||
		j.Lane != job.System || j.OperationID != m.ID || j.ID == state.JobID {
		return errs.Conflictf("The move has no confirmed successful target step.")
	}
	return o.verifyMoveCurrentTarget(ctx, m, state)
}

func (o *Orchestrator) verifyMoveCurrentTarget(ctx context.Context, m EnvMove, state *backupMoveOperation) error {
	if a := state.Promote; a != nil && a.Applied != nil && len(o.leftOutLines(a.Applied.Running)) != 0 {
		return errs.Conflictf("The promoted release no longer has verified routes.")
	}
	return o.verifyMoveTarget(ctx, m, state, o.verifyBackupMoveTarget)
}

func (o *Orchestrator) verifyMoveTarget(ctx context.Context, m EnvMove, state *backupMoveOperation, verify func(context.Context, plannedBackupMove, []store.Tile) error) error {
	p := state.targetPlan()
	fresh, err := o.store.Tiles.ListByEnv(ctx, state.Plan.EnvID)
	if err != nil {
		return err
	}
	if !slices.Equal(job.LockSet(ids(fresh)...), p.Tiles) {
		return errs.Conflictf("The target tile inventory changed after the move.")
	}
	if err := verify(ctx, p, fresh); err != nil {
		return err
	}
	if a := state.Promote; a != nil && a.Applied != nil {
		if a.Applied.Replicas != nil {
			replicas, err := o.movePromotionReplicas(ctx, p.To, p.Tiles)
			if err != nil {
				return err
			}
			if !slices.Equal(a.Applied.Replicas, replicas) {
				return errs.Conflictf("The promoted release replicas changed after applying the release.")
			}
		}
	}
	revision, err := o.backupMoveConfigRevision(ctx, nil, p, state.ActorID, state.KeyID)
	if err != nil || state.TargetRevision == "" || revision != state.TargetRevision {
		return errs.Conflictf("The target configuration or approval changed after the move.")
	}
	return o.verifyMoveTargetStorage(ctx, m, state)
}

func (o *Orchestrator) verifyMoveTargetStorage(ctx context.Context, m EnvMove, state *backupMoveOperation) error {
	if len(state.Plan.Volumes) == 0 {
		return nil
	}
	target := docker.WithNode(ctx, state.Plan.To)
	volumes, err := o.docker.ListVolumes(target, map[string]string{"stackr.move": m.ID})
	if err != nil {
		return err
	}
	byName := make(map[string]docker.VolumeInfo, len(volumes))
	for _, info := range volumes {
		byName[info.Name] = info
	}
	for _, v := range state.Plan.Volumes {
		info := byName[v.Name]
		if !state.Restored[v.ID] || !moveRestoredVolumeMatches(m.ID, v, info) ||
			state.TargetStorage[v.ID] == "" || state.TargetStorage[v.ID] != sourceVolumeIdentity(info) {
			return errs.Conflictf("The verified target copy of volume %s changed.", v.Slug)
		}
	}
	return nil
}

func planBackupMoveCleanup(state *backupMoveOperation, source move.SourceInventory) ([]backupMoveCleanupItem, error) {
	var items []backupMoveCleanupItem
	stopped := map[string]docker.Container{}
	for _, c := range source.Containers {
		if !slices.Contains(state.Plan.Tiles, c.Labels[tile.LabelTile]) {
			continue
		}
		if !slices.Contains(state.SourceContainers, c.ID) || !moveContainerStopped(c) {
			return nil, errs.Conflictf("The source container inventory changed.")
		}
		stopped[c.ID] = c
	}
	for _, id := range state.SourceContainers {
		c, ok := stopped[id]
		if !ok {
			return nil, errs.Conflictf("A recorded source container is missing.")
		}
		items = append(items, backupMoveCleanupItem{
			MoveCleanupStatus: MoveCleanupStatus{Kind: "container", Name: c.Name, Status: moveCleanupPending},
			ID:                id, TileID: c.Labels[tile.LabelTile],
		})
	}
	for _, v := range state.Plan.Volumes {
		i := slices.IndexFunc(source.Volumes, func(info docker.VolumeInfo) bool { return info.Name == v.Name })
		if i < 0 || !matchingSourceMoveVolume(state, v, source.Volumes[i]) {
			return nil, errs.Conflictf("The recorded source volume %s changed.", v.Slug)
		}
		info := source.Volumes[i]
		status := moveCleanupPending
		if info.Created == "" || len(info.Options) != 0 {
			status = moveCleanupRetained // keep unproven generations and all host-backed data
		}
		items = append(items, backupMoveCleanupItem{
			MoveCleanupStatus: MoveCleanupStatus{Kind: "volume", Name: v.Slug, Status: status}, ID: v.ID,
		})
	}
	for _, id := range state.SourceImages {
		if digestOnly.MatchString(id) {
			items = append(items, backupMoveCleanupItem{
				MoveCleanupStatus: MoveCleanupStatus{Kind: "image", Name: id, Status: moveCleanupPending}, ID: id,
			})
		}
	}
	return items, nil
}

func moveContainerStopped(c docker.Container) bool {
	return c.State == "created" || c.State == "exited" || c.State == "dead"
}

func matchingSourceMoveVolume(state *backupMoveOperation, v store.Volume, info docker.VolumeInfo) bool {
	return info.Name == v.Name && info.Driver == "local" && info.Labels["stackr.volume"] == v.ID &&
		state.Plan.SourceStorage[v.ID] != "" && state.Plan.SourceStorage[v.ID] == sourceVolumeIdentity(info)
}

func (o *Orchestrator) cleanBackupMoveItem(ctx context.Context, m EnvMove, state *backupMoveOperation, item backupMoveCleanupItem, i int, log io.Writer) error {
	nctx := docker.WithNode(ctx, state.Plan.From)
	if err := o.recordMoveCleanup(ctx, m.ID, state.JobID, i, moveCleanupPending, moveCleanupRemoving); err != nil {
		return err
	}
	remove, err := o.checkedMoveRemoval(nctx, state, item)
	if err != nil {
		return errors.Join(err, o.recordMoveCleanup(ctx, m.ID, state.JobID, i, moveCleanupRemoving, moveCleanupPending))
	}
	if remove == nil {
		return o.recordMoveCleanup(ctx, m.ID, state.JobID, i, moveCleanupRemoving, moveCleanupRetained)
	}
	_, _ = fmt.Fprintf(log, "Removing %s %s from the source.\n", item.Kind, item.Name)
	if err := remove(); err != nil {
		return fmt.Errorf("could not confirm removal of source %s %s: %w", item.Kind, item.Name, err)
	}
	return o.recordMoveCleanup(ctx, m.ID, state.JobID, i, moveCleanupRemoving, moveCleanupRemoved)
}

func (o *Orchestrator) recordMoveCleanup(ctx context.Context, moveID, jobID string, i int, before, after string) error {
	return o.mutateBackupMove(ctx, moveID, jobID, func(_ context.Context, _ store.Tx, _ *EnvMove, state *backupMoveOperation) error {
		if state.Step != backupMoveClean || state.State != moveStepRunning || i >= len(state.Cleanup) || state.Cleanup[i].Status != before {
			return jobs.ErrPauseChanged
		}
		state.Cleanup[i].Status = after
		return nil
	})
}

// checkedMoveRemoval rechecks the source just before a single-object,
// non-forced removal.
func (o *Orchestrator) checkedMoveRemoval(ctx context.Context, state *backupMoveOperation, item backupMoveCleanupItem) (func() error, error) {
	switch item.Kind {
	case "container":
		rows, err := o.docker.List(ctx, map[string]string{tile.LabelTile: item.TileID})
		if err != nil {
			return nil, err
		}
		i := slices.IndexFunc(rows, func(c docker.Container) bool { return c.ID == item.ID })
		if i < 0 || !moveContainerStopped(rows[i]) {
			return nil, errs.Conflictf("Source container %s no longer matches the stopped copy.", item.Name)
		}
		return func() error {
			if err := o.docker.RemoveStopped(ctx, item.ID); err != nil {
				return err
			}
			_, err := o.docker.Inspect(ctx, item.ID)
			return confirmedMoveRemoval(err)
		}, nil
	case "volume":
		i := slices.IndexFunc(state.Plan.Volumes, func(v store.Volume) bool { return v.ID == item.ID })
		if i < 0 {
			return nil, jobs.ErrPauseChanged
		}
		v := state.Plan.Volumes[i]
		info, err := o.docker.InspectVolume(ctx, v.Name)
		if err != nil || !matchingSourceMoveVolume(state, v, info) || info.Created == "" || len(info.Options)+len(info.UsedBy)+len(info.HeldBy) != 0 {
			return nil, errs.Conflictf("Source volume %s is still held or no longer matches its original copy.", item.Name)
		}
		return func() error {
			if err := o.docker.RemoveVolume(ctx, v.Name); err != nil {
				return err
			}
			_, err := o.docker.InspectVolume(ctx, v.Name)
			return confirmedMoveRemoval(err)
		}, nil
	case "image":
		eligible, err := o.canRemoveMoveImage(ctx, item.ID)
		if err != nil || !eligible {
			return nil, err
		}
		return func() error {
			if err := o.docker.RemoveImage(ctx, item.ID); err != nil {
				return err
			}
			images, err := o.docker.ListImages(ctx, nil)
			if err == nil && slices.ContainsFunc(images, func(im docker.Image) bool { return im.ID == item.ID }) {
				return errs.Conflictf("The source image still exists.")
			}
			return err
		}, nil
	default:
		return nil, jobs.ErrPauseChanged
	}
}

func confirmedMoveRemoval(err error) error {
	if errors.Is(err, docker.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return errs.Conflictf("The source object still exists.")
}

func (o *Orchestrator) canRemoveMoveImage(ctx context.Context, id string) (bool, error) {
	images, err := o.docker.ListImages(ctx, nil)
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(images, func(im docker.Image) bool { return im.ID == id })
	if i < 0 || images[i].Labels[image.LabelBuilt] != "true" || len(images[i].Tags)+len(images[i].Digests) != 0 {
		return false, nil
	}
	containers, err := o.docker.List(ctx, nil)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(containers, func(c docker.Container) bool { return c.ImageID == "" || c.ImageID == id || c.Image == id }) {
		return false, nil
	}
	configured, err := o.store.Images.List(ctx)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(configured, func(im store.Image) bool { return im.Ref == id || im.Digest == id || im.LastDigest == id }) {
		return false, nil
	}
	tiles, err := o.store.Tiles.ListAll(ctx)
	return !slices.ContainsFunc(tiles, func(t store.Tile) bool { return t.ImageRef == id }), err
}
