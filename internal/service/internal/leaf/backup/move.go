package backup

import (
	"context"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// MoveTrigger records archive ownership when the backup run is allocated,
// before any upload or a later coordinator step can record the run ID.
func MoveTrigger(moveID string) string { return "move:" + moveID }

// MovePinned reserves move backups for recovery. They stay pinned until a
// separate cleanup decision allows their release.
func MovePinned(r store.BackupRun) bool {
	return r.Kind == KindVolume && strings.HasPrefix(r.Trigger, "move:") && r.MoveReleasedAt == nil
}

// ReleaseMoveArchive records the end of one archive's move protection.
func (l *Leaf) ReleaseMoveArchive(ctx context.Context, run store.BackupRun, at time.Time) error {
	if !MovePinned(run) || run.Status != Done || run.FinishedAt == nil || run.ObjectKey == "" {
		return errs.Conflictf("The archive can no longer be released.")
	}
	return l.runs.SetMoveReleasedAt(ctx, run.ID, at)
}

func MovePrefix(orgID, volumeID, moveID string) string {
	return "stackr/" + orgID + "/" + volumeID + "/moves/" + moveID
}

func (l *Leaf) StartMove(ctx context.Context, volumeID, moveID string, dest store.BackupDest) (store.BackupRun, error) {
	l.moveMu.Lock()
	defer l.moveMu.Unlock()
	current, err := l.dests.Get(ctx, dest.ID)
	if err != nil {
		return store.BackupRun{}, err
	}
	if !sameArchiveLocation(current, dest) {
		return store.BackupRun{}, errs.Conflictf("The move backup destination changed before its archive was reserved")
	}
	return l.Start(ctx, KindVolume, &volumeID, nil, dest.ID, MoveTrigger(moveID))
}

func sameArchiveLocation(a, b store.BackupDest) bool {
	return a.Kind == b.Kind && a.Endpoint == b.Endpoint && a.Region == b.Region && a.Bucket == b.Bucket && a.ArchiveKey == b.ArchiveKey
}
