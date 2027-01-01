package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"filippo.io/age"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	fbackup "github.com/FyrmForge/stackr/internal/service/internal/flow/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	mflow "github.com/FyrmForge/stackr/internal/service/internal/flow/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type (
	BackupDest     = store.BackupDest
	BackupSchedule = store.BackupSchedule
	BackupRun      = store.BackupRun
	BackupDestSpec = backup.Dest
	ScheduleSpec   = backup.Schedule
)

func (o *Orchestrator) BackupDests(ctx context.Context, orgID string) ([]BackupDest, error) {
	return o.backups.Visible(ctx, orgID)
}

// CreateBackupDest adds an S3 destination; orgID nil = a global one (admin).
func (o *Orchestrator) CreateBackupDest(ctx context.Context, orgID *string, s BackupDestSpec) (BackupDest, error) {
	user, key := store.ActorFrom(ctx)
	d, err := o.backups.Create(ctx, orgID, s, o.probeDest(o.adminActor(ctx, user, key)))
	return o.approvedBySaver(ctx, d, err)
}

// TestBackupDest runs CreateBackupDest's checks and its test write without
// saving anything.
func (o *Orchestrator) TestBackupDest(ctx context.Context, orgID *string, s BackupDestSpec) error {
	user, key := store.ActorFrom(ctx)
	return o.backups.Check(ctx, orgID, s, o.probeDest(o.adminActor(ctx, user, key)))
}

// GlobalBackupDests lists the admin-global destinations, shared or not.
func (o *Orchestrator) GlobalBackupDests(ctx context.Context) ([]BackupDest, error) {
	return o.backups.Global(ctx)
}

// UpdateBackupDest changes a destination orgID owns; orgID "" = a global
// one (admin). A shared global is visible to an org, never its to change.
func (o *Orchestrator) UpdateBackupDest(ctx context.Context, orgID, id string, s BackupDestSpec) (BackupDest, error) {
	d, err := o.ownDest(ctx, orgID, id)
	if err != nil {
		return d, err
	}
	if d.FormerOrg != "" {
		return d, errs.Conflictf("This destination belongs to a deleted org. It can only be deleted.")
	}
	user, key := store.ActorFrom(ctx)
	d, err = o.backups.Update(ctx, d, s, o.probeDest(o.adminActor(ctx, user, key)))
	return o.approvedBySaver(ctx, d, err)
}

func (o *Orchestrator) DeleteBackupDest(ctx context.Context, orgID, id string) error {
	return o.deleteBackupDest(ctx, orgID, id, false)
}

// ForceDeleteBackupDest is the admin's delete of a former org's destination
// whose bucket or credentials are gone: run rows and destination go, objects
// are not touched.
func (o *Orchestrator) ForceDeleteBackupDest(ctx context.Context, id string) error {
	return o.deleteBackupDest(ctx, "", id, true)
}

func (o *Orchestrator) deleteBackupDest(ctx context.Context, orgID, id string, force bool) error {
	d, err := o.ownDest(ctx, orgID, id)
	if err != nil {
		return err
	}
	panelDest, err := o.settings.Get(ctx, "panel_backup_dest")
	if err != nil {
		return err
	}
	// A deleted org's destination is the admin's to clear: its archives go
	// with it, since the row holds the only copy of their key.
	if force && d.FormerOrg == "" {
		return errs.Conflictf("Only a deleted org's destination can be force deleted.")
	}
	if d.FormerOrg != "" && panelDest != d.ID {
		if err := o.backup.Purge(ctx, d, force); err != nil {
			return err
		}
	}
	return o.backups.Delete(ctx, d, panelDest == d.ID)
}

func (o *Orchestrator) ownDest(ctx context.Context, orgID, id string) (BackupDest, error) {
	d, err := o.backups.Get(ctx, id)
	if err != nil {
		return d, err
	}
	owner := ""
	if d.OrgID != nil {
		owner = *d.OrgID
	}
	if owner != orgID {
		return BackupDest{}, errs.ErrNotFound
	}
	return d, nil
}

// visibleOffBox is the first destination org can use that is not this box's
// disk: the rule that decides where a schedule with no
// destination goes and a new postgres instance's point-in-time recovery.
func (o *Orchestrator) visibleOffBox(ctx context.Context, org string) (BackupDest, bool) {
	ds, err := o.backups.Visible(ctx, org)
	if err != nil {
		return BackupDest{}, false
	}
	i := slices.IndexFunc(ds, func(d BackupDest) bool { return d.Kind != "local" })
	if i < 0 {
		return BackupDest{}, false
	}
	return ds[i], true
}

// BackupMethods are what a volume can be backed up with: its engine's
// methods first (the default), then a tar of the volume.
func (o *Orchestrator) BackupMethods(ctx context.Context, volumeID string) ([]string, error) {
	v, err := o.volumes.Get(ctx, volumeID)
	if err != nil {
		return nil, err
	}
	return o.methods(ctx, v)
}

func (o *Orchestrator) methods(ctx context.Context, v store.Volume) ([]string, error) {
	if _, imported, err := o.imported(ctx, v); v.InstanceID == nil || imported || err != nil {
		return []string{backup.KindVolume}, err
	}
	it, err := o.instanceTile(ctx, *v.InstanceID)
	if err != nil {
		return nil, err
	}
	ms, err := o.engines.Methods(ctx, it)
	return append(ms, backup.KindVolume), err
}

func (o *Orchestrator) BackupSchedules(ctx context.Context, volumeID string) ([]BackupSchedule, error) {
	out, err := o.backups.Schedules(ctx, volumeID)
	if err != nil {
		return nil, err
	}
	// a row saved as pause or live on an imported engine runs as stop
	if modes, err := o.BackupModes(ctx, volumeID); err != nil {
		return nil, err
	} else if len(modes) == 1 {
		for i := range out {
			out[i].Mode = modes[0]
		}
	}
	return out, nil
}

// AddBackupSchedule adds a schedule and reloads the cron.
func (o *Orchestrator) AddBackupSchedule(ctx context.Context, volumeID string, s ScheduleSpec) (BackupSchedule, error) {
	v, org, ms, err := o.volumeFacts(ctx, volumeID)
	if err != nil {
		return BackupSchedule{}, err
	}
	if _, imported, err := o.imported(ctx, v); err != nil {
		return BackupSchedule{}, err
	} else if imported {
		if s.Mode, err = stopOnly(v.Slug, s.Mode); err != nil {
			return BackupSchedule{}, err
		}
	}
	b, err := o.backups.AddSchedule(ctx, v.ID, org, ms, s)
	if err == nil {
		o.sched.Reload(ctx)
	}
	return b, err
}

