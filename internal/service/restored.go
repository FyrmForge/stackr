package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// redeployRestored runs once, on the first boot after stackr-install
// restore: the restore leaves installspec.RestoredMarker in the data dir. A
// wiped controller lost its tile containers; every tile of an env placed on
// the controller that ran before and has none now gets a normal deploy job,
// queued behind the restore of the env's lost volumes from their newest
// backups (restoreThenDeploy). A volume with no backup starts empty: the
// deploy's job log and the security log say so. Workers kept theirs; a tile
// stopped before stays stopped. Errors are logged, never fatal: the panel
// still serves.
func (o *Orchestrator) redeployRestored(ctx context.Context) {
	marker := filepath.Join(o.cfg.DataDir, installspec.RestoredMarker)
	restored, err := os.Stat(marker)
	if err != nil {
		return
	}
	n, err := o.queueRestored(ctx, restored.ModTime())
	if err != nil {
		slog.Warn("restore: redeploy of the controller's tiles stopped", "err", err)
	}
	slog.Info("restore: deploys queued for the controller's tiles", "count", n)
	if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("restore: marker not removed", "path", marker, "err", err)
	}
}

// keyPruneHold is the settings row holding when the panel was last restored.
const keyPruneHold = "backup_prune_hold_since"

// cancelledOnRestore are the queued kinds the first boot after a restore drops:
// they start or change what runs, back up a volume not restored yet, or may
// have run since the archive and would overwrite newer data.
var cancelledOnRestore = slices.Concat(startKinds, []string{
	string(kindPush), string(kindPR), string(kindRun), string(kindSeed), string(kindImageWatch),
	string(kindOrgApply), string(kindServerApply), string(kindPGUpgrade), string(kindPGRollback), string(kindPGExt),
	string(kindRestoreInstance), string(kindPromoteRestore), string(kindFailover),
	string(kindDiskCheck), string(kindVolumeToDisk), string(kindObserveMove), string(kindMovePanelDB),
	string(kindUpgrade), string(kindWorkerRollout), string(kindBackup), string(kindNodeBackup),
	string(kindVolumeWipe), string(kindRestore), string(kindBucketRestore), string(kindBucketSync),
	string(kindDiskAdopt), string(kindDiskForget), // pressed again they resume
})

// restoredNote closes the panel backup an archive was taken by.
const restoredNote = "The panel was restored from this archive."

// settleRestored runs before the job runner fails what a restart left
// running, on the first boot after a restore. The archive was written by a
// panel-backup job, so the restored database has that job and its run row
// still running; both finish done with restoredNote instead of "stackrd
// restarted". The marker stays for redeployRestored.
func (o *Orchestrator) settleRestored(ctx context.Context) {
	marker, err := os.ReadFile(filepath.Join(o.cfg.DataDir, installspec.RestoredMarker))
	if err != nil {
		return
	}
	// Restored schedules may back up volumes that came back empty; hold
	// pruning until each prefix has one good backup (flow/backup PruneHold).
	if err := o.store.Settings.Set(ctx, keyPruneHold, time.Now().UTC().Format(time.RFC3339)); err != nil {
		slog.Warn("restore: prune hold not set", "err", err)
	}
	js, err := o.jobRows.List(ctx, job.Queued, job.Waiting, job.Running)
	if err != nil {
		slog.Warn("restore: panel backup job not settled", "err", err)
		return
	}
	for _, j := range js {
		// what the archive left queued would start apps on volumes not restored yet
		var pr prJob
		_ = json.Unmarshal([]byte(j.Payload), &pr) // a closed PR only deletes: it stays
		if j.State != job.Running && j.Lane != job.System && slices.Contains(cancelledOnRestore, j.Kind) && pr.Action != "closed" {
			if err := o.jobRows.Finish(ctx, j, job.Cancelled, "queued before the panel was restored; run it again"); err != nil {
				slog.Warn("restore: queued job not cancelled", "job", j.ID, "err", err)
			}
		}
		if j.State != job.Running || j.Kind != string(kindPanelBackup) {
			continue
		}
		if err := o.jobRows.Finish(ctx, j, job.Done, restoredNote); err != nil {
			slog.Warn("restore: panel backup job not settled", "job", j.ID, "err", err)
		}
	}
	// The marker is "<archive bytes>\n<object key>\n"; empty from an older installer.
	sz, key, _ := strings.Cut(string(marker), "\n")
	size, _ := strconv.ParseInt(strings.TrimSpace(sz), 10, 64)
	if err := o.backups.SettleRestored(ctx, restoredNote, strings.TrimSpace(key), size); err != nil {
		slog.Warn("restore: panel backup run not settled", "err", err)
	}
}

