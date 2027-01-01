// Package admin serves the Server settings page under /-/admin/<section>,
// its actions, the node drawer that opens over it, and the panel jobs'
// stream at /-/jobs/:job/events. Every admin verb is admin-level, so the
// route's Require is the whole gate.
package admin

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/hamr/pkg/htmx"
	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/api/stream/wire"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	comp "github.com/FyrmForge/stackr/internal/ui/components"
	dnsui "github.com/FyrmForge/stackr/internal/ui/dns"
	ui "github.com/FyrmForge/stackr/internal/ui/drawer/admin"
	"github.com/FyrmForge/stackr/internal/web/connpanel"
	"github.com/FyrmForge/stackr/internal/web/render"
)

type handler struct {
	orch         *service.Orchestrator
	cookieSecure bool // the panel's cookie scheme, for the node shell's socket
}

func NewHandler(orch *service.Orchestrator, cookieSecure bool) *handler {
	return &handler{orch: orch, cookieSecure: cookieSecure}
}

func (h *handler) Mount(g *echo.Group, a *middleware.Access) {
	b := ui.Base
	g.GET(b+"/find", h.Find, a.Require("admin.read"))
	g.GET(b+"/:section", h.Section, a.LoginFirst(), a.Require("admin.read"))
	// the page's own root is its first section
	overview := func(c *echo.Context) error { return c.Redirect(http.StatusSeeOther, ui.Href("overview")) }
	g.GET(b, overview, a.LoginFirst(), a.Require("admin.read"))
	g.GET(b+"/", overview, a.LoginFirst(), a.Require("admin.read"))
	stream.GET(
		g, "/-/jobs/:job/events", wire.Job,
		func(c *echo.Context) error { return render.JobStream(c, h.orch, "") },
		a.Require("admin.read"),
	)
	g.GET(b+"/job-live", render.JobLive(h.orch), a.Require("admin.read"))
	jobLog := func(c *echo.Context) error { return render.JobLogPage(c, h.orch, "") }
	g.GET("/-/jobs/:job", jobLog, a.LoginFirst(), a.Require("admin.read"))
	g.GET("/-/jobs/:job/log", jobLog, a.LoginFirst(), a.Require("admin.read"))
	g.POST(b+"/settings/:form", h.SaveSettings, a.Require("serverdefaults.set"))
	stream.GET(g, b+"/domains/live", wire.Flip, h.domainsLive, a.Require("admin.read"))
	stream.GET(g, b+"/connectors/live", wire.Flip, h.connectorsLive, a.Require("admin.read"))
	h.mountParams(g, a)
	h.mountAccess(g, a)
	g.POST(b+"/users/:user/admin", h.act("users", func(c *echo.Context) (string, *service.Job, error) {
		return "Saved.", nil, h.orch.SetAdmin(c.Request().Context(), c.Param("user"), c.QueryParam("admin") == "true")
	}), a.Require("user.admin"))
	g.POST(b+"/users/:user/disable", h.act("users", func(c *echo.Context) (string, *service.Job, error) {
		return "User disabled.", nil, h.orch.DisableUser(c.Request().Context(), c.Param("user"))
	}), a.Require("user.admin"))
	g.POST(b+"/users/:user/enable", h.act("users", func(c *echo.Context) (string, *service.Job, error) {
		return "User enabled.", nil, h.orch.EnableUser(c.Request().Context(), c.Param("user"))
	}), a.Require("user.admin"))
	stream.GET(g, b+"/problems/events", wire.Problems, h.ProblemEvents, a.Require("admin.read"))
	stream.GET(g, b+"/overview/events", wire.Overview, h.OverviewEvents, a.Require("admin.read"))
	g.POST(b+"/problems/retry", h.problem(h.orch.RetryProblem), a.Require("container.admin"))
	g.POST(b+"/problems/dismiss", h.problem(func(ctx context.Context, key string) (string, error) {
		return "Dismissed.", h.orch.DismissProblem(ctx, key)
	}), a.Require("serverdefaults.set"))
	g.POST(b+"/update/check", h.Check, a.Require("admin.read"))
	g.POST(b+"/update/run", h.Upgrade, a.Require("container.admin"))
	g.POST(b+"/update/workers", h.act("update", func(c *echo.Context) (string, *service.Job, error) {
		j, err := h.orch.UpdateWorkers(c.Request().Context(), middleware.Principal(c))
		return "Worker rollout queued.", &j, err
	}), a.Require("container.admin"))
	g.POST(b+"/caddy", h.act("domains", func(c *echo.Context) (string, *service.Job, error) {
		return "Saved.", nil, h.orch.SetSetting(c.Request().Context(), "proxy_custom", c.FormValue("proxy_custom"))
	}), a.Require("proxy.admin"))
	g.POST(b+"/caddy/sync", h.act("domains", func(c *echo.Context) (string, *service.Job, error) {
		return "Proxy config re-pushed.", nil, h.orch.SyncProxy(c.Request().Context())
	}), a.Require("proxy.admin"))
	g.POST(b+"/managed-dns/sync", h.act("managed-dns", func(c *echo.Context) (string, *service.Job, error) {
		return "Records synced.", nil, h.orch.SyncProxy(c.Request().Context())
	}), a.Require("proxy.admin"))
	g.POST(b+"/backups", h.act("backups", func(c *echo.Context) (string, *service.Job, error) {
		j, err := h.orch.PanelBackupNow(c.Request().Context(), c.FormValue("dest"))
		return "Backup queued.", &j, err
	}), a.Require("container.admin"))
	g.POST(b+"/backups/schedule", h.act("backups", func(c *echo.Context) (string, *service.Job, error) {
		on := "false"
		if c.FormValue("panel_backup_enabled") != "" {
			on = "true"
		}
		err := h.orch.SetSettings(c.Request().Context(), map[string]string{
			"panel_backup_enabled":  on,
			"panel_backup_schedule": c.FormValue("panel_backup_schedule"),
			"panel_backup_keep":     c.FormValue("panel_backup_keep"),
			"panel_backup_dest":     c.FormValue("panel_backup_dest"),
		})
		return "Saved.", nil, err
	}), a.Require("serverdefaults.set"))
	g.GET(b+"/backups/recovery", h.RecoverySection, a.Require("container.admin"))
	g.POST(b+"/backups/recovery/show", h.ShowRecoveryKey, a.Require("container.admin"))
	g.POST(b+"/backups/recovery/saved", h.SavedRecoveryKey, a.Require("container.admin"))
	g.POST(b+"/backups/recovery/rotate", h.RotateRecoveryKey, a.Require("container.admin"))
	g.POST(b+"/security/master-key/rotate", h.RotateMasterKey, a.Require("container.admin"))
	routes := a.Require("route.admin")
	g.POST(b+"/routes", h.act("traffic", func(c *echo.Context) (string, *service.Job, error) {
		f := c.FormValue
		_, err := h.orch.CreateExternalRoute(c.Request().Context(), service.ExternalRouteSpec{
			Host:     f("route_host"),
			Mode:     f("route_mode"),
			Target:   f("route_target"),
			Insecure: f("route_insecure") != "",
		})
		return "Route added.", nil, render.AsFields(err, map[string]string{
			"host": "route_host", "mode": "route_mode", "target": "route_target", "insecure": "route_insecure",
		})
	}), routes)
	g.POST(b+"/routes/:route/delete", h.act("traffic", func(c *echo.Context) (string, *service.Job, error) {
		return "Route removed.", nil, h.orch.DeleteExternalRoute(c.Request().Context(), c.Param("route"))
	}), routes)
	h.mountConfig(g, a)
	h.mountAlerts(g, a)
	dests := a.Require("serverdefaults.set")
	g.POST(b+"/dests", h.act("backups", func(c *echo.Context) (string, *service.Job, error) {
		f := c.FormValue
		d, err := h.orch.CreateBackupDest(c.Request().Context(), nil, service.BackupDestSpec{
			Name:      f("dest_name"),
			Endpoint:  f("endpoint"),
			Region:    f("region"),
			Bucket:    f("bucket"),
			AccessKey: f("access_key"),
			SecretKey: f("secret_key"),
			Shared:    f("share") == comp.ShareAll,
		})
		c.Set(addedDestKey, d.ID) // the panel backup form picks it
		return "Destination added.", nil, err
	}), dests)
	g.POST(b+"/dests/:dest/share", h.act("backups", h.share), dests)
	h.mountConnectors(g, a)
	h.mountCatalogs(g, a)
	h.mountNodes(g, a)
	h.mountRegistry(g, a)
	h.mountObserve(g, a)
	h.mountExtensions(g, a)
	h.mountOperators(g, a)
	g.POST(b+"/dests/:dest/delete", h.act("backups", func(c *echo.Context) (string, *service.Job, error) {
		return "Destination removed.", nil, h.orch.DeleteBackupDest(c.Request().Context(), "", c.Param("dest"))
	}), dests)
}

