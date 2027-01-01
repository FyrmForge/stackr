// Package backup runs volume backups and restores and the panel
// self-backup. Archives are gzip, then age. A pause or stop backup spools to
// a local scratch file and uploads after: the frozen container waits only for
// the local tar. A live backup and a database dump stream straight into the
// upload without scratch space. A restore downloads a file to verify and
// replay. A safety backup verifies its stored copy before the caller can
// delete or overwrite the source.
package backup

import (
	"archive/tar"
	"bufio"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"filippo.io/age"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/errs"
	bk "github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/s3"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type Flow struct {
	Backups *bk.Leaf
	Volumes *volume.Leaf
	Tiles   *tile.Leaf
	Scratch string // spool dir, e.g. <data>/backups/scratch
	// ProbeLimit bounds a destination check; zero is a minute.
	ProbeLimit time.Duration
	// PruneHold is when the panel was last restored from an archive (zero =
	// never). Until a prefix has had one good backup after it, the first
	// backup under that prefix prunes nothing: the restored schedules may be
	// backing up volumes that came back empty, and newest-N would push the
	// good archives out.
	PruneHold func(ctx context.Context) time.Time
	// HalfWritten says the volume was half written at t: a good backup taken
	// then prunes nothing.
	HalfWritten func(ctx context.Context, volumeID string, t time.Time) (bool, error)

	mu      sync.Mutex
	running map[string]bool // volume id → claimed
	holds   map[string]int  // archive root → restores reading it (Hold)
}

// Subject is one volume as the caller resolved it: who holds it open (to
// pause or stop) and, for an engine that dumps, the argv and where to run it.
type Subject struct {
	Volume  store.Volume
	Holders []store.Tile // tiles whose replicas mount the volume
	Engine  store.Tile   // the operated tile Dump and Load exec in
	Dump    []string     // nil = tar the volume
	Load    []string     // restore argv, reads the dump on stdin
	// Consumers are the tiles that hold connections to the instance (the
	// bound ones); a dump restore stops them for the wipe and load.
	Consumers []store.Tile
	// Marker is the first line of the engine's whole-instance dump, "" = none.
	Marker string
	// Base marks Dump as a physical base backup (point-in-time recovery): a
	// gzipped tar the engine already compresses, stored as-is under the
	// archive's base/ prefix. WalStart is the argv whose stdout names the
	// WAL segment current when it starts, kept on the run row.
	Base     bool
	WalStart []string
	// WalStop is the same for the moment the base finished; the run row
	// keeps it, and the base restores only once shipped WAL reaches it.
	WalStop []string
	// Image is the saved image a base of a recipe-built instance needs; nil
	// for every other subject.
	Image *Image
	// StopOnly is an imported engine's volume: it is only ever tarred with
	// its holders stopped.
	StopOnly bool
	// Lock is the instance's lock, held while its engine is stopped; SlotMap
	// reads which slice holds each slot, to save on the run. nil = neither.
	Lock    sync.Locker
	SlotMap func(context.Context) (string, error)
	// Stopping saves, before a stop mode backup stops the holders, that they
	// are to be started again; started clears it once they run. nil = none.
	Stopping func(context.Context) (started func(), err error)
}

// Image is the image a base backup saves beside the base, so a restore needs
// no registry copy.
type Image struct {
	Key  string                // bk.ImageKey, under the instance's PITR root
	Save func(io.Writer) error // writes the image as docker save does
}

func (s Subject) dumps() bool { return len(s.Dump) > 0 }

// Spec is one backup: where it goes and how it is kept.
type Spec struct {
	Dest       store.BackupDest
	Prefix     string  // from leaf/backup Prefix/OrphanPrefix, never a caller's
	ScheduleID *string // nil = manual, pre-restore or orphan
	Trigger    string  // schedule | manual | pre-restore | orphan
	Mode       string  // pause | stop | live; ignored when the subject dumps
	Keep       int
	// PITRDays is the recovery window a base backup keeps (Base subjects).
	PITRDays int
	// Held: the caller already stopped every holder (a node backup or
	// remove), so a live copy is not torn and the log says so.
	Held bool
	// VerifyStored gates destructive callers on reading the archive back.
	VerifyStored bool
	// GroupID ties the run to a node backup group. A group run may name a
	// volume with no row (empty ID); its archive is named by the Docker volume.
	GroupID   string
	moveID    string
	beforeTar func(context.Context) error
}

// Backup claims the volume, writes one archive and prunes the schedule's
// prefix. The run row records the outcome either way.
func (f *Flow) Backup(ctx context.Context, s Subject, sp Spec, log io.Writer) (store.BackupRun, error) {
	key := cmp.Or(s.Volume.ID, s.Volume.Name)
	if !f.claim(key) {
		return store.BackupRun{}, errs.Conflictf("a backup or restore of %s is already running", s.Volume.Slug)
	}
	defer f.release(key)
	return f.backup(ctx, s, sp, log)
}

func (f *Flow) backup(ctx context.Context, s Subject, sp Spec, log io.Writer) (store.BackupRun, error) {
	var volumeID, groupID *string
	if s.Volume.ID != "" {
		volumeID = &s.Volume.ID
	}
	if sp.GroupID != "" {
		groupID = &sp.GroupID
	}
	var r store.BackupRun
	var err error
	if s.StopOnly && !sp.Held && sp.Mode != bk.Stop {
		return r, errs.Refusedf("%s runs an imported engine, so its backup has to stop it.", s.Volume.Slug)
	}
	if sp.moveID != "" {
		r, err = f.Backups.StartMove(ctx, s.Volume.ID, sp.moveID, sp.Dest)
	} else {
		r, err = f.Backups.StartIn(ctx, bk.KindVolume, volumeID, sp.ScheduleID, sp.Dest.ID, sp.Trigger, groupID)
	}
	if err != nil {
		return r, err
	}
	// A remote destination that is down (or accepts and never answers) is
	// known now, with its cause, before the WAL position is read, an image is
	// copied or anything is paused or dumped. The run is recorded failed.
	if err := f.ProbeDest(ctx, sp.Dest); err != nil {
		err = fmt.Errorf("destination check: %w", err)
		r, _ = f.Backups.Finish(ctx, r, "", 0, err)
		return r, err
	}
	walStart := ""
	if s.Base && len(s.WalStart) > 0 {
		var err error
		if walStart, err = f.walSegment(ctx, s.Engine, s.WalStart); err == nil {
			r, err = f.Backups.SetWalStart(ctx, r, walStart)
		}
		if err != nil {
			r, _ = f.Backups.Finish(ctx, r, "", 0, err)
			return r, err
		}
	}
	var key string
	var size int64
	var stuck error
	var slots string
	var digest hash.Hash
	if sp.VerifyStored {
		digest = sha256.New()
	}
	if s.Base && s.Image != nil {
		// Before the base, but never in its way: a base without its image
		// still restores, the image is then rebuilt from its pins.
		if ierr := f.saveImage(ctx, sp.Dest, s.Image.Key, s.Image.Save, log); ierr != nil {
			logf(log, "warning: %v; the base is kept without it\n", ierr)
		} else {
			r.ImageKey = s.Image.Key
		}
	}
	if err == nil {
		key, size, err = f.write(ctx, s, sp, r.ID, walStart, log, &stuck, &slots, digest)
		r.SlotMap = slots // Finish writes the row
	}
	if err == nil && s.Base && len(s.WalStop) > 0 {
		var stop string
		if stop, err = f.walSegment(ctx, s.Engine, s.WalStop); err == nil {
			r.WalStop = &stop // Finish writes the row
		}
	}
	if err == nil && digest != nil {
		logf(log, "checking stored archive %s\n", key)
		if verr := verifyStoredArchive(ctx, open(sp.Dest), key, sp.Dest.ArchiveKey, size, digest.Sum(nil), !s.dumps() || s.Base); verr != nil {
			where := cmp.Or(sp.Dest.Name, sp.Dest.ID)
			err = &storedVerificationError{fmt.Errorf("verify backup of %s at %s: %w", s.Volume.Slug, where, verr)}
		}
	}
	// The advisory is never the run's error when the archive is good: the run
	// stays done and restorable. Every return below carries it.
	if err != nil {
		err = errors.Join(err, pausedErr(s, "", stuck))
	}
	if r, ferr := f.Backups.Finish(ctx, r, key, size, err); ferr != nil || err != nil {
		if err == nil {
			err = pausedErr(s, "", stuck)
		}
		return r, errors.Join(err, ferr)
	}
	if s.Base {
		// Window retention, never count: the archive's WAL sits beside it. A
		// failed base never reaches here, so a broken schedule cannot eat
		// the archive.
		if f.pruneHeld(ctx, sp.Prefix, r) {
			logf(log, "not pruning yet: a half restored volume, or the first backup since a panel restore\n")
		} else if n, err := f.PruneWindow(ctx, sp.Dest, path.Dir(sp.Prefix), sp.PITRDays, time.Now(), log); err != nil {
			logf(log, "pruning the archive: %v\n", err)
		} else if n > 0 {
			logf(log, "pruned %d old object(s)\n", n)
		}
		if s.Image != nil && !f.held(path.Dir(sp.Prefix)) {
			f.pruneImages(ctx, sp.Dest, s.Image.Key, log)
		}
		return f.stuckResult(ctx, r.ID, s, stuck)
	}
	// Never on the pre-restore run: it is the newest under the prefix, and
	// pruning to keep could delete the very archive about to be restored.
	if sp.moveID != "" {
		return f.stuckResult(ctx, r.ID, s, stuck)
	}
	if sp.Trigger != bk.PreRestore && f.pruneHeld(ctx, sp.Prefix, r) {
		logf(log, "not pruning yet: a half restored volume, or the first backup since a panel restore\n")
	} else if sp.Trigger != bk.PreRestore {
		var protect []string
		if digest != nil {
			protect = []string{key}
		}
		if gone := f.Backups.Prune(ctx, open(sp.Dest), sp.Prefix, sp.Keep, protect...); len(gone) > 0 {
			logf(log, "pruned %d old archive(s)\n", len(gone))
		}
	}
	return f.stuckResult(ctx, r.ID, s, stuck)
}

// stuckResult is the finished run, with an error when an unpause failed: the
// run stays done and restorable, the job still ends failed and says so, and a
// failed read of the run does not hide it.
func (f *Flow) stuckResult(ctx context.Context, runID string, s Subject, stuck error) (store.BackupRun, error) {
	r, err := f.Backups.GetRun(ctx, runID)
	if err != nil {
		return r, errors.Join(err, pausedErr(s, "", stuck))
	}
	if stuck == nil {
		return r, nil
	}
	e := &SavedPausedError{error: pausedErr(s, "the backup is saved, but ", stuck)}
	var down *tile.NotStartedError
	if errors.As(stuck, &down) {
		e.Names = down.NotStarted()
		return r, e
	}
	for _, t := range s.Holders {
		e.Names = append(e.Names, t.Slug)
	}
	return r, e
}

// SavedPausedError is a good archive whose app could not be unpaused, or
// started again after a stop: the run is done and restorable, only the app is
// left to look at. A failed run's advisory is never this type.
type SavedPausedError struct {
	error
	Names []string // the holders that may still be paused or stopped
}

func (e *SavedPausedError) Unwrap() error { return e.error }

// pausedErr is the advisory that stuck left a holder paused; nil for no stuck.
func pausedErr(s Subject, prefix string, stuck error) error {
	if stuck == nil {
		return nil
	}
	var down *tile.NotStartedError
	if errors.As(stuck, &down) { // names its tiles itself
		return fmt.Errorf("%s%w", prefix, down)
	}
	var names []string
	for _, t := range s.Holders {
		names = append(names, t.Slug)
	}
	return fmt.Errorf("%s%s may still be paused: %w", prefix, strings.Join(names, ", "), stuck)
}

// walSegment runs argv (a psql query) in the engine and returns the WAL
// segment name it prints.
func (f *Flow) walSegment(ctx context.Context, t store.Tile, argv []string) (string, error) {
	out, err := f.run(ctx, t, argv)
	seg := strings.TrimSpace(out)
	if err == nil && bk.Segment(seg) == "" {
		err = errors.New("the WAL position did not read as a segment name")
	}
	return seg, err
}

func (f *Flow) pruneHeld(ctx context.Context, prefix string, r store.BackupRun) bool {
	if f.HalfWritten != nil && r.VolumeID != nil {
		if half, err := f.HalfWritten(ctx, *r.VolumeID, r.CreatedAt); half || err != nil {
			return true
		}
	}
	if f.PruneHold == nil {
		return false
	}
	since := f.PruneHold(ctx)
	return !since.IsZero() && f.Backups.FirstSince(ctx, prefix, since, r.ID)
}

// write produces the archive and uploads it: streamed for a live copy or a
// dump, spooled first otherwise (see the package comment).
// stuck gets the error of an unpause that failed: the archive is still good.
func (f *Flow) write(ctx context.Context, s Subject, sp Spec, runID, walStart string, log io.Writer, stuck *error, slots *string, digest io.Writer) (string, int64, error) {
	name, ext := s.Volume.Slug, ".tar.gz.age"
	if sp.GroupID != "" {
		name = s.Volume.Name // unique on the node; slugs repeat across envs
	}
	stream := s.dumps() || sp.Mode == bk.Live || sp.moveID != ""
	if s.dumps() {
		ext = ".sql.gz.age"
		if s.Base {
			ext = ".tar.gz.age"
		}
	} else if !stream {
		if err := f.checkSpace(ctx, s.Volume); err != nil {
			return "", 0, err
		}
	}
	if s.Base && walStart != "" {
		name = walStart + "-" + name // the archive says where its WAL starts, run rows or not
	}
	now := time.Now()
	if sp.moveID != "" {
		name += "-" + runID // two attempts in a second must keep distinct archives
	} else if digest != nil {
		// Keep attempts distinct and in retention order within the same second.
		name += fmt.Sprintf("-%09d-%s", now.Nanosecond(), runID)
	}
	key := bk.ObjectKey(sp.Prefix, name+ext, now)
	produce := func(ctx context.Context, w io.Writer) error {
		if digest != nil {
			w = io.MultiWriter(w, digest)
		}
		enc, err := encrypt(w, sp.Dest.ArchiveKey, keyWorkFactor)
		if err != nil {
			return err
		}
		if s.dumps() {
			err = f.dump(ctx, s, enc, log)
		} else {
			err = f.tar(ctx, s, sp, enc, log, stuck, slots)
		}
		if err == nil {
			err = enc.Close()
		}
		return err
	}
	if stream {
		logf(log, "uploading %s while it is read\n", key)
		size, err := f.stream(ctx, classed{open(sp.Dest), sp.Dest}, key, produce)
		return key, size, err
	}
	spool, err := f.spool(cmp.Or(s.Volume.ID, "group"))
	if err != nil {
		return "", 0, err
	}
	defer drop(spool)
	if err := produce(ctx, spool); err != nil {
		return "", 0, err
	}
	size, err := spool.Seek(0, io.SeekCurrent)
	if err != nil {
		return "", 0, err
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return "", 0, err
	}
	logf(log, "uploading %s (%d bytes)\n", key, size)
	if err := (classed{open(sp.Dest), sp.Dest}).Put(ctx, key, spool); err != nil {
		return "", 0, fmt.Errorf("upload: %w", err)
	}
	return key, size, nil
}

// stream runs produce into a pipe the destination reads, counting the bytes.
// Either side failing stops the other, and the destination discards a partial
// object. The side that failed first is at fault: a producer that failed
// before Put returned owns the error (unless it only met the pipe the
// transport closed), else the destination does, whatever the producer says
// after Put's failure cancelled it. A producer error is never reported as a
// destination error, even when Put wraps it.
func (f *Flow) stream(ctx context.Context, d s3.Destination, key string, produce func(context.Context, io.Writer) error) (int64, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	cw := &countWriter{w: pw}
	failed := make(chan struct{}) // closed when the producer fails
	done := make(chan error, 1)
	go func() {
		err := produce(ctx, cw)
		if err != nil {
			close(failed) // before the pipe closes, so Put's failure on it sees this
		}
		_ = pw.CloseWithError(err) // nil = EOF
		done <- err
	}()
	putErr := d.Put(ctx, key, pr)
	producerFirst := false
	select {
	case <-failed:
		producerFirst = true
	default:
	}
	_ = pr.CloseWithError(putErr) // a Put that stopped early must not strand produce
	if putErr != nil {
		cancel()
	}
	perr := <-done
	switch {
	case perr != nil && putErr == nil:
		return 0, perr
	case perr != nil && producerFirst && !errors.Is(perr, io.ErrClosedPipe):
		return 0, perr
	case putErr != nil:
		return 0, fmt.Errorf("upload: %w", putErr)
	}
	return cw.n, nil
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// dump gzips the engine's dump from the running instance into w. wait runs
// on every path: it reaps the exec and reports a dump that died halfway.
func (f *Flow) dump(ctx context.Context, s Subject, w io.Writer, log io.Writer) error {
	logf(log, "dumping %s\n", s.Engine.Slug)
	out, wait, err := f.Tiles.Stream(ctx, s.Engine, s.Dump, nil)
	if err != nil {
		return err
	}
	if s.Base { // already gzipped by the engine
		if _, err := io.Copy(w, out); err != nil {
			_ = wait()
			return err
		}
		return wait()
	}
	gz := gzip.NewWriter(w)
	if _, err := io.Copy(gz, out); err != nil {
		_ = wait()
		return err
	}
	if err := gz.Close(); err != nil {
		_ = wait()
		return err
	}
	return wait()
}

// tar freezes the holders by mode and tars the volume (the helper gzips).
func (f *Flow) tar(ctx context.Context, s Subject, sp Spec, w io.Writer, log io.Writer, stuck *error, slots *string) error {
	// Before the freeze: a pull inside the pause window is downtime.
	if err := f.Volumes.EnsureTool(ctx, s.Volume); err != nil {
		return err
	}
	if sp.beforeTar != nil {
		if err := sp.beforeTar(ctx); err != nil {
			return err
		}
	}
	// The instance's lock is taken before the stop, so no action is cut off,
	// and held until the engine is started again.
	unlock := func() {}
	if s.Lock != nil {
		s.Lock.Lock()
		unlock = sync.OnceFunc(s.Lock.Unlock)
	}
	defer unlock() // registered first, so it runs after the resume below
	switch {
	case sp.Held:
		logf(log, "copying %s (its tiles are stopped)\n", cmp.Or(s.Volume.Slug, s.Volume.Name))
	case sp.Mode == bk.Live:
		logf(log, "copying %s live (a torn copy is possible)\n", s.Volume.Slug)
	case sp.Mode == bk.Stop:
		logf(log, "stopping holders of %s\n", s.Volume.Slug)
		started := func() {}
		if s.Stopping != nil {
			var err error
			if started, err = s.Stopping(ctx); err != nil {
				return err
			}
		}
		// a failed or cut off stop keeps the mark: it may have gone through
		resume, err := f.Tiles.QuiesceChecked(ctx, s.Holders)
		if err != nil {
			return err
		}
		defer func() {
			if rerr := resume(); rerr != nil { // the app is down: the job must say so
				*stuck = rerr
				return
			}
			started()
		}()
	default:
		logf(log, "pausing holders of %s\n", s.Volume.Slug)
		thaw, ferr := f.Tiles.Freeze(ctx, s.Holders)
		if ferr != nil {
			return ferr
		}
		defer func() {
			if terr := thaw(); terr != nil { // the app may stay paused: the job must say so
				*stuck = terr
			}
		}()
	}
	if s.SlotMap != nil {
		m, err := s.SlotMap(ctx)
		if err != nil {
			return err
		}
		*slots = m
	}
	return f.Volumes.Tar(ctx, s.Volume, w, sp.Mode == bk.Live && !s.StopOnly)
}

// Restore is the input of a restore job: a run and where it lands. The
// target may be another volume of the same kind (cross-volume restore).
type Restore struct {
	RunID, SourceVolumeID string
	Target                Subject
	Pre                   Spec // the pre-restore backup of the target
	// Cluster vets a whole-instance dump (first line Target.Marker) before
	// anything is touched; its error ends the restore. nil = no check.
	Cluster func(ctx context.Context) error
	// Swap marks the point of no return (the wipe): a Stop after it is
	// refused, a Stop before it ends the restore with nothing touched. An
	// error means a newer job took over; the restore ends untouched. nil = none.
	Swap func() error
	// Half saves that the volume is half written (true), has good data again
	// (false), or was rolled back to what it was (nil). It must outlive the
	// process. A nil func saves nothing.
	Half func(*bool) error
	// TargetHalf: the target is half written already, so the backup taken
	// before is no way back.
	TargetHalf bool
	// SourceHalf: the run holds half written data, so nothing is started on it.
	SourceHalf bool
	// After runs once the holders are started again; back is the run that
	// puts the data back. Its error fails the restore. nil = none.
	After func(back string) error
}

// StoppedError is a restore that failed after it began to write: the tiles
// stay stopped, and Run (the pre-restore backup) is the way back.
type StoppedError struct {
	Tiles []string // slugs
	Run   string
	Err   error
}

func (e *StoppedError) Error() string { return e.advice() + " Cause: " + e.Err.Error() }

func (e *StoppedError) Unwrap() error { return e.Err }

func (e *StoppedError) advice() string {
	s := "The restore failed part way. Restore again from run " + e.Run
	if e.Run == "" { // the source and what was there are both incomplete
		s = "The restore failed part way. Restore an older backup"
	}
	if len(e.Tiles) == 0 {
		return s + "."
	}
	names := strings.Join(e.Tiles, ", ")
	return names + " stays stopped. " + s + ", then start " + names + "."
}

// stopped also logs the way back: a cancelled or capped job keeps no error text.
func stopped(ts []store.Tile, run string, err error, log io.Writer) error {
	e := &StoppedError{Run: run, Err: err}
	for _, t := range ts {
		e.Tiles = append(e.Tiles, t.Slug)
	}
	logf(log, "%s\n", e.advice())
	return e
}

// staysStopped logs why a restore of incomplete data started nothing again.
func staysStopped(ts []store.Tile, log io.Writer) {
	names := make([]string, len(ts))
	for i, t := range ts {
		names[i] = t.Slug
	}
	if n := strings.Join(names, ", "); n != "" {
		logf(log, "%s stays stopped: this backup holds incomplete data. Restore an older backup before you start %s.\n", n, n)
		return
	}
	logf(log, "This backup holds incomplete data. Restore an older backup.\n")
}

// Restore, in the order that makes every recoverable failure come first:
// claim the target, check the run, download, verify (and, for a
// whole-instance dump, vet it), back the target up (the way back), then
// stop, wipe and untar (or load the dump), start. A restore that fails after
// the wipe starts nothing (StoppedError).
func (f *Flow) Restore(ctx context.Context, in Restore, log io.Writer) (err error) {
	t := in.Target
	if !f.claim(t.Volume.ID) {
		return errs.Conflictf("a backup or restore of %s is already running", t.Volume.Slug)
	}
	defer f.release(t.Volume.ID)
	r, err := f.Backups.Restorable(ctx, in.RunID, in.SourceVolumeID)
	if err != nil {
		return err
	}
	if strings.HasSuffix(r.ObjectKey, ".sql.gz.age") != t.dumps() {
		return errs.Refusedf("that backup is not the same kind as %s", t.Volume.Slug)
	}
	dest, err := f.Backups.Get(ctx, r.DestID)
	if err != nil {
		return err
	}
	logf(log, "downloading %s\n", r.ObjectKey)
	plain, err := f.fetch(ctx, dest, r.ObjectKey, t.Volume.ID)
	if err != nil {
		return err
	}
	defer drop(plain)
	if err := verify(plain, !t.dumps()); err != nil {
		return fmt.Errorf("archive check (nothing was touched): %w", err)
	}
	if t.dumps() && t.Marker != "" && in.Cluster != nil {
		whole, err := startsWith(plain, t.Marker)
		if err != nil {
			return fmt.Errorf("archive check (nothing was touched): %w", err)
		}
		if whole {
			if err := in.Cluster(ctx); err != nil {
				return err
			}
		}
	}
	pre := in.Pre
	pre.Trigger, pre.ScheduleID = bk.PreRestore, nil
	pre.VerifyStored = true
	if t.StopOnly {
		pre.Mode = bk.Stop
	}
	logf(log, "backing up %s before the restore\n", t.Volume.Slug)
	preRun, err := f.backup(ctx, t, pre, log)
	if err != nil {
		return fmt.Errorf("pre-restore backup (nothing was touched): %w", err)
	}
	// Only after a good restore: a failed one may be retried from a run in
	// the same prefix, and pre-restore runs never prune themselves.
	defer func() {
		if err == nil && pre.Keep > 0 && !in.SourceHalf && !in.TargetHalf {
			f.Backups.Prune(ctx, open(pre.Dest), pre.Prefix, pre.Keep, preRun.ObjectKey)
		}
	}()
	if _, err := plain.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if in.Swap != nil {
		if err := in.Swap(); err != nil {
			return err
		}
	}
	half := in.Half
	if half == nil {
		half = func(*bool) error { return nil }
	}
	back := preRun.ID // the run a failure says to restore
	if in.TargetHalf {
		back = in.RunID
		if in.SourceHalf {
			back = ""
		}
	}
	if t.dumps() {
		return f.restoreDump(ctx, t, plain, pre.Dest, preRun, back, in.SourceHalf, half, log)
	}
	logf(log, "stopping holders of %s\n", t.Volume.Slug)
	resume, err := f.Tiles.QuiesceChecked(ctx, t.Holders)
	if err != nil {
		return err
	}
	logf(log, "restoring into %s\n", t.Volume.Slug)
	// no defer: an app must never start on a half unpacked volume
	if err := half(&writing); err != nil {
		return errors.Join(err, resume())
	}
	if err := f.Volumes.Untar(ctx, t.Volume, plain); err != nil {
		return stopped(t.Holders, back, err, log)
	}
	whole(half, &written, log)
	if in.SourceHalf {
		staysStopped(t.Holders, log)
		return nil
	}
	if err := resume(); err != nil {
		return fmt.Errorf("the data is restored, but %w", err)
	}
	if in.After != nil {
		return in.After(back)
	}
	return nil
}

// restoreDump loads the dump with the instance's consumers stopped: an app
// writing while the load runs breaks it after the wipe (duplicate keys, a
// primary key never built). They start again only after a good load or a good
// rollback.
func (f *Flow) restoreDump(
	ctx context.Context,
	t Subject,
	plain io.Reader,
	d store.BackupDest,
	preRun store.BackupRun,
	back string,
	sourceHalf bool,
	half func(*bool) error,
	log io.Writer,
) error {
	resume := func() error { return nil }
	if len(t.Consumers) > 0 {
		logf(log, "stopping the tiles that use %s\n", t.Engine.Slug)
		r, err := f.Tiles.QuiesceChecked(ctx, t.Consumers)
		if err != nil {
			return err
		}
		resume = r
	}
	if err := half(&writing); err != nil {
		return errors.Join(err, resume())
	}
	if err := f.load(ctx, t, plain, log); err != nil {
		// a failed load leaves the instance wiped: put the pre-restore state back
		logf(log, "the load failed, rolling back to run %s\n", preRun.ID)
		if rerr := f.rollback(ctx, t, d, preRun, log); rerr != nil {
			err = fmt.Errorf("%w (the instance may be half restored and the rollback failed too: %v; restore it from a good backup)", err, rerr)
			return stopped(t.Consumers, back, err, log)
		}
		whole(half, nil, log)
		err = fmt.Errorf("%w (rolled back to the state before the restore, run %s)", err, preRun.ID)
		return errors.Join(err, resume())
	}
	whole(half, &written, log)
	if sourceHalf {
		staysStopped(t.Consumers, log)
		return nil
	}
	if err := resume(); err != nil {
		return fmt.Errorf("the data is restored, but %w", err)
	}
	return nil
}

var writing, written = true, false // what Half is told

// whole takes the half written mark away. A mark that stays only refuses more.
func whole(half func(*bool) error, to *bool, log io.Writer) {
	if err := half(to); err != nil {
		logf(log, "warning: the volume stays marked as half restored: %v\n", err)
	}
}

// rollback loads the pre-restore dump back over a half-loaded instance.
func (f *Flow) rollback(ctx context.Context, t Subject, d store.BackupDest, pre store.BackupRun, log io.Writer) error {
	plain, err := f.fetch(ctx, d, pre.ObjectKey, t.Volume.ID)
	if err != nil {
		return err
	}
	defer drop(plain)
	if err := verify(plain, false); err != nil {
		return fmt.Errorf("pre-restore archive check: %w", err)
	}
	if _, err := plain.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return f.load(ctx, t, plain, log)
}

// load streams the dump into the engine.
func (f *Flow) load(ctx context.Context, t Subject, plain io.Reader, log io.Writer) error {
	gz, err := gzip.NewReader(plain)
	if err != nil {
		return err
	}
	logf(log, "loading the dump into %s\n", t.Engine.Slug)
	out, wait, err := f.Tiles.Stream(ctx, t.Engine, t.Load, gz)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, out)
	return wait()
}

// startsWith reports whether the gzipped dump in f opens with line.
func startsWith(f *os.File, line string) (bool, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		return false, err
	}
	first, err := bufio.NewReader(gz).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	return strings.TrimSpace(first) == line, nil
}

