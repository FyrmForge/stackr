package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/pires/go-proxyproto"
	"tailscale.com/tailcfg"
)

func startDNS(t *testing.T, h dns.Handler) string {
	t.Helper()
	var pc net.PacketConn
	var ln net.Listener
	for range 20 { // a free UDP port may be taken on TCP
		var err error
		if pc, err = net.ListenPacket("udp", "127.0.0.1:0"); err != nil {
			t.Fatal(err)
		}
		if ln, err = net.Listen("tcp", pc.LocalAddr().String()); err == nil {
			break
		}
		_ = pc.Close()
	}
	if ln == nil {
		t.Fatal("no port free on both UDP and TCP")
	}
	for _, s := range []*dns.Server{{PacketConn: pc, Handler: h}, {Listener: ln, Handler: h}} {
		go func() { _ = s.ActivateAndServe() }()
		t.Cleanup(func() { _ = s.Shutdown() })
	}
	time.Sleep(100 * time.Millisecond)
	return pc.LocalAddr().String()
}

func TestDNSHandler(t *testing.T) {
	up := startDNS(t, dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		m.Answer = append(m.Answer, &dns.TXT{Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeTXT, Class: dns.ClassINET}, Txt: []string{"upstream"}})
		_ = w.WriteMsg(m)
	}))
	h := NewDNSHandler(netip.MustParseAddr("100.64.0.5"), netip.MustParseAddr("fd7a::5"))
	h.Upstrm = []string{up}
	h.SetHosts([]string{"wiki.example.com"})
	addr := startDNS(t, h)
	ask := func(proto, name string, typ uint16) *dns.Msg {
		c := &dns.Client{Net: proto, Timeout: 2 * time.Second}
		r, _, err := c.Exchange(new(dns.Msg).SetQuestion(name, typ), addr)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	for _, proto := range []string{"udp", "tcp"} {
		if r := ask(proto, "wiki.example.com.", dns.TypeA); len(r.Answer) != 1 || r.Answer[0].(*dns.A).A.String() != "100.64.0.5" {
			t.Errorf("%s A: %v", proto, r.Answer)
		}
		if r := ask(proto, "WIKI.example.com.", dns.TypeAAAA); len(r.Answer) != 1 || r.Answer[0].(*dns.AAAA).AAAA.String() != "fd7a::5" {
			t.Errorf("%s AAAA: %v", proto, r.Answer)
		}
		if r := ask(proto, "wiki.example.com.", dns.TypeTXT); len(r.Answer) != 0 || !r.Authoritative {
			t.Errorf("%s undeclared TXT of a held name: %v", proto, r)
		}
		if r := ask(proto, "_acme.wiki.example.com.", dns.TypeTXT); len(r.Answer) != 1 {
			t.Errorf("%s forward: %v", proto, r)
		}
		if r := ask(proto, "other.example.com.", dns.TypeA); r.Rcode != dns.RcodeRefused {
			t.Errorf("%s other: rcode %d", proto, r.Rcode)
		}
	}
	h2 := NewDNSHandler(netip.MustParseAddr("100.64.0.5"), netip.Addr{})
	h2.SetHosts([]string{"wiki.example.com"})
	addr = startDNS(t, h2)
	if r := ask("udp", "wiki.example.com.", dns.TypeAAAA); r.Rcode != dns.RcodeSuccess || len(r.Answer) != 0 {
		t.Errorf("empty AAAA: %v", r)
	}
}

func TestForwarderWritesProxyHeader(t *testing.T) {
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = backend.Close() }()
	got := make(chan *proxyproto.Header, 1)
	go func() {
		c, err := backend.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		h, err := proxyproto.Read(bufioReader(c))
		if err != nil {
			got <- nil
			return
		}
		got <- h
		_, _ = c.Write([]byte("pong"))
	}()
	f := NewForwarder()
	f.SetTarget(backend.Addr().String())
	front, _ := net.Listen("tcp", "127.0.0.1:0")
	defer func() { _ = front.Close() }()
	go f.Serve(front)
	c, err := net.Dial("tcp", front.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	b, _ := io.ReadAll(c)
	if string(b) != "pong" {
		t.Fatalf("payload: %q", b)
	}
	h := <-got
	if h == nil || h.Version != 2 {
		t.Fatalf("header: %+v", h)
	}
	src, _, _ := h.TCPAddrs()
	if src.IP.String() != "127.0.0.1" {
		t.Fatalf("src: %v", src)
	}
}

