package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/extconn"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// The connector API: the small HTTP surface an installed (outside) connector
// calls. A bearer token names the install, the node the call came in through
// must be the install's node, and each call is checked against the
// permissions the install was approved for. It is a plain handler: the
// listener that carries it (the node's, the controller's own) checks the
// node's certificate and says which node it was with WithConnectorNode.

// Permissions the API checks, as extmanifest names them.
const (
	permAddresses = "addresses.read"
	permNodes     = "nodes.read"
	permWarnings  = "warnings.write"
)

const (
	connAPIRate       = 10      // calls a second, per install
	connAPIBody       = 1 << 20 // bytes of a request body
	connAPIFails      = 10      // bad tokens from one source before it is locked out
	connAPIFailSpan   = time.Minute
	connAPILockout    = time.Minute
	connAPILogEvery   = time.Minute // the same refusal is written to the security log this often
	connAPIRefresh    = time.Minute
	connAPIWarnings   = 20               // open warnings per install
	connAPIRefreshGap = 30 * time.Second // a refresh asked sooner than this after the last does nothing
	connAPIMaxSource  = 4096             // sources remembered before the idle ones are dropped
	connAPIWriteBytes = 20 << 20         // bytes an install may write to its storage box a minute
)

type connNodeKey struct{}

// WithConnectorNode is ctx marked with the id of the node a connector call
// came in through. The listener sets it after it has checked the node's
// certificate (on the controller's own listener: the controller's node id).
// A request without it is refused.
func WithConnectorNode(ctx context.Context, nodeID string) context.Context {
	return context.WithValue(ctx, connNodeKey{}, nodeID)
}

func connectorNodeFrom(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(connNodeKey{}).(string)
	return id, ok && id != ""
}

type connNetKey struct{}

// WithConnectorNetwork is ctx marked with the id of the install whose own
// network the call arrived on. The listener that owns that network sets it.
// The token's install must be that one, so a token taken from one
// connector is no good from any other network. A request without it is
// refused.
func WithConnectorNetwork(ctx context.Context, installID string) context.Context {
	return context.WithValue(ctx, connNetKey{}, installID)
}

func connectorNetworkFrom(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(connNetKey{}).(string)
	return id, ok && id != ""
}

// ConnectorAPI is the handler for /v1/ of the connector API. It is not
// mounted anywhere by itself.
func (o *Orchestrator) ConnectorAPI() http.Handler {
	o.extapiOnce.Do(func() {
		o.extapi = &connAPI{o: o, buckets: map[string]*bucket{}, fails: map[string]*failures{}, logged: map[string]time.Time{}, refreshed: map[string]time.Time{}, refreshing: map[string]bool{}}
	})
	return o.extapi
}

type bucket struct {
	tokens float64
	at     time.Time
}

type failures struct {
	n      int
	since  time.Time
	locked time.Time // locked out until
}

// connAPI keeps its limits in memory.
// ponytail: one mutex and in memory maps, per process; a shared limiter if the API ever runs on several panels.
type connAPI struct {
	o  *Orchestrator
	mu sync.Mutex
	// stepGrants maps temporary bearer hashes to live scoped step grants.
	stepGrants sync.Map
	// buckets are the call allowance per install id, fails the bad tokens per
	// remote address, logged when a refusal was last written.
	buckets map[string]*bucket
	// wbuckets are the bytes an install may still write to its storage box.
	wbuckets map[string]*bucket
	fails    map[string]*failures
	logged   map[string]time.Time
	// refreshed is when an install's refresh last started, refreshing the
	// installs whose refresh is running.
	refreshed  map[string]time.Time
	refreshing map[string]bool
	warnMu     sync.Mutex // the count of open warnings and the write under it
}

type connCall struct {
	perm string
	fn   func(a *connAPI, w http.ResponseWriter, r *http.Request, in store.ConnectorInstall)
}