// fetch downloads and decrypts an archive into a spool file.
func (f *Flow) fetch(ctx context.Context, d store.BackupDest, key, id string) (*os.File, error) {
	obj, err := open(d).Get(ctx, key)
	if err != nil {
		return nil, err
	}
	plain, err := decrypt(archiveReader{ctx, obj}, d.ArchiveKey)
	if err != nil {
		return nil, errors.Join(err, obj.Close())
	}
	spool, err := f.spool(id + "-restore")
	if err != nil {
		return nil, errors.Join(err, obj.Close())
	}
	room := f.scratchRoom()
	n, err := io.Copy(spool, io.LimitReader(plain, room+1))
	if err := errors.Join(err, obj.Close(), ctx.Err()); err != nil {
		drop(spool)
		return nil, fmt.Errorf("download: %w", err)
	}
	if n > room {
		drop(spool)
		return nil, fmt.Errorf("download: the archive is larger than the %d bytes the scratch space can spare", room)
	}
	return spool, nil
}

// scratchReserve is what a restore download leaves free on the scratch
// disk, which the panel's database and other orgs' apps share.
const scratchReserve = 2 << 30

// scratchRoom is how much a download may write to the scratch disk: its
// free space less scratchReserve. ponytail: one restore at a time sees the
// same free space; per-org disk quotas are the real cap.
func (f *Flow) scratchRoom() int64 {
	var st syscall.Statfs_t
	if syscall.Statfs(f.Scratch, &st) != nil {
		return math.MaxInt64 - 1 // unknown: the copy fails on a full disk anyway
	}
	free := int64(st.Bavail) * int64(st.Bsize)
	return max(free-scratchReserve, 0)
}

