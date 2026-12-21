package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
)

const groupPrefix = "group."

// storedProblem is a problem row with what the read side works out of it.
type storedProblem struct {
	Problem
	row     problemRow
	cause   string // the row's, or "backup.stale" for a stale one
	text    string
	what    string // "Backup of volume x", "Panel backup"
	volume  string // volume id, for a backup row
	schedID string // a schedule row's id; "" for the panel row
	cron    string // a schedule row's cron line
	method  string
	mode    string
}

// causeStale groups the volumes that have no recent good backup.
const causeStale = "backup.stale"

// groupProblems turns the stored rows into what the banner shows: dismissed
// ones left out, rows of one cause merged into one problem with members.
func (o *Orchestrator) groupProblems(ctx context.Context, ss []storedProblem) []Problem {
	hasBackup := false
	failing := map[string]int{}             // volume id -> visible schedule problems
	failDismissed := map[string]time.Time{} // volume id -> latest dismissal of a failing row
	for i := range ss {
		s := &ss[i]
		s.CanDismiss, s.NextTry, s.cause, s.text = true, s.row.NextAt, s.row.Cause, s.row.CauseText
		if o.describeBackup(ctx, s) {
			hasBackup = true
		}
		if s.CanRetry && s.volume != "" {
			if s.row.Dismissed {
				failDismissed[s.volume] = laterOf(failDismissed[s.volume], s.row.DismissedAt)
				if s.row.DismissedAt.IsZero() {
					failing[s.volume]++ // dismissed before the time was kept: stays hidden
				}
			} else {
				failing[s.volume]++
			}
		}
	}
	var live liveBackups
	if hasBackup {
		live = o.liveBackupJobs(ctx)
	}
	now := time.Now()
	ivs := map[string]time.Duration{}
	groups := map[string][]*storedProblem{}
	var causes []string
	var out []Problem
	for i := range ss {
		s := &ss[i]
		s.Name += clashSuffix(ss, s)
		stale := strings.HasPrefix(s.Key, "backup.stale.")
		if stale && failing[s.volume] > 0 {
			continue // the failing schedule says more
		}
		if stale && o.staleHidden(ctx, s, failDismissed[s.volume], now, ivs) {
			continue
		}
		if s.CanRetry { // a backup row: the jobs table says whether it runs
			s.Trying = live.panel && s.schedID == "" || live.scheds[s.schedID] && s.schedID != ""
			// a try time that has passed is a run waiting to start, handed-over
			// rows included (the pass itself keeps its two minutes of grace)
			s.Waiting = !s.Trying && !s.row.NextAt.IsZero() && !s.row.NextAt.After(now)
			s.CanRetry = !s.Trying && !s.Waiting
		}
		if !s.NextTry.After(now) {
			s.NextTry = time.Time{} // never a try time in the past
		}
		if s.row.Dismissed && !stale {
			continue
		}
		if s.cause == "" {
			out = append(out, s.Problem)
			continue
		}
		if groups[s.cause] == nil {
			causes = append(causes, s.cause)
		}
		groups[s.cause] = append(groups[s.cause], s)
	}
	for _, c := range causes {
		out = append(out, groupOf(c, groups[c]))
	}
	return out
}

