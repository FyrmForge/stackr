package middleware

import (
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/FyrmForge/hamr/pkg/ctx"
	"github.com/FyrmForge/hamr/pkg/logging"
	hamrmw "github.com/FyrmForge/hamr/pkg/middleware"
	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
)

// HeaderRequestID is the HTTP header used to propagate request IDs.
const HeaderRequestID = "X-Request-ID"

// validRequestID: 1 to 64 of letters, digits, dash, underscore, dot.
func validRequestID(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}

// Logging generates or propagates a request ID, attaches a structured logger
// to the request context, and logs request completion.
func Logging() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			reqID := c.Request().Header.Get(HeaderRequestID)
			if !validRequestID(reqID) { // echoed into logs and the response: bound it
				reqID = uuid.New().String()
			}

			ctx.Set(c, ctx.RequestIDKey, reqID)
			c.Response().Header().Set(HeaderRequestID, reqID)

			logger := logging.FromContext(c.Request().Context()).With(
				slog.String("request_id", reqID),
				slog.String("client_ip", c.RealIP()),
				slog.String("user_agent", c.Request().UserAgent()),
			)
			reqCtx := logging.WithLogger(c.Request().Context(), logger)
			c.SetRequest(c.Request().WithContext(reqCtx))

			start := time.Now()
			err := next(c)

			if !strings.HasPrefix(c.Request().URL.Path, "/static") {
				status := hamrmw.ResponseStatus(c, err)
				duration := time.Since(start)
				method := c.Request().Method
				path := c.Request().URL.Path
				if strings.Contains(c.Path(), ":token") { // a join or invite token is a credential: log the route
					path = c.Path()
				}

				attrs := []any{
					slog.String("method", method),
					slog.String("path", path),
					slog.Int("status", status),
					slog.Float64("duration_ms", float64(duration.Milliseconds())),
				}

				msg := "[HTTP:" + method + ":" + slog.IntValue(status).String() + "]"
				if status >= http.StatusInternalServerError {
					logger.Error(msg, attrs...)
				} else {
					logger.Info(msg, attrs...)
				}
			}

			return err
		}
	}
}
