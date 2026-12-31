package catalog_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/catalog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func TestCatalogRules(t *testing.T) {
	ctx := context.Background()
	l := catalog.New(servicetest.Store(t).CatalogLists)
	add := func(id, url, name string) error {
		return l.Create(ctx, store.CatalogList{ID: id, URL: url, Name: name, Enabled: true, CreatedAt: t0})
	}
	if err := add("a", "https://x/a", "Acme"); err != nil {
		t.Fatal(err)
	}

	// name is used once, case-insensitive, also against the built-in list
	if _, ok := errs.IsConflict(add("b", "https://x/b", "acme")); !ok {
		t.Error("same name in other case was not refused")
	}
	if _, ok := errs.IsConflict(add("c", "https://x/c", "FYRMFORGE")); !ok {
		t.Error("built-in name taken was not refused")
	}
	// address is used once
	if _, ok := errs.IsConflict(add("d", "https://x/a", "Other")); !ok {
		t.Error("same address was not refused")
	}

	// built-in list: never removed, address never set
	if err := l.Delete(ctx, catalog.Builtin); !errors.Is(err, errs.ErrRefused) {
		t.Errorf("delete built-in = %v, want refused", err)
	}
	b, err := l.Get(ctx, catalog.Builtin)
	if err != nil {
		t.Fatal(err)
	}
	b.URL = "https://evil/list"
	if err := l.Save(ctx, b); !errors.Is(err, errs.ErrRefused) {
		t.Errorf("set built-in url = %v, want refused", err)
	}
	b.URL = ""
	if err := l.Save(ctx, b); err != nil {
		t.Errorf("save built-in unchanged = %v", err)
	}

	// save of another list may keep its own name and address
	a, err := l.Get(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	a.Error = "timeout"
	if err := l.Save(ctx, a); err != nil {
		t.Errorf("save own list = %v", err)
	}

	// removing an added list works
	if err := l.Delete(ctx, "a"); err != nil {
		t.Errorf("delete added = %v", err)
	}
	if err := add("e", "https://x/a", "Acme"); err != nil {
		t.Errorf("name and address free again = %v", err)
	}
}