func (o *Orchestrator) UpdateBackupSchedule(ctx context.Context, id string, s ScheduleSpec) (BackupSchedule, error) {
	b, err := o.backups.GetSchedule(ctx, id)
	if err != nil {
		return b, err
	}
	v, org, ms, err := o.volumeFacts(ctx, b.VolumeID)
	if err != nil {
		return b, err
	}
	if _, imported, err := o.imported(ctx, v); err != nil {
		return b, err
	} else if imported {
		if s.Mode, err = stopOnly(v.Slug, s.Mode); err != nil {
			return b, err
		}
	}
	if strings.TrimSpace(s.Method) == "" {
		s.Method = b.Method // a missing method keeps the schedule's, not the volume's default
	}
	if strings.TrimSpace(s.Method) != "base" {
		if err := o.pitrKeepsBase(ctx, b); err != nil {
			return b, err
		}
	}
	b, err = o.backups.UpdateSchedule(ctx, b, org, ms, s)
	if err == nil {
		o.sched.Reload(ctx)
	}
	return b, err
}

func (o *Orchestrator) DeleteBackupSchedule(ctx context.Context, id string) error {
	b, err := o.backups.GetSchedule(ctx, id)
	if err != nil {
		return err
	}
	if err := o.pitrKeepsBase(ctx, b); err != nil {
		return err
	}
	return o.deleteBackupSchedule(ctx, id)
}

// pitrKeepsBase refuses to lose a base schedule (deleted, or changed to
// another method) while its instance has PITR on: with no base ever taken
// again, the recovery window never prunes. A lookup that fails refuses too.
func (o *Orchestrator) pitrKeepsBase(ctx context.Context, b BackupSchedule) error {
	if b.Method != "base" {
		return nil
	}
	v, err := o.volumes.Get(ctx, b.VolumeID)
	if err != nil {
		return err
	}
	if v.InstanceID == nil {
		return nil
	}
	m, err := o.operated.Get(ctx, *v.InstanceID)
	if err != nil {
		return err
	}
	if m.PITRDays > 0 {
		return errs.Refusedf("the base backup schedule keeps point-in-time recovery pruned; turn point-in-time recovery off first")
	}
	return nil
}

func (o *Orchestrator) deleteBackupSchedule(ctx context.Context, id string) error {
	err := o.backups.DeleteSchedule(ctx, id)
	if err == nil {
		o.sched.Reload(ctx)
		key := "alert.backup.schedule." + id // its failure goes with it
		_ = o.store.Settings.Delete(ctx, key)
		o.clearProblem(ctx, key)
	}
	return err
}

func (o *Orchestrator) BackupRuns(ctx context.Context, volumeID string) ([]BackupRun, error) {
	return o.backups.Runs(ctx, volumeID)
}

// BackupNow queues a manual backup; destID "" = local, method "" = the default.
func (o *Orchestrator) BackupNow(ctx context.Context, volumeID, destID, method, mode string) (Job, error) {
	v, err := o.volumes.Get(ctx, volumeID)
	if err != nil && !errors.Is(err, errs.ErrNotFound) { // the job reports a missing one
		return Job{}, err
	}
	if _, imported, err := o.imported(ctx, v); err != nil {
		return Job{}, err
	} else if imported {
		if mode, err = stopOnly(v.Slug, mode); err != nil {
			return Job{}, err
		}
	}
	held, err := o.stopLocks(ctx, volumeID, method, mode)
	if err != nil {
		return Job{}, err
	}
	return o.enqueue(
		ctx,
		kindBackup,
		backupJob{
			VolumeID: volumeID,
			DestID:   destID,
			Method:   method,
			Mode:     mode,
		},
		append(backupLock(volumeID, "manual:"+destID+":"+method+":"+mode), held...)...,
	)
}

// stopLocks are the tiles a stop mode backup of the volume stops and starts
// again: it holds them, so it never does that in the middle of a restore.
func (o *Orchestrator) stopLocks(ctx context.Context, volumeID, method, mode string) ([]string, error) {
	v, err := o.volumes.Get(ctx, volumeID)
	if errors.Is(err, errs.ErrNotFound) {
		return nil, nil // the backup job reports it
	}
	if err != nil {
		return nil, err
	}
	// an imported engine is stopped whatever was asked for
	_, imported, err := o.imported(ctx, v)
	if err != nil || !imported && mode != backup.Stop {
		return nil, err
	}
	// "" is an engine with no method: its volume is tarred
	if m := o.effectiveMethod(ctx, v, method); m != "" && m != backup.KindVolume {
		return nil, nil // a dump stops nothing
	}
	ts, err := o.holderRows(ctx, v)
	return tileIDs(ts), err
}

// holderRows are the tiles that hold v by their rows: the instance tile of a
// database volume, else the tiles that mount it.
func (o *Orchestrator) holderRows(ctx context.Context, v store.Volume) ([]store.Tile, error) {
	if v.InstanceID != nil {
		it, err := o.instanceTile(ctx, *v.InstanceID)
		return []store.Tile{it}, err
	}
	return o.mounters(ctx, v)
}

func tileIDs(ts []store.Tile) []string {
	var ids []string
	for _, t := range ts {
		ids = append(ids, t.ID)
	}
	return ids
}

// backupLock is a volume backup job's lock set: the volume, so backups of it
// run one after the other, and a key per origin (a schedule, or one manual
// destination, method and mode), so only the same origin replaces a waiting
// job. The auto retry takes the bare volume key and replaces nothing.
func backupLock(volumeID, origin string) []string {
	return []string{"volume:" + volumeID, "backup:" + origin}
}

