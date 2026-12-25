// Package cluster serves the Cluster map (lane U2): /-/cluster, the admin's
// canvas of nodes, networks, tunnels, public arrows and backups. It is the
// same canvas as the org, stack and env graphs (pan, zoom, notes); networks
// and nodes are placed from the service's facts and stay where an admin
// drops them.
// Under "/-/cluster" it keeps the canvas's own helper routes ("/-/notes",
// "/-/positions", "/-/reset") and "/map", the timer's refresh.
package cluster

import (
	"context"
	"hash/fnv"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/api/stream/wire"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/ui/cluster"
	"github.com/FyrmForge/stackr/internal/ui/components"
	adminui "github.com/FyrmForge/stackr/internal/ui/drawer/admin"
	ui "github.com/FyrmForge/stackr/internal/ui/graph"
	"github.com/FyrmForge/stackr/internal/web/render"
)

type handler struct{ orch *service.Orchestrator }

func NewHandler(orch *service.Orchestrator) *handler { return &handler{orch: orch} }

// Mount registers the page and its helper routes. Only an admin may manage
// nodes, so only an admin sees the map.
func (h *handler) Mount(g *echo.Group, a *middleware.Access) {
	admin := a.Require("node.manage")
	g.GET(cluster.Base, h.Page, a.LoginFirst(), admin)
	g.GET(cluster.Base+"/map", h.Map, admin)
	stream.GET(g, cluster.Base+"/events", wire.Cluster, h.Events, admin)
	g.GET(cluster.Base+"/internet", h.Internet, admin)
	g.GET(cluster.Base+"/tunnel", h.Tunnel, admin)
	stream.GET(g, cluster.Base+"/tunnel/events", wire.Metrics, h.TunnelEvents, admin)
	g.POST(cluster.Base+"/-/positions", h.Positions, admin)
	g.POST(cluster.Base+"/-/reset", h.Reset, admin)
	g.POST(cluster.Base+"/-/notes", h.Notes, admin)
	g.POST(cluster.Base+"/-/notes/delete", h.DeleteNote, admin)
}

// Every is how often the page's stream rebuilds the map (it was the timer's
// 3 seconds).
var Every = 3 * time.Second

// view is the map and its window; the viewer's ?rel= opens it.
func (h *handler) view(c *echo.Context) (ui.View, cluster.Map, error) {
	ctx := c.Request().Context()
	v, m, err := h.mapView(ctx)
	if err != nil {
		return v, m, err
	}
	n, err := sig(ctx, v)
	if err != nil {
		return v, m, err
	}
	v.Events = cluster.Base + "/events?n=" + n
	v.Releases = h.window(ctx)
	v.Releases.Open = c.QueryParam("rel") == "1"
	return v, m, nil
}

// window is the releases window of the cluster chart: the server file's
// plans, each row a summary in place of a number.
func (h *handler) window(ctx context.Context) *components.RelWindow {
	w := &components.RelWindow{Title: "Server config", All: "/-/releases?scope=" + service.ScopeServer, Retry: cluster.Base + "?rel=1"}
	win, err := h.orch.ServerReleaseWindow(ctx)
	if err != nil {
		w.Err = true
		return w
	}
	href := adminui.Href("config")
	w.Waiting, w.Failed = win.Waiting, win.Failed
	for _, r := range win.Rows {
		w.Rows = append(w.Rows, render.RelPlanRow(r, "server config", href, false))
	}
	w.Note = components.RelNote{Text: "No config plans yet."}
	if !win.Bound {
		w.Note = components.RelNote{Text: "No config file is bound.", Link: "Bind a repository", Href: href}
	}
	return w
}