// addedDestKey carries a destination just added to the Backups render.
const addedDestKey = "admin_added_dest"

// share sets who may use a global destination: share=all offers it to every
// org, anything else keeps it the server's. Blank keys keep the stored ones,
// so no key leaves the service.
func (h *handler) share(c *echo.Context) (string, *service.Job, error) {
	ctx := c.Request().Context()
	ds, err := h.orch.GlobalBackupDests(ctx)
	if err != nil {
		return "", nil, err
	}
	i := slices.IndexFunc(ds, func(d service.BackupDest) bool { return d.ID == c.Param("dest") })
	if i < 0 {
		return "", nil, errs.ErrNotFound
	}
	d, all := ds[i], c.FormValue("share") == comp.ShareAll
	_, err = h.orch.UpdateBackupDest(ctx, "", d.ID, service.BackupDestSpec{
		Name:     d.Name,
		Endpoint: d.Endpoint,
		Region:   d.Region,
		Bucket:   d.Bucket,
		Shared:   all,
	})
	if all {
		return "Saved. Every org may use it.", nil, err
	}
	return "Saved. No org may use it.", nil, err
}

// extra is what an action adds to its section's answer.
type extra struct {
	job   *service.Job
	check *ui.UpdateView
	adder *ui.AddNodeView
	// ingress is the DNS preview of a default ingress switch
	ingress *ui.IngressPreview
	// placements is what a placements answer opens above the list
	placements plOpen
	// review is the checked operator file an import answer shows
	review *service.OperatorReview
}

// GET /-/admin/:section: the page, or for an htmx request aimed anywhere
// but #main (a filter, a poll, a refresh after a job) the view alone.
func (h *handler) Section(c *echo.Context) error {
	key := c.Param("section")
	if _, ok := ui.Find(key); !ok {
		return echo.ErrNotFound
	}
	r := c.Request()
	if htmx.IsHTMX(r) && r.Header.Get(htmx.HeaderTarget) != "main" && r.Header.Get(htmx.HeaderHistoryRestore) != "true" {
		return h.answer(c, key, "", extra{}, nil)
	}
	f, body, err := h.view(c, key, extra{})
	if err != nil {
		return middleware.HTTPError(err)
	}
	return render.Page(c, http.StatusOK, "Server settings", ui.Page(f, body))
}

