package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/allowlist"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/params"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// ProxyConfig is the Syncer's Build: every domain row, grouped by tile, with
// the facts the rows lack (running replica names, the protect cascade, the
// tile's params for basic-auth refs), plus the admin-made external routes ext,
// turned into one whole Caddy config.
func (f *Flow) ProxyConfig(ctx context.Context, in domain.Install, ext []domain.Route) (json.RawMessage, error) {
	routes, blind, err := f.tileRoutes(ctx)
	if err != nil {
		return nil, err
	}
	if len(blind) > 0 {
		domain.MarkStale(ctx)
	}
	return domain.Build(domain.CloseUnsealed(in, routes), routes, ext, nil)
}

// Placement answers where a tile is served and runs: its resolved ingress
// node id, the node its containers run on, and its VIP on the env network
// (used as the upstream when the two differ). privateVIP is the same VIP as
// the default ingress node needs it, for the tile's rows on the private
// listener.
type Placement func(tileID string) (ingressNode, node, vip, privateVIP string)

// ProxyConfigs is ProxyConfig per ingress node: one config for each node in
// the result, keyed by node id. Configs that built are returned with the
// error naming the ones that did not. A node that could not be asked is not an
// error: the build is marked (domain.MarkStale) so it runs again.
func (f *Flow) ProxyConfigs(ctx context.Context, in domain.Install, ext []domain.NodeRoute, place Placement) (map[string]json.RawMessage, error) {
	routes, blind, err := f.tileRoutes(ctx)
	if err != nil {
		return nil, err
	}
	if place != nil {
		for i := range routes {
			r := &routes[i]
			r.IngressNode, r.Node, r.VIP, r.PrivateVIP = place(r.TileID)
			// A tile nobody could list goes to its VIP, never to a name, and
			// only when it had a replica: else the proxy answers 503.
			if blind[r.TileID] && r.VIP != "" && r.PrivateVIP != "" {
				r.Upstreams = []string{r.VIP}
			}
		}
	}
	if len(blind) > 0 {
		domain.MarkStale(ctx)
	}
	return domain.BuildAll(domain.CloseUnsealed(in, routes), routes, ext, nil)
}

// isUnreachable is whether err says the node could not be asked at all
// (offline, or the call never got there), never an answer of the node.
func isUnreachable(err error) bool {
	var u interface {
		error
		NodeUnreachable() bool
	}
	return errors.As(err, &u) && u.NodeUnreachable()
}

// replicas is tile t's containers and the node asked. A node in down (it did
// not answer earlier in this build) is not asked again.
func (f *Flow) replicas(ctx context.Context, t store.Tile, down map[string]error) (string, []docker.Container, error) {
	on, err := f.Tiles.OnNode(ctx, t)
	if err != nil {
		return "", nil, err
	}
	node, _ := docker.NodeFrom(on)
	if err := down[node]; err != nil {
		return node, nil, err
	}
	cs, err := f.Tiles.Replicas(ctx, t)
	if node != "" && isUnreachable(err) {
		down[node] = err
	}
	return node, cs, err
}

// missedErr is why the last proxy build could not list tile id, nil = it could.
func (f *Flow) missedErr(id string) error {
	f.memMu.Lock()
	defer f.memMu.Unlock()
	return f.missed[id]
}

