// Package tile serves the tile drawer: GET a tab (?tab=), POST an action
// (one verb, then the tab it belongs to again), and the drawer's log
// stream (a replica's or a run's).
package tile

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	hamrmw "github.com/FyrmForge/hamr/pkg/middleware"
	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/api/stream/wire"
	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/ui/access"
	clusterui "github.com/FyrmForge/stackr/internal/ui/cluster"
	comp "github.com/FyrmForge/stackr/internal/ui/components"
	ui "github.com/FyrmForge/stackr/internal/ui/drawer/tile"
	"github.com/FyrmForge/stackr/internal/web/connpanel"
	"github.com/FyrmForge/stackr/internal/web/render"
)

type handler struct{ orch *service.Orchestrator }

func NewHandler(orch *service.Orchestrator) *handler { return &handler{orch: orch} }

// Mount registers the drawer on g; every path is under /:org/:stack/:env.
func (h *handler) Mount(g *echo.Group, a *middleware.Access) {
	d := "/:org/:stack/:env/-/tiles/:tile"
	require := a.Require
	read, write := require("tile.read"), require("tile.write")
	g.GET(d, h.Drawer, read)
	g.GET(d+"/logs/stream", h.LogStream, read)
	stream.GET(g, d+"/live", wire.Drawer, h.Live, read)
	g.GET(d+"/refs", h.Refs, read)
	stream.GET(g, d+"/metrics/events", wire.Metrics, h.MetricsEvents, read)
	for verb, f := range map[string]func(context.Context, string) (service.Job, error){
		"deploy":  h.orch.Deploy,
		"rebuild": h.orch.RebuildTile,
		"restart": h.orch.RestartTile,
		"stop":    h.orch.StopTile,
		"start":   h.orch.StartTile,
	} {
		g.POST(d+"/"+verb, h.tileJob(verb, f), write)
	}
	g.POST(d+"/delete", h.Delete, write)
	g.POST(d+"/jobs/:job/cancel", h.CancelJob, require("deployment.cancel"))
	g.POST(d+"/run", h.Run, write)
	g.POST(d+"/pause", h.Pause, write)
	g.POST(d+"/runs/:run/stop", h.StopRun, write)
	g.POST(d+"/domains", h.AttachDomain, require("domain.write"))
	g.POST(d+"/domains/:domain/detach", h.DetachDomain, require("domain.write"))
	g.POST(d+"/domains/:domain/recheck", h.RecheckCert, require("domain.write"))
	g.POST(d+"/domains/:domain/raw", h.SetRawCaddy, require("proxy.admin"))
	g.POST(d+"/domains/:domain/access", h.SetDomainAccess, require("domain.write"))
	g.POST(d+"/domains/:domain/tile-ingress", h.SetDomainTileIngress, require("domain.write"))
	g.POST(d+"/domains/:domain/records", h.AddRecord, require("domain.write"))
	g.POST(d+"/domains/:domain/records/remove", h.RemoveRecord, require("domain.write"))
	g.POST(d+"/ports/access", h.SetPortAccess, write)
	g.POST(d+"/env", h.SetEnv, write)
	g.POST(d+"/access", h.SetAccess, write)
	g.POST(d+"/settings", h.SetSettings, write)
	g.POST(d+"/rename", h.Rename, write)
	g.POST(d+"/image/check", h.CheckImage, write)
}

func tileOf(c *echo.Context) *service.Tile {
	return middleware.ScopeOf(c).Tile
}

func base(c *echo.Context) string {
	return render.EnvURL(c) + "/-/tiles/" + tileOf(c).Slug
}

// canShell is whether the viewer may open a shell: the verb the terminal
// endpoint itself needs.
func canShell(c *echo.Context, s service.Scope) bool {
	p := middleware.Principal(c)
	return p != nil && authz.Can(p.Access, "tile.write", authz.Resource{OrgID: s.Org.ID}) == nil
}

// can is whether the viewer holds verb in this org.
func can(c *echo.Context, verb string) bool {
	p := middleware.Principal(c)
	return p != nil && authz.Can(p.Access, authz.Verb(verb), authz.Resource{OrgID: middleware.ScopeOf(c).Org.ID}) == nil
}

// head is what every answer's header reads, once per request.
type head struct {
	status service.TileStatus
	image  service.ImageState // a pulled tile's watch; zero otherwise
}

// typed is a refused domain add, drawn over the stored row.
type typed struct {
	replace *ui.ReplaceOffer  // the Settings tab asks "Replace it"
	noIP    *ui.NoIPRefusal   // the ingress node has no public IP
	kept    map[string]string // a refused add's form, drawn again
	ask     *comp.AskView     // the add waits for its yes (flips an address)
	access  *accessStage      // a domain's open "Who can reach it" editor
	ports   *accessStage      // the open "Allowed sources" editor
	ingress *ingressStage     // a domain's open "Tile ingress" editor
}

// ingressStage is a refused "Tile ingress" save: the editor stays open with why.
type ingressStage struct {
	id, err string
	picked  string // the radio the person chose, not the stored one
	ask     *comp.AskView
}

// accessStage is what the editor of one domain holds: the form as it stands
// (an address added or removed, or a refused save), drawn over the stored row.
type accessStage struct {
	id, through, mode, err string
	addrs                  []string
}

