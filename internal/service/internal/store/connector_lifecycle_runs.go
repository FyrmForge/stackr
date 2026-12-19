package store

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"time"
)

// ConnectorLifecycleRun keeps the pins, ordered steps and attempt history
// together. Generation fences every change to the progress fields.
type ConnectorLifecycleRun struct {
	ID               string                     `db:"id"`
	InstallID        string                     `db:"install_id"`
	Version          int                        `db:"version"`
	Stage            string                     `db:"stage"`
	Image            string                     `db:"image"`
	ImageDigest      string                     `db:"image_digest"`
	Manifest         string                     `db:"manifest" json:"-"`
	SourceVersion    string                     `db:"source_version"`
	TargetVersion    string                     `db:"target_version"`
	SettingsRevision string                     `db:"settings_revision" json:"-"`
	ActorID          string                     `db:"actor_id"`
	ActorKeyID       string                     `db:"actor_key_id" json:"-"`
	Status           string                     `db:"status"`
	Generation       int64                      `db:"generation"`
	Steps            ConnectorLifecycleSteps    `db:"steps"`
	Attempts         ConnectorLifecycleAttempts `db:"attempts"`
	Error            string                     `db:"error"`
	CreatedAt        time.Time                  `db:"created_at"`
	UpdatedAt        time.Time                  `db:"updated_at"`
	FinishedAt       *time.Time                 `db:"finished_at"`
}

type ConnectorLifecycleStep struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	RetrySafe bool   `json:"retry_safe"`
}

type ConnectorLifecycleAttempt struct {
	StepID     string                      `json:"step_id"`
	Number     int                         `json:"number"`
	JobID      string                      `json:"job_id"`
	Status     string                      `json:"status"`
	Error      string                      `json:"error,omitempty"`
	QueuedAt   time.Time                   `json:"queued_at"`
	StartedAt  *time.Time                  `json:"started_at,omitempty"`
	FinishedAt *time.Time                  `json:"finished_at,omitempty"`
	Recovery   *ConnectorLifecycleRecovery `json:"recovery,omitempty"`
}

// ConnectorLifecycleRecovery records who made a recovery decision and the
// operator's redacted evidence alongside the original attempt result.
type ConnectorLifecycleRecovery struct {
	Decision   string    `json:"decision"`
	Evidence   string    `json:"evidence"`
	ActorID    string    `json:"actor_id"`
	ActorKeyID string    `json:"actor_key_id,omitempty"`
	RecordedAt time.Time `json:"recorded_at"`
}

type ConnectorLifecycleSteps []ConnectorLifecycleStep

func (s ConnectorLifecycleSteps) Value() (driver.Value, error) {
	if s == nil {
		return "[]", nil
	}
	value, err := json.Marshal(s)
	return string(value), err
}

func (s *ConnectorLifecycleSteps) Scan(src any) error {
	return scanJSON("ConnectorLifecycleSteps", src, s)
}

type ConnectorLifecycleAttempts []ConnectorLifecycleAttempt

func (a ConnectorLifecycleAttempts) Value() (driver.Value, error) {
	if a == nil {
		return "[]", nil
	}
	value, err := json.Marshal(a)
	return string(value), err
}

func (a *ConnectorLifecycleAttempts) Scan(src any) error {
	return scanJSON("ConnectorLifecycleAttempts", src, a)
}

type ConnectorLifecycleRunStore interface {
	Create(ctx context.Context, run ConnectorLifecycleRun) error
	Get(ctx context.Context, id string) (ConnectorLifecycleRun, error)
	GetOpen(ctx context.Context, installID string) (ConnectorLifecycleRun, error)
	GetLatest(ctx context.Context, installID string) (ConnectorLifecycleRun, error)
	Count(ctx context.Context, installID string) (int, error)
	HasResult(ctx context.Context, installID, stage, status string) (bool, error)
	ListOpen(ctx context.Context) ([]ConnectorLifecycleRun, error)
	// UpdateProgress only rewrites progress fields of the open row with the
	// expected generation. The immutable pins and plan stay as created.
	UpdateProgress(ctx context.Context, run ConnectorLifecycleRun, previousGeneration int64) (bool, error)
}

var connectorLifecycleRunsT = newTable[ConnectorLifecycleRun]("connector_lifecycle_runs", nil)

type connectorLifecycleRuns struct{ crud[ConnectorLifecycleRun] }

func (s connectorLifecycleRuns) GetOpen(ctx context.Context, installID string) (ConnectorLifecycleRun, error) {
	return s.one(ctx, `install_id = ? AND finished_at IS NULL`, installID)
}

func (s connectorLifecycleRuns) GetLatest(ctx context.Context, installID string) (ConnectorLifecycleRun, error) {
	// Run rows are retained in insertion order, including across clock changes.
	return s.one(ctx, `install_id = ? ORDER BY rowid DESC LIMIT 1`, installID)
}

func (s connectorLifecycleRuns) ListOpen(ctx context.Context) ([]ConnectorLifecycleRun, error) {
	return s.many(ctx, `finished_at IS NULL`)
}

func (s connectorLifecycleRuns) Count(ctx context.Context, installID string) (int, error) {
	var count int
	err := s.q.GetContext(ctx, &count, `SELECT COUNT(*) FROM connector_lifecycle_runs WHERE install_id = ?`, installID)
	return count, mapErr(err)
}

func (s connectorLifecycleRuns) HasResult(ctx context.Context, installID, stage, status string) (bool, error) {
	var exists bool
	err := s.q.GetContext(ctx, &exists, `SELECT EXISTS (
		SELECT 1 FROM connector_lifecycle_runs WHERE install_id = ? AND stage = ? AND status = ?
	)`, installID, stage, status)
	return exists, mapErr(err)
}

func (s connectorLifecycleRuns) UpdateProgress(ctx context.Context, run ConnectorLifecycleRun, previousGeneration int64) (bool, error) {
	result, err := s.q.ExecContext(ctx, `UPDATE connector_lifecycle_runs
		SET status = ?, generation = generation + 1, attempts = ?, error = ?, updated_at = ?, finished_at = ?
		WHERE id = ? AND generation = ? AND finished_at IS NULL`,
		run.Status, run.Attempts, run.Error, run.UpdatedAt, run.FinishedAt, run.ID, previousGeneration)
	if err != nil {
		return false, mapErr(err)
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}