// verify reads the archive end to end: a gzip stream, and for a volume a
// tar whose headers all parse. A truncated download fails here.
func verify(f *os.File, isTar bool) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return verifyArchive(f, isTar, maxDumpVerify)
}

// offBox is the destination the volume's scheduled backups last went to when
// that is not the local disk (its schedules are gone by now, its runs are
// not); ok is false when there is none.
func (f *Flow) offBox(ctx context.Context, v store.Volume) (store.BackupDest, bool) {
	rs, _ := f.Backups.Runs(ctx, v.ID)
	for _, r := range rs {
		if r.Trigger == "schedule" && r.Status == bk.Done {
			d, err := f.Backups.Get(ctx, r.DestID)
			return d, err == nil && d.Kind != bk.Local
		}
	}
	return store.BackupDest{}, false
}

// Orphans deletes an expired orphan with data only after its final archive
// is verified. Use its former scheduled destination if off-box, with dest
// as a fallback for upload failure. A volume whose backup fails stays for
// the next run.
func (f *Flow) Orphans(ctx context.Context, retention time.Duration, dest store.BackupDest, log io.Writer) error {
	vs, err := f.Volumes.Expired(ctx, retention, time.Now())
	if err != nil {
		return err
	}
	var failed []error
	for _, v := range vs {
		if f.Volumes.HoldsData(ctx, v) {
			dests := []store.BackupDest{dest}
			if off, ok := f.offBox(ctx, v); ok {
				dests = []store.BackupDest{off, dest}
			}
			var err error
			for _, d := range dests {
				sp := Spec{Dest: d, Prefix: bk.OrphanPrefix(v.ID), Trigger: "orphan", Mode: bk.Live, Keep: 1, VerifyStored: true}
				var verification *storedVerificationError
				if _, err = f.Backup(ctx, Subject{Volume: v}, sp, log); err == nil || errors.As(err, &verification) || ctx.Err() != nil {
					break
				}
			}
			if err != nil {
				failed = append(failed, fmt.Errorf("%s: %w", v.Slug, err))
				continue
			}
		}
		// The backup can take long: a Restore meanwhile makes the volume
		// live again, so the row delete is conditional on it still being
		// the orphan this loop saw.
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failed, err)...)
		}
		ok, err := f.Volumes.DeleteOrphan(ctx, v)
		if err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", v.Slug, err))
			continue
		}
		if !ok {
			logf(log, "kept %s: no longer an orphan\n", v.Slug)
			continue
		}
		logf(log, "deleted orphan %s\n", v.Slug)
	}
	if err := f.AgeFormer(ctx, retention, time.Now(), log); err != nil {
		failed = append(failed, err)
	}
	return errors.Join(failed...)
}

