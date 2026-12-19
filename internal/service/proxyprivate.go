package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"time"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/route"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/vip"
	"github.com/FyrmForge/stackr/internal/worker"
)

// proxyprivate.go is the proxy's side of the private way in: which hosts the
// public listeners close, where the private listener binds, and the attach
// of the controller's proxy to the connector's network. The listener is the
// lock: it exists only once its address is confirmed on the proxy, and a
// host that cannot be served privately stays closed, never public.

const (
	// closedHostsKey keeps the last complete list of closed hosts, so an
	// incomplete plan (a host that could not be resolved) never opens one.
	closedHostsKey = "proxy.closed_hosts"
	// privateProblem is the alert key prefix of a private listener that
	// could not be set up, one per node.
	privateProblem = "proxy.private."
)

// privateTarget is where the bound install's private listener belongs: on
// the default ingress node, bridged on the controller, host networked on a
// worker.
type privateTarget struct {
	Install store.ConnectorInstall
	Node    string
	HostNet bool
	Addr    netip.AddrPort
	Subnet  netip.Prefix // the install's block: the one source a PROXY header is believed from
	Net     string       // the install's network on Node
}

// privateTargetOf is the listener of the bound install. ok is false when
// there is no binding, its install is gone, it does not run on the default
// ingress node or has no block yet. active is false while the binding is
// being removed: the filter keeps its rules, the proxy renders no listener.
func (o *Orchestrator) privateTargetOf(ctx context.Context) (t privateTarget, active, ok bool, err error) {
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil || !bound {
		return t, false, false, err
	}
	in, err := o.extconn.Get(ctx, b.InstallID)
	if errors.Is(err, errs.ErrNotFound) {
		return t, false, false, nil
	}
	if err != nil {
		return t, false, false, err
	}
	di, err := o.DefaultIngress(ctx)
	if err != nil {
		return t, false, false, err
	}
	ctl, err := o.controllerID(ctx)
	if err != nil {
		return t, false, false, err
	}
	if in.NodeID != di {
		return t, false, false, nil
	}
	hostNet := di != ctl
	addr := privateListenAddr(in, hostNet)
	block, perr := netip.ParsePrefix(in.Subnet)
	if !addr.IsValid() || perr != nil {
		return t, false, false, nil
	}
	available := o.connectorLifecycleAvailable(ctx, in.ID)
	if available != nil && !errors.Is(available, errConnectorLifecycleActive) {
		return t, false, false, available
	}
	return privateTarget{Install: in, Node: di, HostNet: hostNet, Addr: addr, Subnet: block.Masked(), Net: worker.ConnectorNetwork(in.ID)}, b.State == tsActive && available == nil, true, nil
}

// confirmPrivateAddr makes the listen address exist on the default ingress
// node and says so only when it is confirmed. Controller: the proxy joins the
// install's network on the fixed address, read back from the container.
// Worker: the network's gateway is the address, the network must be there.
func (o *Orchestrator) confirmPrivateAddr(ctx context.Context, t privateTarget) error {
	want := t.Addr.Addr().String()
	if t.HostNet {
		gws, err := o.docker.Gateways(WithNode(ctx, t.Node), map[string]string{docker.LabelManaged: "true", worker.LabelConnector: t.Install.ID})
		if err != nil {
			return err
		}
		if !slices.Contains(gws, want) {
			return fmt.Errorf("the connector network has no gateway %s on the ingress node", want)
		}
		return nil
	}
	cctx, err := o.withController(ctx)
	if err != nil {
		return err
	}
	at := func() (string, error) {
		d, err := o.docker.Inspect(cctx, ProxyContainer)
		return d.Networks[t.Net], err
	}
	got, err := at()
	if err != nil {
		return err
	}
	if got != "" && got != want { // joined on another address: only the pinned one is allowed
		if err := o.docker.Disconnect(cctx, t.Net, ProxyContainer); err != nil {
			return err
		}
		got = ""
	}
	if got == "" {
		if err := o.docker.Connect(cctx, t.Net, ProxyContainer, nil, want); err != nil {
			return err
		}
		if got, err = at(); err != nil {
			return err
		}
	}
	if got != want {
		return fmt.Errorf("the proxy is on %q of the connector network, not %s", got, want)
	}
	return nil
}

