package db_test

import (
	"os"
	"testing"
)

func TestRetirePanelFallbackKeepsPanelMode(t *testing.T) {
	db := sliceWorld(t)
	migration, err := os.ReadFile("migrations/041_retire_panel_fallback.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	execAll(t, db, []stmt{
		{`INSERT OR REPLACE INTO settings (key, value) VALUES
			('panel_tailscale', 'true'), ('tailscale.panel_pause', '{}'),
			('problem.xconn.tailscale1.panel_paused', '{}'),
			('ingress.panel_split', '{"value":true}'),
			('problem.xconn.tailscale1.listener', '{}')`, nil},
		{string(migration), nil},
	})
	var mode, split string
	if err := db.QueryRow(`SELECT value FROM settings WHERE key='panel_tailscale'`).Scan(&mode); err != nil || mode != "true" {
		t.Fatalf("panel mode = %q, %v", mode, err)
	}
	if err := db.QueryRow(`SELECT value FROM settings WHERE key='ingress.panel_split'`).Scan(&split); err != nil || split != `{"value":true}` {
		t.Fatalf("verified split state = %q, %v", split, err)
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM settings WHERE key='tailscale.panel_pause' OR key GLOB 'problem.xconn.*.panel_paused'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("fallback records = %d, %v", count, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM settings WHERE key='problem.xconn.tailscale1.listener'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("listener problems = %d, %v", count, err)
	}
}
