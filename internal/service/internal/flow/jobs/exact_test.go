package jobs_test

import (
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
)

func enqueueLock(t *testing.T, r *jobs.Runner, kind jobs.Kind, lock ...string) string {
	t.Helper()
	j, err := r.Enqueue(ctx, kind, job.LockSet(lock...), "{}", nil)
	if err != nil {
		t.Fatal(err)
	}
	return j.ID
}

// An exact kind's running job is never cancelled by a newer one with the same
// lock set: the newer one waits and runs after it.
func TestExactNeverCancelsARunningJob(t *testing.T) {
	g := newGate(false)
	r, l := setup(t, map[jobs.Kind]jobs.Handler{"k": g.run}, jobs.Options{Exact: map[jobs.Kind]bool{"k": true}})
	start(t, r)
	first := enqueueLock(t, r, "k", "v", "origin")
	if id := started(t, g); id != first {
		t.Fatalf("started %s", id)
	}
	second := enqueueLock(t, r, "k", "v", "origin")
	notStarted(t, g)
	if j, _ := l.Get(ctx, first); j.State != job.Running {
		t.Fatalf("running job is %q after a newer one", j.State)
	}
	g.release <- struct{}{} // the first finishes by itself
	waitState(t, l, first, job.Done)
	if id := started(t, g); id != second {
		t.Fatalf("started %s, want the newer one", id)
	}
	close(g.release)
	waitState(t, l, second, job.Done)
}

// A waiting job is replaced only by the very same lock set. A bare "v" (a job
// queued before origin keys) is never replaced by one with a key, and a keyed
// job is not replaced by another origin or by a bare one.
func TestExactReplacesOnlyTheSameLockSet(t *testing.T) {
	g := newGate(false)
	r, l := setup(t, map[jobs.Kind]jobs.Handler{"k": g.run, "block": g.run}, jobs.Options{Exact: map[jobs.Kind]bool{"k": true}})
	start(t, r)
	enqueueLock(t, r, "block", "v") // holds v, so the rest stay queued
	started(t, g)
	bare := enqueueLock(t, r, "k", "v")
	a1 := enqueueLock(t, r, "k", "v", "a")
	b := enqueueLock(t, r, "k", "v", "b")
	a2 := enqueueLock(t, r, "k", "v", "a")
	if j, _ := l.Get(ctx, bare); j.State != job.Queued {
		t.Fatalf("a bare job was replaced by a keyed one: %q", j.State)
	}
	bare2 := enqueueLock(t, r, "k", "v") // only another bare one replaces it
	want := map[string]string{bare: job.Superseded, a1: job.Superseded, b: job.Queued, a2: job.Queued, bare2: job.Queued}
	for id, state := range want {
		if j, _ := l.Get(ctx, id); j.State != state {
			t.Errorf("job %s is %q, want %q", id, j.State, state)
		}
	}
	close(g.release)
}
