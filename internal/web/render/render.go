// Package render is the one place a page meets the layout: it builds the
// shell from the request (URL scope, principal, flash, CSRF) and serves the
// full page or the #main fragment from the same handler.
package render

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/FyrmForge/hamr/pkg/htmx"
	hamrmw "github.com/FyrmForge/hamr/pkg/middleware"
	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/ui/cluster"
	"github.com/FyrmForge/stackr/internal/ui/components"
)

// Page renders body inside the layout for a plain request, and as the #main
// fragment (title, rail, top bar and flash out of band) for an htmx
// navigation. A history restore asks for the whole page, so it gets one.
func Page(c *echo.Context, status int, title string, body templ.Component) error {
	return PageWith(c, status, title, body, nil, nil)
}

// PageWith is Page with the top bar's actions (nil = none; they show only
// where the bar does) and the drawer a fresh load of ?drawer=&tab= opens
// (nil = none). An htmx navigation leaves the drawer to its own GET.
func PageWith(c *echo.Context, status int, title string, body, actions, drawer templ.Component) error {
	return page(c, status, Shell(c, title), body, actions, drawer)
}

// PageBar is PageWith for a page with no crumbs: the top bar shows title,
// sub and actions, so the admin problem banner sits below it.
func PageBar(c *echo.Context, status int, title, sub string, body, actions, drawer templ.Component) error {
	s := Shell(c, title)
	s.Heading, s.Sub = title, sub
	return page(c, status, s, body, actions, drawer)
}

func page(c *echo.Context, status int, s components.Shell, body, actions, drawer templ.Component) error {
	s.Actions = actions
	// a node's drawer opens over any page
	if d := c.QueryParam("drawer"); drawer == nil && s.Admin {
		if id, ok := strings.CutPrefix(d, "node:"); ok && id != "" {
			drawer = components.DrawerLoad(cluster.NodeDrawer(id, c.QueryParam("tab")))
		}
	}
	s.Drawer, s.Tab = drawer, c.QueryParam("tab")
	if drawer == nil {
		s.Tab = ""
	}
	c.Response().Header().Add("Vary", htmx.HeaderRequest)
	r := c.Request()
	if htmx.IsHTMX(r) && r.Header.Get(htmx.HeaderHistoryRestore) != "true" {
		return respond.HTML(c, status, components.Fragment(s, body))
	}
	return respond.HTML(c, status, components.Layout(s, body))
}

// Banners answers a page's header-banner poll: just #banners, read from the
// same Shell the page was drawn with (the route sits under the page's scope).
func Banners(c *echo.Context) error {
	c.Set(problemsKey, nil) // the banners no longer draw problems: do not read them
	s := Shell(c, "")
	s.PollBanners = true
	return respond.HTML(c, http.StatusOK, components.Banners(s))
}

// Problems is the banner's lines for service problems. A notice (info) is
// left out: it never reddens the banner.
func Problems(ps []service.Problem) []components.Problem {
	var out []components.Problem
	for _, p := range ps {
		if p.Info() {
			continue
		}
		out = append(out, Problem(p))
	}
	return out
}

// Problem is the banner's line for a service problem, members included.
func Problem(p service.Problem) components.Problem {
	out := components.Problem{Critical: p.Severity == service.SevCritical, Message: p.Message, Since: p.Since,
		Href: p.Link, LinkText: p.LinkText, Key: p.Key, Name: p.Name, NextTry: p.NextTry, Trying: p.Trying,
		Waiting: p.Waiting, CanRetry: p.CanRetry, CanDismiss: p.CanDismiss}
	for _, m := range p.Members {
		out.Members = append(out.Members, Problem(m))
	}
	return out
}

// Bare is a page with no rail and no top bar, the setup wizard's (v0's
// chromeless Layout), full page even for htmx: its links navigate.
func Bare(c *echo.Context, status int, title string, body templ.Component) error {
	s := Shell(c, title)
	s.User, s.Nav, s.Crumbs, s.Envs, s.Settings, s.Problems = "", nil, nil, nil, "", nil
	return respond.HTML(c, status, components.Layout(s, body))
}

