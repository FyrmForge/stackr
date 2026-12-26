package api

import (
	"strings"

	"github.com/FyrmForge/hamr/pkg/server"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/handler/health"
	"github.com/FyrmForge/stackr/internal/api/handler/v1"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/selfmetrics"
	"github.com/FyrmForge/stackr/internal/service"
)

// Deps holds the dependencies for API route registration.
type Deps struct {
	Orch   *service.Orchestrator
	Access *middleware.Access // shared with the web router
	// CSRFCookie and CookieSecure match the web router's CSRF cookie, so a
	// browser session's API call checks the token the pages carry.
	CSRFCookie   string
	CookieSecure bool
}

// RegisterRoutes registers all API route handlers on the server.
func RegisterRoutes(srv *server.Server, deps *Deps) {
	api := srv.Echo().Group("/api")
	api.Use(middleware.Logging())

	healthHandler := health.NewHandler(deps.Orch)
	api.GET("/health", healthHandler.Health)

	h := &v1.H{Orch: deps.Orch, CookieSecure: deps.CookieSecure}
	// Changes wait out an upgrade's trial; the nodes' own calls and the CLI
	// login go through (middleware.UpgradeHold).
	hold := middleware.UpgradeHold(deps.Orch.UpgradeHeld,
		"/api/v1/join", "/api/v1/nodes/recover", "/api/v1/nodes/renew", "/api/v1/auth/exchange", "/api/v1/me/cli-codes")
	srv.Echo().POST("/hooks/connectors/:connector", h.Hook, middleware.Logging(), middleware.JSONErrors(), hold)
	// The one-line join (curl .../join/<token> | sh): outside the site, so
	// no login redirect ever lands an HTML page in sh.
	srv.Echo().GET("/join/:token", h.JoinScript, middleware.Logging())
	srv.Echo().GET("/join/:token/stackr-install", h.JoinInstaller, middleware.Logging())

	// stackr's own Prometheus metrics, for an admin key or session.
	srv.Echo().GET("/metrics", echo.WrapHandler(selfmetrics.Handler()), deps.Access.Load(), deps.Access.Require("admin.read"))

	// A dump upload is as big as the database it seeds.
	srv.Echo().Pre(middleware.LiftBodyLimit("/operated/from-dump"))
	g := api.Group("/v1", middleware.JSONErrors(), hold, deps.Access.Load(), middleware.APIRateLimit(), middleware.APICSRF(deps.CSRFCookie, deps.CookieSecure))
	for _, r := range Routes(h) {
		mw := []echo.MiddlewareFunc{gate(deps.Access, r, deps.Orch.Version)}
		if r.E.Idem {
			mw = append(mw, deps.Access.Idempotent())
		}
		g.Add(r.Method, r.Path, r.E.Handle, mw...)
	}
}

func gate(a *middleware.Access, r Route, version func() string) echo.MiddlewareFunc {
	var auth echo.MiddlewareFunc
	switch r.Verb {
	case Public:
		return func(next echo.HandlerFunc) echo.HandlerFunc { return next }
	case Self:
		auth = a.Authed()
	case "":
		panic("api: route " + r.Method + " " + r.Path + " names no verb")
	default:
		auth = a.Require(r.Verb)
	}
	// Stackr-Version rides only past the gate, so a caller the gate turns away
	// learns nothing; the CLI warns when its own build differs.
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return auth(func(c *echo.Context) error {
			c.Response().Header().Set("Stackr-Version", version())
			return next(c)
		})
	}
}

// Gzip is the server's compression, off for the streams: a compressor may
// hold back bytes a follow must see now.
var Gzip = server.GzipConfig{
	Enabled: true,
	Skipper: func(c *echo.Context) bool {
		p := c.Request().URL.Path
		return strings.HasPrefix(p, "/-/live/") || strings.HasSuffix(p, "/events") || strings.HasSuffix(p, "/logs/stream") || strings.HasSuffix(p, "/exec") ||
			strings.HasSuffix(p, "/terminal") || strings.HasSuffix(p, "/forward")
	},
}