// mapView is the canvas without its window.
func (h *handler) mapView(ctx context.Context) (ui.View, cluster.Map, error) {
	cm, err := h.orch.ClusterMap(ctx)
	if err != nil {
		return ui.View{}, cluster.Map{}, err
	}
	as, err := h.orch.Annotations(ctx, service.ClusterScope)
	if err != nil {
		return ui.View{}, cluster.Map{}, err
	}
	m := mapMap(cm)
	placed, err := h.orch.ClusterPositions(ctx)
	if err != nil {
		return ui.View{}, cluster.Map{}, err
	}
	m.Placed = map[string][2]int{}
	for id, p := range placed {
		m.Placed[id] = [2]int{p.X, p.Y}
	}
	var notes []ui.Note
	for _, a := range as {
		notes = append(notes, ui.Note{ID: a.ID, Kind: a.Kind, Text: a.Text, X: a.X, Y: a.Y, W: a.W, H: a.H})
	}
	create := []ui.Create{{Label: "+ Add node", URL: cluster.AddNodeURL}}
	return cluster.Build(m, cluster.Base, notes, create), m, nil
}

// GET /-/cluster/events?n=<sig>: the page's stream, as a canvas has one.
// "graph" with the whole map when it moves away from the one the page drew
// (n), "releases" with the window's rows and counts when they change.
func (h *handler) Events(c *echo.Context) error {
	drawn, sent := c.QueryParam("n"), ""
	var last time.Time
	var keep components.RelKeeper // a failed read of the window keeps its last counts
	return stream.Watch(c, func(ctx context.Context) ([]stream.Msg, error) {
		if time.Since(last) < Every {
			return nil, nil
		}
		last = time.Now()
		v, _, err := h.mapView(ctx)
		if err != nil {
			return nil, err
		}
		if sig, err := sig(ctx, v); err != nil {
			return nil, err
		} else if sig != drawn {
			drawn = sig
			v.Releases = keep.Hold(h.window(ctx), last)
			body, err := render.Event(ctx, ui.Canvas(v)) // the window is in it: main.js puts its open state back
			return []stream.Msg{{Name: "graph", Body: body}}, err
		}
		body, err := render.Event(ctx, components.RelUpdate(*keep.Hold(h.window(ctx), last)))
		if err != nil || string(body) == sent {
			return nil, err
		}
		sent = string(body)
		return []stream.Msg{{Name: "releases", Body: body}}, nil
	})
}

// sig names what the map draws, the window apart: the page tells the stream
// what it drew, so the stream says only what moved.
func sig(ctx context.Context, v ui.View) (string, error) {
	var b strings.Builder
	if err := ui.Canvas(v).Render(ctx, &b); err != nil {
		return "", err
	}
	f := fnv.New64a()
	_, _ = f.Write([]byte(b.String()))
	return strconv.FormatUint(f.Sum64(), 36), nil
}

// GET /-/cluster. A fresh load of ?drawer=node:<id>&tab= comes with that
// node's drawer open (lane U1 serves it at cluster.NodeDrawer).
func (h *handler) Page(c *echo.Context) error {
	v, m, err := h.view(c)
	if err != nil {
		return middleware.HTTPError(err)
	}
	var drawer templ.Component
	d := c.QueryParam("drawer")
	if id, ok := strings.CutPrefix(d, "node:"); ok && id != "" {
		drawer = components.DrawerLoad(cluster.NodeDrawer(id, c.QueryParam("tab")))
	} else if from, ok := strings.CutPrefix(d, "internet:"); ok && from != "" {
		drawer = components.DrawerLoad(cluster.InternetDrawer(from))
	} else if pair, ok := strings.CutPrefix(d, "tunnel:"); ok {
		if a, b, ok := strings.Cut(pair, ":"); ok && a != "" && b != "" {
			drawer = components.DrawerLoad(cluster.TunnelDrawer(a, b))
		}
	}
	return render.PageBar(c, http.StatusOK, "Cluster", cluster.Subtitle(m), cluster.Page(v, m), ui.Actions(v.Create), drawer)
}

// GET /-/cluster/map: the canvas alone, for the timer's swap into #graph.
func (h *handler) Map(c *echo.Context) error {
	v, _, err := h.view(c)
	if err != nil {
		return middleware.HTTPError(err)
	}
	return respond.HTML(c, http.StatusOK, ui.Canvas(v))
}

