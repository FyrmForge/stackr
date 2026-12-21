package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// ago back-dates the dismissal of problem row key.
func dismissedAgo(t *testing.T, o *Orchestrator, key string, d time.Duration) {
	t.Helper()
	must(t, o.editProblemErr(context.Background(), key, func(r *problemRow) { r.DismissedAt = time.Now().UTC().Add(-d) }))
}

func shown(t *testing.T, o *Orchestrator, key string) bool {
	t.Helper()
	ps, err := o.Problems(context.Background())
	must(t, err)
	_, ok := problemByKey(ps, key)
	return ok
}

// A dismissed "No good backup" row stays hidden for one interval of the
// volume's schedule, then shows again by itself; dismissing it again restarts
// the wait; a good run removes it for good.
func TestDismissedStaleReturnsAfterOneInterval(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name, cron string
		hidden     time.Duration
		back       time.Duration
	}{
		{"daily", "0 3 * * *", 23 * time.Hour, 25 * time.Hour},
		{"weekly", "0 3 * * 1", 6 * 24 * time.Hour, 7*24*time.Hour + time.Hour},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := quietWorld(t)
			o := w.orch
			backupSchedule(t, w, "a")
			s, err := o.backups.GetSchedule(ctx, "a")
			must(t, err)
			s.Cron = c.cron
			must(t, w.st.BackupSchedules.Update(ctx, s))
			const key = "backup.stale.v-a"
			o.openProblem(ctx, staleKey("v-a"), SevWarning, "No good backup of data-a in 3 days.")
			must(t, o.DismissProblem(ctx, key))
			if shown(t, o, key) {
				t.Fatal("dismissed row shows at once")
			}
			if readRow(t, o, key).DismissedAt.IsZero() {
				t.Fatal("dismissal time not kept")
			}
			dismissedAgo(t, o, key, c.hidden)
			if shown(t, o, key) {
				t.Errorf("back before one interval (%v)", c.hidden)
			}
			dismissedAgo(t, o, key, c.back)
			if !shown(t, o, key) {
				t.Fatalf("still hidden after %v", c.back)
			}
			// dismissed again: the wait starts over
			must(t, o.DismissProblem(ctx, key))
			if shown(t, o, key) {
				t.Error("dismissed again, still shown")
			}
			if time.Since(readRow(t, o, key).DismissedAt) > time.Minute {
				t.Error("wait did not restart")
			}
			// a good run deletes the row; it never comes back for that outage
			o.backupGood(ctx, backupJob{VolumeID: "v-a"}, "")
			if hasRow(t, o, "problem."+key) || shown(t, o, key) {
				t.Error("a good run left the row")
			}
		})
	}
}

// The smallest interval of the volume's schedules counts.
func TestDismissedStaleUsesSmallestInterval(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := quietWorld(t)
	o := w.orch
	backupSchedule(t, w, "a") // daily
	must(t, w.st.BackupSchedules.Create(ctx, store.BackupSchedule{ID: "b", VolumeID: "v-a", Method: "volume",
		Cron: "0 3 * * 1", Timezone: "UTC", Keep: 3, Mode: "live", CreatedAt: time.Now()}))
	o.openProblem(ctx, staleKey("v-a"), SevWarning, "stale")
	must(t, o.DismissProblem(ctx, "backup.stale.v-a"))
	dismissedAgo(t, o, "backup.stale.v-a", 25*time.Hour)
	if !shown(t, o, "backup.stale.v-a") {
		t.Error("the weekly interval was used, not the daily one")
	}
}

// A dismissed failing row hides the volume's stale row by the same rule; a
// visible failing row hides it too; a dismissed stale row waits as well.
func TestStaleBehindDismissedFailingRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := quietWorld(t)
	o := w.orch
	backupSchedule(t, w, "a")
	const stale, fail = "backup.stale.v-a", "backup.schedule.a"
	o.openProblem(ctx, staleKey("v-a"), SevWarning, "stale")
	schedFail(o, "a", errors.New("x"))
	if shown(t, o, stale) {
		t.Fatal("a visible failing row must hide the stale one")
	}
	must(t, o.DismissProblem(ctx, fail))
	dismissedAgo(t, o, fail, 2*time.Hour)
	if shown(t, o, stale) || shown(t, o, fail) {
		t.Error("stale row shows inside the wait")
	}
	dismissedAgo(t, o, fail, 25*time.Hour)
	if !shown(t, o, stale) {
		t.Error("stale row still hidden after the interval")
	}
	if shown(t, o, fail) {
		t.Error("the failing row came back")
	}
	// the stale row dismissed too: both waits must be over
	must(t, o.DismissProblem(ctx, stale))
	if shown(t, o, stale) {
		t.Error("dismissed stale row shows")
	}
	dismissedAgo(t, o, stale, 25*time.Hour)
	if !shown(t, o, stale) {
		t.Error("both waits are over, still hidden")
	}
	dismissedAgo(t, o, stale, 2*time.Hour) // its own wait is not over
	dismissedAgo(t, o, fail, 25*time.Hour)
	if shown(t, o, stale) {
		t.Error("its own wait is not over, shown")
	}
}
