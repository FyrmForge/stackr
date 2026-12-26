package tile

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
)

// Nothing is followed for a request the stream's check refuses: with no
// orchestrator here, a follow before the check panics.
func TestLogStreamChecksBeforeItFollows(t *testing.T) {
	c := echo.New().NewContext(httptest.NewRequest("GET", "/", nil), httptest.NewRecorder())
	middleware.SetScope(c, service.Scope{Tile: &service.Tile{ID: "t1"}})
	stream.SetRights(c, stream.Rights{Read: func(context.Context) (any, error) { return nil, stream.ErrRevoked }})
	var he *echo.HTTPError
	if err := (&handler{}).LogStream(c); !errors.As(err, &he) || he.Code != http.StatusForbidden {
		t.Fatalf("LogStream = %v, want 403", err)
	}
}
