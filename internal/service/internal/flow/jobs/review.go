package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func (r *Runner) parkJob(ctx context.Context, j store.Job, param string) error {
	if r.opt.Review != nil && j.Lane != job.System {
		// A handler can finish by parking while a system job is waiting for
		// its running lock. Review the parked continuation before that step.
		j.State, j.WaitingParam = job.Queued, &param
		pauses, err := r.Pauses(ctx)
		if err == nil && BlockedBy(j, pauses) != "" {
			j.DispatchReview, err = r.captureDispatchReview(ctx, nil, j)
		}
		if err != nil {
			slog.Warn("could not review job parking during a pause", "job", j.ID, "err", err)
			j.DispatchReview = unverifiedDispatch
		}
	}
	return r.jobs.Park(ctx, j, param)
}

type dispatchReview struct {
	Revision  string
	WaitingOn *string
}

const (
	unverifiedDispatch    = "unverified"
	missingDispatchTarget = "missing"
)

func (r *Runner) captureDispatchReview(ctx context.Context, tx *store.Tx, j store.Job) (string, error) {
	revision, err := r.opt.Review(ctx, tx, j)
	if errors.Is(err, errs.ErrNotFound) {
		return missingDispatchTarget, nil
	}
	if errors.Is(err, errs.ErrRefused) {
		return unverifiedDispatch, nil
	}
	if revision == "" && err == nil {
		return unverifiedDispatch, nil
	}
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(dispatchReview{Revision: revision, WaitingOn: j.WaitingParam})
	return string(data), err
}

func (r *Runner) capturePausedJobs(ctx context.Context, tx store.Tx, resources []string) error {
	if r.opt.Review == nil {
		return nil
	}
	return savePausedReviews(ctx, job.New(tx.Jobs), resources, func(j store.Job) (string, error) {
		return r.captureDispatchReview(ctx, &tx, j)
	})
}

// Old paused rows have no evidence of which facts were true before the
// operation began. Keep them held until the pause ends, then ask for review.
func (r *Runner) reviewPreviouslyPaused(ctx context.Context) error {
	if r.opt.Review == nil {
		return nil
	}
	pauses, err := r.Pauses(ctx)
	if err != nil || len(pauses) == 0 {
		return err
	}
	resources := make([]string, 0, len(pauses))
	for _, pause := range pauses {
		resources = append(resources, pause.Resource)
	}
	return savePausedReviews(ctx, r.jobs, resources, func(store.Job) (string, error) {
		return unverifiedDispatch, nil
	})
}

func savePausedReviews(ctx context.Context, rows *job.Leaf, resources []string, capture func(store.Job) (string, error)) error {
	waiting, err := rows.List(ctx, job.Queued, job.Waiting)
	if err != nil {
		return err
	}
	for _, j := range waiting {
		if j.Lane == job.System || j.DispatchReview != "" || !job.Overlaps(job.Keys(j), resources) {
			continue
		}
		j.DispatchReview, err = capture(j)
		if err != nil {
			return err
		}
		if err := rows.SaveDispatchReview(ctx, j); err != nil {
			return err
		}
	}
	return nil
}

// admit runs under the scheduler lock. A reviewed job's revision and the
// running (or cancelled) row belong to the same database transaction.
func (r *Runner) admit(ctx context.Context, j store.Job) (store.Job, error) {
	if j.DispatchReview == "" {
		return r.jobs.Start(ctx, j)
	}
	if r.opt.Tx == nil {
		return j, errors.New("job dispatch review requires a transaction")
	}
	err := r.opt.Tx(ctx, func(tx store.Tx) error {
		reason, err := r.dispatchChange(ctx, &tx, j)
		if err != nil {
			return err
		}
		rows := job.New(tx.Jobs)
		if reason == "" {
			j, err = rows.Start(ctx, j)
			return err
		}
		j.WaitingParam = nil
		if err := rows.Finish(ctx, j, job.Cancelled, reason); err != nil {
			return err
		}
		j.State, j.Error = job.Cancelled, reason
		if r.opt.ReviewCancelled != nil {
			return r.opt.ReviewCancelled(ctx, tx, j, reason)
		}
		return nil
	})
	if err == nil && j.State == job.Cancelled {
		r.ended(j)
	}
	return j, err
}

func (r *Runner) dispatchChange(ctx context.Context, tx *store.Tx, j store.Job) (string, error) {
	reason := "The queued job could not be verified after its pause. Review it and queue it again."
	if j.DispatchReview == missingDispatchTarget {
		reason = "The queued job's target was already missing when the pause began."
	} else if j.DispatchReview != unverifiedDispatch && r.opt.Review != nil {
		var before dispatchReview
		if err := json.Unmarshal([]byte(j.DispatchReview), &before); err != nil {
			return reason, nil
		}
		j.WaitingParam = before.WaitingOn
		current, err := r.captureDispatchReview(ctx, tx, j)
		if err != nil {
			return "", err
		}
		switch current {
		case missingDispatchTarget:
			reason = "The queued job's target no longer exists."
		case j.DispatchReview:
			return "", nil
		default:
			reason = "The queued job's target, configuration, release or approval changed during its pause. Review it and queue it again."
		}
	}
	return reason, nil
}
