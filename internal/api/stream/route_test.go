package stream

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream/wire"
)

// newGuard builds a panel with one unmarked route, an API style route, a
// canvas stream route and a flip stream route under a counting group. hits
// counts every group middleware and handler that runs.
func newGuard(t *testing.T, hits *int) *echo.Echo {
	t.Helper()
	count := func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			*hits++
			return next(c)
		}
	}
	ok := func(c *echo.Context) error {
		*hits++
		return c.String(http.StatusOK, "ok")
	}
	e := echo.New()
	e.Use(Allow)
	g := e.Group("/g")
	g.Use(count)
	g.GET("/plain", ok)
	g.GET("/api/v1/x", ok)
	GET(g, "/canvas/:x", wire.Canvas, func(c *echo.Context) error {
		*hits++
		k, found := KindOf(c)
		if !found || k != wire.Canvas {
			t.Errorf("KindOf = %q, %v; want canvas", k, found)
		}
		return c.String(http.StatusOK, "canvas")
	}, count)
	GET(g, "/flip", wire.Flip, ok)
	return e
}

func mark(r *http.Request) *http.Request {
	return r.WithContext(WithSub(context.Background(), func(k wire.Kind) bool { return k == wire.Canvas }))
}

// A subscription reaches only the stream routes of an accepted kind. Every
// other request is refused with 404 before any middleware or handler runs.
func TestAllowRefusesMarked(t *testing.T) {
	for _, tc := range []struct{ name, method, path string }{
		{"unmarked route", http.MethodGet, "/g/plain"},
		{"api style route", http.MethodGet, "/g/api/v1/x"},
		{"stream of another kind", http.MethodGet, "/g/flip"},
		{"no route", http.MethodGet, "/nothing"},
		{"post", http.MethodPost, "/g/canvas/1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits int
			e := newGuard(t, &hits)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, mark(httptest.NewRequest(tc.method, tc.path, nil)))
			if rec.Code != http.StatusNotFound {
				t.Errorf("status %d, want 404", rec.Code)
			}
			if hits != 0 {
				t.Errorf("%d middleware or handler calls ran, want 0", hits)
			}
		})
	}
}

func TestAllowPassesMarkedCanvas(t *testing.T) {
	var hits int
	e := newGuard(t, &hits)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, mark(httptest.NewRequest(http.MethodGet, "/g/canvas/1", nil)))
	if rec.Code != http.StatusOK || rec.Body.String() != "canvas" {
		t.Errorf("status %d body %q, want 200 canvas", rec.Code, rec.Body.String())
	}
	if hits != 3 {
		t.Errorf("%d calls ran, want 3 (group middleware, route middleware, handler)", hits)
	}
}

// Without the mark the guard does nothing: the same routes answer as before.
func TestAllowLeavesUnmarkedAlone(t *testing.T) {
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/g/plain", http.StatusOK},
		{"/g/api/v1/x", http.StatusOK},
		{"/g/flip", http.StatusOK},
		{"/nothing", http.StatusNotFound},
	} {
		var hits int
		e := newGuard(t, &hits)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != tc.want {
			t.Errorf("%s: status %d, want %d", tc.path, rec.Code, tc.want)
		}
	}
}

func TestSubURL(t *testing.T) {
	long := "/" + strings.Repeat("a", 2048)
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"/a/%2f/b", false},
		{"/a/../b", false},
		{"//host/x", false},
		{"/a//b", false},
		{"/a/", false},
		{"http://host/x", false},
		{`/a\b`, false},
		{"/a#b", false},
		{"a/b", false},
		{"", false},
		{"/" + strings.Repeat("a", 2047), true},
		{long, false},
		{"/-/events", true},
		{"/acme/-/events?n=3&x=%2F..", true},
	} {
		if _, ok := SubURL(tc.raw); ok != tc.want {
			t.Errorf("SubURL(%q) ok = %v, want %v", tc.raw, ok, tc.want)
		}
	}
}

// A route without a contract, or a pattern under a second kind, is a
// programming error and panics. The same pattern and kind again is fine.
func TestGETPanics(t *testing.T) {
	g := echo.New().Group("/p")
	ok := func(c *echo.Context) error { return nil }
	if !panics(func() { GET(g, "/nocontract", wire.Kind("nope"), ok) }) {
		t.Error("unknown kind did not panic")
	}
	GET(g, "/kind", wire.Canvas, ok)
	if !panics(func() { GET(echo.New().Group("/p"), "/kind", wire.Flip, ok) }) {
		t.Error("same pattern under another kind did not panic")
	}
	GET(echo.New().Group("/p"), "/kind", wire.Canvas, ok)
}

func panics(f func()) (p bool) {
	defer func() { p = recover() != nil }()
	f()
	return false
}