var connCalls = map[string]connCall{
	"GET /v1/storage":         {"", (*connAPI).kvGet},
	"PUT /v1/storage":         {"", (*connAPI).kvPut},
	"DELETE /v1/storage":      {"", (*connAPI).kvDelete},
	"GET /v1/storage/keys":    {"", (*connAPI).kvKeys},
	"GET /v1/addresses":       {permAddresses, (*connAPI).addresses},
	"GET /v1/nodes":           {permNodes, (*connAPI).nodes},
	"POST /v1/warnings/set":   {permWarnings, (*connAPI).warnSet},
	"POST /v1/warnings/clear": {permWarnings, (*connAPI).warnClear},
	"POST /v1/refresh":        {"", (*connAPI).refresh},
	"GET /v1/handoff":         {"", (*connAPI).handoff},
	"POST /v1/status":         {"", (*connAPI).status},
}

func (a *connAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	src := remoteHost(r)
	nodeID, ok := connectorNodeFrom(ctx)
	if !ok {
		slog.Error("connector api: a call came in on a path that names no node")
		a.refused(ctx, "", src, "no node")
		apiErr(w, http.StatusUnauthorized, "Not signed in.")
		return
	}
	// the source address is only as good as the node that says it: a node
	// can lock out its own callers, never another node's
	lock := nodeID + "|" + src
	locked := a.lockedOut(lock)
	// a bad try from a locked out source is refused without being counted or
	// looked at; a good token is no guess, see below
	badTry := func(id, why string) {
		if locked {
			apiErr(w, http.StatusTooManyRequests, "Too many bad tries. Wait a minute.")
			return
		}
		a.fail(lock)
		a.refused(ctx, id, src, why)
		apiErr(w, http.StatusUnauthorized, "Not signed in.")
	}
	netID, ok := connectorNetworkFrom(ctx)
	if !ok {
		slog.Error("connector api: a call came in on a path that names no network")
		a.refused(ctx, "", src, "no network")
		apiErr(w, http.StatusUnauthorized, "Not signed in.")
		return
	}
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	grant, isStep := a.connectorStepGrant(token)
	var in store.ConnectorInstall
	var err error
	if isStep {
		in, err = a.o.extconn.Get(ctx, grant.installID)
	} else {
		in, err = a.o.extconn.ByToken(ctx, token)
	}
	switch {
	case errors.Is(err, errs.ErrNotFound):
		badTry("", "bad token")
		return
	case err != nil:
		slog.Error("connector api: token lookup", "err", err)
		apiErr(w, http.StatusInternalServerError, "Something went wrong.")
		return
	}
	if in.NodeID != nodeID {
		badTry(in.ID, "wrong node")
		return
	}
	if in.ID != netID {
		badTry(in.ID, "wrong network")
		return
	}
	var scoped context.Context
	accountCall := r.Method == http.MethodGet && r.URL.Path == connectorRemovalAccountsPath
	if isStep {
		allowed := (grant.storage && isConnectorStorageCall(r.URL.Path)) || (grant.accounts != nil && accountCall)
		if !allowed {
			apiErr(w, http.StatusForbidden, "This step grant does not allow this call.")
			return
		}
		scoped = grant.ctx
	} else {
		scoped, err = a.o.connectorActiveAPI(ctx, in, r.URL.Path)
		if err != nil {
			if errors.Is(err, errConnectorLifecycleActive) || errors.Is(err, errs.ErrRefused) {
				apiErr(w, http.StatusForbidden, "This connector's normal API is paused.")
			} else {
				apiErr(w, http.StatusInternalServerError, "Something went wrong.")
			}
			return
		}
	}
	if scoped != nil {
		stepCtx, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(scoped, cancel)
		defer cancel()
		defer stop()
		r = r.WithContext(stepCtx)
	}
	if locked {
		// the new container of an update gets the old one's address: a good
		// token clears what the old token's failures put there
		a.unlock(lock)
	}
	a.o.ts.touch(in.ID, time.Now()) // the connector is alive: the panel's silence counts from here
	if !a.allow(in.ID) {
		a.refusedOnce(ctx, in.ID, src, "rate limit", connAPILogEvery)
		w.Header().Set("Retry-After", "1")
		apiErr(w, http.StatusTooManyRequests, "Too many calls. Try again shortly.")
		return
	}
	if accountCall {
		if !isStep || grant.ctx.Err() != nil {
			apiErr(w, http.StatusForbidden, "Account settings are available only to an approved removal step.")
			return
		}
		writeConnectorRemovalAccounts(w, r, grant.accounts)
		return
	}
	c, ok := connCalls[r.Method+" "+r.URL.Path]
	if !ok {
		apiErr(w, http.StatusNotFound, "No such call.")
		return
	}
	if c.perm != "" {
		has, err := a.o.extconn.HasGrant(ctx, in.ID, c.perm)
		if err != nil {
			slog.Error("connector api: grants", "install", in.ID, "err", err)
			apiErr(w, http.StatusInternalServerError, "Something went wrong.")
			return
		}
		if !has {
			a.refusedOnce(ctx, in.ID, src, "needs "+c.perm, connAPILogEvery)
			apiErr(w, http.StatusForbidden, "not allowed: needs "+c.perm)
			return
		}
	}
	if r.URL.Path == "/v1/storage" && (r.Method == http.MethodPut || r.Method == http.MethodDelete) {
		auth := connectorStorageWrite{grant: scoped}
		if scoped == nil {
			auth.history, err = a.o.store.ConnectorLifecycleRuns.Count(ctx, in.ID)
			if err != nil {
				apiFail(w, err)
				return
			}
		}
		r = r.WithContext(context.WithValue(r.Context(), connectorStorageWriteKey{}, auth))
	}
	r.Body = http.MaxBytesReader(w, r.Body, connAPIBody)
	c.fn(a, w, r, in)
}

