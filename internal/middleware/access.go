package middleware

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/FyrmForge/hamr/pkg/auth"
	"github.com/FyrmForge/hamr/pkg/ctx"
	"github.com/FyrmForge/hamr/pkg/logging"
	hamrmw "github.com/FyrmForge/hamr/pkg/middleware"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
)

// Access is the one auth middleware both routers mount. Load finds the
// principal (API key first, then the browser session); Require resolves
// /:org/:stack/:env/:tile, asks authz.Can, and leaves the rows in the
// context so handlers never re-fetch.
type Access struct {
	orch    *service.Orchestrator
	browser *hamrmw.BrowserAuth
}

var scopeKey = ctx.NewKey[service.Scope]("scope")

func NewAccess(orch *service.Orchestrator) *Access {
	return &Access{
		orch: orch,
		browser: hamrmw.NewBrowserAuth(
			orch.Sessions(),
			hamrmw.WithSubjectLoader(func(c context.Context, id string) (any, error) {
				p, err := orch.SessionPrincipal(c, id)
				if errors.Is(err, errs.ErrNotFound) {
					return nil, nil // user gone: hamr treats the session as stale
				}
				if err != nil {
					return nil, err
				}
				return p, nil
			}),
			hamrmw.WithLoginRedirect("/login"),
			hamrmw.WithHomeRedirect("/"),
		),
	}
}

// Browser is hamr's session auth, for RequireAuth/RequireNotAuth on pages.
func (a *Access) Browser() *hamrmw.BrowserAuth { return a.browser }

// Load puts the principal in the context. A bearer token that matches no
// key is a 401; no credentials at all is an anonymous request.
func (a *Access) Load() echo.MiddlewareFunc { return a.load(true) }

// LoadSession is Load for the web: the browser session only. A bearer
// header there is a 401, so no key reaches a page route (its guards live on
// the API and in the service, not on every form).
func (a *Access) LoadSession() echo.MiddlewareFunc { return a.load(false) }

func (a *Access) load(keys bool) echo.MiddlewareFunc {
	session := a.browser.Load()
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		viaSession := session(next)
		return func(c *echo.Context) error {
			token, ok := strings.CutPrefix(c.Request().Header.Get(echo.HeaderAuthorization), "Bearer ")
			if !ok {
				return viaSession(c)
			}
			if !keys {
				return echo.NewHTTPError(http.StatusUnauthorized, "API keys do not open web pages")
			}
			p, err := a.orch.KeyPrincipal(c.Request().Context(), strings.TrimSpace(token))
			if errors.Is(err, errs.ErrNotFound) {
				return echo.NewHTTPError(http.StatusUnauthorized, "invalid API key")
			}
			if err != nil {
				return err
			}
			ctx.Set(c, ctx.SubjectKey, any(p))
			ctx.Set(c, ctx.SubjectIDKey, p.User.ID)
			return next(c)
		}
	}
}

// Require gates a route on one verb. Mount after Load.
func (a *Access) Require(v authz.Verb) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			p := Principal(c)
			if p == nil {
				return echo.NewHTTPError(http.StatusUnauthorized, "")
			}
			s, err := a.orch.Resolve(
				c.Request().Context(),
				c.Param("org"),
				c.Param("stack"),
				c.Param("env"),
				c.Param("tile"),
			)
			if err != nil {
				return HTTPError(err)
			}
			var r authz.Resource
			if s.Org != nil {
				r.OrgID = s.Org.ID
			}
			if s.Stack != nil {
				r.StackID = s.Stack.ID
			}
			// An org-level route naming a child (job, volume) takes the
			// child's stack, so a stack key can follow its own rows.
			stack, cerr := a.children(c, s)
			if r.StackID == "" {
				r.StackID = stack
			}
			if cerr != nil {
				return cerr // before authz, so a missing id and a foreign one both answer 404
			}
			if err := authz.Can(p.Access, v, r); err != nil {
				return HTTPError(err)
			}
			acting(c, p)
			a.follow(c, p, func(u *service.Principal) error { return authz.Can(u.Access, v, r) })
			if s.Org != nil && s.Org.SetupDoneAt == nil && !setupOpen(c) {
				return SetupPending{
					Slug:  s.Org.Slug,
					Name:  s.Org.Name,
					Owner: authz.Can(p.Access, "org.setup.step", r) == nil,
				}
			}
			ctx.Set(c, scopeKey, s)
			return next(c)
		}
	}
}

