package jobs_test

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/jobpause"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

func pauseOptions(s *store.Store, workers int) jobs.Options {
	return jobs.Options{
		Poll:    10 * time.Millisecond,
		Workers: func(context.Context) (int, error) { return workers, nil },
		Pauses:  jobpause.New(s.JobPauses),
		Tx:      s.Tx,
		Claims: func(_ context.Context, ids []string) ([]string, error) {
			var claims []job.Resource
			for _, id := range []string{"prod-a", "prod-b"} {
				if slices.Contains(ids, id) {
					claims = append(claims, job.Tile("org", "stack", "prod", id))
				}
			}
			if slices.Contains(ids, "dev-a") {
				claims = append(claims, job.Tile("org", "stack", "dev", "dev-a"))
			}
			return job.ClaimSet(claims...), nil
		},
	}
}

func enqueueStep(t *testing.T, r *jobs.Runner, step jobs.Step) store.Job {
	t.Helper()
	j, err := r.EnqueueStep(ctx, step)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func TestOperationPauseDispatch(t *testing.T) {
	t.Run("one worker", func(t *testing.T) { testOperationPauseDispatch(t, 1) })
	t.Run("one free slot during contention", func(t *testing.T) { testOperationPauseDispatch(t, 2) })
}

func testOperationPauseDispatch(t *testing.T, workers int) {
	t.Parallel()
	s := servicetest.Store(t)
	l := job.New(s.Jobs)
	active, waiting, unrelated := newGate(false), newGate(false), newGate(false)
	first, recovery := newGate(false), newGate(false)
	r := jobs.New(l, map[jobs.Kind]jobs.Handler{
		"active":    active.run,
		"waiting":   waiting.run,
		"unrelated": unrelated.run,
		"first": func(ctx context.Context, run *jobs.Run) error {
			if err := first.run(ctx, run); err != nil {
				return err
			}
			return errors.New("move failed")
		},
		"recovery": recovery.run,
	}, t.TempDir(), pauseOptions(s, workers))
	start(t, r)
	runningID := enqueue(t, r, "active", "prod-a")
	if got := started(t, active); got != runningID {
		t.Fatalf("active job = %q, want %q", got, runningID)
	}
	waitingID := enqueue(t, r, "waiting", "prod-a", "dev-a")
	step := jobs.Step{OperationID: "move-prod", Phase: "move", Reason: "Moving prod",
		Resources: []string{"env:prod"}, Kind: "first", Payload: "{}"}
	firstJob := enqueueStep(t, r, step)
	if _, err := r.EnqueueStep(ctx, step); !errors.Is(err, jobs.ErrPauseChanged) {
		t.Fatalf("duplicate operation = %v", err)
	}
	other := step
	other.OperationID = "conflicting-move"
	if _, err := r.EnqueueStep(ctx, other); !errors.Is(err, jobs.ErrPaused) {
		t.Fatalf("overlapping operation = %v", err)
	}
	notStarted(t, first)
	close(active.release)
	waitState(t, l, runningID, job.Done)
	if got := started(t, first); got != firstJob.ID {
		t.Fatalf("first step = %q, want %q", got, firstJob.ID)
	}
	live, pauses, err := r.QueueView(ctx)
	if err != nil || len(live) != 1 || live[0].ID != firstJob.ID || len(pauses) != 1 || pauses[0].JobID != firstJob.ID {
		t.Fatalf("queue view during system step = %+v, pauses = %+v, error = %v", live, pauses, err)
	}
	devID := enqueue(t, r, "unrelated", "dev-a")
	if workers > 1 {
		if got := started(t, unrelated); got != devID {
			t.Fatalf("unrelated job = %q, want %q", got, devID)
		}
		close(unrelated.release)
		waitState(t, l, devID, job.Done)
	}
	close(first.release)
	waitState(t, l, firstJob.ID, job.Failed)
	if workers == 1 {
		if got := started(t, unrelated); got != devID {
			t.Fatalf("unrelated job = %q, want %q", got, devID)
		}
		close(unrelated.release)
		waitState(t, l, devID, job.Done)
	}
	notStarted(t, waiting)
	waitState(t, l, waitingID, job.Queued)

	next := step
	next.PreviousJobID, next.Kind, next.Phase, next.Reason = firstJob.ID, "recovery", "recovery", "Recovering prod"
	wrongScope := next
	wrongScope.Resources = []string{"env:prod", "env:dev"}
	if _, err := r.EnqueueStep(ctx, wrongScope); !errors.Is(err, jobs.ErrPauseChanged) {
		t.Fatalf("continuation with changed scope = %v", err)
	}
	resumed := enqueueStep(t, r, next)
	if _, err := r.EnqueueStep(ctx, next); !errors.Is(err, jobs.ErrPauseChanged) {
		t.Fatalf("duplicate continuation = %v", err)
	}
	if err := r.Resolve(ctx, step.OperationID, firstJob.ID); !errors.Is(err, jobs.ErrPauseChanged) {
		t.Fatalf("resolve using superseded step = %v", err)
	}
	if got := started(t, recovery); got != resumed.ID {
		t.Fatalf("recovery step = %q, want %q", got, resumed.ID)
	}
	if err := r.Resolve(ctx, step.OperationID, resumed.ID); !errors.Is(err, jobs.ErrPauseChanged) {
		t.Fatalf("resolve using running step = %v", err)
	}
	close(recovery.release)
	waitState(t, l, resumed.ID, job.Done)
	if err := r.Resolve(ctx, step.OperationID, resumed.ID); err != nil {
		t.Fatal(err)
	}
	if got := started(t, waiting); got != waitingID {
		t.Fatalf("resumed backlog = %q, want %q", got, waitingID)
	}
	close(waiting.release)
	waitState(t, l, waitingID, job.Done)
}

func TestOperationPauseSurvivesRestart(t *testing.T) {
	for _, state := range []string{job.Queued, job.Running, job.Failed} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			s := servicetest.Store(t)
			l := job.New(s.Jobs)
			normal, system := newGate(false), newGate(false)
			handlers := map[jobs.Kind]jobs.Handler{"normal": normal.run, "system": system.run}
			logDir := t.TempDir()
			r := jobs.New(l, handlers, logDir, pauseOptions(s, 1))
			legacy, err := l.Create(ctx, "normal", []string{"prod-a"}, "{}", nil, logDir)
			if err != nil {
				t.Fatal(err)
			}
			backlog := legacy.ID
			step := jobs.Step{OperationID: "move-prod", Phase: "move", Reason: "Moving prod",
				Resources: []string{"env:prod"}, Kind: "system", Payload: "{}"}
			first := enqueueStep(t, r, step)
			switch state {
			case job.Running:
				if _, err := l.Start(ctx, first); err != nil {
					t.Fatal(err)
				}
			case job.Failed:
				if err := l.Finish(ctx, first, job.Failed, "Move failed before restart"); err != nil {
					t.Fatal(err)
				}
			}

			// The new runner reconstructs dispatch and recovery from SQLite.
			r = jobs.New(job.New(s.Jobs), handlers, logDir, pauseOptions(s, 1))
			start(t, r)
			if state != job.Queued {
				waitState(t, l, first.ID, job.Failed)
				notStarted(t, system)
				notStarted(t, normal)
				if state == job.Running {
					pauses, err := r.Pauses(ctx)
					if err != nil || len(pauses) != 1 || pauses[0].JobID != first.ID || pauses[0].Reason != "stackrd restarted while this step ran; outcome unknown" {
						t.Fatalf("interrupted pause = %+v, error = %v", pauses, err)
					}
				}
				step.PreviousJobID, step.Phase = first.ID, "recovery"
				first = enqueueStep(t, r, step)
			}
			if got := started(t, system); got != first.ID {
				t.Fatalf("system step after restart = %q, want %q", got, first.ID)
			}
			close(system.release)
			waitState(t, l, first.ID, job.Done)
			notStarted(t, normal)
			pauses, err := r.Pauses(ctx)
			if err != nil || len(pauses) != 1 || pauses[0].JobID != first.ID || pauses[0].Phase != step.Phase {
				t.Fatalf("pause after restart = %+v, %v", pauses, err)
			}
			if err := r.Resolve(ctx, step.OperationID, first.ID); err != nil {
				t.Fatal(err)
			}
			if got := started(t, normal); got != backlog {
				t.Fatalf("resumed backlog = %q, want %q", got, backlog)
			}
			close(normal.release)
			waitState(t, l, backlog, job.Done)
		})
	}
}