// GET /-/cluster/internet?from=node:<id>|nat:<net>: what comes in and goes
// out at that internet card.
func (h *handler) Internet(c *echo.Context) error {
	_, m, err := h.view(c)
	if err != nil {
		return middleware.HTTPError(err)
	}
	from := c.QueryParam("from")
	info, ok := cluster.Internet(m, from)
	if !ok {
		return echo.NewHTTPError(http.StatusNotFound, "no such internet card")
	}
	f := components.DrawerView{Node: "internet:" + from, Title: "Internet", Kind: info.Name, Base: cluster.InternetDrawer(from)}
	return respond.HTML(c, http.StatusOK, components.Drawer(f, cluster.InternetBody(info)))
}

// GET /-/cluster/tunnel?a=&b=: one node pair's tunnel, read from the map's
// pairs (routed ones included) so a pair with no line still has a page.
func (h *handler) Tunnel(c *echo.Context) error {
	cm, err := h.orch.ClusterMap(c.Request().Context())
	if err != nil {
		return middleware.HTTPError(err)
	}
	a, b := c.QueryParam("a"), c.QueryParam("b")
	r := components.MetricRange(c.QueryParam("range"))
	in := service.MetricsIn{}
	in.Range, _ = time.ParseDuration(r)
	s, err := h.orch.LinkMetrics(c.Request().Context(), a, b, in)
	if err != nil {
		return middleware.HTTPError(err)
	}
	mv := render.MetricsLive(h.orch, s, r, cluster.TunnelDrawer(a, b), cluster.TunnelEvents(a, b))
	d, ok := tunnelDrawer(cm, a, b, mv)
	if !ok {
		return echo.NewHTTPError(http.StatusNotFound, "no such tunnel")
	}
	return respond.HTML(c, http.StatusOK, d)
}

// GET /-/cluster/tunnel/events?a=&b=: the tunnel drawer's new ping points.
func (h *handler) TunnelEvents(c *echo.Context) error {
	s, err := h.orch.LinkScope(c.Request().Context(), c.QueryParam("a"), c.QueryParam("b"))
	if err != nil {
		return middleware.HTTPError(err)
	}
	return render.MetricsEvents(c, h.orch, s)
}

// tunnelDrawer finds the pair in the map's Pairs, else its Links.
func tunnelDrawer(cm service.ClusterMap, a, b string, mv components.MetricsView) (templ.Component, bool) {
	for _, ls := range [][]service.ClusterLink{cm.Pairs, cm.Links} {
		for _, l := range ls {
			if l.A == a && l.B == b || l.A == b && l.B == a {
				m, ul := mapMap(cm), mapLink(l)
				f := components.DrawerView{Node: "tunnel:" + a + ":" + b, Title: cluster.TunnelNames(m, ul), Kind: "tunnel", Base: cluster.TunnelDrawer(a, b)}
				return components.Drawer(f, cluster.TunnelBody(m, ul, mv)), true
			}
		}
	}
	return nil, false
}

// POST …/-/positions (node_id, x, y): a note, node, NAT, internet or backup
// card, or a network box, saves where it was dropped.
func (h *handler) Positions(c *echo.Context) error {
	id := c.FormValue("node_id")
	x, errX := strconv.Atoi(c.FormValue("x"))
	y, errY := strconv.Atoi(c.FormValue("y"))
	if errX != nil || errY != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "x and y are whole numbers")
	}
	if strings.HasPrefix(id, "net:") {
		if err := h.orch.PlaceCluster(c.Request().Context(), id, service.Point{X: x, Y: y}); err != nil {
			return middleware.HTTPError(err)
		}
		// A hand-set size (w, h) is kept too.
		w, errW := strconv.Atoi(c.FormValue("w"))
		hh, errH := strconv.Atoi(c.FormValue("h"))
		if errW != nil || errH != nil || w <= 0 || hh <= 0 {
			return c.NoContent(http.StatusNoContent)
		}
		if err := h.orch.PlaceCluster(c.Request().Context(), "size:"+id, service.Point{X: w, Y: hh}); err != nil {
			return middleware.HTTPError(err)
		}
		return c.NoContent(http.StatusNoContent)
	}
	if !strings.HasPrefix(id, "note:") && !cluster.Movable(id) {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "this card does not move")
	}
	if err := h.orch.PlaceCluster(c.Request().Context(), id, service.Point{X: x, Y: y}); err != nil {
		return middleware.HTTPError(err)
	}
	return c.NoContent(http.StatusNoContent)
}