// SetupPending is Require's answer inside an org whose setup wizard is
// still open (v0 RequireOrgSetup): the web sends an owner to the wizard's
// summary and anyone else to a holding page; HTTPError makes it a 409.
type SetupPending struct {
	Slug, Name string
	Owner      bool // may finish it: org.setup.step
}

func (SetupPending) Error() string { return "organization setup is not finished" }

// setupOpen is what an unfinished org still answers, matched on the route
// pattern so no slug can look like one: the wizard, and the API.
// ponytail: the API is not gated (v0 answered it 409), because its org
// create walks a draft through rename and finish on routes this gates.
func setupOpen(c *echo.Context) bool {
	p := c.Path()
	return strings.HasPrefix(p, "/:org/-/setup") || strings.HasPrefix(p, "/api/")
}

// acting puts the principal's user in the request context, so the jobs the
// request queues record who asked.
func acting(c *echo.Context, p *service.Principal) {
	r := c.Request()
	meta := service.RequestMeta{IP: c.RealIP(), UserAgent: r.UserAgent()}
	c.SetRequest(r.WithContext(service.WithMeta(service.WithActor(r.Context(), p.User.ID, p.KeyID), meta)))
}

// Authed gates the routes about the caller alone: /me, the org list.
func (a *Access) Authed() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			p := Principal(c)
			if p == nil {
				return echo.NewHTTPError(http.StatusUnauthorized, "")
			}
			if err := authz.Self(p.Access); err != nil {
				return HTTPError(err)
			}
			acting(c, p)
			a.follow(c, p, func(u *service.Principal) error { return authz.Self(u.Access) })
			return next(c)
		}
	}
}

// follow stores what an open stream needs to run this gate again: the
// credential and may, on values taken now.
func (a *Access) follow(c *echo.Context, p *service.Principal, may func(*service.Principal) error) {
	var token string
	if p.KeyID != "" {
		token, _ = strings.CutPrefix(c.Request().Header.Get(echo.HeaderAuthorization), "Bearer ")
		token = strings.TrimSpace(token)
	} else if ck, err := c.Cookie(a.orch.Sessions().CookieName()); err == nil {
		token = ck.Value
	}
	key, read := a.orch.AccessRead(p, token)
	userID, orch := p.User.ID, a.orch
	stream.SetRights(c, stream.Rights{
		Key:     key,
		Changes: func() (func() <-chan struct{}, func()) { return orch.AccessChanges(userID) },
		Read: func(ctx context.Context) (any, error) {
			u, err := read(ctx)
			return u, revoked(err)
		},
		May: []func(context.Context, any) error{func(_ context.Context, who any) error {
			return revoked(may(who.(*service.Principal)))
		}},
	})
}

// revoked marks a refusal for the stream; any other error is a failed check.
func revoked(err error) error {
	if errors.Is(err, errs.ErrNotFound) || errors.Is(err, errs.ErrRefused) {
		return fmt.Errorf("%w: %w", stream.ErrRevoked, err)
	}
	return err
}

// LoginFirst sends an anonymous page load to the login page, which comes
// back here after (DECIDE 96). htmx, stream and API requests keep their 401:
// only a full GET is a page. Mount before Require/Authed.
func (a *Access) LoginFirst() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			r := c.Request()
			if Principal(c) != nil || r.Method != http.MethodGet || r.Header.Get("HX-Request") != "" {
				return next(c)
			}
			to := "/login"
			if u := r.URL.RequestURI(); u != "/" {
				to += "?next=" + url.QueryEscape(u)
			}
			return c.Redirect(http.StatusSeeOther, to)
		}
	}
}

// SafeNext is a login's way back: a path on this site, never another host
// ("//x", a backslash or a control character a browser would fold into
// one) or a scheme; "" when it is not one.
func SafeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") ||
		strings.ContainsFunc(next, func(r rune) bool { return r == '\\' || r < 0x20 || r == 0x7f }) {
		return ""
	}
	return next
}

