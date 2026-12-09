package db_test

import (
	"os"
	"testing"
)

// 030 resets every stored internet none (tiles and the settings of orgs,
// stacks, environments and the server defaults) and leaves other values and
// keys alone; it adds tiles.build_internet.
func TestInternetNoneResetMigration(t *testing.T) {
	db := sliceWorld(t)
	read := func(name string) string {
		b, err := os.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	execAll(t, db, []stmt{
		{read("030_internet_none_reset.down.sql"), nil},
		{`UPDATE tiles SET internet = 'none' WHERE id = 'api'`, nil},
		{`UPDATE tiles SET internet = 'open' WHERE id = 'reporter'`, nil},
		{`UPDATE orgs SET settings = '{"internet":"none","x":1}'`, nil},
		{`UPDATE stacks SET settings = '{"internet":"open"}'`, nil},
		{`UPDATE environments SET settings = '{"internet":"none"}'`, nil},
		{`INSERT INTO settings (key, value) VALUES ('defaults', '{"internet":"none","y":2}')`, nil},
		{read("030_internet_none_reset.up.sql"), nil},
	})
	str := func(q string) string {
		var s string
		if err := db.Get(&s, q); err != nil {
			t.Fatal(err)
		}
		return s
	}
	for q, want := range map[string]string{
		`SELECT internet FROM tiles WHERE id = 'api'`:       "",
		`SELECT internet FROM tiles WHERE id = 'reporter'`:  "open",
		`SELECT build_internet FROM tiles WHERE id = 'api'`: "",
		`SELECT settings FROM orgs`:                         `{"x":1}`,
		`SELECT settings FROM stacks`:                       `{"internet":"open"}`,
		`SELECT settings FROM environments`:                 `{}`,
		`SELECT value FROM settings WHERE key = 'defaults'`: `{"y":2}`,
	} {
		if got := str(q); got != want {
			t.Errorf("%s = %q, want %q", q, got, want)
		}
	}
}