// liveWSPaths are the stream endings that ride the shared live socket
// (ui/ts/live-socket.ts matches them against the url's path). Every stream
// route ends in one of them; logs end in /logs/stream and stay on EventSource.
const liveWSPaths = "/events /live"

// Shell reads what the layout shows off the request. Every read tolerates
// its middleware being absent (static generation, tests).
func Shell(c *echo.Context, title string) components.Shell {
	s := components.Shell{Title: title}
	if !components.LiveSSE(c.Request().Context()) {
		s.LiveWS = liveWSPaths
	}
	s.CSRF, _ = c.Get("csrf").(string)
	if f := hamrmw.GetFlash(c); f != nil {
		s.Flash = components.Flash{Message: f.Message, Kind: string(f.Type)}
	}
	path := c.Request().URL.Path
	if p := middleware.Principal(c); p != nil {
		s.User = p.User.Email
		s.Theme, s.TimeZone = p.User.Theme, p.User.TimeZone
		s.Nav = append(s.Nav, link("Orgs", "/", path), link("Releases", "/-/releases", path), link("Waiting", "/-/waiting", path), link("Account", "/account", path))
		if n, ok := c.Get(waitingYouKey).(func() int); ok {
			s.WaitingYou = n()
		}
		s.Admin = p.Access.Admin
		s.AdminOn = s.Admin && strings.HasPrefix(path, "/-/admin/")
		if s.Admin { // the Cluster map is the admin's
			s.Nav = append(s.Nav, link("Cluster", "/-/cluster", path))
		}
		if count, ok := c.Get(waitingKey).(func() int); ok && s.Admin {
			s.Waiting = count()
		}
		if up, ok := c.Get(upgradingKey).(func() bool); ok {
			s.Upgrading = up()
		}
		if ps, ok := c.Get(problemsKey).(func() []service.Problem); ok && s.Admin {
			s.Problems = Problems(ps())
			s.ProblemsMore = service.ProblemsHref
		}
	}
	sc := middleware.ScopeOf(c)
	if sc.Env != nil {
		if pf, ok := c.Get(pushFailKey).(func() *components.PushFailView); ok {
			s.PushFailed = pf()
		}
		if ls, ok := c.Get(linesKey).(func() []components.LiveLine); ok {
			s.Lines = ls()
		}
		if st, ok := c.Get(stopKey).(func() *components.StopView); ok {
			s.Stopped = st()
		}
		if down, ok := c.Get(nodeDownKey).(func(envID string) string); ok {
			if s.NodeDown = down(sc.Env.ID); s.NodeDown != "" {
				if p := middleware.Principal(c); p != nil && authz.Can(p.Access, "node.manage", authz.Resource{}) == nil {
					s.OpenNodes = "/-/admin/nodes"
				}
			}
		}
		if s.NodeDown == "" {
			if disk, ok := c.Get(diskDownKey).(func(envID string) string); ok {
				s.NodeDown = disk(sc.Env.ID)
			}
		}
		if s.NodeDown == "" && sc.Org != nil && sc.Stack != nil {
			if d, ok := c.Get(ingressDownKey).(func(envID string) string); ok {
				if s.NodeDown = d(sc.Env.ID); s.NodeDown != "" {
					s.MoveIngress = "/" + sc.Org.Slug + "/" + sc.Stack.Slug + "/" + sc.Env.Slug + "/-/drawer?tab=settings&open=placement"
				}
			}
		}
	}
	if s.User != "" {
		s.BannersURL = "/-/banners"
		if sc.Env != nil && sc.Org != nil && sc.Stack != nil {
			s.BannersURL = "/" + sc.Org.Slug + "/" + sc.Stack.Slug + "/" + sc.Env.Slug + "/-/banners"
		}
	}
	href := ""
	if sc.Org != nil {
		href += "/" + sc.Org.Slug
		s.Crumbs = append(s.Crumbs, link(sc.Org.Name, href, path))
	}
	if sc.Stack != nil {
		href += "/" + sc.Stack.Slug
		s.Crumbs = append(s.Crumbs, link(sc.Stack.Name, href, path))
	}
	if sc.Env != nil {
		hues := service.EnvHues(sc.Envs)
		for _, e := range sc.Envs {
			l := link(e.Name, href+"/"+e.Slug, path)
			l.Color = hues[e.ID]
			s.Envs = append(s.Envs, l)
		}
		href += "/" + sc.Env.Slug
		s.Crumbs = append(s.Crumbs, link(sc.Env.Name, href, path))
		s.EnvColor = hues[sc.Env.ID]
		if s.EnvColor == "" { // a scope built without its env list
			s.EnvColor = sc.Env.Color
		}
	}
	if sc.Tile != nil {
		s.Settings = href + "/-/tiles/" + sc.Tile.Slug + "?tab=settings"
		s.SettingsPush = href + "?drawer=" + url.QueryEscape(sc.Tile.ID) + "&tab=settings" // the env canvas draws a tile's drawer
		href += "/" + sc.Tile.Slug
		s.Crumbs = append(s.Crumbs, link(sc.Tile.Name, href, path))
	}
	if sc.Tile == nil && href != "" && path == href { // a level's canvas: its own drawer
		node, tab := "org:"+sc.Org.ID, "general"
		switch {
		case sc.Env != nil:
			node, tab = "env:"+sc.Env.ID, "settings"
		case sc.Stack != nil:
			node, tab = "stack:"+sc.Stack.ID, "settings"
		}
		s.Settings = href + "/-/drawer?tab=" + tab
		s.SettingsPush = "?drawer=" + url.QueryEscape(node) + "&tab=" + tab
	}
	return s
}

