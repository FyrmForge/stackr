package db_test

import (
	"os"
	"testing"
	"time"
)

// 032 pins an env to its placement only where its stack, org and the default
// would not put it there; 034 leaves the upgrade marker.
func TestTierDefaultsMigration(t *testing.T) {
	db := sliceWorld(t)
	read := func(name string) string {
		b, err := os.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	now := time.Now()
	env := func(id, stack, typ, placement string) stmt {
		return stmt{`INSERT INTO environments (id, stack_id, name, slug, type, settings, color, position, network, from_kind, from_branch, auto, created_at, placement_id)
			VALUES (?, ?, ?, ?, ?, '{}', '', 0, 'net', 'branch', 'main', 1, ?, ?)`,
			[]any{id, stack, id, id, typ, now, placement}}
	}
	stack := func(id, org string) stmt {
		return stmt{`INSERT INTO stacks VALUES (?, ?, ?, ?, '', '{}', '', '', '', '', ?, NULL)`, []any{id, org, id, id, now}}
	}
	execAll(t, db, []stmt{
		{read("034_direct_approval_retired.down.sql"), nil},
		{read("033_ingress_cutovers.down.sql"), nil},
		{read("032_tier_defaults.down.sql"), nil},
		{`INSERT INTO placements (id, name, created_at) VALUES ('pa', 'a', ?), ('pb', 'b', ?)`, []any{now, now}},
		{`INSERT INTO orgs VALUES ('o2','Globex','globex','','','{}',NULL,'',?,'','','','',0,'pb')`, []any{now}},
		stack("s2", "o1"),
		stack("s4", "o2"),
		{`UPDATE stacks SET placement_id = 'pb' WHERE id = 's2'`, nil},
		{`UPDATE environments SET placement_id = 'pa' WHERE id = 'e1'`, nil},
		env("e2", "s1", "static", ""),
		env("e3", "s2", "static", "pb"),
		env("e4", "s2", "static", "pa"),
		env("e5", "s4", "static", "pb"),
		env("e6", "s1", "ephemeral", "pa"),
		env("e7", "s1", "static", ""),
		env("e8", "s4", "static", "pa"),
		{`UPDATE environments SET placement_id = (SELECT id FROM placements WHERE name = 'default') WHERE id = 'e2'`, nil},
		{read("032_tier_defaults.up.sql"), nil},
		{read("033_ingress_cutovers.up.sql"), nil},
		{read("034_direct_approval_retired.up.sql"), nil},
	})
	got := map[string]string{}
	rows, err := db.Query(`SELECT id, COALESCE(pin_placement_id, '-') FROM environments`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, pin string
		if err := rows.Scan(&id, &pin); err != nil {
			t.Fatal(err)
		}
		got[id] = pin
	}
	for id, want := range map[string]string{
		"e1": "pa", // off the default, no stack or org pin
		"e2": "-",  // the default
		"e3": "-",  // the stack's pin
		"e4": "pa", // not the stack's pin
		"e5": "-",  // the org's pin, no stack pin
		"e6": "-",  // ephemeral
		"e7": "-",  // no placement
		"e8": "pa", // not the org's pin
	} {
		if got[id] != want {
			t.Errorf("env %s pin = %q, want %q", id, got[id], want)
		}
	}
	var marker string
	if err := db.Get(&marker, `SELECT value FROM settings WHERE key = 'upgrade.direct_retired'`); err != nil || marker != "1" {
		t.Errorf("marker = %q, %v", marker, err)
	}
	if n := count(t, db, "ingress_cutovers"); n != 0 {
		t.Errorf("ingress_cutovers has %d rows", n)
	}
}
