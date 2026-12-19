package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	bk "github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// CheckMoveDestination probes the chosen archive destination before stopping
// the source. Test both access directions with the archive's encryption key.
// Local capacity can be checked here. Remote capacity is decided by the
// actual uploads, whose failure must leave the source intact.
func (f *Flow) CheckMoveDestination(ctx context.Context, dest store.BackupDest, sourceBytes uint64) (err error) {
	if dest.ID == "" || dest.ArchiveKey == "" || (dest.Kind != bk.Local && dest.Kind != bk.S3) || (dest.Kind == bk.Local && dest.Endpoint == "") {
		return errs.Refusedf("The move needs a configured backup destination and archive key")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	const sample = "stackr move destination check"
	var encrypted bytes.Buffer
	w, err := encrypt(&encrypted, dest.ArchiveKey, keyWorkFactor)
	if err != nil {
		return errs.Refusedf("The backup destination's archive key cannot encrypt a move backup")
	}
	if _, err := io.WriteString(w, sample); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	objects := open(dest)
	key := "stackr/.move-probe-" + uuid.NewString()
	if err := objects.Put(ctx, key, &encrypted); err != nil {
		return errs.Refusedf("The move backup destination could not write a test archive")
	}
	defer func() {
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if objects.Delete(clean, key) != nil {
			err = errors.Join(err, errs.Refusedf("The move backup destination could not remove the test archive"))
		}
	}()
	r, err := objects.Get(ctx, key)
	if err != nil {
		return errs.Refusedf("The move backup destination could not read a test archive")
	}
	defer func() { _ = r.Close() }()
	plain, err := decrypt(r, dest.ArchiveKey)
	if err != nil {
		return errs.Refusedf("The move backup destination could not decrypt a test archive")
	}
	data, err := io.ReadAll(io.LimitReader(plain, int64(len(sample)+1)))
	if err != nil || string(data) != sample {
		return errs.Refusedf("The move backup destination returned a damaged test archive")
	}
	if dest.Kind == bk.Local {
		var fs syscall.Statfs_t
		if err := syscall.Statfs(dest.Endpoint, &fs); err != nil {
			return fmt.Errorf("checking space on the move backup destination: %w", err)
		}
		if fs.Bavail*uint64(fs.Bsize) < sourceBytes {
			return errs.Refusedf("There is not enough space on the local move backup destination")
		}
	}
	return nil
}

// VerifyMoveArchive reads and verifies the exact tar archive before any
// restore target changes. The move must keep this run pinned until recovery
// is complete. Restore verifies the archive again before touching a volume.
func (f *Flow) VerifyMoveArchive(ctx context.Context, moveID, runID, sourceVolumeID, destID string) error {
	plain, err := f.openMoveArchive(ctx, moveID, runID, sourceVolumeID, destID)
	if err != nil {
		return err
	}
	drop(plain)
	return nil
}

func (f *Flow) openMoveArchive(ctx context.Context, moveID, runID, sourceVolumeID, destID string) (*os.File, error) {
	if moveID == "" || runID == "" || sourceVolumeID == "" || destID == "" {
		return nil, errs.Refusedf("The move needs a recorded backup, source volume and destination")
	}
	run, err := f.Backups.Restorable(ctx, runID, sourceVolumeID)
	if err != nil {
		return nil, err
	}
	if run.DestID != destID || run.Kind != bk.KindVolume || run.Trigger != bk.MoveTrigger(moveID) || run.FinishedAt == nil || run.SizeBytes <= 0 || !strings.HasSuffix(run.ObjectKey, ".tar.gz.age") {
		return nil, errs.Refusedf("The recorded run is not a finished volume archive for this move and backup destination")
	}
	dest, err := f.Backups.Get(ctx, destID)
	if err != nil {
		return nil, err
	}
	plain, err := f.fetch(ctx, dest, run.ObjectKey, sourceVolumeID)
	if err != nil {
		return nil, fmt.Errorf("read move backup %s: %w", run.ID, err)
	}
	if err := verify(plain, true); err != nil {
		drop(plain)
		return nil, fmt.Errorf("verify move backup %s: %w", run.ID, err)
	}
	return plain, nil
}