const waitingKey = "host_waiting"
const waitingYouKey = "waiting_on_you"
const problemsKey = "admin_problems"
const nodeDownKey = "env_node_down"
const ingressDownKey = "env_ingress_down"
const diskDownKey = "env_disk_down"
const upgradingKey = "panel_upgrading"
const pushFailKey = "stack_push_failed"
const linesKey = "stack_live_lines"
const stopKey = "env_promote_stopped"

// RolloutStop is the line for the env's last promote when it failed, nil
// when it did not (or the scope has no env).
func RolloutStop(c *echo.Context, orch *service.Orchestrator) *components.StopView {
	s := middleware.ScopeOf(c)
	if s.Env == nil || s.Stack == nil || s.Org == nil {
		return nil
	}
	st, ok := orch.RolloutStop(c.Request().Context(), s.Env.ID)
	if !ok {
		return nil
	}
	v := components.NewStop(st.Release, st.Tile, EnvURL(c)+"/-/jobs/"+st.JobID)
	return &v
}

// PushFailure is the line for the env's stack when its last push failed,
// nil when it did not (or the scope has no env).
func PushFailure(c *echo.Context, orch *service.Orchestrator) *components.PushFailView {
	s := middleware.ScopeOf(c)
	if s.Env == nil || s.Stack == nil || s.Org == nil {
		return nil
	}
	f, ok := orch.PushFailure(c.Request().Context(), s.Stack.ID)
	if !ok {
		return nil
	}
	v := components.NewPushFail(f.Error, EnvURL(c)+"/-/jobs/"+f.JobID)
	return &v
}

// LiveLines are the lines for work in progress on the request's stack: its
// push building, then each value a parked job waits for (of this env on an
// env page). The Releases tab and the env page's banners share them.
func LiveLines(c *echo.Context, orch *service.Orchestrator) []components.LiveLine {
	s := middleware.ScopeOf(c)
	if s.Stack == nil || s.Org == nil {
		return nil
	}
	ctx := service.WithJobSnapshot(c.Request().Context())
	jobs, envID := "/"+s.Org.Slug+"/-/jobs/", "" // a stack's job log is the org's
	if s.Env != nil {
		jobs, envID = EnvURL(c)+"/-/jobs/", s.Env.ID
	}
	var out []components.LiveLine
	if b, ok := orch.Building(ctx, s.Stack.ID); ok {
		out = append(out, components.NewBuilding(s.Stack.Name, b.Sha, b.Started, b.Queued, jobs+b.JobID))
	}
	for _, p := range orch.ParkedOn(ctx, s.Stack.ID, envID) {
		out = append(out, components.NewParkedOn(errs.AskShown(p.Param), p.Href))
	}
	return out
}