func remoteHost(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return h
}

// allow takes one call from the install's bucket: 10 a second, a burst of 10.
func (a *connAPI) allow(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	b := a.buckets[id]
	if b == nil {
		b = &bucket{tokens: connAPIRate, at: now}
		a.buckets[id] = b
	}
	b.tokens = min(connAPIRate, b.tokens+now.Sub(b.at).Seconds()*connAPIRate)
	b.at = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// allowWrite takes n bytes from the install's write allowance: 20 MB a
// minute, a burst of 20 MB.
func (a *connAPI) allowWrite(id string, n int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.wbuckets == nil {
		a.wbuckets = map[string]*bucket{}
	}
	now := time.Now()
	b := a.wbuckets[id]
	if b == nil {
		b = &bucket{tokens: connAPIWriteBytes, at: now}
		a.wbuckets[id] = b
	}
	b.tokens = min(connAPIWriteBytes, b.tokens+now.Sub(b.at).Seconds()*connAPIWriteBytes/60)
	b.at = now
	if b.tokens < float64(n) {
		return false
	}
	b.tokens -= float64(n)
	return true
}

func (a *connAPI) unlock(src string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.fails, src)
}

func (a *connAPI) lockedOut(src string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	f := a.fails[src]
	return f != nil && time.Now().Before(f.locked)
}

// fail counts a bad token (or a good one from the wrong node) from src;
// connAPIFails of them in a minute lock the source out for a minute.
// src is the node id and the source address together.
func (a *connAPI) fail(src string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if len(a.fails) > connAPIMaxSource {
		for k, f := range a.fails {
			if now.After(f.locked) && now.Sub(f.since) > connAPIFailSpan {
				delete(a.fails, k)
			}
		}
	}
	f := a.fails[src]
	if f == nil {
		f = &failures{since: now}
		a.fails[src] = f
	}
	if now.Sub(f.since) > connAPIFailSpan {
		f.n, f.since = 0, now
	}
	if f.n++; f.n >= connAPIFails {
		f.locked, f.n = now.Add(connAPILockout), 0
	}
}

// refused writes a refused call to the security log. The token is never in
// the detail.
func (a *connAPI) refused(ctx context.Context, installID, src, why string) {
	a.audit(ctx, securitylog.ConnectorRefused, installID, src, why)
}

// refusedOnce is refused, but the same refusal of one install only every
// span: a connector that loops would flood the log.
func (a *connAPI) refusedOnce(ctx context.Context, installID, src, why string, span time.Duration) {
	a.auditOnce(ctx, securitylog.ConnectorRefused, installID, src, why, why, span)
}

