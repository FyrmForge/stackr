package service

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/route"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// certGrace is how long a new host may go without a certificate: the proxy
// asks for it when the host is added and needs a moment.
const certGrace = 3 * time.Hour

// certProbe reads the leaf certificate addr serves for host on :443. Tests
// swap it.
var certProbe = func(ctx context.Context, addr, host string) (*x509.Certificate, error) {
	d := tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 5 * time.Second},
		// The chain is not judged here, only whether the node has a live
		// certificate for the name; a private CA's host is fine.
		Config: &tls.Config{ServerName: host, InsecureSkipVerify: true}, //nolint:gosec
	}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(addr, "443"))
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	certs := conn.(*tls.Conn).ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return nil, errors.New("no certificate sent")
	}
	return certs[0], nil
}

// certHost is a host an ingress node serves with HTTPS; Added is when it
// was set up (zero = long ago).
type certHost struct {
	Host  string
	Added time.Time
}

// certHosts are the hosts each ingress node serves with HTTPS, by node id:
// the panel domain, external routes that are not pass-through and tile
// domains with HTTPS on. Wildcards are skipped (no name to dial), so are
// bare names and addresses, which have no public certificate. complete is
// false when a read failed, so a host may be missing. TLS off serves none.
func (o *Orchestrator) certHosts(ctx context.Context) (out map[string][]certHost, complete bool) {
	return o.certHostsOf(ctx, false)
}

// certHostsOf is certHosts, wildcards kept when wild (a challenge for one
// is for its base name).
func (o *Orchestrator) certHostsOf(ctx context.Context, wild bool) (out map[string][]certHost, complete bool) {
	out = map[string][]certHost{}
	if o.cfg.TLSOff {
		return out, true
	}
	def, err := o.DefaultIngress(ctx)
	if err != nil {
		return out, false
	}
	ing, err := o.listIngressNodes(ctx)
	complete = err == nil
	add := func(nodeID, host string, added time.Time) {
		if _, err := netip.ParseAddr(host); err != nil && strings.Contains(host, ".") && (wild || !strings.HasPrefix(host, "*.")) {
			out[nodeID] = append(out[nodeID], certHost{host, added})
		}
	}
	p, err := o.settings.Get(ctx, "panel_domain")
	complete = complete && err == nil
	if p != "" {
		// The panel's name is as old as the install: the first check runs at
		// boot, before the proxy has the certificate it just asked for.
		ctl, _ := o.nodeLeaf().Controller(ctx)
		add(def, p, ctl.CreatedAt)
	}
	rs, err := o.routes.List(ctx)
	complete = complete && err == nil
	for _, r := range rs {
		if r.Mode != route.Passthrough {
			add(def, r.Host, r.CreatedAt)
		}
	}
	ds, err := o.store.Domains.List(ctx)
	complete = complete && err == nil
	// A host without a public route is served by the default node's private
	// listener and answered as an unknown host on every node's public one: the proxy asks
	// for its certificate on all of them, so they are all its nodes.
	closed, _, cerr := o.closedAndPrivate(ctx)
	complete = complete && cerr == nil
	closedSet := map[string]bool{}
	for _, h := range closed {
		closedSet[h] = true
	}
	nodes := slices.Compact(slices.Sorted(slices.Values(append([]string{def}, ing...))))
	for _, d := range ds {
		if closedSet[canonHost(d.Host)] {
			for _, n := range nodes {
				add(n, d.Host, d.CreatedAt)
			}
			continue
		}
		if !d.HTTPS {
			continue
		}
		at, err := o.IngressFor(ctx, d.TileID)
		if err != nil {
			complete = false
			continue
		}
		if at == "" {
			at = def
		}
		if at == def || slices.Contains(ing, at) {
			add(at, d.Host, d.CreatedAt)
		}
	}
	return out, complete
}

// certAddr is where to dial a node's proxy: the controller (and a one-box
// install) by loopback, a worker by the public address its DNS points at
// (IPv4 first): the worker firewall drops new TCP on the mesh interface
// except from the controller on its API port. "" = no public address.
func (o *Orchestrator) certAddr(ctx context.Context, n store.Node) string {
	if o.cluster == nil || n.Role == node.Controller {
		return "127.0.0.1"
	}
	v4, v6, _, err := o.nodeAddrs(ctx, n.ID)
	switch {
	case err != nil:
		return ""
	case v4.IsValid():
		return v4.String()
	case v6.IsValid():
		return v6.String()
	}
	return ""
}