// AgeFormer prunes the archives a deleted org left on its former
// destinations. Their schedules went with the volumes, so the keep count is
// gone: per archive prefix it keeps what is younger than retention, and
// always the newest (Prune protects the newest good one). Best effort per
// destination: one it cannot reach (bucket or credentials gone) is logged and
// skipped, never failing the sweep.
// ponytail: the last archive of a prefix never ages out; an admin deletes it
// with the destination.
func (f *Flow) AgeFormer(ctx context.Context, retention time.Duration, now time.Time, log io.Writer) error {
	ds, err := f.Backups.Former(ctx)
	if err != nil {
		return err
	}
	var failed []error
	for _, d := range ds {
		rs, err := f.Backups.RunsOn(ctx, d.ID)
		if err != nil {
			failed = append(failed, err)
			continue
		}
		young := map[string]int{}
		for _, r := range rs {
			if r.ObjectKey == "" || bk.IsPITRKey(r.ObjectKey) { // agePITR keeps the anchor
				continue
			}
			p := path.Dir(r.ObjectKey)
			if _, ok := young[p]; !ok {
				young[p] = 0
			}
			if r.CreatedAt.After(now.Add(-retention)) {
				young[p]++
			}
		}
		for p, n := range young {
			f.Backups.Prune(ctx, open(d), p, max(n, 1))
		}
		if err := f.agePITR(ctx, d, retention, now); err != nil {
			logf(log, "former destination %s unreachable, skipped: %v\n", d.Name, err)
		}
	}
	return errors.Join(failed...)
}

