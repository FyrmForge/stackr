package db

import (
	"context"
	"fmt"

	"github.com/jmoiron/sqlx"
)

// m049 runs the operator tables' SQL, then adds the columns that the
// operated, provision, binding, backup and volume tables gain. Each column is
// checked before it is added, so a run that stops between two is finished
// by the next one.
type m049 struct{}

func (m049) Version() int { return 49 }

func (m049) Up(_ context.Context, m *Migrator) error {
	if err := m.RunSQL(49); err != nil {
		return err
	}
	for _, c := range []struct{ table, column, def string }{
		{"operated_instances", "operator_revision_id", "TEXT REFERENCES operator_revisions (id)"},
		{"operated_instances", "replayed_start", "TEXT NOT NULL DEFAULT ''"},
		{"operated_instances", "action_exec", "TEXT NOT NULL DEFAULT ''"},
		{"operated_instances", "restore_owed", "INTEGER NOT NULL DEFAULT 0"},
		{"provisions", "state", "TEXT NOT NULL DEFAULT '' CHECK (state IN ('', 'pending', 'deleting'))"},
		{"provisions", "state_reason", "TEXT NOT NULL DEFAULT ''"},
		{"bindings", "state", "TEXT NOT NULL DEFAULT '' CHECK (state IN ('', 'pending', 'deleting'))"},
		{"bindings", "state_reason", "TEXT NOT NULL DEFAULT ''"},
		{"bindings", "want_access", "TEXT NOT NULL DEFAULT ''"},
		{"backup_runs", "slot_map", "TEXT NOT NULL DEFAULT ''"},
		{"volumes", "kept_slots", "TEXT NOT NULL DEFAULT ''"},
	} {
		if err := addColumn(m.db, c.table, c.column, c.def); err != nil {
			return err
		}
	}
	return nil
}

// addColumn adds one column unless the table has it.
func addColumn(db *sqlx.DB, table, column, def string) error {
	var n int
	if err := db.Get(&n, `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, def))
	return err
}