// POST …/-/reset: every network and node back to its computed place.
func (h *handler) Reset(c *echo.Context) error {
	if err := h.orch.ResetPositions(c.Request().Context(), service.ClusterScope); err != nil {
		return middleware.HTTPError(err)
	}
	return h.Map(c)
}

// POST …/-/notes (id?, kind, text, x, y, w, h): create or save a note or
// box; an emptied note is deleted. Answers the canvas.
func (h *handler) Notes(c *echo.Context) error {
	var n [4]int
	for i, k := range []string{"x", "y", "w", "h"} {
		if v := c.FormValue(k); v != "" {
			var err error
			if n[i], err = strconv.Atoi(v); err != nil {
				return echo.NewHTTPError(http.StatusBadRequest, k+" is a whole number")
			}
		}
	}
	a := service.Annotation{
		ID: c.FormValue("id"), Kind: c.FormValue("kind"), Text: c.FormValue("text"),
		X: n[0], Y: n[1], W: n[2], H: n[3],
	}
	if _, _, err := h.orch.SetAnnotation(c.Request().Context(), service.ClusterScope, a); err != nil {
		return middleware.HTTPError(err)
	}
	return h.Map(c)
}

// POST …/-/notes/delete (id).
func (h *handler) DeleteNote(c *echo.Context) error {
	if err := h.orch.DeleteAnnotation(c.Request().Context(), service.ClusterScope, c.FormValue("id")); err != nil {
		return middleware.HTTPError(err)
	}
	return h.Map(c)
}

// mapMap is the service's facts as the page draws them.
func mapMap(cm service.ClusterMap) cluster.Map {
	var m cluster.Map
	for _, n := range cm.Nodes {
		u := cluster.Node{
			ID: n.ID, Name: n.Name, Role: n.Role, Status: n.Status, Docker: n.Docker, Arch: n.Arch, Net: n.Net,
			Tags: n.Tags, Public: n.Public, Domains: n.Domains, DomainEnvs: n.DomainEnvs, ExitOwn: n.ExitOwn, ExitOthers: n.ExitOthers, NoForward: n.NoForward, ReachedVia: n.ReachedVia, ViaDown: n.ViaDown,
		}
		for _, w := range n.Warnings {
			u.Warnings = append(u.Warnings, cluster.Warning{Kind: w.Kind, Label: w.Label, Detail: w.Detail, Critical: w.Severity == service.SevCritical})
		}
		if label, ok := render.ProxyNote(n.Proxy); ok {
			u.Warnings = append(u.Warnings, cluster.Warning{Kind: "proxy", Label: label, Detail: n.Proxy.Reason})
		}
		for _, e := range n.Envs {
			u.Envs = append(u.Envs, cluster.Env{Name: e.Path, Href: e.Href, Health: e.Health})
		}
		m.Nodes = append(m.Nodes, u)
	}
	for _, n := range cm.Networks {
		m.Nets = append(m.Nets, cluster.Net{ID: n.ID, CIDR: n.CIDR, Nodes: n.Nodes, Router: n.Router, Forward: n.Forward, Unsure: n.Unsure, Public: n.Public})
	}
	for _, l := range cm.Links {
		m.Links = append(m.Links, mapLink(l))
	}
	for _, e := range cm.Egress {
		m.Egress = append(m.Egress, cluster.Egress{From: e.From, To: e.To, Envs: e.Envs})
	}
	for _, b := range cm.Backups {
		m.Backups = append(m.Backups, cluster.Backup{ID: b.ID, Name: b.Name, Nodes: b.Nodes, Addr: b.Addr})
	}
	return m
}

func mapLink(l service.ClusterLink) cluster.Link {
	u := cluster.Link{A: l.A, B: l.B, Kind: l.Kind, MS: l.MS, Via: l.Via, Down: l.Down}
	for i, e := range l.Ends {
		u.Ends[i] = cluster.End{Dials: e.Dials, Endpoint: e.Endpoint, SeenFrom: e.SeenFrom, Handshake: e.Handshake, Rx: e.Rx, Tx: e.Tx}
	}
	return u
}
