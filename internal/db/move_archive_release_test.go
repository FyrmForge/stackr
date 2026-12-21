package db_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/FyrmForge/hamr/pkg/db/sqlite"

	appdb "github.com/FyrmForge/stackr/internal/db"
)

func TestMoveArchiveReleaseMigrationGuardsRecordedDecisions(t *testing.T) {
	t.Parallel()
	db, err := sqlite.ConnectContext(t.Context(), filepath.Join(t.TempDir(), "stackr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := appdb.MigrateConfig()
	if err := sqlite.MigrateSteps(db, cfg, 41); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO backup_destinations
		(id, kind, name, endpoint, region, bucket, access_key, secret_key, archive_key, shared, created_at)
		VALUES ('archive-dest', 'local', 'local', '', '', '', '', '', '', 0, CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO backup_runs
		(id, kind, dest_id, trigger, status, object_key, size_bytes, error, created_at, finished_at)
		VALUES ('complete', 'volume', 'archive-dest', 'move:old', 'done', 'complete.tar.gz.age', 100, '', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP),
		       ('failed', 'volume', 'archive-dest', 'move:old', 'failed', '', 0, 'timeout', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	if err := sqlite.MigrateSteps(db, cfg, 2); err != nil {
		t.Fatal(err)
	}
	check := func(id, expectedKey, expectedStatus, expectedRelease string) {
		t.Helper()
		var trigger, objectKey, status string
		var released sql.NullString
		err := db.QueryRow(`SELECT trigger, object_key, status, move_released_at FROM backup_runs WHERE id = ?`, id).Scan(&trigger, &objectKey, &status, &released)
		if err != nil || trigger != "move:old" || objectKey != expectedKey || status != expectedStatus ||
			released.Valid != (expectedRelease != "") || released.String != expectedRelease {
			t.Fatalf("backup %q changed: trigger=%q key=%q status=%q release=%v error=%v", id, trigger, objectKey, status, released, err)
		}
	}
	check("complete", "complete.tar.gz.age", "done", "")
	check("failed", "", "failed", "")
	if err := sqlite.MigrateSteps(db, cfg, -1); err != nil {
		t.Fatal(err)
	}
	if err := sqlite.MigrateSteps(db, cfg, 1); err != nil {
		t.Fatal(err)
	}
	check("complete", "complete.tar.gz.age", "done", "")
	check("failed", "", "failed", "")

	const released = "2026-12-19T09:00:00Z"
	if _, err := db.Exec(`UPDATE backup_runs SET move_released_at = ? WHERE id = 'complete'`, released); err != nil {
		t.Fatal(err)
	}
	if err := sqlite.MigrateSteps(db, cfg, -1); err == nil {
		t.Fatal("downgrade erased a recorded archive release")
	}
	check("complete", "complete.tar.gz.age", "done", released)
	check("failed", "", "failed", "")
	var version int
	var dirty bool
	if err := db.QueryRow(`SELECT version, dirty FROM schema_migrations`).Scan(&version, &dirty); err != nil || version != 42 || !dirty {
		t.Fatalf("refused downgrade bookkeeping = %d/%v, error=%v", version, dirty, err)
	}
	// Only the migration bookkeeping changed. Mark the verified 043 schema
	// clean again without applying the up SQL a second time.
	if err := sqlite.MigrateForce(db, cfg, 43); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT version, dirty FROM schema_migrations`).Scan(&version, &dirty); err != nil || version != 43 || dirty {
		t.Fatalf("repaired migration bookkeeping = %d/%v, error=%v", version, dirty, err)
	}
	check("complete", "complete.tar.gz.age", "done", released)
}