// view is the drawer frame for tab: v0's header (status, source, where it
// runs, the image strip) over the tab the kind has.
func (h *handler) view(c *echo.Context, tab string) (ui.View, head, error) {
	ctx, s := c.Request().Context(), middleware.ScopeOf(c)
	t := s.Tile
	st, err := h.orch.TileStatus(ctx, t.ID)
	if err != nil {
		return ui.View{}, head{}, err
	}
	v := ui.View{
		Node:     t.ID,
		Name:     t.Name,
		Kind:     t.Kind,
		Source:   source(*t),
		Base:     base(c),
		Tab:      ui.Tab(t.Kind, tab, canShell(c, s), !can(c, "tile.write")),
		Terminal: canShell(c, s),
		ReadOnly: !can(c, "tile.write"),
		Status:   st.Word,
		Held:     h.orch.HeldCount(t.ID),
		Stopped:  st.Word == "stopped",
		Paused:   t.Paused,
		Rebuild:  service.Rebuildable(*t),
		Location: s.Stack.Name + " / " + s.Env.Name,
		EnvColor: s.Env.Color,
		Live:     base(c) + "/live",

		OutsideFile: h.orch.TileOutsideStackFile(ctx, *t),
	}
	hd := head{status: st}
	if !pulls(*t) {
		return v, hd, nil
	}
	if hd.image, err = h.orch.TileImage(ctx, t.ID); err != nil {
		return v, hd, err
	}
	if hd.image.Newer {
		v.NewDigest = hd.image.LastDigest
		v.AutoUpdate = t.UpdatePolicy == "auto"
	}
	return v, hd, nil
}

// GET …/-/tiles/:tile?tab=
func (h *handler) Drawer(c *echo.Context) error {
	if ok, err := render.ToShell(c, tileOf(c).ID); ok {
		return err
	}
	v, hd, err := h.view(c, c.QueryParam("tab"))
	if err != nil {
		return middleware.HTTPError(err)
	}
	return h.show(c, http.StatusOK, v, hd, nil)
}

// show renders v's tab: each case is one read verb and its view.
func (h *handler) show(c *echo.Context, status int, v ui.View, hd head, ty *typed) error {
	ctx, t := c.Request().Context(), tileOf(c)
	var body templ.Component
	switch v.Tab {
	case "status":
		sv, err := h.statusOf(ctx, c, render.EnvURL(c), v.Base, *t, hd.status)
		if err != nil {
			return middleware.HTTPError(err)
		}
		body = ui.Status(v, sv)
	case "logs":
		last := ""
		if runKind(t.Kind) {
			rs, err := h.orch.Runs(ctx, t.ID, 1)
			if err != nil {
				return middleware.HTTPError(err)
			}
			if len(rs) > 0 {
				last = rs[0].ID
			}
		}
		lv := logsView(c, v.Base, *t, hd.status, last)
		if h.orch.LogsOn() {
			lv.History = render.EnvURL(c) + "/-/logs?from=tile&tile=" + url.QueryEscape(t.Slug)
		}
		body = ui.Logs(v, lv)
	case "terminal":
		body = ui.Terminal(v, terminalView(c, hd.status))
	case "metrics":
		r := comp.MetricRange(c.QueryParam("range"))
		in := service.MetricsIn{}
		in.Range, _ = time.ParseDuration(r)
		m, err := h.orch.TileMetrics(ctx, t.ID, in)
		if err != nil {
			return middleware.HTTPError(err)
		}
		ds, err := h.orch.Domains(ctx, t.ID)
		if err != nil {
			return middleware.HTTPError(err)
		}
		v.Domained = len(ds) > 0
		body = ui.Metrics(v, render.MetricsLive(h.orch, m, r, v.Base+"?tab=metrics", v.Base+"/metrics/events"))
	case "settings":
		sv, err := h.settings(c, *t, hd)
		if err != nil {
			return middleware.HTTPError(err)
		}
		if ty != nil {
			ty.ports.drawPorts(sv.Ports)
			if sv.Domains != nil {
				sv.Domains.Replace, sv.Domains.NoIP, sv.Domains.Kept, sv.Domains.Ask = ty.replace, ty.noIP, ty.kept, ty.ask
				ty.access.draw(sv.Domains.Rows)
				ty.ingress.draw(sv.Domains.Rows)
			}
		}
		body = ui.Settings(v, sv)
	case "jobs":
		js, err := h.orch.TileJobs(ctx, []string{t.ID}, 20)
		if err != nil {
			return middleware.HTTPError(err)
		}
		cancel := ""
		if can(c, "deployment.cancel") {
			cancel = v.Base
		}
		body = ui.Jobs(v, jobsView(v.Base, t.Slug, cancel, can(c, "tile.write"), js))
	case "runs":
		rs, err := h.orch.Runs(ctx, t.ID, 20)
		if err != nil {
			return middleware.HTTPError(err)
		}
		body = ui.Runs(v, runsView(v.Base, hd.status, rs))
	}
	return respond.HTML(c, status, ui.Drawer(v, body))
}

// statusOf is the Status tab's data: the status and last job, the URLs, the
// ports and the elevated access, read fresh. The tab and its stream both
// draw from it.
func (h *handler) statusOf(ctx context.Context, c *echo.Context, env, base string, t service.Tile, st service.TileStatus) (ui.StatusView, error) {
	ds, err := h.orch.Domains(ctx, t.ID)
	if err != nil {
		return ui.StatusView{}, err
	}
	sv := statusView(env, t, st, ds)
	g, err := h.orch.HostGrantOf(ctx, t)
	if err != nil {
		return sv, err
	}
	sv.Access = access.ForTile(g.Lines, g.Pending, t.Slug)
	closed, err := h.closedOf(c, t)
	if err != nil {
		return sv, err
	}
	moves, err := h.orch.HostMoves(ctx)
	if err != nil {
		return sv, err
	}
	for i := range sv.URLs {
		sv.URLs[i].Closed = closed[sv.URLs[i].Host+sv.URLs[i].Path]
		sv.URLs[i].Move = moves[strings.TrimSuffix(strings.ToLower(sv.URLs[i].Host), ".")].Text
	}
	if sv.Job != nil {
		sv.Job.Refresh = base + "?tab=status"
	}
	return sv, nil
}

// GET …/-/tiles/:tile/metrics/events: the Metrics tab's new points
// (tile.read, as the tab).
func (h *handler) MetricsEvents(c *echo.Context) error {
	s, err := h.orch.TileScope(c.Request().Context(), tileOf(c).ID)
	if err != nil {
		return middleware.HTTPError(err)
	}
	return render.MetricsEvents(c, h.orch, s)
}

