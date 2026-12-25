package canvas

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	hamrmw "github.com/FyrmForge/hamr/pkg/middleware"
	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/api/stream/wire"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	comp "github.com/FyrmForge/stackr/internal/ui/components"
	adminui "github.com/FyrmForge/stackr/internal/ui/drawer/admin"
	xui "github.com/FyrmForge/stackr/internal/ui/drawer/xinstall"
	"github.com/FyrmForge/stackr/internal/web/render"
)

// The drawer of an installed outside connector. An org install lives at
// /:org/-/xconnectors/:install (the org owner's, connector.manage), a
// server level one at /-/xconnectors/:install (an admin's: anyone else gets
// 404, as for an install that is not there). The service checks the right
// again on every call.

// xLiveEvery is how often an open drawer's stream reads the install again.
var xLiveEvery = 3 * time.Second

// xinst is one request's install: who asks, at which level, its drawer's
// path and the connector panel's, and the view the service answered.
type xinst struct {
	p     *service.Principal
	org   *string
	id    string
	base  string
	panel string
	list  string // the connectors list of the install's level
	v     service.ConnectorInstallView
}

// follow adds to the stream's check that the viewer may still see this
// install, and returns who the viewer is at the last check. The session and
// the principal are the shared check's.
func (h *handler) follow(c *echo.Context, x xinst) *atomic.Pointer[service.Principal] {
	latest := &atomic.Pointer[service.Principal]{}
	latest.Store(x.p)
	org, id := x.org, x.id
	stream.Also(c, func(ctx context.Context, who any) error {
		p, _ := who.(*service.Principal)
		latest.Store(p)
		err := h.orch.ConnectorInstallAllowed(ctx, p, org, id)
		if lostAccess(err) {
			return fmt.Errorf("%w: %w", stream.ErrRevoked, err)
		}
		return err
	})
	return latest
}

// lostAccess says err is the viewer losing the install, not a failed read.
func lostAccess(err error) bool {
	return errors.Is(err, errs.ErrNotFound) || errors.Is(err, errs.ErrRefused)
}

func (h *handler) xinst(c *echo.Context) (xinst, error) {
	p := middleware.Principal(c)
	if p == nil {
		return xinst{}, echo.NewHTTPError(http.StatusUnauthorized, "")
	}
	x := xinst{p: p, id: c.Param("install")}
	if s := middleware.ScopeOf(c); s.Org != nil {
		id := s.Org.ID
		x.org, x.base, x.panel = &id, "/"+s.Org.Slug+"/-/xconnectors/"+x.id, connBase(c)
		x.list = "/" + s.Org.Slug + "/-/drawer?tab=connectors"
	} else {
		if !p.Access.Admin {
			return x, errs.ErrNotFound
		}
		x.base, x.panel = "/-/xconnectors/"+x.id, adminui.Base+"/connectors"
		x.list = x.panel
	}
	var err error
	x.v, err = h.orch.ConnectorInstallOf(c.Request().Context(), p, x.org, x.id)
	return x, err
}

// frame is the shell the tile drawer uses: title, status word, the tab strip
// and the stream that keeps the header and the Status tab current.
func (x xinst) frame(tab string) comp.DrawerView {
	if x.v.Lifecycle != nil {
		tab = "status"
	}
	f := comp.DrawerView{
		Node:      "xinstall:" + x.id,
		Title:     x.v.Label,
		Icon:      "connector",
		Kind:      x.v.Version,
		Base:      x.base,
		Tabs:      xui.Tabs,
		Tab:       tab,
		Notice:    xui.Badge(x.v.Word()),
		Stream:    x.base + "/live?tab=" + tab,
		StreamEnd: "end",
		Actions:   comp.LiveHead(x.base, tab, templ.NopComponent),
		Location:  "on " + x.v.NodeName,
	}
	if x.v.Lifecycle != nil {
		f.Tabs = xui.Tabs[:1]
		f.Stream += "&lifecycle=1"
	}
	if !contains(xui.Tabs, tab) {
		f.Tab = xui.Tabs[0]
		f.Stream = x.base + "/live?tab=" + f.Tab
		f.Actions = comp.LiveHead(x.base, f.Tab, templ.NopComponent)
	}
	return f
}

func contains(s []string, v string) bool {
	for _, e := range s {
		if e == v {
			return true
		}
	}
	return false
}

