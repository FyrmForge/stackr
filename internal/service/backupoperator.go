package service

// Backup and restore of an imported engine's volume: a tar with the engine
// stopped, the only kind it has, and a restore only where every slot still
// belongs to the slice that filled it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// imported is the instance behind v when it runs an imported engine. It reads
// rows only: an instance whose revision is missing is still backed up.
func (o *Orchestrator) imported(ctx context.Context, v store.Volume) (store.OperatedInstance, bool, error) {
	if v.InstanceID == nil {
		return store.OperatedInstance{}, false, nil
	}
	m, err := o.operated.Get(ctx, *v.InstanceID)
	if errors.Is(err, errs.ErrNotFound) {
		return m, false, nil
	}
	return m, err == nil && m.OperatorRevisionID != nil, err
}

// stopOnly is the mode a backup of an imported engine runs with: "" is stop,
// live and pause are refused.
func stopOnly(volume, mode string) (string, error) {
	if mode = strings.TrimSpace(mode); mode != "" && mode != backup.Stop {
		return "", errs.Invalidf("mode", "%s runs an imported engine, so its backup has to stop it. Choose stop mode.", volume)
	}
	return backup.Stop, nil
}

// BackupModes are the modes a tar backup of the volume may be asked for.
func (o *Orchestrator) BackupModes(ctx context.Context, volumeID string) ([]string, error) {
	v, err := o.volumes.Get(ctx, volumeID)
	if err != nil {
		return nil, err
	}
	_, imported, err := o.imported(ctx, v)
	if err != nil || imported {
		return []string{backup.Stop}, err
	}
	return []string{backup.Pause, backup.Stop, backup.Live}, nil
}

// SliceDropBackup is the one decision whether dropping a slice of an imported
// instance takes a backup first, and the sentence that asks for the drop.
func SliceDropBackup(slice, instance string) (first bool, confirm string) {
	return true, fmt.Sprintf("Drop %s and delete its data? stackr backs up %s first, "+
		"which stops it briefly for every app on it.", slice, instance)
}

// markStopping saves, before a backup stops instance tile it, that boot must
// start it should the panel die in the middle; started puts the row back once
// it runs again. One that is not running is not marked: a start is not owed.
// The caller holds the instance lock.
func (o *Orchestrator) markStopping(ctx context.Context, instanceID string, it store.Tile) (func(), error) {
	nothing := func() {}
	up, err := o.tiles.AnyRunning(ctx, []Tile{it})
	if err != nil || !up {
		return nothing, err
	}
	m, err := o.operated.Get(ctx, instanceID)
	if err != nil {
		return nothing, err
	}
	mark, back := store.BackupOwedStart, store.RestoreNone
	switch m.RestoreOwed {
	case store.RestoreOwed: // restored still has to run, after the start
		mark, back = store.RestoreOwedStart, store.RestoreOwed
	case store.RestoreOwedStart: // the stronger one stays
		return nothing, nil
	}
	if err := o.operated.SetRestoreOwed(ctx, instanceID, mark); err != nil {
		return nothing, err
	}
	return func() {
		// kept after a failed write: boot then starts what already runs
		if err := o.operated.SetRestoreOwed(context.WithoutCancel(ctx), instanceID, back); err != nil {
			slog.Warn("backup: could not clear the start mark", "tile", it.ID, "err", err)
		}
	}, nil
}

// startOwed is what an instance with owed on it owes once it is stopped for a
// backup or a restore: also the start.
func startOwed(owed int) int {
	if owed == store.RestoreNone || owed == store.BackupOwedStart {
		return store.BackupOwedStart
	}
	return store.RestoreOwedStart // restored still has to run, after the start
}

// clearStartOwed forgets that boot would start tile tileID, because a person
// stopped it or it has just started. A restored action that is still owed stays
// owed. The instance lock keeps the reconcile loop's writes from being undone.
func (o *Orchestrator) clearStartOwed(ctx context.Context, tileID string) error {
	row, err := o.operated.GetByTile(ctx, tileID)
	if errors.Is(err, errs.ErrNotFound) {
		return nil
	}
	if err != nil || row.OperatorRevisionID == nil { // only an imported engine is ever marked
		return err
	}
	mu := o.engines.Lock(row.ID)
	mu.Lock()
	defer mu.Unlock()
	m, err := o.operated.Get(ctx, row.ID)
	if err != nil {
		return err
	}
	switch m.RestoreOwed {
	case store.BackupOwedStart:
		return o.operated.SetRestoreOwed(ctx, m.ID, store.RestoreNone)
	case store.RestoreOwedStart:
		return o.operated.SetRestoreOwed(ctx, m.ID, store.RestoreOwed)
	}
	return nil
}

