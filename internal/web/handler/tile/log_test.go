package tile

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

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

// A container line carries docker's stream mark and timestamp; both come
// off, the time kept apart. A line without them stays whole.
func TestLogLine(t *testing.T) {
	for in, want := range map[string][2]string{
		"O 2026-09-25T00:11:08.057377964Z done":  {"00:11:08", "done"},
		"E 2026-09-25T00:11:08.057377964Z ERROR": {"00:11:08", "ERROR"},
		"2026-09-25T00:11:08Z plain":             {"00:11:08", "plain"},
		"O not a time":                           {"", "O not a time"},
	} {
		l := logLine(in)
		at := ""
		if !l.Time.IsZero() {
			at = l.Time.In(time.UTC).Format(time.TimeOnly)
		}
		if at != want[0] || l.Text != want[1] {
			t.Errorf("logLine(%q) = %q %q, want %q", in, at, l.Text, want)
		}
	}
}
