package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/FyrmForge/hamr/pkg/htmx"
	hamrmw "github.com/FyrmForge/hamr/pkg/middleware"
	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/api/stream/wire"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	clusterui "github.com/FyrmForge/stackr/internal/ui/cluster"
	comp "github.com/FyrmForge/stackr/internal/ui/components"
	ui "github.com/FyrmForge/stackr/internal/ui/drawer/admin"
	"github.com/FyrmForge/stackr/internal/web/render"
)

var nodeTabs = []string{"overview", "metrics", "envs", "network", "tags", "security", "shell"}

const nodesBase = ui.Base + "/nodes"

// breakGlassWord is what the admin types to confirm a break glass.
const breakGlassWord = "break glass"

// mountNodes is the Nodes tab, the add-node steps and the node drawer. Every
// verb is node.manage, so the route's Require is the whole gate.
func (h *handler) mountNodes(g *echo.Group, a *middleware.Access) {
	m := a.Require("node.manage")
	h.mountPlacements(g, a)
	h.mountNodeShell(g, a)
	g.GET(nodesBase+"/add", h.addNode, m)
	g.POST(nodesBase+"/add", h.mintNode, m)
	g.GET(nodesBase+"/add/poll", h.pollNode, m)
	g.POST(nodesBase+"/pending/:node/confirm", h.act("nodes", func(c *echo.Context) (string, *service.Job, error) {
		ctx := c.Request().Context()
		n, err := h.orch.ConfirmJoin(ctx, middleware.Principal(c), c.Param("node"))
		if err != nil {
			return "", nil, err
		}
		// a node the bound server file names queues a re-plan, so a
		// placement waiting on it gets its node without a push
		if b, berr := h.orch.ServerConfigBinding(ctx); berr == nil && b.Repo != "" {
			return n.Name + " added. The server file is re-planning.", nil, nil
		}
		return n.Name + " added.", nil, nil
	}), m)
	g.POST(nodesBase+"/pending/:node/reject", h.act("nodes", func(c *echo.Context) (string, *service.Job, error) {
		return "Rejected.", nil, h.orch.RejectJoin(c.Request().Context(), middleware.Principal(c), c.Param("node"))
	}), m)
	g.GET(nodesBase+"/:node", h.nodeDrawer, m)
	stream.GET(g, nodesBase+"/:node/metrics/events", wire.Metrics, h.nodeMetricsEvents, m)
	g.POST(nodesBase+"/:node/tags", h.nodeAct("tags", "Saved.", func(c *echo.Context) error {
		f, err := c.FormValues()
		if err != nil {
			return echo.NewHTTPError(http.StatusBadRequest, "bad form")
		}
		var exits []string
		for _, x := range f["exit"] {
			if x != "" {
				exits = append(exits, x)
			}
		}
		return h.orch.SaveNodeTags(c.Request().Context(), middleware.Principal(c), c.Param("node"), f["tag"], exits)
	}), m)
	g.POST(nodesBase+"/:node/public-ip", h.nodePublicIP, m)
	h.mountAddress(g, m)
	g.POST(nodesBase+"/default-ingress/preview", h.previewIngress, m)
	g.POST(nodesBase+"/default-ingress", h.act("traffic", func(c *echo.Context) (string, *service.Job, error) {
		_, err := h.orch.SetDefaultIngress(c.Request().Context(), middleware.Principal(c), c.FormValue("node"), c.FormValue("confirm"))
		return "Default ingress saved.", nil, err
	}), m)
	g.POST(nodesBase+"/default-exit", h.act("traffic", func(c *echo.Context) (string, *service.Job, error) {
		_, err := h.orch.SetDefaultExit(c.Request().Context(), middleware.Principal(c), c.FormValue("node"))
		return "Default exit saved.", nil, err
	}), m)
	g.POST(nodesBase+"/:node/rejoin", func(c *echo.Context) error {
		out, err := h.orch.RejoinNode(c.Request().Context(), middleware.Principal(c), c.Param("node"))
		if err != nil {
			return h.nodeAnswer(c, "security", "", err)
		}
		c.Set("rejoin", out)
		return h.nodeAnswer(c, "security", "New join command below.", nil)
	}, m)
	g.POST(nodesBase+"/rotate", h.act("keys", func(c *echo.Context) (string, *service.Job, error) {
		err := h.orch.RotateNodeKeys(c.Request().Context(), middleware.Principal(c), "")
		return "Rotating every node's keys, one at a time. The security log shows each.", nil, err
	}), m)
	g.POST(nodesBase+"/rotate-every", h.act("keys", func(c *echo.Context) (string, *service.Job, error) {
		days, err := strconv.Atoi(c.FormValue("days"))
		if err != nil {
			return "", nil, errs.Invalidf("days", "Use a whole number of days.")
		}
		if err := h.orch.SetRotateSchedule(c.Request().Context(), middleware.Principal(c), days); err != nil {
			return "", nil, err
		}
		if days == 0 {
			return "Scheduled key rotation is off.", nil, nil
		}
		return fmt.Sprintf("Keys rotate every %d days.", days), nil, nil
	}), m)
	g.POST(nodesBase+"/trust/rotate-root", h.act("keys", func(c *echo.Context) (string, *service.Job, error) {
		err := h.orch.RotateRoot(c.Request().Context(), middleware.Principal(c))
		return "Rotating the root. Every node gets a new certificate; the security log shows each step.", nil, err
	}), m)
	g.POST(nodesBase+"/trust/finish-rollover", h.act("keys", func(c *echo.Context) (string, *service.Job, error) {
		err := h.orch.FinishRollover(c.Request().Context(), middleware.Principal(c))
		return "Rollover finished. Nodes still on the old root need a rejoin.", nil, err
	}), m)
	g.POST(nodesBase+"/trust/revoke-controller-cert", h.act("keys", func(c *echo.Context) (string, *service.Job, error) {
		err := h.orch.RevokeControllerCert(c.Request().Context(), middleware.Principal(c))
		return "Replacing the controller certificate. Workers stop accepting the old one within minutes.", nil, err
	}), m)
	g.POST(nodesBase+"/trust/break-glass", h.act("keys", func(c *echo.Context) (string, *service.Job, error) {
		if c.FormValue("confirm") != breakGlassWord {
			return "", nil, errs.Invalidf("confirm", "type %q to confirm", breakGlassWord)
		}
		if c.FormValue("backup") != "" {
			_, err := h.orch.BackupEveryNode(c.Request().Context(), middleware.Principal(c))
			return "Backups queued; break glass once they finish.", nil, err
		}
		err := h.orch.BreakGlass(c.Request().Context(), middleware.Principal(c))
		return "Break glass done. Get a rejoin command for each node below.", nil, err
	}), m)
	g.POST(nodesBase+"/:node/trust-rejoin", func(c *echo.Context) error {
		out, err := h.orch.RejoinNode(c.Request().Context(), middleware.Principal(c), c.Param("node"))
		if err != nil {
			return h.answer(c, "keys", "", extra{}, err)
		}
		c.Set("rejoin", out)
		return h.answer(c, "keys", "New join command below.", extra{}, nil)
	}, m)
	g.POST(nodesBase+"/:node/rotate", func(c *echo.Context) error {
		err := h.orch.RotateNodeKeys(c.Request().Context(), middleware.Principal(c), c.Param("node"))
		return h.nodeAnswer(c, "security", "Rotating keys. The security log shows when it is done.", err)
	}, m)
	g.POST(nodesBase+"/:node/disk/probe", h.diskProbe, m)
	g.POST(nodesBase+"/:node/disk/state", h.diskState, m)
	g.POST(nodesBase+"/:node/disk/add", h.diskAdd, m)
	g.POST(nodesBase+"/:node/disk/choose", h.diskChoose, m)
	g.POST(nodesBase+"/:node/disk/pick", h.diskPick, m)
	g.POST(nodesBase+"/:node/disk/format/plan", h.diskFormatPlan, m)
	g.POST(nodesBase+"/:node/disk/format", h.diskFormat, m)
	g.POST(nodesBase+"/:node/disk/grow", h.nodeJob("overview", "Growing the disk.", func(c *echo.Context) (service.Job, error) {
		return h.orch.GrowNodeDisk(c.Request().Context(), middleware.Principal(c), c.Param("node"))
	}), m)
	g.POST(nodesBase+"/:node/disk/adopt/plan", h.diskAdoptPlan, m)
	g.POST(nodesBase+"/:node/disk/adopt", h.diskAdopt, m)
	g.POST(nodesBase+"/:node/disk/adopt/discard-copy", h.diskAdoptDiscard, m)
	g.POST(nodesBase+"/:node/disk/forget", h.diskForget, m)
	g.POST(nodesBase+"/:node/disk/move-all/plan", h.diskMoveAllPlan, m)
	g.POST(nodesBase+"/:node/disk/move-all", h.diskMoveAll, m)
	g.POST(nodesBase+"/:node/disk/move-observe/plan", h.diskMoveObservePlan, m)
	g.POST(nodesBase+"/:node/disk/move-observe", h.diskMoveObserve, m)
	g.POST(nodesBase+"/:node/disk/move-paneldb/plan", h.diskMovePanelPlan, m)
	g.POST(nodesBase+"/:node/disk/move-paneldb", h.diskMovePanel, m)
	g.POST(nodesBase+"/:node/disk/move-paneldb/remove-old", h.diskRemoveOldCopy, m)
	g.POST(nodesBase+"/:node/disk/check", h.nodeJob("overview", "Disk check queued.", func(c *echo.Context) (service.Job, error) {
		return h.orch.CheckNodeDisk(c.Request().Context(), middleware.Principal(c), c.Param("node"))
	}), m)
	g.POST(nodesBase+"/:node/remove", h.nodeJob("security", "Node removal queued.", func(c *echo.Context) (service.Job, error) {
		return h.orch.RemoveNode(c.Request().Context(), middleware.Principal(c), c.Param("node"))
	}), m)
	g.POST(nodesBase+"/:node/backup", h.nodeJob("overview", "Node backup queued.", func(c *echo.Context) (service.Job, error) {
		return h.orch.BackupNode(c.Request().Context(), middleware.Principal(c), c.Param("node"))
	}), m)
	// An offline node is forgotten at once: the Nodes section. One still online
	// is cleaned by a job first: its drawer, with the job.
	g.POST(nodesBase+"/:node/forget", func(c *echo.Context) error {
		j, err := h.orch.ForgetNode(c.Request().Context(), middleware.Principal(c), c.Param("node"), c.FormValue("confirm"))
		switch {
		case err != nil:
			return h.nodeAnswer(c, "security", "", err)
		case j.ID != "":
			c.Set("job", j)
			return h.nodeAnswer(c, "security", "Cleaning the box, then forgetting the node.", nil)
		}
		// the drawer it was asked from shows a node that is gone: the page
		hamrmw.SetFlash(c, "Node forgotten.", hamrmw.FlashSuccess)
		return respond.Redirect(c, ui.Href("nodes"))
	}, m)
}

