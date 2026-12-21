package store

import (
	"context"
	"errors"

	"github.com/FyrmForge/stackr/internal/service/errs"
)

// JobPause is the durable hold on one resource. JobID names the system job
// allowed to work on it in this phase, or is empty when none is admitted.
type JobPause struct {
	Resource    string `db:"resource"`
	OperationID string `db:"operation_id"`
	Phase       string `db:"phase"`
	Reason      string `db:"reason"`
	JobID       string `db:"job_id"`
}

type JobPauseStore interface {
	// Acquire inserts all rows in one statement. An existing pause on any
	// resource causes the whole write to fail with a conflict.
	Acquire(ctx context.Context, pauses []JobPause) error
	List(ctx context.Context) ([]JobPause, error)
	// Update matches the resource, operation and previously admitted job.
	// A stale or missing row returns false.
	Update(ctx context.Context, p JobPause, previousJobID string) (bool, error)
	// Release removes the pause only if the operation still owns it.
	Release(ctx context.Context, resource, operationID string) (bool, error)
}

type jobPauses struct{ q querier }

func (s jobPauses) Acquire(ctx context.Context, pauses []JobPause) error {
	if len(pauses) == 0 {
		return nil
	}
	_, err := s.q.NamedExecContext(ctx, `INSERT INTO job_pauses (resource, operation_id, phase, reason, job_id)
		VALUES (:resource, :operation_id, :phase, :reason, :job_id)`, pauses)
	return mapErr(err)
}

func (s jobPauses) List(ctx context.Context) ([]JobPause, error) {
	var rows []JobPause
	err := s.q.SelectContext(ctx, &rows, `SELECT resource, operation_id, phase, reason, job_id FROM job_pauses`)
	return rows, mapErr(err)
}

func (s jobPauses) Update(ctx context.Context, p JobPause, previousJobID string) (bool, error) {
	err := affected(s.q.ExecContext(ctx, `UPDATE job_pauses SET phase = ?, reason = ?, job_id = ?
		WHERE resource = ? AND operation_id = ? AND job_id = ?`,
		p.Phase, p.Reason, p.JobID, p.Resource, p.OperationID, previousJobID))
	if errors.Is(err, errs.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (s jobPauses) Release(ctx context.Context, resource, operationID string) (bool, error) {
	err := affected(s.q.ExecContext(ctx, `DELETE FROM job_pauses WHERE resource = ? AND operation_id = ?`,
		resource, operationID))
	if errors.Is(err, errs.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}
