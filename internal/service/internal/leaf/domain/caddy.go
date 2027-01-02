package domain

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/crypto/bcrypt"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/allowlist"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Install is the install-wide half of the config: facts from settings and
// the domain resources' ACME accounts.
type Install struct {
	AdminListen    string // required on every config, or Caddy falls back to its own localhost
	ACMEEmail      string // the instance account
	ACMECA         string // dev.env ACME_CA: a private CA's directory URL; "" = Caddy's default
	ACMECARoot     string // dev.env ACME_CA_ROOT: that CA's root PEM, a path inside the proxy container
	Accounts       []Account
	Managed        []string // managed DNS domains: wildcards under them get DNS-01 through stackrd
	TLSOff         bool     // STACKR_TLS=off: plain HTTP only, no certificates
	IPv4Only       bool     // listen on 0.0.0.0 only, not the IPv6 wildcard
	TrustedProxies []string // the front proxies; every ingress node gets them
	// AdminProxies and HostRanges split the "through" guard from the
	// server wide TrustedProxies. When HostRanges is non nil (even empty) a
	// site's guard is AdminProxies plus HostRanges[its host]; when nil the
	// guard is TrustedProxies.
	AdminProxies  []string
	HostRanges    map[string][]string
	SitesThrough  string // sites_through: "proxy" makes through-the-proxy the default of every site; else direct
	PanelHost     string // the panel's public host; skipped when a bare IP, localhost or ""
	PanelUpstream string // the panel's internal dial address, e.g. stackrd:8080
	// Custom is proxy_custom: a JSON array of Caddy HTTP route objects,
	// appended after every route of ours on the main server (https, or http
	// with TLS off). Additive, never a whole-config replace, so the panel
	// vhost and the tiles always survive it.
	Custom string
	// DefaultIngress is the node the panel route and any route without an
	// ingress node of its own follow. Only BuildNode and BuildAll read it.
	DefaultIngress string
	ControllerID   string // only the controller may request implicit wildcard certificates
	// IngressNodes are the nodes tagged ingress: BuildAll makes each one a
	// config even with nothing routed to it, so its probe answers.
	IngressNodes []string
	// Probe is the port-forward probe's path: on every host, over HTTP and
	// HTTPS, it answers NodeID (BuildNode sets it to the node's id), so a
	// request from outside tells which node a NAT forwards to. "" = none.
	Probe, NodeID string
	// AccessLog turns on JSON access logs to stdout (logger http.log.access)
	// for the tile-serving servers. By default the line carries no query
	// string, no headers but User-Agent, and the client address; the three
	// flags below put those parts back or take the address away.
	// OnTile, when set, is told of every tile judged: nil error = every row
	// built, else the tile's held rows (HeldRows). They are then no error of
	// the build (one tile's bad route must not fail the push of the others).
	// Nil: Build returns the errors.
	OnTile                               func(tileID string, err error)
	AccessLog                            bool
	AccessQuery, AccessIP, AccessHeaders bool

	// Private is the private listener, rendered only by BuildNode on the
	// default ingress node (nil = none: the address is not attached yet, or
	// nothing is private). PrivateHosts are the hosts it serves, exact names
	// only. ClosedHosts are every host whose public listeners answer as a host
	// stackr does not know does, a 404 (the private ones, and the ones that
	// are blocked): on every node, first, before any other route.
	Private *PrivateServer
	// PanelPrivate also serves the panel host (the exact name, no registry.
	// host) on the private listener; its certificate is the public one.
	PanelPrivate       bool
	PanelTailnetOnly   bool
	PanelIngressToken  string
	PanelPreflightPath string
	PrivateHosts       []string
	ClosedHosts        []string
	// RowSeals, when non-nil, are the stored ingress picks of every host's
	// rows as the plan that made ClosedHosts and PrivateHosts read them
	// (HostSeals). CloseUnsealed closes a host whose rows at build time are
	// not those, or that the plan did not know: the plan was resolved
	// before the rows were read, and a row saved between must never render
	// public.
	RowSeals map[string]string
	// ConnectorNets are the blocks of the connector networks whose members
	// have no business on the public listeners: every public server aborts a
	// request from them first, whatever the host firewall does with traffic
	// inside one bridge.
	ConnectorNets []netip.Prefix

	// Refused are the rows Caddy would not load (id -> the RowSig it refused):
	// a row still as it was is held, never sent again, so the push of
	// everybody else lands.
	Refused map[string]string
	// RefusedWhy is why, in short plain words, for the same rows.
	RefusedWhy map[string]string
	// Routes, when set, is told of each server built: the stored row behind
	// each route, in the order of the server's routes, so an error that names
	// "route 7" can be traced to its row. node is the BuildNode's.
	Routes func(node, server string, rows []RouteRow)
}

func (in Install) emit(server string, rows []RouteRow) {
	if in.Routes != nil {
		in.Routes(in.NodeID, server, rows)
	}
}

// HostSeals fingerprints each host's rows by the ingress they name.
func HostSeals(ds []store.Domain) map[string]string {
	by := map[string][]string{}
	for _, d := range ds {
		k := hostKey(d.Host)
		by[k] = append(by[k], d.ID+"="+d.TileIngress)
	}
	out := make(map[string]string, len(by))
	for k, v := range by {
		slices.Sort(v)
		out[k] = strings.Join(v, ",")
	}
	return out
}

// CloseUnsealed adds to in.ClosedHosts every host of tiles whose rows are not
// the ones in.RowSeals were taken from. No seals, no change.
func CloseUnsealed(in Install, tiles []TileRoute) Install {
	if in.RowSeals == nil {
		return in
	}
	var ds []store.Domain
	for _, t := range tiles {
		ds = append(ds, t.Domains...)
	}
	now := HostSeals(ds)
	closed := slices.Clone(in.ClosedHosts)
	for h, seal := range now {
		if want, ok := in.RowSeals[h]; (!ok || want != seal) && !strings.Contains(h, "*") {
			closed = append(closed, h)
		}
	}
	in.ClosedHosts = closed
	return in
}

// PrivateServer is where the private listener binds and the one network a
// PROXY header is believed from (the connector's).
type PrivateServer struct {
	Listen netip.AddrPort
	Allow  netip.Prefix
}

// Account is a domain resource that names its own ACME email. A host
// uses the account of the longest base it equals or ends in.
type Account struct{ Host, Email string }

// TileRoute is one exposed tile: its rows plus the facts the rows lack.
type TileRoute struct {
	TileID     string
	Upstreams  []string // replica names on the tile's ingress network
	HealthPath string   // "" = no active health check
	// HTTP check tuning; 0 = Caddy/stackr default.
	HealthStatus, HealthIntervalS, HealthTimeoutS, HealthRetries int
	Protect                                                      *BasicAuth // the settings cascade's answer, when a domain carries none
	Domains                                                      []store.Domain
	Expand                                                       Expand // this tile's refs; nil = Build's
	// ExpandList resolves the refs of an allow list (params only, no secrets);
	// nil = Build's.
	ExpandList Expand
	// IngressNode is the node whose Caddy serves the rows ("" = the default
	// ingress node). Node is where the tile runs and VIP its address on the
	// env network; when the two nodes differ the upstream is VIP:port, not
	// the replica names.
	IngressNode, Node, VIP string
	// Fwd is where each forward auth URL of the tile's domains is dialled,
	// resolved by the caller (the build makes no lookup). A URL missing from
	// it leaves the route out.
	Fwd map[string]FwdTarget
	// PrivateVIP is VIP as the default ingress node dials it, for the rows
	// on the private listener (the pick of the tile's own ingress node may
	// differ from the default one).
	PrivateVIP string
}

// NodeRoute is an external route with the ingress node that serves it ("" =
// the default ingress node).
type NodeRoute struct {
	Route
	IngressNode string
}

// Expand resolves ${{ }} refs in a basic-auth password (params' resolver).
type Expand func(string) (string, error)

type route = map[string]any

type placed struct {
	host, path string
	r          any
	row        RouteRow // the stored row it came from; zero for the rest
}

