package db

import (
	"context"
	"fmt"

	"github.com/FyrmForge/hamr/pkg/db/sqlite"
	"github.com/jmoiron/sqlx"
)

// goFrom is the first migration that is a Go struct. The ones before it are
// plain SQL and run as one block.
const goFrom = 47

// Migration is one step from goFrom on. Up runs its own SQL file with
// m.RunSQL(Version()) plus any checks around it, and may run again until it
// returns nil, so it must be safe to run twice. There is no Down.
type Migration interface {
	Version() int
	Up(ctx context.Context, m *Migrator) error
}

// goMigrations is every Go migration, in order.
func goMigrations() []Migration { return []Migration{m047{}, m048{}, m049{}} }

// Migrator is what a Migration runs against.
type Migrator struct{ db *sqlx.DB }

// RunSQL brings the schema up to version n; a no-op when it is there already.
// It clears n's done mark, so SQL that runs again is checked again.
func (m *Migrator) RunSQL(n int) error {
	cfg := MigrateConfig()
	v, _, err := sqlite.MigrateVersion(m.db, cfg)
	if err != nil || int(v) >= n {
		return err
	}
	// before the step, so a crash after it cannot leave an old mark to skip Up
	var marks bool // the table is made by migration goFrom
	if err := m.db.Get(&marks, `SELECT COUNT(*) FROM sqlite_master WHERE name = 'go_migrations'`); err != nil {
		return err
	}
	if marks {
		if _, err := m.db.Exec(`DELETE FROM go_migrations WHERE version = ?`, n); err != nil {
			return err
		}
	}
	return sqlite.MigrateSteps(m.db, cfg, n-int(v))
}

// done says migration n's SQL is in and its whole Up returned nil once. The
// mark table is made by migration goFrom, so it is read only past that.
func (m *Migrator) done(ctx context.Context, n int) (bool, error) {
	v, _, err := sqlite.MigrateVersion(m.db, MigrateConfig())
	if err != nil || int(v) < n {
		return false, err
	}
	var marked bool
	err = m.db.GetContext(ctx, &marked, `SELECT COUNT(*) FROM go_migrations WHERE version = ?`, n)
	return marked, err
}

// Migrate brings the database up to date. It never steps down.
func Migrate(ctx context.Context, db *sqlx.DB) error {
	return migrate(ctx, db, goMigrations())
}

func migrate(ctx context.Context, db *sqlx.DB, list []Migration) error {
	v, dirty, err := sqlite.MigrateVersion(db, MigrateConfig())
	if err != nil {
		return err
	}
	if dirty {
		return fmt.Errorf("the database is dirty at schema version %d", v)
	}
	if top := goFrom - 1 + len(list); int(v) > top {
		return fmt.Errorf("the database is at schema version %d, newer than the %d this stackr knows; run the newer stackr again or restore a backup", v, top)
	}
	m := &Migrator{db: db}
	if err := m.RunSQL(goFrom - 1); err != nil {
		return err
	}
	for _, g := range list {
		n := g.Version()
		done, err := m.done(ctx, n)
		if err != nil {
			return err
		}
		if done {
			continue
		}
		if err := g.Up(ctx, m); err != nil {
			return fmt.Errorf("migration %d: %w", n, err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO go_migrations (version, done_at) VALUES (?, CURRENT_TIMESTAMP)
			ON CONFLICT (version) DO UPDATE SET done_at = excluded.done_at`, n); err != nil {
			return fmt.Errorf("migration %d: mark done: %w", n, err)
		}
	}
	return nil
}
