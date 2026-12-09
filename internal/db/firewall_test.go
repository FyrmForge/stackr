package db_test

import (
	"os"
	"testing"
)

// 027 adds two text columns: tiles that exist read ” in both, and the down
// migration takes the columns away again.
func TestFirewallMigrationKeepsOldTiles(t *testing.T) {
	db := sliceWorld(t)
	read := func(name string) string {
		b, err := os.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	execAll(t, db, []stmt{{read("027_firewall.down.sql"), nil}})
	execAll(t, db, []stmt{{read("027_firewall.up.sql"), nil}})
	var got struct {
		PublishedAllow string `db:"published_allow"`
		Internet       string `db:"internet"`
	}
	if err := db.Get(&got, `SELECT published_allow, internet FROM tiles WHERE id = 'api'`); err != nil {
		t.Fatal(err)
	}
	if got.PublishedAllow != "" || got.Internet != "" {
		t.Errorf("old tile after 027 = %+v", got)
	}
	execAll(t, db, []stmt{{`UPDATE tiles SET published_allow = '10.0.0.1' || char(10) || '10.0.0.0/8', internet = 'none' WHERE id = 'api'`, nil}})
}
