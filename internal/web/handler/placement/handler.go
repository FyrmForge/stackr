// Package placement serves the Placement tab of an org, stack, env and tile
// (Runs on, Ingress, Exits), the env's pin change dialog and its progress.
// Every answer is the tab's fragment (#placement); the drawers load it.
// Placements are named, nodes are not: a member never sees a node name.
package placement

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/FyrmForge/hamr/pkg/htmx"
	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/api/stream/wire"
	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	ui "github.com/FyrmForge/stackr/internal/ui/placement"
	"github.com/FyrmForge/stackr/internal/web/render"
)

type handler struct{ orch *service.Orchestrator }

func NewHandler(orch *service.Orchestrator) *handler { return &handler{orch: orch} }

// level is one scope's paths and the verb that guards its reads. Every
// write is placement.write (owner), as on the API: a member may deploy, but
// moving an env or rerouting its traffic is the owner's call.
type level struct {
	path string
	read authz.Verb
}

const write authz.Verb = "placement.write"

var levels = []level{
	{"/:org/-/placement", "org.read"},
	{"/:org/:stack/-/placement", "org.read"},
	{"/:org/:stack/:env/-/placement", "org.read"},
	{"/:org/:stack/:env/-/tiles/:tile/placement", "tile.read"},
}

// Mount registers the tab on g. The env's move routes sit under its own path.
// A pin change that moves the env answers with the dialog; Move confirms it.
func (h *handler) Mount(g *echo.Group, a *middleware.Access) {
	for _, l := range levels {
		read, write := a.Require(l.read), a.Require(write)
		g.GET(l.path, h.Get, read)
		g.POST(l.path+"/pin", h.act("Saved.", h.pin), write)
		g.POST(l.path+"/ingress", h.act("Saved.", h.ingress), write)
		g.POST(l.path+"/exits", h.act("Saved.", h.reorder), write)
		g.POST(l.path+"/exits/add", h.act("Saved.", h.add), write)
		g.POST(l.path+"/exits/remove", h.act("Saved.", h.remove), write)
		g.POST(l.path+"/dnscheck", h.DNSCheck, write)
	}
	for _, l := range levels[:2] {
		stream.GET(g, l.path+"/move/events", wire.Move, h.MoveEvents, a.Require(l.read))
	}
	e := levels[2].path
	g.POST(e+"/move", h.Move, a.Require(write))
	g.POST(e+"/move/review", h.ReviewBackupMove, a.Require(write))
	g.POST(e+"/move/start", h.StartBackupMove, a.Require(write))
	g.POST(e+"/move/cancel", h.CancelBackupMove, a.Require(write))
	g.GET(e+"/move/repair-review", h.ReviewBackupMoveRepair, a.Require("env.move.recover"))
	g.POST(e+"/move/recover", h.RecoverBackupMove, a.Require("env.move.recover"))
	g.GET(e+"/move/status", h.Status, a.Require("org.read"))
	stream.GET(g, e+"/move/events", wire.Move, h.MoveEvents, a.Require("org.read"))
}

// kind and id of the scope the middleware resolved.
func scopeOf(c *echo.Context) (string, string) {
	s := middleware.ScopeOf(c)
	switch {
	case s.Tile != nil:
		return service.ScopeTile, s.Tile.ID
	case s.Env != nil:
		return service.ScopeEnv, s.Env.ID
	case s.Stack != nil:
		return service.ScopeStack, s.Stack.ID
	}
	return service.ScopeOrg, s.Org.ID
}

func envURL(s service.Scope) string {
	return "/" + s.Org.Slug + "/" + s.Stack.Slug
}

// base is the route all of this tab's actions hang off.
func base(c *echo.Context) string {
	s := middleware.ScopeOf(c)
	u := "/" + s.Org.Slug
	if s.Stack != nil {
		u += "/" + s.Stack.Slug
	}
	if s.Env != nil {
		u += "/" + s.Env.Slug
	}
	if s.Tile != nil {
		return u + "/-/tiles/" + s.Tile.Slug + "/placement"
	}
	return u + "/-/placement"
}

func can(c *echo.Context, v authz.Verb) bool {
	p := middleware.Principal(c)
	return p != nil && authz.Can(p.Access, v, authz.Resource{OrgID: middleware.ScopeOf(c).Org.ID}) == nil
}