// RouteRow names the stored row a route of a Caddy server came from, with a
// signature of the row as it was read (RowSig).
type RouteRow struct {
	ID, Sig, Host, Path string
	Raw                 bool // a raw Caddy row: its handlers are unknown, so it may be a login
}

// HeldRoute is the 503 a row's address answers when the row is held.
func HeldRoute(host, path string) map[string]any { return heldRoute(host, path) }

// RowSig is a fingerprint of everything of a row (and its tile's health
// check) that goes into its routes: an edit changes it.
func RowSig(d store.Domain, t TileRoute) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%s|%d|%t|%t|%s|%s|%s|%s|%d|%d|%d|%d", d.Host, d.Path, d.ContainerPort, d.HTTPS, d.ForceHTTPS, d.RedirectTo, d.ProxyJSON, d.RawCaddy,
		t.HealthPath, t.HealthStatus, t.HealthIntervalS, t.HealthTimeoutS, t.HealthRetries)
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// Build turns every exposed tile and every external route into one whole
// Caddy config. A row that will not build is held (503, a dead route beats a
// wrong one) and named in the error; the tile's other rows are served and the
// config is still good to push.
func Build(in Install, tiles []TileRoute, routes []Route, expand Expand) (json.RawMessage, error) {
	return build(in, tiles, tiles, routes, expand)
}

// build is Build with the tiles the private listener serves apart from the
// ones the public listeners do (BuildNode passes the private rows of tiles
// on every node, whatever ingress node serves their public rows).
func build(in Install, tiles, private []TileRoute, routes []Route, expand Expand) (json.RawMessage, error) {
	if in.AdminListen == "" {
		return nil, errors.New("domain: the Caddy config needs the admin listen address")
	}
	tlsOn := !in.TLSOff
	// A closed or private name Caddy cannot read (bad punycode) would fail the
	// whole load; its row is already left out, so the name has nothing to close.
	in.ClosedHosts, in.PrivateHosts = readableHosts(in.ClosedHosts), readableHosts(in.PrivateHosts)
	var plain, secure []placed
	var bad []error
	httpsHosts := map[string]bool{}
	var noCert []string // hosts on :443 that must not get a certificate of their own
	closed := hostSet(in.ClosedHosts)

	if h := in.PanelHost; h != "" && h != "localhost" && net.ParseIP(h) == nil && in.PanelUpstream != "" {
		registry := "registry." + h
		hosts := []string{h, registry}
		if in.PanelTailnetOnly {
			hosts = []string{registry}
		}
		serve := panelRoute(in, hosts, false)
		var gate []placed
		if foreign := foreignRanges(in, h); len(foreign) > 0 {
			// The panel's login throttle reads the forwarded address.
			gate = []placed{{"", "", ingressGuard(in, hosts, "", foreign), RouteRow{}}}
		}
		if tlsOn {
			secure = append(append(secure, gate...), placed{"", "", serve, RouteRow{}})
			for _, name := range hosts {
				plain = append(plain, placed{"", "", forceRoute(name, ""), RouteRow{}})
			}
			httpsHosts[h], httpsHosts[registry] = true, true // keep panel certificate renewal
		} else {
			plain = append(append(plain, gate...), placed{"", "", serve, RouteRow{}})
		}
	}

	if in.Probe != "" && in.NodeID != "" {
		r := route{"match": []route{{"path": []string{in.Probe}}}, "terminal": true,
			"handle": []route{{"handler": "static_response", "status_code": 200, "body": in.NodeID}}}
		plain, secure = append(plain, placed{"", in.Probe, r, RouteRow{}}), append(secure, placed{"", in.Probe, r, RouteRow{}})
	}

	plans := planRows(in, tiles, expand, tlsOn, closed, nil)
	for i, t := range tiles {
		var p, s []placed
		var held []error
		for _, rp := range plans[i] {
			d, lp := rp.d, strings.ToLower(rp.d.Path)
			if rp.err != nil {
				held = append(held, &leftOut{rp.addr, rp.err})
				if rp.noRoute {
					continue
				}
				if rp.cand {
					lp = "" // a glob held on its own text sorts last: it never shadows a login
				}
				// Never just skipped: the row's address would fall to a shorter
				// path or a wildcard of the same host, with no login.
				if tlsOn {
					s = append(s, placed{d.Host, lp, heldRoute(d.Host, d.Path), rp.ref})
					if !rp.cand {
						s = heldSemis(s, d, rp.ref)
					}
					if d.HTTPS {
						httpsHosts[d.Host] = true
					}
					// The held route's dot form must not be requested a certificate.
					noCert = append(noCert, d.Host+".")
					if !d.HTTPS {
						noCert = append(noCert, d.Host)
					}
				}
				p = append(p, placed{d.Host, lp, heldRoute(d.Host, d.Path), rp.ref})
				if !rp.cand {
					p = heldSemis(p, d, rp.ref)
				}
				if h, ok := heldPattern(rp); ok {
					p = append(p, h)
					if tlsOn {
						s = append(s, h)
					}
				}
				continue
			}
			// Each guard sits directly before its row's route with the same
			// sort key, so a longer path's row is never judged by a shorter
			// path's guard. The 405 for the methods a login row does not list
			// sits directly after it, so they never fall to a shorter path.
			other := otherMethods(d, t)
			put := func(dst []placed, r any, tail []route) []placed {
				var all []any
				for _, g := range rp.guards {
					dst = append(dst, placed{d.Host, lp, g, rp.ref})
					all = append(all, g)
				}
				dst = append(dst, placed{d.Host, lp, r, rp.ref})
				all = append(all, r)
				for _, x := range tail {
					dst = append(dst, placed{d.Host, lp, x, rp.ref})
					all = append(all, x)
				}
				return withSemis(dst, d, len(rp.gates) > 0, rp.ref, all)
			}
			if tlsOn {
				// An http-only row with a login rides :443 too (see onSecure):
				// with no route of its own the address would be answered by a
				// shorter path or a wildcard there, with no login. Where no
				// certificate covers the host the handshake fails as before, and
				// noCert keeps Caddy from requesting one for it.
				if d.HTTPS {
					httpsHosts[d.Host] = true
					s = put(s, rp.serve, other)
				} else {
					noCert = append(noCert, d.Host)
					if d.RawCaddy != "" {
						// Raw JSON can match any host or nothing at all: it never
						// rides the secure server, its address is held there.
						s = put(s, heldRoute(d.Host, d.Path), nil)
						s = heldSemis(s, d, rp.ref)
						noCert = append(noCert, d.Host+".")
					} else if rp.onSecure {
						s = put(s, rp.serve, other)
					}
				}
			}
			if tlsOn && d.HTTPS && d.ForceHTTPS && d.RedirectTo == "" {
				p = put(p, forceRoute(d.Host, d.Path), nil)
			} else {
				p = put(p, rp.serve, other)
			}
		}
		err := errors.Join(held...)
		if in.OnTile != nil {
			in.OnTile(t.TileID, err)
		} else if err != nil {
			bad = append(bad, fmt.Errorf("tile %s: %w", t.TileID, err))
		}
		plain, secure = append(plain, p...), append(secure, s...)
	}

	// Routes to other machines (admin-made) sit after the tiles; the sort in
	// server orders them with the rest.
	routes, err := dropClosedPassthrough(routes, closed)
	if err != nil {
		bad = append(bad, err)
	}
	rp, rs, wrapper := externalRoutes(routes, tlsOn, in)
	plain, secure = append(plain, rp...), append(secure, rs...)
	for _, p := range rs {
		if p.host != "" {
			httpsHosts[p.host] = true
		}
	}

	if tlsOn {
		// A closed host or a private one is a host matcher too, so Caddy would
		// ask a public CA for it. Only a host a row serves over https, or a
		// managed wildcard covers, gets a certificate; any other is skipped
		// (it could never get one, and a closed host must look like an unknown
		// one from outside, which has none either).
		secured := map[string]bool{}
		for _, ts := range [][]TileRoute{tiles, private} {
			for _, t := range ts {
				for _, d := range t.Domains {
					if d.HTTPS {
						secured[hostKey(d.Host)] = true
					}
				}
			}
		}
		for _, h := range slices.Concat(in.ClosedHosts, in.PrivateHosts) {
			k := hostKey(h)
			switch {
			case k == "" || strings.Contains(k, "*"):
			case secured[k] || httpsHosts[k] || ManagedOf(k, in.Managed) != "":
				httpsHosts[k] = true
			default:
				noCert = append(noCert, k)
			}
		}
		for _, h := range hostList(in.ClosedHosts) {
			noCert = append(noCert, h+".") // the absolute form of the closed-host route
		}
	}
	custom, err := customRoutes(in.Custom)
	if err != nil {
		bad = append(bad, err) // left out like a broken tile; the rest still pushes
	}
	httpTail := custom
	if tlsOn {
		httpTail = nil
		for _, h := range customHosts(custom) {
			if !httpsHosts[h] { // a host stackr already routes has its :80 route
				plain = append(plain, placed{h, "", forceRoute(h, ""), RouteRow{}})
			}
			httpsHosts[h] = true // the same certificate rules as every other host
		}
	}

	bind := ""
	if in.IPv4Only {
		// tcp4: Go binds 0.0.0.0 dual-stack, so the network has to say IPv4.
		bind = "tcp4/0.0.0.0"
	}
	httpSrv, httpRows := server(bind+":80", plain, in.TrustedProxies, httpTail, in)
	in.emit("http", httpRows)
	servers := route{"http": httpSrv}
	// per_host: requests, status codes and latency per host on the admin
	// API's /metrics, which the panel's sampler turns into tile traffic.
	// grace_period: without it a reload waits forever for open SSE/websocket
	// connections, stalling every config push.
	apps := route{"http": route{"servers": servers, "metrics": route{"per_host": true}, "grace_period": "5s"}}
	if tlsOn {
		httpsSrv, httpsRows := server(bind+":443", secure, in.TrustedProxies, custom, in)
		in.emit("https", httpsRows)
		servers["https"] = httpsSrv
		auto := route{"disable_redirects": true}
		for _, p := range secure {
			if p.host != "" { // the absolute form of a host matcher is no certificate either
				noCert = append(noCert, p.host+".")
			}
		}
		if skip := skipCerts(noCert, httpsHosts); len(skip) > 0 {
			auto["skip_certificates"] = skip
		}
		servers["https"].(route)["automatic_https"] = auto
		if in.Private != nil {
			srv, errs := privateServer(in, private, expand)
			servers["private"] = srv
			bad = append(bad, errs...)
		}
		if wrapper != nil {
			// The layer4 wrapper reads the SNI before TLS terminates; the
			// tls wrapper must be listed explicitly once there is a list.
			servers["https"].(route)["listener_wrappers"] = []route{wrapper, {"wrapper": "tls"}}
		}
		hosts := slices.Sorted(maps.Keys(httpsHosts))
		// The panel (and its registry front) never rides a wildcard: a
		// failing DNS-01 must not take its certificate down. Beside a
		// wildcard it is automated on its own certificate.
		panel := func(h string) bool { return panelHost(in, h) }
		// Only the controller lists wildcards. A worker has none, so its
		// exact managed hosts go DNS-01 first in policies, with HTTP-01 as
		// the fallback; closed and private names never do.
		var wild []Wildcard
		if in.NodeID == in.ControllerID {
			wild = WildcardSubjects(in.Managed, slices.DeleteFunc(slices.Clone(hosts), panel))
		}
		tlsApp := route{"automation": route{"policies": policies(in, hosts, wild)}}
		if len(wild) > 0 {
			// Managed, so hosts a wildcard covers get no certificate of their own.
			subj := make([]string, len(wild))
			for i, w := range wild {
				subj[i] = w.Subject
			}
			for _, h := range hosts {
				if panel(h) && ManagedOf(h, in.Managed) != "" {
					subj = append(subj, h)
				}
			}
			tlsApp["certificates"] = route{"automate": subj}
		}
		apps["tls"] = tlsApp
	} else {
		servers["http"].(route)["automatic_https"] = route{"disable": true}
	}
	cfg := route{"admin": route{"listen": in.AdminListen}, "apps": apps}
	cfg["logging"] = accessLogging(in)
	out, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	return out, errors.Join(bad...)
}

