package canvas

import (
	"errors"
	"net/http"
	neturl "net/url"
	"slices"
	"strings"

	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	comp "github.com/FyrmForge/stackr/internal/ui/components"
	connui "github.com/FyrmForge/stackr/internal/ui/drawer/connector"
	envui "github.com/FyrmForge/stackr/internal/ui/drawer/env"
	orgui "github.com/FyrmForge/stackr/internal/ui/drawer/org"
	stackui "github.com/FyrmForge/stackr/internal/ui/drawer/stack"
	ui "github.com/FyrmForge/stackr/internal/ui/graph"
	placementui "github.com/FyrmForge/stackr/internal/ui/placement"
	"github.com/FyrmForge/stackr/internal/web/render"
)

// A card's drawer lives at the card's own path, so the access middleware
// resolves and checks its scope: /:org/-/drawer (org card), /:org/:stack/-/drawer,
// /:org/:stack/:env/-/drawer, /:org/-/connectors/:connector, and <level>/-/vars
// (the vars card). Tabs are ?tab=; each tab's own verb is checked in body.
type card struct {
	kind string // org | stack | env | connector | vars
	s    service.Scope
	conn service.Connector
}

func urlOf(s service.Scope) string {
	u := "/" + s.Org.Slug
	if s.Stack != nil {
		u += "/" + s.Stack.Slug
	}
	if s.Env != nil {
		u += "/" + s.Env.Slug
	}
	return u
}

func (cd card) frame(tab string) comp.DrawerView {
	s := cd.s
	f := comp.DrawerView{Kind: cd.kind, Base: urlOf(s) + "/-/drawer"}
	switch cd.kind {
	case "org":
		f.Node, f.Title, f.Tabs = "org:"+s.Org.ID, s.Org.Name, orgui.Tabs
	case "stack":
		f.Node, f.Title, f.Tabs = "stack:"+s.Stack.ID, s.Stack.Name, stackui.Tabs
	case "env":
		f.Node, f.Title, f.Tabs = "env:"+s.Env.ID, s.Env.Name, envui.Tabs
		f.Kind, f.HideTitle = "", true // the breadcrumb names the env
	case "connector":
		f.Node, f.Title, f.Tabs = "connector:"+cd.conn.ID, cd.conn.Name, connui.Tabs
		f.Icon, f.Kind = "connector", "connector"
		f.Base = urlOf(s) + "/-/connectors/" + cd.conn.ID
	case "vars":
		f.Node = "vars"
		f.Title = "Environment variables"
		f.Icon = "vars"
		f.Tabs = []string{"editor"}
		f.Base = urlOf(s) + "/-/vars"
	}
	// org, stack and env hold the wide variables grid: every tab as wide
	f.Wide = cd.kind == "org" || cd.kind == "stack" || cd.kind == "env"
	if cd.kind == "env" && tab == "moving" { // present only while a move exists (envTab)
		f.Tabs = append(slices.Clone(f.Tabs), tab)
	}
	f.Tab = tab
	if !slices.Contains(f.Tabs, tab) {
		f.Tab = f.Tabs[0]
	}
	return f
}

// cardOf is the drawer a route names, from what the middleware resolved.
func (h *handler) cardOf(c *echo.Context, kind string) (card, error) {
	cd := card{kind: kind, s: middleware.ScopeOf(c)}
	if kind == "connector" {
		return h.connectorByID(c, cd, c.Param("connector"))
	}
	return cd, nil
}

// can asks the one gate about another verb on the card's org.
func can(c *echo.Context, s service.Scope, v authz.Verb) bool {
	p := middleware.Principal(c)
	return p != nil && authz.Can(p.Access, v, authz.Resource{OrgID: s.Org.ID}) == nil
}

// canStack is can on the card's stack: a stack-scoped grant counts, as in the
// service's own check.
func canStack(c *echo.Context, s service.Scope, v authz.Verb) bool {
	p := middleware.Principal(c)
	return p != nil && authz.Can(p.Access, v, authz.Resource{OrgID: s.Org.ID, StackID: s.Stack.ID}) == nil
}

// refused is the message of an error the viewer can act on (a 4xx other
// than not found), shown over the drawer; ok false = a real failure.
func refused(err error) (string, bool) { return render.Refused(err) }