func TestRedirect(t *testing.T) {
	s := httptest.NewServer(RedirectHandler())
	defer s.Close()
	cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	r, _ := http.NewRequest("GET", s.URL+"/a?b=1", nil)
	r.Host = "wiki.example.com:80"
	res, err := cl.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 308 || res.Header.Get("Location") != "https://wiki.example.com/a?b=1" {
		t.Fatalf("%d %s", res.StatusCode, res.Header.Get("Location"))
	}
}

func TestTrafficAllowed(t *testing.T) {
	ip := netip.MustParseAddr("100.64.0.5")
	rule := func(src []string, dst string, lo, hi uint16) tailcfg.FilterRule {
		return tailcfg.FilterRule{SrcIPs: src, DstPorts: []tailcfg.NetPortRange{{IP: dst, Ports: tailcfg.PortRange{First: lo, Last: hi}}}}
	}
	cases := []struct {
		name  string
		rules []tailcfg.FilterRule
		want  bool
	}{
		{"none", nil, false},
		{"443 exact", []tailcfg.FilterRule{rule([]string{"*"}, "100.64.0.5", 443, 443)}, true},
		{"range", []tailcfg.FilterRule{rule([]string{"100.1.0.0/16"}, "100.64.0.0/10", 1, 1024)}, true},
		{"wrong port", []tailcfg.FilterRule{rule([]string{"*"}, "*", 80, 80)}, false},
		{"other ip", []tailcfg.FilterRule{rule([]string{"*"}, "100.64.0.6", 443, 443)}, false},
		{"no source", []tailcfg.FilterRule{rule(nil, "*", 443, 443)}, false},
	}
	for _, c := range cases {
		if got := trafficAllowed(c.rules, ip, 443); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// The panel pins the same value in internal/service/tsui_test.go.
func TestRecordsHashPinned(t *testing.T) {
	const want = "5de845bea7facad2667ecd149d0c017cef0ef5c258bc31893bc4c72af91e043d"
	if got := RecordsHash([]string{"a.example", "b.example"}, netip.MustParseAddr("100.64.0.1")); got != want {
		t.Fatalf("RecordsHash = %s, want %s", got, want)
	}
}

func TestRecordsHashStable(t *testing.T) {
	ip := netip.MustParseAddr("100.64.0.5")
	if RecordsHash([]string{"b.x", "a.x"}, ip) != RecordsHash([]string{"a.x", "b.x"}, ip) {
		t.Fatal("order matters")
	}
	if RecordsHash([]string{"a.x"}, ip) == RecordsHash([]string{"a.x"}, netip.MustParseAddr("100.64.0.6")) {
		t.Fatal("ip ignored")
	}
}

func bufioReader(c net.Conn) *bufio.Reader { return bufio.NewReader(c) }

var _ = bytes.NewReader
var _ context.Context

// proxyTLS serves HTTPS behind a PROXY v2 header, like the private listener.
func proxyTLS(t *testing.T, h http.HandlerFunc) (*httptest.Server, *Forwarder) {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv.Listener = &proxyproto.Listener{Listener: ln}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	f := NewForwarder()
	f.roots = roots
	f.SetTarget(srv.Listener.Addr().String())
	return srv, f
}

func probeAddrs() (net.Addr, net.Addr) {
	return &net.TCPAddr{IP: net.ParseIP("100.64.0.9"), Port: 40000}, &net.TCPAddr{IP: net.ParseIP("100.64.0.9"), Port: 443}
}

func TestProbeHost(t *testing.T) {
	ctx := context.Background()
	src, dst := probeAddrs()
	// the test server certificate names example.com
	_, f := proxyTLS(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "HEAD" || r.Host != "example.com" {
			t.Errorf("request: %s Host=%s", r.Method, r.Host)
		}
		w.WriteHeader(http.StatusForbidden)
	})
	if err := f.ProbeHost(ctx, src, dst, "example.com"); err != nil {
		t.Fatalf("a 403 is a pass: %v", err)
	}
	if err := f.ProbeHost(ctx, src, dst, "other.example.org"); err == nil {
		t.Fatal("a certificate for another name must fail")
	}
	f.roots = x509.NewCertPool()
	if err := f.ProbeHost(ctx, src, dst, "example.com"); err == nil {
		t.Fatal("an untrusted chain must fail")
	}
}

// The proxy's own gateway answers (dead upstream, held route, no replica) are no readiness; an app's other answers are.
func TestProbeHostGatewayErrorsAreNotReady(t *testing.T) {
	src, dst := probeAddrs()
	for code, ready := range map[int]bool{200: true, 301: true, 401: true, 403: true, 404: true, 500: true, 502: false, 503: false, 504: false} {
		_, f := proxyTLS(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) })
		err := f.ProbeHost(context.Background(), src, dst, "example.com")
		if (err == nil) != ready {
			t.Errorf("%d: ready=%v err=%v", code, ready, err)
		}
		if !ready && probeReason(err) != fmt.Sprintf("the site answers %d", code) {
			t.Errorf("%d: reason %q", code, probeReason(err))
		}
	}
}