// activeJob is the job a tab was handed, else the newest running one of kinds,
// so a job started elsewhere shows. A read failure shows none.
func (h *handler) activeJob(c *echo.Context, job *comp.JobStatusView, kinds ...string) *comp.JobStatusView {
	if job != nil {
		return job
	}
	v, _ := render.ActiveJob(c, h.orch, kinds...)
	return v
}

// act runs one action and answers its section: a refusal over it (422), or
// what it did, with the job it queued.
func (h *handler) act(section string, do func(*echo.Context) (string, *service.Job, error)) echo.HandlerFunc {
	return func(c *echo.Context) error {
		note, j, err := do(c)
		if err != nil {
			j = nil
		}
		return h.answer(c, section, note, extra{job: j}, err)
	}
}

// problem is Retry or Dismiss on the problem whose key came as a form value;
// do returns the note to show, and a refusal (a gone key included) comes from
// the service. From Overview the answer is its section (no note of its own)
// and a toast out of band, for success and refusal alike. From the header
// banner (banner=1), which sits on pages with no section, it is the banner's
// content as it is now plus a toast out of band. The answer reads Problems
// fresh, never the streams' snapshot.
func (h *handler) problem(do func(context.Context, string) (string, error)) echo.HandlerFunc {
	return func(c *echo.Context) error {
		ctx := c.Request().Context()
		note, err := do(ctx, c.FormValue("key"))
		f, status := comp.Flash{Message: note, Kind: "success"}, http.StatusOK
		if err != nil {
			msg, ok := render.Refused(err)
			if !ok {
				return middleware.HTTPError(err)
			}
			f, status = comp.Flash{Message: msg, Kind: "error"}, http.StatusUnprocessableEntity
		}
		if c.FormValue("banner") == "" {
			// The section's own note sits at the end of a long list and the next
			// stream event morphs it away: the toast says it instead.
			frame, body, verr := h.view(c, "overview", extra{})
			if verr != nil {
				return middleware.HTTPError(verr)
			}
			return respond.HTML(c, status, templ.Join(ui.View(frame, body), comp.FlashOOB(f)))
		}
		ps, perr := h.orch.Problems(ctx)
		if perr != nil {
			return middleware.HTTPError(perr)
		}
		return respond.HTML(c, status, templ.Join(comp.ProblemAnswer(render.Problems(ps), service.ProblemsHref, f), ui.NavBadges(h.badgesOf(ctx, ps))))
	}
}

// POST /-/admin/update/check reaches the release host; a failure is the section's text,
// not an error page (a panel may have no way out).
func (h *handler) Check(c *echo.Context) error {
	v := ui.UpdateView{Checked: true}
	var err error
	if v.Latest, v.Newer, err = h.orch.CheckUpgrade(c.Request().Context()); err != nil {
		v.CheckErr = err.Error()
	}
	return h.answer(c, "update", "", extra{check: &v}, nil)
}

// POST /-/admin/update/run queues the upgrade; the section says it is under way
// until the job's stream ends, then reloads.
func (h *handler) Upgrade(c *echo.Context) error {
	j, err := h.orch.Upgrade(c.Request().Context(), c.QueryParam("tag"))
	if err != nil {
		return h.answer(c, "update", "", extra{}, err)
	}
	// The banner is in the shell, outside the section: reload the page.
	c.Response().Header().Set("HX-Refresh", "true")
	return h.answer(c, "update", "", extra{job: &j, check: &ui.UpdateView{Upgrading: true}}, nil)
}

// answer is the view (side menu and section) with a refusal (422) or a note.
func (h *handler) answer(c *echo.Context, section, note string, x extra, actErr error) error {
	status := http.StatusOK
	var msg string
	var ref *comp.Refused
	if actErr != nil {
		var ok bool
		if msg, ok = render.Refused(actErr); !ok {
			return middleware.HTTPError(actErr)
		}
		status, note = http.StatusUnprocessableEntity, ""
		c.Set(refusedKey, true)
		// a refusal about one field sits under it; refill keeps the values
		if bad, ok := errs.IsInvalid(actErr); ok && bad.Field != "" {
			ref = &comp.Refused{Field: bad.Field, Msg: msg, More: render.FieldErrs(actErr)}
			c.SetRequest(c.Request().WithContext(comp.WithRefused(c.Request().Context(), ref)))
		}
	}
	f, body, err := h.view(c, section, x)
	if err != nil {
		return middleware.HTTPError(err)
	}
	f.Note, f.Error, f.Ref = note, msg, ref
	if c.Request().Method == http.MethodPost {
		f.At = c.Request().URL.RequestURI()
	}
	return respond.HTML(c, status, ui.View(f, body))
}

// refusedKey marks an answer to a refused act (refill).
const refusedKey = "admin_refused"

// refill is what a refused POST to action carried, for its form to draw
// again as typed; nil on any other answer, so every other form shows what
// is stored. A box left unticked posts nothing: absent is off.
func refill(c *echo.Context, action string) url.Values {
	r := c.Request()
	if refused, _ := c.Get(refusedKey).(bool); !refused || r.Method != http.MethodPost || r.URL.Path != action {
		return nil
	}
	f, err := c.FormValues()
	if err != nil {
		return nil
	}
	return f
}

// view is the frame (with the side menu's badges) and the section's body.
func (h *handler) view(c *echo.Context, section string, x extra) (ui.ViewFrame, templ.Component, error) {
	ps, err := h.orch.Problems(c.Request().Context())
	if err != nil {
		return ui.ViewFrame{}, nil, err
	}
	f := ui.ViewFrame{Section: section, Badges: h.badgesOf(c.Request().Context(), ps)}
	body, err := h.section(c, section, x, ps)
	return f, body, err
}

