package db_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/FyrmForge/hamr/pkg/db/sqlite"

	appdb "github.com/FyrmForge/stackr/internal/db"
)

func TestConnectorUpgradeSnapshotDowngradeRetainsSnapshot(t *testing.T) {
	t.Parallel()
	db, err := sqlite.ConnectContext(context.Background(), filepath.Join(t.TempDir(), "stackr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := appdb.MigrateConfig()
	if err := sqlite.MigrateSteps(db, cfg, 35); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO connector_installs (id, name, label, image, digest, manifest, node_id, port, memory_mb, cpu_limit, token, token_hash, created_at)
		VALUES ('install', '', '', '', '', '{}', '', 0, 0, 0, '', '', CURRENT_TIMESTAMP);
		INSERT INTO connector_lifecycle_runs (
			id, install_id, version, stage, image, image_digest, manifest, source_version, target_version, settings_revision,
			actor_id, actor_key_id, status, generation, steps, attempts, error, created_at, updated_at
		) VALUES ('run', 'install', 1, 'upgrade', 'image', 'sha256:pinned', 'manifest', '1', '2', 'reviewed',
			'operator', '', 'attention', 1, '[]', '[]', '', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP);
		INSERT INTO connector_upgrade_snapshots (run_id, install_id, data, created_at) VALUES ('run', 'install', X'01', CURRENT_TIMESTAMP);`)
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlite.MigrateSteps(db, cfg, -1); err == nil {
		t.Fatal("downgrade discarded a retained upgrade snapshot")
	}
	var data []byte
	if err := db.Get(&data, `SELECT data FROM connector_upgrade_snapshots WHERE run_id = 'run'`); err != nil || len(data) != 1 || data[0] != 1 {
		t.Fatalf("snapshot after refused downgrade: %v, %v", data, err)
	}
}