func laterOf(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// staleHidden is true while a stale row is still waiting out a dismissal, its
// own or a failing row's of the same volume: one schedule interval (the
// smallest of the volume's) from the dismissal. A dismissal with no time kept,
// or an interval that cannot be read, stays hidden. Read only, no write.
func (o *Orchestrator) staleHidden(ctx context.Context, s *storedProblem, failAt, now time.Time, ivs map[string]time.Duration) bool {
	at := failAt
	if s.row.Dismissed {
		if s.row.DismissedAt.IsZero() {
			return true
		}
		at = laterOf(at, s.row.DismissedAt)
	}
	if at.IsZero() {
		return false
	}
	iv, ok := ivs[s.volume]
	if !ok {
		if ss, err := o.backups.Schedules(ctx, s.volume); err == nil {
			for _, sc := range ss {
				if d, ok := scheduleInterval(sc, now); ok && (iv == 0 || d < iv) {
					iv = d
				}
			}
		}
		ivs[s.volume] = iv
	}
	return iv == 0 || now.Before(at.Add(iv))
}

// clashSuffix tells apart rows of one volume with one cause: the schedule's
// cron line, and the method or mode too when the cron lines are no help.
// Rows with no twin get no suffix.
func clashSuffix(ss []storedProblem, s *storedProblem) string {
	if s.cron == "" {
		return ""
	}
	var twins []*storedProblem
	for i := range ss {
		if t := &ss[i]; t.cron != "" && t.volume == s.volume && t.cause == s.cause {
			twins = append(twins, t)
		}
	}
	if len(twins) < 2 {
		return ""
	}
	parts := []string{s.cron}
	if slices.ContainsFunc(twins, func(t *storedProblem) bool { return t != s && t.cron == s.cron }) {
		if slices.ContainsFunc(twins, func(t *storedProblem) bool { return t.method != s.method }) {
			parts = append(parts, s.method)
		}
		if slices.ContainsFunc(twins, func(t *storedProblem) bool { return t.mode != s.mode }) {
			parts = append(parts, s.mode)
		}
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

// groupOf is one problem for the rows of a cause; one row stays a plain problem.
func groupOf(cause string, ms []*storedProblem) Problem {
	if len(ms) == 1 {
		p := ms[0].Problem
		if ms[0].what != "" && ms[0].text != "" && !pausedRow(ms[0].row) {
			p.Message = ms[0].what + " failing: " + ms[0].text + "."
		}
		if _, rest, ok := strings.Cut(p.Message, " saved, but "); ok && ms[0].what != "" && pausedRow(ms[0].row) {
			p.Message = ms[0].what + " saved, but " + rest
		}
		return p
	}
	g := Problem{Key: groupPrefix + cause, Link: ProblemsHref, LinkText: "Open problems", CanDismiss: true}
	for _, m := range ms {
		p := m.Problem
		g.Members = append(g.Members, p)
		if sevRank(p.Severity) >= sevRank(g.Severity) {
			g.Severity = p.Severity
		}
		if g.Since.IsZero() || p.Since.Before(g.Since) {
			g.Since = p.Since
		}
		if !p.NextTry.IsZero() && !p.Trying && !p.Waiting && (g.NextTry.IsZero() || p.NextTry.Before(g.NextTry)) {
			g.NextTry = p.NextTry
		}
		g.Trying = g.Trying || p.Trying
		g.Waiting = g.Waiting || p.Waiting
		g.CanRetry = g.CanRetry || p.CanRetry
	}
	g.CanRetry = g.CanRetry && !g.Trying && !g.Waiting
	slices.SortFunc(g.Members, func(a, b Problem) int { return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Key, b.Key)) })
	g.Message = groupMessage(cause, len(ms), ms[0].text)
	return g
}

// groupMessage is a family's words for n problems of one cause; the family
// is the cause's first segment. Only backup is wired.
func groupMessage(cause string, n int, text string) string {
	if cause == causeStale {
		return fmt.Sprintf("%d volumes have no recent good backup.", n)
	}
	return fmt.Sprintf("%d backups failing: %s.", n, text)
}

// describeBackup fills a backup row's name, retry and lock; false for any
// other row.
func (o *Orchestrator) describeBackup(ctx context.Context, s *storedProblem) bool {
	rest, ok := strings.CutPrefix(s.Key, "backup.")
	if !ok {
		return false
	}
	switch {
	case rest == "panel":
		s.what, s.Name, s.CanRetry = "Panel backup", "Panel backup", true
	case strings.HasPrefix(rest, "schedule."):
		sc, err := o.backups.GetSchedule(ctx, strings.TrimPrefix(rest, "schedule."))
		if err != nil {
			return true
		}
		s.volume, s.CanRetry, s.schedID = sc.VolumeID, !pausedRow(s.row), sc.ID
		s.Name = o.volumeLabel(ctx, sc.VolumeID)
		s.what = "Backup of " + s.Name // the full path: slugs repeat across envs
		s.cron, s.method, s.mode = sc.Cron, sc.Method, sc.Mode
	case strings.HasPrefix(rest, "stale."):
		s.volume = strings.TrimPrefix(rest, "stale.")
		s.cause = causeStale
		s.Name = o.volumeLabel(ctx, s.volume)
	}
	return true
}

// volumeLabel is org/stack/env/volume: slugs repeat across envs.
func (o *Orchestrator) volumeLabel(ctx context.Context, id string) string {
	v, err := o.volumes.Get(ctx, id)
	if err != nil {
		return id
	}
	return o.scopePath(ctx, v.ScopeKind, v.ScopeID) + "/" + v.Slug
}

// liveBackups is which backup jobs are queued or running right now.
type liveBackups struct {
	scheds map[string]bool // schedule ids with a job
	panel  bool            // a scheduled panel backup job
}

// liveBackupJobs reads the jobs table: a retry's state is never a stored flag.
func (o *Orchestrator) liveBackupJobs(ctx context.Context) liveBackups {
	out := liveBackups{scheds: map[string]bool{}}
	js, err := o.jobRows.List(ctx, job.Queued, job.Waiting, job.Running)
	if err != nil {
		return out
	}
	for _, j := range js {
		switch j.Kind {
		case string(kindBackup):
			var p backupJob
			if json.Unmarshal([]byte(j.Payload), &p) == nil && p.ScheduleID != "" {
				out.scheds[p.ScheduleID] = true
			}
		case string(kindPanelBackup):
			var p panelBackupJob
			if json.Unmarshal([]byte(j.Payload), &p) == nil && p.Scheduled {
				out.panel = true
			}
		}
	}
	return out
}

// retryKey is a problem row a retry can be asked for.
func retryKey(k string) bool { return k == "backup.panel" || strings.HasPrefix(k, "backup.schedule.") }

// problemMembers is the problems behind key: a group's members, or the one
// plain problem or member. ErrNotFound when the banner shows no such problem.
func (o *Orchestrator) problemMembers(ctx context.Context, key string) (Problem, []Problem, error) {
	ps, err := o.Problems(ctx)
	if err != nil {
		return Problem{}, nil, err
	}
	for _, p := range ps {
		if p.Key == key {
			if len(p.Members) == 0 {
				return p, []Problem{p}, nil
			}
			return p, p.Members, nil
		}
		for _, m := range p.Members { // one member of a group, by its own key
			if m.Key == key {
				return m, []Problem{m}, nil
			}
		}
	}
	return Problem{}, nil, errs.ErrNotFound
}

// snapshotFor is how long ProblemsSnapshot answers from its last read.
const snapshotFor = time.Second

// ProblemsSnapshot is Problems for the live streams: at most one read a
// second for all of them, the mutex held while it computes so streams wait
// for one read instead of each making their own. The result is shared and
// read-only. A click's answer never uses it, and Retry and Dismiss drop it
// when they finish, so a stream cannot put the state from before the click
// back on screen. An error is not kept.
func (o *Orchestrator) ProblemsSnapshot(ctx context.Context) ([]Problem, error) {
	o.snapMu.Lock()
	defer o.snapMu.Unlock()
	if o.snap != nil && time.Since(o.snapAt) < snapshotFor {
		return o.snap, nil
	}
	ps, err := o.Problems(ctx) // an error, a context that ended included, is not kept
	if err != nil {
		return nil, err
	}
	if ps == nil {
		ps = []Problem{}
	}
	o.snap, o.snapAt = ps, time.Now()
	return ps, nil
}

// dropSnapshot forgets the snapshot. It waits for a read in progress, so
// what that read saw cannot be stored after the drop.
func (o *Orchestrator) dropSnapshot() {
	o.snapMu.Lock()
	o.snap = nil
	o.snapMu.Unlock()
}

// errGone is a click on a problem that is no longer on the banner.
func errGone() error { return errs.Refusedf("That problem is gone.") }

// RetryProblem asks for another try of the backup problem, or group, behind
// key. The note is the toast: "Retry queued." when a run was queued or waits
// behind another backup of its volume, "Already running." when there was
// nothing to ask for. It is refused when every node is offline, and when the
// problem is gone. A volume that already has a backup queued or running is
// not queued twice.
func (o *Orchestrator) RetryProblem(ctx context.Context, key string) (string, error) {
	defer o.dropSnapshot()
	p, ms, err := o.problemMembers(ctx, key)
	if errors.Is(err, errs.ErrNotFound) {
		return "", errGone()
	}
	if err != nil {
		return "", err
	}
	if !slices.ContainsFunc(ms, func(m Problem) bool { return retryKey(m.Key) }) {
		return "", errs.Refusedf("This problem cannot be retried.")
	}
	if len(p.Members) == 0 && !p.CanRetry {
		return "Already running.", nil // trying or waiting: a second press asks for nothing
	}
	now := time.Now().UTC()
	var marked []string
	for _, m := range ms {
		if retryKey(m.Key) && m.CanRetry && o.markRetry(ctx, m.Key, now) {
			marked = append(marked, m.Key)
		}
	}
	if len(marked) == 0 {
		return "Already running.", nil
	}
	o.retryMu.Lock()
	res := o.retryPass(ctx, now)
	o.retryMu.Unlock()
	var queued, offline, gone int
	for _, k := range marked {
		switch res[k] {
		case retryQueued, retryBusy:
			queued++
		case retryOffline:
			offline++
		case retryGone:
			gone++
		}
	}
	switch {
	case queued > 0:
		return "Retry queued.", nil
	case offline > 0:
		return "", errs.Refusedf("The volume's node is offline.")
	case gone > 0:
		return "", errGone()
	}
	return "Already running.", nil
}

// DismissProblem hides the problem, or group, behind key. It stays hidden
// until its severity rises, it clears and opens again, or a run the schedule
// itself started fails.
func (o *Orchestrator) DismissProblem(ctx context.Context, key string) error {
	defer o.dropSnapshot()
	p, ms, err := o.problemMembers(ctx, key)
	if errors.Is(err, errs.ErrNotFound) {
		return errGone()
	}
	if err != nil {
		return err
	}
	if !p.CanDismiss {
		return errs.Refusedf("This problem cannot be dismissed.")
	}
	n := 0
	for _, m := range ms {
		if o.editProblem(ctx, m.Key, func(r *problemRow) { r.Dismissed, r.DismissedAt = true, time.Now().UTC() }) {
			n++
		}
	}
	return o.noted(ctx, nil, securitylog.ProblemDismiss, "problem", key, strconv.Itoa(n))
}