// badgesOf is the side menu's counts: open problems per section, and the host
// access requests waiting on their own section.
func (h *handler) badgesOf(ctx context.Context, ps []service.Problem) map[string]ui.Badge {
	bs := badges(ps)
	if n, err := h.orch.HostGrantsWaiting(ctx); err == nil && n > 0 {
		bs["host-access"] = ui.Badge{N: n}
	}
	return bs
}

// problemSection is the section a problem is fixed in: its link's, or Nodes
// for a node drawer; "" = elsewhere (an app).
func problemSection(p service.Problem) string {
	if strings.HasPrefix(p.Link, "?drawer=node:") {
		return "nodes"
	}
	if s, ok := strings.CutPrefix(p.Link, ui.Base+"/"); ok {
		s, _, _ = strings.Cut(s, "?") // a link may open a dialog: ?settings=<connection>
		return s
	}
	return ""
}

// badges counts the open problems per section, and every one on Overview.
func badges(ps []service.Problem) map[string]ui.Badge {
	out := map[string]ui.Badge{}
	add := func(key string, critical bool) {
		b := out[key]
		b.N++
		b.Critical = b.Critical || critical
		out[key] = b
	}
	for _, p := range ps {
		if p.Info() {
			continue // a notice is not something wrong
		}
		add("overview", p.Severity == service.SevCritical)
		for _, m := range append([]service.Problem{p}, p.Members...) { // a group counts where its members are fixed
			if s := problemSection(m); s != "" && s != "overview" {
				add(s, m.Severity == service.SevCritical)
			}
		}
	}
	return out
}

func (h *handler) section(c *echo.Context, section string, x extra, ps []service.Problem) (templ.Component, error) {
	ctx := c.Request().Context()
	var job *comp.JobStatusView
	if x.job != nil {
		v := render.JobView("", *x.job)
		v.Target = ui.Target
		job = &v
	}
	switch section {
	case "overview":
		return h.overview(c, ps)
	case "users":
		us, err := h.orch.Users(ctx)
		var v ui.UsersView
		for _, u := range us {
			r := ui.User{
				Email:   u.Email,
				Name:    u.Name,
				Admin:   u.Admin(),
				Active:  u.Active,
				Promote: ui.Base + "/users/" + u.ID + "/admin?admin=" + url.QueryEscape(boolWord(!u.Admin())),
			}
			// v0: an admin is never disabled, remove the admin first
			if u.Active && !u.Admin() {
				r.Disable = ui.Base + "/users/" + u.ID + "/disable"
			}
			if !u.Active {
				r.Enable = ui.Base + "/users/" + u.ID + "/enable"
			}
			v.Rows = append(v.Rows, r)
		}
		return ui.Users(v), err
	case "host-access":
		return h.accessTab(c)
	case "nodes":
		return h.nodesTab(c, x)
	case "placements":
		return h.placementsTab(c, x.placements)
	case "traffic":
		return h.trafficTab(c, x)
	case "domains":
		s, err := h.settings(c, "domains", nil)
		if err != nil {
			return nil, err
		}
		val, err := h.orch.Setting(ctx, "proxy_custom")
		if f := refill(c, ui.Base+"/caddy"); f != nil {
			val = f.Get("proxy_custom")
		}
		ac, aerr := h.addressChanges(c)
		if err == nil {
			err = aerr
		}
		return ui.Domains(ui.DomainsView{Address: ac, Settings: s, Was: stream.Mark(heldOf(s)), Caddy: ui.CaddyView{Action: ui.Base + "/caddy", Sync: ui.Base + "/caddy/sync", Value: val}}), err
	case "connectors":
		return h.connectorsTab(c)
	case "catalogs":
		return h.catalogsTab(c)
	case "managed-dns":
		ds, err := h.orch.ManagedDomains(ctx, nil)
		pv := connpanel.ManagedPage(ds, ui.Href("connectors"))
		pv.Resync, pv.Target, pv.Live = ui.Base+"/managed-dns/sync", ui.Target, ui.Href("managed-dns")
		return dnsui.Page(pv), err
	case "backups":
		return h.backupsTab(c, h.activeJob(c, job, "panel-backup"))
	case "registry":
		return h.registryTab(c, h.activeJob(c, job, "registry-clean"))
	case "cleanup":
		s, err := h.settings(c, "cleanup", nil)
		return ui.Knobs("", s), err
	case "extensions":
		return h.extensionsTab(c)
	case "operators":
		return h.operatorsTab(c, x)
	case "metrics":
		return h.observeTab(c)
	case "alerts":
		return h.alertsTab(c)
	case "keys":
		return h.keysTab(c)
	case "security-log":
		return h.securityTab(c)
	case "org-defaults":
		s, err := h.settings(c, "org-defaults", nil)
		return ui.KnobsDesc("", "A changed limit or protect setting redeploys every running tile in every org.", s), err
	case "jobs":
		s, err := h.settings(c, "jobs", nil)
		return ui.Knobs("", s), err
	case "config":
		return h.configTab(c, h.activeJob(c, job, "server-plan", "server-apply"))
	case "update":
		return h.updateTab(c, x, job)
	}
	return nil, errs.ErrNotFound
}

// overview is the open problems, the version and update state, the nodes,
// whether alerts go anywhere, and the setup guide.
func (h *handler) overview(c *echo.Context, ps []service.Problem) (templ.Component, error) {
	v, err := h.overviewView(c, ps)
	return ui.Overview(v), err
}