// auditOnce writes a log line unless one of the same action and reason of
// this install was written within span.
func (a *connAPI) auditOnce(ctx context.Context, action, installID, src, detail, reason string, span time.Duration) {
	key := action + "|" + installID + "|" + reason
	a.mu.Lock()
	last, seen := a.logged[key]
	if seen && time.Since(last) < span {
		a.mu.Unlock()
		return
	}
	if len(a.logged) > connAPIMaxSource {
		clear(a.logged)
	}
	a.logged[key] = time.Now()
	a.mu.Unlock()
	a.audit(ctx, action, installID, src, detail)
}

func (a *connAPI) audit(ctx context.Context, action, installID, src, detail string) {
	err := securitylog.New(a.o.store.SecurityEvents).Append(context.WithoutCancel(ctx), securitylog.Event{
		Action: action, ActorID: ConnectorActorID(installID), TargetKind: "connector_install", TargetID: installID, IP: src, Detail: detail,
	})
	if err != nil {
		slog.Error("audit", "action", action, "error", err.Error())
	}
}

func apiJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func apiErr(w http.ResponseWriter, status int, msg string) {
	apiJSON(w, status, map[string]string{"error": msg})
}

func apiOK(w http.ResponseWriter) { apiJSON(w, http.StatusOK, map[string]bool{"ok": true}) }

// apiFail answers an error of the leaves in plain words; anything it does
// not know is a 500 that says nothing.
func apiFail(w http.ResponseWriter, err error) {
	var big *http.MaxBytesError
	inv, isInv := errs.IsInvalid(err)
	tl, isBig := errs.IsTooLarge(err)
	switch {
	case errors.Is(err, errConnectorWriteChanged):
		apiErr(w, http.StatusConflict, errConnectorWriteChanged.Error())
	case errors.Is(err, errConnectorLifecycleActive):
		apiErr(w, http.StatusForbidden, "This connector's normal API is paused.")
	case isInv:
		apiErr(w, http.StatusBadRequest, inv.Msg)
	case isBig:
		apiErr(w, http.StatusRequestEntityTooLarge, tl.Msg)
	case errors.As(err, &big):
		apiErr(w, http.StatusRequestEntityTooLarge, "The request is too big (1 MB at most).")
	case errors.Is(err, errs.ErrNotFound):
		apiErr(w, http.StatusNotFound, "Not found.")
	default:
		slog.Error("connector api", "err", err)
		apiErr(w, http.StatusInternalServerError, "Something went wrong.")
	}
}

// readJSON reads the body into v; an empty body is an empty object.
func readJSON(r *http.Request, v any) error {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return nil
	}
	if err := json.Unmarshal(b, v); err != nil {
		return errs.Invalidf("body", "The body is not valid JSON.")
	}
	return nil
}

// ---- the storage box ----

