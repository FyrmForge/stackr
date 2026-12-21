package jobs

import (
	"context"
	"errors"
	"slices"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/jobpause"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Step is one finite job within a paused operation. Its scope is fixed by
// the first step. The previous job ID fences out duplicate continuations.
type Step struct {
	OperationID, PreviousJobID, Phase, Reason string
	Resources                                 []string
	Kind                                      Kind
	Locks                                     []string
	Payload                                   string
	ReleaseID                                 *string
	// Record persists the operation's metadata in the same transaction as
	// the pause and its newly admitted job.
	Record func(context.Context, store.Tx, store.Job) error
}

var ErrPauseChanged = errs.Conflictf("The operation changed. Check its current step.")
var ErrPaused = errs.Conflictf("Work is paused for this resource.")
var errUnresolvedScope = errs.Conflictf("The job's resource scope could not be verified.")

const interruptedStep = "stackrd restarted while this step ran; outcome unknown"

// Pauses is also used by queue views. Dispatch reads it under the same
// mutex as Start, EnqueueStep and Resolve, before testing any queued locks.
func (r *Runner) Pauses(ctx context.Context) ([]store.JobPause, error) {
	if r.opt.Pauses == nil {
		return nil, nil
	}
	return r.opt.Pauses.List(ctx)
}

// PauseBlocker reports the pause preventing a queued job from starting.
func (r *Runner) PauseBlocker(ctx context.Context, id string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j, err := r.jobs.Get(ctx, id)
	if err != nil || j.State != job.Queued {
		return "", err
	}
	pauses, err := r.Pauses(ctx)
	if err != nil || len(pauses) == 0 {
		return "", err
	}
	return BlockedBy(j, pauses), nil
}

// WithUnpaused serializes a direct resource change with pause creation. The
// change must be a short write that does not call back into the Runner.
func (r *Runner) WithUnpaused(ctx context.Context, claims []string, change func() error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	pauses, err := r.Pauses(ctx)
	if err != nil {
		return err
	}
	if BlockedBy(store.Job{State: job.Queued, Claims: claims}, pauses) != "" {
		return ErrPaused
	}
	return change()
}

// WithIdleResources also excludes running jobs, other than the caller's job.
// Dispatch and direct writes use the same lock until change returns.
func (r *Runner) WithIdleResources(ctx context.Context, claims []string, change func() error) error {
	return r.WithUnpaused(ctx, claims, func() error {
		if r.reserved(claims) {
			return errs.Conflictf("Work is running on this placement. Wait for it, then try again.")
		}
		self, _ := ctx.Value(idleKey{}).(*Run)
		for id, active := range r.running {
			if (self == nil || id != self.Job.ID) && job.Overlaps(claims, active.lock) {
				return errs.Conflictf("Work is running on this placement. Wait for it, then try again.")
			}
		}
		return change()
	})
}

type reservation struct{ claims []string }

// reserved checks external changes that hold their scope without holding mu.
// Call with mu held.
func (r *Runner) reserved(claims []string) bool {
	return slices.ContainsFunc(r.reservations, func(held *reservation) bool {
		return job.Overlaps(claims, held.claims)
	})
}

// WithReservedResources holds an idle, unpaused scope across external work.
// Other jobs and pauses can still proceed on disjoint resources.
func (r *Runner) WithReservedResources(ctx context.Context, claims []string, change func() error) error {
	held := &reservation{claims: slices.Clone(claims)}
	if err := r.WithIdleResources(ctx, claims, func() error {
		r.reservations = append(r.reservations, held)
		return nil
	}); err != nil {
		return err
	}
	defer func() {
		r.mu.Lock()
		r.reservations = slices.DeleteFunc(r.reservations, func(other *reservation) bool { return held == other })
		r.mu.Unlock()
		r.poke()
	}()
	return change()
}

// QueueView uses the scheduler's eligibility rule so a paused job doesn't
// appear as a blocker for an eligible step in a queue explanation.
func (r *Runner) QueueView(ctx context.Context) ([]store.Job, []store.JobPause, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	live, err := r.jobs.List(ctx, job.Queued, job.Running)
	if err != nil {
		return nil, nil, err
	}
	pauses, err := r.Pauses(ctx)
	if err != nil {
		return nil, nil, err
	}
	live = slices.DeleteFunc(live, func(j store.Job) bool { return BlockedBy(j, pauses) != "" })
	return live, pauses, nil
}

// BlockedBy explains whether a queued job has unverified scope or overlaps
// a pause. Only the recorded step may enter its own pause.
func BlockedBy(j store.Job, pauses []store.JobPause) string {
	if j.State != job.Queued {
		return ""
	}
	if slices.Contains(j.Claims, job.UnresolvedScope) {
		return errUnresolvedScope.Error()
	}
	system := j.Lane == job.System
	if len(pauses) == 0 && !system {
		return ""
	}
	allowed := false
	keys := job.Keys(j)
	for _, p := range pauses {
		if !job.Overlaps(keys, []string{p.Resource}) {
			continue
		}
		if system && j.OperationID != "" && p.OperationID == j.OperationID && p.JobID == j.ID {
			allowed = true
			continue
		}
		if p.Reason != "" {
			return p.Reason
		}
		return "Waiting for " + p.Phase
	}
	if system && !allowed {
		return "Waiting for operation recovery"
	}
	return ""
}

func (r *Runner) prepare(ctx context.Context, j *store.Job) error {
	if r.opt.Claims == nil {
		return nil
	}
	claims, err := r.opt.Claims(ctx, j.LockSet)
	if err != nil {
		return err
	}
	j.Claims = claims
	return nil
}

// prepareWaiting supplies ancestry for jobs that predate persisted claims.
// Start calls it before dispatch can consider any queued resource.
func (r *Runner) prepareWaiting(ctx context.Context) error {
	if r.opt.Claims == nil {
		return nil
	}
	queued, err := r.jobs.List(ctx, job.Queued, job.Waiting)
	if err != nil {
		return err
	}
	for _, j := range queued {
		if len(j.Claims) != 0 {
			continue
		}
		if err := r.prepare(ctx, &j); err != nil {
			return err
		}
		if len(j.Claims) != 0 {
			if err := r.jobs.SetLock(ctx, j); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *Runner) finish(ctx context.Context, j store.Job, state, reason string) error {
	if j.Lane == job.System && state != job.Done {
		return r.finishStep(ctx, j, state, reason, "Waiting for operation recovery")
	}
	return r.jobs.Finish(ctx, j, state, reason)
}

// finishStep records a step failure and its pause together. It leaves the
// step ID in place so only that operation can resolve it.
func (r *Runner) finishStep(ctx context.Context, j store.Job, state, reason, pauseReason string) error {
	if r.opt.Tx == nil {
		return r.jobs.Finish(ctx, j, state, reason)
	}
	return r.opt.Tx(ctx, func(tx store.Tx) error {
		pauses := jobpause.New(tx.JobPauses)
		all, err := pauses.List(ctx)
		if err != nil {
			return err
		}
		for _, p := range all {
			if p.OperationID != j.OperationID || p.JobID != j.ID {
				continue
			}
			p.Reason = pauseReason
			ok, err := pauses.Update(ctx, p, j.ID)
			if err != nil {
				return err
			}
			if !ok {
				return ErrPauseChanged
			}
		}
		return job.New(tx.Jobs).Finish(ctx, j, state, reason)
	})
}

// EnqueueStep atomically reserves the scope and writes the job. No parent
// goroutine waits for children while holding a worker slot. A finished job
// releases its ordinary locks but leaves the operation paused.
func (r *Runner) EnqueueStep(ctx context.Context, step Step) (store.Job, error) {
	return r.enqueueStep(ctx, step.OperationID, step.PreviousJobID, step)
}

// ReplaceStep keeps the old operation's exact scope paused while switching
// it to a new operation. Record closes the old run and creates the new run in
// the same transaction as the new job and the pause change.
func (r *Runner) ReplaceStep(ctx context.Context, previousOperationID, previousJobID string, step Step) (store.Job, error) {
	if previousOperationID == "" || previousJobID == "" || previousOperationID == step.OperationID || step.PreviousJobID != "" {
		return store.Job{}, ErrPauseChanged
	}
	return r.enqueueStep(ctx, previousOperationID, previousJobID, step)
}

func (r *Runner) enqueueStep(ctx context.Context, previousOperationID, previousJobID string, step Step) (store.Job, error) {
	if r.opt.Tx == nil || r.opt.Pauses == nil {
		return store.Job{}, errors.New("job pauses not configured")
	}
	if step.OperationID == "" || step.Phase == "" || len(step.Resources) == 0 || slices.Contains(step.Resources, "") {
		return store.Job{}, ErrPauseChanged
	}
	step.Resources = job.LockSet(step.Resources...)
	r.mu.Lock()
	defer r.mu.Unlock()
	j := job.NewQueued(ctx, string(step.Kind), step.Locks, step.Payload, step.ReleaseID, r.logDir)
	j.Lane, j.OperationID = job.System, step.OperationID
	if err := r.prepare(ctx, &j); err != nil {
		return store.Job{}, err
	}
	if slices.Contains(j.Claims, job.UnresolvedScope) {
		return store.Job{}, errUnresolvedScope
	}
	j.Claims = job.LockSet(append(slices.Clone(j.Claims), step.Resources...)...)
	if r.reserved(job.Keys(j)) {
		return store.Job{}, errs.Conflictf("Work is running on this placement. Wait for it, then try again.")
	}
	err := r.opt.Tx(ctx, func(tx store.Tx) error {
		pauses := jobpause.New(tx.JobPauses)
		all, err := pauses.List(ctx)
		if err != nil {
			return err
		}
		var owned []string
		for _, p := range all {
			switch {
			case p.OperationID == previousOperationID:
				if p.JobID != previousJobID {
					return ErrPauseChanged
				}
				owned = append(owned, p.Resource)
			case p.OperationID == step.OperationID:
				return ErrPauseChanged
			case job.Overlaps(job.Keys(j), []string{p.Resource}):
				return ErrPaused
			}
		}
		rows := make([]store.JobPause, 0, len(step.Resources))
		for _, resource := range step.Resources {
			rows = append(rows, store.JobPause{Resource: resource, OperationID: step.OperationID, Phase: step.Phase, Reason: step.Reason, JobID: j.ID})
		}
		jobs := job.New(tx.Jobs)
		if previousJobID == "" {
			if len(owned) != 0 {
				return ErrPauseChanged
			}
			if err := pauses.Acquire(ctx, rows); err != nil {
				return err
			}
			if err := r.capturePausedJobs(ctx, tx, step.Resources); err != nil {
				return err
			}
		} else {
			if !slices.Equal(job.LockSet(owned...), step.Resources) {
				return ErrPauseChanged
			}
			if err := finishedStep(ctx, jobs, previousOperationID, previousJobID); err != nil {
				return err
			}
			if previousOperationID == step.OperationID {
				for _, p := range rows {
					ok, err := pauses.Update(ctx, p, previousJobID)
					if err != nil {
						return err
					}
					if !ok {
						return ErrPauseChanged
					}
				}
			} else {
				for _, resource := range owned {
					ok, err := pauses.Release(ctx, resource, previousOperationID)
					if err != nil {
						return err
					}
					if !ok {
						return ErrPauseChanged
					}
				}
				if err := pauses.Acquire(ctx, rows); err != nil {
					return err
				}
			}
		}
		if err := jobs.Insert(ctx, j); err != nil {
			return err
		}
		if step.Record != nil {
			return step.Record(ctx, tx, j)
		}
		return nil
	})
	if err != nil {
		return store.Job{}, err
	}
	r.poke()
	return j, nil
}

func finishedStep(ctx context.Context, l *job.Leaf, operationID, id string) error {
	j, err := l.Get(ctx, id)
	if err != nil {
		return err
	}
	if j.OperationID != operationID || j.Lane != job.System || j.FinishedAt == nil || !job.Terminal(j.State) {
		return ErrPauseChanged
	}
	return nil
}

// Resolve releases only the completed step named by the caller. A failed
// step requires an explicit recovery decision from the orchestrator.
func (r *Runner) Resolve(ctx context.Context, operationID, id string) error {
	return r.ResolveWith(ctx, operationID, id, nil)
}

// ResolveWith applies a final state change in the same transaction that
// releases the operation's pause.
func (r *Runner) ResolveWith(ctx context.Context, operationID, id string, finish func(context.Context, store.Tx) error) error {
	return r.resolveStep(ctx, operationID, id, false, finish)
}

// ResolveIdleWith stops a queued step and resolves its operation together.
// If the step already ended, the same check applies before releasing it.
func (r *Runner) ResolveIdleWith(ctx context.Context, operationID, id string, finish func(context.Context, store.Tx) error) error {
	return r.resolveStep(ctx, operationID, id, true, finish)
}

func (r *Runner) resolveStep(ctx context.Context, operationID, id string, cancelQueued bool, finish func(context.Context, store.Tx) error) error {
	if r.opt.Tx == nil || operationID == "" || id == "" {
		return ErrPauseChanged
	}
	r.mu.Lock()
	var cancelled store.Job
	err := r.opt.Tx(ctx, func(tx store.Tx) error {
		rows := job.New(tx.Jobs)
		j, err := rows.Get(ctx, id)
		if err != nil {
			return err
		}
		if j.OperationID != operationID || j.Lane != job.System {
			return ErrPauseChanged
		}
		if cancelQueued && j.State == job.Queued {
			if err := rows.Finish(ctx, j, job.Cancelled, ""); err != nil {
				return err
			}
			cancelled = j
		} else if j.FinishedAt == nil || !job.Terminal(j.State) {
			return ErrPauseChanged
		}
		pauses := jobpause.New(tx.JobPauses)
		all, err := pauses.List(ctx)
		if err != nil {
			return err
		}
		found := false
		for _, p := range all {
			if p.OperationID != operationID {
				continue
			}
			if p.JobID != id {
				return ErrPauseChanged
			}
			ok, err := pauses.Release(ctx, p.Resource, operationID)
			if err != nil {
				return err
			}
			if !ok {
				return ErrPauseChanged
			}
			found = true
		}
		if !found {
			return ErrPauseChanged
		}
		if finish != nil {
			return finish(ctx, tx)
		}
		return nil
	})
	r.mu.Unlock()
	if err == nil {
		if cancelled.ID != "" {
			r.ended(cancelled)
		}
		r.poke()
	}
	return err
}
