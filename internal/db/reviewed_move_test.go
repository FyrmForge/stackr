package db_test

import (
	"path/filepath"
	"testing"

	"github.com/FyrmForge/hamr/pkg/db/sqlite"
	appdb "github.com/FyrmForge/stackr/internal/db"
)

func TestReviewedMoveDowngradePreservesInterruptedBatch(t *testing.T) {
	t.Parallel()
	db, err := sqlite.ConnectContext(t.Context(), filepath.Join(t.TempDir(), "stackr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := appdb.MigrateConfig()
	if err := sqlite.MigrateSteps(db, cfg, 45); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO placements (id,name,created_at) VALUES ('p','west',CURRENT_TIMESTAMP);
 INSERT INTO placement_moves(id,placement_id,from_node,to_node,restore,state,by,key_id,started_at,error,review,pin_scope)
 VALUES ('m','p','a','b',0,'failed','owner','',CURRENT_TIMESTAMP,'interrupted','{}','stack:one')`); err != nil {
		t.Fatal(err)
	}
	if err := sqlite.MigrateSteps(db, cfg, -1); err == nil {
		t.Fatal("lost an unfinished move review")
	}
	var saved string
	if err := db.Get(&saved, `SELECT review FROM placement_moves WHERE pin_scope='stack:one'`); err != nil || saved != "{}" {
		t.Fatalf("saved review = %q, %v", saved, err)
	}
}