// tileRoutes is one route per tile with a domain. blind are the tiles whose
// node could not be asked that had a replica (true) or not (false) at the last
// listing; their routes have no upstreams yet.
func (f *Flow) tileRoutes(ctx context.Context) (_ []domain.TileRoute, blind map[string]bool, _ error) {
	ds, err := f.Domains.List(ctx)
	if err != nil {
		return nil, nil, err
	}
	byTile := map[string][]store.Domain{}
	var order []string
	for _, d := range ds {
		if _, ok := byTile[d.TileID]; !ok {
			order = append(order, d.TileID)
		}
		byTile[d.TileID] = append(byTile[d.TileID], d)
	}
	server, err := f.Settings.Defaults(ctx)
	if err != nil {
		return nil, nil, err
	}
	ctx = f.FwdCtx(ctx)        // one lookup per forward auth host for the whole build
	down := map[string]error{} // nodes that did not answer this build
	orgNames := f.orgNamesOnce(down)
	plans := map[string]fwdPlan{}
	var hosts []string
	for _, id := range order {
		p, err := f.fwdPlan(ctx, id, byTile[id], orgNames)
		if err != nil {
			return nil, nil, err
		}
		plans[id] = p
		hosts = append(hosts, p.lookups()...)
	}
	f.FwdPrefetch(ctx, hosts) // the lookups below then come from the memo
	var routes []domain.TileRoute
	live := map[string]bool{}
	blind = map[string]bool{}
	missed := map[string]error{}
	had := map[string]bool{} // the memory's keys still in use
	for _, id := range order {
		r, m, err := f.tileRoute(ctx, id, server, down)
		if err != nil {
			return nil, nil, err
		}
		had[m.key] = true
		if m.err != nil {
			blind[id], missed[id] = m.had, m.err
		}
		r.Domains = byTile[id]
		r.Fwd = f.fwdResolve(ctx, plans[id], live)
		routes = append(routes, r)
	}
	f.fwdForget(live)
	f.memMu.Lock()
	defer f.memMu.Unlock()
	f.missed = missed
	for k := range f.had {
		if !had[k] {
			delete(f.had, k)
		}
	}
	return routes, blind, nil
}

// fwdGrants is tile id with the grants its stack holds; a PR env holds none
// (pr), whatever the grant row says.
func (f *Flow) fwdGrants(ctx context.Context, id string) (t store.Tile, have hostgrant.Set, pr bool, err error) {
	if t, err = f.Tiles.Get(ctx, id); err != nil {
		return t, have, false, err
	}
	e, err := f.Envs.Get(ctx, t.EnvironmentID)
	if err != nil {
		return t, have, false, err
	}
	if pr = e.Type == environment.Ephemeral; !pr && f.HostGrants != nil {
		have, err = f.HostGrants.Of(ctx, t.StackID)
	}
	return t, have, pr, err
}

// FwdApprovedFor are the IPs approved for tile id's forward auth to
// host:port: none in a PR env. The grants are read, never looked up.
func (f *Flow) FwdApprovedFor(ctx context.Context, id, host, port string) ([]netip.Addr, error) {
	t, have, _, err := f.fwdGrants(ctx, id)
	if err != nil {
		return nil, err
	}
	return FwdApproved(have, t.Slug, host, port), nil
}

// fwdWant is one forward auth URL of a tile, read before any lookup.
type fwdWant struct {
	url, host, port string
	approved        []netip.Addr
	org             bool // the host is a container of the tile's org: dialled by name
}

// fwdPlan is what a tile's forward auth URLs need, so a build can look all of
// them up together (FwdPrefetch) before it resolves any.
type fwdPlan struct {
	pr          bool
	stack, slug string // whose approvals the wants are read under
	wants       []fwdWant
}

// orgNamesOnce is stackOrgNames kept for one build: a stack's names are
// listed once, and only when a forward auth URL names a host.
func (f *Flow) orgNamesOnce(down map[string]error) func(ctx context.Context, stackID string) ([]string, error) {
	got := map[string][]string{}
	return func(ctx context.Context, stackID string) ([]string, error) {
		if ns, ok := got[stackID]; ok {
			return ns, nil
		}
		ns, err := f.namesOf(ctx, stackID, down)
		if err == nil {
			got[stackID] = ns
		}
		return ns, err
	}
}