// NodeDown lets the shell show the offline banner on env and tile pages. It
// leaves a lazy func, which Shell calls only when the URL has an env; the
// answer is "" while the env's node is up. It also leaves the upgrade
// banner's lazy check, which every signed-in page reads.
func NodeDown(orch *service.Orchestrator) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			c.Set(upgradingKey, func() bool { return orch.UpgradeUnderway(c.Request().Context()) })
			c.Set(nodeDownKey, func(envID string) string {
				d, ok := orch.EnvNodeDown(c.Request().Context(), envID)
				if !ok {
					return ""
				}
				const tail = ". Deploys here are refused until it is back."
				down := &service.NodeDownError{Name: d.Name, LastSeen: d.LastSeen}
				if p := middleware.Principal(c); p != nil && authz.Can(p.Access, "node.manage", authz.Resource{}) == nil {
					return down.Detail() + tail
				}
				if d.Placement == "" {
					return middleware.NodeOfflineMsg + " Deploys here are refused until it is back."
				}
				// members get the placement, never the node (D3)
				return "Placement " + d.Placement + " is offline, " + down.Since() + tail
			})
			c.Set(diskDownKey, func(envID string) string {
				name, ok := orch.EnvDiskDown(c.Request().Context(), envID)
				if !ok {
					return ""
				}
				if p := middleware.Principal(c); p != nil && authz.Can(p.Access, "node.manage", authz.Resource{}) == nil {
					return "The disk on " + name + " is missing. Tiles that use it do not start."
				}
				return "The disk of this environment's node is missing. Tiles that use it do not start." // members never get the node (D3)
			})
			c.Set(ingressDownKey, func(envID string) string {
				d, ok := orch.EnvIngressDown(c.Request().Context(), envID)
				if !ok {
					return ""
				}
				hosts := strings.Join(d.Hosts, ", ")
				if p := middleware.Principal(c); p != nil && authz.Can(p.Access, "node.manage", authz.Resource{}) == nil {
					return "Ingress node " + d.Node + " is down: " + hosts + " stop answering."
				}
				return "The ingress serving " + hosts + " is offline."
			})
			c.Set(pushFailKey, func() *components.PushFailView { return PushFailure(c, orch) })
			c.Set(stopKey, func() *components.StopView { return RolloutStop(c, orch) })
			c.Set(linesKey, func() []components.LiveLine { return LiveLines(c, orch) })
			return next(c)
		}
	}
}

// WaitingCountIs lets a page that already listed what waits on the viewer give
// the shell badge that number, not ask again.
func WaitingCountIs(c *echo.Context, n int) {
	c.Set(waitingYouKey, func() int { return n })
}

// Waiting lets the shell show the admin rail's badge and the problem banner:
// for a server admin it leaves a lazy count of stacks waiting on elevated
// access and a lazy list of open problems, which Shell
// reads only when a page draws the rail (assets and API calls never pay).
// Mount after Access.Load.
func Waiting(orch *service.Orchestrator) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			if p := middleware.Principal(c); p != nil {
				c.Set(waitingYouKey, func() int { return orch.WaitingCount(c.Request().Context(), p) })
			}
			if p := middleware.Principal(c); p != nil && p.Access.Admin {
				c.Set(waitingKey, func() int {
					n, _ := orch.HostGrantsWaiting(c.Request().Context())
					return n
				})
				c.Set(problemsKey, func() []service.Problem {
					ps, _ := orch.ProblemsSnapshot(c.Request().Context())
					return ps
				})
			}
			err := next(c)
			if m := c.Request().Method; m != http.MethodGet && m != http.MethodHead && m != http.MethodOptions {
				orch.ForgetWaitingCounts() // the acting tab's next count is fresh
			}
			return err
		}
	}
}

