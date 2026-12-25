package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	fbackup "github.com/FyrmForge/stackr/internal/service/internal/flow/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/robfig/cron/v3"
)

// retryBackoff is the wait after attempt k fails: the cron firing is attempt
// 0, then 1, 2 and on are the automatic retries. The last step repeats, so a
// weekly schedule does not sit a week on one outage; the next firing takes
// over when it would come first.
var retryBackoff = [...]time.Duration{15 * time.Minute, time.Hour, 4 * time.Hour}

// attempt says which run a backup result is for. The zero one is a cron firing.
type attempt struct {
	Retry  int  // the attempt number, 0 for a cron firing or a pressed Retry
	Auto   bool // queued by the retry pass (automatic or pressed Retry)
	Manual bool // a manual panel run
	// Dest is where a manual panel run really went ("" = local), which can
	// differ from the one asked for: a gone destination falls back to local.
	Dest    string
	HasDest bool
}

// arm sets the row's next try after attempt k failed at now. firing is the
// schedule's own next firing, zero when unknown. A try that would land at or
// after the firing is left to the firing.
func (r *problemRow) arm(k int, now, firing time.Time) {
	r.Tries = k + 1
	if t := now.Add(retryBackoff[min(k, len(retryBackoff)-1)]); firing.IsZero() || t.Before(firing) {
		r.NextAt, r.Due = t, true
		return
	}
	r.NextAt, r.Due = firing, false
}

// disarm is no automatic retry at all.
func (r *problemRow) disarm() { r.NextAt, r.Due, r.Tries = time.Time{}, false, 0 }

// causeOf is why a backup failed, when the destination said so.
func causeOf(err error) (cause, text string) {
	var de *fbackup.DestError
	if errors.As(err, &de) {
		return "backup|" + de.DestID + "|" + de.Class, de.Text
	}
	return "", ""
}

// cutOff is a run that ended because the panel stopped it, not because a
// destination failed: the 12 hour cap, or a restart. Each has a class of its
// own with no destination, so runs cut together are one group.
func cutOff(cause, err error) error {
	if errors.Is(cause, context.DeadlineExceeded) {
		return &fbackup.DestError{Class: "cap", Text: "stopped after 12 hours", Err: err}
	}
	return &fbackup.DestError{Class: "restart", Text: "cut off by a panel restart", Err: err}
}

// pausedCause is the cause of a saved-but-paused row. It names the row, so
// two of them never merge into one group with a text that fits only one.
func pausedCause(alertKey string) string { return "backup|paused|" + alertKey }

func pausedRow(r problemRow) bool { return strings.HasPrefix(r.Cause, "backup|paused|") }

// nextFiring is the next time the schedule behind a backup problem key
// ("schedule.<id>" or "panel") fires on its own; ok is false when nothing
// will (a deleted schedule, a disabled panel backup). A cron line that will
// not parse still retries: firing is zero.
func (o *Orchestrator) nextFiring(ctx context.Context, key string, now time.Time) (firing time.Time, ok bool) {
	if id, sched := strings.CutPrefix(key, "schedule."); sched {
		s, err := o.backups.GetSchedule(ctx, id)
		if err != nil {
			return time.Time{}, false
		}
		sc, err := parseSchedule(s)
		if err != nil {
			return time.Time{}, true
		}
		return nextAfter(sc, now), true
	}
	on, _ := o.settings.Get(ctx, "panel_backup_enabled")
	if v, _ := strconv.ParseBool(strings.TrimSpace(on)); !v {
		return time.Time{}, false
	}
	spec, _ := o.settings.Get(ctx, "panel_backup_schedule")
	sc, err := cron.ParseStandard(strings.TrimSpace(spec))
	if err != nil {
		return time.Time{}, true
	}
	return nextAfter(sc, now), true
}

