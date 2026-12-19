package db_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/FyrmForge/hamr/pkg/db/sqlite"

	appdb "github.com/FyrmForge/stackr/internal/db"
)

func TestConnectorLifecycleDowngradeRefusesOpenRun(t *testing.T) {
	t.Parallel()
	db, err := sqlite.ConnectContext(context.Background(), filepath.Join(t.TempDir(), "stackr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := appdb.MigrateConfig()
	if err := sqlite.MigrateSteps(db, cfg, 34); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO connector_lifecycle_runs (
		id, install_id, version, stage, image, image_digest, manifest, source_version, target_version, settings_revision,
		actor_id, actor_key_id, status, generation, steps, attempts, error, created_at, updated_at
	) VALUES (
		'operation', 'installation', 1, 'remove', 'registry/image', 'sha256:pinned', 'manifest', '1.0', '', 'revision',
		'operator', '', 'attention', 1, '[]', '[]', 'Outcome unknown', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP
	)`)
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlite.MigrateSteps(db, cfg, -1); err == nil {
		t.Fatal("downgrade discarded an open lifecycle run")
	}
	var status string
	if err := db.Get(&status, `SELECT status FROM connector_lifecycle_runs WHERE id = 'operation'`); err != nil || status != "attention" {
		t.Fatalf("run did not survive refused downgrade: status=%q err=%v", status, err)
	}
}