// Theme puts the viewer's theme, the request id and the CSRF token on the
// request context, so the error page (hamr renders it with no *echo.Context)
// draws in the theme, shows the id and can log out. Mount after Access.Load,
// the CSRF and the logging middleware.
func Theme(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		csrf, _ := c.Get("csrf").(string)
		r := c.Request()
		c.SetRequest(r.WithContext(components.WithPath(components.WithRequest(r.Context(), c.Response().Header().Get(middleware.HeaderRequestID), csrf), r.URL.Path)))
		if r.Method == http.MethodGet && r.Header.Get("HX-Request") == "true" && !strings.HasSuffix(r.URL.Path, "/job-live") {
			c.SetRequest(r.WithContext(components.WithTab(c.Request().Context(), r.URL.RequestURI()))) // a job slot refreshes this fragment
		}
		if p := middleware.Principal(c); p != nil {
			r = c.Request()
			c.SetRequest(r.WithContext(components.WithTheme(r.Context(), p.User.Theme)))
		}
		return next(c)
	}
}

// Posted carries a POST's request URI to the components it draws
// (components.WithPosted), so an answer sits by the form that posted it.
func Posted(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		if r := c.Request(); r.Method == http.MethodPost {
			c.SetRequest(r.WithContext(components.WithPosted(r.Context(), r.URL.RequestURI())))
		}
		return next(c)
	}
}

// DrawerTab pushes ?drawer=&tab= for a drawer tab picked from the phone
// select, as the tab links do: the select sends its node as ?drawer=, the
// links do not. A reply that is not a 200 pushes nothing.
func DrawerTab(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		r := c.Request()
		node, tab := c.QueryParam("drawer"), c.QueryParam("tab")
		if node != "" && tab != "" && r.Header.Get(htmx.HeaderTarget) == components.DrawerRoot {
			if res, err := echo.UnwrapResponse(c.Response()); err == nil {
				res.Before(func() {
					if res.Status == http.StatusOK {
						res.Header().Set(htmx.HeaderPushURL, "?drawer="+url.QueryEscape(node)+"&tab="+url.QueryEscape(tab))
					}
				})
			}
		}
		return next(c)
	}
}

// ToShell answers a plain load of a drawer route (its link opened in a new
// tab), which would be a bare fragment, with a redirect to the page under
// "/-/" that opens drawer node there: ?drawer=&tab=&open=. ok false = an
// htmx request, for the route itself.
func ToShell(c *echo.Context, node string) (ok bool, err error) {
	return ToShellTab(c, node, c.QueryParam("tab"), c.QueryParam("open"))
}

// ToShellTab is ToShell opening tab and its row open, for a route that is
// one tab or row of a drawer (placement, log history). node "" is the page
// alone: a dialog with no link of its own.
func ToShellTab(c *echo.Context, node, tab, open string) (ok bool, err error) {
	if htmx.IsHTMX(c.Request()) {
		return false, nil
	}
	page, _, _ := strings.Cut(c.Request().URL.Path, "/-/")
	q := url.Values{}
	if node != "" {
		q.Set("drawer", node)
		if tab != "" {
			q.Set("tab", tab)
		}
		if open != "" {
			q.Set("open", open)
		}
	}
	to := cmp.Or(page, "/")
	if len(q) > 0 {
		to += "?" + q.Encode()
	}
	return true, c.Redirect(http.StatusSeeOther, to)
}

// link is active when the URL is its page or below it; "/" only on itself.
func link(label, href, path string) components.Link {
	active := path == href || (href != "/" && strings.HasPrefix(path, href+"/"))
	return components.Link{Label: label, Href: href, Active: active}
}

// Event renders a component as an SSE event body for htmx to swap.
func Event(ctx context.Context, body templ.Component) (stream.HTML, error) {
	var b strings.Builder
	err := body.Render(ctx, &b)
	return stream.HTML(b.String()), err
}

// Refusal is Refused with an invalid field's own sentence, no field name
// in front: for a form that already marks the field, or a dialog.
func Refusal(err error) (msg string, ok bool) {
	if inv, ok := errs.IsInvalid(err); ok {
		return inv.Msg, true
	}
	return Refused(err)
}