// settings is the Settings tab: the rows over the stored tile, the limits
// it inherits, its variables, database access, volumes and ingress, the
// domains of a kind with an endpoint, a pulled image's watch. ?open= (or
// a row action's) is the row open.
func (h *handler) settings(c *echo.Context, t service.Tile, hd head) (ui.SettingsView, error) {
	ctx, s := c.Request().Context(), middleware.ScopeOf(c)
	sv := settingsView(t)
	sv.Open = c.FormValue("open")
	sv.ConfigRepo = s.Stack.ConfigRepo != ""
	var err error
	if sv.RenameCuts, err = h.orch.RenameCutsSite(ctx, t); err != nil {
		return sv, err
	}
	sv.Env = envView(t.EnvJSON)
	sv.Env.Raw = c.FormValue("raw") == "1"
	sv.Env.Refs = base(c) + "/refs"
	sv.Refs = sv.Env.Refs
	if t.ContainerPort == 0 && sv.Has("port") {
		for _, p := range h.orch.TileExposed(ctx, t) {
			if n, proto, _ := strings.Cut(p, "/"); proto != "udp" {
				sv.Exposed = n
				break
			}
		}
	}
	server, err := h.orch.SettingDefaults(ctx)
	if err != nil {
		return sv, err
	}
	if err := inherit(&sv, []rung{{"env", s.Env.Settings}, {"stack", s.Stack.Settings}, {"org", s.Org.Settings}, {"server", server.JSON()}}); err != nil {
		return sv, err
	}
	if sv.Access, err = h.access(c, t); err != nil {
		return sv, err
	}
	vs, err := h.orch.TileVolumes(ctx, t.ID)
	if err != nil {
		return sv, err
	}
	sv.Volumes = volumeRows(render.EnvURL(c), vs)
	for i, x := range vs {
		sv.Volumes[i].OnDisk = h.orch.VolumeOnDisk(ctx, x)
	}
	if sv.Has("volumes") {
		declared, err := h.orch.MountableVolumes(ctx, t.EnvironmentID)
		if err != nil {
			return sv, err
		}
		// a save just posted shows as typed: refused, it was not stored
		f, _ := c.FormValues()
		switch post := c.Request().Method == http.MethodPost; {
		// (a saved post was stored: it shows as stored, its new volume now a real one)
		case post && f.Has("mount_path") && f.Get("volumes") != t.Volumes:
			sv.Mounts = typedMounts(f)
		case post && f.Has("volumes"):
			sv.Mounts = mountRows(f.Get("volumes"))
		default:
			sv.Mounts = mountRows(t.Volumes)
		}
		sv.Mounts.Declared = declared
		if ss, err := h.orch.Shares(ctx, s.Org.ID); err == nil {
			for _, x := range ss {
				sv.Mounts.Shares = append(sv.Mounts.Shares, x.Slug)
			}
		}
		sv.Mounts.Host = middleware.Principal(c) != nil && middleware.Principal(c).Access.Admin
		sv.Mounts.Managed = s.Stack.ConfigRepo != ""
		sv.Mounts.Declare = render.EnvURL(c) + "?drawer=env:" + t.EnvironmentID + "&tab=settings&open=volumes"
	}
	if sv.Has("published_allow") && sv.Vals["published_ports"] != "" && !t.HostNetwork {
		sv.Ports = portsView(t, h.orch.PortSourcesProblem(ctx, t.ID))
		if can(c, "tile.write") {
			sv.Ports.Edit = base(c) + "/ports/access?open=host"
		}
	}
	if sv.Has("internet") {
		inh := cmp.Or(sv.Inherit["internet"], "open")
		in := &ui.InternetView{Own: t.Internet, Eff: cmp.Or(t.Internet, inh), Inherit: inh, From: sv.From["internet"]}
		if can(c, "tile.write") {
			in.Edit = base(c) + "/settings?open=host"
			in.NoOpen = h.orch.InternetOpenLocked(ctx, t)
		}
		sv.Internet = in
	}
	pv, err := h.orch.Placement(ctx, service.ScopeTile, t.ID)
	if err != nil {
		return sv, err
	}
	sv.Placement = base(c) + "/placement"
	sv.OwnExits = !pv.Inherited && len(pv.Rungs) > 0
	sv.PlacementSet = sv.OwnExits || pv.Ingress != ""
	if !runKind(t.Kind) {
		sv.Ingress = ingressWord(pv.IngressName, pv.Ingress, pv.IngressFrom)
		if sv.Domains, err = h.domainsView(c, t); err != nil {
			return sv, err
		}
	}
	if pulls(t) {
		iv := imageView(t, hd.image)
		sv.Image = &iv
	}
	return sv, nil
}