func (h *handler) overviewView(c *echo.Context, ps []service.Problem) (ui.OverviewView, error) {
	ctx := c.Request().Context()
	v := ui.OverviewView{Version: h.orch.Version(), Guide: "/-/setup/server/ui/domains", Events: ui.Base + "/overview/events"}
	for _, p := range ps {
		if p.Info() { // a notice: its own list, on the same stream
			v.Notices = append(v.Notices, notice(p))
			continue
		}
		r := render.Problem(p)
		r.Swap = strings.HasPrefix(r.Href, ui.Base+"/")
		if it, ok := ui.Find(problemSection(p)); ok {
			r.Area = it.Label
		}
		v.Problems = append(v.Problems, r)
	}
	switch latest, newer, checked := h.orch.LastUpgradeCheck(ctx); {
	case checked && newer:
		v.Update = latest + " available"
	case checked && latest != "":
		v.Update = "up to date"
	}
	var err error
	if v.Panel, err = h.orch.Setting(ctx, "panel_domain"); err != nil {
		return v, err
	}
	ns, err := h.orch.Nodes(ctx)
	if err != nil {
		return v, err
	}
	v.Nodes = len(ns) // an offline one is an open problem above
	a, err := h.orch.AlertSettings(ctx)
	v.Webhook = a.URL != ""
	return v, err
}

// ProblemEvents (GET /-/admin/problems/events) keeps the header's problem
// banner current: its content at connect, then whenever it changes.
func (h *handler) ProblemEvents(c *echo.Context) error {
	var seen []service.Problem
	seenGrants, first := 0, true
	return stream.Watch(c, func(ctx context.Context) ([]stream.Msg, error) {
		ps, err := h.orch.ProblemsSnapshot(ctx)
		if err != nil {
			return nil, err
		}
		grants, _ := h.orch.HostGrantsWaiting(ctx)
		if !first && grants == seenGrants && reflect.DeepEqual(ps, seen) { // the snapshot is shared: unchanged is the same slice
			return nil, nil
		}
		// the banner, and the side menu's badges out of band (a page without
		// them ignores the swap), so both follow one event
		body, err := render.Event(ctx, templ.Join(
			comp.ProblemsInner(render.Problems(ps), service.ProblemsHref),
			ui.NavBadges(h.badgesOf(ctx, ps)),
		))
		if err != nil {
			return nil, err
		}
		seen, seenGrants, first = ps, grants, false
		return []stream.Msg{{Name: "problems", Body: body}}, nil
	})
}

// OverviewEvents (GET /-/admin/overview/events) keeps Overview's tab current
// the same way: version, nodes, update, problems and notices, no poll.
func (h *handler) OverviewEvents(c *echo.Context) error {
	last := stream.HTML("\x00")
	return stream.Watch(c, func(ctx context.Context) ([]stream.Msg, error) {
		ps, err := h.orch.ProblemsSnapshot(ctx)
		if err != nil {
			return nil, err
		}
		v, err := h.overviewView(c, ps)
		if err != nil {
			return nil, err
		}
		body, err := render.Event(ctx, ui.OverviewBody(v))
		if err != nil || body == last {
			return nil, err
		}
		last = body
		return []stream.Msg{{Name: "overview", Body: body}}, nil
	})
}

// updateTab is the running version, the upgrade and the worker rollout.
func (h *handler) updateTab(c *echo.Context, x extra, job *comp.JobStatusView) (templ.Component, error) {
	ctx := c.Request().Context()
	v := ui.UpdateView{}
	if x.check != nil {
		v = *x.check
	} else {
		v.Latest, v.Newer, v.Checked = h.orch.LastUpgradeCheck(ctx)
	}
	v.Version, v.Job = h.orch.Version(), job
	var err error
	if v.Settings, err = h.settings(c, "update", nil); err != nil {
		return nil, err
	}
	for i := range v.Settings.Rows {
		if sub := v.Settings.Rows[i].Sub; sub != nil {
			if v.CheckErr != "" {
				sub.Text = "Last check failed."
			}
			if v.Upgrading || h.orch.UpgradeUnderway(ctx) {
				sub.Action = ""
			}
		}
	}
	v.Upgrading = v.Upgrading || h.orch.UpgradeUnderway(ctx)
	waits, err := h.orch.UpgradeWaits(ctx)
	if err != nil {
		return nil, err
	}
	v.Waits = waits
	v.LastErr = h.orch.LastUpgradeError(ctx)
	if v.LastErr != "" && !v.Upgrading {
		if f, ok := h.orch.LastUpgradeFailure(ctx); ok {
			v.Failed = &ui.UpdateFailure{Reason: f.Reason, ExitCode: f.ExitCode, Log: f.Log}
		}
	}
	if p := h.orch.UpgradeProgress(ctx); p.Step > 0 && v.Upgrading {
		v.Steps, v.Target = upgradeSteps(p), vTag(p.Target)
		if p.Elapsed > 0 {
			v.Elapsed = elapsed(p.Elapsed)
		}
	}
	if job != nil {
		job.Refresh = ui.Href("update")
	}
	if v.Newer && !v.Upgrading {
		v.Run = comp.ConfirmView{
			Button:  "Update to " + v.Latest,
			Title:   "Update stackr to " + v.Latest,
			Warning: "The panel archives its database, then restarts on the new image. Running tiles keep running.",
			Action:  ui.Base + "/update/run?tag=" + url.QueryEscape(v.Latest),
			Target:  ui.Target,
			Primary: true, // an upgrade is not destructive: the primary button, not a red one
		}
	}
	w, err := h.workersView(c)
	if w != nil && v.Upgrading {
		w.Action = ""
	}
	v.Workers = w
	// A live job stream refreshes the section when it ends; otherwise the
	// section polls itself while the upgrade or the rollout moves, through
	// the panel's restart.
	moving := v.Upgrading || (w != nil && (w.Running || w.Pending))
	if moving && (job == nil || !job.Live) {
		v.Live = ui.Href("update")
	}
	return ui.Update(v), err
}