// nodeJob runs an action that queues a job and answers the node drawer on a
// tab with the job's status; a refusal answers it with the banner.
func (h *handler) nodeJob(tab, note string, do func(*echo.Context) (service.Job, error)) echo.HandlerFunc {
	return func(c *echo.Context) error {
		j, err := do(c)
		if err != nil {
			return h.nodeAnswer(c, tab, "", err)
		}
		c.Set("job", j)
		return h.nodeAnswer(c, tab, note, nil)
	}
}

// nodeAct runs an action and answers the node drawer on a tab.
func (h *handler) nodeAct(tab, note string, do func(*echo.Context) error) echo.HandlerFunc {
	return func(c *echo.Context) error {
		n := note
		err := do(c)
		if err != nil {
			n = ""
		}
		return h.nodeAnswer(c, tab, n, err)
	}
}

// GET /-/admin/nodes/add
func (h *handler) addNode(c *echo.Context) error {
	// the plan's "Add this node" link prefills the name and tags from the file
	var tags []string
	for _, t := range strings.Split(c.QueryParam("tags"), ",") {
		if t = strings.TrimSpace(t); t != "" {
			tags = append(tags, t)
		}
	}
	v, err := h.step1(c, strings.TrimSpace(c.QueryParam("name")), tags, nil)
	if err != nil {
		return middleware.HTTPError(err)
	}
	return h.answer(c, "nodes", "", extra{adder: v}, nil)
}