// Refused is the message of an error the user can act on (a 4xx other
// than not found), shown inline over a drawer or form; ok false = a real
// failure for the error page.
func Refused(err error) (msg string, ok bool) {
	var down *service.NodeDownError // a 503, but one the user acts on: start the node
	if errors.As(err, &down) {
		// No name: env readers must not learn which node; an admin has it
		// from the offline banner.
		return middleware.NodeOfflineMsg, true
	}
	if bad, ok := errs.IsInvalid(err); ok && bad.Label == "" {
		return cmp.Or(bad.Msg, "That was refused."), true // the words alone, never the field's key
	}
	var he *echo.HTTPError
	if errors.As(middleware.HTTPError(err), &he) && he.Code < 500 && he.Code != 404 {
		return fmt.Sprint(he.Message), true
	}
	return "", false
}

// OnField splits a refusal for a form: the sentence for field when the
// refusal is that field's, else the one for the top; ok false = a real
// failure for the error page.
func OnField(err error, field string) (onField, top string, ok bool) {
	if bad, isBad := errs.IsInvalid(err); isBad && bad.Field == field {
		return bad.Msg, "", true
	}
	top, ok = Refused(err)
	return "", top, ok
}

// AsFields renames the fields a service refusal names to the form's input
// names, so each reason lands under its own input.
func AsFields(err error, names map[string]string) error {
	bads := errs.Invalids(err)
	if len(bads) == 0 {
		return err
	}
	out := make([]error, len(bads))
	for i, b := range bads {
		if n, ok := names[b.Field]; ok {
			b.Field = n
		}
		out[i] = b
	}
	return errors.Join(out...)
}

// FieldErrs is every field a refusal names, by field, in plain words: two
// reasons for one field (a line that does not parse, a bad name) both.
func FieldErrs(err error) map[string]string {
	out := map[string]string{}
	for _, bad := range errs.Invalids(err) {
		msg := cmp.Or(bad.Msg, "That was refused.")
		switch {
		case bad.Field == "" || strings.Contains(out[bad.Field], msg):
		case out[bad.Field] == "":
			out[bad.Field] = msg
		default:
			out[bad.Field] += " " + msg
		}
	}
	return out
}

// Refuse is a refused save drawn again in row, the accordion row its form
// sits in: the typed values kept, the reason under its field or over the
// row (components.Refused). banner is what still goes over the whole
// drawer: "" when a row takes it; ok false = a real failure.
func Refuse(c *echo.Context, row string, err error) (banner string, ok bool) {
	msg, ok := Refused(err)
	if !ok {
		return "", false
	}
	if c.Request().Method != http.MethodPost {
		return msg, true
	}
	form, _ := c.FormValues()
	r := &components.Refused{Row: row, Msg: msg, Vals: form}
	if cn := new(service.ConfirmNeeded); errors.As(err, &cn) {
		// the form draws again and opens the ask: only its button confirms, a second Save asks again
		r.Ask = AskOf(c, cn)
		r.Ask.Drawer = row == ""
		r.Vals = maps.Clone(form)
		r.Vals.Del("confirm")
	}
	if bad, invalid := errs.IsInvalid(err); invalid && row != "" {
		r.Field = bad.Field
		r.More = FieldErrs(err)
	}
	c.SetRequest(c.Request().WithContext(components.WithRefused(c.Request().Context(), r)))
	if row == "" { // no row: the fields keep what was typed, the reason goes over the drawer
		return msg, true
	}
	return "", true
}

// AskOf is cn as the ask a form-less place draws (a list with its own
// buttons): the yes posts the request's whole form again, to the request's
// own path, with the code added.
func AskOf(c *echo.Context, cn *service.ConfirmNeeded) *components.AskView {
	form, _ := c.FormValues()
	vals := map[string]any{}
	for k, vs := range form {
		if len(vs) == 1 {
			vals[k] = vs[0]
		} else {
			vals[k] = vs
		}
	}
	vals["confirm"] = cn.Code
	b, _ := json.Marshal(vals)
	return &components.AskView{Lines: cn.Lines(), Act: cn.Act(), Code: cn.Code, Action: c.Request().URL.Path, Vals: string(b)}
}