// failBackupProblem opens the backup problem of a failed run and records
// its cause and next try. A dismissed problem comes back only when a run the
// schedule itself started fails; a retry or a manual run keeps it hidden. A
// failed manual panel run keeps the pending retry fields; with none, the next
// scheduled run is shown as the next try.
func (o *Orchestrator) failBackupProblem(ctx context.Context, alertKey, msg string, err error, a attempt) {
	cause, text := causeOf(err)
	var sp *fbackup.SavedPausedError
	paused := errors.As(err, &sp)
	if paused {
		cause, text = pausedCause(alertKey), ""
	}
	now := time.Now().UTC()
	firing, ok := o.nextFiring(ctx, strings.TrimPrefix(alertKey, "alert.backup."), now)
	o.updateProblem(ctx, alertKey, SevCritical, msg, func(r *problemRow) {
		r.Cause, r.CauseText = cause, text
		if !a.Auto && !a.Manual {
			r.Dismissed, r.DismissedAt = false, time.Time{}
		}
		switch {
		case paused:
			r.disarm() // the archive is good: a retry would only store and prune another
		case a.Manual:
			if ok && r.NextAt.IsZero() {
				r.NextAt = firing // no retry of its own: the schedule's run is the next try
			}
		case !ok:
			r.disarm()
		default:
			r.arm(a.Retry, now, firing)
		}
	})
}

// backupGood is what a good run of p (to dest, "" = local) clears besides
// its own schedule's problem: the volume's no-recent-backup problem, and,
// for a manual run, the failing schedules that send to the same place by the
// same method. A copy on the local disk does not prove S3 works, and a dump
// does not prove the base backup works.
func (o *Orchestrator) backupGood(ctx context.Context, p backupJob, dest string) {
	_ = o.store.Settings.Delete(ctx, staleKey(p.VolumeID))
	o.clearProblem(ctx, staleKey(p.VolumeID))
	if p.ScheduleID != "" {
		return
	}
	ss, err := o.backups.Schedules(ctx, p.VolumeID)
	if err != nil {
		return
	}
	v, err := o.volumes.Get(ctx, p.VolumeID)
	if err != nil {
		return
	}
	method := o.effectiveMethod(ctx, v, p.Method)
	for _, s := range ss {
		if o.scheduleDest(ctx, s) == dest && o.effectiveMethod(ctx, v, s.Method) == method {
			key := "alert.backup.schedule." + s.ID
			_ = o.store.Settings.Delete(ctx, key)
			o.clearProblem(ctx, key)
		}
	}
}

// scheduleDest is where s really sends: its destination, "" for local; a
// base backup goes to the point-in-time destination.
func (o *Orchestrator) scheduleDest(ctx context.Context, s store.BackupSchedule) string {
	id := ""
	if s.DestID != nil {
		id = o.destRef(ctx, *s.DestID)
	}
	if s.Method == "base" {
		if v, org, _, err := o.volumeFacts(ctx, s.VolumeID); err == nil {
			if d, err := o.pitrDest(ctx, org, v); err == nil {
				if d.Kind == "local" {
					return ""
				}
				return d.ID
			}
		}
	}
	return id
}

// markRetry makes the problem row of key due now, tries reset; false when
// there is no such row.
func (o *Orchestrator) markRetry(ctx context.Context, key string, now time.Time) bool {
	return o.editProblem(ctx, key, func(r *problemRow) {
		r.Tries, r.Due, r.NextAt = 0, true, now
	})
}

// handoverGrace is how long a row handed to the cron may sit past its
// firing before the retry pass takes it back: the firing itself is queued
// in that time, and a firing that never ran (a skip, a panel that was down)
// would otherwise leave the problem with nobody trying.
const handoverGrace = 2 * time.Minute

// due is whether the retry pass should queue this row now. A row armed for a
// retry is due at its time; one handed to the cron is due once its firing is
// over by handoverGrace; a disarmed row (zero time) never.
func (r problemRow) due(now time.Time) bool {
	switch {
	case r.NextAt.IsZero():
		return false
	case r.Due:
		return !r.NextAt.After(now)
	}
	return now.Sub(r.NextAt) > handoverGrace
}

// retryResult is what the pass did with one due row.
type retryResult int

const (
	retryQueued  retryResult = iota + 1 // a run was queued
	retryBusy                           // another backup holds the volume or panel: it stays due
	retryOffline                        // the volume's node is offline: moved to its next step
	retryGone                           // its subject is gone: the row was cleared
)

// retryBackups is retryPass that says how many runs it queued.
func (o *Orchestrator) retryBackups(ctx context.Context, now time.Time) int {
	n := 0
	for _, r := range o.retryPass(ctx, now) {
		if r == retryQueued {
			n++
		}
	}
	return n
}