// formerPITRKeys are the point-in-time archive objects of a former org's
// destination, only under that org's own prefix: another destination may
// share the bucket and the stackr/ prefix.
func formerPITRKeys(ctx context.Context, obj s3.Destination, d store.BackupDest) ([]string, error) {
	if d.FormerOrgID == "" {
		return nil, nil
	}
	all, err := obj.List(ctx, "stackr/"+d.FormerOrgID+"/")
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(k string) bool { return !bk.IsPITRKey(k) }), nil
}

// agePITR applies the recovery window to each point-in-time archive a former
// org left (its WAL has no run rows to age by): bases past the window go but
// the anchor, then the WAL no kept base needs.
func (f *Flow) agePITR(ctx context.Context, d store.BackupDest, retention time.Duration, now time.Time) error {
	keys, err := formerPITRKeys(ctx, open(d), d)
	if err != nil {
		return err
	}
	roots := map[string]bool{}
	for _, k := range keys {
		if i := strings.Index(k, "/"+bk.PITR+"/"); i >= 0 {
			roots[k[:i+1+len(bk.PITR)]] = true
		}
	}
	days := int((retention + 24*time.Hour - 1) / (24 * time.Hour))
	var failed []error
	for root := range roots {
		if _, err := f.PruneWindow(ctx, d, root, days, now, io.Discard); err != nil {
			failed = append(failed, err)
		} else if !f.held(root) {
			f.pruneImages(ctx, d, root+"/"+bk.ImageDir+"/", io.Discard) // the bases it dropped took their images' last reference
		}
	}
	return errors.Join(failed...)
}