// RestoreBackup queues a restore of a run of source into target (the same
// volume, or another in the same org: cross-volume restore). A stack key
// (by.Access.KeyStack) restores only inside its own stack.
func (o *Orchestrator) RestoreBackup(ctx context.Context, by *Principal, runID, sourceVolumeID, targetVolumeID string) (Job, error) {
	src, err := o.volumes.Get(ctx, sourceVolumeID)
	if err != nil {
		return Job{}, err
	}
	dst, err := o.volumes.Get(ctx, targetVolumeID)
	if err != nil {
		return Job{}, err
	}
	a, err := o.volumeChild(ctx, src.ID)
	if err != nil {
		return Job{}, err
	}
	b, err := o.volumeChild(ctx, dst.ID)
	if err != nil {
		return Job{}, err
	}
	if a.Org != b.Org {
		return Job{}, errs.ErrNotFound
	}
	if by != nil && by.Access.KeyStack != "" && (a.Stack != by.Access.KeyStack || b.Stack != a.Stack) {
		return Job{}, errs.ErrNotFound
	}
	if err := o.pitrVolumeRestoreOK(ctx, runID, dst); err != nil {
		return Job{}, err
	}
	run, err := o.backups.GetRun(ctx, runID)
	if err != nil && !errors.Is(err, errs.ErrNotFound) { // the job reports a missing one
		return Job{}, err
	}
	if err == nil {
		if err := o.slotsFit(ctx, run, src.ID, dst); err != nil {
			return Job{}, err
		}
	}
	return o.queueRestore(ctx, runID, src, dst)
}

// pitrVolumeRestoreOK refuses a volume (tar) restore onto the data volume of
// an instance with PITR on: it would rewind the data under the archive's
// timeline, and the archive would hold two histories. A dump restore is SQL
// on the live cluster and is fine. A volume restore is also refused while the
// instance has a standby.
func (o *Orchestrator) pitrVolumeRestoreOK(ctx context.Context, runID string, dst store.Volume) error {
	if dst.InstanceID == nil {
		return nil
	}
	run, err := o.backups.GetRun(ctx, runID)
	if err != nil {
		return err
	}
	if strings.HasSuffix(run.ObjectKey, ".sql.gz.age") {
		return nil
	}
	// a tar restore rewinds the primary's data under its standbys
	if err := o.noStandbys(ctx, *dst.InstanceID); err != nil {
		return err
	}
	m, err := o.operated.Get(ctx, *dst.InstanceID)
	if err != nil {
		return err
	}
	if m.PITRDays > 0 {
		return errs.Refusedf("%s keeps point-in-time recovery: a volume restore would rewind its data under the archive. Turn point-in-time recovery off first, or restore to a time (operated restore --at)", dst.Slug)
	}
	return nil
}

// queueRestore queues the restore of run (of src) into dst; extra locks are
// held too, so jobs on them queued later wait for the restore.
func (o *Orchestrator) queueRestore(ctx context.Context, runID string, src, dst store.Volume, extra ...string) (Job, error) {
	lock := append([]string{"volume:" + dst.ID}, extra...)
	run, err := o.backups.GetRun(ctx, runID)
	if err != nil && !errors.Is(err, errs.ErrNotFound) {
		return Job{}, err
	}
	if err == nil && strings.HasPrefix(run.Trigger, "move:") {
		lock = append(lock, "move-archive:"+run.ID)
	}
	// No deploy, and no other job that stops and starts the app, in the
	// middle of the unpack.
	mounting, err := o.mounters(ctx, dst)
	if err != nil {
		return Job{}, err
	}
	lock = append(lock, tileIDs(mounting)...)
	// A container keeps a mount its row dropped. The job reads again and
	// refuses a holder it does not lock, so a failed read here only logs.
	if hs, err := o.restoreHolders(ctx, dst, nil, false); err != nil {
		slog.Warn("restore: could not read who holds the volume", "volume", dst.Slug, "err", err)
	} else {
		lock = append(lock, tileIDs(hs)...)
	}
	// No Provision or Bind while the dump loads: a deploy locks its own
	// tile only, so the instance, its slices and their consumers are all
	// held.
	held, err := o.instanceLocks(ctx, dst)
	if err != nil {
		return Job{}, err
	}
	lock = append(lock, held...)
	return o.enqueue(
		ctx,
		kindRestore,
		restoreJob{RunID: runID, SourceVolumeID: src.ID, TargetVolumeID: dst.ID},
		lock...,
	)
}

// PanelBackups lists the panel's own archives.
func (o *Orchestrator) PanelBackups(ctx context.Context) ([]BackupRun, error) {
	return o.backups.PanelRuns(ctx)
}

// PanelBackupNow queues an archive of the panel database to dest: a server
// destination's id or name, "local" for the panel's disk, or "" for the
// scheduled destination (local when there is none).
func (o *Orchestrator) PanelBackupNow(ctx context.Context, dest string) (Job, error) {
	id := ""
	switch dest = strings.TrimSpace(dest); dest {
	case "local":
	case "":
		var err error
		if id, err = o.settings.Get(ctx, "panel_backup_dest"); err != nil {
			return Job{}, err
		}
	default:
		ds, err := o.backups.Global(ctx)
		if err != nil {
			return Job{}, err
		}
		i := slices.IndexFunc(ds, func(d BackupDest) bool { return d.ID == dest || d.Name == dest })
		if i < 0 {
			return Job{}, errs.Invalidf("dest", "no server backup destination %q", dest)
		}
		if ds[i].Kind != backup.Local {
			id = ds[i].ID
		}
	}
	return o.enqueue(ctx, kindPanelBackup, panelBackupJob{DestID: id}, o.panelLock(false)...)
}

// panelLock is a panel backup job's lock set: the panel lock, so it never
// overlaps an upgrade, and a key per origin, so a manual click and a
// scheduled run do not supersede (cancel) each other.
func (o *Orchestrator) panelLock(scheduled bool) []string {
	if scheduled {
		return []string{"panel", "panel-backup:scheduled"}
	}
	return []string{"panel", "panel-backup:manual"}
}

func (o *Orchestrator) runSafetyBackup(ctx context.Context, r *jobs.Run, p backupJob) error {
	_, err := o.backupVolumeTo(ctx, r, p, true)
	return err
}

// backupTo also says where the archive went: the destination's id, "" for
// the local one.
func (o *Orchestrator) backupTo(ctx context.Context, r *jobs.Run, p backupJob) (string, error) {
	return o.backupVolumeTo(ctx, r, p, false)
}