func (a *connAPI) kvGet(w http.ResponseWriter, r *http.Request, in store.ConnectorInstall) {
	v, err := a.o.extconn.KVGet(r.Context(), in.ID, r.URL.Query().Get("key"))
	if err != nil {
		apiFail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(v)
}

func (a *connAPI) kvPut(w http.ResponseWriter, r *http.Request, in store.ConnectorInstall) {
	b, err := io.ReadAll(r.Body)
	if err == nil && !a.allowWrite(in.ID, len(b)+len(r.URL.Query().Get("key"))) {
		apiErr(w, http.StatusTooManyRequests, "Too much written. Try again shortly.")
		return
	}
	if err == nil {
		err = a.writeStorage(r.Context(), in, func(leaf *extconn.Leaf) error {
			return leaf.KVPut(r.Context(), in.ID, r.URL.Query().Get("key"), b)
		})
	}
	if err != nil {
		apiFail(w, err)
		return
	}
	apiOK(w)
}

func (a *connAPI) kvDelete(w http.ResponseWriter, r *http.Request, in store.ConnectorInstall) {
	err := a.writeStorage(r.Context(), in, func(leaf *extconn.Leaf) error {
		return leaf.KVDelete(r.Context(), in.ID, r.URL.Query().Get("key"))
	})
	if err != nil && !errors.Is(err, errs.ErrNotFound) {
		apiFail(w, err)
		return
	}
	apiOK(w)
}

func (a *connAPI) kvKeys(w http.ResponseWriter, r *http.Request, in store.ConnectorInstall) {
	keys, err := a.o.extconn.KVList(r.Context(), in.ID, r.URL.Query().Get("prefix"))
	if err != nil {
		apiFail(w, err)
		return
	}
	apiJSON(w, http.StatusOK, map[string]any{"keys": append([]string{}, keys...)})
}

// ---- addresses and nodes ----

// ConnectorAddress is one canonical host as the connector API shows it.
// Never more than this: no setting, secret, user or key.
type ConnectorAddress struct {
	Host        string `json:"host"`
	Org         string `json:"org"`
	Stack       string `json:"stack"`
	Environment string `json:"environment"`
	Tile        string `json:"tile"`
	Node        string `json:"node"`         // the node it is served from
	NodeAddress string `json:"node_address"` // that node's public address, "" when none
	TileIngress string `json:"tile_ingress"` // the ingress in effect
	Private     bool   `json:"private"`
	PrivateDNS  bool   `json:"private_dns"`
}

// ConnectorPanel is the panel host when panel over Tailscale is on.
type ConnectorPanel struct {
	Host       string `json:"host"`
	PrivateDNS bool   `json:"private_dns"`
}

// ConnectorPanelProbe is a TLS readiness check. It carries no DNS intent.
type ConnectorPanelProbe struct {
	Host     string `json:"host"`
	Path     string `json:"path"`
	Listener string `json:"listener"`
}

// ConnectorInventory is the answer of GET /v1/addresses: a snapshot stamped
// with the plan generation. Complete is false when any host could not be
// resolved; such a host is left out, never reported as direct, and an
// incomplete snapshot must never drive a cleanup.
type ConnectorInventory struct {
	Generation string `json:"generation"`
	Complete   bool   `json:"complete"`
	// Unknown is the hosts in scope whose ingress could not be resolved (a
	// broken connection): never public, left out of Addresses. A connector
	// keeps whatever it holds for them and acts on the rest.
	Unknown                  []string                 `json:"unknown,omitempty"`
	Addresses                []ConnectorAddress       `json:"addresses"`
	Panel                    *ConnectorPanel          `json:"panel"`
	PanelPreflight           *ConnectorPanelProbe     `json:"panel_preflight,omitempty"`
	PrivateRecords           []ConnectorPrivateRecord `json:"private_records,omitempty"`
	PrivateRecordsGeneration string                   `json:"private_records_generation,omitempty"`
}

func (a *connAPI) addresses(w http.ResponseWriter, r *http.Request, in store.ConnectorInstall) {
	ctx := r.Context()
	account, err := a.o.privateDNSAccount(ctx, in.ID)
	if err != nil {
		apiFail(w, err)
		return
	}
	out, err := a.o.connectorAddressesFor(ctx, in.OrgID, account)
	if err != nil {
		apiFail(w, err)
		return
	}
	if probe, installID, err := a.o.panelListenerProbe(ctx); err == nil && installID == in.ID {
		out.PanelPreflight = probe
	}

	apiJSON(w, http.StatusOK, out)
}

// connectorAddresses is every host of orgID's tiles (nil = every org's), one
// per canonical host, with the ingress the one resolver (ingressPlan) gives it.
func (o *Orchestrator) connectorAddresses(ctx context.Context, orgID *string) (ConnectorInventory, error) {
	return o.connectorAddressesFor(ctx, orgID, "")
}

func (o *Orchestrator) connectorAddressesFor(ctx context.Context, orgID *string, account string) (ConnectorInventory, error) {
	plan, err := o.ingressPlan(ctx)
	if err != nil {
		return ConnectorInventory{}, err
	}
	ds, err := o.domains.List(ctx)
	if err != nil {
		return ConnectorInventory{}, err
	}
	inventory, err := o.addressesOf(ctx, orgID, plan, ds)
	if err != nil {
		return ConnectorInventory{}, err
	}
	if account != "" && orgID == nil {
		inventory.PrivateRecords, inventory.PrivateRecordsGeneration = privateDNSRecords(plan, ds, account)
	}
	return inventory, nil
}

// addressesOf builds the inventory from a plan and the domain rows read
// after it. A host the plan has and the rows lost (it went in between) makes
// the snapshot incomplete: the generation would claim a host the answer lacks.
func (o *Orchestrator) addressesOf(ctx context.Context, orgID *string, plan HostPlan, ds []Domain) (ConnectorInventory, error) {
	slices.SortFunc(ds, func(x, y Domain) int { return strings.Compare(x.ID, y.ID) })
	// a broken connection of another org does not make this org's answer incomplete
	complete := true
	var unknown []string
	for h, org := range plan.Unknown {
		if orgID == nil || org == "" || org == *orgID {
			complete = false
			unknown = append(unknown, h)
		}
	}
	slices.Sort(unknown)
	listed := make(map[string]bool, len(ds))
	for _, d := range ds {
		listed[canonHost(d.Host)] = true
	}
	for h := range plan.Hosts {
		if !listed[h] {
			complete = false
			break
		}
	}
	type placed struct{ name, addr string }
	scopes, nodes := map[string]*addrScope{}, map[string]placed{}
	var def string
	seen := map[string]bool{}
	out := []ConnectorAddress{}
	for _, d := range ds {
		host := canonHost(d.Host)
		if seen[host] {
			continue
		}
		sc, ok := scopes[d.TileID]
		if !ok {
			sc = o.addrScopeOf(ctx, d.TileID, orgID)
			if sc == nil && !o.otherOrgTile(ctx, d.TileID, orgID) {
				complete = false // a tile, stack, org or env that could not be read
			}
			scopes[d.TileID] = sc
		}
		if sc == nil {
			continue
		}
		seen[host] = true
		pol, ok := plan.Hosts[host]
		if !ok { // its ingress could not be resolved: left out, never guessed direct
			complete = false
			continue
		}
		nid, err := o.IngressFor(ctx, d.TileID)
		if err == nil && nid == "" {
			if def == "" {
				def, err = o.DefaultIngress(ctx)
			}
			nid = def
		}
		if err != nil {
			return ConnectorInventory{}, err
		}
		p, ok := nodes[nid]
		if !ok {
			v4, v6, name, err := o.nodeAddrs(ctx, nid)
			if err != nil && !errors.Is(err, errs.ErrNotFound) {
				return ConnectorInventory{}, err
			}
			p = placed{name: name}
			if v4.IsValid() {
				p.addr = v4.String()
			} else if v6.IsValid() {
				p.addr = v6.String()
			}
			nodes[nid] = p
		}
		out = append(out, ConnectorAddress{Host: host, Org: sc.org, Stack: sc.stack, Environment: sc.env, Tile: sc.tile,
			Node: p.name, NodeAddress: p.addr, TileIngress: pol.Want, Private: pol.Private, PrivateDNS: pol.SplitDNS})
	}
	slices.SortFunc(out, func(x, y ConnectorAddress) int { return strings.Compare(x.Host, y.Host) })
	inv := ConnectorInventory{Generation: plan.Generation, Complete: complete, Unknown: unknown, Addresses: out}
	if plan.Panel != nil && orgID == nil {
		inv.Panel = &ConnectorPanel{Host: plan.Panel.Host, PrivateDNS: plan.Panel.SplitDNS}
	}
	return inv, nil
}

type addrScope struct{ org, stack, env, tile string }

// addrScopeOf is where tile tileID sits, nil when it is another org's (orgID set)
// or cannot be read.
func (o *Orchestrator) addrScopeOf(ctx context.Context, tileID string, orgID *string) *addrScope {
	t, err := o.store.Tiles.Get(ctx, tileID)
	if err != nil {
		return nil
	}
	st, err := o.stacks.Get(ctx, t.StackID)
	if err != nil || (orgID != nil && st.OrgID != *orgID) {
		return nil
	}
	og, oerr := o.store.Orgs.Get(ctx, st.OrgID)
	en, eerr := o.store.Environments.Get(ctx, t.EnvironmentID)
	if oerr != nil || eerr != nil {
		return nil
	}
	return &addrScope{og.Name, st.Name, en.Name, t.Name}
}

// otherOrgTile is true when the tile reads fine but is another org's.
func (o *Orchestrator) otherOrgTile(ctx context.Context, tileID string, orgID *string) bool {
	if orgID == nil {
		return false
	}
	t, err := o.store.Tiles.Get(ctx, tileID)
	if err != nil {
		return false
	}
	st, err := o.stacks.Get(ctx, t.StackID)
	return err == nil && st.OrgID != *orgID
}

// ConnectorNode is one node as the connector API shows it. An org level
// install sees what an org member sees of the nodes: the placements open to
// the org, by name; a server level one sees every node.
type ConnectorNode struct {
	ID    string   `json:"id,omitempty"`
	Name  string   `json:"name"`
	Role  string   `json:"role,omitempty"`
	State string   `json:"state,omitempty"`
	Tags  []string `json:"tags"`
}

func (a *connAPI) nodes(w http.ResponseWriter, r *http.Request, in store.ConnectorInstall) {
	ctx := r.Context()
	out := []ConnectorNode{}
	if in.OrgID != nil {
		ps, err := a.o.OfferedPlacements(ctx, *in.OrgID, Needs{})
		if err != nil {
			apiFail(w, err)
			return
		}
		for _, p := range ps {
			tags := []string{}
			if p.Ingress {
				tags = append(tags, node.TagIngress)
			}
			if p.Egress {
				tags = append(tags, node.TagEgress)
			}
			out = append(out, ConnectorNode{Name: p.Name, Tags: tags})
		}
	} else {
		ns, err := a.o.nodeLeaf().List(ctx)
		if err != nil {
			apiFail(w, err)
			return
		}
		for _, n := range ns {
			out = append(out, ConnectorNode{ID: n.ID, Name: n.Name, Role: n.Role, State: n.Status, Tags: append([]string{}, node.Tags(n)...)})
		}
		slices.SortFunc(out, func(x, y ConnectorNode) int { return strings.Compare(x.Name, y.Name) })
	}
	apiJSON(w, http.StatusOK, map[string]any{"nodes": out})
}

// ---- warnings and refresh ----

func warnKey(installID, name string) string { return "alert.xconn." + installID + "." + name }

type warnBody struct {
	Name    string `json:"name"`
	Message string `json:"message"`
}

func (b warnBody) check(needMessage bool) error {
	if n := len(b.Name); n == 0 || n > 64 || strings.Trim(b.Name, "abcdefghijklmnopqrstuvwxyz0123456789-_") != "" {
		return errs.Invalidf("name", "A warning name is 1 to 64 lower case letters, digits, dashes or underscores.")
	}
	if b.Name == "run" || b.Name == "manifest" { // stackr's own problem keys of an install
		return errs.Invalidf("name", "That warning name is taken. Use another.")
	}
	if needMessage && strings.TrimSpace(b.Message) == "" {
		return errs.Invalidf("message", "A warning needs a message.")
	}
	return nil
}

func (a *connAPI) warnSet(w http.ResponseWriter, r *http.Request, in store.ConnectorInstall) {
	var b warnBody
	err := readJSON(r, &b)
	b.Message = connectors.PlainText(b.Message)
	if err == nil {
		err = b.check(true)
	}
	if err != nil {
		apiFail(w, err)
		return
	}
	a.warnMu.Lock()
	defer a.warnMu.Unlock()
	ctx, key := r.Context(), warnKey(in.ID, b.Name)
	if !a.o.hasProblem(ctx, key) && a.openWarnings(ctx, in.ID) >= connAPIWarnings {
		apiErr(w, http.StatusConflict, "Too many warnings. Clear one first.")
		return
	}
	who := cmpLabel(in)
	if in.OrgID != nil {
		who = a.o.connWho(ctx, in.OrgID, who)
	}
	a.o.openProblem(ctx, key, SevWarning, who+": "+b.Message)
	a.auditOnce(ctx, securitylog.ConnectorWarn, in.ID, remoteHost(r), b.Name, "", connAPILogEvery)
	apiOK(w)
}

// openWarnings counts the warnings the connector set, not stackr's own
// (.run and .manifest).
func (a *connAPI) openWarnings(ctx context.Context, installID string) int {
	rows, err := a.o.store.Settings.ListPrefix(ctx, problemKey(warnKey(installID, "")))
	if err != nil {
		return connAPIWarnings
	}
	n := 0
	for k := range rows {
		if !strings.HasSuffix(k, ".run") && !strings.HasSuffix(k, ".manifest") {
			n++
		}
	}
	return n
}

func (a *connAPI) warnClear(w http.ResponseWriter, r *http.Request, in store.ConnectorInstall) {
	var b warnBody
	err := readJSON(r, &b)
	if err == nil {
		err = b.check(false)
	}
	if err != nil {
		apiFail(w, err)
		return
	}
	key := warnKey(in.ID, b.Name)
	had := a.o.hasProblem(r.Context(), key)
	a.o.clearProblem(r.Context(), key)
	if had { // the connector says it is well again: a failed check need not wait for the next pass
		a.o.detach(r.Context(), func(ctx context.Context) {
			ctx, cancel := context.WithTimeout(ctx, connAPIRefresh)
			defer cancel()
			a.o.recheckFailing(ctx, in.ID)
		})
	}
	a.auditOnce(r.Context(), securitylog.ConnectorWarnClear, in.ID, remoteHost(r), b.Name, "", connAPILogEvery)
	apiOK(w)
}

// recheckFailing asks again each connection of install id whose last check failed.
func (o *Orchestrator) recheckFailing(ctx context.Context, installID string) {
	cs, err := o.store.Connectors.ListAll(ctx)
	if err != nil {
		return
	}
	for _, c := range cs {
		if c.Kind != connectorKindPrefix+installID || c.CheckError == "" || ctx.Err() != nil {
			continue
		}
		if c, err := o.conns.Of(ctx, c.OrgID, c.ID); err == nil {
			o.check(ctx, c)
		}
	}
}

func cmpLabel(in store.ConnectorInstall) string {
	if in.Label != "" {
		return in.Label
	}
	return in.Name
}

// refresh asks again, now, every connection of the install's kind. It
// answers at once; the checks run on.
func (a *connAPI) refresh(w http.ResponseWriter, r *http.Request, in store.ConnectorInstall) {
	ctx, o := r.Context(), a.o
	a.auditOnce(ctx, securitylog.ConnectorRefresh, in.ID, remoteHost(r), "", "", connAPILogEvery)
	a.mu.Lock()
	if a.refreshing[in.ID] || time.Since(a.refreshed[in.ID]) < connAPIRefreshGap {
		a.mu.Unlock()
		apiOK(w)
		return
	}
	if len(a.refreshed) > connAPIMaxSource {
		clear(a.refreshed)
	}
	a.refreshing[in.ID], a.refreshed[in.ID] = true, time.Now()
	a.mu.Unlock()
	done := func() {
		a.mu.Lock()
		delete(a.refreshing, in.ID)
		a.mu.Unlock()
	}
	kind := "x-" + in.ID
	if _, err := o.kind(kind); err != nil { // not registered (yet): nothing to ask
		done()
		apiOK(w)
		return
	}
	cs, err := o.store.Connectors.ListAll(ctx)
	if err != nil {
		done()
		apiFail(w, err)
		return
	}
	o.detach(ctx, func(ctx context.Context) {
		defer done()
		ctx, cancel := context.WithTimeout(ctx, connAPIRefresh)
		defer cancel()
		for _, c := range cs {
			if c.Kind != kind || ctx.Err() != nil {
				continue
			}
			if c, err := o.conns.Of(ctx, c.OrgID, c.ID); err == nil {
				o.check(ctx, c)
			}
		}
	})
	apiOK(w)
}