// startOwedRestores runs once at boot: an instance that ran when a restore
// wrote its data or a backup stopped it, and was never started again, is
// queued to start. The start job clears the mark once the engine runs, so a
// start that fails or a panel that dies first leaves it for the next boot.
// One with a half written volume stays stopped.
func (o *Orchestrator) startOwedRestores(ctx context.Context) {
	vs, err := o.store.Volumes.ListLive(ctx)
	if err != nil {
		slog.Warn("restore: could not read the volumes", "err", err)
		return
	}
	owed, half := map[string]store.OperatedInstance{}, map[string]bool{}
	for _, v := range vs {
		m, imported, err := o.imported(ctx, v)
		if err != nil || !imported || m.RestoreOwed != store.RestoreOwedStart && m.RestoreOwed != store.BackupOwedStart {
			continue
		}
		owed[m.ID] = m
		if bad, err := o.jobRows.HalfWrittenAt(ctx, v.ID, time.Now()); bad || err != nil {
			half[m.ID] = true
		}
	}
	for id, m := range owed {
		if half[id] {
			continue
		}
		if _, err := o.StartTile(ctx, m.TileID); err != nil {
			slog.Warn("restore: could not start the instance again", "tile", m.TileID, "instance", id, "err", err)
		}
	}
}

// slotMap is what a run of an imported engine saves: who held each slot.
type slotMap struct {
	Operator string       `json:"operator"`
	Revision string       `json:"revision_id"`
	Slots    []slotHolder `json:"slots"`
}

type slotHolder struct {
	ID     string `json:"id"`
	DBName string `json:"db_name"`
	Slot   int    `json:"slot"`
}

func (o *Orchestrator) slotsNow(ctx context.Context, instanceID string) ([]slotHolder, error) {
	rows, err := o.operated.Slots(ctx, instanceID)
	var out []slotHolder
	for _, s := range rows {
		out = append(out, slotHolder{ID: s.ID, DBName: s.DBName, Slot: s.Slot})
	}
	return out, err
}

func (o *Orchestrator) takeSlotMap(ctx context.Context, m store.OperatedInstance) (string, error) {
	held, err := o.slotsNow(ctx, m.ID)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(slotMap{Operator: m.Engine, Revision: *m.OperatorRevisionID, Slots: held})
	return string(b), err
}

// slotsFit refuses a restore of run (of volume sourceID) onto dst unless the
// data goes back to the slices it came from. The slots in the run and the
// slots held today must be the same: a slot that is free today but filled in
// the run would hand its old data to the next new slice.
func (o *Orchestrator) slotsFit(ctx context.Context, run store.BackupRun, sourceID string, dst store.Volume) error {
	src, err := o.volumes.Get(ctx, sourceID)
	if err != nil && !errors.Is(err, errs.ErrNotFound) {
		return err
	}
	_, fromImported, err := o.imported(ctx, src)
	if err != nil {
		return err
	}
	m, toImported, err := o.imported(ctx, dst)
	if err != nil {
		return err
	}
	if !toImported {
		if fromImported || run.SlotMap != "" {
			return errs.Refusedf("This backup is from an imported engine, so it only restores onto that engine.")
		}
		return nil
	}
	// every volume of an instance carries the same slots, so they cannot tell
	// one volume's archive from another's
	if sourceID != dst.ID {
		return errs.Refusedf("A backup of an imported engine only restores onto the volume it came from.")
	}
	if run.SlotMap == "" {
		return errs.Refusedf("This backup does not say which slices it holds, so it cannot be restored onto %s.", dst.Slug)
	}
	var was slotMap
	if err := json.Unmarshal([]byte(run.SlotMap), &was); err != nil {
		return fmt.Errorf("the slices of run %s could not be read: %w", run.ID, err)
	}
	if was.Operator != m.Engine {
		return errs.Refusedf("This backup is from %s and %s runs %s. Restore it onto the same operator.", was.Operator, dst.Slug, m.Engine)
	}
	if was.Revision != *m.OperatorRevisionID { // a newer revision may lay the volume out another way
		return errs.Refusedf("This backup is from another revision of %s. Nothing was restored.", m.Engine)
	}
	now, err := o.slotsNow(ctx, m.ID)
	if err != nil {
		return err
	}
	for _, s := range was.Slots {
		if !slices.Contains(now, s) {
			return errs.Refusedf("%s was in this backup and is gone or has moved, so its data would land in the wrong place. "+
				"Nothing was restored.", s.DBName)
		}
	}
	for _, s := range now {
		if !slices.Contains(was.Slots, s) {
			return errs.Refusedf("%s was made after this backup, so the restore would lose it. Nothing was restored.", s.DBName)
		}
	}
	return nil
}