// childKinds are the path params naming a row the verb takes on trust; each
// must sit in the route's org. The value is the kind OrgOf knows.
var childKinds = map[string]string{
	"job":       "job",
	"release":   "release",
	"domain":    "domain",
	"volume":    "volume",
	"schedule":  "schedule",
	"provision": "provision",
	"resource":  "domain-resource",
	"plan":      "org-plan",
}

// byVerb are path params the verb itself scopes (it takes the org or the
// user alongside the id), or that name no row.
var byVerb = map[string]bool{
	"org":        true,
	"stack":      true,
	"env":        true,
	"tile":       true,
	"user":       true,
	"credential": true,
	"connector":  true,
	"dest":       true,
	"key":        true,
	"collection": true,
	"name":       true,
	"token":      true,
	"setting":    true,
	"step":       true, // a setup wizard step's name
	"run":        true, // the verb takes the tile too and refuses another tile's run
	"route":      true, // an admin route's id; org-less, the verb is admin-level
	"node":       true, // a pending node's id; org-less, the verb is admin-level
	"placement":  true, // a placement's name; org-less, the verb is admin-level
	"list":       true, // a connector list's id; org-less, the verb is admin-level
	"disk":       true, // a node disk's id; org-less, the verb is admin-level
	"share":      true, // the verb takes the org and refuses another org's share
	"invite":     true, // the verb takes the org and refuses another org's invite
	"from":       true, // an env slug the service resolves inside the env's own stack
	"tier":       true, // a tier slug the service resolves inside the route's org
	"zone":       true, // a DNS connector's domain; the verb takes the connector and its level
	"kind":       true, // a registered connector kind's name; nothing org-owned
	"section":    true, // a Server settings section's name; nothing org-owned
	"form":       true, // a Server settings form's name; nothing org-owned
	"record":     true, // a custom DNS record's id inside the domain or zone the route names
	"install":    true, // an installed connector's id; the verb takes the route's level and refuses an install of another
	"standby":    true, // a standby member id; the service checks it belongs to the route's instance tile
	"change":     true, // an address change id; org-less, the verb is admin-level
	"field":      true, // a form field's name, for the blur check; nothing org-owned
}

// KnownParam reports whether a route param is org-checked or verb-scoped;
// the route test holds every /api/v1 path to it.
func KnownParam(name string) bool {
	_, child := childKinds[name]
	return child || byVerb[name]
}

// children refuses a child id from another org, or from another stack, env
// or tile than the route names, with the same 404 as a missing one. An
// unlisted param fails closed. It returns the stack the children sit in, for
// an org-level route that names none.
func (a *Access) children(c *echo.Context, s service.Scope) (string, error) {
	var stack string
	for _, pv := range c.PathValues() {
		name := pv.Name
		kind, child := childKinds[name]
		if !child {
			if byVerb[name] {
				continue
			}
			return "", echo.NewHTTPError(http.StatusInternalServerError, "route param "+name+" has no org check")
		}
		if s.Org == nil {
			continue // an org-less route: its verb is admin-level
		}
		ch, err := a.orch.ChildOf(c.Request().Context(), kind, c.Param(name))
		if err != nil && !errors.Is(err, errs.ErrNotFound) {
			return "", err
		}
		if err != nil || ch.Org != s.Org.ID ||
			differs(ch.Stack, s.Stack, func(x *service.Stack) string { return x.ID }) ||
			differs(ch.Env, s.Env, func(x *service.Environment) string { return x.ID }) ||
			differs(ch.Tile, s.Tile, func(x *service.Tile) string { return x.ID }) ||
			(stack != "" && ch.Stack != "" && ch.Stack != stack) {
			return "", echo.NewHTTPError(http.StatusNotFound, "")
		}
		if ch.Stack != "" {
			stack = ch.Stack
		}
	}
	return stack, nil
}

// differs: the row sits at a level the route also names, and not the same one.
func differs[T any](row string, route *T, id func(*T) string) bool {
	return row != "" && route != nil && row != id(route)
}