func (x xinst) status() xui.StatusView {
	s := xui.StatusView{Word: x.v.Word(), Sentence: x.v.Status, Node: x.v.NodeName, Base: x.base}
	if run := x.v.Lifecycle; run != nil {
		s.Lifecycle = &xui.LifecycleStatus{
			Stage: run.Stage, Status: run.StatusText, Step: run.StepName, Outcome: run.AttemptStatus,
			Attempt: run.Attempt, Error: run.Error, RunID: run.RunID, JobID: run.JobID, Generation: run.Generation,
			CanRetry: run.CanRetry, CanConfirm: run.CanConfirm, CanResume: run.CanResume,
			CanForceRemove: run.CanForceRemove, CanRemove: run.CanRemove,
		}
	}
	if result := x.v.LastLifecycle; result != nil {
		s.LastLifecycle = &xui.LifecycleOutcome{
			Message: result.Message, From: result.SourceVersion, To: result.TargetVersion,
			RolledBack: result.Status == "rolled_back", FinishedAt: result.FinishedAt,
		}
	}
	if x.v.Running && x.v.Since != nil {
		s.Since = *x.v.Since
		s.Restarts = x.v.Restarts
	}
	for _, p := range x.v.Problems {
		s.Problems = append(s.Problems, xui.Problem{Message: p.Message, Since: p.Since})
	}
	return s
}

// xstatus is status plus the Tailscale panel when this is the bound
// Tailscale install (a server level one, so the viewer is an admin).
func (h *handler) xstatus(ctx context.Context, x xinst) xui.StatusView {
	s := x.status()
	if x.org != nil || !h.orch.IsTailscaleInstall(ctx, x.id) {
		return s
	}
	t, err := h.orch.TailscaleStatus(ctx, x.p)
	if err != nil || !t.Installed {
		return s
	}
	s.TS = &xui.TSView{Mode: t.Mode, Phase: t.Phase, Joined: t.Joined, TailnetIP: t.TailnetIP, Listener: t.Listener,
		ListenerOK: t.ListenerOK, DNSInSync: t.DNSInSync, Snippet: t.Snippet, ApplyURL: x.base + "/headscale-applied"}
	if at, err := time.Parse(time.RFC3339, t.LastReport); err == nil {
		s.TS.LastReport = at
	}
	if r := t.Headscale; r != nil && !r.None {
		s.TS.Records = &xui.TSRecords{File: r.File, Hash: r.Hash, Check: r.Check, Applied: r.Applied}
	}
	return s
}

func (h *handler) xsettings(ctx context.Context, x xinst) xui.SettingsView {
	v := xui.SettingsView{
		Base:        x.base,
		Label:       x.v.Label,
		Node:        x.v.NodeName,
		NodeID:      x.v.NodeID,
		Memory:      strconv.Itoa(x.v.MemoryMB),
		CPU:         strconv.FormatFloat(x.v.CPU, 'f', -1, 64),
		LimitsNote:  x.v.LimitsNote,
		Version:     x.v.Version,
		Image:       x.v.Image,
		Source:      x.v.Source,
		Digest:      x.v.Digest,
		UpdateURL:   x.panel + "/installs/" + x.id + "/update?modal=1",
		Connections: x.v.Connections,
		ListURL:     x.list,
	}
	if ns, err := h.orch.ConnectorNodes(ctx, x.p, x.org, x.id); err == nil {
		for _, n := range ns {
			v.Nodes = append(v.Nodes, xui.NodeChoice{ID: n.ID, Name: n.Name, Why: n.Why, Current: n.ID == x.v.NodeID})
		}
	}
	if len(v.Nodes) == 0 {
		v.Nodes = []xui.NodeChoice{{ID: x.v.NodeID, Name: x.v.NodeName, Current: true}}
	}
	for _, p := range x.v.Permissions {
		v.Perms = append(v.Perms, xui.Perm{Name: p.Name, Words: p.Words, Reason: p.Reason})
	}
	for _, p := range x.v.Hosts {
		v.Hosts = append(v.Hosts, xui.Host{Host: p.Host, Reason: p.Reason})
	}
	if x.v.StackrProxy {
		v.Hosts = append(v.Hosts, xui.Host{Host: "stackr's private listener", Reason: "It serves the private sites of every org."})
	}
	switch {
	case x.v.Contract == 2:
		v.RemoveReview = x.base + "/remove-plan"
	case x.org == nil && h.orch.IsTailscaleInstall(ctx, x.id):
		h.tsRemove(ctx, x, &v)
	case x.v.Connections == 0:
		v.Remove = &comp.ConfirmView{
			Button:  "Remove connector",
			Title:   "Remove " + x.v.Label + "?",
			Warning: "It stops the container and drops its stored data.",
			Action:  x.base + "/remove",
			Target:  "#" + comp.DrawerRoot,
		}
	}
	return v
}