// backupsTab is the panel's own backup (schedule, last run, back up now),
// the destinations and the history.
func (h *handler) backupsTab(c *echo.Context, job *comp.JobStatusView) (templ.Component, error) {
	ctx := c.Request().Context()
	ds, err := h.orch.GlobalBackupDests(ctx)
	if err != nil {
		return nil, err
	}
	rs, err := h.orch.PanelBackups(ctx)
	if err != nil {
		return nil, err
	}
	v := ui.BackupsView{Dests: destsView(ds), Now: ui.Base + "/backups", Job: job}
	if job != nil {
		job.Refresh = ui.Href("backups")
	}
	v.Sched.Action = ui.Base + "/backups/schedule"
	for _, k := range []struct {
		key string
		to  *string
	}{{"panel_backup_schedule", &v.Sched.Schedule}, {"panel_backup_keep", &v.Sched.Keep}, {"panel_backup_dest", &v.Sched.Dest}} {
		if *k.to, err = h.orch.Setting(ctx, k.key); err != nil {
			return nil, err
		}
	}
	on, err := h.orch.Setting(ctx, "panel_backup_enabled")
	if err != nil {
		return nil, err
	}
	v.Sched.Enabled = on == "true"
	if f := refill(c, v.Sched.Action); f != nil {
		v.Sched.Schedule, v.Sched.Keep, v.Sched.Dest = f.Get("panel_backup_schedule"), f.Get("panel_backup_keep"), f.Get("panel_backup_dest")
		v.Sched.Enabled = f.Get("panel_backup_enabled") != ""
	}
	if f := refill(c, v.Dests.Add); f != nil {
		v.Dests.Draft = &comp.DestDraft{
			Name: f.Get("dest_name"), Endpoint: f.Get("endpoint"), Bucket: f.Get("bucket"),
			Region: f.Get("region"), AccessKey: f.Get("access_key"), Shared: f.Get("share") == comp.ShareAll,
		}
	}
	off, err := h.orch.PanelBackupOffBox(ctx)
	if err != nil {
		return nil, err
	}
	v.NoOffBox = !off
	v.RecoveryGen, _ = h.orch.RecoveryStatus()
	if added, _ := c.Get(addedDestKey).(string); v.Sched.Dest == "" {
		v.Sched.Dest = added
	}
	destName := map[string]string{}
	for _, d := range ds {
		destName[d.ID] = d.Name
		if d.Kind != "local" {
			v.Sched.Dests = append(v.Sched.Dests, ui.DestOption{Value: d.ID, Label: d.Name})
		}
	}
	for _, r := range rs {
		v.Rows = append(v.Rows, ui.Backup{
			Status:  r.Status,
			Trigger: r.Trigger,
			When:    r.CreatedAt,
			Size:    render.Size(r.SizeBytes),
			Error:   r.Error,
			Dest:    cmp.Or(destName[r.DestID], "a removed destination"),
		})
	}
	return ui.Backups(v), nil
}

// destsView is the install's own destinations; the local one is part of
// the install, so it has no actions.
func destsView(ds []service.BackupDest) comp.DestsView {
	v := comp.DestsView{
		Scope:    "instance",
		Add:      ui.Base + "/dests",
		Share:    true,
		ListHelp: "Where backups go. Orgs can add their own too. The panel's own backup may use any of them.",
		Target:   ui.Target,
	}
	for _, d := range ds {
		r := comp.DestView{Name: d.Name, Bucket: d.Bucket, Endpoint: d.Endpoint, Shared: d.Shared}
		if d.Kind == "local" {
			r.Note = "local disk"
			v.Rows = append(v.Rows, r)
			continue
		}
		r.ShareAction = ui.Base + "/dests/" + d.ID + "/share"
		r.Remove = comp.ConfirmView{
			Button:  "Remove",
			Title:   "Remove " + d.Name + "?",
			Warning: "stackr forgets this destination. Archives already in the bucket stay there.",
			Action:  ui.Base + "/dests/" + d.ID + "/delete",
			Target:  ui.Target,
		}
		v.Rows = append(v.Rows, r)
	}
	return v
}