// reload reads the scope's rows again after an action changed them.
func (h *handler) reload(c *echo.Context, s service.Scope) (service.Scope, error) {
	var st, en string
	if s.Stack != nil {
		st = s.Stack.Slug
	}
	if s.Env != nil {
		en = s.Env.Slug
	}
	return h.orch.Resolve(c.Request().Context(), s.Org.Slug, st, en, "")
}

// drawerRoute is GET for one kind: the tab ?tab= names.
func (h *handler) drawerRoute(kind string) echo.HandlerFunc {
	return func(c *echo.Context) error {
		cd, err := h.cardOf(c, kind)
		if err != nil {
			return middleware.HTTPError(err)
		}
		if kind == "vars" && c.QueryParam("bare") != "" { // a section's lazy body: the editor alone
			body, err := h.vars(c, cd.s, "", "")
			if err != nil {
				return middleware.HTTPError(err)
			}
			c.Response().Header().Set("Cache-Control", "no-store")
			return respond.HTML(c, http.StatusOK, body)
		}
		f := cd.frame(c.QueryParam("tab"))
		if ok, err := render.ToShell(c, f.Node); ok {
			return err
		}
		return h.show(c, http.StatusOK, cd, f)
	}
}

func (h *handler) show(c *echo.Context, status int, cd card, f comp.DrawerView) error {
	d, err := h.render(c, cd, f)
	if err != nil {
		return middleware.HTTPError(err)
	}
	return respond.HTML(c, status, d)
}

// render is the drawer with its tab: the route and a fresh load both come
// here, so a tab's verb is checked in one place.
func (h *handler) render(c *echo.Context, cd card, f comp.DrawerView) (templ.Component, error) {
	var body templ.Component
	var err error
	switch cd.kind {
	case "org":
		body, err = h.orgTab(c, cd, &f)
	case "stack":
		body, err = h.stackTab(c, cd, &f)
	case "env":
		body, err = h.envTab(c, cd, &f)
	case "connector":
		body, err = h.connectorTab(c, cd, &f)
	case "vars":
		body, err = h.vars(c, cd.s, "", "")
	}
	if err != nil {
		return nil, err
	}
	fixTabURL(c, f.Tab)
	return comp.Drawer(f, body), nil
}

// fixTabURL: a drawer opened on a tab the viewer may not see shows its
// first tab; the page URL then names that tab, not the one asked for.
// A fresh page load is redirected to that URL instead (shownTabKey).
func fixTabURL(c *echo.Context, shown string) {
	r := c.Request()
	asked := c.QueryParam("tab")
	if r.Method != http.MethodGet || asked == "" || asked == shown {
		return
	}
	if r.Header.Get("HX-Request") == "" {
		c.Set(shownTabKey, shown)
		return
	}
	u, err := neturl.Parse(r.Header.Get("HX-Current-URL"))
	if err != nil || u.Query().Get("tab") != asked {
		return
	}
	q := u.Query()
	q.Set("tab", shown)
	q.Del("open")
	u.RawQuery = q.Encode()
	c.Response().Header().Set("HX-Replace-Url", u.RequestURI())
}

// shownTabKey is the tab a fresh load's drawer shows in place of the one
// its URL asked for.
const shownTabKey = "drawer_shown_tab"

// after answers an action with the tab it belongs to: a refusal shows over
// it (422), a done action says what it did.
func (h *handler) after(c *echo.Context, cd card, tab, note string, err error) error {
	f := cd.frame(tab)
	if err != nil {
		msg, ok := render.Refuse(c, openRow(c), err) // a settings row's form takes its own refusal
		if !ok {
			return middleware.HTTPError(err)
		}
		f.Error = msg
		return h.show(c, http.StatusUnprocessableEntity, cd, f)
	}
	// the action may have changed the rows the middleware loaded
	if cd.s, err = h.reload(c, cd.s); err != nil {
		return middleware.HTTPError(err)
	}
	f.Note = note
	return h.show(c, http.StatusOK, cd, f)
}