// Principal is the loaded principal, nil for an anonymous request.
func Principal(c *echo.Context) *service.Principal {
	p, _ := hamrmw.GetSubject(c).(*service.Principal)
	return p
}

// SessionID is the browser session behind the request, "" for a key.
func SessionID(c *echo.Context) string {
	s, _ := ctx.GetAs[*auth.Session](c, ctx.SessionKey)
	if s == nil {
		return ""
	}
	return s.ID
}

// ScopeOf is what Require resolved.
func ScopeOf(c *echo.Context) service.Scope {
	s, _ := ctx.Get(c, scopeKey)
	return s
}

// SetScope replaces the scope Require resolved: a stack page that opens
// into its only env serves as that env.
func SetScope(c *echo.Context, s service.Scope) { ctx.Set(c, scopeKey, s) }

// NodeOfflineMsg is what a non-admin hears when an env's node is down.
const NodeOfflineMsg = "This env's node is offline."

// HTTPError maps the service vocabulary to a status, once, at the edge.
func HTTPError(err error) error {
	var down *service.NodeDownError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errs.ErrNotFound):
		return echo.NewHTTPError(http.StatusNotFound, "")
	case errors.Is(err, errs.ErrRefused):
		return echo.NewHTTPError(http.StatusForbidden, err.Error())
	case errors.As(err, &down):
		// the node's name is for admins; apiError puts it back for them
		return echo.NewHTTPError(http.StatusServiceUnavailable, NodeOfflineMsg).Wrap(down)
	case errors.Is(err, errs.ErrBusy):
		return echo.NewHTTPError(http.StatusServiceUnavailable, "")
	case errors.As(err, new(errs.NeedsApproval)):
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	case service.DockerUnreachable(err):
		return echo.NewHTTPError(http.StatusServiceUnavailable,
			"Docker is not reachable on this server. Try again once it is back.")
	case errors.As(err, new(*service.ConfirmNeeded)), errors.As(err, new(*service.MoveNeeded)):
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	case errors.As(err, new(*service.RecordTaken)):
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	case errors.As(err, new(SetupPending)):
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	case errors.Is(err, service.ErrBadSignature):
		return echo.NewHTTPError(http.StatusUnauthorized, "bad signature")
	case errors.Is(err, service.ErrBadPayload):
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	if v, ok := errs.IsInvalid(err); ok {
		return echo.NewHTTPError(http.StatusBadRequest, v.Error())
	}
	var be *echo.BindingError
	if errors.As(err, &be) {
		return echo.NewHTTPError(http.StatusBadRequest, be.Field+": "+fmt.Sprint(be.Message))
	}
	if v, ok := errs.IsTooLarge(err); ok {
		return echo.NewHTTPError(http.StatusRequestEntityTooLarge, v.Msg)
	}
	if v, ok := errs.IsConflict(err); ok {
		var old *service.NodeOldError
		if errors.As(err, &old) { // OldNodeDetail and JSONErrors give admins its name
			return echo.NewHTTPError(http.StatusConflict, v.Msg).Wrap(old)
		}
		return echo.NewHTTPError(http.StatusConflict, v.Msg)
	}
	if v, ok := errs.IsUnset(err); ok {
		return echo.NewHTTPError(http.StatusConflict, v.Error())
	}
	// echo v5's router errors (echo.ErrNotFound, ErrMethodNotAllowed) are not
	// *echo.HTTPError, only status coders.
	if code := echo.StatusCode(err); code != 0 {
		var he *echo.HTTPError
		if !errors.As(err, &he) {
			return echo.NewHTTPError(code, "").Wrap(err)
		}
	}
	return err
}

// APIError is every API error body. Code is the stable machine name of the
// failure (not_found, refused, invalid, conflict, ...); Field is the first
// invalid input and Fields all of them, for a save refused on several.
type APIError struct {
	Error  string       `json:"error"`
	Status int          `json:"status"`
	Code   string       `json:"code"`
	Field  string       `json:"field,omitempty"`
	Fields []FieldError `json:"fields,omitempty"`
}

// FieldError is one rejected input of an invalid request.
type FieldError struct {
	Field string `json:"field"`
	Error string `json:"error"`
}

