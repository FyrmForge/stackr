package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// A fresh database holds the built-in row first; added lists follow by name.
func TestCatalogListsOrderAndCRUD(t *testing.T) {
	s := servicetest.Store(t)
	ctx := context.Background()
	for _, name := range []string{"zeta", "Alpha"} {
		if err := s.CatalogLists.Create(ctx, store.CatalogList{ID: name, URL: "https://x/" + name, Name: name, Enabled: true, CreatedAt: t0}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.CatalogLists.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range rows {
		names = append(names, r.Name)
	}
	if len(names) != 3 || names[0] != "FyrmForge" || names[1] != "Alpha" || names[2] != "zeta" {
		t.Fatalf("order = %v", names)
	}

	got, err := s.CatalogLists.Get(ctx, "zeta")
	if err != nil {
		t.Fatal(err)
	}
	got.Error = "unreachable"
	got.Body = "catalog: 1"
	if err := s.CatalogLists.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	if again, _ := s.CatalogLists.Get(ctx, "zeta"); again.Error != "unreachable" || again.Body != "catalog: 1" {
		t.Errorf("after update: %+v", again)
	}

	if err := s.CatalogLists.Delete(ctx, "zeta"); err != nil {
		t.Fatal(err)
	}
	if err := s.CatalogLists.Delete(ctx, "zeta"); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("second delete = %v, want not found", err)
	}
}

// The url is unique in the table, so a second list on the same address is a
// conflict, not a second row.
func TestCatalogListsURLUnique(t *testing.T) {
	s := servicetest.Store(t)
	ctx := context.Background()
	if err := s.CatalogLists.Create(ctx, store.CatalogList{ID: "a", URL: "https://x/a", Name: "A", CreatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	err := s.CatalogLists.Create(ctx, store.CatalogList{ID: "b", URL: "https://x/a", Name: "B", CreatedAt: t0})
	if _, ok := errs.IsConflict(err); !ok {
		t.Errorf("duplicate url = %v, want conflict", err)
	}
}
