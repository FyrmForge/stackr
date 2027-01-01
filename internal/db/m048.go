package db

import "context"

// m048 makes the catalog_lists table with its built-in row.
type m048 struct{}

func (m048) Version() int { return 48 }

func (m048) Up(_ context.Context, m *Migrator) error { return m.RunSQL(48) }