// certProblem says what is wrong with the certificate a node serves for
// host, "" when nothing is. A host added within certGrace is given time.
func certProblem(c *x509.Certificate, err error, host string, added, now time.Time) string {
	young := now.Sub(added) < certGrace
	switch {
	case err != nil:
		if young {
			return ""
		}
		return "no certificate (" + oneLine(err.Error()) + ")"
	case c.VerifyHostname(host) != nil:
		if young {
			return ""
		}
		return "the certificate is for another name"
	case now.After(c.NotAfter):
		return "the certificate expired on " + c.NotAfter.UTC().Format(time.DateOnly)
	case now.Before(c.NotBefore):
		return "the certificate is not valid yet"
	case c.NotAfter.Sub(now) < certWarnDays*24*time.Hour:
		return "the certificate expires on " + c.NotAfter.UTC().Format(time.DateOnly)
	}
	return ""
}

// hostCertAlerts is the daily check: every HTTPS host of every ingress node
// is dialled with its name as SNI. A host fires cert.failing once and
// cert.ok when it is right again; the state is the row alert.certfail.<node>.<host>.
// After a complete read, the rows of hosts no longer served go.
func (o *Orchestrator) hostCertAlerts(ctx context.Context) {
	now := time.Now()
	inv, complete := o.certHosts(ctx)
	if complete {
		o.sweep(ctx, "certfail.", func(rest string) bool {
			id, host, _ := strings.Cut(rest, ".")
			return slices.ContainsFunc(inv[id], func(h certHost) bool { return h.Host == host })
		})
		// a host that left the inventory (detached, node no longer ingress) has no state to show or to wait on
		o.certStates.Range(func(k, _ any) bool {
			id, host, _ := strings.Cut(k.(string), "\x00")
			if !slices.ContainsFunc(inv[id], func(h certHost) bool { return h.Host == host }) {
				o.certStates.Delete(k)
			}
			return true
		})
	}
	for nodeID, hosts := range inv {
		n, err := o.store.Nodes.Get(ctx, nodeID)
		if err != nil {
			continue
		}
		addr := o.certAddr(ctx, n)
		if addr == "" {
			continue
		}
		for _, h := range hosts {
			o.checkCert(ctx, n, addr, h, now)
		}
	}
}

// Cert statuses.
const (
	CertWaiting = "waiting" // a new host the proxy has not got a certificate for yet
	CertFailed  = "failed"
	CertValid   = "valid"
)

// CertState is what the last probe of a host found. Memory only: a restart
// loses it and the next check refills it (ponytail: no schema).
type CertState struct {
	Status    string
	Reason    string    // CertFailed: what is wrong
	Soon      bool      // CertValid, inside the renewal warning window: it renews soon
	NotAfter  time.Time // the certificate's end, when one was read
	CheckedAt time.Time
}

// CertState is the last probe of host; false = not checked yet. States are
// kept per (node, host); a host on several ingress nodes shows its worst:
// the highest severity, then the earliest expiry, then the lowest node id,
// so the same states always give the same answer.
func (o *Orchestrator) CertState(host string) (CertState, bool) {
	var out CertState
	var outNode string
	var found bool
	o.certStates.Range(func(k, v any) bool {
		node, h, _ := strings.Cut(k.(string), "\x00")
		if h != host {
			return true
		}
		if st := v.(CertState); !found || worseCert(st, node, out, outNode) {
			out, outNode, found = st, node, true
		}
		return true
	})
	return out, found
}

// worseCert says state a (on node an) outranks b (on node bn).
func worseCert(a CertState, an string, b CertState, bn string) bool {
	rank := map[string]int{CertValid: 0, CertWaiting: 1, CertFailed: 2}
	if ra, rb := rank[a.Status], rank[b.Status]; ra != rb {
		return ra > rb
	}
	if !a.NotAfter.Equal(b.NotAfter) { // no certificate read (zero) ends last
		if a.NotAfter.IsZero() || b.NotAfter.IsZero() {
			return b.NotAfter.IsZero()
		}
		return a.NotAfter.Before(b.NotAfter)
	}
	return an < bn
}

// checkCert probes one host on node n, keeps the state and raises or clears
// its alert.
func (o *Orchestrator) checkCert(ctx context.Context, n store.Node, addr string, h certHost, now time.Time) CertState {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	c, err := certProbe(cctx, addr, h.Host)
	cancel()
	problem := certProblem(c, err, h.Host, h.Added, now)
	st := CertState{Status: CertValid, Reason: problem, CheckedAt: now}
	if c != nil && err == nil {
		st.NotAfter = c.NotAfter
	}
	switch {
	case problem != "" && c != nil && err == nil && c.VerifyHostname(h.Host) == nil && now.Before(c.NotAfter) && !now.Before(c.NotBefore):
		// only the renewal window (the alert below still fires): a good certificate, renewing
		st.Soon = true
	case problem != "":
		st.Status = CertFailed
	case err != nil || c.VerifyHostname(h.Host) != nil:
		st.Status = CertWaiting
	}
	o.certStates.Store(n.ID+"\x00"+h.Host, st)
	o.certHostAlert(ctx, n, h.Host, problem)
	return st
}

