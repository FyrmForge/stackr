package store

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Job is a row of jobs.
type Job struct {
	ID             string     `db:"id" json:"id"`
	Kind           string     `db:"kind" json:"kind"`
	State          string     `db:"state" json:"state"`
	ReleaseID      *string    `db:"release_id" json:"release_id"`
	LockSet        StringList `db:"lock_set" json:"lock_set"`
	Claims         StringList `db:"claims" json:"-"`
	Lane           string     `db:"lane" json:"-"`
	OperationID    string     `db:"operation_id" json:"-"`
	DispatchReview string     `db:"dispatch_review" json:"-"`
	Payload        string     `db:"payload" json:"payload"`
	WaitingParam   *string    `db:"waiting_param" json:"waiting_param"`
	LogPath        string     `db:"log_path" json:"-"`
	Error          string     `db:"error" json:"error"`
	CreatedAt      time.Time  `db:"created_at" json:"created_at"`
	// ActorID is the user who asked for the job, "" when the system did.
	ActorID string `db:"actor_id" json:"actor_id"`
	// ActorKeyID is the API key behind ActorID, "" for a session or the system.
	ActorKeyID string     `db:"actor_key_id" json:"-"`
	StartedAt  *time.Time `db:"started_at" json:"started_at"`
	FinishedAt *time.Time `db:"finished_at" json:"finished_at"`
	// Line and Waits are filled by the orchestrator for the jobs lists,
	// never stored: Line is the release line a job makes ("rebuild"), Waits
	// why a queued job has not started.
	Line  string `db:"-" json:"line,omitempty"`
	Waits string `db:"-" json:"waits,omitempty"`
	// PinMoveID links a newly dispatched job to the complete pin change.
	PinMoveID string `db:"-" json:"-"`
	// Scope is the stack slug, or stack/env, a job is about; "" for a job
	// above the stacks. Filled with Line and Waits, never stored.
	Scope string `db:"-" json:"scope,omitempty"`
}

// MarshalJSON renders the payload as the object it holds, not a string of
// JSON inside JSON.
func (j Job) MarshalJSON() ([]byte, error) {
	type plain Job
	out := struct {
		plain
		Payload json.RawMessage `json:"payload"`
	}{plain: plain(j), Payload: json.RawMessage(j.Payload)}
	if !json.Valid(out.Payload) {
		out.Payload, _ = json.Marshal(j.Payload)
	}
	return json.Marshal(out)
}

// UnmarshalJSON reads MarshalJSON's shape back.
func (j *Job) UnmarshalJSON(b []byte) error {
	type plain Job
	aux := struct {
		*plain
		Payload json.RawMessage `json:"payload"`
	}{plain: (*plain)(j)}
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	j.Payload = string(aux.Payload)
	var s string
	if json.Unmarshal(aux.Payload, &s) == nil {
		j.Payload = s
	}
	return nil
}

type JobStore interface {
	Create(ctx context.Context, j Job) error
	Get(ctx context.Context, id string) (Job, error)
	// ListByState is newest first.
	ListByState(ctx context.Context, states ...string) ([]Job, error)
	// ListRecent is ListByState cut to the newest limit rows (0 = no cap).
	ListRecent(ctx context.Context, limit int, states ...string) ([]Job, error)
	// ListTouching is the newest jobs whose lock set holds any of tileIDs,
	// optionally of one kind, newest first, at most limit. With no kind, backup
	// jobs are left out: they lock the apps they stop, but are not the app's own
	// jobs. The lock checks read lock_set, not this.
	ListTouching(ctx context.Context, tileIDs []string, kind string, limit int) ([]Job, error)
	// NewestFailedUnhealed is the newest failed job of kind with a lock-set
	// entry LIKE lockLike that no later done job of that kind with the same
	// entry follows: a lock-set entry is one repo@branch, so each is judged
	// alone.
	NewestFailedUnhealed(ctx context.Context, kind, lockLike string) (Job, bool, error)
	Update(ctx context.Context, j Job) error
	// RequeueIfWaiting puts a waiting job back in line; a row in any other
	// state is left as it is (no error).
	RequeueIfWaiting(ctx context.Context, id string) error
	// ParkIfRunning sets a running job waiting on param with payload; a row
	// in any other state (cancelled meanwhile) is left as it is.
	ParkIfRunning(ctx context.Context, id, param, payload, dispatchReview string) error
	Delete(ctx context.Context, id string) error
	// ListFinishedBefore lists prune candidates that finished before t, oldest first.
	// Jobs that still own a pause are needed for retry or resolution. Restores
	// and deploys whose restores did not end done are never candidates.
	ListFinishedBefore(ctx context.Context, t time.Time, limit int) ([]Job, error)
	// ListFinishedAfter is the jobs that finished after t, newest first.
	ListFinishedAfter(ctx context.Context, t time.Time) ([]Job, error)
}

// Job kinds the leaves and the service name.
const (
	JobKindBackup  = "backup"
	JobKindRestore = "restore"
)

var jobsT = newTable[Job]("jobs", nil)

type jobs struct{ crud[Job] }

const (
	JobLaneNormal = "normal"
	JobLaneSystem = "system"
)

func (s jobs) Create(ctx context.Context, j Job) error {
	if j.Lane == "" {
		j.Lane = JobLaneNormal
	}
	return s.crud.Create(ctx, j)
}

func (s jobs) Update(ctx context.Context, j Job) error {
	if j.Lane == "" {
		j.Lane = JobLaneNormal
	}
	return s.crud.Update(ctx, j)
}