// fwdPlan reads tile id's forward auth URLs: the grants, which hosts are
// same-org names. A database or Docker error fails the whole build, so the
// proxy keeps its last config.
func (f *Flow) fwdPlan(ctx context.Context, id string, ds []store.Domain, orgNames func(context.Context, string) ([]string, error)) (fwdPlan, error) {
	var p fwdPlan
	var t store.Tile
	var have hostgrant.Set
	seen := map[string]bool{}
	for _, d := range ds {
		x, err := domain.ExtrasOf(d)
		if err != nil || x.ForwardAuth == nil || seen[x.ForwardAuth.URL] {
			continue
		}
		w := fwdWant{url: x.ForwardAuth.URL}
		seen[w.url] = true
		if len(p.wants) == 0 {
			if t, have, p.pr, err = f.fwdGrants(ctx, id); err != nil {
				return p, err
			}
			p.stack, p.slug = t.StackID, t.Slug
		}
		host, port, herr := domain.FwdHost(w.url)
		if herr == nil {
			w.host, w.port, w.approved = host, port, FwdApproved(have, t.Slug, host, port)
			// A same-org tile goes by name even over an approval: its
			// container's address changes with every deploy.
			if _, ipErr := netip.ParseAddr(host); ipErr != nil {
				ns, err := orgNames(ctx, t.StackID)
				if err != nil {
					return p, err
				}
				w.org = domain.OrgHas(ns, host)
			}
		}
		p.wants = append(p.wants, w)
	}
	return p, nil
}

// lookups are the hosts the plan will look up: not a same-org name, not an
// IP literal, not settled by a single approved address.
func (p fwdPlan) lookups() []string {
	var out []string
	for _, w := range p.wants {
		if _, ipErr := netip.ParseAddr(w.host); w.host != "" && !w.org && ipErr != nil && len(domain.FwdUsable(w.approved)) != 1 {
			out = append(out, w.host)
		}
	}
	return out
}

// fwdDialKey names the approvals one tile name holds for a host and port (the
// grant is per stack, so two envs with the same slug share it).
func fwdDialKey(stack, slug, host, port string) string {
	return strings.Join([]string{stack, slug, host, port}, "\x00")
}

// FwdLast is the approved address the last proxy build dialled for these
// approvals, invalid when there is none (or only one approval).
func (f *Flow) FwdLast(stack, slug, host, port string) netip.Addr {
	f.dialMu.Lock()
	defer f.dialMu.Unlock()
	return f.dialled[fwdDialKey(stack, slug, host, port)]
}

// fwdForget drops the remembered addresses a build did not just record: the
// approvals went down to one, or the tile went, so the map never grows.
func (f *Flow) fwdForget(live map[string]bool) {
	f.dialMu.Lock()
	defer f.dialMu.Unlock()
	for k := range f.dialled {
		if !live[k] {
			delete(f.dialled, k)
		}
	}
}

// fwdResolve is where the tile dials each forward auth URL: the Caddy build
// itself does no lookup. A same-org name is dialled by name, an approved
// address as approved (never a newer answer), else what the host resolves to
// now; a private answer nobody approved leaves the route out, and in a PR env
// (no grants, no LAN access) says so. With two or more approved addresses the
// one dialled is remembered (live collects the keys), so a build while DNS is
// dead keeps it. Only the proxy build comes here: a plan or a preview env
// (no approvals) never records.
func (f *Flow) fwdResolve(ctx context.Context, p fwdPlan, live map[string]bool) map[string]domain.FwdTarget {
	if len(p.wants) == 0 {
		return nil
	}
	out := make(map[string]domain.FwdTarget, len(p.wants))
	for _, w := range p.wants {
		var tg domain.FwdTarget
		if !w.org {
			key, many := fwdDialKey(p.stack, p.slug, w.host, w.port), len(domain.FwdUsable(w.approved)) > 1
			tg = domain.ResolveFwdLast(ctx, w.url, nil, w.approved, f.FwdLast(p.stack, p.slug, w.host, w.port))
			if many && tg.Err == nil && tg.IP.IsValid() {
				f.dialMu.Lock()
				if f.dialled == nil {
					f.dialled = map[string]netip.Addr{}
				}
				f.dialled[key] = tg.IP
				f.dialMu.Unlock()
				live[key] = true
			}
			var ap *domain.FwdApprovalError
			if p.pr && errors.As(tg.Err, &ap) {
				tg.Err = &domain.FwdPRError{Host: w.host}
			}
		}
		out[w.url] = tg
	}
	return out
}