// Purge deletes every archive of a destination, then its run rows. The WAL
// archives of point-in-time restore have no run row, so they go first, by
// their key. A failed object delete stops it with the rows kept, so the admin
// can retry. force drops the run rows without touching any object, for a
// destination whose bucket or credentials are gone.
func (f *Flow) Purge(ctx context.Context, d store.BackupDest, force bool) error {
	rs, err := f.Backups.RunsOn(ctx, d.ID)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(rs, bk.MovePinned) {
		return errs.Conflictf("%s holds backups reserved for environment move recovery", d.Name)
	}
	if force {
		for _, r := range rs {
			if err := f.Backups.DeleteRun(ctx, r.ID); err != nil {
				return err
			}
		}
		return nil
	}
	obj := open(d)
	keys, err := formerPITRKeys(ctx, obj, d)
	if err != nil {
		return err
	}
	for _, k := range keys {
		if err := obj.Delete(ctx, k); err != nil {
			return err
		}
	}
	for _, r := range rs {
		if r.ObjectKey != "" {
			if err := obj.Delete(ctx, r.ObjectKey); err != nil {
				return err
			}
		}
		if r.ImageKey != "" { // the saved image of a base: no row of its own
			if err := obj.Delete(ctx, r.ImageKey); err != nil {
				return err
			}
		}
		if err := f.Backups.DeleteRun(ctx, r.ID); err != nil {
			return err
		}
	}
	return nil
}

// Panel is the self-backup's facts: a consistent copy of the database
// (VACUUM INTO, taken by the store), the master key, the build, and the
// recovery public key it is encrypted to. Caddy streams the proxy's data
// volume (certificates, keys, ACME accounts) as a gzipped tar; nil = none.
// Trigger is schedule or manual ("" = manual).
type Panel struct {
	Vacuum func(ctx context.Context, path string) error
	Caddy  func(ctx context.Context, w io.Writer) error
	// DataDir holds the other files of installspec.PanelState (the cluster
	// CA, the WireGuard key); each is archived when present. "" = none.
	DataDir string
	// Lock is held from the database copy until the data dir files are in
	// the archive, not over the upload: a renewal rewrites a key pair there
	// in two renames, under this lock. nil = none.
	Lock      sync.Locker
	Trigger   string
	MasterKey string
	Version   string
	// RecoveryPub is the age X25519 public key the archive is encrypted to,
	// and only to it: the box holds no private half. RecoveryGen is stamped
	// in the archive, on the run and in the object name.
	RecoveryPub string
	RecoveryGen int
	// MasterGen is the generation of MasterKey, stamped in the archive and on the run.
	MasterGen int
	InstallID string
}

func (p Panel) trigger() string {
	if p.Trigger == "" {
		return "manual"
	}
	return p.Trigger
}

// PanelBackup writes the panel archive (stackr.db, keys/master.key,
// VERSION) encrypted to the recovery key. Admin-only; restored on the host
// with the restore script, never from the panel.
func (f *Flow) PanelBackup(
	ctx context.Context,
	p Panel,
	dest store.BackupDest,
	keep int,
	log io.Writer,
) (store.BackupRun, error) {
	trigger := p.trigger()
	r, err := f.Backups.Start(ctx, bk.KindPanel, nil, nil, dest.ID, trigger)
	if err != nil {
		return r, err
	}
	key, size, err := f.writePanel(ctx, p, dest, log)
	r.RecoveryGen, r.MasterGen = p.RecoveryGen, p.MasterGen
	if r, ferr := f.Backups.Finish(ctx, r, key, size, err); ferr != nil || err != nil {
		return r, errors.Join(err, ferr)
	}
	prefix := bk.PanelPrefix(p.InstallID, trigger)
	f.Backups.Prune(ctx, open(dest), prefix, keep, key)
	logf(log, "panel backup %s\n", key)
	return f.Backups.GetRun(ctx, r.ID)
}