// tsRemove is the uninstall of the Tailscale install: it disconnects first,
// and says what is left to remove by hand. Force shows only after a failed cleanup.
func (h *handler) tsRemove(_ context.Context, _ xinst, v *xui.SettingsView) {
	v.RemoveNote = "Upgrade Tailscale to review and remove it with lifecycle cleanup."
}

func (h *handler) xbody(c *echo.Context, x xinst, f comp.DrawerView) templ.Component {
	switch f.Tab {
	case "logs":
		return xui.Logs(comp.LogPaneView{StreamURL: x.base + "/logs/stream", Level: c.QueryParam("level"), Search: c.QueryParam("q")})
	case "settings":
		return xui.Settings(h.xsettings(c.Request().Context(), x))
	}
	return xui.Status(h.xstatus(c.Request().Context(), x), true)
}

// xshow draws the drawer on a tab; note and msg are what an action says.
func (h *handler) xshow(c *echo.Context, status int, x xinst, tab, note, msg string) error {
	f := x.frame(tab)
	f.Note, f.Error = note, msg
	return respond.HTML(c, status, comp.Drawer(f, xui.LiveBody(h.xbody(c, x, f))))
}

// GET <base>?tab=status|logs|settings
func (h *handler) xDrawer(c *echo.Context) error {
	x, err := h.xinst(c)
	if err != nil {
		return middleware.HTTPError(err)
	}
	if ok, err := render.ToShell(c, "xinstall:"+x.id); ok {
		return err
	}
	return h.xshow(c, http.StatusOK, x, c.QueryParam("tab"), "", "")
}

// xdone answers a settings action: a refusal shows over the drawer in plain
// words (422) with what was typed kept; a done action redraws the values
// and the save bar goes away, with no note to push the content down.
func (h *handler) xdone(c *echo.Context, x xinst, err error) error {
	if err != nil {
		msg, ok := render.Refuse(c, "", err)
		if !ok {
			return middleware.HTTPError(err)
		}
		// the row may have moved while it was refused (a move put back)
		if cur, gerr := h.orch.ConnectorInstallOf(c.Request().Context(), x.p, x.org, x.id); gerr == nil {
			x.v = cur
		}
		return h.xshow(c, http.StatusUnprocessableEntity, x, "settings", "", msg)
	}
	return h.xshow(c, http.StatusOK, x, "settings", "", "")
}

// detach drops the panel's 30 second request timeout and the client's
// cancel from the request: the service bounds a limits change, a move and a
// remove itself and goes on when the person leaves, and the drawer that
// answers is drawn on what is left, not on a dead context after a slow
// success.
func detach(c *echo.Context) {
	c.SetRequest(c.Request().WithContext(context.WithoutCancel(c.Request().Context())))
}

// POST <base>/limits (memory, cpu)
func (h *handler) xLimits(c *echo.Context) error {
	detach(c)
	x, err := h.xinst(c)
	if err != nil {
		return middleware.HTTPError(err)
	}
	mem, merr := strconv.Atoi(strings.TrimSpace(c.FormValue("memory")))
	cpu, cerr := strconv.ParseFloat(strings.TrimSpace(c.FormValue("cpu")), 64)
	switch {
	case merr != nil:
		return h.xdone(c, x, errs.Invalidf("memory", "Memory is a whole number of MB."))
	case cerr != nil:
		return h.xdone(c, x, errs.Invalidf("cpu", "CPU is a number of cores."))
	}
	v, err := h.orch.SetConnectorLimits(c.Request().Context(), x.p, x.org, x.id, mem, cpu)
	if err == nil {
		x.v = v
	}
	return h.xdone(c, x, err)
}

// POST <base>/node (node)
func (h *handler) xNode(c *echo.Context) error {
	detach(c)
	x, err := h.xinst(c)
	if err != nil {
		return middleware.HTTPError(err)
	}
	v, err := h.orch.MoveConnector(c.Request().Context(), x.p, x.org, x.id, c.FormValue("node"))
	if err == nil {
		x.v = v
	}
	return h.xdone(c, x, err)
}