// domainsView is the Settings tab's domain list and the add form's lists.
func (h *handler) domainsView(c *echo.Context, t service.Tile) (*ui.DomainsView, error) {
	ctx := c.Request().Context()
	managed, err := h.orch.TileDNSDomains(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	auto, err := h.orch.TileAutoHost(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	rows, err := h.domainRowsOf(c, t)
	if err != nil {
		return nil, err
	}
	refs, err := h.gateRefs(c, t.EnvironmentID)
	if err != nil {
		return nil, err
	}
	dv := &ui.DomainsView{Refs: base(c) + "/refs?for=domain", GateRefs: refs, Rows: rows, Admin: isAdmin(c), Managed: managed, AutoHost: auto}
	if t.ContainerPort != 0 {
		dv.Port = strconv.Itoa(t.ContainerPort)
	}
	return dv, nil
}

func isAdmin(c *echo.Context) bool {
	p := middleware.Principal(c)
	return p != nil && p.Access.Admin
}

// closedOf is what the viewer sees of the tile's closed addresses, by address:
// the proxy's own sentence, or once a request for this very address waits, who
// has to act. The service says which state each address is in and what is
// offered; a server admin who may write the tile gets the way (Review, or the
// drawer's Deploy).
func (h *handler) closedOf(c *echo.Context, t service.Tile) (map[string]*ui.Closed, error) {
	held, err := h.orch.HeldAddresses(c.Request().Context(), t)
	if err != nil {
		return nil, err
	}
	out := map[string]*ui.Closed{}
	admin := isAdmin(c) && can(c, "tile.write")
	for _, a := range held {
		x := &ui.Closed{Text: a.Why}
		switch {
		case a.Offer == "review" && admin:
			x.Text, x.Review = a.Target+" needs your approval.", "/-/admin/host-access"
		case a.Offer == "review":
			x.Text = a.Target + " needs a server admin's approval. It was asked for."
		case a.Offer == "deploy" && admin:
			x.Deploy = base(c) + "/deploy"
		}
		out[a.Addr] = x
	}
	return out, nil
}

// domainRowsOf is the domain rows as the list draws them: what the Settings
// tab and the drawer's stream (the "domains" event, read every LiveEvery per
// open Settings tab) both read. All local reads (the rows, their gates,
// access, ingress picks, proxy state, cert state and records), no Docker or
// DNS call: a few indexed queries per row.
func (h *handler) domainRowsOf(c *echo.Context, t service.Tile) ([]ui.DomainRow, error) {
	ctx := c.Request().Context()
	views, err := h.orch.DomainViews(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	ds := make([]service.Domain, len(views))
	for i, v := range views {
		ds[i] = v.Domain
	}
	rows := domainRows(ds)
	ids := make([]string, len(rows))
	for i := range rows {
		ids[i] = rows[i].ID
	}
	gates := h.orch.DomainGates(ctx, t.EnvironmentID, ids)
	closed, err := h.closedOf(c, t)
	if err != nil {
		return nil, err
	}
	access := h.orch.DomainAccessOf(ctx, t.EnvironmentID, ds)
	ingress, err := h.orch.TileIngressOf(ctx, t.EnvironmentID, ds)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if ti, ok := ingress[rows[i].ID]; ok && rows[i].Raw == "" {
			rows[i].Ingress = ingressView(ti)
			if len(ti.Choices) > 0 && can(c, "domain.write") && can(c, "tile.write") {
				rows[i].Ingress.Edit = base(c) + "/domains/" + rows[i].ID + "/tile-ingress?open=network"
			}
		}
		rows[i].Gate, rows[i].Locked = gates[rows[i].ID].User, gates[rows[i].ID].Locked
		if a, ok := access[rows[i].ID]; ok && rows[i].Raw == "" {
			rows[i].Access = accessView(a)
			rows[i].Access.TailnetOnly = rows[i].Ingress != nil && rows[i].Ingress.Picked == "tailscale"
			if can(c, "domain.write") && can(c, "tile.write") {
				rows[i].Access.Edit = base(c) + "/domains/" + rows[i].ID + "/access?open=network"
			}
		}
		cs, ok := h.orch.CertState(rows[i].Host)
		rc := ""
		if can(c, "domain.write") {
			rc = base(c) + "/domains/" + rows[i].ID + "/recheck?open=network"
		}
		rows[i].Cert = render.Cert(cs, ok, rc)
		rows[i].Applying, rows[i].ApplyErr, rows[i].Move = views[i].Status == service.DomainApplying, views[i].Reason, views[i].Move
		if x := closed[rows[i].Host+rows[i].Path]; x != nil {
			rows[i].Closed = x
			if views[i].Held { // its why is the closed line; a failed push is a separate line and stays
				rows[i].ApplyErr = ""
			}
		}
		if rows[i].ApplyErr != "" && rows[i].Locked == service.GateUnreadable {
			rows[i].Locked = "" // the failed line already says it
		}
		rs, err := h.orch.TileDomainRecords(ctx, t.ID, rows[i].ID)
		if err != nil {
			return nil, err
		}
		if rs.Source == "" {
			continue // no managed domain covers the host: no records
		}
		rows[i].Source = rs.Source
		at := base(c) + "/domains/" + rows[i].ID + "/records"
		v := connpanel.Records(rs, rows[i].ID, at+"?open=network", at+"/remove?open=network", "#"+ui.Root)
		if !can(c, "domain.write") {
			v.Add, v.Remove = "", ""
		}
		rows[i].Records = &v
	}
	return rows, nil
}

// access is the Database access row: the tile's slice_access entries, the creds
// it holds, and the env's slice tiles, each linked to its drawer.
func (h *handler) access(c *echo.Context, t service.Tile) (ui.AccessView, error) {
	ctx := c.Request().Context()
	env := render.EnvURL(c)
	var a ui.AccessView
	ts, err := h.orch.Tiles(ctx, t.EnvironmentID)
	if err != nil {
		return a, err
	}
	ids := map[string]string{} // slice slug → tile id
	for _, x := range ts {
		if x.Kind == "slice" {
			ids[x.Slug] = x.ID
			a.Slices = append(a.Slices, x.Slug)
		}
	}
	link := func(id string) string {
		if id == "" {
			return ""
		}
		return env + "?drawer=" + id + "&tab=overview"
	}
	for _, e := range t.SliceAccess {
		a.Entries = append(a.Entries, ui.AccessEntry{
			Slice:  e.From,
			Link:   link(ids[e.From]),
			Access: e.Access,
		})
		a.Slices = slices.DeleteFunc(a.Slices, func(s string) bool { return s == e.From }) // the add form offers the rest
	}
	bs, err := h.orch.ConsumerBindings(ctx, t.ID)
	if err != nil {
		return a, err
	}
	for _, b := range bs {
		a.Bindings = append(a.Bindings, ui.AccessBinding{
			Slice:  b.Slice,
			Link:   link(b.SliceID),
			Access: b.Access,
			User:   b.User,
			Since:  b.Since,
		})
	}
	return a, nil
}

// after answers an action with its tab: a refusal shows over it (422), a
// done action says what it did.
func (h *handler) after(c *echo.Context, tab, note string, err error) error {
	v, hd, verr := h.view(c, tab)
	if verr != nil {
		return middleware.HTTPError(verr)
	}
	if err != nil {
		msg, ok := render.Refuse(c, c.FormValue("open"), err) // a settings row takes its own refusal
		if !ok {
			return middleware.HTTPError(err)
		}
		v.Error = msg
		return h.show(c, http.StatusUnprocessableEntity, v, hd, nil)
	}
	v.Note = note
	return h.show(c, http.StatusOK, v, hd, nil)
}

func (h *handler) tileJob(verb string, f func(context.Context, string) (service.Job, error)) echo.HandlerFunc {
	return func(c *echo.Context) error {
		_, err := f(c.Request().Context(), tileOf(c).ID)
		return h.after(c, "status", verb+" queued", err)
	}
}

// Delete queues the tile's removal and goes back to its env's canvas: the
// drawer would poll a tile that is about to be gone (a 404).
func (h *handler) Delete(c *echo.Context) error {
	t := tileOf(c)
	if _, err := h.orch.DeleteTile(c.Request().Context(), t.ID); err != nil {
		return h.after(c, "settings", "", err)
	}
	hamrmw.SetFlash(c, "Deleting "+t.Name+".", hamrmw.FlashInfo)
	c.Response().Header().Set("HX-Redirect", render.EnvURL(c))
	return c.NoContent(http.StatusOK)
}

func (h *handler) Run(c *echo.Context) error {
	j, _, err := h.orch.RunTile(c.Request().Context(), tileOf(c).ID)
	note := "run queued"
	if err == nil && j.ID == "" {
		note = "refused: the last run is still going"
	}
	return h.after(c, "runs", note, err)
}

func (h *handler) Pause(c *echo.Context) error {
	paused := c.FormValue("paused") == "true"
	t, err := h.orch.PauseTile(c.Request().Context(), tileOf(c).ID, paused)
	if err == nil {
		*tileOf(c) = t // the header offers the other one
	}
	return h.after(c, "runs", map[bool]string{true: "schedule paused", false: "schedule resumed"}[paused], err)
}

// CancelJob cancels one of this tile's own jobs, then shows the Deployments tab.
func (h *handler) CancelJob(c *echo.Context) error {
	ctx := c.Request().Context()
	j, err := h.orch.GetJob(ctx, c.Param("job"))
	if err != nil {
		return middleware.HTTPError(err)
	}
	if !slices.Contains(j.LockSet, tileOf(c).ID) {
		return echo.NewHTTPError(http.StatusNotFound, "no such job")
	}
	return h.after(c, "jobs", "job cancelled", h.orch.CancelJob(ctx, c.Param("job")))
}

func (h *handler) StopRun(c *echo.Context) error {
	err := h.orch.StopRun(c.Request().Context(), tileOf(c).ID, c.Param("run"))
	return h.after(c, "runs", "run stopped", err)
}

// AttachDomain takes the literal form, or the auto one: the orchestrator
// names an auto host. A managed domain picked from the list plus its
// subdomain is the host; "Other" (no domain) keeps the typed one. A host
// whose name has a DNS record stackr did not create asks "Replace it".
func (h *handler) AttachDomain(c *echo.Context) error {
	if c.FormValue("auto") != "" {
		d, err := h.orch.AttachDomain(c.Request().Context(), tileOf(c).ID, service.DomainSpec{Auto: true})
		return h.after(c, "settings", "Attached "+d.Host+".", autoRefusal(err))
	}
	https := c.FormValue("https") != ""
	host := strings.TrimSpace(c.FormValue("host"))
	if d := c.FormValue("domain"); d != "" {
		host = service.ManagedHost(d, c.FormValue("sub"))
	}
	s := service.DomainSpec{
		Host:       host,
		Path:       c.FormValue("path"),
		RedirectTo: strings.TrimSpace(c.FormValue("redirect_to")),
		HTTPS:      &https,
		Confirm:    c.FormValue("confirm"),
	}
	if u := strings.TrimSpace(c.FormValue("forward_auth")); u != "" {
		s.Extras.ForwardAuth = &service.ForwardAuth{URL: u}
	}
	if p := c.FormValue("port"); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil {
			return h.refuseDomain(c, errs.Invalidf("port", "Use a number for the port."))
		}
		s.Port = n
	}
	u := strings.TrimSpace(c.FormValue("gate_user"))
	if u == "" && c.FormValue("gate_pw") != "" {
		return h.refuseDomain(c, errs.Invalidf("gate_user", "Add a gate user, or clear the gate password."))
	}
	if u != "" {
		refs, err := h.gateRefs(c, tileOf(c).EnvironmentID)
		if err != nil {
			return h.after(c, "settings", "", err)
		}
		pw := c.FormValue("gate_pw")
		if !slices.Contains(refs, pw) {
			return h.refuseDomain(c, errs.Invalidf("gate_pw", "Pick the gate password from the env's variables or secrets."))
		}
		s.Extras.BasicAuth = &service.BasicAuth{User: u, Password: pw}
	}
	ctx, org := c.Request().Context(), middleware.ScopeOf(c).Org.ID
	if c.FormValue("adopt") != "" {
		if err := h.orch.AdoptDNSHost(ctx, org, s.Host); err != nil {
			return h.after(c, "settings", "", err)
		}
	}
	_, err := h.orch.AttachDomainReplace(ctx, tileOf(c).ID, s, c.FormValue("replace") != "")
	if errors.As(err, new(*service.RecordTaken)) {
		rows, perr := h.orch.PlanAdoptDNSHost(ctx, org, s.Host)
		if perr != nil {
			return h.after(c, "settings", "", perr)
		}
		return h.offerReplace(c, s.Host, len(rows) > 0)
	}
	if np := new(service.NoPublicIP); errors.As(err, &np) {
		return h.refuseNoIP(c, np)
	}
	if cn := new(service.ConfirmNeeded); errors.As(err, &cn) {
		return h.offerAsk(c, cn)
	}
	if _, ok := render.Refused(err); err != nil && ok {
		// each reason under the field it is about (the gate user is the one
		// the service calls by its settings key)
		return h.refuseDomain(c, render.AsFields(err, map[string]string{"proxy.basic_auth.user": "gate_user"}))
	}
	return h.after(c, "settings", "Attached "+s.Host+".", err)
}

// gateRefs are the variable and secret names the env resolves, as
// references: the only values a gate password may take from the form. Only a
// viewer who may write variables sees them; others get none.
func (h *handler) gateRefs(c *echo.Context, envID string) ([]string, error) {
	if !can(c, "variable.write") {
		return nil, nil
	}
	return h.orch.GateRefs(c.Request().Context(), envID)
}

// refuseDomain answers a refused add: the add form opens again with what
// was typed, the reason over its row.
func (h *handler) refuseDomain(c *echo.Context, err error) error {
	v, hd, verr := h.view(c, "settings")
	if verr != nil {
		return middleware.HTTPError(verr)
	}
	v.Error, _ = render.Refuse(c, c.FormValue("open"), err)
	return h.show(c, http.StatusUnprocessableEntity, v, hd, &typed{kept: domainForm(c)})
}

// refuseNoIP answers an add refused on an ingress node with no public IP:
// the node named, and for a server admin a link to its Network tab.
func (h *handler) refuseNoIP(c *echo.Context, np *service.NoPublicIP) error {
	v, hd, err := h.view(c, "settings")
	if err != nil {
		return middleware.HTTPError(err)
	}
	r := &ui.NoIPRefusal{Node: np.Node}
	if p := middleware.Principal(c); p != nil && p.Access.Admin {
		r.Link = clusterui.Base + clusterui.NodePush(np.NodeID, "network")
	}
	return h.show(c, http.StatusUnprocessableEntity, v, hd, &typed{noIP: r})
}

// offerReplace answers an add refused on a record stackr did not create:
// the Settings tab asking whether to replace it, the form kept. When the
// record already points at our node (adopt) the question is whether to let
// stackr manage it, and yes adopts it before the retry.
func (h *handler) offerReplace(c *echo.Context, host string, adopt bool) error {
	form := domainForm(c)
	vals := maps.Clone(form)
	vals["replace"] = "1"
	if adopt {
		delete(vals, "replace")
		vals["adopt"] = "1"
	}
	b, err := json.Marshal(vals)
	if err != nil {
		return err
	}
	v, hd, err := h.view(c, "settings")
	if err != nil {
		return middleware.HTTPError(err)
	}
	return h.show(c, http.StatusUnprocessableEntity, v, hd, &typed{replace: &ui.ReplaceOffer{Host: host, Vals: string(b), Form: form, Adopt: adopt}})
}

// offerAsk answers an add that flips an address: the form kept, the ask open;
// its yes posts the form again with the code.
func (h *handler) offerAsk(c *echo.Context, cn *service.ConfirmNeeded) error {
	form := domainForm(c)
	vals := maps.Clone(form)
	vals["confirm"] = cn.Code
	b, err := json.Marshal(vals)
	if err != nil {
		return err
	}
	v, hd, err := h.view(c, "settings")
	if err != nil {
		return middleware.HTTPError(err)
	}
	return h.show(c, http.StatusUnprocessableEntity, v, hd, &typed{kept: form, ask: &comp.AskView{Lines: cn.Lines(), Act: cn.Act(), Code: cn.Code, Vals: string(b)}})
}

// domainForm is the add domain form as posted, for drawing it again.
func domainForm(c *echo.Context) map[string]string {
	form := map[string]string{}
	for _, k := range []string{"host", "domain", "sub", "path", "port", "redirect_to", "forward_auth", "gate_user", "gate_pw", "https"} {
		if v := c.FormValue(k); v != "" {
			form[k] = v
		}
	}
	return form
}

// autoRefusal drops the field off a refused auto attach: its form is one
// button, so no field is there to name. The port is the tile's (v0's line).
func autoRefusal(err error) error {
	bad, invalid := errs.IsInvalid(err)
	switch {
	case !invalid:
		return err
	case bad.Field == "port":
		return errs.Invalid{Msg: "Set a container port on the tile first."}
	}
	return errs.Invalid{Msg: bad.Msg}
}

func (h *handler) DetachDomain(c *echo.Context) error {
	err := h.orch.DetachDomain(c.Request().Context(), c.Param("domain"))
	return h.after(c, "settings", "Detached.", err)
}

// POST …/domains/:domain/records (rec_name, rec_type, rec_value): a custom
// DNS record on the host; the note says how it landed.
func (h *handler) AddRecord(c *echo.Context) error {
	r, err := h.orch.AddTileDomainRecord(c.Request().Context(), tileOf(c).ID, c.Param("domain"), connpanel.RecordIn(c))
	return h.after(c, "settings", connpanel.RecordNote(r), err)
}

// POST …/domains/:domain/records/remove (record).
func (h *handler) RemoveRecord(c *echo.Context) error {
	err := h.orch.RemoveTileDomainRecord(c.Request().Context(), tileOf(c).ID, c.Param("domain"), c.FormValue("record"))
	return h.after(c, "settings", "Record removed.", err)
}

// POST …/domains/:domain/recheck: probe the host's certificate now.
func (h *handler) RecheckCert(c *echo.Context) error {
	ctx := c.Request().Context()
	ds, err := h.orch.Domains(ctx, tileOf(c).ID)
	if err != nil {
		return middleware.HTTPError(err)
	}
	for _, d := range ds {
		if d.ID == c.Param("domain") {
			_, err = h.orch.RecheckCert(ctx, tileOf(c).ID, d.Host)
			return h.after(c, "settings", "Checked.", err)
		}
	}
	return middleware.HTTPError(errs.ErrNotFound)
}

// POST …/domains/:domain/access: save "Who can reach it", or, with op=add or
// op=remove, stage an address in the open editor without saving. The service
// decides who may pick Direct.
func (h *handler) SetDomainAccess(c *echo.Context) error {
	ctx := c.Request().Context()
	ds, err := h.orch.Domains(ctx, tileOf(c).ID)
	if err != nil {
		return middleware.HTTPError(err)
	}
	if !slices.ContainsFunc(ds, func(d service.Domain) bool { return d.ID == c.Param("domain") }) {
		return middleware.HTTPError(errs.ErrNotFound)
	}
	st, op := readStage(c, &accessStage{id: c.Param("domain"), through: c.FormValue("through")})
	if op == "add" || op == "remove" {
		return h.stageAccess(c, st)
	}
	if st.mode == "only" && len(st.addrs) == 0 {
		st.err = "Add an address, or pick Anyone."
		return h.stageAccess(c, st)
	}
	var allow []string
	if st.mode == "only" {
		allow = append([]string{}, st.addrs...) // empty stays empty: the service refuses it
	}
	_, err = h.orch.SetDomainAccess(ctx, st.id, st.through, allow)
	if msg, ok := render.Refused(err); err != nil && ok {
		st.err = msg
		return h.stageAccess(c, st)
	}
	return h.after(c, "settings", "Saved.", err)
}

// POST …/domains/:domain/tile-ingress: save "Tile ingress". A refusal draws
// the editor again, open, with the reason.
func (h *handler) SetDomainTileIngress(c *echo.Context) error {
	ctx := c.Request().Context()
	ds, err := h.orch.Domains(ctx, tileOf(c).ID)
	if err != nil {
		return middleware.HTTPError(err)
	}
	if !slices.ContainsFunc(ds, func(d service.Domain) bool { return d.ID == c.Param("domain") }) {
		return middleware.HTTPError(errs.ErrNotFound)
	}
	_, err = h.orch.SetDomainTileIngress(ctx, c.Param("domain"), c.FormValue("ingress"), c.FormValue("confirm"))
	if msg, ok := render.Refused(err); err != nil && ok {
		var cn *service.ConfirmNeeded
		var ask *comp.AskView
		if errors.As(err, &cn) {
			ask = &comp.AskView{Lines: cn.Lines(), Act: cn.Act(), Code: cn.Code}
		}
		v, hd, err := h.view(c, "settings")
		if err != nil {
			return middleware.HTTPError(err)
		}
		return h.show(c, http.StatusUnprocessableEntity, v, hd, &typed{ingress: &ingressStage{id: c.Param("domain"), err: msg, picked: c.FormValue("ingress"), ask: ask}})
	}
	return h.after(c, "settings", "Saved.", err)
}

// readStage reads the editor's form into st: the mode, the addresses, and
// an add or remove (op) applied; the op is "" for a save.
func readStage(c *echo.Context, st *accessStage) (*accessStage, string) {
	form, _ := c.FormValues()
	st.mode = c.FormValue("visitors_mode")
	for _, a := range form["address"] {
		if a = strings.TrimSpace(a); a != "" {
			st.addrs = append(st.addrs, a)
		}
	}
	op := c.FormValue("op")
	if op == "remove" {
		if i, err := strconv.Atoi(c.FormValue("at")); err == nil && i >= 0 && i < len(st.addrs) {
			st.addrs = slices.Delete(st.addrs, i, i+1)
		}
	}
	if a := strings.TrimSpace(c.FormValue("new_address")); a != "" && op != "remove" {
		st.addrs = append(st.addrs, a)
	}
	return st, op
}

// POST …/ports/access: save "Allowed sources" of the server ports, or, with
// op=add or op=remove, stage an address in the open editor. Anyone is stored
// as the word; the service refuses an empty list. No deploy runs: the
// firewall is rerouted.
func (h *handler) SetPortAccess(c *echo.Context) error {
	st, op := readStage(c, &accessStage{})
	if op == "add" || op == "remove" {
		return h.stagePorts(c, st)
	}
	if st.mode == "only" && len(st.addrs) == 0 {
		st.err = "Add an address or pick Anyone."
		return h.stagePorts(c, st)
	}
	val := "anyone"
	if st.mode == "only" {
		val = strings.Join(st.addrs, "\n")
	}
	t, j, err := h.orch.UpdateTile(c.Request().Context(), tileOf(c).ID, func(t *service.Tile) error {
		t.PublishedAllow = val
		return nil
	})
	if msg, ok := render.Refused(err); err != nil && ok {
		st.err = msg
		return h.stagePorts(c, st)
	}
	if err == nil {
		*tileOf(c) = t
	}
	return h.after(c, "settings", savedNote(j), err)
}

func (h *handler) stagePorts(c *echo.Context, st *accessStage) error {
	v, hd, err := h.view(c, "settings")
	if err != nil {
		return middleware.HTTPError(err)
	}
	status := http.StatusOK
	if st.err != "" {
		status = http.StatusUnprocessableEntity
	}
	return h.show(c, status, v, hd, &typed{ports: st})
}

// stageAccess draws the drawer with the domain's editor open over st.
func (h *handler) stageAccess(c *echo.Context, st *accessStage) error {
	v, hd, err := h.view(c, "settings")
	if err != nil {
		return middleware.HTTPError(err)
	}
	status := http.StatusOK
	if st.err != "" {
		status = http.StatusUnprocessableEntity
	}
	return h.show(c, status, v, hd, &typed{access: st})
}

func (h *handler) SetRawCaddy(c *echo.Context) error {
	_, err := h.orch.SetRawCaddy(c.Request().Context(), c.Param("domain"), c.FormValue("raw_caddy"))
	return h.after(c, "settings", "Saved.", err)
}

// update applies edit through UpdateTile and says whether it redeploys.
func (h *handler) update(c *echo.Context, tab string, edit func(*service.Tile) error) error {
	t, j, err := h.orch.UpdateTile(c.Request().Context(), tileOf(c).ID, edit)
	if err == nil {
		*tileOf(c) = t // the tab shows the edited row, not the scope's
	}
	return h.after(c, tab, savedNote(j), err)
}

// savedNote says what a saved edit set off: nothing, a redeploy, or an
// extension change (a new image on a postgres instance).
func savedNote(j *service.Job) string {
	switch {
	case j == nil:
		return "Saved."
	case j.Kind == "pg-extensions":
		return "Saved. Applying. Progress shows under Last job."
	}
	return "Saved. A redeploy is queued."
}

// GET …/refs: the references a value of this tile may take, for the
// <ref-hint> popup. ?for=domain narrows it to what a domain may read. Names
// only; a viewer who cannot read variables gets no param names.
func (h *handler) Refs(c *echo.Context) error {
	t := tileOf(c)
	all, err := h.orch.RefNames(c.Request().Context(), t.EnvironmentID, t.ID, c.QueryParam("for") == "domain")
	if err != nil {
		return middleware.HTTPError(err)
	}
	out := []comp.Ref{}
	vars := can(c, "variable.write")
	for _, r := range all {
		if vars || !strings.Contains(r.Ref, "params.") {
			out = append(out, comp.Ref{Name: r.Ref, Secret: r.Secret})
		}
	}
	return respond.HTML(c, http.StatusOK, comp.RefList(out))
}

// POST …/env: the raw editor's KEY=VALUE lines, one row's × (drop), or the
// rows form: var.NAME values and a new_name, new_value pair.
func (h *handler) SetEnv(c *echo.Context) error {
	form, err := c.FormValues()
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "bad form")
	}
	drop := form.Get("drop")
	return h.update(c, "settings", func(t *service.Tile) error {
		// the typed rows first, then the drop: its × never loses the other edits
		text := form.Get("env")
		if !form.Has("env") {
			if err := newDup(t.EnvJSON, form); err != nil {
				return err
			}
			text = rowLines(t.EnvJSON, form)
		}
		blob, err := withLines("env", t.EnvJSON, text)
		if drop != "" {
			blob = without(blob, drop)
		}
		t.EnvJSON = blob
		return err
	})
}

