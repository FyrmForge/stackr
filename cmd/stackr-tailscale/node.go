package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/miekg/dns"

	"tailscale.com/tailcfg"
	"tailscale.com/tsnet"
)

// Node is one tsnet server plus the listeners served on it.
type Node struct {
	dir   string // its tsnet directory, removed when it closes
	S     Settings
	srv   *tsnet.Server
	Store *SealedStore
	IP4   netip.Addr
	IP6   netip.Addr
	DNS   *DNSHandler
	Fwd   *Forwarder

	mu      sync.Mutex
	closers []func()
	served  bool
	closed  bool

	poll     func(ctx context.Context) (backend string, ips []netip.Addr) // swapped in tests
	tagsFn   func(ctx context.Context) []string                           // swapped in tests
	probeFn  func(ctx context.Context, sni string) error                  // swapped in tests
	logoutFn func(ctx context.Context) error                              // swapped in tests
	selfFn   func(ctx context.Context) (id, name string)                  // swapped in tests
	upFn     func(ctx context.Context) error                              // swapped in tests
	ctrlFn   func(ctx context.Context) (online, known bool)               // swapped in tests
}

func effectiveControl(s Settings) string {
	if s.ControlURL != "" {
		return s.ControlURL
	}
	return os.Getenv("TS_CONTROL_URL")
}

func newNode(s Settings, st *SealedStore, authKey, dir string, log *slog.Logger) *Node {
	lf := func(f string, a ...any) { log.Debug(fmt.Sprintf(f, a...)) }
	srv := &tsnet.Server{
		Dir: dir, Store: st, Hostname: s.DeviceName, ControlURL: effectiveControl(s),
		AuthKey: authKey,
		Logf:    lf, UserLogf: lf,
	}
	// A Headscale pre-auth key carries its tag; advertising it too is refused.
	if s.Mode == modeTailscale {
		srv.AdvertiseTags = []string{s.Tag}
	}
	return &Node{S: s, srv: srv, Store: st, Fwd: NewForwarder(), dir: dir}
}

// Up joins (or rejoins from state) and waits until the node runs.
func (n *Node) Up(ctx context.Context) error {
	if n.upFn != nil {
		return n.upFn(ctx)
	}
	st, err := n.srv.Up(ctx)
	if err != nil {
		return err
	}
	n.setIPs(st.TailscaleIPs)
	return nil
}

func (n *Node) setIPs(ips []netip.Addr) {
	for _, ip := range ips {
		if ip.Is4() && !n.IP4.IsValid() {
			n.IP4 = ip
		}
		if ip.Is6() && !n.IP6.IsValid() {
			n.IP6 = ip
		}
	}
}

// Settle reads the backend state once. A device approved after it joined has no
// address yet; once it runs, take the addresses it was given.
func (n *Node) Settle(ctx context.Context) string {
	bs, ips := n.pollStatus(ctx)
	if bs == "Running" && !n.IP4.IsValid() {
		n.setIPs(ips)
	}
	return bs
}

func (n *Node) pollStatus(ctx context.Context) (string, []netip.Addr) {
	if n.poll != nil {
		return n.poll(ctx)
	}
	lc, err := n.srv.LocalClient()
	if err != nil {
		return "", nil
	}
	st, err := lc.StatusWithoutPeers(ctx)
	if err != nil {
		return "", nil
	}
	return st.BackendState, st.TailscaleIPs
}

// ControlOnline says whether the node holds its long poll to the control
// server (tsnet's own view of it); known is false when that could not be read.
func (n *Node) ControlOnline(ctx context.Context) (online, known bool) {
	if n.ctrlFn != nil {
		return n.ctrlFn(ctx)
	}
	lc, err := n.srv.LocalClient()
	if err != nil {
		return false, false
	}
	st, err := lc.StatusWithoutPeers(ctx)
	if err != nil || st.Self == nil {
		return false, false
	}
	return st.Self.Online, true
}