// refused is the message of an error the viewer can act on.
func refused(err error) (string, bool) {
	var he *echo.HTTPError
	if errors.As(middleware.HTTPError(err), &he) && he.Code < 500 && he.Code != http.StatusNotFound {
		if he.Message != "" {
			return he.Message, true
		}
	}
	return "", false
}

// hint is a placement's fit, shown after its name in a select.
func hint(o service.PlacementOffer) string {
	var parts []string
	for _, t := range o.Tags {
		if t != "" {
			parts = append(parts, t)
		}
	}
	if o.Why != "" {
		parts = append(parts, o.Why)
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

// offers is the org's placement list, by name and in order.
func (h *handler) offers(c *echo.Context) (map[string]service.PlacementOffer, []service.PlacementOffer, error) {
	list, err := h.orch.OrgPlacements(c.Request().Context(), middleware.ScopeOf(c).Org.ID)
	if err != nil {
		return nil, nil, err
	}
	by := map[string]service.PlacementOffer{}
	for _, o := range list {
		by[o.Name] = o
	}
	return by, list, nil
}

func options(ns []service.PlacementNode, by map[string]service.PlacementOffer, keep func(service.PlacementNode) bool) []ui.Option {
	var out []ui.Option
	for _, n := range ns {
		if keep == nil || keep(n) {
			out = append(out, ui.Option{ID: n.ID, Name: n.Name, Hint: hint(by[n.Name])})
		}
	}
	return out
}

// build is the tab for the resolved scope.
func (h *handler) build(c *echo.Context) (ui.View, error) {
	ctx, s := c.Request().Context(), middleware.ScopeOf(c)
	kind, id := scopeOf(c)
	pv, err := h.orch.Placement(ctx, kind, id)
	if err != nil {
		return ui.View{}, err
	}
	by, list, err := h.offers(c)
	if err != nil {
		return ui.View{}, err
	}
	v := ui.View{
		Scope:       kind,
		RunsOn:      kind != service.ScopeTile,
		Nodes:       options(pv.Nodes, by, nil),
		Pin:         pv.Pin,
		PinFrom:     pv.PinFrom,
		Ingress:     pv.Ingress,
		IngressFrom: pv.IngressFrom,
		IngressOpts: options(pv.Nodes, by, func(n service.PlacementNode) bool { return n.Ingress }),
		Inherited:   pv.Inherited,
		ExitsFrom:   pv.ExitsFrom,
		Spare:       options(pv.Spare, by, nil),
		OwnListed:   pv.OwnListed,
		NoNet:       pv.NoNet,
		NoNetWhy:    pv.NoNetWhy,
		Live:        base(c),
	}
	if can(c, write) {
		v.Base = base(c)
	} else {
		v.Why = "Only an owner of this organization can change placement."
	}
	// a cron or function takes no inbound traffic: no ingress to pick
	v.NoIngress = s.Tile != nil && (s.Tile.Kind == "cron" || s.Tile.Kind == "function")
	if kind == service.ScopeOrg {
		for _, o := range list {
			v.Offers = append(v.Offers, ui.Offer{Name: o.Name, Tags: strings.Join(o.Tags, ", "), Public: o.Public, Online: o.Online, Usable: o.Usable, Why: o.Why})
		}
	}
	ps, err := h.orch.Placements(ctx)
	if err != nil {
		return v, err
	}
	gone := map[string]bool{}
	for _, p := range ps {
		gone[p.Name] = p.NodeForgotten
	}
	for _, r := range pv.Rungs {
		v.Rungs = append(v.Rungs, ui.Rung{NodeID: r.NodeID, Name: r.Name, State: r.State, Detail: r.Detail, Own: r.Own, Gone: gone[r.Name], Up: r.Up, Down: r.Down})
	}
	if kind == service.ScopeOrg || kind == service.ScopeStack {
		progress, err := h.orch.PinProgress(ctx, kind, id)
		if err != nil {
			return v, err
		}
		v.PinStream = base(c) + "/move/events?seen=" + progress.Revision
		v.PinMoving, v.PinAttention, v.PinFailed = progress.Moving, progress.Attention, progress.Failed
	}
	if kind == service.ScopeEnv {
		ms, err := h.orch.EnvMoveStatus(ctx, s.Env.ID)
		if err != nil {
			return v, err
		}
		v.EnvRun = &ui.EnvironmentRunView{
			Placement: pv.PinName, Progress: moveProgress(c, ms, middleware.Principal(c)),
		}
		if ms != nil {
			v.EnvRun.ProgressURL = envURL(s) + "?drawer=env:" + s.Env.ID + "&tab=moving"
		}
	}
	return v, nil
}

func (h *handler) show(c *echo.Context, status int, note, errMsg string) error {
	return h.showWith(c, status, note, errMsg, nil)
}

// showWith is show with the pin change dialog over the tab.
func (h *handler) showWith(c *echo.Context, status int, note, errMsg string, dialog *ui.MoveView) error {
	v, err := h.build(c)
	if err != nil {
		return middleware.HTTPError(err)
	}
	if v.PinMoving {
		note = ""
	}
	v.Note, v.Error = note, errMsg
	if dialog != nil {
		v.Move = ui.Move(*dialog)
	}
	return respond.HTML(c, status, ui.Placement(v))
}

// showIngressAsk is the tab with the ingress question open.
func (h *handler) showIngressAsk(c *echo.Context, d templ.Component) error {
	v, err := h.build(c)
	if err != nil {
		return middleware.HTTPError(err)
	}
	v.IngressAsk = d
	return respond.HTML(c, http.StatusOK, ui.Placement(v))
}

// moveView is the plans of a pin change as the dialog shows them, one per
// env it moves. Confirm posts the target placement and word, the scope's
// slug, to action; the service checks it.
func moveView(action, word, target string, ps []service.PlacementMovePlan, dns ui.DNSView) ui.MoveView {
	v := ui.MoveView{Action: action, Env: word, OK: true, DNS: dns, Idle: service.MovesIdle(ps)}
	for i, p := range ps {
		if i == 0 {
			v.From, v.To = p.From, p.To
		} else if p.From != v.From {
			v.From = "their placements"
		}
		v.OK = v.OK && p.OK
		v.Restore = v.Restore || p.Restore
		for _, e := range p.Envs {
			d := e.Storage
			if d == "" {
				d = count(e.Volumes, "volume")
			}
			if len(ps) > 1 {
				d = p.From + " → " + p.To + ", " + d
			}
			if e.Bytes >= 0 {
				d += ", " + service.HumanBytes(e.Bytes)
			}
			if len(ps) == 1 {
				v.Downtime = strings.TrimPrefix(e.Downtime, "about ")
			} else if e.Downtime != "" {
				d += ", " + e.Downtime
			}
			v.Envs = append(v.Envs, ui.MoveLine{Path: e.Path, Detail: d})
		}
		for _, k := range p.Checks {
			name := k.Name
			if len(ps) > 1 {
				name = p.Placement + ": " + name
			}
			v.Checks = append(v.Checks, ui.CheckLine{Name: name, Detail: k.Detail, OK: k.OK})
		}
	}
	vals := map[string]string{"placement": target, "confirm": word}
	if len(ps) > 0 && ps[0].Review != "" {
		vals["review"] = ps[0].Review
	}
	v.Vals = confirmVals(vals, dns)
	return v
}

// confirmVals is the JSON a confirm posts. With managed hosts in the list it
// also says the DNS question was asked, so an unticked repoint (the tick is
// absent from the post) can be told from a dialog that never offered it.
func confirmVals(m map[string]string, dns ui.DNSView) string {
	if len(dns.Managed) > 0 {
		m["dnsask"] = "yes"
	}
	vals, _ := json.Marshal(m)
	return string(vals)
}

// dnsView is the move's DNS list as the dialog shows it, each host looked up.
func (h *handler) dnsView(c *echo.Context, m service.DNSMove) ui.DNSView {
	m = h.orch.CheckDNS(c.Request().Context(), m)
	v := ui.DNSView{CheckAction: base(c) + "/dnscheck"}
	raw, _ := json.Marshal(m)
	vals, _ := json.Marshal(map[string]string{"dns": string(raw)})
	v.CheckVals = string(vals)
	row := func(h service.DNSHost) ui.DNSHost {
		o := ui.DNSHost{Host: h.Host, Old: strings.Join(h.Old, ", "), New: strings.Join(h.New, ", "), Now: strings.Join(h.Points, ", "), Err: h.Error, OK: h.OK}
		for _, r := range h.Records {
			o.Rows = append(o.Rows, ui.DNSRow{Type: r.Type, Name: r.Name, Value: r.Value})
		}
		return o
	}
	var names []string
	for _, x := range m.Hand {
		if x.Note != "" {
			v.Held = append(v.Held, ui.DNSHost{Host: x.Host, Note: x.Note})
			continue
		}
		v.Hand = append(v.Hand, row(x))
	}
	for _, x := range m.Managed {
		if x.Note != "" {
			v.Held = append(v.Held, ui.DNSHost{Host: x.Host, Note: x.Note})
			continue
		}
		v.Managed = append(v.Managed, row(x))
		if !slices.Contains(names, x.Connector) {
			names = append(names, x.Connector)
		}
	}
	slices.Sort(names)
	v.Connectors = strings.Join(names, ", ")
	return v
}

// keepCtx is the request's context; with the DNS question asked and its tick
// off, the move leaves managed records alone.
func keepCtx(c *echo.Context) context.Context {
	ctx := c.Request().Context()
	if c.FormValue("dnsask") != "" && c.FormValue("repoint") == "" {
		ctx = service.KeepDNS(ctx)
	}
	return ctx
}

// maxDNSCheck caps the hosts one Check again looks up.
const maxDNSCheck = 50

// DNSCheck is POST …/dnscheck (dns): look the list up again and answer the
// list's checked part.
func (h *handler) DNSCheck(c *echo.Context) error {
	var m service.DNSMove
	if err := json.Unmarshal([]byte(c.FormValue("dns")), &m); err != nil || len(m.Hand)+len(m.Managed) > maxDNSCheck {
		return middleware.HTTPError(errs.Invalidf("dns", "the list is not valid"))
	}
	return respond.HTML(c, http.StatusOK, ui.DNS(h.dnsView(c, m)))
}

func count(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}

// Get is the tab: the org drawer's Placement tab, a stack's or env's
// Settings Placement row, a tile's Settings Network row.
func (h *handler) Get(c *echo.Context) error {
	tab, open := "settings", "placement"
	switch kind, _ := scopeOf(c); kind {
	case service.ScopeOrg:
		tab, open = "placement", ""
	case service.ScopeTile:
		open = "network"
	}
	if ok, err := render.ToShellTab(c, drawerNode(c), tab, open); ok {
		return err
	}
	return h.show(c, http.StatusOK, "", "")
}

// drawerNode is the canvas node whose drawer holds the scope's tab: a
// tile's id, else "<kind>:<id>".
func drawerNode(c *echo.Context) string {
	kind, id := scopeOf(c)
	if kind == service.ScopeTile {
		return id
	}
	return kind + ":" + id
}

// act answers an action with the tab: a refusal shows over it (422).
func (h *handler) act(note string, do func(*echo.Context, string, string) error) echo.HandlerFunc {
	return func(c *echo.Context) error {
		kind, id := scopeOf(c)
		if err := do(c, kind, id); err != nil {
			var backup *service.BackupEnvMoveNeeded
			if errors.As(err, &backup) {
				return h.reviewBackupMove(c, service.BackupEnvMoveReview{EnvID: id, Placement: backup.Placement, Pin: true})
			}
			var mv *service.MoveNeeded
			if errors.As(err, &mv) {
				return h.moved(c, kind, mv)
			}
			var hm *service.IngressHostsMove
			if errors.As(err, &hm) {
				dns := h.dnsView(c, hm.DNS)
				vals := confirmVals(map[string]string{"placement": c.FormValue("placement"), "confirm": "yes"}, dns)
				d := ui.IngressHosts(ui.IngressHostsView{Action: base(c) + "/ingress", To: hm.To, Vals: vals, Hosts: hm.Hosts, DNS: dns})
				return h.showIngressAsk(c, d)
			}
			msg, ok := refused(err)
			if !ok {
				return middleware.HTTPError(err)
			}
			return h.show(c, http.StatusUnprocessableEntity, "", msg)
		}
		return h.show(c, http.StatusOK, note, "")
	}
}

// pin sets the scope's pin; with confirm (the scope's slug, from the move
// dialog) a pin that moves envs starts their moves.
func (h *handler) pin(c *echo.Context, kind, id string) error {
	_, err := h.orch.PinScope(service.WithPinMoveReview(keepCtx(c), c.FormValue("review")), middleware.Principal(c), kind, id, c.FormValue("placement"), c.FormValue("confirm"))
	return err
}

// ingress saves the scope's ingress pick; one that moves hosts to another
// proxy asks first (*service.IngressHostsMove), confirm=yes answers it.
func (h *handler) ingress(c *echo.Context, kind, id string) error {
	return h.orch.PickIngress(keepCtx(c), middleware.Principal(c), kind, id, c.FormValue("placement"), c.FormValue("confirm") == "yes")
}

func (h *handler) reorder(c *echo.Context, kind, id string) error {
	form, _ := c.FormValues()
	return h.orch.SetExits(c.Request().Context(), middleware.Principal(c), kind, id, form["ids"])
}

func (h *handler) add(c *echo.Context, kind, id string) error {
	return h.orch.ExitsAdd(c.Request().Context(), middleware.Principal(c), kind, id, c.FormValue("placement"))
}

func (h *handler) remove(c *echo.Context, kind, id string) error {
	return h.orch.ExitsRemove(c.Request().Context(), middleware.Principal(c), kind, id, c.FormValue("placement"))
}

// moved answers a pin change that moves envs with the plan of each and,
// when every check passes, the confirm. An env's confirm goes to its move
// route; an org's or stack's back to its pin route.
func (h *handler) moved(c *echo.Context, kind string, mv *service.MoveNeeded) error {
	s := middleware.ScopeOf(c)
	action, word := base(c)+"/pin", s.Org.Slug
	switch kind {
	case service.ScopeEnv:
		action, word = base(c)+"/move", s.Env.Slug
	case service.ScopeStack:
		word = s.Stack.Slug
	}
	var dns service.DNSMove
	for _, p := range mv.Plans {
		dns.Hand, dns.Managed = append(dns.Hand, p.DNS.Hand...), append(dns.Managed, p.DNS.Managed...)
	}
	v := moveView(action, word, c.FormValue("placement"), mv.Plans, h.dnsView(c, dns))
	return h.showWith(c, http.StatusOK, "", "", &v)
}

// Move is POST …/move (placement, confirm): queue the env's move and open
// the progress tab.
func (h *handler) Move(c *echo.Context) error {
	s := middleware.ScopeOf(c)
	jobs, err := h.orch.PinScope(keepCtx(c), middleware.Principal(c), service.ScopeEnv, s.Env.ID, c.FormValue("placement"), c.FormValue("confirm"))
	if err != nil {
		var backup *service.BackupEnvMoveNeeded
		if errors.As(err, &backup) {
			return h.reviewBackupMove(c, service.BackupEnvMoveReview{EnvID: s.Env.ID, Placement: backup.Placement, Pin: true})
		}
		msg, ok := refused(err)
		if !ok {
			return middleware.HTTPError(err)
		}
		return h.show(c, http.StatusUnprocessableEntity, "", msg)
	}
	if len(jobs) == 0 {
		return h.show(c, http.StatusOK, "Placement saved.", "")
	}
	c.Response().Header().Set("HX-Redirect", envURL(s)+"?drawer=env:"+s.Env.ID+"&tab=moving")
	return c.NoContent(http.StatusOK)
}

// GET <base>/move/status opens the move progress tab.
func (h *handler) Status(c *echo.Context) error {
	if id := c.QueryParam("move_id"); id != "" && !htmx.IsHTMX(c.Request()) {
		s := middleware.ScopeOf(c)
		return respond.Redirect(c, render.MoveProgressURL(envURL(s), s.Env.ID, id))
	}
	if ok, err := render.ToShellTab(c, drawerNode(c), "moving", ""); ok {
		return err
	}
	return h.showProgress(c, http.StatusOK, "")
}
