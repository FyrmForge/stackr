// Package cutover owns ingress_cutovers: the per host state of a move between
// the public and the private ingress. It stores state and decides nothing.
package cutover

import (
	"context"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type Leaf struct{ rows store.IngressCutoverStore }

func New(rows store.IngressCutoverStore) *Leaf { return &Leaf{rows} }

// Get is errs.ErrNotFound for a host with no cutover.
func (l *Leaf) Get(ctx context.Context, host string) (store.IngressCutover, error) {
	return l.rows.Get(ctx, host)
}

func (l *Leaf) List(ctx context.Context) ([]store.IngressCutover, error) {
	return l.rows.List(ctx)
}

// Upsert writes the whole row by host.
func (l *Leaf) Upsert(ctx context.Context, c store.IngressCutover) error {
	return l.rows.Upsert(ctx, c)
}

func (l *Leaf) Delete(ctx context.Context, host string) error {
	return l.rows.Delete(ctx, host)
}