// POST <base>/remove
func (h *handler) xRemove(c *echo.Context) error {
	detach(c)
	x, err := h.xinst(c)
	if err != nil {
		return middleware.HTTPError(err)
	}
	ctx := c.Request().Context()
	if x.org == nil && h.orch.IsTailscaleInstall(ctx, x.id) {
		note, err := h.orch.UninstallTailscale(ctx, x.p, x.id, c.FormValue("force") == "1")
		if err != nil {
			return h.xdone(c, x, err)
		}
		hamrmw.SetFlash(c, note, hamrmw.FlashInfo)
	} else if err := h.orch.RemoveConnectorInstall(ctx, x.p, x.org, x.id); err != nil {
		return h.xdone(c, x, err)
	}
	to := "/"
	if s := middleware.ScopeOf(c); s.Org != nil {
		to = "/" + s.Org.Slug
	}
	_, err = redirect(c, to)
	return err
}

// POST <base>/headscale-applied (hash): the owner put the records file in place.
func (h *handler) xApplied(c *echo.Context) error {
	x, err := h.xinst(c)
	if err != nil {
		return middleware.HTTPError(err)
	}
	if x.org != nil || !h.orch.IsTailscaleInstall(c.Request().Context(), x.id) {
		return middleware.HTTPError(errs.ErrNotFound)
	}
	err = h.orch.ApplyHeadscaleRecords(c.Request().Context(), x.p, strings.TrimSpace(c.FormValue("hash")))
	if err != nil {
		msg, ok := render.Refuse(c, "", err)
		if !ok {
			return middleware.HTTPError(err)
		}
		return h.xshow(c, http.StatusUnprocessableEntity, x, "status", "", msg)
	}
	return h.xshow(c, http.StatusOK, x, "status", "", "")
}

// GET <base>/logs/stream: ConnectorLogs takes no principal, so the route
// asks for the install first. A line is the connector's own text, drawn by
// LogLine's escaping.
func (h *handler) xLogStream(c *echo.Context) error {
	x, err := h.xinst(c)
	if err != nil {
		return middleware.HTTPError(err)
	}
	h.follow(c, x)
	g, release, err := stream.Open(c)
	if err != nil {
		return err
	}
	defer release()
	ctx := g.Context()
	lines, stop, err := h.orch.ConnectorLogs(ctx, x.id, 200)
	if err != nil {
		return middleware.HTTPError(cmp.Or(g.Refused(), err))
	}
	out, done := make(chan stream.HTML), make(chan struct{})
	go func() {
		defer close(out)
		tick := time.NewTicker(stream.Heartbeat)
		defer tick.Stop()
		for {
			select {
			case l, ok := <-lines:
				if !ok {
					return
				}
				b, err := render.Event(ctx, comp.LogLine(xLogLine(l)))
				if err != nil {
					return
				}
				select {
				case out <- b:
				case <-done:
					return
				}
			case <-tick.C:
				// on the heartbeat the right is read again: the log ends with it
				g.Ask()
			case <-done:
				return
			}
		}
	}()
	return stream.Lines(c, out, func() {
		close(done)
		stop()
	})
}

// xLogLine splits docker's stream mark and RFC 3339 timestamp off a line.
func xLogLine(l string) comp.LogLineView {
	rest := l
	for _, s := range []string{"O ", "E "} {
		if r, ok := strings.CutPrefix(l, s); ok {
			rest = r
		}
	}
	if ts, msg, ok := strings.Cut(rest, " "); ok {
		if at, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			return comp.NewLogLine(at, msg)
		}
	}
	return comp.NewLogLine(time.Time{}, l)
}