func (o *Orchestrator) backupVolumeTo(ctx context.Context, r *jobs.Run, p backupJob, verifyStored bool) (string, error) {
	v, org, _, err := o.volumeFacts(ctx, p.VolumeID)
	if err != nil {
		return "", err
	}
	sp := fbackup.Spec{Trigger: "manual", Mode: p.Mode, Keep: panelFixedKeep, VerifyStored: verifyStored}
	destID, method := p.DestID, p.Method
	if p.ScheduleID != "" {
		if err := o.skipUnreachable(ctx, o.volumeNode(ctx, v.ID)); err != nil {
			return "", err
		}
		s, err := o.backups.GetSchedule(ctx, p.ScheduleID)
		if err != nil {
			return "", err
		}
		sp.ScheduleID = &s.ID
		sp.Trigger = "schedule"
		sp.Mode = s.Mode
		sp.Keep = s.Keep
		method = s.Method
		destID = ""
		if s.DestID != nil {
			destID = *s.DestID
		}
	}
	if destID == "" {
		sp.Dest, err = o.localDest(ctx)
	} else {
		sp.Dest, err = o.backups.For(ctx, org, destID)
	}
	if err != nil {
		return "", err
	}
	sp.Prefix = backup.Prefix(org, v.ID, p.ScheduleID)
	if _, imported, err := o.imported(ctx, v); err != nil {
		return "", err
	} else if imported {
		if p.ScheduleID != "" {
			sp.Mode = backup.Stop // a schedule saved as live or pause never runs so
		} else if sp.Mode, err = stopOnly(v.Slug, sp.Mode); err != nil {
			return "", err
		}
	}
	sub, err := o.subject(ctx, v, method)
	if err != nil {
		return "", err
	}
	if sub.Base {
		// A base lives with its WAL, under the archive's prefix and on its
		// destination, whoever started it; the recovery window prunes it,
		// never a count.
		m, err := o.operated.Get(ctx, *v.InstanceID)
		if err != nil {
			return "", err
		}
		if sp.Dest, err = o.pitrDest(ctx, org, v); err != nil {
			return "", err
		}
		sp.Prefix, sp.Keep, sp.PITRDays = backup.PITREpochRoot(org, v.ID, m.ArchiveEpoch)+"/"+backup.BaseDir, 0, m.PITRDays
		if mflow.RecipeBuilt(m.ExtBuild) && sub.Engine.ImageRef != "" {
			ref := sub.Engine.ImageRef
			sub.Image = &fbackup.Image{
				Key: backup.ImageKey(org, v.ID, imageTag(ref)),
				Save: func(w io.Writer) error {
					nctx, err := o.withTileNode(ctx, sub.Engine.ID) // the image is on the engine's node
					if err != nil {
						return err
					}
					return o.docker.Save(nctx, ref, w)
				},
			}
		}
	}
	// The mode or the mounts may have changed since the job was queued.
	stops, err := o.stopLocks(ctx, v.ID, method, sp.Mode)
	if err != nil {
		return "", err
	}
	if slices.ContainsFunc(stops, func(id string) bool { return !slices.Contains(r.Job.LockSet, id) }) {
		return "", errs.Conflictf("The apps or backup mode of %s changed while this waited, so nothing was touched. Run it again.", v.Slug)
	}
	_, err = o.backup.Backup(ctx, sub, sp, r.Log)
	if sp.Dest.Kind == "local" {
		return "", err
	}
	return sp.Dest.ID, err
}

// imageTag is the tag part of an image ref (a digest ref gives its hash), made
// safe for an object key.
func imageTag(ref string) string {
	if i := strings.LastIndexAny(ref, ":@"); i >= 0 {
		ref = ref[i+1:]
	}
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' {
			return r
		}
		return '-'
	}, ref)
}

func (o *Orchestrator) runRestore(ctx context.Context, r *jobs.Run, p restoreJob) error {
	v, org, _, err := o.volumeFacts(ctx, p.TargetVolumeID)
	if err != nil {
		return err
	}
	run, err := o.backups.GetRun(ctx, p.RunID)
	if err != nil {
		return err
	}
	if run.MoveDeletedAt != nil {
		return errs.Refusedf("The temporary move archive has expired")
	}
	method := backup.KindVolume
	if strings.HasSuffix(run.ObjectKey, ".sql.gz.age") {
		method = "dump"
	}
	if err := o.pitrVolumeRestoreOK(ctx, p.RunID, v); err != nil { // PITR may have been turned on since it was queued
		return err
	}
	if err := o.slotsFit(ctx, run, p.SourceVolumeID, v); err != nil { // before anything is touched
		return err
	}
	sub, err := o.subject(ctx, v, method)
	if err != nil {
		return err
	}
	m, imported, err := o.imported(ctx, v)
	if err != nil {
		return err
	}
	// an imported engine's lock is held from the last check to the start
	unlock, wasUp := func() {}, false
	defer func() { unlock() }()
	holders, err := o.lockHolders(ctx, r, p, v, false, nil)
	if err != nil {
		return err
	}
	var cluster func(context.Context) error
	if method != "dump" {
		sub.Holders = holders // a container may hold a mount its row dropped
	}
	if method == "dump" {
		if sub.Consumers, err = o.consumers(ctx, v); err != nil {
			return err
		}
		src, err := o.volumes.Get(ctx, p.SourceVolumeID)
		if err != nil {
			return err
		}
		cluster = func(ctx context.Context) error { return o.clusterRestoreOK(ctx, run, src, v) }
	}
	local, err := o.localDest(ctx)
	if err != nil {
		return err
	}
	// a backup of half written data restores fine and is still half written
	badSource, err := o.jobRows.HalfWrittenAt(ctx, p.SourceVolumeID, run.CreatedAt)
	badTarget, terr := o.jobRows.HalfWrittenAt(ctx, v.ID, time.Now())
	if err := errors.Join(err, terr); err != nil {
		return err
	}
	if badSource {
		_, _ = fmt.Fprintln(r.Log, "warning: this backup was taken while the volume was half written, so the volume stays marked")
	}
	return o.backup.Restore(ctx, fbackup.Restore{
		TargetHalf:     badTarget,
		SourceHalf:     badSource,
		RunID:          p.RunID,
		SourceVolumeID: p.SourceVolumeID,
		Target:         sub,
		Pre:            fbackup.Spec{Dest: local, Prefix: backup.Prefix(org, v.ID, ""), Keep: panelFixedKeep},
		Cluster:        cluster,
		Swap: func() error {
			// again: the download and the backup before take long
			// a dump stops only its consumers, the engine stays up
			if _, err := o.lockHolders(ctx, r, p, v, method != "dump", sub.Holders); err != nil {
				return err
			}
			undo := func() {}
			if imported {
				sub.Lock.Lock()
				unlock = sync.OnceFunc(sub.Lock.Unlock)
				// again: a slice may have come or gone since
				if err := o.slotsFit(ctx, run, p.SourceVolumeID, v); err != nil {
					return err
				}
				var err error
				if wasUp, err = o.tiles.AnyRunning(ctx, []Tile{sub.Engine}); err != nil {
					return err
				}
				// saved before the holders stop: a panel that dies there starts them again
				if undo, err = o.markStopping(ctx, m.ID, sub.Engine); err != nil {
					return err
				}
			}
			if err := r.Swap(); err != nil {
				undo()
				return err
			}
			return nil
		},
		After: func(back string) error {
			if !imported {
				return nil
			}
			if wasUp { // it was started: no boot has to do it
				if err := o.operated.SetRestoreOwed(context.WithoutCancel(ctx), m.ID, store.RestoreOwed); err != nil {
					return err
				}
			}
			unlock()
			if !wasUp {
				_, _ = fmt.Fprintf(r.Log, "%s is stopped. Its logins come back when it starts.\n", sub.Engine.Slug)
				return nil
			}
			_, _ = fmt.Fprintf(r.Log, "waiting for the logins of %s\n", sub.Engine.Slug)
			err := o.engines.Ready(ctx, sub.Engine)
			if err == nil {
				return nil
			}
			way := ""
			if back != "" {
				way = " To go back, restore run " + back + "."
			}
			return fmt.Errorf("The data is restored, but the logins of %s are not back: %w.%s", sub.Engine.Slug, err, way) //nolint:staticcheck // a sentence the user reads
		},
		Half: func(half *bool) error {
			if badSource && half != nil && !*half {
				return nil // keep the mark
			}
			writing := half != nil && *half
			// saved before the untar, so a panel that dies there still runs
			// restored and replays the logins
			if imported && writing {
				owed := store.RestoreOwed
				if wasUp {
					owed = store.RestoreOwedStart
				}
				if err := o.operated.SetRestoreOwed(context.WithoutCancel(ctx), m.ID, owed); err != nil {
					return err
				}
			}
			old := r.Job.Payload
			r.Job.Payload = withHalfWritten(old, half)
			err := o.jobRows.SetLock(context.WithoutCancel(ctx), r.Job) // writes the row
			if err != nil && writing {
				r.Job.Payload = old // nothing gets written
				// back to what Swap left: one that ran is still to be started
				if imported {
					was := m.RestoreOwed
					if wasUp {
						was = startOwed(was)
					}
					err = errors.Join(err, o.operated.SetRestoreOwed(context.WithoutCancel(ctx), m.ID, was))
				}
			}
			return err
		},
	}, r.Log)
}

