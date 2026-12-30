package db_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/FyrmForge/hamr/pkg/db/sqlite"

	appdb "github.com/FyrmForge/stackr/internal/db"
)

// 046 puts every node that exists at the upgrade Off (address_off = 1) and
// leaves the rest of the row alone; a node made after it is 0 (Automatic).
func TestNodeAddressOffMigration(t *testing.T) {
	db, err := sqlite.ConnectContext(context.Background(), filepath.Join(t.TempDir(), "d.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := appdb.MigrateConfig()
	if err := sqlite.MigrateSteps(db, cfg, 31); err != nil { // 001 to 031
		t.Fatal(err)
	}
	if v, _, err := sqlite.MigrateVersion(db, cfg); err != nil || v != 31 {
		t.Fatalf("version %d, %v", v, err)
	}
	ins := `INSERT INTO nodes (id, name, slug, role, tags, range_cidr, wg_public_key, wg_address, status, created_at, public_ip)
		VALUES (?, ?, ?, ?, '[]', ?, ?, '', ?, '2026-01-01 00:00:00', ?)`
	for _, a := range [][]any{
		{"n1", "ctl", "ctl", "controller", "controller", "", "online", ""},
		{"n2", "typed", "typed", "worker", "10.1.0.0/16", "k2", "online", "203.0.113.5"},
		{"n3", "waiting", "waiting", "worker", "pending:n3", "k3", "pending", ""},
	} {
		if _, err := db.Exec(ins, a...); err != nil {
			t.Fatal(err)
		}
	}
	if err := sqlite.MigrateSteps(db, cfg, 15); err != nil { // to 046
		t.Fatal(err)
	}
	type row struct {
		ID       string `db:"id"`
		PublicIP string `db:"public_ip"`
		Status   string `db:"status"`
		Off      int    `db:"address_off"`
		FoundIP  string `db:"found_ip"`
	}
	read := func() map[string]row {
		var rs []row
		if err := db.Select(&rs, `SELECT id, public_ip, status, address_off, found_ip FROM nodes`); err != nil {
			t.Fatal(err)
		}
		m := map[string]row{}
		for _, r := range rs {
			m[r.ID] = r
		}
		return m
	}
	got := read()
	if len(got) != 3 || got["n1"].Off != 1 || got["n2"].Off != 1 || got["n3"].Off != 1 {
		t.Fatalf("after up: %+v", got)
	}
	if got["n2"].PublicIP != "203.0.113.5" || got["n3"].Status != "pending" || got["n2"].FoundIP != "" {
		t.Fatalf("the rest of the row changed: %+v", got)
	}
	if _, err := db.Exec(ins, "n4", "later", "later", "worker", "10.2.0.0/16", "k4", "online", ""); err != nil {
		t.Fatal(err)
	}
	if got = read(); got["n4"].Off != 0 {
		t.Fatalf("a node made after the migration is %d, want 0", got["n4"].Off)
	}
	// down, then up again: the column goes and comes back, every node Off
	if err := sqlite.MigrateSteps(db, cfg, -1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`SELECT address_off FROM nodes`); err == nil {
		t.Fatal("down kept address_off")
	}
	if err := sqlite.MigrateSteps(db, cfg, 1); err != nil {
		t.Fatal(err)
	}
	got = read()
	if len(got) != 4 || got["n1"].Off != 1 || got["n4"].Off != 1 {
		t.Fatalf("after down and up: %+v", got)
	}
}
