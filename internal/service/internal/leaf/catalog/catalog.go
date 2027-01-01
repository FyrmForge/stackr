// Package catalog owns catalog_lists: the connector lists an admin reads
// from. The built-in row is never removed and its address never set; a name
// is used once, and an address once. No network and no parsing here.
package catalog

import (
	"context"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Builtin is the id of the built-in FyrmForge list. Its address comes from
// the build, so its url stays empty.
const Builtin = "default"

type Leaf struct{ rows store.CatalogListStore }

func New(rows store.CatalogListStore) *Leaf { return &Leaf{rows: rows} }

// List is every list, the built-in one first.
func (l *Leaf) List(ctx context.Context) ([]store.CatalogList, error) {
	return l.rows.List(ctx)
}

// Get is one list; errs.ErrNotFound when there is none.
func (l *Leaf) Get(ctx context.Context, id string) (store.CatalogList, error) {
	return l.rows.Get(ctx, id)
}

// Create adds a list. The name and the address must be new.
func (l *Leaf) Create(ctx context.Context, row store.CatalogList) error {
	if err := l.unique(ctx, row); err != nil {
		return err
	}
	return l.rows.Create(ctx, row)
}

// Save rewrites a list. The built-in list keeps its empty address; the name
// and the address stay unique among the others.
func (l *Leaf) Save(ctx context.Context, row store.CatalogList) error {
	old, err := l.rows.Get(ctx, row.ID)
	if err != nil {
		return err
	}
	if row.ID == Builtin && row.URL != old.URL {
		return errs.Refusedf("The built-in list has its own address.")
	}
	if err := l.unique(ctx, row); err != nil {
		return err
	}
	return l.rows.Update(ctx, row)
}

// Delete removes a list. The built-in list cannot be removed.
func (l *Leaf) Delete(ctx context.Context, id string) error {
	if id == Builtin {
		return errs.Refusedf("The built-in list cannot be removed.")
	}
	return l.rows.Delete(ctx, id)
}

// unique refuses a name or an address that another list already has.
func (l *Leaf) unique(ctx context.Context, row store.CatalogList) error {
	all, err := l.rows.List(ctx)
	if err != nil {
		return err
	}
	for _, o := range all {
		if o.ID == row.ID {
			continue
		}
		if o.URL == row.URL {
			return errs.Conflictf("That list is already added.")
		}
		if strings.EqualFold(o.Name, row.Name) {
			return errs.Conflictf("You already have a list called %s.", row.Name)
		}
	}
	return nil
}
