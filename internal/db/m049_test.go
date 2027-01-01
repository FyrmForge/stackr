package db

import (
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/hamr/pkg/db/sqlite"
)

// A database at 47 with rows in the tables 49 changes keeps them and gets
// the new columns at their defaults.
func TestMigrate049KeepsRowsFrom47(t *testing.T) {
	t.Parallel()
	db := emptyDB(t)
	if err := sqlite.MigrateSteps(db, MigrateConfig(), 47); err != nil {
		t.Fatal(err)
	}
	// foreign keys off: the rows only need their columns
	db.MustExec(`PRAGMA foreign_keys = OFF`)
	db.MustExec(`INSERT INTO operated_instances (id, tile_id, engine, admin_user, admin_password, endpoint, created_at)
		VALUES ('i1', 't1', 'postgres', 'root', 'pw', 'ep', '2026-01-01 00:00:00')`)
	db.MustExec(`INSERT INTO provisions (id, tile_id, instance_id, db_name, db_user, db_password, public, created_at)
		VALUES ('p1', 's1', 'i1', 'orders', 'orders', 'pw', 0, '2026-01-01 00:00:00')`)
	db.MustExec(`INSERT INTO bindings (id, provision_id, consumer_tile_id, access, db_user, db_password, outputs, created_at)
		VALUES ('b1', 'p1', 'c1', 'read', 'u', 'pw', '{}', '2026-01-01 00:00:00')`)
	db.MustExec(`INSERT INTO backup_runs (id, kind, dest_id, trigger, status, object_key, size_bytes, error, created_at)
		VALUES ('r1', 'volume', 'd1', 'manual', 'done', 'k', 0, '', '2026-01-01 00:00:00')`)
	db.MustExec(`PRAGMA foreign_keys = ON`)

	if err := Migrate(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if v, m := state(t, db); v != 49 || !slices.Contains(m, 49) {
		t.Fatalf("version %d marks %v", v, m)
	}

	// the new columns read as their defaults; the old ones as they were
	var engine, replayed, exec, provState, bindState, bindWant, slotMap string
	var revision *string
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.QueryRow(`SELECT engine, replayed_start, action_exec, operator_revision_id FROM operated_instances WHERE id = 'i1'`).Scan(&engine, &replayed, &exec, &revision))
	must(db.QueryRow(`SELECT state FROM provisions WHERE id = 'p1'`).Scan(&provState))
	must(db.QueryRow(`SELECT state, want_access FROM bindings WHERE id = 'b1'`).Scan(&bindState, &bindWant))
	must(db.QueryRow(`SELECT slot_map FROM backup_runs WHERE id = 'r1'`).Scan(&slotMap))
	var kept int
	must(db.Get(&kept, `SELECT COUNT(*) FROM pragma_table_info('volumes') WHERE name = 'kept_slots'`))
	if kept != 1 {
		t.Fatalf("kept_slots columns = %d", kept)
	}
	if engine != "postgres" || replayed != "" || exec != "" || revision != nil || provState != "" || bindState != "" || bindWant != "" || slotMap != "" {
		t.Fatalf("after 049: %q %q %q %v %q %q %q %q", engine, replayed, exec, revision, provState, bindState, bindWant, slotMap)
	}
}

// The step runs again on a database it already changed, and on one where
// a crash left some of its columns added and not the rest.
func TestMigrate049RunsAgainAfterACrash(t *testing.T) {
	t.Parallel()
	db := emptyDB(t)
	if err := sqlite.MigrateSteps(db, MigrateConfig(), 47); err != nil {
		t.Fatal(err)
	}
	db.MustExec(`ALTER TABLE provisions ADD COLUMN state TEXT NOT NULL DEFAULT '' CHECK (state IN ('', 'pending', 'deleting'))`)
	if err := Migrate(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if err := (m049{}).Up(t.Context(), &Migrator{db: db}); err != nil {
		t.Fatalf("second run: %v", err)
	}
	var n int
	if err := db.Get(&n, `SELECT COUNT(*) FROM pragma_table_info('provisions') WHERE name = 'state'`); err != nil || n != 1 {
		t.Fatalf("state columns = %d %v", n, err)
	}
}

func TestOperatorTablesHoldTheirRules(t *testing.T) {
	t.Parallel()
	db := emptyDB(t)
	if err := Migrate(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	db.MustExec(`PRAGMA foreign_keys = OFF`)
	ins := `INSERT INTO operated_slots (id, instance_id, slot, db_name, created_at) VALUES (?, 'i1', ?, ?, '2026-01-01 00:00:00')`
	db.MustExec(ins, "s1", 1, "orders")
	if _, err := db.Exec(ins, "s2", 1, "billing"); err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Fatalf("same slot twice = %v", err)
	}
	if _, err := db.Exec(ins, "s3", 2, "orders"); err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Fatalf("same db name twice = %v", err)
	}
	db.MustExec(`INSERT INTO operator_revisions (id, operator_id, number, contract, hash, version, image_digest, source, yaml, approved_by, created_at)
		VALUES ('r1', 'o1', 1, 1, 'h', 'v', 'd', 'paste', 'y', 'me', '2026-01-01 00:00:00')`)
	if _, err := db.Exec(`UPDATE operator_revisions SET yaml = 'changed' WHERE id = 'r1'`); err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("revision edited = %v", err)
	}
}