// SelfTags is the ACL tags the control server gave this node.
func (n *Node) SelfTags(ctx context.Context) []string {
	if n.tagsFn != nil {
		return n.tagsFn(ctx)
	}
	lc, err := n.srv.LocalClient()
	if err != nil {
		return nil
	}
	st, err := lc.StatusWithoutPeers(ctx)
	if err != nil || st.Self == nil || st.Self.Tags == nil {
		return nil
	}
	return st.Self.Tags.AsSlice()
}

func (n *Node) hasTag(ctx context.Context, tag string) bool {
	for _, t := range n.SelfTags(ctx) {
		if t == tag {
			return true
		}
	}
	return false
}

// Start only starts the server, without waiting.
func (n *Node) Start() error { return n.srv.Start() }

// Backend is tsnet's backend state, such as NeedsLogin, NeedsMachineAuth or Running.
func (n *Node) Backend(ctx context.Context) string {
	bs, _ := n.pollStatus(ctx)
	return bs
}

// Serve opens the tailnet listeners: 443 forward, 80 redirect, 53 UDP and TCP.
func (n *Node) Serve() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.served {
		return nil
	}
	if !n.IP4.IsValid() {
		return errors.New("the node has no tailnet address")
	}
	n.DNS = NewDNSHandler(n.IP4, n.IP6)
	ln443, err := n.srv.Listen("tcp", ":443")
	if err != nil {
		return err
	}
	ln80, err := n.srv.Listen("tcp", ":80")
	if err != nil {
		_ = ln443.Close()
		return err
	}
	ln53, err := n.srv.Listen("tcp", ":53")
	if err != nil {
		_ = ln443.Close()
		_ = ln80.Close()
		return err
	}
	pc, err := n.srv.ListenPacket("udp", net.JoinHostPort(n.IP4.String(), "53"))
	if err != nil {
		_ = ln443.Close()
		_ = ln80.Close()
		_ = ln53.Close()
		return err
	}
	go n.Fwd.Serve(ln443)
	hs := &http.Server{Handler: RedirectHandler(), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = hs.Serve(ln80) }()
	ts := &dns.Server{Listener: ln53, Handler: n.DNS}
	us := &dns.Server{PacketConn: pc, Handler: n.DNS}
	go func() { _ = ts.ActivateAndServe() }()
	go func() { _ = us.ActivateAndServe() }()
	n.closers = []func(){
		func() { _ = ln443.Close() }, func() { n.Fwd.CloseConns() }, func() { _ = hs.Close() },
		func() { _ = ts.Shutdown() }, func() { _ = us.Shutdown() },
	}
	n.served = true
	return nil
}

// Probe checks the private listener the way a visitor reaches it.
func (n *Node) Probe(ctx context.Context, sni string) error {
	if n.probeFn != nil {
		return n.probeFn(ctx, sni)
	}
	src := &net.TCPAddr{IP: n.IP4.AsSlice(), Port: 40000}
	dst := &net.TCPAddr{IP: n.IP4.AsSlice(), Port: 443}
	return n.Fwd.Probe(ctx, src, dst, sni)
}

func (n *Node) probePanel(ctx context.Context, p *PanelProbe) bool {
	if p == nil || !n.IP4.IsValid() || p.Listener != n.Fwd.Target() || p.Host == "" ||
		!strings.HasPrefix(p.Path, "/.well-known/stackr-panel-preflight/") {
		return false
	}
	src := &net.TCPAddr{IP: n.IP4.AsSlice(), Port: 40000}
	dst := &net.TCPAddr{IP: n.IP4.AsSlice(), Port: 443}
	code, err := n.Fwd.probeResponse(ctx, src, dst, p.Host, p.Path)
	return err == nil && code == http.StatusNoContent
}