func TestProbeHostAbortIsFail(t *testing.T) {
	src, dst := probeAddrs()
	_, f := proxyTLS(t, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	if err := f.ProbeHost(context.Background(), src, dst, "example.com"); err == nil {
		t.Fatal("an aborted request must fail")
	}
}

func TestProbeAllReturnsOnlyPassingHosts(t *testing.T) {
	_, f := proxyTLS(t, func(http.ResponseWriter, *http.Request) {})
	n := &Node{Fwd: f, IP4: netip.MustParseAddr("127.0.0.1")}
	got, failed := n.ProbeAll(context.Background(), []string{"example.com", "nope.example.org"})
	if len(got) != 1 || got[0] != "example.com" || failed["nope.example.org"] == "" {
		t.Fatalf("probed: %v %v", got, failed)
	}
	if got, _ := n.ProbeAll(context.Background(), nil); got == nil || len(got) != 0 {
		t.Fatalf("empty must be a non-nil empty list, got %#v", got)
	}
}

func TestProbeHostsContract(t *testing.T) {
	inv := Inventory{
		Addresses: []Address{{Host: "B.example.com.", Private: true}, {Host: "pub.example.com"}, {Host: "a.example.com", Private: true, PrivateDNS: true}},
		Panel: &struct {
			Host       string `json:"host"`
			PrivateDNS bool   `json:"private_dns"`
		}{Host: "panel.example.com"},
	}
	want := []string{"a.example.com", "b.example.com", "panel.example.com"}
	if got := inv.ProbeHosts(); !slices.Equal(got, want) {
		t.Fatalf("%v", got)
	}
	b, _ := json.Marshal(Status{Phase: "joined", Probed: want, ProbedGeneration: "g9"})
	if !strings.Contains(string(b), `"probed":["a.example.com","b.example.com","panel.example.com"]`) || !strings.Contains(string(b), `"probed_generation":"g9"`) {
		t.Fatalf("wire names: %s", b)
	}
}

func TestSettleTakesAddressesOfALaterApprovedDevice(t *testing.T) {
	ip := netip.MustParseAddr("100.64.0.7")
	state := "NeedsMachineAuth"
	n := &Node{poll: func(context.Context) (string, []netip.Addr) { return state, []netip.Addr{ip} }}
	if n.Settle(context.Background()); n.IP4.IsValid() {
		t.Fatal("no address before approval")
	}
	state = "Running"
	if bs := n.Settle(context.Background()); bs != "Running" || n.IP4 != ip {
		t.Fatalf("after approval: %s %v", bs, n.IP4)
	}
}

func TestDNSHandlerPanel(t *testing.T) {
	var asked atomic.Int32
	up := startDNS(t, dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		asked.Add(1)
		m := new(dns.Msg)
		m.SetReply(r)
		m.Answer = append(m.Answer, &dns.A{Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 3600}, A: net.ParseIP("203.0.113.9")})
		_ = w.WriteMsg(m)
	}))
	h := NewDNSHandler(netip.MustParseAddr("100.64.0.5"), netip.Addr{})
	h.Upstrm = []string{up}
	h.timeout = 300 * time.Millisecond
	addr := startDNS(t, h)
	ask := func(name string) *dns.Msg {
		r, _, err := (&dns.Client{Timeout: 2 * time.Second}).Exchange(new(dns.Msg).SetQuestion(name, dns.TypeA), addr)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	isPublic := func(r *dns.Msg) bool {
		return len(r.Answer) == 1 && r.Answer[0].(*dns.A).A.String() == "203.0.113.9"
	}
	h.SetHosts([]string{"panel.example.com", "wiki.example.com"})

	// ready: the tailnet address, upstream untouched
	h.SetPanel("Panel.Example.com.", true)
	if r := ask("panel.example.com."); len(r.Answer) != 1 || r.Answer[0].(*dns.A).A.String() != "100.64.0.5" || asked.Load() != 0 {
		t.Fatalf("ready: %v asked %d", r.Answer, asked.Load())
	}
	// below the panel host still forwards as before
	if r := ask("x.panel.example.com."); !isPublic(r) {
		t.Errorf("below: %v", r)
	}
	// A failed probe, lost handoff and missing inventory keep the exact name closed.
	closed := func() bool {
		before := asked.Load()
		r := ask("panel.example.com.")
		return r.Rcode == dns.RcodeSuccess && r.Authoritative && len(r.Answer) == 0 && asked.Load() == before
	}
	h.SetPanel("panel.example.com", false)
	if !closed() {
		t.Fatal("a failed probe opened public DNS")
	}
	h.SetPanel("panel.example.com", true)
	h.PanelNotReady()
	if !closed() {
		t.Fatal("a failed handoff opened public DNS")
	}
	h.SetHosts(nil)
	if !closed() {
		t.Fatal("a missing inventory opened public DNS")
	}
	// a private site is never answered from public DNS
	h.SetHosts([]string{"wiki.example.com"})
	before := asked.Load()
	if r := ask("wiki.example.com."); r.Rcode != dns.RcodeSuccess || len(r.Answer) != 1 || r.Answer[0].(*dns.A).A.String() != "100.64.0.5" {
		t.Errorf("site: %v", r)
	}
	h.SetHosts(nil)
	if r := ask("wiki.example.com."); r.Rcode != dns.RcodeRefused {
		t.Errorf("dropped site: rcode %d", r.Rcode)
	}
	if asked.Load() != before {
		t.Error("a site host reached public DNS")
	}
	// seed keeps an existing panel, fills a missing one as not ready
	h.SeedPanel("other.example.com")
	if !closed() {
		t.Error("seed replaced the panel")
	}
	h3 := NewDNSHandler(netip.MustParseAddr("100.64.0.5"), netip.Addr{})
	h3.SeedPanel("panel.example.com")
	if h3.state.Load().panel != "panel.example.com" || h3.state.Load().ready {
		t.Error("seed")
	}

}