func (f *Flow) writePanel(ctx context.Context, p Panel, dest store.BackupDest, log io.Writer) (string, int64, error) {
	// Before the database is copied or p.Lock is taken.
	if err := f.ProbeDest(ctx, dest); err != nil {
		return "", 0, fmt.Errorf("destination check: %w", err)
	}
	if p.MasterKey == "" {
		// A backup that cannot be restored must not report success.
		return "", 0, errors.New("the master key is not loaded; refusing a panel backup that cannot be restored")
	}
	if p.RecoveryPub == "" {
		return "", 0, errors.New("no recovery key is set")
	}
	rcpt, err := age.ParseX25519Recipient(p.RecoveryPub)
	if err != nil {
		return "", 0, fmt.Errorf("recovery key: %w", err)
	}
	if err := os.MkdirAll(f.Scratch, 0o700); err != nil {
		return "", 0, err
	}
	spool, err := f.spool("panel")
	if err != nil {
		return "", 0, err
	}
	defer drop(spool)
	if err := f.panelArchive(ctx, p, rcpt, spool, log); err != nil {
		return "", 0, err
	}
	size, _ := spool.Seek(0, io.SeekCurrent)
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return "", 0, err
	}
	// The generation is in the name: a restore whose key fails can say which
	// one the archive needs without opening it.
	name := fmt.Sprintf("panel-g%d.tar.gz.age", p.RecoveryGen)
	key := bk.ObjectKey(bk.PanelPrefix(p.InstallID, p.trigger()), name, time.Now())
	return key, size, classed{open(dest), dest}.Put(ctx, key, spool)
}

// panelArchive writes the encrypted archive to w under p.Lock: the database
// copy, the proxy volume and the data dir files as one moment of the panel.
func (f *Flow) panelArchive(ctx context.Context, p Panel, rcpt age.Recipient, w io.Writer, log io.Writer) error {
	if p.Lock != nil {
		p.Lock.Lock()
		defer p.Lock.Unlock()
	}
	db := filepath.Join(f.Scratch, fmt.Sprintf("panel-%d.db", time.Now().UnixNano()))
	defer func() { _ = os.Remove(db) }()
	if err := p.Vacuum(ctx, db); err != nil {
		return fmt.Errorf("vacuum into: %w", err)
	}
	caddy := f.panelCaddy(ctx, p, log)
	defer func() { _ = os.Remove(caddy) }()
	enc, err := age.Encrypt(w, rcpt)
	if err != nil {
		return err
	}
	if err := panelTar(enc, db, caddy, p); err != nil {
		return err
	}
	return enc.Close()
}

// panelCaddy spools the proxy volume's tar and returns its path, "" when
// there is none. A proxy volume that cannot be read costs the certificates,
// not the backup: they re-issue, the database does not.
func (f *Flow) panelCaddy(ctx context.Context, p Panel, log io.Writer) string {
	if p.Caddy == nil {
		return ""
	}
	path := filepath.Join(f.Scratch, fmt.Sprintf("caddy-%d.tar.gz", time.Now().UnixNano()))
	out, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err == nil {
		err = p.Caddy(ctx, out)
		if cerr := out.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		_ = os.Remove(path)
		logf(log, "proxy volume not archived (certificates will be re-issued on restore): %v\n", err)
		return ""
	}
	return path
}

// panelTar writes installspec.PanelState in order, so the archive unpacks
// straight over the data dir. Optional members that are absent are skipped.
func panelTar(w io.Writer, db, caddy string, p Panel) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	now := time.Now().UTC()
	for _, m := range installspec.PanelState {
		var err error
		switch m.Name {
		case installspec.DBFile:
			err = tarFile(tw, m, db, now)
		case installspec.KeyFile:
			err = tarBytes(tw, m, p.MasterKey+"\n", now)
		case installspec.VersionMember:
			err = tarBytes(tw, m, p.Version+"\n", now)
		case installspec.RecoveryMember:
			err = tarBytes(tw, m, strconv.Itoa(p.RecoveryGen)+"\n", now)
		case installspec.MasterGenMember:
			err = tarBytes(tw, m, strconv.Itoa(p.MasterGen)+"\n", now)
		case installspec.InstallIDMember:
			if p.InstallID != "" {
				err = tarBytes(tw, m, p.InstallID+"\n", now)
			}
		case installspec.CaddyMember:
			if caddy != "" {
				err = tarFile(tw, m, caddy, now)
			}
		default:
			if p.DataDir == "" {
				continue
			}
			path := filepath.Join(p.DataDir, m.Name)
			if _, serr := os.Stat(path); errors.Is(serr, os.ErrNotExist) && m.Optional {
				continue
			}
			err = tarFile(tw, m, path, now)
		}
		if err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

func tarBytes(tw *tar.Writer, m installspec.Member, body string, now time.Time) error {
	if err := tw.WriteHeader(&tar.Header{Name: m.Name, Mode: m.Mode, Size: int64(len(body)), ModTime: now}); err != nil {
		return err
	}
	_, err := io.WriteString(tw, body)
	return err
}

func tarFile(tw *tar.Writer, m installspec.Member, path string, now time.Time) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: m.Name, Mode: m.Mode, Size: fi.Size(), ModTime: now}); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}

// keyWorkFactor: a destination key is 256 random bits, so scrypt's cost buys
// nothing there. (The panel archive uses the recovery public key instead.)
const keyWorkFactor = 10

func encrypt(w io.Writer, pass string, workFactor int) (io.WriteCloser, error) {
	r, err := age.NewScryptRecipient(pass)
	if err != nil {
		return nil, err
	}
	if workFactor > 0 {
		r.SetWorkFactor(workFactor)
	}
	return age.Encrypt(w, r)
}

func decrypt(src io.Reader, pass string) (io.Reader, error) {
	id, err := age.NewScryptIdentity(pass)
	if err != nil {
		return nil, err
	}
	out, err := age.Decrypt(src, id)
	if err != nil {
		return nil, fmt.Errorf("decrypt: %w", err)
	}
	return out, nil
}

// Probe writes and deletes a small object at d, so a typo in its endpoint,
// bucket or keys shows when it is saved, not at the first backup.
func (f *Flow) Probe(ctx context.Context, d store.BackupDest) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return s3.Probe(ctx, open(d))
}

// DestError is a failed Put to a remote destination, with the cause read off
// the error's types (s3.Classify). Its text is the wrapped error's, unchanged.
// It is made only where the destination itself failed, never for a dump,
// Docker or worker error.
type DestError struct {
	DestID string
	Class  string // s3.Class*, or "code:<api code>"
	Text   string // "cannot reach s3.example.com"
	Err    error
}

func (e *DestError) Error() string { return e.Err.Error() }
func (e *DestError) Unwrap() error { return e.Err }

// classed is a destination whose failed Put says why, when it can be told.
type classed struct {
	s3.Destination
	dest store.BackupDest
}

func (c classed) Put(ctx context.Context, key string, body io.Reader) error {
	return destErr(ctx, c.dest, c.Destination.Put(ctx, key, body))
}

// destErr types a failed Put to d. ctx is the caller's: once it is done (a
// cancel, a deadline of the job) the failure says nothing about the
// destination and the error stays as it is.
func destErr(ctx context.Context, d store.BackupDest, err error) error {
	if err == nil || d.Kind == bk.Local || ctx.Err() != nil {
		return err
	}
	if class, text := s3.Classify(err, d.Endpoint, d.Bucket); class != "" {
		return &DestError{DestID: d.ID, Class: class, Text: text, Err: err}
	}
	return err
}

