package web

import (
	"cmp"
	"net/url"
	"strings"

	"github.com/FyrmForge/hamr/pkg/email"
	hamrmw "github.com/FyrmForge/hamr/pkg/middleware"
	"github.com/FyrmForge/hamr/pkg/server"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/api/stream/wire"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/ui/components"
	"github.com/FyrmForge/stackr/internal/web/connpanel"
	"github.com/FyrmForge/stackr/internal/web/handler/about"
	"github.com/FyrmForge/stackr/internal/web/handler/account"
	"github.com/FyrmForge/stackr/internal/web/handler/admin"
	"github.com/FyrmForge/stackr/internal/web/handler/auth/cliauth"
	"github.com/FyrmForge/stackr/internal/web/handler/auth/invite"
	"github.com/FyrmForge/stackr/internal/web/handler/auth/login"
	"github.com/FyrmForge/stackr/internal/web/handler/canvas"
	"github.com/FyrmForge/stackr/internal/web/handler/cluster"
	"github.com/FyrmForge/stackr/internal/web/handler/devemail"
	"github.com/FyrmForge/stackr/internal/web/handler/devgallery"
	"github.com/FyrmForge/stackr/internal/web/handler/env"
	"github.com/FyrmForge/stackr/internal/web/handler/placement"
	"github.com/FyrmForge/stackr/internal/web/handler/releases"
	"github.com/FyrmForge/stackr/internal/web/handler/scope"
	"github.com/FyrmForge/stackr/internal/web/handler/setup"
	"github.com/FyrmForge/stackr/internal/web/handler/tile"
	"github.com/FyrmForge/stackr/internal/web/handler/waiting"
	"github.com/FyrmForge/stackr/internal/web/render"
)

// UpgradeHoldExempt are the paths a change may use during an upgrade's
// trial: signing in (the form and its field checks) and out, and the CLI
// login. Not /login/forgot or /login/reset, which change a password.
var UpgradeHoldExempt = []string{"=/login", "/login/validate", "/logout", "/cli/authorize"}

// Deps holds the dependencies for route registration.
type Deps struct {
	Orch          *service.Orchestrator
	Access        *middleware.Access // shared with the API router
	BaseURL       string
	StaticBaseURL string
	DevMode       bool
	// EmailSender is the outbound mail transport. In dev it points at the
	// hamr email inbox at /__hamr/mail (via pkg/emailmock); in production
	// swap in a real provider adapter that satisfies email.Sender.
	EmailSender email.Sender
	// GitHubWeb is the site the GitHub connector's setup form posts to; ""
	// means github.com (dev.env points it at a fake).
	GitHubWeb string
	// GitHubAvatars is the host release author pictures load from; "" means
	// avatars.githubusercontent.com (dev.env points it at the fake).
	GitHubAvatars string
	// LiveSSE is STACKR_LIVE=sse: streams stay on EventSource and the page
	// gets no live socket. The zero value keeps the socket on.
	LiveSSE bool
}

// CookieSecure reports whether cookies carry Secure: always, whoever
// terminates TLS, unless the public URL is explicitly plain http (dev on
// localhost). An empty or unparseable URL stays Secure.
func CookieSecure(baseURL string) bool {
	return !strings.HasPrefix(strings.ToLower(strings.TrimSpace(baseURL)), "http://")
}

// CSRFCookie is the CSRF cookie's name: __Host- (Secure, Path=/, no Domain,
// all true of it) wherever cookies are Secure, plain on http dev.
func CSRFCookie(baseURL string) string {
	if CookieSecure(baseURL) {
		return "__Host-csrf"
	}
	return "csrf"
}

// noReferrer keeps a page whose address holds a token from leaking it in the
// Referer of whatever the page links to.
func noReferrer(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		c.Response().Header().Set("Referrer-Policy", "no-referrer")
		return next(c)
	}
}

