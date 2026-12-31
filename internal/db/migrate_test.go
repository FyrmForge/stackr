package db

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/FyrmForge/hamr/pkg/db/sqlite"
	"github.com/jmoiron/sqlx"
)

func emptyDB(t *testing.T) *sqlx.DB {
	t.Helper()
	db, err := sqlite.ConnectContext(t.Context(), filepath.Join(t.TempDir(), "stackr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func state(t *testing.T, db *sqlx.DB) (version int, marked []int) {
	t.Helper()
	v, _, err := sqlite.MigrateVersion(db, MigrateConfig())
	if err != nil {
		t.Fatal(err)
	}
	if v >= goFrom {
		if err := db.Select(&marked, `SELECT version FROM go_migrations ORDER BY version`); err != nil {
			t.Fatal(err)
		}
	}
	return int(v), marked
}

// all is the marks a fully migrated database holds.
func all() (top int, marks []int) {
	for _, g := range goMigrations() {
		marks = append(marks, g.Version())
	}
	return marks[len(marks)-1], marks
}

func TestMigrateFreshAndFromPopulated46(t *testing.T) {
	t.Parallel()
	top, marks := all()

	fresh := emptyDB(t)
	for range 2 { // the second boot has nothing to do
		if err := Migrate(t.Context(), fresh); err != nil {
			t.Fatal(err)
		}
		if v, m := state(t, fresh); v != top || !slices.Equal(m, marks) {
			t.Fatalf("fresh: version %d marks %v", v, m)
		}
	}

	old := emptyDB(t)
	if err := sqlite.MigrateSteps(old, MigrateConfig(), 46); err != nil {
		t.Fatal(err)
	}
	old.MustExec(`INSERT INTO nodes (id, name, slug, role, tags, range_cidr, wg_public_key, wg_address, status, created_at, public_ip)
		VALUES ('n1', 'ctl', 'ctl', 'controller', '[]', 'controller', '', '', 'online', '2026-01-01 00:00:00', '')`)
	if err := Migrate(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	var nodes int
	if err := old.Get(&nodes, `SELECT COUNT(*) FROM nodes`); err != nil || nodes != 1 {
		t.Fatalf("nodes = %d, %v", nodes, err)
	}
	if v, m := state(t, old); v != top || !slices.Equal(m, marks) {
		t.Fatalf("from 46: version %d marks %v", v, m)
	}
}

func TestMigrateRefusesDirtyAndNewer(t *testing.T) {
	t.Parallel()
	top, _ := all()
	db := emptyDB(t)
	if err := Migrate(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	db.MustExec(`UPDATE schema_migrations SET dirty = 1`)
	if err := Migrate(t.Context(), db); err == nil || !strings.Contains(err.Error(), "dirty") {
		t.Fatalf("dirty %d = %v", top, err)
	}
	db.MustExec(`UPDATE schema_migrations SET dirty = 0, version = ?`, top+1)
	if err := Migrate(t.Context(), db); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("newer = %v", err)
	}
	if v, _ := state(t, db); v != top+1 {
		t.Fatalf("version moved to %d", v)
	}
}

// failing runs 047's SQL, then its check says no while *fail.
type failing struct {
	fail *bool
	runs *int
}

func (failing) Version() int { return 47 }

func (f failing) Up(_ context.Context, m *Migrator) error {
	*f.runs++
	if err := m.RunSQL(47); err != nil {
		return err
	}
	if *f.fail {
		return errors.New("check failed")
	}
	return nil
}

func TestFailedCheckRunsAgainUntilItPasses(t *testing.T) {
	t.Parallel()
	db := emptyDB(t)
	fail, runs := true, 0
	list := []Migration{failing{&fail, &runs}}
	for boot := range 2 {
		if err := migrate(t.Context(), db, list); err == nil {
			t.Fatalf("boot %d passed", boot)
		}
		if v, m := state(t, db); v != 47 || len(m) != 0 {
			t.Fatalf("boot %d: version %d marks %v", boot, v, m)
		}
	}
	fail = false
	for range 2 {
		if err := migrate(t.Context(), db, list); err != nil {
			t.Fatal(err)
		}
	}
	if _, m := state(t, db); !slices.Equal(m, []int{47}) || runs != 3 {
		t.Fatalf("marks %v after %d runs", m, runs)
	}

	// forced back, the SQL runs again: the old mark must not skip the check
	if err := sqlite.MigrateForce(db, MigrateConfig(), 46); err != nil {
		t.Fatal(err)
	}
	fail = true
	for boot := range 2 {
		if err := migrate(t.Context(), db, list); err == nil {
			t.Fatalf("boot %d after force passed", boot)
		}
	}
}

// The mark is gone before the SQL steps: a run that stops in between must not
// leave it to skip Up.
func TestRunSQLClearsTheMarkBeforeStepping(t *testing.T) {
	t.Parallel()
	db := emptyDB(t)
	if err := Migrate(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if err := sqlite.MigrateForce(db, MigrateConfig(), 46); err != nil {
		t.Fatal(err)
	}
	// 047's second statement cannot pass, so the step never returns cleanly
	db.MustExec(`DROP TABLE kept_slices; CREATE INDEX kept_slices ON go_migrations (done_at)`)
	if err := Migrate(t.Context(), db); err == nil {
		t.Fatal("the step passed")
	}
	if _, m := state(t, db); slices.Contains(m, goFrom) {
		t.Errorf("marks %v", m)
	}
}

// Every SQL file from goFrom on has its struct and the other way round, with
// no gap and no down file.
func TestGoMigrationsMatchFiles(t *testing.T) {
	t.Parallel()
	files, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	var sql, structs []int
	for _, f := range files {
		n, err := strconv.Atoi(strings.SplitN(filepath.Base(f), "_", 2)[0])
		if err != nil {
			t.Fatal(err)
		}
		if n < goFrom {
			continue
		}
		if !strings.HasSuffix(f, ".up.sql") {
			t.Errorf("%s: migrations from %d on have no down file", f, goFrom)
		}
		sql = append(sql, n)
	}
	for i, g := range goMigrations() {
		if g.Version() != goFrom+i {
			t.Errorf("struct %d is version %d, want %d", i, g.Version(), goFrom+i)
		}
		structs = append(structs, g.Version())
	}
	slices.Sort(sql)
	if !slices.Equal(sql, structs) {
		t.Errorf("SQL files %v, structs %v", sql, structs)
	}
}

// The built-in catalog list is in place on a fresh database and after an
// upgrade from 47, and a second Migrate adds no second row.
func TestCatalogBuiltinRow(t *testing.T) {
	t.Parallel()
	count := func(db *sqlx.DB) int {
		var n int
		if err := db.Get(&n, `SELECT COUNT(*) FROM catalog_lists WHERE id = 'default' AND name = 'FyrmForge'`); err != nil {
			t.Fatal(err)
		}
		return n
	}
	fresh := emptyDB(t)
	for range 2 {
		if err := Migrate(t.Context(), fresh); err != nil {
			t.Fatal(err)
		}
		if n := count(fresh); n != 1 {
			t.Fatalf("fresh: %d built-in rows", n)
		}
	}
	old := emptyDB(t)
	if err := sqlite.MigrateSteps(old, MigrateConfig(), 47); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := Migrate(t.Context(), old); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(old); n != 1 {
		t.Fatalf("from 47: %d built-in rows", n)
	}
}