// attachProxyPrivate brings the private address up (the attach of the
// controller's proxy, the check of a worker's gateway) and pushes the proxy
// config, which then carries the listener. For the default ingress move
// (C2): call it once the install runs on the new default ingress node.
func (o *Orchestrator) attachProxyPrivate(ctx context.Context) error {
	t, active, ok, err := o.privateTargetOf(ctx)
	if err != nil || !ok || !active {
		return err
	}
	if err := o.confirmPrivateAddr(ctx, t); err != nil {
		return err
	}
	return o.sync.Sync(ctx)
}

// detachProxyPrivate takes the private way in off the proxy: the config goes
// out without the listener first, then the controller's proxy leaves the
// install's network. Call it after the binding left active (or is deleted),
// on uninstall and when the install moves; installID names the network, so
// it works with the binding gone. A network that is already gone is fine.
func (o *Orchestrator) detachProxyPrivate(ctx context.Context, installID string) error {
	return o.detachProxy(ctx, installID, true)
}

// detachProxy is detachProxyPrivate; withDefault says whether the default
// ingress node must also have applied the config (a move leaves it out: the
// install now runs there and its proxy never served the old network).
func (o *Orchestrator) detachProxy(ctx context.Context, installID string, withDefault bool) error {
	if err := o.privateConfigGone(ctx, withDefault); err != nil {
		return err
	}
	return o.disconnectProxyPrivate(ctx, installID)
}

func (o *Orchestrator) disconnectProxyPrivate(ctx context.Context, installID string) error {
	cctx, err := o.withController(ctx)
	if err != nil {
		return err
	}
	if err := o.docker.Disconnect(cctx, worker.ConnectorNetwork(installID), ProxyContainer); err != nil && !errors.Is(err, docker.ErrNotFound) {
		return err
	}
	return nil
}

// privateConfigGone pushes the config and says whether the controller's
// proxy (the one that leaves the network) and, with withDefault, the default
// ingress node (the one that serves the private listener) applied a run that
// began after this call. A node outside the build (no proxy role) is not waited for. The push error alone does not decide: a build that
// failed for one node still leaves the other nodes' configs without the
// listener. A lane that applies off the call gets a short while.
func (o *Orchestrator) privateConfigGone(ctx context.Context, withDefault bool) error {
	if o.sync == nil {
		return nil
	}
	ctl, err := o.controllerID(ctx)
	if err != nil {
		return err
	}
	cand := []string{ctl}
	if withDefault {
		dn, err := o.DefaultIngress(ctx)
		if err != nil {
			return err
		}
		cand = append(cand, dn)
	}
	// only a node in the build has a config to apply: an untagged controller
	// with another default ingress node is never pushed to
	inBuild, err := o.proxyNodes(ctx, nil)
	if err != nil {
		return err
	}
	need := slices.DeleteFunc(cand, func(n string) bool { return !slices.Contains(inBuild, n) })
	return o.proxyConfigApplied(ctx, need)
}

// proxyConfigApplied waits for a generation built after the caller saved its
// route policy. A soft lane getting the work is not the same as applying it.
func (o *Orchestrator) proxyConfigApplied(ctx context.Context, need []string) error {
	if o.sync == nil {
		return nil
	}
	base := o.sync.Runs()
	serr := o.sync.Sync(ctx)
	behind := func() string {
		if o.sync.BuildAll == nil { // one config for one proxy: a finished run is applied
			if serr == nil && o.sync.Runs() > base {
				return ""
			}
			return "the proxy"
		}
		known := map[string]uint64{}
		for _, n := range o.sync.Nodes() {
			known[n.Node] = n.Applied
		}
		for _, n := range need {
			if known[n] <= base {
				return o.nodeLabel(ctx, n)
			}
		}
		return ""
	}
	w := behind()
	for i := 0; w != "" && i < 25; i++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
		w = behind()
	}
	if w == "" {
		return nil
	}
	if serr != nil {
		return serr
	}
	return fmt.Errorf("The proxy on %s has not applied the change yet.", w) //nolint:staticcheck // shown as is
}

