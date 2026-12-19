package db_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/FyrmForge/hamr/pkg/db/sqlite"

	appdb "github.com/FyrmForge/stackr/internal/db"
)

func TestMoveArchiveExpiryMigrationPreservesLegacyAndGuardsNewDecisions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, err := sqlite.ConnectContext(ctx, filepath.Join(t.TempDir(), "stackr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := appdb.MigrateConfig()
	if err := sqlite.MigrateSteps(db, cfg, 43); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO backup_destinations
		(id, kind, name, endpoint, region, bucket, access_key, secret_key, archive_key, shared, created_at)
		VALUES ('archive-dest', 'local', 'local', '', '', '', '', '', '', 0, CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO backup_runs
		(id, kind, dest_id, trigger, status, object_key, size_bytes, error, created_at, finished_at, move_released_at)
		VALUES ('legacy', 'volume', 'archive-dest', 'move:old', 'done', 'legacy.tar.gz.age', 100, '', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP),
		       ('unreleased', 'volume', 'archive-dest', 'move:old', 'done', 'unreleased.tar.gz.age', 100, '', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, NULL)`); err != nil {
		t.Fatal(err)
	}
	if err := sqlite.MigrateSteps(db, cfg, 1); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"legacy", "unreleased"} {
		var due, release sql.NullString
		err := db.QueryRowContext(ctx, `SELECT move_delete_after, move_released_at FROM backup_runs WHERE id = ?`, id).Scan(&due, &release)
		if err != nil || due.Valid || release.Valid != (id == "legacy") {
			t.Fatalf("old archive %s changed: %v/%v %v", id, due, release, err)
		}
	}
	if err := sqlite.MigrateSteps(db, cfg, -1); err != nil {
		t.Fatal(err)
	}
	if err := sqlite.MigrateSteps(db, cfg, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE backup_runs SET move_delete_after = CURRENT_TIMESTAMP WHERE id = 'unreleased'`); err != nil {
		t.Fatal(err)
	}
	if err := sqlite.MigrateSteps(db, cfg, -1); err == nil {
		t.Fatal("downgrade lost a recorded archive deadline")
	}
	var due sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT move_delete_after FROM backup_runs WHERE id = 'unreleased'`).Scan(&due); err != nil || !due.Valid {
		t.Fatalf("refused downgrade altered deadline: %v %v", due, err)
	}
}
