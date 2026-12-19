package service

import (
	"context"
	"fmt"
	"io"
	"slices"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	fbackup "github.com/FyrmForge/stackr/internal/service/internal/flow/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func (o *Orchestrator) moveBackupInventory(ctx context.Context, envID string) ([]store.Tile, []store.Volume, error) {
	tiles, err := o.tiles.List(ctx, envID)
	if err != nil {
		return nil, nil, err
	}
	rows, err := o.volumes.List(ctx, volume.Scope{Kind: "env", ID: envID})
	if err != nil {
		return nil, nil, err
	}
	volumes, err := move.BackupVolumes(envID, tiles, rows)
	return tiles, volumes, err
}

func (o *Orchestrator) moveSourceInventory(ctx context.Context, nodeID string) (move.SourceInventory, error) {
	ctx = docker.WithNode(ctx, nodeID)
	containers, err := o.docker.List(ctx, nil)
	if err != nil {
		return move.SourceInventory{}, fmt.Errorf("read source containers: %w", err)
	}
	volumes, err := o.docker.ListVolumes(ctx, nil)
	if err != nil {
		return move.SourceInventory{}, fmt.Errorf("read source volumes: %w", err)
	}
	return move.SourceInventory{Containers: containers, Volumes: volumes}, nil
}

// preflightMoveStorage verifies the current source, the target's storage and
// the selected backup destination before the move stops its source. Persist
// the resolved destination ID and exact returned volumes with the plan.
func (o *Orchestrator) preflightMoveStorage(ctx context.Context, envID, sourceNodeID, targetNodeID, destID string) ([]store.Volume, string, error) {
	current, err := o.envNode(ctx, envID)
	if err != nil {
		return nil, "", err
	}
	if targetNodeID == "" || sourceNodeID == "" || current != sourceNodeID || sourceNodeID == targetNodeID {
		return nil, "", errs.Conflictf("The environment's move source or destination changed")
	}
	tiles, volumes, err := o.moveBackupInventory(ctx, envID)
	if err != nil {
		return nil, "", err
	}
	source, err := o.moveSourceInventory(ctx, sourceNodeID)
	if err != nil {
		return nil, "", err
	}
	target, err := o.docker.ListVolumes(docker.WithNode(ctx, targetNodeID), nil)
	if err != nil {
		return nil, "", fmt.Errorf("read destination volumes: %w", err)
	}
	var free uint64
	if len(volumes) > 0 {
		available, total, err := o.dataDiskOf(ctx, targetNodeID)
		if err != nil {
			return nil, "", err
		}
		if total == 0 {
			return nil, "", errs.Refusedf("Cannot verify free data space on the move destination")
		}
		free = available
	}
	bytes, err := move.CheckBackupStorage(tiles, volumes, source, target, free)
	if err != nil || len(volumes) == 0 {
		return volumes, "", err
	}
	orgID, err := o.volumeOrg(ctx, volumes[0])
	if err != nil {
		return nil, "", err
	}
	var dest store.BackupDest
	if destID == "" {
		dest, err = o.localDest(ctx)
	} else {
		dest, err = o.backups.For(ctx, orgID, destID)
	}
	if err != nil {
		return nil, "", err
	}
	if err := o.backup.CheckMoveDestination(ctx, dest, bytes); err != nil {
		return nil, "", err
	}
	return volumes, dest.ID, nil
}

func (o *Orchestrator) backupMoveVolume(ctx context.Context, moveID, envID, sourceNodeID, volumeID, destID string, log io.Writer) (store.BackupRun, error) {
	_, volumes, err := o.moveBackupInventory(ctx, envID)
	if err != nil {
		return store.BackupRun{}, err
	}
	index := slices.IndexFunc(volumes, func(v store.Volume) bool { return v.ID == volumeID })
	if index < 0 {
		return store.BackupRun{}, errs.Conflictf("The move's source volume is no longer in the environment inventory")
	}
	v := volumes[index]
	orgID, err := o.volumeOrg(ctx, v)
	if err != nil {
		return store.BackupRun{}, err
	}
	dest, err := o.backups.For(ctx, orgID, destID)
	if err != nil {
		return store.BackupRun{}, err
	}
	checkStopped := func(ctx context.Context) error {
		nodeID, err := o.envNode(ctx, envID)
		if err != nil {
			return err
		}
		if nodeID != sourceNodeID {
			return errs.Conflictf("The environment's move source changed")
		}
		tiles, fresh, err := o.moveBackupInventory(ctx, envID)
		if err != nil {
			return err
		}
		if !slices.EqualFunc(volumes, fresh, func(a, b store.Volume) bool { return a.ID == b.ID && a.Name == b.Name }) {
			return errs.Conflictf("The move's source volume inventory changed before backup")
		}
		inv, err := o.moveSourceInventory(ctx, sourceNodeID)
		if err != nil {
			return err
		}
		return move.CheckSourceStopped(tiles, fresh, inv)
	}
	v.NodeID = sourceNodeID // pin the volume copy, never the stored scope
	run, err := o.backup.BackupForMove(ctx, fbackup.MoveBackup{
		MoveID: moveID, OrgID: orgID, Source: v, Destination: dest, CheckStopped: checkStopped,
	}, log)
	if err != nil {
		return run, err
	}
	return run, o.verifyMoveBackup(ctx, moveID, volumeID, run.ID, destID)
}

func (o *Orchestrator) verifyMoveBackup(ctx context.Context, moveID, volumeID, runID, destID string) error {
	return o.backup.VerifyMoveArchive(ctx, moveID, runID, volumeID, destID)
}

func (o *Orchestrator) restoreMoveVolume(ctx context.Context, moveID, envID, targetNodeID, volumeID, runID, destID string, log io.Writer, beforeWrite func(context.Context) error) error {
	v, err := o.volumes.Get(ctx, volumeID)
	if err != nil {
		return err
	}
	if v.ScopeKind != "env" || v.ScopeID != envID {
		return errs.Conflictf("The move's restore volume no longer belongs to its environment")
	}
	checkTarget := func(ctx context.Context) error {
		current, err := o.envNode(ctx, envID)
		if err != nil {
			return err
		}
		if current == targetNodeID {
			return errs.Conflictf("The environment already points at the move destination")
		}
		target := docker.WithNode(ctx, targetNodeID)
		live, err := o.docker.ListVolumes(target, nil)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(live, func(info docker.VolumeInfo) bool { return info.Name == v.Name }) {
			return errs.Conflictf("Volume %s already exists on the destination and needs review", v.Slug)
		}
		if beforeWrite != nil {
			if err := beforeWrite(ctx); err != nil {
				return err
			}
		}
		if err := o.volumes.EnsureNamed(ctx, targetNodeID, v.Name, move.RestoreVolumeLabels(moveID, v.ID)); err != nil {
			return err
		}
		info, err := o.docker.InspectVolume(target, v.Name)
		if err != nil {
			return err
		}
		return move.CheckRestoreVolume(moveID, v, info)
	}
	v.NodeID = targetNodeID // writes land on B while the environment still points to A
	return o.backup.RestoreForMove(ctx, fbackup.MoveRestore{
		MoveID: moveID, RunID: runID, DestinationID: destID, Target: v, CheckTarget: checkTarget,
	}, log)
}