// retryAfter is the seconds a 503 asks a client to wait.
const retryAfter = "5"

// codeOf names a failure for APIError.Code: the typed error first, the
// status for what is left.
func codeOf(err error, status int) string {
	switch {
	case errors.As(err, new(SetupPending)):
		return "setup_pending"
	case errors.Is(err, errs.ErrRefused):
		return "refused"
	case errors.As(err, new(errs.NeedsApproval)):
		return "needs_approval"
	case errors.As(err, new(errs.Unset)):
		return "unset"
	case errors.As(err, new(errs.Conflict)), errors.As(err, new(*service.RecordTaken)):
		return "conflict"
	case len(errs.Invalids(err)) > 0:
		return "invalid"
	case errors.Is(err, errs.ErrBusy):
		return "busy"
	}
	switch status {
	case http.StatusNotFound:
		return "not_found"
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusBadRequest:
		return "bad_request"
	case http.StatusRequestEntityTooLarge:
		return "too_large"
	case http.StatusTooManyRequests:
		return "rate_limited"
	case http.StatusServiceUnavailable:
		return "unavailable"
	case http.StatusConflict:
		return "conflict"
	case http.StatusForbidden:
		return "refused"
	}
	return "internal"
}

// JSONErrors renders every error under /api as an APIError, through
// HTTPError, so the CLI prints the service's typed message.
func JSONErrors() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			err := next(c)
			if err == nil || hamrmw.ResponseCommitted(c) {
				return err
			}
			body := APIError{Status: http.StatusInternalServerError, Error: "internal error"}
			if all := errs.Invalids(err); len(all) > 0 {
				body.Field = all[0].Field
				if len(all) > 1 {
					for _, v := range all {
						body.Fields = append(body.Fields, FieldError{v.Field, v.Msg})
					}
				}
			}
			var he *echo.HTTPError
			if errors.As(HTTPError(err), &he) {
				body.Status = he.Code
				body.Error = http.StatusText(he.Code)
				if m := he.Message; m != "" {
					body.Error = m
				}
				// the node's name is for admins; HTTPError may have dropped the
				// wrap, so the error itself is read as well
				var named interface{ Detail() string }
				if p := Principal(c); p != nil && (errors.As(he, &named) || errors.As(err, &named)) &&
					authz.Can(p.Access, "node.manage", authz.Resource{}) == nil {
					body.Error = named.Detail()
				}
			} else {
				logging.FromContext(c.Request().Context()).Error("api", "error", err.Error())
			}
			body.Code = codeOf(err, body.Status)
			if body.Status == http.StatusServiceUnavailable {
				c.Response().Header().Set(echo.HeaderRetryAfter, retryAfter)
			}
			return c.JSON(body.Status, body)
		}
	}
}

// APICSRF is the web's CSRF check for API calls a browser session makes.
// Mount after Load: a bearer key is not ambient and an anonymous call
// carries nothing to ride on, so both skip it. Header only, as on the web: a
// form lookup would parse a multipart body (a dump) before the route's auth.
func APICSRF(cookie string, secure bool) echo.MiddlewareFunc {
	csrf := hamrmw.CSRFWithConfig(hamrmw.CSRFConfig{CookieName: cookie, Secure: secure, TokenLookup: "header:X-CSRF-Token"})
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		checked := csrf(next)
		return func(c *echo.Context) error {
			if Principal(c) == nil || strings.HasPrefix(c.Request().Header.Get(echo.HeaderAuthorization), "Bearer ") {
				return next(c)
			}
			return checked(c)
		}
	}
}

// OldNodeDetail gives a server admin the full sentence of a too-old worker
// (its name and versions) on web pages, as JSONErrors does in the API. The
// error page reads the message of the HTTPError, which is nameless for
// everyone else.
func OldNodeDetail(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		err := next(c)
		var old *service.NodeOldError
		if err == nil || !errors.As(err, &old) {
			return err
		}
		if p := Principal(c); p != nil && authz.Can(p.Access, "node.manage", authz.Resource{}) == nil {
			return echo.NewHTTPError(http.StatusConflict, old.Detail())
		}
		return err
	}
}