func (s jobs) ListByState(ctx context.Context, states ...string) ([]Job, error) {
	return s.ListRecent(ctx, 0, states...)
}

func (s jobs) ListRecent(ctx context.Context, limit int, states ...string) ([]Job, error) {
	where, args := "1 = 1", []any{}
	if len(states) > 0 {
		where = "state IN (?" + strings.Repeat(", ?", len(states)-1) + ")"
		for _, st := range states {
			args = append(args, st)
		}
	}
	where += " ORDER BY created_at DESC"
	if limit > 0 {
		where += " LIMIT ?"
		args = append(args, limit)
	}
	return s.many(ctx, where, args...)
}

// ponytail: restores and refused deploys stay for good, a refusal reads them;
// they are pressed by hand. A stored verdict would replace this.
func (s jobs) ListFinishedBefore(ctx context.Context, t time.Time, limit int) ([]Job, error) {
	return s.many(ctx, `finished_at IS NOT NULL AND finished_at < ?
		AND NOT EXISTS (SELECT 1 FROM job_pauses WHERE job_id = jobs.id)
		AND kind <> 'restore' AND NOT (state <> 'done' AND payload LIKE '%"restores":%')
		ORDER BY finished_at LIMIT ?`, t, limit)
}

func (s jobs) ListFinishedAfter(ctx context.Context, t time.Time) ([]Job, error) {
	return s.many(ctx, "finished_at IS NOT NULL AND finished_at > ? ORDER BY created_at DESC", t)
}

func (s jobs) RequeueIfWaiting(ctx context.Context, id string) error {
	_, err := s.q.ExecContext(ctx,
		`UPDATE jobs SET state = 'queued', waiting_param = NULL WHERE id = ? AND state = 'waiting'`, id)
	return err
}

func (s jobs) ParkIfRunning(ctx context.Context, id, param, payload, dispatchReview string) error {
	_, err := s.q.ExecContext(ctx,
		`UPDATE jobs SET state = 'waiting', waiting_param = ?, payload = ?, dispatch_review = ? WHERE id = ? AND state = 'running'`,
		param, payload, dispatchReview, id)
	return err
}

func (s jobs) ListTouching(ctx context.Context, tileIDs []string, kind string, limit int) ([]Job, error) {
	if len(tileIDs) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(tileIDs)+2)
	for _, id := range tileIDs {
		args = append(args, id)
	}
	// job_tiles is kept by triggers on jobs.lock_set (migration 047).
	where := "id IN (SELECT job_id FROM job_tiles WHERE tile_id IN (?" + strings.Repeat(", ?", len(tileIDs)-1) + "))"
	if kind != "" {
		where += " AND kind = ?"
		args = append(args, kind)
	} else {
		// in SQL, so a LIMIT is not filled by backups alone
		where += " AND kind <> ?"
		args = append(args, JobKindBackup)
	}
	return s.many(ctx, where+" ORDER BY created_at DESC LIMIT ?", append(args, limit)...)
}

func (s jobs) NewestFailedUnhealed(ctx context.Context, kind, lockLike string) (Job, bool, error) {
	// job_tiles is kept by triggers on jobs.lock_set (migration 047).
	js, err := s.many(ctx, `kind = ? AND state = 'failed' AND EXISTS (
		SELECT 1 FROM job_tiles ft WHERE ft.job_id = jobs.id AND ft.tile_id LIKE ?
		AND NOT EXISTS (
			SELECT 1 FROM job_tiles dt JOIN jobs d ON d.id = dt.job_id
			WHERE dt.tile_id = ft.tile_id AND d.kind = jobs.kind AND d.state = 'done' AND d.created_at > jobs.created_at)
		AND NOT EXISTS (
			SELECT 1 FROM job_tiles xt JOIN jobs x ON x.id = xt.job_id
			WHERE xt.tile_id = ft.tile_id AND x.kind = jobs.kind AND x.state = 'failed' AND x.created_at > jobs.created_at))
		ORDER BY created_at DESC LIMIT 1`, kind, lockLike)
	if err != nil || len(js) == 0 {
		return Job{}, false, err
	}
	return js[0], true, nil
}

// StringList is a JSON array column.
type StringList []string

func (l StringList) Value() (driver.Value, error) {
	if l == nil {
		return "[]", nil
	}
	b, err := json.Marshal([]string(l))
	return string(b), err
}

func (l *StringList) Scan(src any) error {
	return scanJSON("StringList", src, (*[]string)(l))
}

// StringMap is a JSON object column.
type StringMap map[string]string

func (m StringMap) Value() (driver.Value, error) {
	if m == nil {
		return "{}", nil
	}
	b, err := json.Marshal(map[string]string(m))
	return string(b), err
}

func (m *StringMap) Scan(src any) error {
	return scanJSON("StringMap", src, (*map[string]string)(m))
}

func scanJSON(name string, src, dst any) error {
	var b []byte
	switch v := src.(type) {
	case string:
		b = []byte(v)
	case []byte:
		b = v
	default:
		return fmt.Errorf("%s: cannot scan %T", name, src)
	}
	return json.Unmarshal(b, dst)
}

// NameList is a JSON array column of names (extensions, startup modules); no
// entries reads back as nil, so a stored default never differs from an unset
// field.
type NameList []string

func (l NameList) Value() (driver.Value, error) { return StringList(l).Value() }

func (l *NameList) Scan(src any) error {
	if err := (*StringList)(l).Scan(src); err != nil {
		return err
	}
	if len(*l) == 0 {
		*l = nil
	}
	return nil
}