// restoreHolders are the tiles that hold v now: by their rows, and by the
// containers on its node that really mount it (a row can drop a mount before
// the container is replaced). Any read error ends the restore, and so does a
// leftover run of a tile in locked: nothing here stops it. stopped counts the
// containers that are not running too: a start would run them again.
func (o *Orchestrator) restoreHolders(ctx context.Context, v store.Volume, locked []string, stopped bool) ([]store.Tile, error) {
	ts, err := o.holderRows(ctx, v)
	if err != nil {
		return nil, err
	}
	node := o.volumeNode(ctx, v.ID)
	if node == "" {
		return nil, fmt.Errorf("the server of %s could not be read", v.Slug)
	}
	nctx := WithNode(ctx, node)
	cs, err := o.docker.List(nctx, nil)
	if err != nil {
		return nil, err
	}
	for _, c := range cs {
		id := c.Labels[tile.LabelTile]
		replica := c.Labels[tile.LabelRole] == "replica"
		known := slices.ContainsFunc(ts, func(t store.Tile) bool { return t.ID == id })
		switch {
		case id == "" || known && replica:
			continue
		case !stopped && c.State != "running" && c.State != "restarting" && c.State != "paused":
			continue
		}
		det, err := o.docker.Inspect(nctx, c.ID)
		if errors.Is(err, docker.ErrNotFound) {
			continue // removed since the list
		}
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(det.Mounts, func(m string) bool { return strings.HasPrefix(m, v.Name+" -> ") }) {
			continue
		}
		t, err := o.tiles.Get(ctx, id)
		if errors.Is(err, errs.ErrNotFound) {
			t, err = store.Tile{ID: id, EnvironmentID: v.ScopeID, Slug: c.Name}, nil
		}
		if err != nil {
			return nil, err
		}
		if !replica && slices.Contains(locked, id) {
			return nil, errs.Conflictf("A run of %s still uses %s. Stop it, then restore again.", t.Slug, v.Slug)
		}
		if !known {
			ts = append(ts, t)
		}
	}
	return ts, nil
}

