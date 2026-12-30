package store

import (
	"context"
	"time"
)

// KeptSlice is a row of kept_slices: a database or bucket left on an instance
// by on_remove: keep, under the address of the slice that held it.
type KeptSlice struct {
	ID         string    `db:"id"`
	InstanceID string    `db:"instance_id"`
	OrgID      string    `db:"org_id"`
	StackSlug  string    `db:"stack_slug"`
	EnvSlug    string    `db:"env_slug"`
	SliceSlug  string    `db:"slice_slug"`
	DBName     string    `db:"db_name"`
	CreatedAt  time.Time `db:"created_at"`
}

type KeptSliceStore interface {
	// Put writes k over the row holding its instance and name, if any.
	Put(ctx context.Context, k KeptSlice) error
	ListByInstance(ctx context.Context, instanceID string) ([]KeptSlice, error)
	// Move renames a stack or env in the org's rows; env "" = every env.
	Move(ctx context.Context, orgID, stack, env, toStack, toEnv string) error
	// DeleteByName removes the row holding the name; none is not an error.
	DeleteByName(ctx context.Context, instanceID, dbName string) error
}

var keptSlicesT = newTable[KeptSlice]("kept_slices", nil)

type keptSlices struct{ crud[KeptSlice] }

func (s keptSlices) Put(ctx context.Context, k KeptSlice) error {
	_, err := s.q.NamedExecContext(ctx, keptSlicesT.insert+` ON CONFLICT (instance_id, db_name) DO UPDATE SET
		org_id = excluded.org_id, stack_slug = excluded.stack_slug, env_slug = excluded.env_slug,
		slice_slug = excluded.slice_slug, created_at = excluded.created_at`, k)
	return mapErr(err)
}

func (s keptSlices) ListByInstance(ctx context.Context, instanceID string) ([]KeptSlice, error) {
	return s.many(ctx, "instance_id = ?", instanceID)
}

func (s keptSlices) Move(ctx context.Context, orgID, stack, env, toStack, toEnv string) error {
	_, err := s.q.ExecContext(ctx, `UPDATE kept_slices SET stack_slug = ?, env_slug = CASE ? WHEN '' THEN env_slug ELSE ? END
		WHERE org_id = ? AND stack_slug = ? AND ? IN ('', env_slug)`, toStack, env, toEnv, orgID, stack, env)
	return mapErr(err)
}

func (s keptSlices) DeleteByName(ctx context.Context, instanceID, dbName string) error {
	_, err := s.q.ExecContext(ctx, "DELETE FROM kept_slices WHERE instance_id = ? AND db_name = ?", instanceID, dbName)
	return mapErr(err)
}