// BuildNode is Build for one ingress node: only the tiles and routes that
// node serves, and the panel route only on the default ingress node.
func BuildNode(node string, in Install, tiles []TileRoute, routes []NodeRoute, expand Expand) (json.RawMessage, error) {
	at := func(n string) bool { return n == node || n == "" && in.DefaultIngress == node }
	if in.DefaultIngress != node {
		in.PanelHost = ""
		in.Private = nil
	}
	in.NodeID = node
	var ts []TileRoute
	for _, t := range tiles {
		if at(t.IngressNode) {
			if t.IngressNode == "" {
				t.IngressNode = in.DefaultIngress
			}
			ts = append(ts, t)
		}
	}
	var rs []Route
	for _, r := range routes {
		if at(r.IngressNode) {
			rs = append(rs, r.Route)
		}
	}
	// The private listener serves the private rows of every tile, wherever
	// its public rows are served; the other rows of such a tile stay where
	// they were.
	var priv []TileRoute
	if in.Private != nil {
		priv = privateTiles(in, tiles)
	}
	return build(in, ts, priv, rs, expand)
}

// privateTiles are the tiles with a row on a private host, cut down to those
// rows and dialing the private VIP.
func privateTiles(in Install, tiles []TileRoute) []TileRoute {
	private := hostSet(in.PrivateHosts)
	var out []TileRoute
	for _, t := range tiles {
		var ds []store.Domain
		for _, d := range t.Domains {
			if private[hostKey(d.Host)] {
				ds = append(ds, d)
			}
		}
		if len(ds) == 0 {
			continue
		}
		t.Domains, t.VIP = ds, t.PrivateVIP
		out = append(out, t)
	}
	return out
}

// BuildAll is one config per ingress node: every node a tile or route names,
// every node tagged ingress, plus the default ingress node. Errors are
// joined; configs that built are still returned.
func BuildAll(in Install, tiles []TileRoute, routes []NodeRoute, expand Expand) (map[string]json.RawMessage, error) {
	nodes := map[string]bool{in.DefaultIngress: true}
	for _, n := range in.IngressNodes {
		nodes[n] = true
	}
	for _, t := range tiles {
		if t.IngressNode != "" {
			nodes[t.IngressNode] = true
		}
	}
	for _, r := range routes {
		if r.IngressNode != "" {
			nodes[r.IngressNode] = true
		}
	}
	out := map[string]json.RawMessage{}
	var errs []error
	for n := range nodes {
		cfg, err := BuildNode(n, in, tiles, routes, expand)
		if cfg != nil {
			out[n] = cfg
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("ingress node %q: %w", n, err))
		}
	}
	return out, errors.Join(errs...)
}

