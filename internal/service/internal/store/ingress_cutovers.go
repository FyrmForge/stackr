package store

import (
	"context"
	"time"
)

// IngressCutover is a row of ingress_cutovers: one host's move between the
// public and the private ingress, keyed by host.
type IngressCutover struct {
	Host       string    `db:"host" json:"host"`
	Direction  string    `db:"direction" json:"direction"` // to_private, to_public
	Step       string    `db:"step" json:"step"`           // routes, records, split, retire, done
	Generation string    `db:"generation" json:"generation"`
	Acks       string    `db:"acks" json:"acks"` // JSON list of node ids
	Report     string    `db:"report" json:"report"`
	Error      string    `db:"error" json:"error"`
	StartedAt  time.Time `db:"started_at" json:"started_at"`
	UpdatedAt  time.Time `db:"updated_at" json:"updated_at"`
}

type IngressCutoverStore interface {
	// Get is ErrNotFound for a host with no cutover.
	Get(ctx context.Context, host string) (IngressCutover, error)
	// List is ordered by host.
	List(ctx context.Context) ([]IngressCutover, error)
	// Upsert writes the row by host, replacing every other column.
	Upsert(ctx context.Context, c IngressCutover) error
	// Delete of a missing host is not an error.
	Delete(ctx context.Context, host string) error
}

type ingressCutovers struct{ q querier }

const cutoverCols = "host, direction, step, generation, acks, report, error, started_at, updated_at"

func (s ingressCutovers) Get(ctx context.Context, host string) (IngressCutover, error) {
	var c IngressCutover
	err := s.q.GetContext(ctx, &c, "SELECT "+cutoverCols+" FROM ingress_cutovers WHERE host = ?", host)
	return c, mapErr(err)
}

func (s ingressCutovers) List(ctx context.Context) ([]IngressCutover, error) {
	var rows []IngressCutover
	err := s.q.SelectContext(ctx, &rows, "SELECT "+cutoverCols+" FROM ingress_cutovers ORDER BY host")
	return rows, mapErr(err)
}

func (s ingressCutovers) Upsert(ctx context.Context, c IngressCutover) error {
	_, err := s.q.ExecContext(ctx, `INSERT INTO ingress_cutovers (`+cutoverCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (host) DO UPDATE SET direction = excluded.direction, step = excluded.step,
		generation = excluded.generation, acks = excluded.acks, report = excluded.report,
		error = excluded.error, started_at = excluded.started_at, updated_at = excluded.updated_at`,
		c.Host, c.Direction, c.Step, c.Generation, c.Acks, c.Report, c.Error, c.StartedAt, c.UpdatedAt)
	return mapErr(err)
}

func (s ingressCutovers) Delete(ctx context.Context, host string) error {
	_, err := s.q.ExecContext(ctx, "DELETE FROM ingress_cutovers WHERE host = ?", host)
	return mapErr(err)
}