// probeLimit is how long a destination check may take, unless the Flow
// says otherwise (tests).
// A NAS may have to wake up, and nothing is paused meanwhile.
const probeLimit = time.Minute

// ProbeDest writes and removes a small object on a remote destination, so a
// destination that is down fails here, before anything of the volume is
// paused or dumped. Only a failed write counts: the error is typed like a
// real upload's (auth and bucket keep their class), and the probe running out
// of time is "cannot reach". ctx is the job's; a cancel of it is no verdict.
func (f *Flow) ProbeDest(ctx context.Context, d store.BackupDest) error {
	if d.Kind == bk.Local {
		return nil
	}
	pctx, cancel := context.WithTimeout(ctx, cmp.Or(f.ProbeLimit, probeLimit))
	defer cancel()
	o := open(d)
	err := o.Put(pctx, s3.ProbeKey, strings.NewReader("ok"))
	if err == nil {
		_ = o.Delete(pctx, s3.ProbeKey)
		return nil
	}
	if ctx.Err() == nil && pctx.Err() != nil { // the probe's own limit ran out
		return &DestError{DestID: d.ID, Class: s3.ClassUnreachable, Text: "cannot reach " + s3.Host(d.Endpoint), Err: err}
	}
	return destErr(ctx, d, err)
}

// RemoveMoveArchiveObject removes one verified archive from its recorded destination.
func (f *Flow) RemoveMoveArchiveObject(ctx context.Context, id string, now time.Time) (bool, error) {
	return f.Backups.RemoveMoveArchiveObject(ctx, id, now, func(d store.BackupDest, key string) error {
		return open(d).Delete(ctx, key)
	})
}

// open is the destination's object store; local and S3 share every path.
func open(d store.BackupDest) s3.Destination {
	if d.Kind == bk.Local {
		return s3.Local{Dir: d.Endpoint}
	}
	return s3.Bucket{
		Endpoint:  d.Endpoint,
		Region:    d.Region,
		Bucket:    d.Bucket,
		AccessKey: d.AccessKey,
		SecretKey: d.SecretKey,
		// An org's endpoint stays off the server's network unless a server
		// admin approved its host:port; the owner's own destinations may be
		// private (a LAN bucket).
		PublicOnly: d.OrgID != nil || d.FormerOrg != "",
		AllowAddr:  ApprovedAddr(d),
	}
}

// ApprovedAddr is the host:port a server admin approved for an org's
// destination, "" when it has none or the endpoint has moved off it.
func ApprovedAddr(d store.BackupDest) string {
	if (d.OrgID != nil || d.FormerOrg != "") && d.ApprovedEndpoint != "" && d.ApprovedEndpoint == s3.Addr(d.Endpoint) {
		return d.ApprovedEndpoint
	}
	return ""
}

func (f *Flow) claim(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.running == nil {
		f.running = map[string]bool{}
	}
	if f.running[id] {
		return false
	}
	f.running[id] = true
	return true
}

func (f *Flow) release(id string) {
	f.mu.Lock()
	delete(f.running, id)
	f.mu.Unlock()
}

func (f *Flow) spool(id string) (*os.File, error) {
	if err := os.MkdirAll(f.Scratch, 0o700); err != nil {
		return nil, err
	}
	return os.CreateTemp(f.Scratch, id+"-*")
}

func drop(f *os.File) {
	_ = f.Close()
	_ = os.Remove(f.Name())
}

// checkSpace fails before anything is frozen when the archive plainly will
// not fit. Unknown sizes pass: this only catches the obvious case.
func (f *Flow) checkSpace(ctx context.Context, v store.Volume) error {
	size := f.Volumes.SizeBytes(ctx, v)
	if size <= 0 {
		return nil
	}
	if err := os.MkdirAll(f.Scratch, 0o700); err != nil {
		return err
	}
	var st syscall.Statfs_t
	if syscall.Statfs(f.Scratch, &st) != nil {
		return nil
	}
	if free := st.Bavail * uint64(st.Bsize); free > 0 && free < uint64(size) {
		return fmt.Errorf("not enough scratch space in %s: %d bytes free, the volume holds %d", f.Scratch, free, size)
	}
	return nil
}

func logf(w io.Writer, format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }

func (f *Flow) saveImage(ctx context.Context, d store.BackupDest, key string, save func(io.Writer) error, log io.Writer) error {
	o := open(d)
	keys, err := o.List(ctx, key)
	if err != nil {
		return fmt.Errorf("saving the image: %w", err)
	}
	if slices.Contains(keys, key) {
		logf(log, "the image is already saved at %s\n", key)
		return nil
	}
	logf(log, "saving the image to %s\n", key)
	_, err = f.stream(ctx, o, key, func(ctx context.Context, w io.Writer) error {
		enc, err := encrypt(w, d.ArchiveKey, keyWorkFactor)
		if err != nil {
			return err
		}
		if err := save(enc); err != nil {
			return err
		}
		return enc.Close()
	})
	if err != nil {
		return fmt.Errorf("saving the image: %w", err)
	}
	return nil
}

// LoadImage reads key from the destination with id dest, decrypts it and hands
// the tar to load.
func (f *Flow) LoadImage(ctx context.Context, dest, key string, load func(io.Reader) error, log io.Writer) error {
	d, err := f.Backups.Get(ctx, dest)
	if err != nil {
		return err
	}
	rc, err := open(d).Get(ctx, key)
	if err != nil {
		return fmt.Errorf("reading the saved image %s: %w", key, err)
	}
	defer func() { _ = rc.Close() }()
	r, err := decrypt(rc, d.ArchiveKey)
	if err != nil {
		return err
	}
	logf(log, "loading the saved image %s\n", key)
	return load(r)
}

// pruneImages deletes the saved images beside keep (an image key of the same
// instance, or the image directory itself with a trailing slash) that no run
// row on d references: a base the window dropped took
// its row with it, a retained base keeps its image, however many rebuilds
// came after. keep itself is referenced by the base just finished. A failure
// is logged; the next base retries.
func (f *Flow) pruneImages(ctx context.Context, d store.BackupDest, keep string, log io.Writer) {
	dir := path.Dir(keep) + "/"
	o := open(d)
	keys, err := o.List(ctx, dir)
	if err != nil {
		logf(log, "pruning the saved images: %v\n", err)
		return
	}
	rs, err := f.Backups.RunsOn(ctx, d.ID)
	if err != nil {
		logf(log, "pruning the saved images: %v\n", err)
		return
	}
	used := map[string]bool{keep: true}
	for _, r := range rs {
		if r.ImageKey != "" {
			used[r.ImageKey] = true
		}
	}
	for _, k := range keys {
		if used[k] {
			continue
		}
		if err := o.Delete(ctx, k); err != nil {
			logf(log, "not pruned %s: %v\n", k, err)
			continue
		}
		logf(log, "pruned the saved image %s\n", k)
	}
}