// EnvURL is the env page's path from the request's scope: /org/stack/env.
func EnvURL(c *echo.Context) string {
	s := middleware.ScopeOf(c)
	return "/" + s.Org.Slug + "/" + s.Stack.Slug + "/" + s.Env.Slug
}

// jobKindLabel is a job kind as the status line says it: disk.add,
// disk.check, disk.forget, disk.adopt, disk.add_device, disk.grow, volume.to_disk.
func jobKindLabel(k string) string {
	switch k {
	case "volume-to-disk":
		return "volume.to_disk"
	case "volume-wipe", "volume-delete":
		return strings.Replace(k, "-", ".", 1)
	}
	if rest, ok := strings.CutPrefix(k, "disk-"); ok {
		return "disk." + strings.ReplaceAll(rest, "-", "_")
	}
	return k
}

// DestName is a backup destination as a sentence names it.
func DestName(d service.BackupDest) string {
	if d.Kind == "local" {
		return "the local disk"
	}
	return d.Name
}

// JobView is a job's status line; page is the path its job stream hangs
// under (an env page, or "" for the admin drawer's panel jobs).
func JobView(page string, j service.Job) components.JobStatusView {
	return components.JobStatusView{
		Kind:      jobKindLabel(j.Kind),
		State:     j.State,
		Error:     diskJobError(j),
		Note:      service.LeftOutNote(j),
		Href:      page + "/-/jobs/" + j.ID,
		StreamURL: page + "/-/jobs/" + j.ID + "/events",
		Live:      j.FinishedAt == nil,
	}
}

// diskJobError words a failed disk job in one plain sentence. The raw error,
// paths and Docker text included, stays behind the job log link.
func diskJobError(j service.Job) string {
	if j.State != "failed" {
		return j.Error
	}
	switch j.Kind {
	case "volume-to-disk":
		var names []string
		for _, l := range strings.Split(j.Error, "\n") {
			if n, _, ok := strings.Cut(l, " did not start on the new copy"); ok && n != "" {
				names = append(names, n)
			}
		}
		if len(names) > 0 {
			return strings.Join(names, " and ") + " did not start on the new copy."
		}
		return "The copy failed. The volume is unchanged."
	case "disk-forget":
		return "Forgetting did not finish."
	case "disk-adopt":
		return "Adopting did not finish."
	}
	return j.Error
}

// JobViewNote is JobView plus, for a volume-to-disk job that is running, the
// tiles it has stopped. Rows only.
func JobViewNote(ctx context.Context, orch *service.Orchestrator, page string, j service.Job) components.JobStatusView {
	v := JobView(page, j)
	if j.Kind == "volume-to-disk" && j.State == "running" {
		if ts := orch.MoveJobTiles(ctx, j); len(ts) > 0 {
			v.Note = TilesStopped(ts) + " while it copies."
		}
	}
	return v
}

// DataJobView is a volume's wipe or delete job as a static status line (the
// tab polls). A failed delete says nothing was deleted: the volume is still
// there, and its backup-first step is what fails.
func DataJobView(ctx context.Context, orch *service.Orchestrator, page string, j service.Job) components.JobStatusView {
	v := JobViewNote(ctx, orch, page, j)
	v.Live = false
	if service.DeleteBackupFailed(j) {
		v.Note = "Nothing was deleted."
	}
	return v
}

// TilesStopped is "web is stopped", "web and api are stopped".
func TilesStopped(tiles []string) string {
	if len(tiles) == 1 {
		return tiles[0] + " is stopped"
	}
	return strings.Join(tiles[:len(tiles)-1], ", ") + " and " + tiles[len(tiles)-1] + " are stopped"
}