// memory is what tileRoute knows of a tile's listing: its key, and when the
// node could not be asked, why and whether the last listing had a replica.
type memory struct {
	key string
	err error
	had bool
}

func (f *Flow) tileRoute(ctx context.Context, id string, server settings.Settings, down map[string]error) (domain.TileRoute, memory, error) {
	r := domain.TileRoute{TileID: id}
	var m memory
	t, err := f.Tiles.Get(ctx, id)
	if err != nil {
		return r, m, err
	}
	e, err := f.Envs.Get(ctx, t.EnvironmentID)
	if err != nil {
		return r, m, err
	}
	st, err := f.Stacks.Get(ctx, t.StackID)
	if err != nil {
		return r, m, err
	}
	o, err := f.Orgs.Get(ctx, st.OrgID)
	if err != nil {
		return r, m, err
	}
	node, cs, err := f.replicas(ctx, t, down)
	if err != nil && !isUnreachable(err) {
		return r, m, err
	}
	m.key, m.err = id+" "+node, err
	for _, c := range cs {
		if c.State != "running" {
			continue
		}
		up := c.Name
		if c.HostNetwork { // decided by the container, not the row: the old bridged one keeps its name until the swap
			up = domain.HostUpstream
		}
		if !slices.Contains(r.Upstreams, up) {
			r.Upstreams = append(r.Upstreams, up)
		}
	}
	f.memMu.Lock()
	if m.err != nil {
		m.had = f.had[m.key]
	} else {
		if f.had == nil {
			f.had = map[string]bool{}
		}
		f.had[m.key] = len(r.Upstreams) > 0
	}
	f.memMu.Unlock()
	r.HealthPath = t.HealthHTTPPath
	r.HealthStatus, r.HealthIntervalS = t.HealthHTTPStatus, t.HealthHTTPIntervalS
	r.HealthTimeoutS, r.HealthRetries = t.HealthHTTPTimeoutS, t.HealthHTTPRetries
	levels := []settings.Settings{server}
	for _, blob := range []string{o.Settings, st.Settings, e.Settings} {
		s, err := settings.Parse(blob)
		if err != nil {
			return r, m, err
		}
		levels = append(levels, s)
	}
	if p := settings.Resolve(levels...); p.Protect {
		r.Protect = &domain.BasicAuth{User: p.ProtectUser, Password: p.ProtectPassword}
	}
	// r.Expand reads a gate login only, so it sees secrets: the password is
	// hashed before it reaches the proxy config. Host names are checked
	// elsewhere, under the strict InDomain rule.
	snap, err := f.ParamSnapshot(ctx, e, st, true)
	if err != nil {
		return r, m, err
	}
	rr := params.NewResolver(snap)
	r.Expand = func(s string) (string, error) { return rr.Expand(params.InGate, s) }
	// An allow list is public: the same snapshot, but the resolver refuses secrets.
	r.ExpandList = func(s string) (string, error) { return rr.Expand(params.InAllowList, s) }
	return r, m, nil
}

// GateInfo is a domain's gate as the panel shows it: User as written (a ref
// stays a ref, a resolved secret never leaves), and why the address is
// locked ("" when it is not). Never the password.
type GateInfo struct{ User, Locked string }

// GateUnreadable is the lock of a row whose proxy settings cannot be parsed.
const GateUnreadable = "its proxy settings cannot be read"