func TestRuntimeSetPanel(t *testing.T) {
	r := &Runtime{}
	nd := &Node{DNS: NewDNSHandler(netip.MustParseAddr("100.64.0.5"), netip.Addr{})}
	inv := Inventory{Panel: &struct {
		Host       string `json:"host"`
		PrivateDNS bool   `json:"private_dns"`
	}{Host: "Panel.example.com", PrivateDNS: true}}
	chk := func(host string, ready bool) {
		t.Helper()
		if s := nd.DNS.state.Load(); s.panel != host || s.ready != ready {
			t.Fatalf("want %s %v, got %s %v", host, ready, s.panel, s.ready)
		}
	}
	r.setPanel(nd, inv, []string{})
	chk("panel.example.com", false)
	r.setPanel(nd, inv, []string{"panel.example.com"})
	chk("panel.example.com", true)
	inv.Panel.PrivateDNS = false
	r.setPanel(nd, inv, []string{"panel.example.com"})
	chk("panel.example.com", false)
	r.setPanel(nd, Inventory{}, nil)
	chk("panel.example.com", false)
}

// The panel answer follows the handoff: stackr out of reach means not ready.
func TestTickHandoffFailureMakesPanelNotReady(t *testing.T) {
	p := &postRec{delStack: delStack{memBox: newMemBox()}, herr: errors.New("down")}
	nd := &Node{DNS: NewDNSHandler(netip.MustParseAddr("100.64.0.5"), netip.Addr{})}
	nd.DNS.SetPanel("panel.example.com", true)
	r := &Runtime{St: p, Warn: newWarner(p), Log: quietLog, node: nd}
	r.Tick(context.Background())
	if s := nd.DNS.state.Load(); s.ready || s.panel != "panel.example.com" {
		t.Fatalf("state %+v", s)
	}
	// a node that does not serve has no handler: no panic
	r.node = &Node{}
	r.Tick(context.Background())
}

