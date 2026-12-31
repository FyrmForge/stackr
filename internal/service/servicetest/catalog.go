package servicetest

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// CatalogList seeds an added connector list with body as its last good copy,
// read an hour ago, and returns its id. why, when set, is why the read after
// that failed.
func (e *Env) CatalogList(t *testing.T, name, url, body, why string) string {
	t.Helper()
	at := time.Now().Add(-time.Hour).UTC()
	id := uuid.NewString()
	must(t, e.Store.CatalogLists.Create(context.Background(), store.CatalogList{
		ID: id, URL: url, Name: name, Enabled: true, Body: body, FetchedAt: &at, TriedAt: &at, Error: why, CreatedAt: at,
	}))
	return id
}