// POST …/access: slice (a slice tile slug of this env) and access; an
// entry already there is replaced, access=default drops it.
func (h *handler) SetAccess(c *echo.Context) error {
	t, err := h.orch.SetSliceAccess(c.Request().Context(), tileOf(c).ID, c.FormValue("slice"), c.FormValue("access"))
	if err == nil {
		*tileOf(c) = t
	}
	return h.after(c, "settings", "Saved.", err)
}

// POST …/rename: the General row's name. The slug and the drawer's URL
// move with it.
func (h *handler) Rename(c *echo.Context) error {
	t, warn, err := h.orch.RenameTile(c.Request().Context(), tileOf(c).ID, strings.TrimSpace(c.FormValue("name")))
	if err == nil {
		*tileOf(c) = t
	}
	return h.after(c, "settings", strings.Join(append([]string{"Saved."}, warn...), " "), err)
}

func (h *handler) CheckImage(c *echo.Context) error {
	s := middleware.ScopeOf(c)
	_, err := h.orch.CheckImages(c.Request().Context(), s.Stack.ID, s.Tile.ID)
	return h.after(c, "settings", "Check queued.", err)
}

// POST …/settings: the one settings form. A refusal draws the form again
// with what was typed, the reason under its field when the form has it.
func (h *handler) SetSettings(c *echo.Context) error {
	form, err := c.FormValues()
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "bad form")
	}
	joinMounts(form)
	keys := posted(form)
	t, j, err := h.orch.UpdateTileNewVolumes(c.Request().Context(), tileOf(c).ID, newVolumes(form), func(t *service.Tile) error {
		return apply(t, keys, form)
	})
	if err == nil {
		*tileOf(c) = t
		return h.after(c, "settings", savedNote(j), nil)
	}
	return h.after(c, "settings", "", rowRefusal(err, form.Get("fields")))
}