// retryPass queues every due backup retry (the caller holds retryMu). Its
// job is queued, then the row moves to its following step (the job's own
// failure does the same, so the order does not matter and a skip or cancel
// never loses the chain). A busy volume or panel leaves the row due for the
// next pass, so two schedules on one volume run one after the other and none
// is superseded. It answers per problem key.
func (o *Orchestrator) retryPass(ctx context.Context, now time.Time) map[string]retryResult {
	out := map[string]retryResult{}
	rows, err := o.store.Settings.ListPrefix(ctx, problemPrefix+"backup.")
	if err != nil {
		return out
	}
	keys := make([]string, 0, len(rows))
	for k := range rows {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		var r problemRow
		if json.Unmarshal([]byte(rows[k]), &r) != nil || !r.due(now) {
			continue
		}
		key := strings.TrimPrefix(k, problemPrefix)
		if res := o.retryOne(ctx, key, r.Tries, now); res != 0 {
			out[key] = res
		}
	}
	return out
}

func (o *Orchestrator) retryOne(ctx context.Context, key string, k int, now time.Time) retryResult {
	rest := strings.TrimPrefix(key, "backup.")
	var (
		queue func() error
		keys  []string
	)
	if id, ok := strings.CutPrefix(rest, "schedule."); ok {
		s, err := o.backups.GetSchedule(ctx, id)
		if errors.Is(err, errs.ErrNotFound) || (err == nil && o.volumeOrphaned(ctx, s.VolumeID)) {
			o.dropBackupRow(ctx, key) // its subject went: nothing to retry
			return retryGone
		}
		if err != nil {
			return 0
		}
		if o.volumeNodeUp(ctx, s.VolumeID) != nil {
			// like a skipped firing: the row moves on and shows its next try
			firing, ok := o.nextFiring(ctx, rest, now)
			o.editProblem(ctx, key, func(r *problemRow) {
				if !r.due(now) || r.Tries != k {
					return
				}
				if ok {
					r.arm(k, now, firing)
				} else {
					r.disarm()
				}
			})
			return retryOffline
		}
		lock := "volume:" + s.VolumeID
		keys = []string{lock}
		held, err := o.stopLocks(ctx, s.VolumeID, s.Method, s.Mode)
		if err != nil {
			return retryBusy // the row stays due
		}
		queue = func() error {
			_, err := o.enqueueExclusive(ctx, kindBackup, backupJob{ScheduleID: s.ID, VolumeID: s.VolumeID, Retry: k, Auto: true},
				keys, errs.Conflictf("a backup of this volume is already queued"), append(held, lock)...)
			return err
		}
	} else if rest == "panel" {
		keys = []string{"panel-backup:scheduled"}
		queue = func() error {
			_, err := o.enqueueExclusive(ctx, kindPanelBackup, panelBackupJob{Scheduled: true, Retry: k, Auto: true},
				keys, errs.Conflictf("a panel backup is already queued"), o.panelLock(true)...)
			return err
		}
	} else {
		return 0
	}
	// Queue first: the job row says "running" from then on, with no moment
	// the banner shows neither the old state nor the new one.
	if queue() != nil {
		return retryBusy // busy or refused: the row stays due, shown as waiting
	}
	firing, ok := o.nextFiring(ctx, rest, now)
	o.editProblem(ctx, key, func(r *problemRow) {
		if !r.due(now) || r.Tries != k {
			return // the run already failed fast and moved it on, or it cleared
		}
		if ok {
			r.arm(k, now, firing)
		} else {
			r.disarm()
		}
	})
	return retryQueued
}

// dropBackupRow deletes a backup problem row and its alert row.
func (o *Orchestrator) dropBackupRow(ctx context.Context, key string) {
	_ = o.store.Settings.Delete(ctx, "alert."+key)
	o.clearProblem(ctx, "alert."+key)
}