func boolWord(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// knobForms is each section's plain server knobs, in the order its form
// shows them. Every other server knob has an editor of its own (ownEditor),
// so each knob is edited in exactly one place.
var knobForms = map[string][]string{
	"domains":      {"panel_domain", "panel_address", "root_domain", "acme_email", "trusted_proxies", "sites_through", "ipv6", "address_lookup", "panel_tailscale"},
	"registry":     {"registry_cleanup_schedule", "registry_keep"},
	"cleanup":      {"image_check_interval", "cleanup_enabled", "cleanup_schedule", "orphans_enabled", "orphans_schedule", "orphan_retention_days"},
	"org-defaults": {"cpu_limit", "mem_limit_mb", "protect", "protect_user", "protect_password", "pids_limit", "internet"},
	"jobs":         {"workers", "seed_max_gb"},
	"update":       {"update_check"},
	"nodes":        {"node_shell"},
}

// ownEditor is the server knobs a section edits with a form of its own:
// the custom Caddy config (Domains), the panel backup (Backups) and
// Metrics and logs.
var ownEditor = []string{
	"proxy_custom",
	"panel_backup_enabled", "panel_backup_schedule", "panel_backup_keep", "panel_backup_dest",
	"observe_enabled", "observe_metrics_retention", "observe_min_free", "observe_max_memory",
	"observe_logs_enabled", "observe_logs_retention", "observe_logs_max_size",
	"observe_access_query", "observe_access_ip", "observe_access_headers",
}

// ownSection is the section whose own editor shows each ownEditor knob; the
// Find box links there. TestAdminKnobsHaveOneHome keeps it whole.
var ownSection = map[string]string{
	"proxy_custom":         "domains",
	"panel_backup_enabled": "backups", "panel_backup_schedule": "backups", "panel_backup_keep": "backups", "panel_backup_dest": "backups",
	"observe_enabled": "metrics", "observe_metrics_retention": "metrics", "observe_min_free": "metrics", "observe_max_memory": "metrics",
	"observe_logs_enabled": "metrics", "observe_logs_retention": "metrics", "observe_logs_max_size": "metrics",
	"observe_access_query": "metrics", "observe_access_ip": "metrics", "observe_access_headers": "metrics",
}

// settings is one section's knobs as a settings form; refused marks the
// row it names, or the form.
func (h *handler) settings(c *echo.Context, form string, refused error) (comp.SettingsFormView, error) {
	ss, err := h.orch.ServerSettings(c.Request().Context())
	v := comp.SettingsFormView{
		ID: "admin-" + form, Action: ui.Base + "/settings/" + form, Scope: "Server",
		Flat: true, Keys: knobForms[form],
	}
	bad := render.FieldErrs(refused) // every refused knob at once
	marked := false
	if refused != nil {
		c.Set(refusedKey, true)
	}
	posted := refill(c, v.Action)
	// a search hit's key marks its row on a plain GET, if this form shows it
	find := ""
	if c.Request().Method == http.MethodGet {
		find = c.QueryParam("find")
	}
	tsBound := true
	if form == "domains" {
		var berr error
		if tsBound, berr = h.orch.TailscaleBound(c.Request().Context()); berr != nil && err == nil {
			err = berr
		}
	}
	for _, s := range ss {
		if !slices.Contains(v.Keys, s.Key) || s.Key == "panel_tailscale" && !tsBound {
			continue
		}
		r := comp.SettingRowView{
			Key:       s.Key,
			Label:     s.Label,
			Desc:      s.Desc,
			Type:      string(s.Type),
			Value:     s.Value,
			Effective: s.Effective,
			DecidedBy: s.DecidedBy,
			Secret:    s.Secret,
			ReadOnly:  s.ReadOnly,
			NoInherit: s.DecidedBy == "install",
			Found:     find != "" && s.Key == find,
		}
		if s.Key == "update_check" {
			for _, o := range service.UpdateCheckChoices() {
				r.Options = append(r.Options, comp.Option{Value: o, Label: o})
			}
		}
		if s.Key == "internet" {
			r.Options = comp.InternetOptions
		}
		if s.Key == "sites_through" {
			for _, o := range service.SitesThroughChoices() {
				r.Options = append(r.Options, comp.Option{Value: o, Label: map[string]string{"direct": "Direct", "proxy": "Trusted proxies"}[o]})
			}
		}
		if s.Key == "update_check" {
			r.Sub = &comp.RowSub{Text: h.orch.UpgradeCheckedText(c.Request().Context()), Label: "Check now", Action: ui.Base + "/update/check", Target: ui.Target}
			if s.Effective == "off" && r.Sub.Text == "Never checked" {
				r.Sub.Text = "Never checked by itself."
			}
		}
		if s.Key == "panel_tailscale" {
			r.Type = "string"
			r.Options = []comp.Option{{Value: "true", Label: "Tailnet only"}, {Value: "false", Label: "Public"}}
			// a failed plan read only hides the note, the settings still render
			if line, _ := h.orch.TailscalePanelLine(c.Request().Context()); line != "" {
				r.Sub = &comp.RowSub{Text: line}
			}
		}
		if vs, ok := posted[s.Key]; ok && !s.Secret && !s.ReadOnly {
			r.Value = vs[0]
		}
		if msg := bad[s.Key]; msg != "" {
			r.Error, marked = msg, true
		}
		v.Rows = append(v.Rows, r)
	}
	if refused != nil && !marked {
		v.Error, _ = render.Refused(refused)
	}
	return v, err
}

// POST /-/admin/settings/:form: the form's own knobs only; the service
// writes the changed ones.
func (h *handler) SaveSettings(c *echo.Context) error {
	form := c.Param("form")
	keys, ok := knobForms[form]
	if !ok {
		return echo.ErrNotFound
	}
	f, err := c.FormValues()
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "bad form")
	}
	vals := map[string]string{}
	for _, k := range keys {
		if vs := f[k]; len(vs) > 0 {
			vals[k] = vs[0]
		}
	}
	if form == "domains" {
		if q := h.rootMoveConfirm(c.Request().Context(), ui.Base+"/settings/"+form, vals, f.Get("confirm_root")); q != nil {
			c.Set(refusedKey, true) // draw the form again as typed
			v, err := h.settings(c, form, nil)
			if err != nil {
				return middleware.HTTPError(err)
			}
			v.Confirm = q
			return h.formAnswer(c, http.StatusOK, form, v)
		}
	}
	ctx, redeployed := service.CollectRedeploys(c.Request().Context())
	if from, _, ok := strings.Cut(f.Get("confirm_root"), ">"); ok && from != "" {
		ctx = service.WithRootFrom(ctx, from) // the move the yes was for, not whatever the root is by now
	}
	if form == "nodes" {
		ctx = service.WithPassword(ctx, f.Get("password")) // turning node shells on checks it
	}
	wrote, actErr := h.orch.SetServerSettings(ctx, vals, f.Get("confirm"))
	if _, ok := render.Refused(actErr); actErr != nil && !ok {
		return middleware.HTTPError(actErr)
	}
	if bad, ok := errs.IsInvalid(actErr); ok && bad.Field == "password" && form == "nodes" {
		return h.nodeShellAsk(c, f, actErr)
	}
	if cn := new(service.ConfirmNeeded); errors.As(actErr, &cn) {
		// the root domain move opens private sites: the form draws again as typed, with the one yes
		c.Set(refusedKey, true)
		v, err := h.settings(c, form, nil)
		if err != nil {
			return middleware.HTTPError(err)
		}
		vals["confirm"], vals["confirm_root"] = cn.Code, "1"
		b, _ := json.Marshal(vals)
		ask := comp.AskView{Lines: cn.Lines(), Act: cn.Act(), Code: cn.Code, Action: ui.Base + "/settings/" + form, Target: "#admin-domains", Vals: string(b)}
		cv := ask.ConfirmView()
		v.Confirm = &cv
		return h.formAnswer(c, http.StatusOK, form, v)
	}
	v, err := h.settings(c, form, actErr)
	if err != nil {
		return middleware.HTTPError(err)
	}
	status := http.StatusOK
	switch {
	case actErr != nil:
		status = http.StatusUnprocessableEntity
	case form == "org-defaults" && len(redeployed()) > 0:
		var names []string
		for _, r := range redeployed() {
			names = append(names, r.Path())
		}
		v.Note = "Saved. Redeploying " + strings.Join(names, ", ") + "."
	case wrote == 0:
		v.Note = "Nothing changed."
	default:
		v.Note = "Saved."
	}
	// a save from a ?find= page leaves the clean section URL behind
	if actErr == nil {
		if u, err := url.Parse(c.Request().Header.Get("HX-Current-URL")); err == nil && u.Query().Has("find") {
			c.Response().Header().Set("HX-Replace-Url", ui.Base+"/"+form)
		}
	}
	return h.formAnswer(c, status, form, v)
}

