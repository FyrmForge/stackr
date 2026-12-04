package middleware_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// A client that hangs up while a long operation runs still has its key
// settled: the retry gets the answer, not "still running".
func TestIdempotencyKeySurvivesAGoneRequest(t *testing.T) {
	env := servicetest.New(t)
	access := middleware.NewAccess(env.Orch)
	key := env.APIKey(t, env.User(t, "admin@x", true), "")
	var cancel context.CancelFunc
	e := echo.New()
	e.POST("/x", func(c *echo.Context) error {
		if cancel != nil {
			cancel() // the client is gone before the work ends
		}
		return c.JSON(http.StatusAccepted, map[string]string{"ok": "yes"})
	}, access.Load(), access.Idempotent())
	send := func(gone bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/x", nil)
		ctx := req.Context()
		cancel = nil
		if gone {
			ctx, cancel = context.WithCancel(ctx)
		}
		req = req.WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Idempotency-Key", "k1")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	send(true)
	if rec := send(false); rec.Code != http.StatusAccepted || rec.Header().Get("Idempotent-Replay") != "true" {
		t.Fatalf("retry = %d %s", rec.Code, rec.Body.String())
	}
}