// Gates reports every domain's gate with one fingerprint and at most one
// secret snapshot per env. A domain that cannot be read is locked with
// GateUnreadable as its reason; it never fails the others. Domains with no gate are
// absent. tiles is the loaded tiles the domains sit on. The panel polls this
// every few seconds, so a verdict is kept until the env's params, tiers, envs
// or the domain's own gate change (gateFingerprint): no secret is decrypted
// while nothing moved.
func (f *Flow) Gates(ctx context.Context, ds []store.Domain, tiles map[string]store.Tile) map[string]GateInfo {
	type envGate struct {
		fp  string
		ex  domain.Expand
		err error
		ok  bool // ex was built
	}
	out := map[string]GateInfo{}
	envs := map[string]*envGate{} // env id -> its fingerprint and expander, built when first needed
	for _, d := range ds {
		x, err := domain.ExtrasOf(d)
		if err == nil && x.BasicAuth == nil {
			continue
		}
		if err != nil {
			out[d.ID] = GateInfo{Locked: GateUnreadable} // never the parser's own text
			continue
		}
		t, found := tiles[d.TileID]
		if !found {
			out[d.ID] = GateInfo{User: x.BasicAuth.User, Locked: "its tile is gone"}
			continue
		}
		g := envs[t.EnvironmentID]
		if g == nil {
			g = &envGate{}
			g.fp, g.err = f.gateFingerprint(ctx, t)
			envs[t.EnvironmentID] = g
		}
		key := g.fp + "\x00" + d.ProxyJSON
		if g.err == nil {
			if v, hit := f.gateCache.Load(d.ID); hit && v.(gateVerdict).key == key {
				out[d.ID] = v.(gateVerdict).info
				continue
			}
		}
		if g.err == nil && !g.ok {
			g.ex, g.err = f.gateExpand(ctx, t)
			g.ok = g.err == nil
		}
		if g.err != nil {
			out[d.ID] = GateInfo{User: x.BasicAuth.User, Locked: g.err.Error()}
			continue
		}
		_, _, locked := domain.GateLogin(*x.BasicAuth, g.ex)
		out[d.ID] = GateInfo{User: x.BasicAuth.User, Locked: locked}
		f.gateCache.Store(d.ID, gateVerdict{key, out[d.ID]})
	}
	return out
}

// AllowProblems reports why a domain's allow list cannot be resolved (a ref
// that names nothing, a secret, a bad entry): the proxy then answers 403 to
// everyone. Only domains with a problem are in the map. Shaped like Gates: one
// fingerprint per env, a verdict kept until the env's params or the domain's own
// row change, so the panel's poll decrypts nothing while nothing moved.
func (f *Flow) AllowProblems(ctx context.Context, ds []store.Domain, tiles map[string]store.Tile) map[string]string {
	type envAllow struct {
		fp  string
		ex  domain.Expand
		err error
		ok  bool
	}
	out := map[string]string{}
	envs := map[string]*envAllow{}
	for _, d := range ds {
		x, err := domain.ExtrasOf(d)
		if err != nil {
			out[d.ID] = err.Error()
			continue
		}
		if x.Allow == nil {
			continue
		}
		anyone, _, refs, err := allowlist.Parse(x.Allow)
		if err != nil {
			out[d.ID] = err.Error()
			continue
		}
		if anyone || len(refs) == 0 {
			continue
		}
		t, found := tiles[d.TileID]
		if !found {
			out[d.ID] = "its tile is gone"
			continue
		}
		g := envs[t.EnvironmentID]
		if g == nil {
			g = &envAllow{}
			g.fp, g.err = f.gateFingerprint(ctx, t)
			envs[t.EnvironmentID] = g
		}
		key := g.fp + "\x00" + d.ProxyJSON
		if g.err == nil {
			if v, hit := f.allowCache.Load(d.ID); hit && v.(allowVerdict).key == key {
				if why := v.(allowVerdict).why; why != "" {
					out[d.ID] = why
				}
				continue
			}
		}
		if g.err == nil && !g.ok {
			g.ex, g.err = f.allowExpand(ctx, t)
			g.ok = g.err == nil
		}
		if g.err != nil {
			out[d.ID] = g.err.Error()
			continue
		}
		why := ""
		if _, err := allowlist.Resolve(refs, g.ex); err != nil {
			why = err.Error()
			out[d.ID] = why
		}
		f.allowCache.Store(d.ID, allowVerdict{key, why})
	}
	return out
}

// allowVerdict is a kept AllowProblems answer ("" = resolves) and what it was
// computed from.
type allowVerdict struct{ key, why string }