// workersView is the Update section's worker rows, with Update workers while any
// worker is behind and no rollout runs, and Retry after a stop. nil = no workers.
func (h *handler) workersView(c *echo.Context) (*ui.WorkersView, error) {
	r, err := h.orch.WorkerRollout(c.Request().Context())
	if err != nil || len(r.Nodes) == 0 {
		return nil, err
	}
	w := &ui.WorkersView{Stopped: r.Stopped, Running: r.Running, Pending: r.Pending}
	behind := false
	for _, n := range r.Nodes {
		w.Rows = append(w.Rows, ui.WorkerRow{Name: n.Name, Current: n.Current, State: n.State, Error: n.Error, Behind: n.Behind})
		behind = behind || n.Behind
	}
	if (behind || r.Stopped != "") && !r.Running && !r.Pending {
		w.Action, w.Button = ui.Base+"/update/workers", "Update workers"
		if r.Stopped != "" {
			w.Button = "Retry"
		}
	}
	return w, nil
}

// heldOf is the panel switch's line as the form draws it.
func heldOf(v comp.SettingsFormView) string {
	for _, r := range v.Rows {
		if r.Key == "panel_tailscale" && r.Sub != nil {
			return r.Sub.Text
		}
	}
	return ""
}

// nodeShellAsk is the form as stored (off) with the password dialog open. Only
// a password that was sent gets the refusal under it.
func (h *handler) nodeShellAsk(c *echo.Context, f url.Values, refused error) error {
	v, err := h.settings(c, "nodes", nil)
	if err != nil {
		return middleware.HTTPError(err)
	}
	msg := ""
	if f.Has("password") {
		msg, _ = render.Refused(refused)
	}
	slot := ui.NodeShellAsk(ui.Base+"/settings/nodes?node_shell=true", msg)
	return respond.HTML(c, http.StatusUnprocessableEntity, templ.Join(comp.SettingsForm(v), slot))
}

// formAnswer is the settings form again; the Domains form brings its stream with the line drawn,
// the Nodes form brings the node rows so their Shell buttons follow the switch.
func (h *handler) formAnswer(c *echo.Context, status int, form string, v comp.SettingsFormView) error {
	if form == "nodes" {
		rows, err := h.nodeRows(c)
		if err != nil {
			return middleware.HTTPError(err)
		}
		return respond.HTML(c, status, templ.Join(comp.SettingsForm(v), ui.NodeShellAsk("", ""), ui.NodeRows(rows, true)))
	}
	if form != "domains" {
		return respond.HTML(c, status, comp.SettingsForm(v))
	}
	return respond.HTML(c, status, templ.Join(comp.SettingsForm(v), ui.DomainsLive(stream.Mark(heldOf(v)), true)))
}

// domainsEvery is how often the Domains tab's stream re-reads the plan.
var domainsEvery = 2 * time.Second

// GET <base>/domains/live?was=<mark>: sends "tsheld" when the panel's tailnet
// DNS line (the connector's probe landed or went stale, the setting or the
// binding changed) moves from the page's mark, so the open Domains tab draws again.
func (h *handler) domainsLive(c *echo.Context) error {
	return stream.Watch(c, stream.Flips("tsheld", domainsEvery, c.QueryParam("was"), h.orch.TailscalePanelLine))
}
