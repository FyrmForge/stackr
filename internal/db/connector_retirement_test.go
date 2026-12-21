package db_test

import (
	"path/filepath"
	"testing"

	"github.com/FyrmForge/hamr/pkg/db/sqlite"

	appdb "github.com/FyrmForge/stackr/internal/db"
)

func TestConnectorRetirementMigrationKeepsExistingRemovalAndDNS(t *testing.T) {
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
	for _, stmt := range []string{
		`INSERT INTO connectors (id, kind, name, host, settings, created_at) VALUES
		('removing', 'x-install', 'Removing', 'example.org', 'stored', CURRENT_TIMESTAMP),
		('live', 'x-live', 'Live', 'example.net', 'other', CURRENT_TIMESTAMP)`,
		`INSERT INTO connector_lifecycle_runs (
		id, install_id, version, stage, image, image_digest, manifest, source_version, target_version, settings_revision,
		actor_id, actor_key_id, status, generation, steps, attempts, error, created_at, updated_at
		) VALUES ('op', 'install', 1, 'remove', 'registry/image', 'sha256:pinned', '{}', '1.0', '', 'revision',
		'operator', '', 'attention', 1, '[]', '[]', '', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		`INSERT INTO dns_domains (id, connector_id, name, share_all, org_ids, created_at)
		VALUES ('zone', 'removing', 'example.org', 1, '[]', CURRENT_TIMESTAMP)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := sqlite.MigrateSteps(db, cfg, 1); err != nil {
		t.Fatal(err)
	}
	var state, credential string
	if err := db.QueryRow(`SELECT removal_state, settings FROM connectors WHERE id = 'removing'`).Scan(&state, &credential); err != nil || state != "removing" || credential != "stored" {
		t.Fatalf("existing removal state = %q, credential unchanged = %t, error = %v", state, credential == "stored", err)
	}
	if err := db.Get(&state, `SELECT removal_state FROM connectors WHERE id = 'live'`); err != nil || state != "" {
		t.Fatalf("live account state = %q, %v", state, err)
	}
	if err := sqlite.MigrateSteps(db, cfg, -1); err != nil {
		t.Fatal(err)
	}
	if err := db.Get(&state, `SELECT connector_id FROM dns_domains WHERE id = 'zone'`); err != nil || state != "removing" {
		t.Fatalf("downgrade changed the stored zone reference: %q, %v", state, err)
	}
	if err := sqlite.MigrateSteps(db, cfg, 1); err != nil {
		t.Fatal(err)
	}
	// The lifecycle row still owns an in-flight removal. Only a disconnected
	// account would be mistaken for a usable one after downgrade.
	if _, err := db.Exec(`UPDATE connectors SET removal_state = 'removed' WHERE id = 'removing'`); err != nil {
		t.Fatal(err)
	}
	if err := sqlite.MigrateSteps(db, cfg, -1); err == nil {
		t.Fatal("downgrade accepted an account with a retained removal state")
	}
	if err := db.Get(&state, `SELECT removal_state FROM connectors WHERE id = 'removing'`); err != nil || state != "removed" {
		t.Fatalf("refused downgrade changed removal state: %q, %v", state, err)
	}
}