func TestOperationPauseHoldsJobAfterApproval(t *testing.T) {
	t.Parallel()
	s := servicetest.Store(t)
	l := job.New(s.Jobs)
	normal, system := newGate(false), newGate(false)
	var approved atomic.Bool
	opt := pauseOptions(s, 2)
	opt.ParamSet = func(context.Context, store.Job) (bool, error) { return approved.Load(), nil }
	r := jobs.New(l, map[jobs.Kind]jobs.Handler{
		"normal": func(ctx context.Context, run *jobs.Run) error {
			if !approved.Load() {
				return errs.NeedsApproval{Stack: "stack", What: "host access"}
			}
			return normal.run(ctx, run)
		},
		"system": system.run,
	}, t.TempDir(), opt)
	start(t, r)
	normalID := enqueue(t, r, "normal", "prod-a")
	waitState(t, l, normalID, job.Waiting)
	step := enqueueStep(t, r, jobs.Step{OperationID: "move-prod", Phase: "move", Reason: "Moving prod",
		Resources: []string{"env:prod"}, Kind: "system", Payload: "{}"})
	if got := started(t, system); got != step.ID {
		t.Fatalf("system step = %q, want %q", got, step.ID)
	}
	approved.Store(true)
	waitState(t, l, normalID, job.Queued)
	close(system.release)
	waitState(t, l, step.ID, job.Done)
	notStarted(t, normal)
	if err := r.Resolve(ctx, step.OperationID, step.ID); err != nil {
		t.Fatal(err)
	}
	if got := started(t, normal); got != normalID {
		t.Fatalf("resumed job = %q, want %q", got, normalID)
	}
	close(normal.release)
	waitState(t, l, normalID, job.Done)
}