// rowRefusal names the form field a refused row save is about (Validate
// speaks the stack file's keys); a field the row does not draw (a volume
// refused for the replicas) leaves the reason over the row instead.
// Every refused field shows at once; the first one the row does not draw
// goes first, as the row's own reason.
func rowRefusal(err error, fields string) error {
	bads := errs.Invalids(err)
	if len(bads) == 0 {
		return err
	}
	var over, under []error
	for _, bad := range bads {
		if k := formKey(bad.Field); slices.Contains(strings.Fields(fields), k) {
			under = append(under, errs.Invalid{Field: k, Msg: bad.Msg})
			if bad.Line > 0 { // the row of a list field it is about: "volumes.2"
				under = append(under, errs.Invalid{Field: k + "." + strconv.Itoa(bad.Line), Msg: bad.Msg})
			}
		} else if len(over) == 0 {
			over = append(over, errs.Invalid{Msg: bad.Msg})
		}
	}
	return errors.Join(append(over, under...)...)
}

// GET …/logs/stream?container=&run=: one rendered LogLine per "line".
func (h *handler) LogStream(e *echo.Context) error {
	ctx := context.WithoutCancel(e.Request().Context())
	t := tileOf(e)
	var lines <-chan string
	var stop func()
	var err error
	if run := e.QueryParam("run"); run != "" {
		lines, stop, err = h.orch.FollowRunLog(ctx, t.ID, run, 200)
	} else {
		lines, stop, err = h.orch.FollowLogs(ctx, t.ID, e.QueryParam("container"), 200)
	}
	if err != nil {
		return middleware.HTTPError(err)
	}
	out, done := make(chan stream.HTML), make(chan struct{})
	go func() {
		defer close(out)
		for l := range lines {
			b, err := render.Event(ctx, comp.LogLine(logLine(l)))
			if err != nil {
				return
			}
			select {
			case out <- b:
			case <-done:
				return
			}
		}
	}()
	return stream.Lines(e, out, func() {
		close(done)
		stop()
	})
}

// logLine splits docker's RFC 3339 timestamp off a line when there is
// one; NewLogLine reads the level.
func logLine(l string) comp.LogLineView {
	rest := l
	for _, stream := range []string{"O ", "E "} { // docker's stdout / stderr mark
		if s, ok := strings.CutPrefix(l, stream); ok {
			rest = s
		}
	}
	if ts, msg, ok := strings.Cut(rest, " "); ok {
		if at, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			return comp.NewLogLine(at, msg)
		}
	}
	return comp.NewLogLine(time.Time{}, l)
}