// closedHosts are the hosts the public listeners answer as for an unknown host (404): every host
// whose policy has no public route. A host that could not be resolved (an
// incomplete plan) stays closed if the last complete plan closed it.
func (o *Orchestrator) closedHosts(ctx context.Context, plan HostPlan) []string {
	var now []string
	for h, p := range plan.Hosts {
		if !p.PublicRoute {
			now = append(now, h)
		}
	}
	if plan.Panel != nil && !slices.Contains(now, plan.Panel.Host) {
		now = append(now, plan.Panel.Host)
	}
	slices.Sort(now)
	var prev []string
	if raw, ok, err := o.store.Settings.Get(ctx, closedHostsKey); err == nil && ok {
		_ = json.Unmarshal([]byte(raw), &prev)
	}
	if plan.Complete {
		if !slices.Equal(prev, now) {
			b, _ := json.Marshal(now)
			if err := o.store.Settings.Set(ctx, closedHostsKey, string(b)); err != nil {
				slog.Warn("proxy: closed hosts not kept", "err", err)
			}
		}
		return now
	}
	panel := o.panelDomain(ctx)
	for _, h := range prev {
		// A panel switched back to public is independent of the tile inventory.
		if h == panel {
			continue
		}
		if _, known := plan.Hosts[h]; !known && !slices.Contains(now, h) {
			now = append(now, h)
		}
	}
	slices.Sort(now)
	return now
}

// closedAndPrivate is closedHosts plus the hosts the private listener serves.
func (o *Orchestrator) closedAndPrivate(ctx context.Context) (closed, private []string, err error) {
	f, err := o.privateFacts(ctx)
	return f.Closed, f.Private, err
}

// privateFactsOf is what one plan says of the private way in.
type privateFactsOf struct {
	Closed, Private []string
	// Seals are the row seals the proxy build checks (nil when nothing is
	// private anywhere: the config stays as it was).
	Seals map[string]string
	// Blocked are the hosts wanted private that cannot be served, by reason;
	// Complete says the plan saw every host.
	Blocked  map[string]string
	Complete bool
	// PanelOn: the panel is set to be served on the tailnet; PanelBlocked is
	// why it is not ("" = it is).
	PanelOn      bool
	PanelRoute   bool
	PanelBlocked string
}

func (o *Orchestrator) privateFacts(ctx context.Context) (privateFactsOf, error) {
	// The rows are read before the plan: a row saved in between differs from
	// its seal at build time, so that host renders closed, never public.
	ds, err := o.domains.List(ctx)
	if err != nil {
		return privateFactsOf{}, err
	}
	seals := domain.HostSeals(ds)
	plan, err := o.ingressPlan(ctx)
	if err != nil {
		return privateFactsOf{}, err
	}
	hi := domain.HostIngresses(ds)
	memo := map[string]rowFacts{}
	for h := range seals { // a host the plan does not know is closed only if it could be tailscale
		if _, ok := plan.Hosts[h]; !ok && o.couldBeTailscale(ctx, h, ds, hi, memo) {
			delete(seals, h)
		}
	}
	f := privateFactsOf{Seals: seals, Blocked: map[string]string{}, Complete: plan.Complete}
	for h, p := range plan.Hosts {
		if p.PrivateRoute {
			f.Private = append(f.Private, h)
		}
		if p.Private && p.Blocked != "" {
			f.Blocked[h] = p.Blocked
		}
	}
	slices.Sort(f.Private)
	f.Closed = o.closedHosts(ctx, plan)
	if plan.Panel != nil {
		f.PanelOn, f.PanelRoute, f.PanelBlocked = true, plan.Panel.PrivateRoute, plan.Panel.Blocked
	}
	_, bound, err := o.tsBindingOf(ctx)
	if err != nil {
		return privateFactsOf{}, err
	}
	if !bound && len(f.Closed) == 0 && len(f.Private) == 0 {
		f.Seals = nil
	}
	return f, nil
}

// couldBeTailscale says whether host, whose lookup failed, may want the
// tailscale name: a row names it, or the default of a row's tier or PR env is
// it. What cannot be read counts as yes (closed).
func (o *Orchestrator) couldBeTailscale(ctx context.Context, host string, ds []store.Domain, hi map[string]string, memo map[string]rowFacts) bool {
	for _, d := range ds {
		if canonHost(d.Host) != host {
			continue
		}
		if e := normIngress(hi[d.Host]); e != "" {
			if e == tailscaleIngress {
				return true
			}
			continue
		}
		f, err := o.rowFactsOf(ctx, d.TileID, memo)
		if errors.Is(err, errs.ErrNotFound) {
			continue // a row with no tile serves nothing
		} else if err != nil {
			return true
		}
		td, err := o.envIngressDefault(ctx, f.org, f.slug, f.pr, hostChange{})
		if err != nil || normIngress(td.Default) == tailscaleIngress {
			return true
		}
	}
	return false
}

// blockedProblem is the alert key prefix of a host wanted private that
// cannot be served.
const blockedProblem = "ingress.blocked."

// panelTSAlert is the problem of a panel set to Tailscale that is not served.
const panelTSAlert = "alert.panel.tailscale"