// A node that closes takes its tsnet directory with it, and two directories never share a name.
func TestNodeCloseRemovesItsDirectory(t *testing.T) {
	t.Setenv("TS_DIR", t.TempDir())
	a, b := nodeDir(), nodeDir()
	if a == b {
		t.Fatal("same directory twice")
	}
	if err := os.MkdirAll(a, 0o700); err != nil {
		t.Fatal(err)
	}
	n := newNode(Settings{Mode: modeTailscale, DeviceName: "d"}, NewSealedStore(newMemBox(), time.Hour), "", a, quietLog)
	n.Close()
	if _, err := os.Stat(a); !os.IsNotExist(err) {
		t.Fatalf("the directory stayed: %v", err)
	}
}

// A held name answers the types that say where it is (HTTPS, SVCB, CNAME, ANY) itself, empty, and never asks upstream.
func TestHeldNameAnswersAddressTypesLocally(t *testing.T) {
	var asked atomic.Int32
	up := startDNS(t, dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		asked.Add(1)
		m := new(dns.Msg)
		m.SetReply(r)
		m.Answer = append(m.Answer, &dns.TXT{Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeTXT, Class: dns.ClassINET}, Txt: []string{"upstream"}})
		_ = w.WriteMsg(m)
	}))
	h := NewDNSHandler(netip.MustParseAddr("100.64.0.5"), netip.Addr{})
	h.SetUpstream(up)
	h.SetHosts([]string{"wiki.example.com"})
	addr := startDNS(t, h)
	for _, typ := range []uint16{dns.TypeHTTPS, dns.TypeSVCB, dns.TypeCNAME, dns.TypeANY, dns.TypeCAA, dns.TypeMX, dns.TypeTXT, dns.TypeDNAME} {
		r, _, err := (&dns.Client{Timeout: 2 * time.Second}).Exchange(new(dns.Msg).SetQuestion("wiki.example.com.", typ), addr)
		if err != nil || r.Rcode != dns.RcodeSuccess || len(r.Answer) != 0 {
			t.Errorf("type %d: %v %v", typ, r, err)
		}
	}
	if n := asked.Load(); n != 0 {
		t.Errorf("upstream asked %d times", n)
	}
}

func TestPanelPreflightNeedsExactTLSNamePathAndResponse(t *testing.T) {
	const path = "/.well-known/stackr-panel-preflight/prepared"
	_, forwarder := proxyTLS(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && r.Host == "example.com" && r.URL.Path == path {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	node := Node{IP4: netip.MustParseAddr("100.64.0.9"), Fwd: forwarder}
	p := PanelProbe{Host: "example.com", Path: path, Listener: forwarder.Target()}
	if !(node.probePanel(t.Context(), &p)) {
		t.Fatal("a verified panel readiness response failed")
	}
	for _, bad := range []PanelProbe{
		{Host: "wrong.example.com", Path: path, Listener: p.Listener},
		{Host: p.Host, Path: path + "-different", Listener: p.Listener},
		{Host: p.Host, Path: path, Listener: "127.0.0.1:9"},
	} {
		if node.probePanel(t.Context(), &bad) {
			t.Fatalf("accepted the wrong TLS name, path or listener: %+v", bad)
		}
	}
	inventory := Inventory{PanelPreflight: &p}
	if len(inventory.Hosts()) != 0 || len(inventory.ProbeHosts()) != 0 || len(inventory.Named()) != 0 {
		t.Fatal("preflight entered the inventory for DNS or application probes")
	}
}
