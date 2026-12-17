package service

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/selfmetrics"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/adapter"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/orgconfig"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/serverconfig"
	"github.com/FyrmForge/stackr/internal/service/internal/git"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connector"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domainres"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/panel"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/internal/regfront"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

// Glue the flows take as funcs: the proxy config's install facts, the
// stack file and tile builds from git, the panel's own spec and archive.

// proxyConfigs is the Syncer's BuildAll: one Caddy config per ingress node,
// keyed by node id. The controller is the default ingress node.
func (o *Orchestrator) proxyConfigs(ctx context.Context) (map[string]json.RawMessage, error) {
	o.logship.tileStale.Store(true) // the hosts below may be new to the log shipper
	get := func(k string) string {
		v, _ := o.settings.Get(ctx, k)
		return v
	}
	// An unreadable guard setting must not read as empty (no guards): the
	// Syncer keeps the config it pushed last.
	var trusted, through, custom string
	for k, dst := range map[string]*string{"trusted_proxies": &trusted, "sites_through": &through, "proxy_custom": &custom} {
		v, err := o.settings.Get(ctx, k)
		if err != nil {
			return nil, fmt.Errorf("proxy config: reading %s: %w", k, err)
		}
		*dst = v
	}
	ranges, uses, _, err := o.ingressRanges(ctx)
	if err != nil {
		// Going on with the admin setting only is the closed direction: a
		// site locked to a connector ingress refuses visitors, nothing opens.
		slog.Warn("proxy config: ingress ranges not read, using the trusted proxies setting only", "err", err)
		ranges, uses = nil, nil
	}
	seen := seenRanges(trusted, ranges, uses)
	in := domain.Install{
		AdminListen:    ProxyAdmin,
		ACMEEmail:      get("acme_email"),
		ACMECA:         o.cfg.ACMECA,
		ACMECARoot:     o.cfg.ACMECARoot,
		Managed:        o.managedDomains(ctx),
		TLSOff:         o.cfg.TLSOff,
		IPv4Only:       !o.ipv6On(ctx),
		PanelHost:      get("panel_domain"),
		PanelUpstream:  o.cfg.PanelUpstream,
		TrustedProxies: trustedList(splitList(trusted), ranges),
		AdminProxies:   splitList(trusted),
		HostRanges:     hostRanges(uses),
		SitesThrough:   through,
		Custom:         custom,
	}
	on := func(k string) bool { b, _ := strconv.ParseBool(get(k)); return b }
	in.AccessLog = on("observe_enabled") && on("observe_logs_enabled")
	in.AccessQuery, in.AccessIP, in.AccessHeaders = on("observe_access_query"), on("observe_access_ip"), on("observe_access_headers")
	rs, err := o.domainres.ListAll(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range rs {
		if r.ACMEEmail != "" {
			in.Accounts = append(in.Accounts, domain.Account{Host: r.Host, Email: r.ACMEEmail})
		}
	}
	di, err := o.DefaultIngress(ctx)
	if err != nil {
		return nil, err
	}
	in.DefaultIngress = di
	ctl, err := o.controllerID(ctx)
	if err != nil {
		return nil, err
	}
	in.Probe = probePath(ctl)
	in.IngressNodes = o.ingressNodes(ctx)
	routes, err := o.externalRoutes(ctx)
	if err != nil {
		return nil, err
	}
	// ponytail: external routes carry no ingress pick, so they follow the
	// default ingress node; tiles use IngressFor (ingress_picks).
	ext := make([]domain.NodeRoute, len(routes))
	for i, r := range routes {
		ext[i] = domain.NodeRoute{Route: r}
	}
	if f := o.buildErr.Load(); f != nil {
		if err := (*f)(); err != nil {
			return nil, err
		}
	}
	if err := o.applyPrivate(ctx, &in); err != nil {
		return nil, fmt.Errorf("proxy config: private hosts: %w", err)
	}
	if in.Private != nil {
		if in.PanelPrivate, err = o.panelPrivate(ctx); err != nil {
			return nil, fmt.Errorf("proxy config: panel on the private listener: %w", err)
		}
	}
	// A row whose route will not build is held (503) with a problem on its
	// tile; it never fails the push or a promote of the others, and the
	// tile's other rows are served. The problems follow
	// what the build judged even when it also returned another error (a bad
	// proxy_custom): only the sweep of tiles it did not judge needs a build
	// that finished. A build that failed before judging anything changes
	// nothing.
	// A tile is judged by every node build and by the private listener: its
	// held rows are the union, one per address.
	judged := map[string][]domain.Held{}
	in.Refused, in.RefusedWhy = o.refused.snapshot(), o.refused.whys()
	var traceMu sync.Mutex
	trace := map[string]map[string][]domain.RouteRow{}
	in.Routes = func(node, server string, rows []domain.RouteRow) {
		traceMu.Lock()
		defer traceMu.Unlock()
		if trace[node] == nil {
			trace[node] = map[string][]domain.RouteRow{}
		}
		trace[node][server] = rows
	}
	in.OnTile = func(id string, err error) {
		hs := judged[id]
		for _, h := range domain.HeldRows(err) {
			if !slices.ContainsFunc(hs, func(x domain.Held) bool { return x.Addr == h.Addr }) {
				hs = append(hs, h)
			}
		}
		judged[id] = hs
	}
	cfgs, err := o.deploy.ProxyConfigs(ctx, in, ext, o.placement(ctx, di))
	traceMu.Lock()
	for node, cfg := range cfgs {
		o.refused.remember(cfg, trace[node])
	}
	traceMu.Unlock()
	if len(judged) > 0 || err == nil {
		o.leftOutBuilt(ctx, judged, err == nil)
	}
	if err == nil {
		// Only a finished build counts as seen: the daily watch pushes again
		// when a failed one left the proxy on the old list (the Syncer does
		// not retry a failed build, only a failed push).
		o.trustedSeen.Store(seen)
		o.fwdw.kick(ctx, o) // an approval that just landed ends its address problem now
	}
	return cfgs, err
}

// ingressRanges are the ranges of every connector ingress in use that may
// be trusted server wide, and the connections whose fetch failed (their
// usable ranges are still here, never more than Trusted answered). The
// ranges of a kind an org installed are only on its use (the host guard of
// its hosts): that org's connector must not make X-Forwarded-For believed
// for other sites or open the firewall. So with an org level install the
// visitor's real address is not taken from X-Forwarded-For unless the admin
// adds the proxy's ranges to the trusted proxies setting.
func (o *Orchestrator) ingressRanges(ctx context.Context) ([]netip.Prefix, []ingressUse, map[string]error, error) {
	uses, err := o.ingressesInUse(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	// Each connection is asked at the same moment as the others, its own
	// ingresses one after another: one stalled connector costs one limit,
	// never one per ingress, and never holds up another connection.
	var out []netip.Prefix
	failed := map[string]error{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for first := 0; first < len(uses); {
		last := first
		for last < len(uses) && uses[last].ConnectorID == uses[first].ConnectorID {
			last++
		}
		wg.Add(1)
		go func(group []ingressUse) {
			defer wg.Done()
			// after a connector that did not answer the others are only read
			// from what is kept: a context that is already over
			cctx := ctx
			for i := range group {
				if group[i].Private { // a private way in has no proxy ranges to ask for
					continue
				}
				ps, err := group[i].ti.Trusted(cctx, group[i].Ingress)
				if err != nil {
					mu.Lock()
					if failed[group[i].ConnectorID] == nil {
						failed[group[i].ConnectorID] = err
					}
					mu.Unlock()
					if adapter.IsRetry(err) && cctx == ctx {
						var cancel context.CancelFunc
						cctx, cancel = context.WithCancel(ctx)
						cancel()
					}
				}
				group[i].ranges = ps
			}
		}(uses[first:last])
		first = last
	}
	wg.Wait()
	for _, u := range uses {
		if e, ok := o.kinds.Entry(u.Kind); ok && e.Owner.Scope != connectors.OrgScope {
			out = append(out, u.ranges...)
		}
	}
	return out, uses, failed, nil
}

// hostRanges are the ranges of each host's picked connector ingress, for that
// host's through guard only. Never nil: that is what turns the split on.
func hostRanges(uses []ingressUse) map[string][]string {
	out := map[string][]string{}
	for _, u := range uses {
		if u.Private { // served on the private listener only: no through guard
			continue
		}
		for _, h := range u.Hosts {
			out[h] = trustedList(out[h], u.ranges)
		}
	}
	return out
}

// trustedList is the trusted proxies setting plus the ranges, without doubles.
// seenRanges is what the proxy config was built from: the server wide list
// and each host's own ranges.
func seenRanges(setting string, ranges []netip.Prefix, uses []ingressUse) string {
	return fmt.Sprint(strings.Join(trustedList(splitList(setting), ranges), ","), hostRanges(uses))
}

func trustedList(set []string, ranges []netip.Prefix) []string {
	out := slices.Clone(set)
	for _, p := range ranges {
		if s := p.Masked().String(); !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// trustedWatch runs daily: it asks the ingresses in use for their ranges
// again, warns on the connection whose fetch failed, and pushes the proxy
// config when the list is not the one last built.
func (o *Orchestrator) trustedWatch(ctx context.Context) {
	ranges, uses, failed, err := o.ingressRanges(ctx)
	if err != nil {
		slog.Warn("proxy: ingress ranges not read", "err", err)
		return
	}
	for _, u := range uses {
		key := connAlertKey(u.ConnectorID) + ".ranges"
		if ferr, bad := failed[u.ConnectorID]; bad {
			msg := "Connector " + u.Connector + " could not fetch its proxy ranges: " + ferr.Error()
			if c, err := o.store.Connectors.Get(ctx, u.ConnectorID); err == nil && c.OrgID != nil {
				msg = o.connWho(ctx, c.OrgID, u.Connector) + ": could not fetch its proxy ranges: " + ferr.Error()
			}
			o.openProblem(ctx, key, SevWarning, msg)
		} else {
			o.clearProblem(ctx, key)
		}
	}
	o.sweep(ctx, "conn.", func(rest string) bool {
		id, ok := strings.CutSuffix(rest, ".ranges")
		return !ok || slices.ContainsFunc(uses, func(u ingressUse) bool { return u.ConnectorID == id })
	})
	raw, err := o.settings.Get(ctx, "trusted_proxies")
	if err != nil {
		return
	}
	if seenRanges(raw, ranges, uses) != o.trustedSeen.Load() {
		if err := o.sync.Sync(ctx); err != nil {
			slog.Warn("proxy: push after ranges changed", "err", err)
		}
	}
}

// placement answers deploy.Placement: the tile's env node and, unless the
// controller both runs and serves it, the tile's VIP (its pause container's
// address on the env network) so another node's Caddy can reach it. A tile
// whose VIP cannot be read keeps "" and is served by container name, as before.
func (o *Orchestrator) placement(ctx context.Context, defIngress string) deploy.Placement {
	return func(tileID string) (ingress, node, vip, privateVIP string) {
		t, err := o.store.Tiles.Get(ctx, tileID)
		if err != nil {
			return "", "", "", ""
		}
		node, err = o.envNode(ctx, t.EnvironmentID)
		if err != nil {
			return "", "", "", ""
		}
		ingress, _ = o.IngressFor(ctx, tileID)
		ctl, err := o.controllerID(ctx)
		if err != nil {
			return ingress, node, "", ""
		}
		lookup := func() string {
			if v, ok := o.tileVIP(ctx, node, t.ID); ok {
				return v.String()
			}
			return ""
		}
		if needsVIP(node, ctl, cmp.Or(ingress, defIngress)) {
			vip = lookup()
		}
		// The private rows are served by the default ingress node, which may
		// not be the one the tile's public rows pick.
		switch {
		case !needsVIP(node, ctl, defIngress):
		case vip != "" && cmp.Or(ingress, defIngress) == defIngress:
			privateVIP = vip
		default:
			privateVIP = lookup()
		}
		return ingress, node, vip, privateVIP
	}
}

// needsVIP: only the controller's own Caddy shares a network with the
// controller's replicas; every other ingress dials the tile's VIP over the mesh.
func needsVIP(node, ctl, ingress string) bool {
	return node != ctl || ingress != ctl
}

// caddyFor is a worker's Caddy admin API, nil while the node has no connection.
func (o *Orchestrator) caddyFor(nodeID string) caddyNode {
	c, err := o.nodeExtras(nodeID)
	if err != nil || c == nil {
		return nil
	}
	return c
}

// caddyNode is one worker's Caddy admin API through its extras client
// (workerclient.Client satisfies it).
type caddyNode interface {
	Caddy(ctx context.Context, method, path string, body []byte) (*http.Response, error)
}

// workerLoadTimeout caps one POST /load to a worker's Caddy, so a stuck
// worker frees its lane for the retry.
const workerLoadTimeout = 20 * time.Second

// proxyPush is the Syncer's PushNode. The controller's config goes to the
// local admin socket (push); a worker's goes through worker(id), which
// returns nil for a node with no connection.
func proxyPush(controller func(context.Context) (string, error), push func(context.Context, json.RawMessage) error, worker func(nodeID string) caddyNode, down func(ctx context.Context, nodeID string) error) func(context.Context, string, json.RawMessage) error {
	return func(ctx context.Context, node string, cfg json.RawMessage) error {
		ctl, err := controller(ctx)
		if err != nil {
			return err
		}
		if node == ctl {
			return push(ctx, cfg)
		}
		w := worker(node)
		if w == nil {
			return down(ctx, node)
		}
		lctx, cancel := context.WithTimeout(ctx, workerLoadTimeout)
		defer cancel()
		resp, err := w.Caddy(lctx, http.MethodPost, "/load", cfg)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
			return fmt.Errorf("caddy on node %s: %s: %s", node, resp.Status, strings.TrimSpace(string(b)))
		}
		return nil
	}
}

// publicBase is an operated tile's public URL: its auto name under the
// nearest resource visible to its stack (REWRITE.md "Domain resources"),
// once a domain row routes that name to the tile. "" otherwise: an
// unrouted name as endpoint would send every consumer to a host nothing
// serves.
// ponytail: a domain resource rename re-publishes the bindings; other moves
// of the visible resources (a new nearer resource) do not.
func (o *Orchestrator) publicBase(ctx context.Context, t store.Tile) string {
	host, _, err := o.autoHost(ctx, t)
	if err != nil {
		return ""
	}
	ds, err := o.domains.ListByTile(ctx, t.ID)
	if err != nil {
		return ""
	}
	for _, d := range ds {
		if d.Host != host || d.RedirectTo != "" {
			continue
		}
		if d.HTTPS {
			return "https://" + host
		}
		return "http://" + host
	}
	return ""
}

// autoHost is the tile's generated name under the nearest domain resource
// visible to its stack, and that resource: what an auto domain attaches and
// what publicBase looks for.
func (o *Orchestrator) autoHost(ctx context.Context, t store.Tile) (string, DomainResource, error) {
	return o.autoHostAs(ctx, t, "")
}

// autoHostAs is autoHost for the env under slug (""  = its own): the name
// the tile gets once the env is renamed.
func (o *Orchestrator) autoHostAs(ctx context.Context, t store.Tile, slug string) (string, DomainResource, error) {
	e, err := o.envs.Get(ctx, t.EnvironmentID)
	if err != nil {
		return "", DomainResource{}, err
	}
	if slug != "" {
		e.Slug = slug
	}
	st, err := o.stacks.Get(ctx, t.StackID)
	if err != nil {
		return "", DomainResource{}, err
	}
	og, err := o.orgs.Get(ctx, st.OrgID)
	if err != nil {
		return "", DomainResource{}, err
	}
	vis, err := o.domainres.Visible(ctx, st.ID, st.OrgID)
	if err != nil {
		return "", DomainResource{}, err
	}
	if len(vis) == 0 {
		return "", DomainResource{}, errs.Conflictf(
			"No domain resource to nest under. Add one in the server, organization or stack domain settings first.",
		)
	}
	def, err := o.envs.IsDefault(ctx, e)
	if err != nil {
		return "", DomainResource{}, err
	}
	host := domainres.AutoHost(vis[0], og.Slug, st.Slug, e.Slug, t.Slug, def)
	return host, vis[0], nil
}

// TileAutoHost is the generated name the tile's auto button attaches, ""
// when no domain resource is visible to it.
func (o *Orchestrator) TileAutoHost(ctx context.Context, tileID string) (string, error) {
	t, err := o.tiles.Get(ctx, tileID)
	if err != nil {
		return "", err
	}
	host, _, err := o.autoHost(ctx, t)
	if _, ok := errs.IsConflict(err); ok {
		return "", nil
	}
	return host, err
}

// repoLock serialises git work on one clone dir.
func (o *Orchestrator) repoLock(dir string) func() {
	m, _ := o.repoLocks.LoadOrStore(dir, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// clone checks out url at commit ("" = the branch's head) into dir
// through the org's connector connectorID names; "" is NoConnector. It returns the commit checked out.
func (o *Orchestrator) clone(
	ctx context.Context,
	orgID, connectorID, url, branch, dir, commit string,
	log io.Writer,
) (git.Repo, string, error) {
	env, err := o.cloneEnv(ctx, orgID, connectorID, url)
	if err != nil {
		return git.Repo{}, "", err
	}
	r := git.Repo{
		Dir:    dir,
		Root:   filepath.Join(o.cfg.DataDir, "repos"),
		URL:    url,
		Branch: branch,
		Auth:   func(context.Context) []string { return env },
	}
	sha, err := r.Checkout(ctx, commit, log)
	return r, sha, err
}

// configHead is the tip of the stack's config branch, or of the repo's
// default branch when it names none: the branch and its commit.
func (o *Orchestrator) configHead(ctx context.Context, st store.Stack) (branch, sha string, err error) {
	env, err := o.cloneEnv(ctx, st.OrgID, o.stackConnector(ctx, st), st.ConfigRepo)
	if err != nil {
		return "", "", err
	}
	r := git.Repo{
		URL:    st.ConfigRepo,
		Branch: st.ConfigBranch,
		Auth:   func(context.Context) []string { return env },
	}
	return r.Head(ctx)
}

// tileHead is the tip of git tile t's branch: the branch and its commit.
func (o *Orchestrator) tileHead(ctx context.Context, t store.Tile) (branch, sha string, err error) {
	st, err := o.stacks.Get(ctx, t.StackID)
	if err != nil {
		return "", "", err
	}
	env, err := o.cloneEnv(ctx, st.OrgID, o.tileConnector(ctx, st, t.GitURL), t.GitURL)
	if err != nil {
		return "", "", err
	}
	r := git.Repo{URL: t.GitURL, Branch: t.GitBranch, Auth: func(context.Context) []string { return env }}
	return r.Head(ctx)
}

// cloneEnv is the connector's auth env lines for url, or WithGit's.
func (o *Orchestrator) cloneEnv(ctx context.Context, orgID, connectorID, url string) ([]string, error) {
	if o.gitEnv != nil {
		return o.gitEnv, nil
	}
	if connectorID == "" {
		return nil, connector.NoConnector{Host: connector.Host(url)}
	}
	// a read: the org's own connector or a server one shared with it
	c, err := o.conns.UsableFor(ctx, orgID, connectorID, url)
	if err != nil {
		return nil, err
	}
	return o.conns.CloneEnv(ctx, c, url)
}

// stackConnector is the connector id the stack's config repo clones
// through (connector.ForStack); "" when none, which cloneEnv refuses.
func (o *Orchestrator) stackConnector(ctx context.Context, st store.Stack) string {
	if o.gitEnv != nil {
		return ""
	}
	og, cs, ok := o.connectorsOf(ctx, st.OrgID)
	if !ok {
		return ""
	}
	c, _ := connector.ForStack(cs, og, st)
	return c.ID
}

// tileConnector is the connector id a tile's clone uses (connector.ForTile).
func (o *Orchestrator) tileConnector(ctx context.Context, st store.Stack, url string) string {
	if o.gitEnv != nil {
		return ""
	}
	og, cs, ok := o.connectorsOf(ctx, st.OrgID)
	if !ok {
		return ""
	}
	c, _ := connector.ForTile(cs, og, st, url)
	return c.ID
}

// connectorsOf is org orgID and its connected connectors.
func (o *Orchestrator) connectorsOf(ctx context.Context, orgID string) (store.Org, []store.Connector, bool) {
	og, err := o.orgs.Get(ctx, orgID)
	if err != nil {
		return og, nil, false
	}
	cs, err := o.conns.ListConnected(ctx, orgID)
	return og, cs, err == nil
}

// stackFile is promote's Config: the stack file at commit of the config repo,
// and a fetcher for its includes at the same commit.
func (o *Orchestrator) stackFile(
	ctx context.Context,
	st store.Stack,
	commit string,
	log io.Writer,
) ([]byte, promote.Fetcher, error) {
	if st.ConfigRepo == "" {
		return nil, nil, errors.New("this stack has no config repo")
	}
	dir := filepath.Join(o.cfg.DataDir, "repos", "config-"+st.ID)
	unlock := o.repoLock(dir)
	defer unlock()
	r, _, err := o.clone(ctx, st.OrgID, o.stackConnector(ctx, st), st.ConfigRepo, st.ConfigBranch, dir, commit, log)
	if err != nil {
		return nil, nil, err
	}
	return clonedStackFile(ctx, r, st, commit)
}

// fileID is the git object id of path in the stack's config repo at commit.
// A commit the clone lacks is fetched first.
func (o *Orchestrator) fileID(ctx context.Context, st store.Stack, commit, path string) (string, error) {
	if st.ConfigRepo == "" {
		return "", errors.New("this stack has no config repo")
	}
	dir := filepath.Join(o.cfg.DataDir, "repos", "config-"+st.ID)
	unlock := o.repoLock(dir)
	defer unlock()
	env, err := o.cloneEnv(ctx, st.OrgID, o.stackConnector(ctx, st), st.ConfigRepo)
	if err != nil {
		return "", err
	}
	r := git.Repo{
		Dir:    dir,
		Root:   filepath.Join(o.cfg.DataDir, "repos"),
		URL:    st.ConfigRepo,
		Branch: st.ConfigBranch,
		Auth:   func(context.Context) []string { return env },
	}
	if !r.Has(ctx, commit) {
		if _, err := r.Checkout(ctx, commit, io.Discard); err != nil {
			return "", err
		}
	}
	return r.ObjectID(ctx, commit, path)
}

// clonedStackFile is stackFile read from the local clone r, no fetch.
func clonedStackFile(ctx context.Context, r git.Repo, st store.Stack, commit string) ([]byte, promote.Fetcher, error) {
	path := st.ConfigPath
	if path == "" {
		path = promote.DefaultPath
	}
	data, err := r.ReadFile(ctx, commit, path)
	fetch := func(p string) ([]byte, error) {
		if strings.HasSuffix(p, "/") {
			// ponytail: a trailing slash asks for the folder's files, NUL
			// joined, so Config keeps one Fetcher type; a typed lister
			// when a second caller needs one.
			names, err := r.ListTree(ctx, commit, p)
			return []byte(strings.Join(names, "\x00")), err
		}
		return r.ReadFile(ctx, commit, p)
	}
	return data, fetch, err
}

// TileOutsideStackFile: t's stack runs from a stack file and the file its
// env took last does not declare t, so the next promote removes it (the
// same test as the plan's deletes). It reads the local clone only, never
// fetches: anything it cannot read (no release yet, no clone, a bad file)
// answers false.
func (o *Orchestrator) TileOutsideStackFile(ctx context.Context, t Tile) bool {
	st, err := o.stacks.Get(ctx, t.StackID)
	if err != nil || st.ConfigRepo == "" {
		return false
	}
	e, err := o.envs.Get(ctx, t.EnvironmentID)
	if err != nil || e.ReleaseID == nil {
		return false
	}
	pins, err := o.releases.Pins(ctx, *e.ReleaseID)
	commit := pins[release.ConfigSlug].CommitSHA
	r := git.Repo{Dir: filepath.Join(o.cfg.DataDir, "repos", "config-"+st.ID)}
	if err != nil || commit == "" || !r.Has(ctx, commit) {
		return false
	}
	og, err := o.orgs.Get(ctx, st.OrgID)
	if err != nil {
		return false
	}
	data, fetch, err := clonedStackFile(ctx, r, st, commit)
	if err != nil {
		return false
	}
	f, err := promote.Load(data, fetch, og.Slug)
	if err != nil {
		return false
	}
	base := ""
	if e.BaseEnvID != nil {
		if b, err := o.envs.Get(ctx, *e.BaseEnvID); err == nil {
			base = b.Slug
		}
	}
	re, ok := f.EnvFor(e.Slug, base)
	_, declared := re.Tiles[t.Slug]
	return ok && !declared
}

// orgFile is the org's config file at commit ("" = the bound branch's
// head) and the commit it was read at; "" when the clone itself failed.
func (o *Orchestrator) orgFile(ctx context.Context, og store.Org, commit string, log io.Writer) ([]byte, string, error) {
	dir := filepath.Join(o.cfg.DataDir, "repos", "orgconfig-"+og.ID)
	unlock := o.repoLock(dir)
	defer unlock()
	r, sha, err := o.clone(ctx, og.ID, og.ConfigConnectorID, og.ConfigRepo, og.ConfigBranch, dir, commit, log)
	if err != nil {
		return nil, "", err
	}
	data, err := r.ReadFile(ctx, sha, cmp.Or(og.ConfigPath, orgconfig.DefaultPath))
	return data, sha, err
}

// serverFile is the server config file at commit ("" = the bound branch's
// head) and the commit it was read at; "" when the clone itself failed. The
// binding's connector is a server connector, looked up as one: the org-side
// resolution never runs here.
func (o *Orchestrator) serverFile(ctx context.Context, commit string, log io.Writer) ([]byte, string, error) {
	b, err := o.ServerConfigBinding(ctx)
	if err != nil {
		return nil, "", err
	}
	if b.Repo == "" {
		return nil, "", errs.Conflictf("The server has no config repo; bind one first.")
	}
	env := o.gitEnv
	if env == nil {
		if b.ConnectorID == "" {
			return nil, "", errs.Conflictf("The server's config repo names no connector; bind one.")
		}
		c, err := o.conns.Server(ctx, b.ConnectorID)
		if err != nil {
			return nil, "", err
		}
		if env, err = o.conns.CloneEnv(ctx, c, b.Repo); err != nil {
			return nil, "", err
		}
	}
	dir := filepath.Join(o.cfg.DataDir, "repos", "serverconfig")
	unlock := o.repoLock(dir)
	defer unlock()
	r := git.Repo{
		Dir:    dir,
		Root:   filepath.Join(o.cfg.DataDir, "repos"),
		URL:    b.Repo,
		Branch: b.Branch,
		Auth:   func(context.Context) []string { return env },
	}
	sha, err := r.Checkout(ctx, commit, log)
	if err != nil {
		return nil, "", err
	}
	data, err := r.ReadFile(ctx, sha, cmp.Or(b.Path, serverconfig.DefaultPath))
	return data, sha, err
}

// buildTile is promote's Build: clone the tile's repo at commit, build its
// Dockerfile, return the image row id.
func (o *Orchestrator) buildTile(
	ctx context.Context,
	st store.Stack,
	t store.Tile,
	commit string,
	log io.Writer,
) (string, error) {
	return o.buildInto(ctx, st, t, commit, "", log)
}

// buildInto is buildTile into ref, an image row a release already pins
// (deploy's Build: the row and its id stay); "" names a new one.
func (o *Orchestrator) buildInto(
	ctx context.Context,
	st store.Stack,
	t store.Tile,
	commit, ref string,
	log io.Writer,
) (_ string, err error) {
	defer func(start time.Time) { selfmetrics.Build(err, time.Since(start)) }(time.Now())
	if t.BuildInternet == settings.InternetNone {
		ctx = docker.WithNoNetwork(ctx)
	}
	og, err := o.orgs.Get(ctx, st.OrgID)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(o.cfg.DataDir, "repos", tileCheckout(st, t))
	unlock := o.repoLock(dir)
	defer unlock()
	r, _, err := o.clone(ctx, st.OrgID, o.tileConnector(ctx, st, t.GitURL), t.GitURL, t.GitBranch, dir, commit, log)
	if err != nil {
		return "", err
	}
	bctx, err := r.Under(t.BuildContext)
	if err != nil {
		return "", err
	}
	df, err := dockerfileIn(r, t.BuildContext, t.DockerfilePath)
	if err != nil {
		return "", err
	}
	var args map[string]string
	if strings.TrimSpace(t.BuildArgs) != "" {
		// ponytail: build args are literals; refs in them are not expanded.
		if err := json.Unmarshal([]byte(t.BuildArgs), &args); err != nil {
			return "", err
		}
	}
	// The checkout stays on the controller; a builder-tagged worker gets the
	// build context streamed over the mesh (the docker CLI through its
	// proxied Docker). The image goes into the cluster registry: the env's
	// node, and any node a move takes it to, gets it loaded from there.
	ctl, err := o.controllerID(ctx)
	if err != nil {
		return "", err
	}
	repo := regfront.Repo(og.Slug, st.Slug, t.Slug)
	if ref == "" {
		if ref, err = o.images.Name(ctx, "localhost:"+installspec.RegistryPort+"/"+repo, commit, uuid.NewString()); err != nil {
			return "", err
		}
	}
	return buildFallback(o.builderNode(ctx, ctl), ctl,
		func(n string) (string, error) { return o.buildOn(ctx, n, st.OrgID, repo, ref, bctx, df, args, log) },
		func(n string) bool { return o.nodeAnswers(ctx, n) }, log)
}

// dockerfileIn is the Dockerfile a build uses. An explicit path stays
// repo-relative. With none, the context folder's Dockerfile wins, then the
// repo root's; neither existing is an error naming both.
func dockerfileIn(r git.Repo, buildContext, explicit string) (string, error) {
	// A saved tile stores "Dockerfile" for none (tile.Validate), so it is not explicit.
	if explicit != "" && explicit != "Dockerfile" {
		return r.Under(explicit)
	}
	inCtx := filepath.ToSlash(filepath.Join(buildContext, "Dockerfile"))
	for _, p := range []string{inCtx, "Dockerfile"} {
		df, err := r.Under(p)
		if err != nil {
			return "", err
		}
		if fi, err := os.Stat(df); err == nil && fi.Mode().IsRegular() {
			return df, nil
		}
	}
	return "", fmt.Errorf("no Dockerfile found: tried %s and Dockerfile at the repo root", inCtx)
}

// tileCheckout names a tile's build clone. Never the tile's id: a push
// builds a tile from its stack-file row before any row is saved, so the id
// is "". The stack and slug key it (one build per slug per push); the repo
// hash keeps an env whose tile points at another repo out of its clone,
// since a clone keeps fetching from the remote it was made from.
func tileCheckout(st store.Stack, t store.Tile) string {
	h := sha256.Sum256([]byte(promote.NormalizeRepo(t.GitURL)))
	return "tile-" + st.ID + "-" + t.Slug + "-" + hex.EncodeToString(h[:4])
}

// buildOn builds ref on nodeID and copies it into the cluster registry
// (pushLocal): the node's Docker saves it, the controller writes it.
func (o *Orchestrator) buildOn(
	ctx context.Context,
	nodeID, orgID, repo, ref, dir, dockerfile string,
	args map[string]string,
	log io.Writer,
) (string, error) {
	slog.Info("build: placed", "node", nodeID, "ref", ref)
	ctx = docker.WithNode(ctx, nodeID)
	img, err := o.images.Build(ctx, orgID, dir, dockerfile, ref, args, log)
	if err != nil {
		return "", err
	}
	if o.cfg.FakeHost == "" { // a fake host has no registry
		leave, err := o.regs.Hold(ctx)
		if err != nil {
			return "", err
		}
		_, err = o.pushLocal(ctx, ref)
		leave()
		if err != nil {
			return "", err
		}
	}
	// The write went past the front, so the row is recorded here.
	_, tag, _ := strings.Cut(strings.TrimPrefix(ref, "localhost:"+installspec.RegistryPort+"/"+repo), ":")
	o.registryPushed(ctx, regfront.Pushed{Repo: repo, Reference: tag, Kind: regfront.KindNode, Subject: nodeID})
	return img.ID, nil
}

// panelSpec is the upgrade's container spec; the installer supplies it.
func (o *Orchestrator) panelSpec(image string) docker.ContainerSpec {
	if o.cfg.PanelSpec == nil {
		return docker.ContainerSpec{}
	}
	return o.cfg.PanelSpec(image)
}

// upgradeArchive is the pre-upgrade panel archive; its object key is the
// path the upgrade reports.
func (o *Orchestrator) upgradeArchive(ctx context.Context, log io.Writer) (string, error) {
	if o.cfg.PanelSpec == nil {
		return "", errors.New("no panel spec: this install cannot upgrade itself")
	}
	r, err := o.panelBackup(ctx, log, "upgrade", "")
	return r.ObjectKey, err
}

// RunPanelSwap is `stackrd upgrade-swap`, run inside the one-shot helper
// container: swap the panel for the spec in STACKR_SWAP_SPEC.
func RunPanelSwap(ctx context.Context) error {
	spec, err := panel.SpecFromEnv()
	if err != nil {
		return err
	}
	d, err := docker.New()
	if err != nil {
		return err
	}
	leaf := panel.New(d)
	if mv, ok, merr := panel.MoveFromEnv(); merr != nil {
		return merr
	} else if ok {
		err = leaf.Move(ctx, spec, mv)
	} else {
		err = leaf.Swap(ctx, spec)
	}
	if errors.Is(err, panel.ErrRolledBack) && os.Getenv(panel.RetryEnv) != "" {
		// The panel's helper (it has a restart policy): the old panel runs
		// again, and a non-zero exit would make Docker run the whole swap
		// again. The installer's foreground run keeps the exit code.
		slog.Error("upgrade: swap failed, old panel restored", "err", err)
		return nil
	}
	return err
}

// keyLogCapVersion is the build whose boot last ran controllerLogCap.
const keyLogCapVersion = "controller_logcap_version"

// How long the boot waits for the upgrade hold to end (upgraderDone), and
// how often it looks.
var logCapWait, logCapPoll = 5 * time.Minute, 2 * time.Second

// controllerLogCap sets Docker's log cap on the controller once per build,
// as the installer and a worker upgrade do; the panel's own Update reaches
// it this way. It runs at boot before the system images are published, and
// a worker rollout starts only after that publish (rolloutAfterBoot), so
// when daemon.json changes the Docker restart bounces this panel before any
// rollout exists; the next boot finds the build recorded and goes on. The
// upgrade helper is waited for first: a Docker restart mid-swap would leave
// the old panel behind. The build is recorded before the run, so a Docker
// that refuses the cap is not restarted at every boot. It only warns.
func (o *Orchestrator) controllerLogCap(ctx context.Context) {
	// A swap copy left beside the database means a helper died mid-swap.
	// Kept: it may be the only database the old panel can open.
	// While the helper still runs, the copy belongs to the swap that booted this panel.
	// Only a running helper counts: a dead one stays as an exited container.
	busy := o.UpgradeHeld()
	for _, f := range panel.Leftovers(o.cfg.DBPath) {
		if busy {
			break
		}
		slog.Warn("upgrade: database copy left from an interrupted swap, kept", "file", f)
	}
	if o.cfg.PanelSpec == nil || o.cfg.FakeHost != "" || o.cfg.Version == "" {
		return // not an installed panel: no host to touch
	}
	capDone, _, _ := o.store.Settings.Get(ctx, keyLogCapVersion)
	fwDone, _, _ := o.store.Settings.Get(ctx, keyFirewallVersion)
	if capDone == o.cfg.Version && fwDone == o.cfg.Version {
		return
	}
	ctx, err := o.withController(ctx)
	var image string
	if err == nil {
		image, err = o.runningPanelImage(ctx)
	}
	if err != nil {
		slog.Warn("docker log cap: not set", "err", err)
		return
	}
	// The boot firewall unit first: the log cap may restart Docker and with it
	// this panel. Recorded only once it is in, so a failure is retried.
	if fwDone != o.cfg.Version {
		state := filepath.Join(o.cfg.DataDir, "keys", worker.StateFile)
		if err := o.runHostHelper(ctx, image, "host-run", "firewall-unit", state); err != nil {
			slog.Warn("boot firewall unit: not installed", "err", err)
		} else if err := o.store.Settings.Set(ctx, keyFirewallVersion, o.cfg.Version); err != nil {
			slog.Warn("boot firewall unit: not recorded", "err", err)
		}
	}
	if capDone != o.cfg.Version {
		err := o.store.Settings.Set(ctx, keyLogCapVersion, o.cfg.Version)
		if err == nil {
			err = o.runHostHelper(ctx, image, "host-run", "docker-logcap")
		}
		if err != nil {
			slog.Warn("docker log cap: not set", "err", err)
		}
	}
}

// keyFirewallVersion is the build whose boot last installed the boot
// firewall unit on the controller.
const keyFirewallVersion = "controller_firewall_version"

// runHostHelper runs `stackrd <args>` from image on this host and waits for
// it (docker-logcap: the helper waits for the cap's unit, Docker's restart
// included).
func (o *Orchestrator) runHostHelper(ctx context.Context, image string, args ...string) error {
	_ = o.docker.StopRemove(ctx, hostHelperName) // a leftover of an earlier run
	id, err := o.docker.Run(ctx, hostHelperSpec(image, args...))
	if err != nil {
		return err
	}
	defer func() { _ = o.docker.StopRemove(context.WithoutCancel(ctx), id) }()
	wctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	code, err := o.docker.Wait(wctx, id)
	if err == nil && code != 0 {
		out, _ := o.docker.Logs(ctx, id, 20)
		err = fmt.Errorf("host helper exited %d: %s", code, out)
	}
	return err
}

// runningPanelImage is this panel's own image, once the upgrade helper that
// started it is done (the proxy's image may still be the old build's).
func (o *Orchestrator) runningPanelImage(ctx context.Context) (string, error) {
	if _, err := o.upgraderDone(ctx); err != nil {
		return "", err
	}
	ps, err := o.docker.List(ctx, map[string]string{installspec.LabelRole: "panel"})
	ps = slices.DeleteFunc(ps, func(c docker.Container) bool { return c.State != "running" })
	if err != nil {
		return "", err
	}
	if len(ps) != 1 {
		return "", fmt.Errorf("%d running panel containers, want 1", len(ps))
	}
	return ps[0].Image, nil
}

// upgraderDone waits until no upgrade helper runs and returns the helpers
// left behind. The wait is the upgrade hold's (watchUpgrader waits on the
// helper): one wait, read from memory, then one list.
func (o *Orchestrator) upgraderDone(ctx context.Context) ([]docker.Container, error) {
	for deadline := time.Now().Add(logCapWait); o.UpgradeHeld(); {
		if time.Now().After(deadline) {
			return nil, errors.New("the upgrade helper is still running")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(logCapPoll):
		}
	}
	return o.docker.List(ctx, map[string]string{installspec.LabelRole: "upgrader"})
}

// clearUpgrader removes the panel Update's helper once it is done: one that
// exited 0 swapped this panel in. A failed one stays for its logs; the next
// Update's Launch removes it.
func (o *Orchestrator) clearUpgrader(ctx context.Context) {
	ctx, err := o.withController(ctx)
	if err != nil {
		slog.Warn("upgrade helper: not removed", "err", err)
		return
	}
	cs, err := o.upgraderDone(ctx)
	for _, c := range cs {
		if d, ierr := o.docker.Inspect(ctx, c.ID); ierr == nil && d.State == "exited" && d.ExitCode == 0 {
			err = errors.Join(err, o.docker.StopRemove(ctx, c.ID))
		}
	}
	if err != nil {
		slog.Warn("upgrade helper: not removed", "err", err)
	}
}