// step1 is the first add-node step; refused is the mint's refusal.
func (h *handler) step1(c *echo.Context, name string, picked []string, refused error) (*ui.AddNodeView, error) {
	v := &ui.AddNodeView{
		Step: 1, Name: name, Picked: picked, Tags: service.NodeTags,
		Create: nodesBase + "/add", Cancel: ui.Href("nodes"),
	}
	if refused == nil {
		return v, nil
	}
	if v.Picked == nil {
		v.Picked = []string{} // all unticked stays unticked, storage is only the first default
	}
	msg, ok := render.Refused(refused)
	if !ok {
		return nil, refused
	}
	v.Error = msg
	return v, nil
}

// POST /-/admin/nodes/add
func (h *handler) mintNode(c *echo.Context) error {
	f, err := c.FormValues()
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "bad form")
	}
	name := strings.TrimSpace(f.Get("name"))
	out, err := h.orch.CreateJoinToken(c.Request().Context(), middleware.Principal(c), service.JoinTokenSpec{
		NodeName: name, Tags: f["tag"],
	})
	if err != nil {
		v, err := h.step1(c, name, f["tag"], err)
		if err != nil {
			return middleware.HTTPError(err)
		}
		return h.answer(c, "nodes", "", extra{adder: v}, nil)
	}
	return h.answer(c, "nodes", "", extra{adder: &ui.AddNodeView{
		Step: 2, Name: out.NodeName, Command: out.OneLine, TwoStep: out.TwoStep,
		Expires: "in " + fmt.Sprint(int(time.Until(out.ExpiresAt).Round(time.Minute).Minutes())) + " minutes",
		Poll:    nodesBase + "/add/poll?name=" + url.QueryEscape(out.NodeName) + "&until=" + fmt.Sprint(out.ExpiresAt.Unix()),
		Cancel:  ui.Href("nodes"),
	}}, nil)
}