func TestLegacyJobWithUnresolvedScopeDoesNotBlockOtherJobs(t *testing.T) {
	t.Parallel()
	s := servicetest.Store(t)
	l := job.New(s.Jobs)
	legacy, other := newGate(false), newGate(false)
	opt := pauseOptions(s, 2)
	claims := opt.Claims
	opt.Claims = func(ctx context.Context, keys []string) ([]string, error) {
		if slices.Contains(keys, "missing") {
			return []string{job.UnresolvedScope}, nil
		}
		return claims(ctx, keys)
	}
	logDir := t.TempDir()
	old, err := l.Create(ctx, "legacy", []string{"missing", "dev-a"}, "{}", nil, logDir)
	if err != nil {
		t.Fatal(err)
	}
	r := jobs.New(l, map[jobs.Kind]jobs.Handler{"legacy": legacy.run, "other": other.run}, logDir, opt)
	start(t, r)
	next := enqueue(t, r, "other", "dev-a")
	if got := started(t, other); got != next {
		t.Fatalf("other job = %q, want %q", got, next)
	}
	close(other.release)
	waitState(t, l, next, job.Done)
	notStarted(t, legacy)
	held, err := l.Get(ctx, old.ID)
	if err != nil || held.State != job.Queued || !slices.Contains(held.Claims, job.UnresolvedScope) {
		t.Fatalf("legacy job after startup = %+v, error = %v", held, err)
	}
}

