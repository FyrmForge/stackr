package db_test

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"github.com/FyrmForge/hamr/pkg/db/sqlite"

	appdb "github.com/FyrmForge/stackr/internal/db"
)

func TestConnectorKVSchemaMigration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := sqlite.ConnectContext(ctx, filepath.Join(t.TempDir(), "stackr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := appdb.MigrateConfig()
	if err := sqlite.MigrateSteps(db, cfg, 32); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO connector_installs (id, name, label, image, digest, manifest, node_id, port, memory_mb, cpu_limit, token, token_hash, created_at)
		VALUES ('connector', '', '', '', '', '{}', '', 0, 0, 0, '', '', CURRENT_TIMESTAMP)`)
	if err != nil {
		t.Fatal(err)
	}
	legacy := []byte{'e', 'n', 'c', '2', ':', 0, 255}
	if _, err := db.Exec(`INSERT INTO connector_kv (install_id, key, value, size) VALUES ('connector', 'state', ?, ?)`,
		legacy, len("state")+len(legacy)); err != nil {
		t.Fatal(err)
	}
	if err := sqlite.MigrateSteps(db, cfg, 1); err != nil {
		t.Fatal(err)
	}
	var row struct {
		Value    []byte `db:"value"`
		Encoding int    `db:"encoding"`
	}
	if err := db.Get(&row, `SELECT value, encoding FROM connector_kv WHERE key = 'state'`); err != nil {
		t.Fatal(err)
	}
	if row.Encoding != 0 || !bytes.Equal(row.Value, legacy) {
		t.Fatal("schema upgrade changed legacy bytes or guessed the encoding")
	}
	if err := sqlite.MigrateSteps(db, cfg, -1); err != nil {
		t.Fatal(err)
	}
	if err := sqlite.MigrateSteps(db, cfg, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE connector_kv SET encoding = 1 WHERE key = 'state'`); err != nil {
		t.Fatal(err)
	}
	if err := sqlite.MigrateSteps(db, cfg, -1); err == nil {
		t.Fatal("downgrade succeeded with encrypted values")
	}
	if err := db.Get(&row, `SELECT value, encoding FROM connector_kv WHERE key = 'state'`); err != nil || row.Encoding != 1 {
		t.Fatalf("downgrade removed the encoding marker: %v", err)
	}
}