// raiseBlocked opens a problem for each blocked host and clears the ones that
// can be served again (only after a plan that saw every host).
func (o *Orchestrator) raiseBlocked(ctx context.Context, f privateFactsOf) {
	for h, why := range f.Blocked {
		o.openProblem(ctx, "alert."+blockedProblem+h, SevWarning, h+" is closed: "+why)
	}
	if f.PanelOn && f.PanelBlocked != "" {
		o.openProblem(ctx, panelTSAlert, SevWarning, "The panel is not served on the tailnet: "+f.PanelBlocked)
	} else {
		o.clearProblem(ctx, panelTSAlert)
	}
	if f.Complete {
		o.sweep(ctx, blockedProblem, func(rest string) bool { _, bad := f.Blocked[rest]; return bad })
	}
}

// refreshBlocked redraws the blocked-host problems from the plan as it is now,
// without a push: the reason a host is closed changes when Tailscale goes.
func (o *Orchestrator) refreshBlocked(ctx context.Context) {
	if pf, err := o.privateFacts(ctx); err == nil {
		o.raiseBlocked(ctx, pf)
	}
}

// applyPrivate fills the private facts of the proxy config: the closed hosts
// always, the listener only when the binding is active and the address is
// confirmed. A listener that cannot be set up is a problem on the node and a
// build without it: one missing address never stalls the pushes.
func (o *Orchestrator) applyPrivate(ctx context.Context, in *domain.Install) error {
	pf, err := o.privateFacts(ctx)
	if err != nil {
		return err
	}
	o.raiseBlocked(ctx, pf)
	in.ClosedHosts, in.PrivateHosts, in.RowSeals = pf.Closed, pf.Private, pf.Seals
	in.PanelTailnetOnly, in.PanelPrivate = pf.PanelOn, pf.PanelRoute
	t, active, ok, err := o.privateTargetOf(ctx)
	if err != nil {
		return err
	}
	if ok {
		in.ConnectorNets = []netip.Prefix{t.Subnet}
	}
	failed := ""
	if ok && active && !o.cfg.TLSOff {
		if err := o.confirmPrivateAddr(ctx, t); err != nil {
			failed = t.Node
			o.openProblem(ctx, "alert."+privateProblem+t.Node, SevWarning,
				"Private sites are closed: the Tailscale listener could not be set up: "+err.Error())
		} else {
			in.Private = &domain.PrivateServer{Listen: t.Addr, Allow: t.Subnet}
			in.PanelPreflightPath = o.panelPreflightPath
		}
	}
	o.sweep(ctx, privateProblem, func(rest string) bool { return failed != "" && rest == failed })
	return nil
}

// privateListeners are the filter's view of the private listener on node n:
// the bound install's, when it runs there as the default ingress.
func (o *Orchestrator) privateListeners(ctx context.Context, n store.Node) []vip.PrivateListener {
	t, _, ok, err := o.privateTargetOf(ctx)
	if err != nil || !ok || t.Node != n.ID {
		return nil
	}
	return []vip.PrivateListener{{Subnet: t.Subnet, Addr: t.Addr.Addr(), Source: o.connectorSource(ctx, t), Port: int(t.Addr.Port()), HostNet: t.HostNet}}
}

// connectorSource is the address of the connector's container on its
// network, the one source the filter lets reach the private listener. The
// zero address (no running container yet) lets nothing in; the minute tick
// of the filter rebuild picks the container up once it runs.
func (o *Orchestrator) connectorSource(ctx context.Context, t privateTarget) netip.Addr {
	cs, err := o.connectorContainers(ctx, t.Install.ID, t.Node)
	if err != nil {
		return netip.Addr{}
	}
	for _, c := range cs {
		if c.State != "running" {
			continue
		}
		if a, err := netip.ParseAddr(c.Nets[t.Net]); err == nil && t.Subnet.Contains(a) {
			return a
		}
	}
	return netip.Addr{}
}

// checkL4Overlap refuses a pass-through route over a private or blocked
// host: layer4 answers before HTTP, so the closed-host answer would never be seen.
func (o *Orchestrator) checkL4Overlap(ctx context.Context, host string) error {
	plan, err := o.ingressPlan(ctx)
	if err != nil {
		return err
	}
	closed := o.closedHosts(ctx, plan)
	host = installspec.CleanHost(host)
	for _, h := range closed {
		if route.Overlap(host, h) {
			return errs.Conflictf("%s would answer for %s, which is private or blocked: a pass-through route is served before the proxy can close it.", host, h)
		}
	}
	return nil
}