// lockHolders reads v's holders before anything is wiped. One the job does not
// lock, or (late) one missing from the stopped list, ends the restore with
// nothing touched.
func (o *Orchestrator) lockHolders(
	ctx context.Context,
	r *jobs.Run,
	p restoreJob,
	v store.Volume,
	late bool, // stopped is what the flow will stop
	stopped []store.Tile,
) ([]store.Tile, error) {
	holders, err := o.restoreHolders(ctx, v, r.Job.LockSet, false)
	if err != nil {
		return nil, err
	}
	need, err := o.instanceLocks(ctx, v)
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, id := range append(need, tileIDs(holders)...) {
		unheld := !slices.Contains(r.Job.LockSet, id) ||
			late && slices.Contains(tileIDs(holders), id) && !slices.Contains(tileIDs(stopped), id)
		if unheld && !slices.Contains(missing, id) {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return holders, nil
	}
	var names []string
	for _, id := range missing {
		name := id
		if t, err := o.tiles.Get(ctx, id); err == nil {
			name = t.Slug
		}
		names = append(names, name)
	}
	return nil, errs.Conflictf("%s uses %s now. Nothing was touched, run the restore again.", strings.Join(names, ", "), v.Slug)
}

// clusterRestoreOK vets a whole-instance dump before its instance is wiped.
// The dump holds the databases and roles of its own instance: on another it
// would drop that one's slices and load names it does not track, and on its
// own it would drop what was made after the backup.
func (o *Orchestrator) clusterRestoreOK(ctx context.Context, run store.BackupRun, src, dst store.Volume) error {
	if src.InstanceID == nil || dst.InstanceID == nil || *src.InstanceID != *dst.InstanceID {
		return errs.Refusedf("restore a cluster dump onto the instance it came from")
	}
	ps, err := o.operated.ByInstance(ctx, *dst.InstanceID)
	if err != nil {
		return err
	}
	var late []string
	for _, p := range ps {
		if p.CreatedAt.After(run.CreatedAt) {
			late = append(late, "slice "+p.DBName)
		}
		bs, err := o.operated.Bindings(ctx, p.ID)
		if err != nil {
			return err
		}
		for _, b := range bs {
			if b.CreatedAt.After(run.CreatedAt) {
				late = append(late, "binding "+b.DBUser)
			}
		}
	}
	if len(late) > 0 {
		return errs.Refusedf(
			"%s made after this backup would be dropped by the restore: %s; remove them first",
			dst.Slug,
			strings.Join(late, ", "),
		)
	}
	return nil
}

// consumers are the tiles bound to a slice of v's instance, once each.
func (o *Orchestrator) consumers(ctx context.Context, v store.Volume) ([]store.Tile, error) {
	if v.InstanceID == nil {
		return nil, nil
	}
	ps, err := o.operated.ByInstance(ctx, *v.InstanceID)
	if err != nil {
		return nil, err
	}
	var out []store.Tile
	seen := map[string]bool{}
	for _, p := range ps {
		bs, err := o.operated.Bindings(ctx, p.ID)
		if err != nil {
			return nil, err
		}
		for _, b := range bs {
			if seen[b.ConsumerTileID] {
				continue
			}
			seen[b.ConsumerTileID] = true
			t, err := o.tiles.Get(ctx, b.ConsumerTileID)
			if err != nil {
				return nil, err
			}
			out = append(out, t)
		}
	}
	return out, nil
}

// subject gathers what flow/backup needs about a volume: who mounts it, and
// for an instance's volume the engine tile and its dump/load argv.
func (o *Orchestrator) subject(ctx context.Context, v store.Volume, method string) (fbackup.Subject, error) {
	s := fbackup.Subject{Volume: v}
	if v.InstanceID != nil {
		it, err := o.instanceTile(ctx, *v.InstanceID)
		if err != nil {
			return s, err
		}
		s.Holders, s.Engine = []store.Tile{it}, it
		if m, imported, err := o.imported(ctx, v); err != nil {
			return s, err
		} else if imported {
			s.StopOnly, s.Lock = true, o.engines.Lock(m.ID)
			s.SlotMap = func(ctx context.Context) (string, error) { return o.takeSlotMap(ctx, m) }
			s.Stopping = func(ctx context.Context) (func(), error) { return o.markStopping(ctx, m.ID, it) }
			return s, nil
		}
		if method == backup.KindVolume {
			return s, nil
		}
		if method == "" {
			m, err := o.firstMethod(ctx, it)
			if err != nil || m == "" {
				return s, err
			}
			method = m
		}
		if s.Dump, err = o.engines.Backup(ctx, it, method); err != nil {
			return s, err
		}
		if method == "base" {
			// Never a tar of the volume: without archiving a base cannot be restored.
			if len(s.Dump) == 0 {
				return s, errs.Refusedf("point-in-time recovery is off for %s", it.Slug)
			}
			s.Base = true
			if s.WalStart, err = o.engines.WalStart(ctx, it); err != nil {
				return s, err
			}
			if s.WalStop, err = o.engines.WalStop(ctx, it); err != nil {
				return s, err
			}
		}
		if s.Load, err = o.engines.Restore(ctx, it, method, ""); err != nil {
			return s, err
		}
		s.Marker, err = o.engines.DumpMarker(ctx, it)
		return s, err
	}
	var err error
	s.Holders, err = o.mounters(ctx, v)
	return s, err
}

// firstMethod is the engine's first backup method: what a schedule or a
// manual run with no method picks.
func (o *Orchestrator) firstMethod(ctx context.Context, it store.Tile) (string, error) {
	ms, err := o.engines.Methods(ctx, it)
	if err != nil || len(ms) == 0 {
		return "", err
	}
	return ms[0], nil
}

// effectiveMethod is the method a run of v with method really uses: "" is
// the engine's first, and a plain volume has only the tar of it.
func (o *Orchestrator) effectiveMethod(ctx context.Context, v store.Volume, method string) string {
	if _, imported, _ := o.imported(ctx, v); v.InstanceID == nil || imported {
		return backup.KindVolume // whatever a schedule or a caller wrote there
	}
	if method != "" {
		return method
	}
	if it, err := o.instanceTile(ctx, *v.InstanceID); err == nil {
		if m, err := o.firstMethod(ctx, it); err == nil && m != "" {
			return m
		}
	}
	return ""
}

// dumpBeforeDrop backs up the instance a slice lives on, to the panel's
// disk, before on_remove: drop destroys the slice's data. The instance's
// volume sits in the instance tile's env, which is not always the slice's.
func (o *Orchestrator) dumpBeforeDrop(ctx context.Context, _ string, p store.Provision, log io.Writer) error {
	it, err := o.instanceTile(ctx, p.InstanceID)
	if err != nil {
		return err
	}
	m, err := o.operated.Get(ctx, p.InstanceID)
	if err != nil {
		return err
	}
	vs, err := o.volumes.List(ctx, volume.Scope{Kind: "env", ID: it.EnvironmentID})
	if err != nil {
		return err
	}
	vs = slices.DeleteFunc(vs, func(v store.Volume) bool {
		return v.InstanceID == nil || *v.InstanceID != p.InstanceID || IsArchiveVolume(v)
	})
	if len(vs) == 0 {
		return fmt.Errorf("no volume found for the instance holding %s", p.DBName)
	}
	imported := m.OperatorRevisionID != nil
	if !imported {
		vs = vs[:1]
	} else {
		if first, _ := SliceDropBackup(p.DBName, it.Slug); !first {
			return nil
		}
		// the stop needs the instance's lock, and its env may not be the job's
		if rn := jobs.From(ctx); rn != nil {
			ok, err := rn.TryLock(ctx, it.ID)
			if err != nil {
				return err
			}
			if !ok {
				return errs.Conflictf("%s is busy with another job. Nothing was dropped, run it again.", it.Slug)
			}
		}
	}
	local, err := o.localDest(ctx)
	if err != nil {
		return err
	}
	if !imported {
		return o.archiveVolumes(ctx, vs, local, backup.Live, false, log)
	}
	return o.dumpImported(ctx, it, m, vs, local, log)
}

// dumpImported archives every volume of an imported instance while its engine
// is stopped once, so the archives show one moment. The instance lock is held
// from the first archive to the start, and the engine is started again on
// every path that stopped it.
func (o *Orchestrator) dumpImported(ctx context.Context, it store.Tile, m store.OperatedInstance, vs []store.Volume, local store.BackupDest, log io.Writer) error {
	mu := o.engines.Lock(m.ID)
	mu.Lock()
	up, err := o.stopArchiveStart(ctx, it, m, vs, local, log)
	mu.Unlock()
	if err != nil || !up {
		return err
	}
	// the drop runs in the engine, which was just started again
	// another slice's login failing must not hold this drop: it has its own tries
	if err := o.engines.Ready(ctx, it); err != nil {
		_, _ = fmt.Fprintf(log, "warning: %s is not fully back after the backup: %v\n", it.Slug, err)
	}
	return nil
}

// stopArchiveStart is dumpImported with the instance lock held. It reports
// whether the engine was running, and so is to be started and made ready.
func (o *Orchestrator) stopArchiveStart(ctx context.Context, it store.Tile, m store.OperatedInstance, vs []store.Volume, local store.BackupDest, log io.Writer) (bool, error) {
	up, err := o.tiles.AnyRunning(ctx, []Tile{it})
	if err != nil {
		return false, err
	}
	if !up { // already stopped: archive only, and nothing is started
		return false, o.archiveVolumes(ctx, vs, local, backup.Stop, true, log)
	}
	started, err := o.markStopping(ctx, m.ID, it)
	if err != nil {
		return false, err
	}
	resume, err := o.tiles.QuiesceChecked(ctx, []Tile{it})
	if err != nil {
		return false, err // a failed stop keeps the mark
	}
	err = o.archiveVolumes(ctx, vs, local, backup.Stop, true, log)
	if rerr := resume(); rerr != nil {
		return false, errors.Join(err, rerr)
	}
	started()
	return true, err
}

// archiveVolumes writes one archive of each volume, the way a drop's backup
// does. held: the caller holds the instance lock and has stopped the engine.
func (o *Orchestrator) archiveVolumes(ctx context.Context, vs []store.Volume, local store.BackupDest, mode string, held bool, log io.Writer) error {
	for _, row := range vs {
		v, org, _, err := o.volumeFacts(ctx, row.ID)
		if err != nil {
			return err
		}
		sub, err := o.subject(ctx, v, "") // the engine's first method, as a scheduled backup picks
		if err != nil {
			return err
		}
		if held { // tar must not take the lock again, nor stop what is stopped
			sub.Lock, sub.Stopping = nil, nil
		}
		_, err = o.backup.Backup(ctx, sub, fbackup.Spec{Dest: local, Prefix: backup.Prefix(org, v.ID, ""), Trigger: "manual", Mode: mode, Held: held, VerifyStored: true}, log)
		if err != nil {
			return err
		}
	}
	return nil
}

func (o *Orchestrator) instanceTile(ctx context.Context, instanceID string) (store.Tile, error) {
	m, err := o.operated.Get(ctx, instanceID)
	if err != nil {
		return store.Tile{}, err
	}
	return o.tiles.Get(ctx, m.TileID)
}

// volumeFacts: the row, its org, and its backup methods.
func (o *Orchestrator) volumeFacts(ctx context.Context, id string) (store.Volume, string, []string, error) {
	v, err := o.volumes.Get(ctx, id)
	if err != nil {
		return v, "", nil, err
	}
	org, err := o.volumeOrg(ctx, v)
	if err != nil {
		return v, "", nil, err
	}
	ms, err := o.methods(ctx, v)
	return v, org, ms, err
}

// volumeOrg walks a volume's scope up to its org.
func (o *Orchestrator) volumeOrg(ctx context.Context, v store.Volume) (string, error) {
	return o.scopeOrg(ctx, v.ScopeKind, v.ScopeID)
}

func (o *Orchestrator) scopeOrg(ctx context.Context, kind, id string) (string, error) {
	switch kind {
	case "org":
		return id, nil
	case "env":
		e, err := o.envs.Get(ctx, id)
		if err != nil {
			return "", err
		}
		id = e.StackID
	}
	st, err := o.stacks.Get(ctx, id)
	return st.OrgID, err
}

func (o *Orchestrator) localDest(ctx context.Context) (store.BackupDest, error) {
	return o.backups.EnsureLocal(ctx, filepath.Join(o.cfg.DataDir, "backups"))
}

// panelFixedKeep is how many manual, pre-restore and pre-upgrade archives stay; only the
// scheduled ones follow panel_backup_keep.
const panelFixedKeep = 14

// panelBackup archives the panel under trigger schedule, manual or upgrade,
// each with its own prefix and prune. A scheduled run goes to
// panel_backup_dest (a global destination; local when unset or gone, with a
// warning in the log) and keeps panel_backup_keep. A manual one goes to
// destID (the one Back up now picked, "" local) and the pre-upgrade archive
// stays local; both keep panelFixedKeep.
func (o *Orchestrator) panelBackup(ctx context.Context, log io.Writer, trigger, destID string) (store.BackupRun, error) {
	ctx, err := o.withController(ctx)
	if err != nil {
		return store.BackupRun{}, err
	}
	dest, err := o.localDest(ctx)
	if err != nil {
		return store.BackupRun{}, err
	}
	keep := panelFixedKeep
	id := ""
	switch trigger {
	case "schedule":
		if id, err = o.settings.Get(ctx, "panel_backup_dest"); err != nil {
			return store.BackupRun{}, err
		}
		if keep, err = o.settings.Int(ctx, "panel_backup_keep"); err != nil {
			return store.BackupRun{}, err
		}
	case "manual":
		id = destID
	}
	if id != "" {
		d, err := o.backups.Get(ctx, id)
		if err == nil && d.OrgID != nil {
			err = errs.ErrNotFound
		}
		if err != nil {
			_, _ = fmt.Fprintf(log, "warning: panel backup destination %s is gone (%v); using the local one\n", id, err)
		} else {
			dest = d
		}
	}
	r, err := o.panelBackupTo(ctx, log, trigger, dest, keep)
	if err != nil || trigger != "schedule" || dest.Kind != "local" {
		return r, err
	}
	// The archive keys live only in the panel database: a scheduled backup on
	// this box's disk also goes to an off-box destination when there is one,
	// so losing the box does not lose the keys to the volume backups.
	off, ok, err := o.offBoxDest(ctx)
	if err != nil || !ok {
		return r, err
	}
	_, err = o.panelBackupTo(ctx, log, trigger, off, keep)
	return r, err
}

// offBoxDest is the first admin destination that is not this server's disk.
func (o *Orchestrator) offBoxDest(ctx context.Context) (store.BackupDest, bool, error) {
	ds, err := o.backups.Global(ctx)
	if err != nil {
		return store.BackupDest{}, false, err
	}
	for _, d := range ds {
		if d.Kind != "local" {
			// Global blanks the keys; the flow needs them.
			full, err := o.backups.Get(ctx, d.ID)
			return full, err == nil, err
		}
	}
	return store.BackupDest{}, false, nil
}

func (o *Orchestrator) panelBackupTo(ctx context.Context, log io.Writer, trigger string, dest store.BackupDest, keep int) (store.BackupRun, error) {
	_, _ = fmt.Fprintf(log, "panel backup to %s\n", dest.Name)
	// rollMu: no controller cert renewal or root rollover rewrites key files
	// while they are copied. Nothing here takes rolloverMu, so no lock order
	// to keep; a revoke holds rollMu up to controllerAckBound, and the backup
	// waits that out.
	// ponytail: rollMu also keeps a tick from re-announcing or swapping the
	// root mid-revoke, so it cannot drop over the wait. A shorter wait needs
	// an inner lock for the file writes alone, losing the one-moment copy of
	// the database and files during break glass.
	var lock sync.Locker
	if o.cluster != nil {
		lock = &o.cluster.rollMu
	}
	pub, gen := o.recovery()
	masterGen, _ := MasterGen(o.cfg.DataDir)
	return o.backup.PanelBackup(ctx, fbackup.Panel{
		Lock: lock,
		Vacuum: func(ctx context.Context, path string) error {
			_, err := o.db.ExecContext(ctx, "VACUUM INTO ?", path)
			return err
		},
		Caddy: func(ctx context.Context, w io.Writer) error {
			// live: the proxy keeps writing (ACME renewals) while it is read.
			if _, err := o.docker.InspectVolume(ctx, installspec.ProxyVolume); err != nil {
				return err
			}
			return o.docker.TarVolume(ctx, installspec.ProxyVolume, w, true)
		},
		Trigger:     trigger,
		MasterKey:   o.cfg.SecretsKey,
		Version:     o.cfg.Version,
		InstallID:   o.cfg.InstallID,
		DataDir:     o.cfg.DataDir,
		RecoveryPub: pub,
		RecoveryGen: gen,
		MasterGen:   masterGen,
	}, dest, keep, log)
}

// ---- recovery key ----

// ensureRecoveryKey loads this box's recovery public key. A box with none
// (a dev tree, or an install from before the key) makes the pair now: the
// public half and generation 1 are kept, the private half waits in
// RecoveryPendingFile until an admin has saved it (Server settings, Keys).
func ensureRecoveryKey(dataDir string) (string, int, error) {
	pub, gen, err := installspec.LoadRecovery(dataDir)
	if err != nil || pub != "" {
		return pub, gen, err
	}
	pub, _, err = newRecoveryKey(dataDir, 1)
	return pub, 1, err
}

// newRecoveryKey makes a pair, writes the private half as pending, then the
// public half at gen. In that order: a crash between leaves a pending key the
// box does not use (pendingKey ignores it), never a public key whose private
// half exists nowhere.
func newRecoveryKey(dataDir string, gen int) (pub, priv string, err error) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		return "", "", err
	}
	if err := installspec.WriteKeyFile(filepath.Join(dataDir, installspec.RecoveryPendingFile), []byte(id.String()+"\n")); err != nil {
		return "", "", err
	}
	pub = id.Recipient().String()
	return pub, id.String(), installspec.SaveRecovery(dataDir, pub, gen)
}