// ProbeAll runs the visitor-path probe for each host and returns the sorted
// hosts that passed, and why each other host failed.
func (n *Node) ProbeAll(ctx context.Context, hosts []string) ([]string, map[string]string) {
	src := &net.TCPAddr{IP: n.IP4.AsSlice(), Port: 40000}
	dst := &net.TCPAddr{IP: n.IP4.AsSlice(), Port: 443}
	var mu sync.Mutex
	ok := []string{}
	failed := map[string]string{}
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for _, h := range hosts {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if err := n.Fwd.ProbeHost(ctx, src, dst, h); err != nil {
				slog.Warn("probe failed", "host", h, "err", errText(err))
				mu.Lock()
				failed[h] = probeReason(err)
				mu.Unlock()
				return
			}
			mu.Lock()
			ok = append(ok, h)
			mu.Unlock()
		}()
	}
	wg.Wait()
	sort.Strings(ok)
	return ok, failed
}

// StopServing closes the listeners but keeps the node joined.
func (n *Node) StopServing() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, c := range n.closers {
		c()
	}
	n.closers, n.served = nil, false
}

// Close stops serving, flushes state and shuts the node down.
func (n *Node) Close() {
	n.mu.Lock()
	n.closed = true
	n.mu.Unlock()
	n.StopServing()
	_ = n.srv.Close()
	_ = n.Store.Flush(context.Background())
	if n.dir != "" {
		_ = os.RemoveAll(n.dir) // every failed rejoin made one: a down control server must not fill /tmp
	}
}

// Self is the node's stable ID and the name the tailnet gave it, "" when unknown.
// The name is the first label of the DNS name: the control server adds "-1" there
// when the chosen name was taken, while HostName stays what we asked for.
func (n *Node) Self(ctx context.Context) (id, name string) {
	if n.selfFn != nil {
		return n.selfFn(ctx)
	}
	if n.srv == nil {
		return "", ""
	}
	lc, err := n.srv.LocalClient()
	if err != nil {
		return "", ""
	}
	st, err := lc.StatusWithoutPeers(ctx)
	if err != nil || st.Self == nil {
		return "", ""
	}
	name, _, _ = strings.Cut(strings.TrimSuffix(st.Self.DNSName, "."), ".")
	return string(st.Self.ID), cmp.Or(name, st.Self.HostName)
}

// Logout removes the device from the tailnet (a non-ephemeral node is deleted).
func (n *Node) Logout(ctx context.Context) error {
	if n.logoutFn != nil {
		return n.logoutFn(ctx)
	}
	lc, err := n.srv.LocalClient()
	if err != nil {
		return err
	}
	return lc.Logout(ctx)
}

// Traffic reports whether the node's packet filter lets any source reach 443.
// known is false when the rules could not be read.
func (n *Node) Traffic(ctx context.Context) (allowed, known bool) {
	lc, err := n.srv.LocalClient()
	if err != nil {
		return false, false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rules, err := lc.DebugPacketFilterRules(ctx)
	if err != nil {
		return false, false
	}
	return trafficAllowed(rules, n.IP4, 443), true
}

// trafficAllowed is true when some rule with a source lets port reach ip.
func trafficAllowed(rules []tailcfg.FilterRule, ip netip.Addr, port uint16) bool {
	for _, r := range rules {
		if len(r.SrcIPs) == 0 {
			continue
		}
		for _, d := range r.DstPorts {
			if port < d.Ports.First || port > d.Ports.Last {
				continue
			}
			if d.IP == "*" || ipMatches(d.IP, ip) {
				return true
			}
		}
	}
	return false
}

func ipMatches(s string, ip netip.Addr) bool {
	if a, err := netip.ParseAddr(s); err == nil {
		return a == ip
	}
	if p, err := netip.ParsePrefix(s); err == nil {
		return p.Contains(ip)
	}
	if lo, hi, ok := strings.Cut(s, "-"); ok {
		a, e1 := netip.ParseAddr(lo)
		b, e2 := netip.ParseAddr(hi)
		return e1 == nil && e2 == nil && a.Compare(ip) <= 0 && ip.Compare(b) <= 0
	}
	return false
}

var dirSeq atomic.Int64

// nodeDir is a fresh tsnet directory under TS_DIR (default /tmp/ts).
func nodeDir() string {
	base := os.Getenv("TS_DIR")
	if base == "" {
		base = "/tmp/ts"
	}
	return base + "/n" + strconv.FormatInt(dirSeq.Add(1), 10)
}
