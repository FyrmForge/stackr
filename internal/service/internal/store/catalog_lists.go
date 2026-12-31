package store

import (
	"context"
	"time"
)

// CatalogList is a row of catalog_lists: the built-in connector list or one an
// admin added by address. Body is the last good copy, raw; Error says why the
// last read failed.
type CatalogList struct {
	ID        string     `db:"id" json:"id"`
	URL       string     `db:"url" json:"url"`
	Name      string     `db:"name" json:"name"`
	Enabled   bool       `db:"enabled" json:"enabled"`
	Body      string     `db:"body" json:"body"`
	FetchedAt *time.Time `db:"fetched_at" json:"fetched_at"`
	TriedAt   *time.Time `db:"tried_at" json:"tried_at"`
	Error     string     `db:"error" json:"error"`
	CreatedAt time.Time  `db:"created_at" json:"created_at"`
}

type CatalogListStore interface {
	// List is the built-in list first, then the rest by name.
	List(ctx context.Context) ([]CatalogList, error)
	Get(ctx context.Context, id string) (CatalogList, error)
	Create(ctx context.Context, l CatalogList) error
	Update(ctx context.Context, l CatalogList) error
	Delete(ctx context.Context, id string) error
}

var catalogListsT = newTable[CatalogList]("catalog_lists", nil)

type catalogLists struct{ crud[CatalogList] }

func (s catalogLists) List(ctx context.Context) ([]CatalogList, error) {
	return s.many(ctx, "1 = 1 ORDER BY id = 'default' DESC, name COLLATE NOCASE")
}