func (o *Orchestrator) recovery() (string, int) {
	o.recMu.Lock()
	defer o.recMu.Unlock()
	return o.recPub, o.recGen
}

// pendingKey is the private half still waiting to be saved, "" when it was
// confirmed or does not belong to the box's current public key.
func (o *Orchestrator) pendingKey() string {
	pub, _ := o.recovery()
	b, err := os.ReadFile(filepath.Join(o.cfg.DataDir, installspec.RecoveryPendingFile))
	if err != nil {
		return ""
	}
	id, err := age.ParseX25519Identity(strings.TrimSpace(string(b)))
	if err != nil || id.Recipient().String() != pub {
		return ""
	}
	return id.String()
}

// RecoveryStatus is what the Backups tab shows: the key generation and
// whether its private half is still unsaved (the warning stays until then).
func (o *Orchestrator) RecoveryStatus() (gen int, unsaved bool) {
	_, gen = o.recovery()
	return gen, o.pendingKey() != ""
}

// RevealRecoveryKey returns the unsaved private half, behind the admin's
// password. Until ConfirmRecoveryKey it can be shown again.
func (o *Orchestrator) RevealRecoveryKey(ctx context.Context, userID, password string, meta RequestMeta) (string, error) {
	if err := o.checkPassword(ctx, userID, password, "show recovery key", meta); err != nil {
		return "", err
	}
	k := o.pendingKey()
	if k == "" {
		return "", errs.Refusedf("the recovery key was already saved; rotate it to get a new one")
	}
	return k, nil
}

// ConfirmRecoveryKey is "I've saved it": the box drops the private half and
// holds only the public one from here on.
func (o *Orchestrator) ConfirmRecoveryKey() error {
	err := os.Remove(filepath.Join(o.cfg.DataDir, installspec.RecoveryPendingFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// RotateRecoveryKey makes a new pair behind the admin's password and
// returns the private half, generation + 1. Archives already made keep the
// old key. Refused while the current key is unsaved: rotating would lose it.
func (o *Orchestrator) RotateRecoveryKey(ctx context.Context, userID, password string, meta RequestMeta) (string, error) {
	if err := o.checkPassword(ctx, userID, password, "rotate recovery key", meta); err != nil {
		return "", err
	}
	if o.pendingKey() != "" {
		return "", errs.Refusedf("save the current recovery key first")
	}
	o.recMu.Lock()
	defer o.recMu.Unlock()
	pub, priv, err := newRecoveryKey(o.cfg.DataDir, o.recGen+1)
	if err != nil {
		return "", err
	}
	o.recPub, o.recGen = pub, o.recGen+1
	return priv, nil
}