// server orders routes the way Caddy needs them (it takes the first match):
// the panel first, exact hosts before wildcards, longer paths first.
func server(listen string, rs []placed, trusted []string, tail []json.RawMessage, in Install) (route, []RouteRow) {
	sortPlaced(rs)
	routes := serverHead(in)
	ids := make([]RouteRow, len(routes), len(routes)+len(rs)+len(tail)+4)
	if len(in.ConnectorNets) > 0 {
		nets := make([]string, len(in.ConnectorNets))
		for i, p := range in.ConnectorNets {
			nets[i] = p.Masked().String()
		}
		routes, ids = append(routes, route{"match": []route{{"remote_ip": route{"ranges": nets}}}, "terminal": true,
			"handle": []route{{"handler": "static_response", "abort": true}}}), append(ids, RouteRow{})
	}
	if hs := hostList(in.ClosedHosts); len(hs) > 0 {
		// First of all, so no wildcard row, custom route or probe answers for
		// a closed host; a loaded wildcard certificate would otherwise give
		// Caddy's empty 200. It answers what a host stackr does not know
		// answers (notFound, no redirect), so nobody outside can tell a
		// private name from a free one; only the access log says why.
		// Caddy compares the Host header as sent, so the absolute form (a
		// trailing dot) is listed too.
		for _, h := range slices.Clone(hs) {
			hs = append(hs, h+".")
		}
		routes, ids = append(routes, route{"match": []route{{"host": hs}}, "terminal": true,
			"handle": []route{{"handler": "log_append", "key": "blocked_by", "value": "private"}, notFound()}}), append(ids, RouteRow{})
	}
	for _, r := range rs {
		routes, ids = append(routes, r.r), append(ids, r.row)
	}
	for _, r := range tail {
		routes, ids = append(routes, r), append(ids, RouteRow{}) // after ours: the first match wins
	}
	// A host nothing routes is a 404, not Caddy's empty 200. ACME HTTP
	// challenges are answered before the routes run.
	routes, ids = append(routes, route{"handle": []route{notFound()}}), append(ids, RouteRow{})
	s := route{"listen": []string{listen}, "routes": routes}
	if in.AccessLog {
		s["logs"] = route{} // switches the server's access log on
	}
	if ranges := dedup(ExpandProxies(trusted, false)); len(ranges) > 0 {
		s["trusted_proxies"] = route{"source": "static", "ranges": ranges}
		// Take the visitor from the right end of the forwarded chain: without
		// this a proxy that appends to X-Forwarded-For passes on a value the
		// caller made up, and "visitors" would judge the fake.
		s["trusted_proxies_strict"] = 1
	}
	return s, ids
}

// notFound is the answer of a host stackr does not know, and of a closed one.
func notFound() route { return route{"handler": "static_response", "status_code": 404} }

// panelRoute reverse proxies the given hosts to the panel.
const PanelIngressHeader = "X-Stackr-Panel-Ingress"

func panelRoute(in Install, hosts []string, private bool) route {
	headers := route{"X-Forwarded-For": []string{"{http.vars.client_ip}"}}
	if private && in.PanelIngressToken != "" {
		headers[PanelIngressHeader] = []string{in.PanelIngressToken}
	}
	return route{
		// registry.<panel host> is the registry front, served by the panel.
		"match":    []route{{"host": hosts}},
		"terminal": true,
		// X-Forwarded-For is set to the client Caddy resolved (its trusted
		// proxies applied), not appended: the panel trusts only Caddy, so a
		// front proxy's address would otherwise stand in for every user.
		"handle": []route{{"handler": "reverse_proxy", "upstreams": []route{{"dial": in.PanelUpstream}},
			"headers": route{"request": route{"set": headers}}}},
	}
}

// serverHead is what leads every server's routes.
func serverHead(in Install) []any {
	if in.AccessLog && !in.AccessHeaders {
		// The filter below drops every request header; User-Agent comes back
		// as its own field.
		return []any{route{"handle": []route{{"handler": "log_append", "key": "user_agent",
			"value": "{http.request.header.User-Agent}", "early": true}}}}
	}
	return nil
}

// hostKey is a host as the closed and private lists compare it.
func hostKey(h string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
}

func hostSet(hs []string) map[string]bool {
	out := make(map[string]bool, len(hs))
	for _, h := range hs {
		if k := hostKey(h); k != "" {
			out[k] = true
		}
	}
	return out
}

// readableHosts is hs without the names Caddy cannot read.
func readableHosts(hs []string) []string {
	return slices.DeleteFunc(slices.Clone(hs), func(h string) bool { return checkIDNA(strings.TrimPrefix(h, "*.")) != nil })
}