func (f *Flow) allowExpand(ctx context.Context, t store.Tile) (domain.Expand, error) {
	e, err := f.Envs.Get(ctx, t.EnvironmentID)
	if err != nil {
		return nil, err
	}
	st, err := f.Stacks.Get(ctx, t.StackID)
	if err != nil {
		return nil, err
	}
	snap, err := f.ParamSnapshot(ctx, e, st, true)
	if err != nil {
		return nil, err
	}
	rr := params.NewResolver(snap)
	return func(s string) (string, error) { return rr.Expand(params.InAllowList, s) }, nil
}

// gateVerdict is a kept Gates answer and what it was computed from.
type gateVerdict struct {
	key  string
	info GateInfo
}

// gateFingerprint is what a gate's resolution reads besides the domain: the
// params stamp (any param write), the env and its stack, and the lock of every
// tier and env (a locked block resolves to nothing).
func (f *Flow) gateFingerprint(ctx context.Context, t store.Tile) (string, error) {
	e, err := f.Envs.Get(ctx, t.EnvironmentID)
	if err != nil {
		return "", err
	}
	st, err := f.Stacks.Get(ctx, t.StackID)
	if err != nil {
		return "", err
	}
	stamp, err := f.Params.Stamp(ctx)
	if err != nil {
		return "", err
	}
	tiers, err := f.Tiers.List(ctx, st.OrgID)
	if err != nil {
		return "", err
	}
	es, err := f.Envs.List(ctx, st.ID)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s|%s|%s|%s|%s", stamp, e.ID, e.Slug, e.Type, st.ID)
	for _, x := range tiers {
		fmt.Fprintf(&b, "|t:%s:%s:%t", x.ID, x.Slug, x.Locked)
	}
	for _, x := range es {
		fmt.Fprintf(&b, "|e:%s:%s:%t", x.ID, x.Slug, x.Locked)
	}
	return b.String(), nil
}

func (f *Flow) gateExpand(ctx context.Context, t store.Tile) (domain.Expand, error) {
	e, err := f.Envs.Get(ctx, t.EnvironmentID)
	if err != nil {
		return nil, err
	}
	st, err := f.Stacks.Get(ctx, t.StackID)
	if err != nil {
		return nil, err
	}
	snap, err := f.ParamSnapshot(ctx, e, st, true)
	if err != nil {
		return nil, err
	}
	rr := params.NewResolver(snap)
	return func(s string) (string, error) { return rr.Expand(params.InGate, s) }, nil
}

// GateRefs are the references a gate in env envID may name as its password:
// every variable and secret the env resolves, its own and the tier or org block
// it inherits (ownScopes), as "${{ params.<collection>.<name> }}". Names only;
// a secret is never read.
func (f *Flow) GateRefs(ctx context.Context, envID string) ([]string, error) {
	e, err := f.Envs.Get(ctx, envID)
	if err != nil {
		return nil, err
	}
	st, err := f.Stacks.Get(ctx, e.StackID)
	if err != nil {
		return nil, err
	}
	tiers, err := f.Tiers.List(ctx, st.OrgID)
	if err != nil {
		return nil, err
	}
	envScope, orgScope, _ := ownScopes(e, st, tiers)
	scopes := []params.Scope{envScope}
	if orgScope != nil {
		scopes = append(scopes, *orgScope)
	}
	var refs []string
	for _, sc := range scopes {
		ps, err := f.Params.Masked(ctx, sc)
		if err != nil {
			return nil, err
		}
		for _, p := range ps {
			refs = append(refs, "${{ params."+p.Collection+"."+p.Name+" }}")
		}
	}
	slices.Sort(refs)
	return slices.Compact(refs), nil
}

// OrgReplicaNames are the container names (lower case, any state) of every
// tile in the org of tileID: the private hosts a forward-auth URL may name.
// A tile whose replicas cannot be listed (its node is offline) counts by the
// prefix of its replica names instead; see stackOrgNames.
func (f *Flow) OrgReplicaNames(ctx context.Context, tileID string) ([]string, error) {
	t, err := f.Tiles.Get(ctx, tileID)
	if err != nil {
		return nil, err
	}
	return f.stackOrgNames(ctx, t.StackID)
}

