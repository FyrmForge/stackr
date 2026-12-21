package db_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/FyrmForge/hamr/pkg/db/sqlite"

	appdb "github.com/FyrmForge/stackr/internal/db"
)

func TestJobPauseMigration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := sqlite.ConnectContext(ctx, filepath.Join(t.TempDir(), "stackr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := appdb.MigrateConfig()
	if err := sqlite.MigrateSteps(db, cfg, 31); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO jobs (id, kind, state, lock_set, payload, log_path, error, created_at)
		VALUES ('legacy', 'deploy', 'queued', '["tile-id"]', '{}', '', '', CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	if err := sqlite.MigrateSteps(db, cfg, 1); err != nil {
		t.Fatal(err)
	}
	var job struct {
		Lane        string `db:"lane"`
		Claims      string `db:"claims"`
		OperationID string `db:"operation_id"`
	}
	if err := db.GetContext(ctx, &job, `SELECT lane, claims, operation_id FROM jobs WHERE id = 'legacy'`); err != nil {
		t.Fatal(err)
	}
	if job.Lane != "normal" || job.Claims != "[]" || job.OperationID != "" {
		t.Fatalf("migrated queue defaults: %+v", job)
	}
	var tile string
	if err := db.GetContext(ctx, &tile, `SELECT tile_id FROM job_tiles WHERE job_id = 'legacy'`); err != nil || tile != "tile-id" {
		t.Fatalf("migrated job_tiles row = %q, %v", tile, err)
	}

	// Downgrade and reapply with no pauses as a control, then verify a live
	// pause aborts the downgrade and its row is still there.
	if err := sqlite.MigrateSteps(db, cfg, -1); err != nil {
		t.Fatal(err)
	}
	if err := sqlite.MigrateSteps(db, cfg, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO job_pauses (resource, operation_id, phase, reason)
		VALUES ('env:prod', 'move-prod', 'attention', 'Needs attention')`); err != nil {
		t.Fatal(err)
	}
	if err := sqlite.MigrateSteps(db, cfg, -1); err == nil {
		t.Fatal("downgrade succeeded with a live pause")
	}
	var phase string
	if err := db.GetContext(ctx, &phase, `SELECT phase FROM job_pauses WHERE resource = 'env:prod'`); err != nil || phase != "attention" {
		t.Fatalf("pause after refused downgrade = %q, %v", phase, err)
	}
}