// editProblem edits a stored problem row in place; false when there is none.
func (o *Orchestrator) editProblem(ctx context.Context, key string, f func(*problemRow)) bool {
	o.problemMu.Lock()
	defer o.problemMu.Unlock()
	old, ok, err := o.store.Settings.Get(ctx, problemPrefix+key)
	if err != nil || !ok {
		return false
	}
	var r problemRow
	if json.Unmarshal([]byte(old), &r) != nil {
		return false
	}
	f(&r)
	b, _ := json.Marshal(r)
	if string(b) != old {
		_ = o.store.Settings.Set(ctx, problemPrefix+key, string(b))
	}
	return true
}

// volumeOrphaned is a volume dropped from its stack file, kept for the
// retention window.
func (o *Orchestrator) volumeOrphaned(ctx context.Context, volumeID string) bool {
	v, err := o.volumes.Get(ctx, volumeID)
	return err == nil && v.OrphanedAt != nil
}

func (o *Orchestrator) scheduleOrphaned(ctx context.Context, scheduleID string) bool {
	s, err := o.backups.GetSchedule(ctx, scheduleID)
	return err == nil && o.volumeOrphaned(ctx, s.VolumeID)
}

// destRef is a destination as a run reports it: "" for the local one, which
// a schedule or a manual run may also name by its row id.
func (o *Orchestrator) destRef(ctx context.Context, id string) string {
	if id == "" {
		return ""
	}
	if d, err := o.backups.Get(ctx, id); err == nil && d.Kind == "local" {
		return ""
	}
	return id
}

// causeDest is the destination id inside a row's cause, "" when it has none.
func causeDest(cause string) string {
	if p := strings.Split(cause, "|"); len(p) == 3 && p[0] == "backup" {
		return p[1]
	}
	return ""
}

// manualPanelAbout is whether a manual panel run to dest speaks for the
// panel problem. With the panel schedule on, only a run to the problem's own
// destination does: the one in its cause (a scheduled copy to local disk also
// goes off-box, so the cause can name another than the schedule), else the
// scheduled one. With the schedule off every run does.
func (o *Orchestrator) manualPanelAbout(ctx context.Context, dest string) bool {
	if _, on := o.nextFiring(ctx, "panel", time.Now()); !on {
		return true
	}
	if v, ok, _ := o.store.Settings.Get(ctx, problemPrefix+"backup.panel"); ok {
		var r problemRow
		if json.Unmarshal([]byte(v), &r) == nil && causeDest(r.Cause) != "" {
			return dest == causeDest(r.Cause)
		}
	}
	id, _ := o.settings.Get(ctx, "panel_backup_dest")
	return dest == o.destRef(ctx, id)
}

// reportInterrupted opens the problem of each run boot closed after a hard
// kill: a schedule's run (not a manual or pre-upgrade one) and a scheduled
// panel run. An open row keeps its place in the retry chain. A removed
// volume's schedule opens nothing (backupResult). A run the shutdown recorded
// itself was reported then and is not among these.
func (o *Orchestrator) reportInterrupted(ctx context.Context, runs []store.BackupRun) {
	for _, r := range runs {
		err := cutOff(context.Canceled, errors.New(r.Error))
		switch {
		case r.Kind == backup.KindPanel && r.Trigger == "schedule":
			o.backupResult(ctx, "panel", "", "the panel database", err, o.chainPlace("panel"))
		case r.Kind == backup.KindVolume && r.ScheduleID != nil && r.VolumeID != nil:
			subject := "volume " + *r.VolumeID
			if v, verr := o.store.Volumes.Get(ctx, *r.VolumeID); verr == nil {
				subject = "volume " + v.Slug
			}
			o.backupResult(ctx, "schedule."+*r.ScheduleID, o.volumeNode(ctx, *r.VolumeID), subject, err, o.chainPlace("schedule."+*r.ScheduleID))
		}
	}
}

// chainPlace is the attempt a run cut by a restart counts as: the retry the
// open row was waiting on, so a restart does not send the chain back to its
// first step; a cron firing when no row is open.
func (o *Orchestrator) chainPlace(key string) attempt {
	v, ok, _ := o.store.Settings.Get(context.Background(), problemPrefix+"backup."+key)
	var row problemRow
	if !ok || json.Unmarshal([]byte(v), &row) != nil || row.Tries == 0 {
		return attempt{}
	}
	return attempt{Retry: row.Tries - 1, Auto: true}
}