// RecheckCert probes one host of the tile now, not the daily pass over every
// host, and answers the new state.
func (o *Orchestrator) RecheckCert(ctx context.Context, tileID, host string) (CertState, error) {
	if o.sync != nil { // a check asked for also pushes the proxy config: a stale one is the likeliest reason it fails
		_ = o.sync.Sync(ctx)
	}
	return o.recheckCert(ctx, tileID, host)
}

// recheckCert is RecheckCert without the push (the check after a domain is added).
func (o *Orchestrator) recheckCert(ctx context.Context, tileID, host string) (CertState, error) {
	ds, err := o.Domains(ctx, tileID)
	if err != nil {
		return CertState{}, err
	}
	if !slices.ContainsFunc(ds, func(d Domain) bool { return d.Host == host && d.HTTPS }) {
		return CertState{}, fmt.Errorf("domain %s: %w", host, errs.ErrNotFound)
	}
	inv, _ := o.certHosts(ctx)
	var out CertState
	var outNode string
	var probed bool
	noAddr := false
	for _, nodeID := range slices.Sorted(maps.Keys(inv)) {
		hosts := inv[nodeID]
		i := slices.IndexFunc(hosts, func(h certHost) bool { return h.Host == host })
		if i < 0 {
			continue
		}
		n, err := o.store.Nodes.Get(ctx, nodeID)
		if err != nil {
			return CertState{}, err
		}
		addr := o.certAddr(ctx, n)
		if addr == "" {
			noAddr = true
			continue
		}
		st := o.checkCert(ctx, n, addr, hosts[i], time.Now())
		if !probed || worseCert(st, nodeID, out, outNode) {
			out, outNode, probed = st, nodeID, true
		}
	}
	switch {
	case probed:
		return out, nil
	case noAddr:
		return CertState{}, errs.Refusedf("The node has no public address to check.")
	}
	return CertState{}, fmt.Errorf("domain %s: %w", host, errs.ErrNotFound)
}

// recheckFailingCerts runs the host check again while a host is failing, so
// its problem (or a new host's wait) goes when the certificate arrives, not at the next daily check.
// It runs off the tick, one at a time: each host dial may take its timeout.
// ponytail: dials every HTTPS host while one fails; narrow it to the failing
// rows if an install with hundreds of hosts feels it.
func (o *Orchestrator) recheckFailingCerts(ctx context.Context) {
	rows, err := o.store.Settings.ListPrefix(ctx, "alert.certfail.")
	waiting := false
	o.certStates.Range(func(_, v any) bool { waiting = waiting || v.(CertState).Status == CertWaiting; return !waiting })
	// the first call after boot probes too, so no row reads "not checked yet" for a day
	boot := o.certBooted.CompareAndSwap(false, true)
	if err != nil || (len(rows) == 0 && !waiting && !boot) || !o.certRecheck.CompareAndSwap(false, true) {
		return
	}
	o.detach(ctx, func(ctx context.Context) {
		defer o.certRecheck.Store(false)
		o.hostCertAlerts(ctx)
	})
}

func (o *Orchestrator) certHostAlert(ctx context.Context, n store.Node, host, problem string) {
	key := "alert.certfail." + n.ID + "." + host
	_, was, err := o.store.Settings.Get(ctx, key)
	if err != nil {
		return
	}
	if problem == "" {
		o.clearProblem(ctx, key)
		if was {
			_ = o.store.Settings.Delete(ctx, key)
			o.alert(Alert{Event: AlertCertOK, Severity: SevInfo, Node: n.Name, Subject: host,
				Message: fmt.Sprintf("%s has a good certificate on %s again.", host, n.Name)})
		}
		return
	}
	msg := fmt.Sprintf("%s on %s: %s.", host, n.Name, problem)
	o.openProblem(ctx, key, SevCritical, msg)
	if !was && o.store.Settings.Set(ctx, key, "1") == nil {
		o.alert(Alert{Event: AlertCertFailing, Severity: SevCritical, Node: n.Name, Subject: host, Message: msg})
	}
}