// RegisterRoutes registers all web route handlers on the server.
func RegisterRoutes(srv *server.Server, deps *Deps) {
	e := srv.Echo()
	// Refuses a socket's subscription unless its route is a stream of a kind
	// the socket carries. Plain requests pass.
	e.Use(stream.Allow)

	// Content Security Policy.
	// No inline scripts or handlers: an injected one does not run. Styles stay
	// inline (the terminal and htmx write style elements). hamr dev's reload
	// may inject a script, so dev keeps the old script-src.
	script := "'self'"
	if deps.DevMode {
		script += " 'unsafe-inline'"
	}
	// form-action names github.com: the GitHub connector's setup posts the app
	// manifest there from a browser form (connectors/setup.templ out), and
	// without it the browser drops the submit with no word to the user.
	// ponytail: one provider, so one host here; a second provider that takes a
	// form POST gets its host from the connector kind.
	ghWeb := deps.GitHubWeb
	if ghWeb == "" {
		ghWeb = "https://github.com"
	}
	avatars := AvatarOrigin(deps.GitHubAvatars, deps.DevMode)
	csp := "default-src 'self'; script-src " + script + "; style-src 'self' 'unsafe-inline'; img-src 'self' data: " + avatars + "; " +
		"base-uri 'self'; form-action 'self' " + ghWeb + "; object-src 'none'; frame-ancestors 'none'"

	// Site routes.
	site := e.Group("")
	site.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			r := c.Request()
			ctx := components.WithAvatarHost(r.Context(), avatars)
			if deps.LiveSSE {
				ctx = components.WithLiveSSE(ctx)
			}
			c.SetRequest(r.WithContext(ctx))
			return next(c)
		}
	})
	site.Use(middleware.Logging())
	site.Use(hamrmw.ErrorPages(components.ErrorPage))
	site.Use(middleware.OldNodeDetail)
	site.Use(hamrmw.SecureWithConfig(hamrmw.SecureConfig{
		ContentSecurityPolicy: csp,
	}))
	if CookieSecure(deps.BaseURL) {
		// Browsers ignore this over plain http; over https the panel is
		// https-only for a year.
		site.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
			return func(c *echo.Context) error {
				c.Response().Header().Set("Strict-Transport-Security", "max-age=31536000")
				return next(c)
			}
		})
	}
	site.Use(hamrmw.FlashWithConfig(hamrmw.FlashConfig{Secure: CookieSecure(deps.BaseURL)}))
	// The token rides in the hx-headers header only: a form lookup would
	// parse a multipart body (a dump upload) before the route's auth.
	site.Use(hamrmw.CSRFWithConfig(hamrmw.CSRFConfig{
		CookieName: CSRFCookie(deps.BaseURL), Secure: CookieSecure(deps.BaseURL),
		TokenLookup: "header:X-CSRF-Token",
	}))
	// The create-tile form can carry a dump; the handler reads it after auth.
	e.Pre(middleware.LiftBodyLimit("/-/new-tile"))

	site.Use(deps.Access.LoadSession())
	site.Use(render.Theme)
	// Changes wait out an upgrade's trial; signing in and out go through,
	// a password reset does not (a rollback would undo it).
	site.Use(middleware.UpgradeHold(deps.Orch.UpgradeHeld, UpgradeHoldExempt...))
	site.Use(render.Waiting(deps.Orch))
	site.Use(render.NodeDown(deps.Orch))
	site.Use(render.DrawerTab)
	site.Use(render.Posted)
	site.Use(setup.ServerPending(deps.Orch))
	site.Use(setup.Pending)
	auth := deps.Access.Browser()

	// The shared live sockets. Off with STACKR_LIVE=sse. Logs get one of
	// their own, so a flood holds nothing else back.
	if !deps.LiveSSE {
		secure := CookieSecure(deps.BaseURL)
		site.GET("/-/live/ui", liveSocket(e, secure, func(k wire.Kind) bool { return k != wire.Logs }))
		site.GET("/-/live/logs", liveSocket(e, secure, func(k wire.Kind) bool { return k == wire.Logs }))
	}

	// Dev-only sample email endpoint. Sends a test message through the
	// configured email.Sender so you can smoke-test the /__hamr/mail inbox.
	// Gated on DevMode; no-op in production regardless of route registration.
	if deps.EmailSender != nil {
		devmailHandler := devemail.NewHandler(deps.EmailSender, deps.DevMode)
		site.GET("/dev/send-test-email", devmailHandler.SendTest)
	}

	// Every shared component with sample views (dev only).
	if deps.DevMode {
		gallery := devgallery.NewHandler()
		site.GET("/dev/components", gallery.Page)
		site.POST("/dev/components/positions", gallery.Positions)
		site.GET("/dev/components/drawer", gallery.Drawer)
	}

	// Auth routes — one page-package per page (login owns logout as its inverse action).
	loginHandler := login.NewHandler(deps.Orch)
	site.GET("/login", loginHandler.Page, auth.RequireNotAuth())
	site.POST("/login", loginHandler.Submit, loginHandler.Limit(), auth.RequireNotAuth())
	site.POST("/login/validate/:field", loginHandler.FormRules.ValidationHandler("field"), auth.RequireNotAuth())
	site.GET("/login/forgot", loginHandler.ForgotPage, auth.RequireNotAuth())
	site.POST("/login/forgot", loginHandler.ForgotSubmit, loginHandler.ForgotLimit(), auth.RequireNotAuth())
	site.POST("/login/forgot/validate/:field", loginHandler.ForgotRules.ValidationHandler("field"), auth.RequireNotAuth())
	site.GET("/login/reset/:token", loginHandler.ResetPage, noReferrer, auth.RequireNotAuth())
	site.POST("/login/reset/:token", loginHandler.ResetSubmit, noReferrer, auth.RequireNotAuth())
	site.POST("/logout", loginHandler.Logout, auth.RequireAuth())

	// No /register: the installer makes the admin, invites bring the rest.

	// A page a visitor may not see sends them to log in and back.
	page, authed := deps.Access.LoginFirst(), deps.Access.Authed()

	setup.NewHandler(deps.Orch).Mount(site, deps.Access)
	setup.NewHandler(deps.Orch).MountServer(site, deps.Access)

	inv := invite.NewHandler(deps.Orch)
	site.GET("/invite/:token", inv.Page, noReferrer)
	site.POST("/invite/:token", inv.Accept, noReferrer, authed)
	site.POST("/invite/:token/register", inv.Register, noReferrer, auth.RequireNotAuth())

	cli := cliauth.NewHandler(deps.Orch)
	site.GET("/cli/authorize", cli.Page, page, authed)
	site.POST("/cli/authorize", cli.Approve, authed)

	wt := waiting.NewHandler(deps.Orch)
	site.GET("/-/waiting", wt.Page, page, authed)
	site.POST("/-/waiting/promote", wt.Promote, authed) // env.write is checked per pair in the service
	site.GET("/-/releases", releases.NewHandler(deps.Orch).Page, page, authed)

	acct := account.NewHandler(deps.Orch)
	site.GET("/account", acct.Page, page, authed)
	site.POST("/account/password", acct.Password, authed)
	site.POST("/account/appearance", acct.Appearance, authed)
	site.POST("/account/time-zone", acct.TimeZone, authed)
	site.POST("/account/keys/:key/revoke", acct.Revoke, authed)

	// A redirect setup of a connector comes back here.
	site.GET(service.ConnectorCallbackPath, connpanel.Callback(deps.Orch), page, authed)

	// The admin drawer, opened from the nav on any page.
	admin.NewHandler(deps.Orch, CookieSecure(deps.BaseURL)).Mount(site, deps.Access)

	// The Cluster map (/-/cluster): nodes, networks, tunnels, backups.
	cluster.NewHandler(deps.Orch).Mount(site, deps.Access)

	// The canvases, one per level. Require resolves each slug, 404s early
	// and leaves org, stack and env in the context; home is the caller's.
	// Each level's helper routes sit under "/-/", which no slug can be.
	cv := canvas.NewHandler(deps.Orch)
	levels := []struct {
		path        string
		read, write echo.MiddlewareFunc
	}{
		{"", deps.Access.Authed(), deps.Access.Authed()},
		{"/:org", deps.Access.Require("org.read"), deps.Access.Require("org.graph.write")},
		{"/:org/:stack", deps.Access.Require("org.read"), deps.Access.Require("stack.write")},
		{"/:org/:stack/:env", deps.Access.Require("org.read"), deps.Access.Require("env.write")},
	}
	for _, l := range levels {
		site.GET(cmp.Or(l.path, "/"), cv.Page, page, l.read)
		stream.GET(site, l.path+"/-/events", wire.Canvas, cv.Events, l.read)
		site.GET(l.path+"/-/banners", render.Banners, l.read)
		if l.path != "" {
			site.GET(l.path+"/-/job-live", render.JobLive(deps.Orch), deps.Access.Require("deployment.read"))
		}
		site.POST(l.path+"/-/positions", cv.Positions, l.write)
		site.POST(l.path+"/-/reset", cv.Reset, l.write)
		site.POST(l.path+"/-/notes", cv.Notes, l.write)
		site.POST(l.path+"/-/notes/delete", cv.DeleteNote, l.write)
	}

	cv.Mount(site, deps.Access)

	// ponytail: the tile page is a placeholder until the tile drawer takes it.
	scopeHandler := scope.NewHandler()
	site.GET("/:org/:stack/:env/:tile", scopeHandler.Page, page, deps.Access.Require("tile.read"))

	// The env canvas's drawers and dialogs (tasks 9 and 10), under /-/ too.
	env.NewHandler(deps.Orch).Mount(site, deps.Access)
	tile.NewHandler(deps.Orch).Mount(site, deps.Access)
	// Runs on, ingress and exits for org, stack, env and tile; the env move.
	placement.NewHandler(deps.Orch).Mount(site, deps.Access)
}

// RegisterStaticPages registers handlers for static generation and runtime
// serving. Each call to StaticPage registers both a generation entry and a
// GET route. These handlers must not depend on database or session state.
func RegisterStaticPages(srv *server.Server) {
	h := about.NewHandler()
	srv.StaticPage("/about", h.About)
}

// AvatarOrigin is the origin author pictures load from and the CSP img-src
// names: GitHub's, or the dev fake's when it is a bare https origin (http
// only in dev mode). Anything else, a path or a script scheme, is ignored.
func AvatarOrigin(set string, dev bool) string {
	set = strings.TrimRight(set, "/")
	u, err := url.Parse(set)
	if err != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.User != nil || strings.ContainsAny(set, " ;'") ||
		(u.Scheme != "https" && (!dev || u.Scheme != "http")) {
		return components.DefaultAvatarHost
	}
	return set
}