// GET <base>/live[?tab=status]: the open drawer's stream. "word" when what
// the header or the Settings tab shows moves (the drawer is drawn again
// while no field is dirty), and with tab=status the "status" region, sent at
// connect and whenever its markup changes. If the install becomes
// unavailable, the final event replaces its drawer.
func (h *handler) xLive(c *echo.Context) error {
	x, err := h.xinst(c)
	if err != nil {
		return middleware.HTTPError(err)
	}
	withStatus := c.QueryParam("tab") == "status"
	openedWithLifecycle := c.QueryParam("lifecycle") == "1"
	var last time.Time
	var word, sent string
	var over bool
	latest := h.follow(c, x)
	// gone replaces the drawer of an install the viewer no longer has
	gone := func(ctx context.Context) ([]stream.Msg, error) {
		over = true
		terminal := comp.DrawerView{Title: x.v.Label, Icon: "connector"}
		body, err := render.Event(ctx, comp.Drawer(terminal, xui.Gone(x.list)))
		if err != nil {
			return nil, err
		}
		return []stream.Msg{{Name: "gone", Body: body}, {Name: "end", Body: ""}}, nil
	}
	after := context.WithoutCancel(c.Request().Context())
	stream.OnRevoked(c, func() []stream.Msg {
		if over {
			return nil
		}
		ms, _ := gone(after)
		return ms
	})
	return stream.Watch(c, func(ctx context.Context) ([]stream.Msg, error) {
		if over { // the Gone line went out with the last poll: the stream ends
			return nil, stream.ErrEnd
		}
		if time.Since(last) < xLiveEvery {
			return nil, nil
		}
		last = time.Now()
		// so a change nobody signalled shows at this pace too
		if g, _, err := stream.Open(c); err == nil {
			g.Ask()
		}
		x.p = latest.Load()
		cur, err := h.orch.ConnectorInstallOf(ctx, x.p, x.org, x.id)
		switch {
		case lostAccess(err):
			return gone(ctx)
		case err != nil:
			if ctx.Err() != nil {
				return nil, err
			}
			return nil, nil // a failed read keeps the last view; the next poll tries again
		}
		x.v = cur
		var out []stream.Msg
		w := cur.Word() + "/" + cur.NodeID + "/" + strconv.Itoa(cur.MemoryMB) + "/" + strconv.FormatFloat(cur.CPU, 'f', -1, 64) +
			"/" + cur.Digest + "/" + cur.Version + "/" + strconv.Itoa(cur.Connections)
		if cur.Lifecycle != nil {
			w += "/lifecycle"
		}
		if (word != "" && w != word) || (word == "" && openedWithLifecycle != (cur.Lifecycle != nil)) {
			out = append(out, stream.Msg{Name: "word", Body: stream.HTML(w)})
		}
		word = w
		if withStatus {
			body, err := render.Event(ctx, xui.LiveStatus(h.xstatus(ctx, x)))
			if err != nil {
				return nil, err
			}
			if string(body) != sent {
				sent = string(body)
				out = append(out, stream.Msg{Name: "status", Body: body})
			}
		}
		return out, nil
	})
}

func (h *handler) mountInstall(site *echo.Group, a *middleware.Access) {
	for _, l := range []struct {
		path    string
		gate    echo.MiddlewareFunc
		applied echo.MiddlewareFunc // the Headscale acknowledgement's own gate
	}{
		{"/:org/-/xconnectors/:install", a.Require("connector.manage"), a.Require("connector.manage")},
		{"/-/xconnectors/:install", a.Authed(), a.Require("connector.admin")}, // the other routes check admin in xinst: anyone else is not found
	} {
		site.GET(l.path, h.xDrawer, l.gate)
		stream.GET(site, l.path+"/live", wire.Drawer, h.xLive, l.gate)
		site.GET(l.path+"/logs/stream", h.xLogStream, l.gate)
		site.POST(l.path+"/limits", h.xLimits, l.gate)
		site.POST(l.path+"/node", h.xNode, l.gate)
		site.POST(l.path+"/remove", h.xRemove, l.gate)
		site.GET(l.path+"/remove-plan", h.xRemovePlan, l.gate)
		site.POST(l.path+"/lifecycle/remove", h.xRemoveStart, l.gate)
		site.POST(l.path+"/lifecycle/retry", h.xRetryLifecycle, l.gate)
		site.POST(l.path+"/lifecycle/confirm-step", h.xRecoverLifecycle(h.orch.ConfirmConnectorLifecycleStep), l.gate)
		site.POST(l.path+"/lifecycle/resume", h.xRecoverLifecycle(h.orch.ResumeConnectorLifecycle), l.gate)
		site.POST(l.path+"/lifecycle/force-remove", h.xRecoverLifecycle(h.orch.ForceConnectorRemoval), l.gate)
		site.POST(l.path+"/headscale-applied", h.xApplied, l.applied)
	}
}