func (o *Orchestrator) queueRestored(ctx context.Context, restored time.Time) (int, error) {
	ctl, err := o.controllerID(ctx)
	if err != nil {
		return 0, err
	}
	es, err := o.store.Environments.ListByNode(ctx, ctl)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range es {
		moves, err := o.store.Moves.ListByEnv(ctx, e.ID)
		if err != nil {
			return n, err
		}
		// An unfinished move is resumeMoves' to own. A legacy one closed since
		// the restore keeps its phase and leaves the data's place uncertain.
		if slices.ContainsFunc(moves, func(m EnvMove) bool {
			return m.Phase != move.Done && m.Phase != move.RolledBack &&
				(m.FinishedAt == nil || (m.Format == store.EnvMoveLegacy && m.FinishedAt.After(restored)))
		}) {
			continue
		}
		if e.PlacementID != "" {
			p, err := o.store.Placements.Get(ctx, e.PlacementID)
			if err != nil || (p.NodeID != "" && p.NodeID != ctl) {
				continue
			}
		}
		ts, err := o.store.Tiles.ListByEnv(ctx, e.ID)
		if err != nil {
			return n, err
		}
		var lost []Tile
		for _, t := range ts {
			if t.Kind == tile.Slice || tile.RunToCompletion(t.Kind) {
				continue // no containers; crons come back through the scheduler
			}
			ran, err := o.ranBeforeRestore(ctx, t)
			if err != nil {
				slog.Warn("restore: tile skipped", "tile", t.ID, "err", err)
			}
			if ran {
				lost = append(lost, t)
			}
		}
		if len(lost) == 0 {
			continue
		}
		_, notes, err := o.restoreThenDeploy(ctx, e.ID, lost)
		if err != nil {
			slog.Warn("restore: not all of the env was queued", "env", e.ID, "err", err)
			notes = append(notes, err.Error())
		}
		if len(notes) > 0 {
			slog.Warn("restore: volumes", "env", e.ID, "notes", strings.Join(notes, "; "))
			o.pmAudit(ctx, nil, auditEnvRestore, "env", e.ID, "after a panel restore: "+strings.Join(notes, "; "))
		}
		n += len(lost)
	}
	return n, nil
}

// ranBeforeRestore: the tile has no replica now and the newest finished job
// that started or stopped its containers started them.
// ponytail: scans the tile's newest 100 jobs; a tile with more runs or
// failures than that since its last deploy reads as never deployed.
func (o *Orchestrator) ranBeforeRestore(ctx context.Context, t Tile) (bool, error) {
	cs, err := o.tiles.Replicas(ctx, t)
	if err != nil || len(cs) > 0 {
		return false, err
	}
	js, err := o.jobRows.History(ctx, []string{t.ID}, 100)
	if err != nil {
		return false, err
	}
	for _, j := range js {
		if j.State != job.Done && (j.Kind != string(kindStop) || !job.Live(j.State)) { // a queued stop still counts
			continue
		}
		switch j.Kind {
		case string(kindStop):
			return false, nil
		case string(kindDeploy), string(kindPromote), string(kindEnvSync), string(kindStart), string(kindRestart):
			return true, nil
		}
	}
	return false, nil
}

// bootVolVerdicts runs before the jobs start. A write the last stop cut left
// its volume incomplete. After a panel restore so may a restore that was
// queued or running in the archive: it can have written since.
func (o *Orchestrator) bootVolVerdicts(ctx context.Context) error {
	s := o.store.Settings
	if _, err := os.Stat(filepath.Join(o.cfg.DataDir, installspec.RestoredMarker)); err == nil {
		js, err := o.jobRows.List(ctx, job.Queued, job.Waiting, job.Running)
		if err != nil {
			return err
		}
		for _, j := range js {
			if j.Kind != string(kindRestore) {
				continue
			}
			var p restoreJob
			if err := json.Unmarshal([]byte(j.Payload), &p); err != nil {
				return fmt.Errorf("restore job %s: %w", j.ID, err)
			}
			if _, err := setVolVerdict(ctx, s, p.TargetVolumeID, volVerdict{State: volIncomplete}); err != nil {
				return err
			}
		}
	}
	recs, err := s.ListPrefix(ctx, volVerdictKey)
	if err != nil {
		return err
	}
	for key := range recs {
		id := strings.TrimPrefix(key, volVerdictKey)
		r, _, err := getVolVerdict(ctx, s, id)
		switch {
		case errors.Is(err, errVolVerdict): // refuses its volume as it is
			slog.Warn("volumes: record left as it is", "volume", id, "err", err)
		case err != nil:
			return err
		case r.State == volWriting:
			if _, err := setVolVerdict(ctx, s, id, volVerdict{State: volIncomplete, Wipe: r.Wipe}); err != nil {
				return err
			}
		}
	}
	return nil
}