// OrgPlanView is the org file's plan as the plan component draws it: its
// notes read as warnings do, and a new domain or param is a create (the
// component's +) naming its noun. The org drawer's Config tab shows it.
func OrgPlanView(p service.OrgConfigPlan) components.PlanView {
	pv := components.PlanView{
		Title:     "What changes",
		Blockers:  p.Blockers,
		Warnings:  p.Notes,
		CanDeploy: !p.Blocked(),
	}
	for _, ch := range p.Changes {
		cv := components.ChangeView{
			Kind:     ch.Kind,
			Tile:     ch.Tile,
			Field:    ch.Field,
			Old:      ch.Old,
			New:      ch.New,
			Note:     ch.Note,
			Impact:   ch.Impact,
			Key:      ch.Key,
			Optional: ch.Optional,
			Details:  movePlanDetails(ch.Details),
		}
		switch ch.Kind {
		case "domain", "param", "share":
			if !ch.Optional {
				cv.Kind = "create"
				cv.Tile = strings.TrimSpace(ch.Kind + " " + ch.Tile)
			}
		}
		pv.Changes = append(pv.Changes, cv)
	}
	return pv
}

// JobStream answers GET <page>/-/jobs/:job/events: the job's status body as
// "update" whenever it changes, the final one included, then "end".
func JobStream(c *echo.Context, orch *service.Orchestrator, page string) error {
	id := c.Param("job")
	last, seq, ended := stream.HTML(""), int64(0), false
	return stream.PollAs(c, "update", func(ctx context.Context, _ int64) (any, int64, bool, error) {
		if ended {
			return last, seq, true, nil
		}
		j, err := orch.GetJob(ctx, id)
		if err != nil {
			return nil, 0, false, err
		}
		b, err := Event(ctx, components.JobStatusBody(JobViewNote(ctx, orch, page, j)))
		if err != nil {
			return nil, 0, false, err
		}
		if b != last {
			last, seq = b, seq+1
		}
		ended = j.FinishedAt != nil
		return last, seq, false, nil
	})
}

// JobLogPage answers GET <page>/-/jobs/:job (the log so far, then polls for
// more) and GET <page>/-/jobs/:job/log?offset= (the next chunk), from the
// log the API and CLI follow.
func JobLogPage(c *echo.Context, orch *service.Orchestrator, page string) error {
	id := c.Param("job")
	poll := c.QueryParam("offset") != ""
	var off int64
	if err := echo.QueryParamsBinder(c).Int64("offset", &off).BindError(); err != nil || off < 0 {
		return echo.NewHTTPError(http.StatusBadRequest, "bad offset")
	}
	j, l, err := orch.PollJob(c.Request().Context(), id, off)
	if err != nil {
		return middleware.HTTPError(err)
	}
	// A rune cut by the chunk edge waits for the next chunk.
	chunk, next := l.Chunk, l.Next
	for i := 1; !l.End && i < utf8.UTFMax && i <= len(chunk); i++ {
		if utf8.RuneStart(chunk[len(chunk)-i]) {
			if !utf8.FullRune(chunk[len(chunk)-i:]) {
				chunk, next = chunk[:len(chunk)-i], next-int64(i)
			}
			break
		}
	}
	v := components.JobLogView{
		Kind: j.Kind, State: j.State, Error: j.Error, Chunk: string(chunk),
		PollTo: page + "/-/jobs/" + j.ID + "/log", Next: next, End: l.End,
	}
	if poll {
		return respond.HTML(c, http.StatusOK, components.JobLogMore(v))
	}
	return Page(c, http.StatusOK, "Job log", components.JobLog(v))
}

// DiskSize is a size as the node disk screens say it: 86 MB, 4.2 GB, 278 GB,
// 1.8 TB.
func DiskSize(b int64) string {
	switch {
	case b >= 1<<40:
		return fmt.Sprintf("%.1f TB", float64(b)/(1<<40))
	case b >= 10<<30:
		return fmt.Sprintf("%.0f GB", float64(b)/(1<<30))
	case b >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(b)/(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.0f MB", float64(b)/(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%d KB", b>>10)
	}
	return fmt.Sprintf("%d B", b)
}

// Size is a byte count for people.
func Size(b int64) string {
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(b)/(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(b)/(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%d KB", b>>10)
	}
	return fmt.Sprintf("%d B", b)
}