// GET /-/admin/nodes/add/poll: 204 until the machine has called in, then
// step three in place of step two.
func (h *handler) pollNode(c *echo.Context) error {
	p, err := h.orch.PendingNodeByName(c.Request().Context(), c.QueryParam("name"))
	if errors.Is(err, errs.ErrNotFound) {
		// The join command is dead past its expiry: 286 stops htmx polling.
		if until, _ := strconv.ParseInt(c.QueryParam("until"), 10, 64); until > 0 && time.Now().Unix() > until {
			return respond.HTML(c, 286, ui.AddNode(ui.AddNodeView{Step: 2, Name: c.QueryParam("name"), Expired: true, Cancel: ui.Href("nodes")}))
		}
		return c.NoContent(http.StatusNoContent)
	}
	if err != nil {
		return middleware.HTTPError(err)
	}
	r := pendingRow(p)
	return respond.HTML(c, http.StatusOK, ui.AddNode(ui.AddNodeView{Step: 3, Name: p.Name, Pending: &r}))
}

// pendingRow is a machine waiting for a confirm, as the add steps and the
// Nodes tab show it. System is "" when it reported nothing.
func pendingRow(p service.PendingNode) ui.PendingRow {
	var sys []string
	if p.Facts.Kernel != "" {
		sys = append(sys, p.Facts.Kernel)
	}
	if p.Facts.CPUs > 0 {
		sys = append(sys, fmt.Sprintf("%d cores", p.Facts.CPUs))
	}
	if p.Facts.MemBytes > 0 {
		sys = append(sys, gb(p.Facts.MemBytes))
	}
	return ui.PendingRow{
		Name: p.Name, System: strings.Join(sys, " · "), Addresses: p.Addresses, Tags: p.Tags,
		Requested: ago(p.RequestedAt),
		Confirm:   nodesBase + "/pending/" + p.ID + "/confirm",
		Reject:    nodesBase + "/pending/" + p.ID + "/reject",
	}
}

func gb(b uint64) string { return fmt.Sprintf("%.0f GB", float64(b)/(1<<30)) }

