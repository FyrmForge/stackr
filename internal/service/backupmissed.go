package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// AlertBackupStale fires when a scheduled volume has no good backup for two
// of its intervals.
const AlertBackupStale = "backup.stale"

// nextAfter is the scheduler's next firing after t. A line with no CRON_TZ
// runs in the process's local time, which cron reads from t's location.
func nextAfter(sc cron.Schedule, t time.Time) time.Time { return sc.Next(t.In(time.Local)) }

// scheduleInterval is the longest gap between firings of s over the last two
// and the next few, read from its cron line the way the scheduler reads it, so
// an uneven line (0 3 * * 1,3) or a clock change never reads short. ok is
// false for a line that will not parse.
func scheduleInterval(s store.BackupSchedule, now time.Time) (time.Duration, bool) {
	sc, err := parseSchedule(s)
	if err != nil {
		return 0, false
	}
	n1 := nextAfter(sc, now)
	n2 := nextAfter(sc, n1)
	if n1.IsZero() || n2.IsZero() {
		return 0, false
	}
	longest := n2.Sub(n1)
	for t, i := now.Add(-2*longest), 0; i < 8; i++ {
		n := nextAfter(sc, t)
		m := nextAfter(sc, n)
		if n.IsZero() || m.IsZero() {
			break
		}
		longest, t = max(longest, m.Sub(n)), n
	}
	return longest, true
}

// parseSchedule reads s's cron line the way the scheduler does.
func parseSchedule(s store.BackupSchedule) (cron.Schedule, error) {
	spec := s.Cron
	if s.Timezone != "" {
		spec = "CRON_TZ=" + s.Timezone + " " + s.Cron
	}
	return cron.ParseStandard(spec)
}

// firingMissed is true when s should have fired since its last run.
func firingMissed(s store.BackupSchedule, last, now time.Time) bool {
	sc, err := parseSchedule(s)
	if err != nil {
		return false
	}
	next := nextAfter(sc, last)
	return !next.IsZero() && now.After(next)
}

// supersededRuns are the windows (a job's start to its finish) of the backup
// jobs a newer job replaced, per schedule: a run row made inside one is not a
// run (see backupWatch).
type supersededRuns map[string][][2]time.Time

func (m supersededRuns) has(scheduleID string, at time.Time) bool {
	for _, w := range m[scheduleID] {
		if !at.Before(w[0]) && !at.After(w[1]) {
			return true
		}
	}
	return false
}

func (o *Orchestrator) supersededRuns(ctx context.Context) supersededRuns {
	out := supersededRuns{}
	js, err := o.jobRows.List(ctx, job.Superseded)
	if err != nil {
		return out
	}
	for _, j := range js {
		var p backupJob
		if j.Kind != string(kindBackup) || j.StartedAt == nil || j.FinishedAt == nil || json.Unmarshal([]byte(j.Payload), &p) != nil || p.ScheduleID == "" {
			continue // one that never started made no run row
		}
		out[p.ScheduleID] = append(out[p.ScheduleID], [2]time.Time{*j.StartedAt, *j.FinishedAt})
	}
	return out
}

type vol struct {
	interval time.Duration
	since    time.Time // the oldest schedule's creation
}

// backupWatch runs at boot and daily (dailyChores). A schedule that should
// have fired since its newest run missed a firing (the panel was down): it runs
// once now, unless a job of that schedule is queued, waiting or running. Every
// run that ended counts as a run, whatever its outcome: a failed or cut one has
// an open problem whose retries own the next try, and a user's cancel is a
// decision. Only a superseded one does not count, its replacement is the run.
// A volume whose newest good run is older than two intervals raises the
// backup.stale alert; a good run clears it.
func (o *Orchestrator) backupWatch(ctx context.Context) {
	ss, err := o.backups.AllSchedules(ctx)
	if err != nil {
		slog.Warn("backup: watch not run", "err", err)
		return
	}
	now := time.Now().UTC()
	vols := map[string]*vol{}
	replaced := o.supersededRuns(ctx)
	live := o.liveBackupJobs(ctx)
	for _, s := range ss {
		iv, ok := scheduleInterval(s, now)
		if !ok {
			continue
		}
		runs, err := o.store.BackupRuns.ListByVolume(ctx, s.VolumeID)
		if err != nil {
			continue
		}
		last := s.CreatedAt
		for _, r := range runs {
			if r.ScheduleID != nil && *r.ScheduleID == s.ID && r.CreatedAt.After(last) && !replaced.has(s.ID, r.CreatedAt) {
				last = r.CreatedAt
			}
		}
		if firingMissed(s, last, now) && !live.scheds[s.ID] {
			slog.Info("backup: catching up a missed schedule", "schedule", s.ID, "volume", s.VolumeID)
			if err := o.queueScheduled(ctx, s, true); err != nil {
				slog.Warn("backup: catch-up not queued", "schedule", s.ID, "err", err)
			}
		}
		if o.volumeOrphaned(ctx, s.VolumeID) {
			continue // a removed volume is not watched for a stale backup
		}
		v := vols[s.VolumeID]
		if v == nil {
			v = &vol{interval: iv, since: s.CreatedAt}
			vols[s.VolumeID] = v
		}
		v.interval = min(v.interval, iv)
		if s.CreatedAt.Before(v.since) {
			v.since = s.CreatedAt
		}
	}
	for id, v := range vols {
		o.staleAlert(ctx, id, v.interval, v.since, now)
	}
	// A volume without a schedule is a choice, not a problem: clear the old
	// "has no backup" rows.
	o.sweep(ctx, "backup.none.", func(string) bool { return false })
	// Rows of a volume with no schedule left go.
	o.sweep(ctx, "backup.stale.", func(rest string) bool { _, ok := vols[rest]; return ok })
}

func staleKey(volumeID string) string { return "alert.backup.stale." + volumeID }

// staleAlert alerts once when the newest good run of a volume is over two
// intervals old (or, with no good run, the schedule is). A good run clears it.
func (o *Orchestrator) staleAlert(ctx context.Context, volumeID string, interval time.Duration, since, now time.Time) {
	runs, err := o.store.BackupRuns.ListByVolume(ctx, volumeID)
	if err != nil {
		return
	}
	good := since
	for _, r := range runs {
		if r.Status == backup.Done && r.ObjectKey != "" && r.CreatedAt.After(good) {
			good = r.CreatedAt
		}
	}
	key := staleKey(volumeID)
	_, was, err := o.store.Settings.Get(ctx, key)
	if err != nil {
		return
	}
	if now.Sub(good) <= 2*interval {
		o.clearProblem(ctx, key)
		if was {
			_ = o.store.Settings.Delete(ctx, key)
		}
		return
	}
	slug := volumeID
	if v, err := o.volumes.Get(ctx, volumeID); err == nil {
		slug = v.Slug
	} else if errors.Is(err, errs.ErrNotFound) {
		return
	}
	msg := fmt.Sprintf("No good backup of %s in %s.", slug, agoWords(now.Sub(good)))
	o.openProblem(ctx, key, SevWarning, msg)
	if !was && o.store.Settings.Set(ctx, key, "1") == nil {
		o.alert(Alert{Event: AlertBackupStale, Severity: SevWarning, Subject: slug, Message: msg})
	}
}

// agoWords reads a span as "3 days", or "5 hours" under two days.
func agoWords(d time.Duration) string {
	if d < 48*time.Hour {
		return fmt.Sprintf("%d hours", int(d.Hours()))
	}
	return fmt.Sprintf("%d days", int(d.Hours()/24))
}
