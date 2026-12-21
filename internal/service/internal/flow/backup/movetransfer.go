package backup

import (
	"context"
	"io"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	bk "github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// MoveBackup supplies the explicitly selected source. Its fence check runs
// immediately before the cold tar, after probing the destination and pulling
// the tool image. The job holds the environment pause throughout.
type MoveBackup struct {
	MoveID, OrgID string
	Source        store.Volume
	Destination   store.BackupDest
	CheckStopped  func(context.Context) error
}

func (f *Flow) BackupForMove(ctx context.Context, in MoveBackup, log io.Writer) (store.BackupRun, error) {
	if in.MoveID == "" || in.MoveID == "." || in.MoveID == ".." || strings.ContainsAny(in.MoveID, "/\\") || in.OrgID == "" || in.Source.ID == "" || in.Source.NodeID == "" || in.CheckStopped == nil {
		return store.BackupRun{}, errs.Refusedf("The backup needs a move, pinned source node and source stop check")
	}
	if in.Source.InstanceID != nil || in.Source.FromInstance || in.Source.OrphanedAt != nil {
		return store.BackupRun{}, errs.Refusedf("This move cannot back up the data in volume %s", in.Source.Slug)
	}
	return f.Backup(ctx, Subject{Volume: in.Source}, Spec{
		Dest:         in.Destination,
		Prefix:       bk.MovePrefix(in.OrgID, in.Source.ID, in.MoveID),
		Mode:         bk.Stop,
		Held:         true,
		VerifyStored: true,
		moveID:       in.MoveID,
		beforeTar:    in.CheckStopped,
	}, log)
}

// MoveRestore writes one archive to a fresh move-owned volume on the target
// node. CheckTarget must recheck ownership and emptiness just before writing.
type MoveRestore struct {
	MoveID, RunID, DestinationID string
	Target                       store.Volume
	CheckTarget                  func(context.Context) error
}

// RestoreForMove shares normal restore's download, decryption, tar checks and
// untar. A fresh target has no state to back up and no holders to resume.
func (f *Flow) RestoreForMove(ctx context.Context, in MoveRestore, log io.Writer) error {
	v := in.Target
	if v.ID == "" || v.NodeID == "" || in.CheckTarget == nil || v.InstanceID != nil || v.FromInstance || v.OrphanedAt != nil {
		return errs.Refusedf("The restore needs a fresh move volume on the selected destination node")
	}
	if !f.claim(v.ID) {
		return errs.Conflictf("A backup or restore of %s is already running", v.Slug)
	}
	defer f.release(v.ID)
	plain, err := f.openMoveArchive(ctx, in.MoveID, in.RunID, v.ID, in.DestinationID)
	if err != nil {
		return err
	}
	defer drop(plain)
	if _, err := plain.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := f.Volumes.EnsureTool(ctx, v); err != nil {
		return err
	}
	if err := in.CheckTarget(ctx); err != nil {
		return err
	}
	logf(log, "restoring exact backup %s into %s on the destination\n", in.RunID, v.Slug)
	return f.Volumes.Untar(ctx, v, plain)
}