func (h *handler) nodesTab(c *echo.Context, x extra) (templ.Component, error) {
	ctx := c.Request().Context()
	lost, err := h.orch.LostEnvs(ctx)
	if err != nil {
		return nil, err
	}
	v := ui.NodesView{Add: nodesBase + "/add", Adder: x.adder, Placements: ui.Href("placements")}
	rows, err := h.nodeRows(c)
	if err != nil {
		return nil, err
	}
	v.Rows = rows
	knobs, err := h.settings(c, "nodes", nil)
	if err != nil {
		return nil, err
	}
	v.Knobs = &knobs
	ps, err := h.orch.PendingNodes(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range ps {
		// the open add steps already show the one they wait for
		if x.adder == nil || x.adder.Name != p.Name {
			v.Pending = append(v.Pending, pendingRow(p))
		}
	}
	for _, l := range lost {
		v.Lost = append(v.Lost, ui.LostEnvRow{Path: l.Path, Node: l.Node, Placement: l.Placement, Volumes: l.Volumes})
	}
	return ui.Nodes(v), nil
}

// nodeRows is the Nodes list's rows, with the node shell switch as it is stored now.
func (h *handler) nodeRows(c *echo.Context) ([]ui.NodeRow, error) {
	ctx := c.Request().Context()
	ns, err := h.orch.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	shell, err := h.orch.NodeShellOn(ctx)
	if err != nil {
		return nil, err
	}
	var rows []ui.NodeRow
	for _, n := range ns {
		dk, err := h.orch.NodeDisk(ctx, n.ID)
		if err != nil {
			return nil, err
		}
		r := ui.NodeRow{
			Name: n.Name, Role: n.Role, Status: n.Status, Tags: n.Tags, Envs: n.Envs,
			Open: nodesBase + "/" + n.ID, Push: "?drawer=node:" + n.ID, Hint: ui.NodeHint(n.Status, n.Stalled),
			Shell: shell,
		}
		switch {
		case dk.State == "missing": // one badge for both: the disk has failed
			r.DiskState = "failed"
		case dk.State == "ready" && erroring(ctx, h.orch, n.ID):
			r.DiskState = "failed"
		case dk.State != "ready": // a ready disk shows nothing
			r.DiskState = dk.State
		}
		rows = append(rows, r)
	}
	return rows, nil
}

// trafficTab is the default ingress and exit (with more than one node),
// then the external routes.
func (h *handler) trafficTab(c *echo.Context, x extra) (templ.Component, error) {
	ctx := c.Request().Context()
	ns, err := h.orch.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	var v ui.TrafficView
	if len(ns) > 1 {
		d := &ui.DefaultsView{IngressAction: nodesBase + "/default-ingress/preview", Preview: x.ingress, ExitAction: nodesBase + "/default-exit"}
		if id, err := h.orch.DefaultIngress(ctx); err == nil {
			d.Ingress = id
		}
		d.Exit = h.orch.DefaultExit(ctx)
		if dv, err := h.orch.Defaults(ctx); err == nil && dv.ExitGone {
			d.ExitGone = dv.Exit
		}
		if f := refill(c, d.IngressAction); f != nil {
			d.Ingress = f.Get("node")
		}
		if f := refill(c, d.ExitAction); f != nil {
			d.Exit = f.Get("node")
		}
		for _, n := range ns {
			o := ui.Option{Value: n.ID, Label: n.Name}
			if slices.Contains(n.Tags, "ingress") {
				d.IngressNodes = append(d.IngressNodes, o)
			}
			if slices.Contains(n.Tags, "egress") {
				d.ExitNodes = append(d.ExitNodes, o)
			}
		}
		v.Defaults = d
	}
	rs, err := h.orch.ExternalRoutes(ctx)
	v.Routes = ui.RoutesView{Add: ui.Base + "/routes"}
	if f := refill(c, v.Routes.Add); f != nil {
		v.Routes.Draft = ui.Route{Host: f.Get("route_host"), Mode: f.Get("route_mode"), Target: f.Get("route_target"), Insecure: f.Get("route_insecure") != ""}
	}
	for _, r := range rs {
		v.Routes.Rows = append(v.Routes.Rows, ui.Route{
			Host:     r.Host,
			Mode:     r.Mode,
			Target:   r.Target,
			Insecure: r.Insecure,
			Remove: comp.ConfirmView{
				Button:  "Remove",
				Title:   "Remove the route for " + r.Host + "?",
				Warning: "The host stops being served.",
				Action:  ui.Base + "/routes/" + r.ID + "/delete",
				Target:  ui.Target,
			},
		})
	}
	return ui.Traffic(v), err
}

// keysTab is every key the server holds: master, recovery, the node tunnel
// keys (with more than one node) and the cluster root.
func (h *handler) keysTab(c *echo.Context) (templ.Component, error) {
	ctx := c.Request().Context()
	v := ui.KeysView{Master: h.masterKeyView(), Recovery: h.recoveryView()}
	ns, err := h.orch.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	if len(ns) > 1 {
		v.Tunnel = ui.TunnelKeysView{Every: nodesBase + "/rotate-every", Rotate: comp.ConfirmView{
			Button: "Rotate all now", Title: "Rotate every node's keys?", Quiet: true, Primary: true,
			Warning: "Nodes are rotated one at a time, which can take a while.",
			Action:  nodesBase + "/rotate", Target: ui.Target,
		}, Days: strconv.Itoa(h.orch.RotateSchedule(ctx))}
		if f := refill(c, v.Tunnel.Every); f != nil {
			v.Tunnel.Days = f.Get("days")
		}
	}
	if v.Trust, err = h.trustView(c); err != nil {
		return nil, err
	}
	return ui.Keys(v), nil
}

// POST /-/admin/nodes/default-ingress/preview: where each host that would
// enter by the node points now, then the typed-name confirm.
func (h *handler) previewIngress(c *echo.Context) error {
	p, err := h.orch.IngressSwitchPlan(c.Request().Context(), middleware.Principal(c), c.FormValue("node"))
	if err != nil {
		return h.answer(c, "traffic", "", extra{}, err)
	}
	v := &ui.IngressPreview{Node: p.Node, Cancel: ui.Href("traffic")}
	for _, ho := range p.Hosts {
		r := ui.IngressHostRow{Host: ho.Host, OK: ho.OK}
		switch {
		case ho.Error != "":
			r.Points = "lookup failed: " + ho.Error
		case ho.OK:
			r.Points = "points here"
		default:
			r.Points = "points to " + strings.Join(ho.Points, ", ")
		}
		v.Hosts = append(v.Hosts, r)
		if ho.Panel {
			v.PanelNote = "The panel moves to " + p.Node + "."
		}
	}
	vals, _ := json.Marshal(map[string]string{"node": p.Node, "confirm": p.Node})
	v.Confirm = comp.ConfirmView{
		Button: "Move default ingress", Title: "Move the default ingress to " + p.Node + "?",
		Warning: "The panel and every route without its own ingress enter by " + p.Node + ".",
		Kept:    []string{"apps running on every node"},
		Word:    p.Node, Action: nodesBase + "/default-ingress", Target: ui.Target, Vals: string(vals),
	}
	return h.answer(c, "traffic", "", extra{ingress: v}, nil)
}

// trustView is the cluster trust section: the root, the buttons with what
// each one costs, and the nodes break glass left unjoined.
func (h *handler) trustView(c *echo.Context) (ui.TrustView, error) {
	t, err := h.orch.ClusterTrust(c.Request().Context(), middleware.Principal(c))
	if err != nil {
		return ui.TrustView{}, err
	}
	v := ui.TrustView{
		Fingerprint: t.Fingerprint, Created: t.CreatedAt, Expires: t.ExpiresAt, RollingOver: t.RollingOver,
	}
	if t.RolloverStartedAt != nil {
		v.Since = *t.RolloverStartedAt
	}
	if t.BreakGlassAt != nil {
		v.BreakGlassAt = *t.BreakGlassAt
	}
	for _, n := range t.OnOldRoot {
		v.OnOldRoot = append(v.OnOldRoot, n.Name)
	}
	const act = nodesBase + "/trust/"
	v.Rotate = comp.ConfirmView{
		Button: "Rotate root", Title: "Rotate the root?", Quiet: true, Primary: true,
		Warning: "Every node gets a new certificate. Nothing stops while it runs.",
		Action:  act + "rotate-root", Target: ui.Target,
	}
	v.Finish = comp.ConfirmView{
		Button: "Finish rollover now", Title: "Finish the rollover now?", Quiet: true,
		Warning: "The old root stops working. Nodes still on it need a rejoin.",
		Action:  act + "finish-rollover", Target: ui.Target,
	}
	v.RevokeController = comp.ConfirmView{
		Button: "Revoke controller certificate", Title: "Revoke the controller certificate?", Quiet: true,
		Warning: "The controller gets a new certificate. Workers stop accepting the old one.",
		Action:  act + "revoke-controller-cert", Target: ui.Target,
	}
	v.BreakGlass = comp.ConfirmView{
		Button: "Break glass", Title: "Break glass?",
		Warning: "Tunnels between nodes stop until each node rejoins. Apps keep running where they are. Deploys and traffic between nodes stop.",
		Kept:    []string{"apps running on every node", "node names, envs and addresses"},
		Word:    breakGlassWord, Action: act + "break-glass", Target: ui.Target,
		Vals: `{"confirm":"` + breakGlassWord + `"}`,
		Body: ui.BreakGlassBody(), Include: "input[name=backup]",
	}
	cmd, _ := c.Get("rejoin").(service.JoinTokenOut)
	for _, n := range t.NotRejoined {
		r := ui.NotRejoinedRow{Name: n.Name, Rejoin: nodesBase + "/" + n.ID + "/trust-rejoin"}
		if cmd.Command != "" && c.Param("node") == n.ID {
			r.Command, r.TwoStep = cmd.OneLine, cmd.TwoStep
			r.Expires = "in " + fmt.Sprint(int(time.Until(cmd.ExpiresAt).Round(time.Minute).Minutes())) + " minutes"
		}
		v.NotRejoined = append(v.NotRejoined, r)
	}
	return v, nil
}

// GET …/nodes/:node/metrics/events: the Metrics tab's new points.
func (h *handler) nodeMetricsEvents(c *echo.Context) error {
	s, err := h.orch.NodeScope(c.Request().Context(), c.Param("node"))
	if err != nil {
		return middleware.HTTPError(err)
	}
	return render.MetricsEvents(c, h.orch, s)
}

// nodeDrawer: a plain load (the link opened in a new tab) lands on the
// Nodes section with the drawer open over it.
func (h *handler) nodeDrawer(c *echo.Context) error {
	if !htmx.IsHTMX(c.Request()) {
		q := url.Values{"drawer": {"node:" + c.Param("node")}}
		if t := c.QueryParam("tab"); t != "" {
			q.Set("tab", t)
		}
		return c.Redirect(http.StatusSeeOther, ui.Href("nodes")+"?"+q.Encode())
	}
	return h.nodeAnswer(c, c.QueryParam("tab"), "", nil)
}

func (h *handler) nodeAnswer(c *echo.Context, tab, note string, actErr error) error {
	ctx := c.Request().Context()
	d, err := h.orch.NodeDetail(ctx, c.Param("node"))
	if err != nil {
		return middleware.HTTPError(err)
	}
	if !contains(nodeTabs, tab) {
		tab = nodeTabs[0]
	}
	base := nodesBase + "/" + d.ID
	f := comp.DrawerView{
		Node: "node:" + d.ID, Title: d.Name, Kind: d.Role, Base: base, Tabs: nodeTabs, Tab: tab,
		Note: note,
	}
	status := http.StatusOK
	if actErr != nil {
		msg, ok := render.Refused(actErr)
		if !ok {
			return middleware.HTTPError(actErr)
		}
		f.Error, status = msg, http.StatusUnprocessableEntity
		c.Set(refusedKey, true)
	}
	if _, ok := c.Get(addrErrKey).(string); ok {
		status = http.StatusUnprocessableEntity
	}
	v, err := h.nodeView(c, d, base, tab)
	if err != nil {
		return middleware.HTTPError(err)
	}
	return respond.HTML(c, status, comp.Drawer(f, ui.NodeBody(tab, v)))
}

func (h *handler) nodeView(c *echo.Context, d service.NodeDetail, base, tab string) (ui.NodeView, error) {
	v := ui.NodeView{
		ID: d.ID, Name: d.Name, Role: d.Role, Status: d.Status, Hint: ui.NodeHint(d.Status, d.Stalled), Controller: d.Controller, Tags: d.Tags,
		Range: d.Range, WGAddress: d.WGAddress, AllTags: service.NodeTags, TagsAction: base + "/tags",
	}
	v.Address = h.nodeAddressView(c, d, base)
	ctx := c.Request().Context()
	down, err := h.orch.DownIngressDomains(ctx, d.ID)
	if err != nil {
		return v, err
	}
	for _, x := range down {
		v.DownDomains = append(v.DownDomains, ui.DownDomainRow{
			Host: x.Host, Env: x.Org + "/" + x.Stack + "/" + x.Env,
			Move: "/" + x.Org + "/" + x.Stack + "/" + x.Env + "/-/drawer?tab=settings&open=placement",
		})
	}
	if c.QueryParam("tab") == "metrics" {
		r := comp.MetricRange(c.QueryParam("range"))
		in := service.MetricsIn{}
		in.Range, _ = time.ParseDuration(r)
		s, err := h.orch.NodeMetrics(ctx, d.ID, in)
		if err != nil {
			return v, err
		}
		v.Metrics = render.MetricsLive(h.orch, s, r, base+"?tab=metrics", base+"/metrics/events")
		v.MemTotal, v.DiskTotal = lastBytes(s, "mem_total"), lastBytes(s, "disk_total")
	}
	live, err := h.orch.NodeLive(ctx, d.ID)
	if err != nil {
		return v, err
	}
	v.Behind, v.TooOld, v.CertExpired = live.Behind, live.TooOld, live.CertExpired
	for _, w := range live.Warnings {
		v.Warnings = append(v.Warnings, ui.WarningRow{Detail: w.Detail, Critical: w.Severity == service.SevCritical})
	}
	if info, err := h.orch.GetNode(ctx, d.ID); err == nil {
		if label, ok := render.ProxyNote(info.Proxy); ok {
			v.Warnings = append(v.Warnings, ui.WarningRow{Detail: label + ". " + info.Proxy.Reason})
		}
	}
	// a move job is shown once, by the node disk's move lines
	if j, ok := c.Get("job").(service.Job); ok && j.Kind != "volume-to-disk" {
		jv := render.JobView("", j)
		// the drawer reloads when the job ends, which drops the note its action left
		jv.Refresh = base + "?tab=" + tab
		v.Job = &jv
	}
	if d.Status == "online" {
		v.Backup = base + "/backup"
	}
	if tab == "shell" {
		if v.Shell, err = h.shellView(c, d, "", false); err != nil {
			return v, err
		}
	}
	v.Live = base + "?tab=overview"
	if tab == nodeTabs[0] { // only the overview shows the disk
		if v.NodeDisk, err = h.nodeDisk(c, d, base, live); err != nil {
			return v, err
		}
	}
	gs, err := h.orch.NodeBackups(ctx, d.ID)
	if err != nil {
		return v, err
	}
	for _, g := range gs {
		r := ui.BackupGroupRow{Label: g.Label, Status: g.Status, Dest: g.Dest, Warning: g.Warning, Error: g.Error}
		for _, bv := range g.Volumes {
			r.Volumes = append(r.Volumes, ui.BackupVolumeRow{
				Volume: bv.Volume, Where: bv.Where, Method: bv.Method, Status: bv.Status, Error: bv.Error,
				Size: render.Size(bv.SizeBytes),
			})
		}
		v.Backups = append(v.Backups, r)
	}
	if f := live.Facts; f != nil {
		v.HasFacts = true
		v.Arch, v.Version, v.Cores, v.Mem = f.Arch, f.Version, f.CPUs, gb(f.MemBytes)
		v.Kernel, v.Docker = f.Kernel, f.Docker
		v.Uptime = uptime(time.Duration(f.UptimeS) * time.Second)
		v.Disk = render.Size(int64(f.DiskFree)) + " free"
	}
	v.LastSeen = ago(live.LastSeen)
	for _, i := range live.Ifaces {
		v.Ifaces = append(v.Ifaces, ui.IfaceRow{Group: i.Group, Name: i.Name, Addr: i.Addr, Label: i.Label})
	}
	tuns, err := h.orch.NodeTunnels(ctx, d.ID)
	if err != nil {
		return v, err
	}
	for _, t := range tuns {
		v.Tunnels = append(v.Tunnels, tunnelRow(d.ID, t))
	}
	x, err := h.orch.NodeExits(c.Request().Context(), d.ID)
	if err != nil {
		return v, err
	}
	picks := x.Ladder
	if len(picks) == 0 && x.Suggested != "" {
		picks = []string{x.Suggested}
	}
	copy(v.Exits[:], picks)
	if f := refill(c, v.TagsAction); f != nil {
		v.Tags = f["tag"]
		clear(v.Exits[:])
		copy(v.Exits[:], f["exit"])
	}
	for _, o := range x.Options {
		v.ExitNodes = append(v.ExitNodes, ui.Option{Value: o.Name, Label: o.Name})
	}
	if d.Controller {
		routes := "routes"
		if d.RoutesServed == 1 {
			routes = "route"
		}
		v.RoutesNote = fmt.Sprintf("%s serves the panel and %d %s.", d.Name, d.RoutesServed, routes)
	}
	for _, e := range d.EnvList {
		v.Envs = append(v.Envs, ui.NodeEnvRow{Path: e.Path, Pin: e.Pin, Tiles: e.Tiles})
	}
	var newest time.Time // the newest valid cert's expiry
	for _, ce := range d.Certs {
		st := "valid"
		switch {
		case ce.Revoked:
			st = "revoked"
		case time.Now().After(ce.NotAfter):
			st = "expired"
		case ce.NotAfter.After(newest):
			newest = ce.NotAfter
		}
		v.Certs = append(v.Certs, ui.CertRow{
			Serial: ce.Serial, State: st,
			Issued: ce.IssuedAt, Expires: ce.NotAfter.Format("2006-01-02"),
			RenewFrom: ce.RenewFrom.Format("02-01"),
		})
	}
	if !newest.IsZero() {
		v.CertExpiry = newest.Format("2006-01-02")
	}
	v.Rotate = base + "/rotate"
	if !d.Controller {
		v.Rejoin = base + "/rejoin"
		if out, ok := c.Get("rejoin").(service.JoinTokenOut); ok {
			v.JoinCommand, v.JoinTwoStep = out.OneLine, out.TwoStep
			v.JoinExpires = "in " + fmt.Sprint(int(time.Until(out.ExpiresAt).Round(time.Minute).Minutes())) + " minutes"
		}
		fx, err := h.orch.ForgetExits(c.Request().Context(), d.ID)
		if err != nil {
			return v, err
		}
		vals, _ := json.Marshal(map[string]string{"confirm": d.Name})
		fb := ui.ForgetBody{Name: d.Name, NoInternet: fx.NoInternet, DefaultExit: fx.DefaultExit}
		for _, e := range fx.Lost {
			fb.Lost = append(fb.Lost, e.Path)
		}
		v.Remove = comp.ConfirmView{
			Button: "Remove node", Title: "Remove " + d.Name + "?",
			Warning: "Refused while envs, a placement or a default role still sit on " + d.Name + ": move them first. Then it stops everything on " + d.Name + ", backs it up, checks the backups, then cleans the box and removes it. A failed backup stops here and starts the apps again.",
			Kept:    []string{"the backups, and the volumes and images on the box"},
			Action:  base + "/remove", Target: "#" + comp.DrawerRoot,
		}
		v.Forget = comp.ConfirmView{
			Button: "Forget node", Title: "Forget " + d.Name + "?",
			Warning: "Use this only if " + d.Name + " is gone for good. If it still answers, its containers, networks and tunnel come off first.",
			Kept:    []string{"its envs' rows and settings, listed as lost until you redeploy them", "the volumes on the box"},
			Word:    d.Name, Action: base + "/forget", Target: "#" + comp.DrawerRoot,
			Vals: string(vals),
			Body: ui.ForgetWarning(fb),
		}
	}
	return v, nil
}

// tunnelRow is one peer of the node: who dials, the ping, and the tunnel
// drawer that opens in place.
func tunnelRow(self string, t service.NodeTunnel) ui.TunnelRow {
	l := t.Link
	me, peer := l.Ends[0], l.Ends[1]
	if l.B == self {
		me, peer = peer, me
	}
	r := ui.TunnelRow{Name: t.PeerName, Open: clusterui.TunnelDrawer(self, t.Peer)}
	switch {
	case l.Via != "":
		r.Dials = "via " + l.Via
	case me.Dials && peer.Dials:
		r.Dials = "both dial"
	case me.Dials:
		r.Dials = "this node dials"
	case peer.Dials:
		r.Dials = t.PeerName + " dials"
	}
	if l.MS >= 0 {
		r.Ping = strconv.FormatFloat(l.MS, 'f', -1, 64) + " ms"
	}
	return r
}

// ago is render.Ago.
func ago(t time.Time) string { return render.Ago(t) }

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// uptime reads "11 days", "3 h 20 min", "5 min".
func uptime(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%d days", int(d/(24*time.Hour)))
	case d >= time.Hour:
		return fmt.Sprintf("%d h %d min", int(d/time.Hour), int(d%time.Hour/time.Minute))
	}
	return fmt.Sprintf("%d min", int(d/time.Minute))
}

// lastBytes is measure m's newest value in s as bytes, "" when it has none.
func lastBytes(s service.Series, m string) string {
	xs := s[m]
	if len(xs) == 0 {
		return ""
	}
	return service.HumanBytes(int64(xs[len(xs)-1].V))
}

// erroring is whether the node's disk is latched erroring. A read that fails
// shows it as failed: the page never says "fine" for a disk it could not read.
func erroring(ctx context.Context, o *service.Orchestrator, nodeID string) bool {
	e, err := o.DiskErroring(ctx, nodeID)
	return e || err != nil
}