func TestOperationPauseRacesDispatch(t *testing.T) {
	t.Parallel()
	s := servicetest.Store(t)
	l := job.New(s.Jobs)
	normal, system := newGate(false), newGate(false)
	r := jobs.New(l, map[jobs.Kind]jobs.Handler{"normal": normal.run, "system": system.run},
		t.TempDir(), pauseOptions(s, 2))
	backlog := enqueue(t, r, "normal", "prod-b")
	start(t, r)
	step := jobs.Step{OperationID: "move-prod", Phase: "move", Reason: "Moving prod",
		Resources: []string{"env:prod"}, Kind: "system", Payload: "{}"}
	first := enqueueStep(t, r, step)
	var normalStarted bool
	select {
	case id := <-normal.started:
		if id != backlog {
			t.Fatalf("normal job = %q, want %q", id, backlog)
		}
		normalStarted = true
		notStarted(t, system)
		close(normal.release)
		if got := started(t, system); got != first.ID {
			t.Fatalf("system step = %q, want %q", got, first.ID)
		}
	case id := <-system.started:
		if id != first.ID {
			t.Fatalf("system step = %q, want %q", id, first.ID)
		}
		notStarted(t, normal)
	case <-time.After(5 * time.Second):
		t.Fatal("neither the deploy nor the move started")
	}
	close(system.release)
	waitState(t, l, first.ID, job.Done)
	if err := r.Resolve(ctx, step.OperationID, first.ID); err != nil {
		t.Fatal(err)
	}
	if !normalStarted {
		if got := started(t, normal); got != backlog {
			t.Fatalf("normal job = %q, want %q", got, backlog)
		}
		close(normal.release)
	}
	waitState(t, l, backlog, job.Done)
}

func TestOperationPauseReplacementRollsBackAndKeepsScopeHeld(t *testing.T) {
	t.Parallel()
	s := servicetest.Store(t)
	l := job.New(s.Jobs)
	normal, replacement := newGate(false), newGate(false)
	r := jobs.New(l, map[jobs.Kind]jobs.Handler{"normal": normal.run, "replacement": replacement.run},
		t.TempDir(), pauseOptions(s, 2))
	old := enqueueStep(t, r, jobs.Step{OperationID: "old", Phase: "stopped", Kind: "unused", Resources: []string{"env:prod"}, Payload: "{}"})
	step := jobs.Step{OperationID: "new", Phase: "cleanup", Kind: "replacement", Resources: []string{"env:prod"}, Payload: "{}"}
	if _, err := r.ReplaceStep(ctx, "old", old.ID, step); !errors.Is(err, jobs.ErrPauseChanged) {
		t.Fatalf("replaced a queued step: %v", err)
	}
	if err := l.Finish(ctx, old, job.Failed, "Failed before restart"); err != nil {
		t.Fatal(err)
	}
	wrongScope := step
	wrongScope.Resources = []string{"env:prod", "env:dev"}
	if _, err := r.ReplaceStep(ctx, "old", old.ID, wrongScope); !errors.Is(err, jobs.ErrPauseChanged) {
		t.Fatalf("replacement expanded scope: %v", err)
	}
	failed := errors.New("could not record new operation")
	step.Record = func(context.Context, store.Tx, store.Job) error { return failed }
	if _, err := r.ReplaceStep(ctx, "old", old.ID, step); !errors.Is(err, failed) {
		t.Fatalf("replacement record error: %v", err)
	}
	pauses, err := r.Pauses(ctx)
	if err != nil || len(pauses) != 1 || pauses[0].OperationID != "old" || pauses[0].JobID != old.ID {
		t.Fatalf("pause changed after rollback: %+v, %v", pauses, err)
	}
	backlog := enqueue(t, r, "normal", "prod-a")
	start(t, r)
	notStarted(t, normal)
	step.Record = nil
	next, err := r.ReplaceStep(ctx, "old", old.ID, step)
	if err != nil {
		t.Fatal(err)
	}
	if got := started(t, replacement); got != next.ID {
		t.Fatalf("replacement step = %q, want %q", got, next.ID)
	}
	if err := r.Resolve(ctx, "old", old.ID); !errors.Is(err, jobs.ErrPauseChanged) {
		t.Fatalf("old operation resolved the new pause: %v", err)
	}
	notStarted(t, normal)
	close(replacement.release)
	waitState(t, l, next.ID, job.Done)
	if err := r.Resolve(ctx, "new", next.ID); err != nil {
		t.Fatal(err)
	}
	if got := started(t, normal); got != backlog {
		t.Fatalf("resumed job = %q, want %q", got, backlog)
	}
	close(normal.release)
	waitState(t, l, backlog, job.Done)
}
