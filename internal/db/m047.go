package db

import "context"

// m047 makes the done marks of the Go migrations and the kept_slices table.
type m047 struct{}

func (m047) Version() int { return 47 }

func (m047) Up(_ context.Context, m *Migrator) error { return m.RunSQL(47) }
