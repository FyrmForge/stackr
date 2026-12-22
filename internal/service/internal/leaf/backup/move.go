package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// MoveTrigger records archive ownership when the backup run is allocated,
// before any upload or a later coordinator step can record the run ID.
func MoveTrigger(moveID string) string { return "move:" + moveID }

// MovePinned keeps move archives out of ordinary pruning and destination
// retargeting. A legacy manual release retains its previous behavior.
func MovePinned(r store.BackupRun) bool {
	return r.Kind == KindVolume && strings.HasPrefix(r.Trigger, "move:") && r.MoveReleasedAt == nil && r.MoveDeletedAt == nil
}

// MoveArchiveExpiring marks a run whose object deletion has started.
const MoveArchiveExpiring = "expiring"

// IsExactMoveArchive recognizes a single run key from the move backup writer.
func IsExactMoveArchive(r store.BackupRun, prefix string) bool {
	parts := strings.Split(prefix, "/")
	if len(parts) != 5 || parts[0] != "stackr" || parts[3] != "moves" ||
		r.Trigger != MoveTrigger(parts[4]) || !MovePinned(r) || (r.Status != Done && r.Status != MoveArchiveExpiring) ||
		r.FinishedAt == nil || r.SizeBytes <= 0 {
		return false
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, "\\\x00") {
			return false
		}
	}
	name, ok := strings.CutPrefix(r.ObjectKey, prefix+"/")
	return ok && path.Base(name) == name && !strings.ContainsAny(name, "\\\x00") &&
		r.ID != "" && strings.HasSuffix(name, "-"+r.ID+".tar.gz.age")
}

// MoveArchiveLocation identifies the object store, independently of its
// credentials. The local destination can change directories across boot.
func MoveArchiveLocation(d store.BackupDest) string {
	identity, _ := json.Marshal([4]string{d.Kind, d.Endpoint, d.Region, d.Bucket})
	digest := sha256.Sum256(identity)
	return hex.EncodeToString(digest[:])
}

// RemoveMoveArchiveObject serializes deletion with destination retargeting
// and uses only the exact verified object key. It keeps the run pinned and
// non-restorable until the caller records the completed deletion.
func (l *Leaf) RemoveMoveArchiveObject(ctx context.Context, id string, now time.Time, remove func(store.BackupDest, string) error) (bool, error) {
	l.moveMu.Lock()
	defer l.moveMu.Unlock()
	run, err := l.runs.Get(ctx, id)
	if err != nil {
		return false, err
	}
	if run.MoveDeletedAt != nil || run.MoveDeleteAfter == nil || now.Before(*run.MoveDeleteAfter) {
		return false, nil
	}
	if !IsExactMoveArchive(run, run.MoveExpiryPrefix) {
		return false, errs.Conflictf("The recorded temporary move archive could not be verified")
	}
	dest, err := l.dests.Get(ctx, run.DestID)
	if err != nil {
		return false, err
	}
	if run.MoveExpiryLocation != MoveArchiveLocation(dest) {
		return false, errs.Conflictf("The temporary move archive destination has changed")
	}
	// Both storage implementations can delete missing objects successfully.
	// Mark before calling storage so a successful deletion with a failed
	// database update can be retried without exposing a restore action.
	if run.Status == Done {
		if err := l.runs.SetMoveArchiveExpiring(ctx, id); err != nil {
			return false, err
		}
	}
	if err := remove(dest, run.ObjectKey); err != nil {
		return false, err
	}
	return true, nil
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