// hostList is hs sorted, without doubles and without wildcards: a closed
// host is an exact name, so a stray glob never closes a zone.
func hostList(hs []string) []string {
	var out []string
	for k := range hostSet(hs) {
		if !strings.Contains(k, "*") {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// dropClosedPassthrough leaves out the pass-through routes whose SNI covers a
// closed host: layer4 answers before HTTP, so the closed-host answer would never be seen.
func dropClosedPassthrough(rs []Route, closed map[string]bool) ([]Route, error) {
	var bad []error
	out := rs[:0:0]
	for _, r := range rs {
		if r.Mode == "passthrough" {
			base, wild := strings.CutPrefix(hostKey(r.Host), "*.")
			var hit string
			for _, h := range slices.Sorted(maps.Keys(closed)) {
				if h == base && !wild || wild && strings.HasSuffix(h, "."+base) && !strings.Contains(strings.TrimSuffix(h, "."+base), ".") {
					hit = h
					break
				}
			}
			if hit != "" {
				bad = append(bad, fmt.Errorf("pass-through route %s covers %s, which is private or blocked: route left out", r.Host, hit))
				continue
			}
		}
		out = append(out, r)
	}
	return out, errors.Join(bad...)
}

// privateServer is the private listener. The connector's PROXY header is the
// only one believed (allow); a connection from anywhere else is refused
// before TLS, and the SNI has to match the Host. Exact hosts only, a final
// route that cuts the connection, and no trusted proxies: the visitor is the
// address in the PROXY header. Rows with raw Caddy config are held (503) and
// named in the error.
func privateServer(in Install, tiles []TileRoute, expand Expand) (route, []error) {
	var rs []placed
	var bad []error
	private := hostSet(in.PrivateHosts)
	served := map[string]bool{} // private hosts with at least one rendered route
	var noCert []string
	panelHost := in.PanelHost != "" && in.PanelHost != "localhost" && net.ParseIP(in.PanelHost) == nil && in.PanelUpstream != ""
	if panelHost && in.PanelPreflightPath != "" {
		probe := route{
			"match":    []route{{"host": []string{in.PanelHost}, "method": []string{"HEAD"}, "path": []string{in.PanelPreflightPath}}},
			"terminal": true,
			"handle":   []route{{"handler": "static_response", "status_code": 204}},
		}
		rs = append(rs, placed{"", "", probe, RouteRow{}})
	}
	if panelHost && in.PanelPrivate {
		rs = append(rs, placed{"", "", panelRoute(in, []string{in.PanelHost}, true), RouteRow{}})
	}
	plans := planRows(in, tiles, expand, true, nil, private)
	for i, t := range tiles {
		var p []placed
		var held []error
		var hs []string
		for _, rp := range plans[i] {
			d, lp := rp.d, strings.ToLower(rp.d.Path)
			if rp.err != nil {
				held = append(held, &leftOut{rp.addr, rp.err})
				if rp.noRoute {
					continue
				}
				if rp.cand {
					lp = "" // a glob held on its own text sorts last: it never shadows a login
				}
				hs = append(hs, hostKey(d.Host)) // the host is served either way: a 503, not a cut connection
				p = append(p, placed{d.Host, lp, heldRoute(d.Host, d.Path), rp.ref})
				if !rp.cand {
					p = heldSemis(p, d, rp.ref)
				}
				if h, ok := heldPattern(rp); ok {
					p = append(p, h)
				}
				noCert = append(noCert, d.Host+".") // the absolute form of the held route is no certificate
				continue
			}
			hs = append(hs, hostKey(d.Host))
			var all []any
			for _, g := range rp.guards {
				p = append(p, placed{d.Host, lp, g, rp.ref})
				all = append(all, g)
			}
			p = append(p, placed{d.Host, lp, rp.serve, rp.ref})
			all = append(all, rp.serve)
			for _, x := range otherMethods(d, t) {
				p = append(p, placed{d.Host, lp, x, rp.ref})
				all = append(all, x)
			}
			p = withSemis(p, d, len(rp.gates) > 0, rp.ref, all)
		}
		err := errors.Join(held...)
		if in.OnTile != nil {
			if err != nil {
				in.OnTile(t.TileID, err) // judged like a public row: held with a problem, never open
			}
		} else if err != nil {
			bad = append(bad, fmt.Errorf("tile %s: private rows: %w", t.TileID, err))
		}
		rs = append(rs, p...)
		for _, h := range hs {
			served[h] = true
		}
	}
	sortPlaced(rs)
	routes := serverHead(in)
	ids := make([]RouteRow, len(routes), len(routes)+len(rs)+3)
	// The visitor (the PROXY address) has to be a tailnet address. ponytail:
	// the connector writes that header, so a forged one carrying a tailnet IP
	// passes; the listener source rules are what keep others off the socket.
	routes, ids = append(routes, route{"match": []route{{"not": []route{{"remote_ip": route{"ranges": []string{"100.64.0.0/10", "fd7a:115c:a1e0::/48"}}}}}},
		"terminal": true, "handle": []route{{"handler": "static_response", "abort": true}}}), append(ids, RouteRow{})
	for _, r := range rs {
		routes, ids = append(routes, r.r), append(ids, r.row)
	}
	// A host this listener serves answers 404 when no route of it matched (a
	// path-only host has none at /, which the probe asks); only a name it does
	// not serve is cut.
	names := hostList(slices.Collect(maps.Keys(served)))
	if len(names) > 0 {
		routes, ids = append(routes, route{"match": []route{{"host": names}}, "terminal": true,
			"handle": []route{{"handler": "static_response", "status_code": 404}}}), append(ids, RouteRow{})
	}
	routes, ids = append(routes, route{"terminal": true, "handle": []route{{"handler": "static_response", "abort": true}}}), append(ids, RouteRow{})
	in.emit("private", ids)
	// Only the names this listener serves get a handshake: a certificate for
	// any other name the proxy holds is never offered here.
	if panelHost && (in.PanelPrivate || in.PanelPreflightPath != "") {
		names = append(names, hostKey(in.PanelHost))
	}
	if len(names) == 0 {
		names = []string{"none.invalid"}
	}
	s := route{
		"listen":                  []string{"tcp/" + in.Private.Listen.String()},
		"tls_connection_policies": []route{{"match": route{"sni": names}}},
		"listener_wrappers": []route{
			// a PROXY header is required on every connection: an allow list or reject would let a
			// source with no header through as itself (go-proxyproto); sources are limited by the firewall and the bind
			{"wrapper": "proxy_protocol", "fallback_policy": "require"},
			{"wrapper": "tls"},
		},
		"strict_sni_host": true,
		"protocols":       []string{"h1", "h2"},
		"automatic_https": route{"disable_redirects": true},
		"routes":          routes,
	}
	for _, p := range rs {
		if p.host != "" {
			noCert = append(noCert, p.host+".")
		}
	}
	if skip := skipCerts(noCert, nil); len(skip) > 0 {
		s["automatic_https"].(route)["skip_certificates"] = skip
	}
	if in.AccessLog {
		s["logs"] = route{}
	}
	return s, bad
}

// accessLogging is the logging config: the default (error) log always runs
// through a filter that masks tokens in the path and strips what the
// Install does not keep, and the access log to stdout as JSON joins it when
// asked for. Cookie, Authorization and the like are headers, so they go with
// them.
func accessLogging(in Install) route {
	// The reset and invite tokens are the path's last segment, so they are
	// always masked, whatever the query setting.
	ops := []route{{"regexp": `(/(?:login/reset|invites?)/)[^/?#&]+`, "value": "${1}REDACTED"}}
	if !in.AccessQuery {
		ops = append(ops, route{"regexp": `\?.*$`, "value": ""})
	}
	fields := route{"request>uri": route{"filter": "multi_regexp", "operations": ops}}
	if in.AccessHeaders {
		// htmx sends the page it was on, and Referer the page before; on the
		// reset and invite pages that is the token.
		for _, h := range []string{"Hx-Current-Url", "Referer"} {
			fields["request>headers>"+h] = route{"filter": "multi_regexp", "operations": ops}
		}
	} else {
		fields["request>headers"] = route{"filter": "delete"}
		fields["resp_headers"] = route{"filter": "delete"}
	}
	if !in.AccessIP {
		for _, k := range []string{"remote_ip", "remote_port", "client_ip"} {
			fields["request>"+k] = route{"filter": "delete"}
		}
	}
	// The error log carries the same request, so it gets the same filter.
	enc := route{"format": "filter", "wrap": route{"format": "json"}, "fields": fields}
	logs := route{"default": route{"exclude": []string{"http.log.access"}, "encoder": enc}}
	if in.AccessLog {
		logs["access"] = route{
			"writer":  route{"output": "stdout"},
			"encoder": enc,
			"include": []string{"http.log.access"},
		}
	}
	return route{"logs": logs}
}

// customRoutes is proxy_custom as routes. "" is none; anything but a JSON
// array of objects is an error naming the setting.
func customRoutes(raw string) ([]json.RawMessage, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var rs []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &rs); err != nil {
		return nil, fmt.Errorf("proxy_custom: need a JSON array of Caddy routes: %w", err)
	}
	for i, r := range rs {
		var o map[string]any
		if json.Unmarshal(r, &o) != nil || o == nil {
			return nil, fmt.Errorf("proxy_custom: item %d is not a route object", i+1)
		}
	}
	return rs, nil
}

// customHosts are the host matchers of the custom routes, so their
// certificates follow the instance's account and DNS rules.
func customHosts(rs []json.RawMessage) (hosts []string) {
	for _, r := range rs {
		var m struct {
			Match []struct {
				Host []string `json:"host"`
			} `json:"match"`
		}
		_ = json.Unmarshal(r, &m)
		for _, x := range m.Match {
			hosts = append(hosts, x.Host...)
		}
	}
	return hosts
}

func dedup(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, c := range in {
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

// pathMatch is a row's path as Caddy's path matcher takes it: the path and
// everything under it, in lower case (Caddy compares without case).
func pathMatch(path string) []string {
	p := strings.ToLower(path)
	return []string{p, p + "/*"}
}

// hostMatch is a host as Caddy's host matcher takes it: the name and its
// absolute form (a trailing dot), which Caddy compares as it is sent. Without
// the second a request for app.example.com. falls past every login of the
// row into a route with no host of its own.
func hostMatch(h string) []string { return []string{h, h + "."} }

func match(host, path string, methods []string) []route {
	m := route{"host": hostMatch(host)}
	if path != "" {
		m["path"] = pathMatch(path)
	}
	if len(methods) > 0 {
		m["method"] = methods
	}
	return []route{m}
}

// syntaxPath is a regular expression for a request whose decoded path holds
// ; or \ and has the segments of path in order. Tomcat, Jetty and Spring drop
// ;... from a segment and some stacks read \ as /, so such an app sees the
// row's address in a path Caddy's path matcher does not take for it. Case is
// ignored, a segment may have a ;... tail or leading ;, segments are
// separated by runs of / and \, anything may come before and after.
func syntaxPath(path string) string {
	var segs []string
	for _, s := range strings.Split(strings.Trim(path, "/"), "/") {
		segs = append(segs, ";*"+regexp.QuoteMeta(s)+`(?:;[^/\\]*)?`)
	}
	return `(?is)^(?:.*[/\\])?` + strings.Join(segs, `[/\\]+`) + `(?:[/\\].*)?$`
}

const noSyntax = `(?s)^[^;\\]*$`

// NoSyntax is the pattern every ; and \ copy of a row carries in its "not".
const NoSyntax = noSyntax

// semi is the route r of a row with a path matched by syntaxPath instead of
// the path matcher: the same handlers, so the same gates.
func semi(path string, r any) (any, bool) {
	rt, ok := r.(route)
	if !ok {
		return nil, false
	}
	ms, ok := rt["match"].([]route)
	if !ok || len(ms) != 1 {
		return nil, false
	}
	m := route{}
	for k, v := range ms[0] {
		m[k] = v
	}
	if _, ok := m["path"]; !ok {
		return nil, false
	}
	delete(m, "path")
	m["path_regexp"] = route{"pattern": syntaxPath(path)}
	// one "not" holds every set that must fail: the guard's own ranges stay in it
	nots, _ := m["not"].([]route)
	m["not"] = append(slices.Clone(nots), route{"path_regexp": route{"pattern": noSyntax}})
	out := route{}
	for k, v := range rt {
		out[k] = v
	}
	out["match"] = []route{m}
	return out, true
}

// withSemis adds to the routes of a row with a gate and a path of its own the
// copies that catch a path written in that syntax. They sort before every
// other row of the host (a longer open row included), and only ask for the
// login: a path without ; or \ never reaches them.
func withSemis(dst []placed, d store.Domain, gated bool, ref RouteRow, rs []any) []placed {
	if !gated || d.Path == "" || d.RawCaddy != "" {
		return dst
	}
	for _, r := range rs {
		if s, ok := semi(d.Path, r); ok {
			dst = append(dst, placed{d.Host, semiMark + strings.ToLower(d.Path), s, ref})
		}
	}
	return dst
}

// semiMark starts the sort key of a syntax route: it goes before the rows of
// its host.
const semiMark = "\x00"

// heldPattern is the second hold of a junk row whose stored path has a ? or #:
// the path is cut there for the first (what a URL calls the query), but the
// glob Caddy made of the stored text (/a?b is /aXb and /a%3fb) is held too,
// with what is below it.
func heldPattern(rp *rowPlan) (placed, bool) {
	raw := strings.TrimSpace(rp.orig.Path)
	if !rp.junk || rp.cand || !strings.ContainsAny(raw, "?#") {
		return placed{}, false
	}
	return placed{rp.d.Host, strings.ToLower(raw), heldRoute(rp.d.Host, raw), rp.ref}, true
}

// heldRoute answers a row that cannot be built. It has no method matcher (a
// method the row does not list must not fall to a shorter path), and says
// nothing of why.
// heldSemis adds to a held row the copy of its 503 for the ; and \ spellings
// of its path (see withSemis): a hold that only knew the plain path let
// /admin;x=1 fall to the open row below it, with no login.
func heldSemis(dst []placed, d store.Domain, ref RouteRow) []placed {
	if d.Path == "" {
		return dst
	}
	if s, ok := semi(d.Path, heldRoute(d.Host, d.Path)); ok {
		dst = append(dst, placed{d.Host, semiMark + strings.ToLower(d.Path), s, ref})
	}
	return dst
}

// HeldSemiRoute is HeldRoute for the ; and \ spellings of path.
func HeldSemiRoute(host, path string) (any, bool) {
	if path == "" {
		return nil, false
	}
	return semi(path, heldRoute(host, path))
}

func heldRoute(host, path string) route {
	return route{"match": match(host, path, nil), "terminal": true, "handle": []route{{
		"handler": "static_response", "status_code": 503, "body": "This address is not available right now.",
	}}}
}

// otherMethods is the 405 for a row that lists methods and has a login: a
// method it does not list must not fall to a shorter path with no login.
// Guards ignore methods already, so a row with only a guard needs none.
func otherMethods(d store.Domain, t TileRoute) []route {
	if d.RawCaddy != "" || d.RedirectTo != "" {
		return nil
	}
	e, err := ExtrasOf(d)
	if err != nil || len(e.Methods) == 0 || e.BasicAuth == nil && t.Protect == nil && e.ForwardAuth == nil {
		return nil
	}
	return []route{{"match": match(d.Host, d.Path, nil), "terminal": true,
		"handle": []route{{"handler": "static_response", "status_code": 405}}}}
}

// skipCerts is the automatic_https skip_certificates of a server: Caddy
// lower cases host matchers and compares these as written. A name with a
// trailing dot is the absolute form of a route, never a certificate; a host
// that another row (or anything else) serves over HTTPS keeps its own.
func skipCerts(names []string, httpsHosts map[string]bool) []string {
	keep := hostSet(slices.Collect(maps.Keys(httpsHosts)))
	var out []string
	for _, n := range names {
		n = strings.ToLower(strings.TrimSpace(n))
		if !strings.HasSuffix(n, ".") && keep[hostKey(n)] {
			continue
		}
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

// forceRoute bounces plain HTTP for this host and path onto HTTPS.
func forceRoute(host, path string) route {
	return route{
		"match":    match(host, path, nil),
		"terminal": true,
		"handle": []route{{
			"handler":     "static_response",
			"status_code": 308,
			"headers":     route{"Location": []string{"https://{http.request.host}{http.request.uri}"}},
		}},
	}
}

func domainRoute(d store.Domain, t TileRoute, expand Expand, tlsOn bool) (any, error) {
	if t.Expand != nil {
		expand = t.Expand
	}
	if d.RawCaddy != "" {
		if !json.Valid([]byte(d.RawCaddy)) || checkRaw(d.RawCaddy) != nil {
			return nil, errBadProxy // one bad row must not break the marshal of every site
		}
		return json.RawMessage(d.RawCaddy), nil
	}
	if d.RedirectTo != "" {
		// No auth, no headers: the redirect fires first anyway. A generated
		// one (a rename's old host, Auto) is a 308; a declared one a 301.
		// A generated row carries the target's HTTPS flag (the rename copies
		// it), so its Location's scheme follows it; a declared target is
		// whatever the admin named, https.
		code, scheme := 301, "https://"
		if d.Auto {
			code = 308
			if !tlsOn || !d.HTTPS {
				scheme = "http://"
			}
		}
		return route{
			"match":    match(d.Host, d.Path, nil),
			"terminal": true,
			"handle": []route{{
				"handler":     "static_response",
				"status_code": code,
				"headers":     route{"Location": []string{scheme + d.RedirectTo + "{http.request.uri}"}},
			}},
		}, nil
	}
	e, err := ExtrasOf(d)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errBadProxy, err)
	}
	if err := checkProxyStrings(e); err != nil {
		return nil, err
	}
	if err := checkCaddyLimits(e); err != nil {
		return nil, err
	}
	if d.ContainerPort < 0 || d.ContainerPort > 65535 {
		return nil, errs.Invalidf("port", "the container port is not a port")
	}
	if err := checkHealth(t); err != nil {
		return nil, err
	}
	var hs []route
	auth, err := authHandlers(e, t, expand)
	if err != nil {
		return nil, err
	}
	hs = append(hs, auth...)
	if e.MaxBodyMB > 0 {
		hs = append(hs, route{"handler": "request_body", "max_size": e.MaxBodyMB << 20})
	}
	set := route{}
	if e.SecHeaders {
		set["Strict-Transport-Security"] = []string{"max-age=31536000; includeSubDomains"}
		set["X-Content-Type-Options"] = []string{"nosniff"}
		set["X-Frame-Options"] = []string{"DENY"}
	}
	for k, v := range e.Headers {
		set[k] = []string{v}
	}
	if len(set) > 0 {
		hs = append(hs, route{"handler": "headers", "response": route{"set": set}})
	}
	if e.StripPrefix && d.Path != "" {
		hs = append(hs, route{"handler": "rewrite", "strip_path_prefix": d.Path})
	}
	hs = append(hs, upstream(d, t, e))
	return route{"match": match(d.Host, d.Path, e.Methods), "terminal": true, "handle": hs}, nil
}

// checkHealth refuses a health check Caddy would not load: a path that is
// not a URL path, a time beyond a day.
func checkHealth(t TileRoute) error {
	if t.HealthPath == "" {
		return nil
	}
	if _, err := url.Parse(t.HealthPath); err != nil {
		return errs.Invalidf("health", "the health check path is not a valid path")
	}
	for _, n := range []int{t.HealthIntervalS, t.HealthTimeoutS} {
		if n > caddySeconds {
			return errs.Invalidf("health", "the health check times are too long for the proxy")
		}
	}
	return nil
}

// secs renders n seconds as a Caddy duration, def when n is unset.
func secs(n, def int) string {
	if n <= 0 {
		n = def
	}
	return strconv.Itoa(n) + "s"
}

func upstream(d store.Domain, t TileRoute, e Extras) route {
	if len(t.Upstreams) == 0 {
		return route{"handler": "static_response", "status_code": 503, "body": "no running replica"}
	}
	names := append([]string(nil), t.Upstreams...)
	sort.Strings(names)
	if t.VIP != "" {
		// A tile on a worker: its replicas join no ingress network, so even
		// that worker's own Caddy (host network) reaches it by VIP only.
		names = []string{t.VIP}
	}
	ups := make([]route, len(names))
	for i, n := range names {
		ups[i] = route{"dial": n + ":" + strconv.Itoa(d.ContainerPort)}
	}
	rp := route{"handler": "reverse_proxy", "upstreams": ups}
	if t.HealthPath != "" {
		act := route{"uri": t.HealthPath, "interval": secs(t.HealthIntervalS, 5), "timeout": secs(t.HealthTimeoutS, 3)}
		if t.HealthStatus != 0 {
			act["expect_status"] = t.HealthStatus // under 100 is a class: 2 = 2xx
		}
		if t.HealthRetries != 0 {
			act["fails"] = t.HealthRetries
		}
		rp["health_checks"] = route{"active": act}
	}
	if e.Websockets {
		rp["flush_interval"] = -1 // ponytail: Caddy proxies upgrades anyway; this only stops buffering
	}
	if tm := e.Timeouts; tm != nil {
		tr := route{"protocol": "http"}
		for k, s := range map[string]int{"dial_timeout": tm.Dial, "read_timeout": tm.Read, "write_timeout": tm.Write} {
			if s > 0 {
				tr[k] = strconv.Itoa(s) + "s"
			}
		}
		rp["transport"] = tr
	}
	return rp
}

// Wildcard is a wildcard certificate subject and the managed domain whose
// DNS answers its DNS-01 challenge.
type Wildcard struct{ Subject, Domain string }

// WildcardSubjects is the wildcards the hosts in managed domains need, one
// per level in use: a * covers one label, so each host is covered by
// *.<its parent> when that parent is the managed domain or under it. Auto
// names (tile.stack.org.<root>) share *.stack.org.<root>; typed one-level
// names share *.<domain>. An apex, a host in no managed domain and a
// wildcard host get none (the apex keeps its own certificate). hosts are
// filtered to the controller; workers get none and rely on policies.
func WildcardSubjects(managed, hosts []string) []Wildcard {
	var out []Wildcard
	for _, h := range hosts {
		h = strings.ToLower(strings.TrimSuffix(h, "."))
		if strings.HasPrefix(h, "*.") {
			continue
		}
		_, parent, ok := strings.Cut(h, ".")
		if !ok {
			continue
		}
		if m := ManagedOf(parent, managed); m != "" {
			if w := (Wildcard{Subject: "*." + parent, Domain: m}); !slices.Contains(out, w) {
				out = append(out, w)
			}
		}
	}
	slices.SortFunc(out, func(a, b Wildcard) int { return strings.Compare(a.Subject, b.Subject) })
	return out
}

// ManagedOf is the managed domain host is at or under ("" = none). A
// wildcard host counts as its base.
func ManagedOf(host string, managed []string) string {
	host = strings.TrimPrefix(strings.ToLower(host), "*.")
	best := ""
	for _, m := range managed {
		if (host == m || strings.HasSuffix(host, "."+m)) && len(m) > len(best) {
			best = m
		}
	}
	return best
}

// panelHost is the panel host and its registry front, which never ride a
// wildcard or a DNS-01 policy.
func panelHost(in Install, h string) bool {
	return in.PanelHost != "" && (h == in.PanelHost || h == "registry."+in.PanelHost)
}

// policies, in order: exact managed hosts on DNS-01 first and plain ACME as
// fallback, then wildcards under a managed domain (wild, plus wildcard hosts
// in use) on DNS-01 through stackrd, then hosts under a domain resource with
// its own email on that account, everything else (raw routes included) on
// the catch-all instance account. An exact host stays off the first group
// when a wildcard covers it, it is the panel, it is closed or private (a
// public certificate would show the name in transparency logs), or it is no
// managed host. A wildcard under no managed domain cannot be issued; it
// stays on the catch-all.
func policies(in Install, hosts []string, wild []Wildcard) []route {
	const (
		exactDNS = iota
		wildDNS
		plain
	)
	type key struct {
		email string
		kind  int
	}
	covered := map[string]bool{}
	for _, w := range wild {
		covered[hostKey(w.Subject)] = true
	}
	for _, h := range hosts {
		covered[hostKey(h)] = true
	}
	private := hostSet(slices.Concat(in.ClosedHosts, in.PrivateHosts))
	exact := func(h string) bool {
		k := hostKey(h)
		_, parent, ok := strings.Cut(k, ".")
		return ok && !strings.HasPrefix(k, "*.") && ManagedOf(k, in.Managed) != "" &&
			!panelHost(in, k) && !covered["*."+parent] && !private[k]
	}
	groups := map[key][]string{}
	add := func(h string, kind int) {
		k := key{account(in.Accounts, h), kind}
		if k.email == "" {
			k.email = in.ACMEEmail
		}
		if k.kind == plain && k.email == in.ACMEEmail || slices.Contains(groups[k], h) {
			return // the catch-all takes it, or it is there already
		}
		groups[k] = append(groups[k], h)
	}
	for _, w := range wild {
		add(w.Subject, wildDNS)
	}
	for _, h := range hosts {
		switch {
		case exact(h):
			add(h, exactDNS)
		case strings.HasPrefix(h, "*.") && ManagedOf(h, in.Managed) != "":
			add(h, wildDNS)
		default:
			add(h, plain)
		}
	}
	keys := slices.SortedFunc(maps.Keys(groups), func(a, b key) int {
		if a.kind != b.kind {
			return a.kind - b.kind
		}
		return strings.Compare(a.email, b.email)
	})
	var out []route
	for _, k := range keys {
		var iss []route
		if k.kind == plain {
			iss = []route{issuer(in, k.email)}
		} else {
			// No key in the config: the module asks stackrd, which holds
			// the DNS connectors.
			dns := issuer(in, k.email)
			dns["challenges"] = route{"dns": route{"provider": route{"name": "stackr"}}}
			iss = []route{dns}
			if k.kind == exactDNS { // plain ACME when DNS-01 fails
				iss = append(iss, issuer(in, k.email))
			}
		}
		sort.Strings(groups[k])
		out = append(out, route{"subjects": groups[k], "issuers": iss})
	}
	return append(out, route{"issuers": []route{issuer(in, in.ACMEEmail)}})
}

func issuer(in Install, email string) route {
	r := route{"module": "acme"}
	if email != "" {
		r["email"] = email
	}
	if in.ACMECA != "" {
		r["ca"] = in.ACMECA
		if in.ACMECARoot != "" {
			r["trusted_roots_pem_files"] = []string{in.ACMECARoot}
		}
	}
	return r
}

func account(accs []Account, host string) string {
	host = strings.TrimPrefix(host, "*.")
	best, email := -1, ""
	for _, a := range accs {
		base := strings.TrimPrefix(strings.ToLower(a.Host), "*.")
		if a.Email != "" && len(base) > best && (host == base || strings.HasSuffix(host, "."+base)) {
			best, email = len(base), a.Email
		}
	}
	return email
}

// Basic auth fails closed: an empty user or password, a ref that will not
// resolve, or a password bcrypt refuses (over 72 bytes) all become the lock,
// a real hash of random bytes nobody has. Never an open URL, never a
// sentinel Caddy might compare as plain text.
func credentials(a BasicAuth, expand Expand) (user, hash string) {
	user, pw, why := GateLogin(a, expand)
	if why != "" {
		slog.Warn("basic auth route locked", "user", a.User, "why", why)
		return "locked", lockHash()
	}
	return user, hashOf(pw)
}

// GateLogin resolves a gate's user and password through expand; reason is
// why the gate is locked, "" when both resolve. A nil expand takes them as
// written.
func GateLogin(a BasicAuth, expand Expand) (user, pw, reason string) {
	user, pw = a.User, a.Password
	for _, p := range []*string{&user, &pw} {
		if expand == nil || *p == "" {
			continue
		}
		v, err := expand(*p)
		if err != nil {
			*p, reason = "", err.Error()
			continue
		}
		*p = v
	}
	switch {
	case reason != "":
	case user == "":
		reason = "the gate user is empty"
	case pw == "":
		reason = "the gate password is empty"
	case len(pw) > 72:
		reason = "the gate password is over 72 bytes"
	}
	return user, pw, reason
}

// Cost 5: Caddy checks the hash on every request, assets included.
const cost = 5

// Both caches keep the config byte-stable: bcrypt salts differ per call, and
// a changed hash would make every unrelated save a reload.
var (
	lockHash = sync.OnceValue(func() string {
		b := make([]byte, 24)
		_, _ = rand.Read(b)
		h, _ := bcrypt.GenerateFromPassword(b, cost)
		return string(h)
	})
	hashes sync.Map // sha256(password) -> bcrypt hash
)

func hashOf(pw string) string {
	key := sha256.Sum256([]byte(pw))
	if h, ok := hashes.Load(key); ok {
		return h.(string)
	}
	h, err := bcrypt.GenerateFromPassword([]byte(pw), cost)
	if err != nil {
		return lockHash()
	}
	v, _ := hashes.LoadOrStore(key, string(h))
	return v.(string)
}

// CloudflareKeyword in the trusted_proxies setting stands for CloudflareV4
// and CloudflareV6.
const CloudflareKeyword = "cloudflare"

// Cloudflare's published edge ranges (cloudflare.com/ips), baked in.
// ponytail: static; refresh by hand when Cloudflare announces a change.
var (
	CloudflareV4 = []string{
		"173.245.48.0/20", "103.21.244.0/22", "103.22.200.0/22", "103.31.4.0/22",
		"141.101.64.0/18", "108.162.192.0/18", "190.93.240.0/20", "188.114.96.0/20",
		"197.234.240.0/22", "198.41.128.0/17", "162.158.0.0/15", "104.16.0.0/13",
		"104.24.0.0/14", "172.64.0.0/13", "131.0.72.0/22",
	}
	CloudflareV6 = []string{
		"2400:cb00::/32", "2606:4700::/32", "2803:f800::/32", "2405:b500::/32",
		"2405:8100::/32", "2a06:98c0::/29", "2c0f:f248::/32",
	}
)

// ExpandProxies replaces the cloudflare keyword with its ranges (IPv4
// only when v4Only: the firewall filter has no IPv6).
func ExpandProxies(in []string, v4Only bool) []string {
	var out []string
	for _, r := range in {
		if !strings.EqualFold(r, CloudflareKeyword) {
			out = append(out, r)
			continue
		}
		out = append(out, CloudflareV4...)
		if !v4Only {
			out = append(out, CloudflareV6...)
		}
	}
	return out
}

// guardRoutes are the 403 routes a row's through and allow fields turn into,
// placed by Build directly before the row's own routes. Two separate matchers:
// "through" tests the connecting address (remote_ip, never a forwarded one)
// against the trusted proxy ranges, "visitors" tests the trusted visitor
// address (client_ip) against the allow list. A match on neither guard falls
// through to the row. The guards match host and path only, never the row's
// methods, so another method cannot slip past. A list that cannot be resolved,
// or a proxy requirement with no ranges, answers 403 to everyone.
//
// private is a row on the private listener: only the visitors list guards it.
// Nothing there is trusted but the PROXY header, so there is no front proxy
// to guard against and no foreign range to strip.
func guardRoutes(d store.Domain, t TileRoute, in Install, expand Expand, private bool) ([]route, error) {
	e, err := ExtrasOf(d)
	if err != nil {
		return nil, err
	}
	if d.RawCaddy != "" {
		if e.Through != "" || e.Allow != nil {
			return nil, errors.New("domain " + d.Host + d.Path + ": through and allow cannot guard a raw Caddy route")
		}
		return nil, nil
	}
	var gs []route
	var visitors []string
	listed := false
	if e.Allow != nil {
		var open bool
		visitors, open = allowRanges(e.Allow, t, expand, d)
		listed = !open
	}
	if foreign := foreignRanges(in, d.Host); len(foreign) > 0 && !private {
		gs = append(gs, ingressGuard(in, []string{d.Host}, d.Path, foreign))
	}
	if !private && (e.Through == ThroughProxy || (e.Through != ThroughDirect && in.SitesThrough == ThroughProxy)) {
		front := in.TrustedProxies
		if in.HostRanges != nil {
			front = slices.Clone(in.AdminProxies)
			// The server lock is the admin's list: a connector's ranges join
			// it only where the server does not lock.
			if in.SitesThrough != ThroughProxy {
				front = append(front, in.HostRanges[d.Host]...)
			}
		}
		gs = append(gs, guard(d, "through", dedup(ExpandProxies(front, false)), "remote_ip"))
	}
	if listed {
		gs = append(gs, guard(d, "visitors", visitors, "client_ip"))
	}
	return gs, nil
}

// foreignRanges are the connector ranges that stay trusted for X-Forwarded-For
// server wide but belong to other hosts' ingresses and not to the admin's own
// list: a request from them to this host is not from a front proxy of its.
// A range that is not in TrustedProxies (an org's own connector) is no
// concern of other hosts: nothing believes a forwarded address from it.
func foreignRanges(in Install, host string) []string {
	var out []string
	admin := ExpandProxies(in.AdminProxies, false)
	wide := ExpandProxies(in.TrustedProxies, false)
	for h, rs := range in.HostRanges {
		if h == host {
			continue
		}
		for _, r := range rs {
			if !slices.Contains(in.HostRanges[host], r) && !slices.Contains(admin, r) && slices.Contains(wide, r) {
				out = append(out, r)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// ingressGuard handles a request from foreign ranges that is not also from
// the admin's list. It never refuses: the forwarded headers are dropped (the
// proxy then sets its own X-Forwarded-Host and -Proto, and the panel's own
// X-Forwarded-For stays what it sets) and the visitor address becomes the
// connecting one, so a visitor list or the panel's throttle judges that.
func ingressGuard(in Install, hosts []string, path string, foreign []string) route {
	var dotted []string
	for _, h := range hosts {
		dotted = append(dotted, hostMatch(h)...)
	}
	m := route{"host": dotted, "remote_ip": route{"ranges": foreign}}
	if path != "" {
		m["path"] = pathMatch(path)
	}
	if admin := dedup(ExpandProxies(in.AdminProxies, false)); len(admin) > 0 {
		m["not"] = []route{{"remote_ip": route{"ranges": admin}}}
	}
	return route{"match": []route{m}, "handle": []route{
		{"handler": "headers", "request": route{"delete": []string{"X-Forwarded-For", "X-Real-IP", "Forwarded", "X-Forwarded-Host", "X-Forwarded-Proto"}}},
		{"handler": "vars", "client_ip": "{http.request.remote.host}"},
	}}
}

// allowRanges resolves an allow list; open is true for "anyone". A list that
// fails to parse or resolve yields no ranges, so its guard blocks everyone.
func allowRanges(allow []string, t TileRoute, expand Expand, d store.Domain) (ranges []string, open bool) {
	anyone, ps, refs, err := allowlist.Parse(allow)
	if err != nil {
		slog.Warn("allow list locked", "host", d.Host+d.Path, "why", err)
		return nil, false
	}
	if anyone {
		return nil, true
	}
	if len(refs) > 0 {
		ex := t.ExpandList
		if ex == nil {
			ex = expand
		}
		var more []netip.Prefix
		if ex == nil {
			err = errors.New("no resolver")
		} else {
			more, err = allowlist.Resolve(refs, ex)
		}
		if err != nil {
			slog.Warn("allow list locked", "host", d.Host+d.Path, "why", err)
			return nil, false
		}
		ps = append(ps, more...)
	}
	for _, p := range ps {
		ranges = append(ranges, p.String())
	}
	return dedup(ranges), false
}

// guard answers 403, and logs why, to a request for the row's host and path
// that is not in ranges (matcher is remote_ip or client_ip). No ranges blocks
// every request.
func guard(d store.Domain, reason string, ranges []string, matcher string) route {
	m := route{"host": hostMatch(d.Host)}
	if d.Path != "" {
		m["path"] = pathMatch(d.Path)
	}
	if len(ranges) > 0 {
		m["not"] = []route{{matcher: route{"ranges": ranges}}}
	}
	return route{"match": []route{m}, "terminal": true, "handle": []route{
		{"handler": "log_append", "key": "blocked_by", "value": reason},
		{"handler": "static_response", "status_code": 403},
	}}
}