// stackOrgNames is OrgReplicaNames for the org of a stack: a plan row has a
// stack but no tile id. A store error is returned (the build fails and keeps
// the old config). A tile whose replicas cannot be listed (an offline node)
// must not freeze every proxy build: its replica names are
// "stackr-<slug>-<8 of the tile id>-<6 hex>" (replicaPrefix), fixed by the
// tile's own id, so its entry is that prefix (domain.OrgHas) and a host naming
// one of its containers is still accepted. No other org's tile can match it:
// the id part is that tile's own, and the rest must be exactly 6 hex.
func (f *Flow) stackOrgNames(ctx context.Context, stackID string) ([]string, error) {
	return f.namesOf(ctx, stackID, map[string]error{})
}

// namesOf is stackOrgNames sharing one build's nodes that did not answer.
func (f *Flow) namesOf(ctx context.Context, stackID string, down map[string]error) ([]string, error) {
	st, err := f.Stacks.Get(ctx, stackID)
	if err != nil {
		return nil, err
	}
	stacks, err := f.Stacks.List(ctx, st.OrgID)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, s := range stacks {
		tiles, err := f.Tiles.ListByStack(ctx, s.ID)
		if err != nil {
			return nil, err
		}
		for _, x := range tiles {
			_, cs, err := f.replicas(ctx, x, down)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				slog.Warn("forward auth: list replicas", "tile", x.ID, "err", err)
				out = append(out, strings.ToLower(replicaPrefix(x)))
				continue
			}
			for _, c := range cs {
				out = append(out, strings.ToLower(c.Name))
			}
		}
	}
	return out, nil
}

// fwdMemo is one build's (or watch pass's) lookups: a host is looked up once
// however many URLs, domains or tiles name it.
type fwdMemo struct {
	base func(context.Context, string) []netip.Addr // nil: the system resolver
	mu   sync.Mutex
	seen map[string][]netip.Addr
}

type fwdMemoKey struct{}

func (m *fwdMemo) get(host string) ([]netip.Addr, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	as, ok := m.seen[host]
	return as, ok
}

func (m *fwdMemo) put(host string, as []netip.Addr) {
	m.mu.Lock()
	m.seen[host] = as
	m.mu.Unlock()
}

func (m *fwdMemo) lookup(ctx context.Context, host string) []netip.Addr {
	if as, ok := m.get(host); ok {
		return as
	}
	as := domain.FwdLookup(domain.WithFwdLookup(ctx, m.base), host)
	m.put(host, as)
	return as
}

// FwdCtx is ctx with one memoised forward auth resolver, under the Flow's
// FwdLookup (the real resolver when nil). Use one per build or plan; a later
// one looks again.
func (f *Flow) FwdCtx(ctx context.Context) context.Context {
	m := &fwdMemo{base: domain.FwdResolver(ctx), seen: map[string][]netip.Addr{}}
	if f.FwdLookup != nil {
		m.base = f.FwdLookup
	}
	return domain.WithFwdLookup(context.WithValue(ctx, fwdMemoKey{}, m), m.lookup)
}

// fwdLookupBudget is the whole time one FwdPrefetch may take, and
// fwdLookupWidth how many lookups run at once.
const (
	fwdLookupBudget = 15 * time.Second
	fwdLookupWidth  = 32
)

// FwdPrefetch looks hosts up together into ctx's FwdCtx memo, so a build of
// many dead hosts costs one 3 s lookup per 32 of them and not one after the
// other. A host not answered inside the total budget counts as not resolved.
func (f *Flow) FwdPrefetch(ctx context.Context, hosts []string) {
	m, _ := ctx.Value(fwdMemoKey{}).(*fwdMemo)
	if m == nil {
		return
	}
	var todo []string
	for _, h := range hosts {
		if _, ok := m.get(h); !ok && !slices.Contains(todo, h) {
			todo = append(todo, h)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, fwdLookupBudget)
	defer cancel()
	sem := make(chan struct{}, fwdLookupWidth)
	var wg sync.WaitGroup
	for _, h := range todo {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			m.put(h, nil)
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			m.lookup(ctx, h)
		}()
	}
	wg.Wait()
}