// drawer is the drawer a fresh load of ?drawer=<node id>&tab= opens: the
// page's own level (its top bar Settings), or a node from the canvas the
// viewer was allowed to draw, its scope resolved from its slug. Nil (the
// page alone) for a card with no drawer here or one the viewer may not open.
func (h *handler) drawer(c *echo.Context, v ui.View, id, tab string) (templ.Component, error) {
	cd, ok := own(middleware.ScopeOf(c), id)
	if ok && can(c, cd.s, "org.read") {
		return h.render(c, cd, cd.frame(tab))
	}
	if s := middleware.ScopeOf(c); (id == "vars" || strings.HasPrefix(id, "vars:")) && s.Org != nil && can(c, s, "org.read") {
		// a scope with no variables draws no Variables card, but its grid opens
		return h.render(c, card{kind: "vars", s: s}, card{kind: "vars", s: s}.frame(tab))
	}
	var n *ui.Node
	for i := range v.Nodes {
		if v.Nodes[i].ID == id {
			n = &v.Nodes[i]
		}
		for _, s := range v.Nodes[i].Subs {
			if s.ID == id && s.Drawer != "" {
				return envDrawerLoad(s.Drawer, tab, c.QueryParam("open")), nil
			}
		}
	}
	if n == nil {
		return nil, nil
	}
	cd = card{kind: n.Kind, s: middleware.ScopeOf(c)}
	ctx, s := c.Request().Context(), cd.s
	var err error
	switch n.Kind {
	case "org":
		cd.s, err = h.orch.Resolve(ctx, n.Slug, "", "", "")
	case "stack":
		cd.s, err = h.orch.Resolve(ctx, s.Org.Slug, n.Slug, "", "")
	case "env":
		cd.s, err = h.orch.Resolve(ctx, s.Org.Slug, s.Stack.Slug, n.Slug, "")
	case "connector":
		cd, err = h.connectorByID(c, cd, n.Slug)
	case "vars":
		if s.Org == nil {
			return nil, nil
		}
	default: // the env canvas's kinds: their own route loads into the open drawer
		if n.Drawer == "" {
			return nil, nil
		}
		return envDrawerLoad(n.Drawer, tab, c.QueryParam("open")), nil
	}
	if err != nil || !can(c, cd.s, "org.read") {
		return nil, ignoreRefusal(err)
	}
	return h.render(c, cd, cd.frame(tab))
}

// own is the page's own level card when id names it: the card is drawn on
// the level above, never on its own canvas, and the middleware already
// resolved its scope. Home has none.
func own(s service.Scope, id string) (card, bool) {
	cd := card{s: s}
	switch {
	case s.Org == nil:
		return cd, false
	case s.Env != nil:
		cd.kind = "env"
	case s.Stack != nil:
		cd.kind = "stack"
	default:
		cd.kind = "org"
	}
	return cd, cd.frame("").Node == id
}

func (h *handler) connectorByID(c *echo.Context, cd card, id string) (card, error) {
	cs, err := h.orch.Connectors(c.Request().Context(), cd.s.Org.ID)
	for _, k := range cs {
		if k.ID == id {
			cd.conn = k
		}
	}
	if err == nil && cd.conn.ID == "" {
		err = errs.ErrNotFound
	}
	return cd, err
}

func ignoreRefusal(err error) error {
	if _, ok := refused(err); ok || errors.Is(err, errs.ErrNotFound) {
		return nil
	}
	return err
}

// envDrawerLoad opens the drawer with its route fetched on load (url
// carries the card's default ?tab=; tab, when set, wins), so the route's
// own middleware and render answer it. open, when set, is the settings
// row the tab opens on.
// ponytail: one extra request; render server-side if the flash shows.
func envDrawerLoad(url, tab, open string) templ.Component {
	if tab != "" {
		url, _, _ = strings.Cut(url, "?")
		url += "?tab=" + neturl.QueryEscape(tab)
	}
	if open != "" {
		sep := "?"
		if strings.Contains(url, "?") {
			sep = "&"
		}
		url += sep + "open=" + neturl.QueryEscape(open)
	}
	return comp.DrawerLoad(url)
}

// varsLoad is the variables section's body: the editor, fetched when the
// drawer is already on screen (the grid is the costly part of a tab).
func varsLoad(s service.Scope) templ.Component {
	return placementui.Load(urlOf(s) + "/-/vars?bare=1")
}
