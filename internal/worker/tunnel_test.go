package worker

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// tunnelRig is a worker handler on a plain listener (the mTLS part is the
// listener's, tested in the workerclient package) with the tunnel seam set.
type tunnelRig struct {
	s     *Server
	addr  string
	dials atomic.Int32
	seen  []string // names the resolver was asked for
	mu    sync.Mutex
}

func newTunnelRig(t *testing.T, resolve []netip.Addr, to string) *tunnelRig {
	t.Helper()
	r := &tunnelRig{}
	r.s = New(Config{StateDir: t.TempDir(), Tunnel: TunnelConfig{
		Resolve: func(_ context.Context, host string) ([]netip.Addr, error) {
			r.mu.Lock()
			r.seen = append(r.seen, host)
			r.mu.Unlock()
			return resolve, nil
		},
		Dial: func(ctx context.Context, _ netip.AddrPort) (net.Conn, error) {
			r.dials.Add(1)
			return (&net.Dialer{}).DialContext(ctx, "tcp", to)
		},
	}})
	ts := httptest.NewServer(r.s.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(r.s.Stop)
	r.addr = ts.Listener.Addr().String()
	return r
}

// connect sends a CONNECT and reads the answer.
func (r *tunnelRig) connect(t *testing.T, authority string) (*http.Response, net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("tcp", r.addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_, _ = io.WriteString(c, "CONNECT "+authority+" HTTP/1.1\r\nHost: "+authority+"\r\n\r\n")
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	return resp, c, br
}

func TestTunnelAllowList(t *testing.T) {
	pub := []netip.Addr{netip.MustParseAddr("8.8.4.4")}
	priv := netip.MustParseAddr("10.0.0.5")
	cases := []struct {
		name, authority string
		resolve         []netip.Addr
		ok              bool
	}{
		{"wrong host", "evil.example.com:443", pub, false},
		{"wrong port", "api.namecheap.com:80", pub, false},
		{"no port", "api.namecheap.com", pub, false},
		{"ipv4 literal", "8.8.4.4:443", pub, false},
		{"ipv6 literal", "[2001:4860::1]:443", pub, false},
		{"private", "api.namecheap.com:443", []netip.Addr{priv}, false},
		{"loopback", "api.namecheap.com:443", []netip.Addr{netip.MustParseAddr("127.0.0.1")}, false},
		{"cgnat", "api.cloudflare.com:443", []netip.Addr{netip.MustParseAddr("100.64.0.9")}, false},
		{"public and private", "api.namecheap.com:443", append([]netip.Addr{pub[0]}, priv), false},
		{"subdomain", "x.api.namecheap.com:443", pub, false},
		{"suffix trick", "api.namecheap.com.evil.com:443", pub, false},
		{"namecheap", "api.namecheap.com:443", pub, true},
		{"cloudflare", "api.cloudflare.com:443", pub, true},
		{"trailing dot", "api.namecheap.com.:443", pub, true},
		{"upper case", "API.Cloudflare.COM:443", pub, true},
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newTunnelRig(t, tc.resolve, ln.Addr().String())
			resp, _, _ := r.connect(t, tc.authority)
			if resp.Header.Get(TunnelHeader) == "" {
				t.Fatal("answer lacks the tunnel header")
			}
			if tc.ok {
				if resp.StatusCode != 200 {
					t.Fatalf("status %d", resp.StatusCode)
				}
				if len(r.seen) != 1 || strings.ToLower(r.seen[0]) != r.seen[0] || strings.HasSuffix(r.seen[0], ".") {
					t.Fatalf("resolved %v", r.seen)
				}
				return
			}
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("status %d", resp.StatusCode)
			}
			if r.dials.Load() != 0 {
				t.Fatal("dialled a refused target")
			}
		})
	}
}

// recConn records what crosses it.
type recConn struct {
	net.Conn
	mu  sync.Mutex
	buf []byte
}

func (c *recConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.mu.Lock()
	c.buf = append(c.buf, p[:n]...)
	c.mu.Unlock()
	return n, err
}

func (c *recConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	c.buf = append(c.buf, p...)
	c.mu.Unlock()
	return c.Conn.Write(p)
}

func TestTunnelCarriesOnlyCiphertext(t *testing.T) {
	var gotAuth atomic.Value
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		_, _ = io.WriteString(w, "answer-body-xyz")
	}))
	defer api.Close()
	var rec *recConn
	var recMu sync.Mutex
	s := New(Config{StateDir: t.TempDir(), Tunnel: TunnelConfig{
		Resolve: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
		},
		Dial: func(ctx context.Context, _ netip.AddrPort) (net.Conn, error) {
			c, err := (&net.Dialer{}).DialContext(ctx, "tcp", api.Listener.Addr().String())
			recMu.Lock()
			rec = &recConn{Conn: c}
			recMu.Unlock()
			return rec, err
		},
	}})
	defer s.Stop()
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	r := &tunnelRig{addr: ts.Listener.Addr().String()}
	resp, c, br := r.connect(t, "api.namecheap.com:443")
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	pool := x509.NewCertPool()
	pool.AddCert(api.Certificate())
	tc := tls.Client(&bufConn{Conn: c, r: br}, &tls.Config{RootCAs: pool, ServerName: "example.com"})
	hc := &http.Client{Transport: &http.Transport{DialTLSContext: func(context.Context, string, string) (net.Conn, error) { return tc, nil }}}
	req, _ := http.NewRequest("GET", "https://api.namecheap.com/xml?marker=path-marker-abc", nil)
	req.Header.Set("Authorization", "Bearer secret-token-123")
	res, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	if string(b) != "answer-body-xyz" || gotAuth.Load() != "Bearer secret-token-123" {
		t.Fatalf("body %q auth %v", b, gotAuth.Load())
	}
	recMu.Lock()
	defer recMu.Unlock()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	for _, plain := range []string{"secret-token-123", "path-marker-abc", "answer-body-xyz", "GET "} {
		if strings.Contains(string(rec.buf), plain) {
			t.Fatalf("the agent saw %q in the clear", plain)
		}
	}
	if len(rec.buf) == 0 {
		t.Fatal("nothing crossed")
	}
}

// bufConn reads what the answer's reader already holds first.
type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufConn) Read(p []byte) (int, error) { return c.r.Read(p) }

func TestTunnelEnds(t *testing.T) {
	echo, _ := net.Listen("tcp", "127.0.0.1:0")
	defer func() { _ = echo.Close() }()
	closed := make(chan struct{}, 4)
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); _ = c.Close(); closed <- struct{}{} }()
		}
	}()
	pub := []netip.Addr{netip.MustParseAddr("8.8.8.8")}

	t.Run("client closes, upstream closes", func(t *testing.T) {
		r := newTunnelRig(t, pub, echo.Addr().String())
		_, c, br := r.connect(t, "api.namecheap.com:443")
		_, _ = io.WriteString(c, "hi")
		buf := make([]byte, 2)
		if _, err := io.ReadFull(br, buf); err != nil || string(buf) != "hi" {
			t.Fatalf("%q %v", buf, err)
		}
		_ = c.Close()
		select {
		case <-closed:
		case <-time.After(3 * time.Second):
			t.Fatal("the upstream conn stayed open")
		}
	})
	t.Run("upstream closes, client sees the end", func(t *testing.T) {
		dead, _ := net.Listen("tcp", "127.0.0.1:0")
		defer func() { _ = dead.Close() }()
		go func() {
			c, _ := dead.Accept()
			_ = c.Close()
		}()
		r := newTunnelRig(t, pub, dead.Addr().String())
		_, c, br := r.connect(t, "api.namecheap.com:443")
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, err := br.ReadByte(); err == nil || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("want EOF, got %v", err)
		}
	})
	t.Run("server stop ends the tunnel", func(t *testing.T) {
		r := newTunnelRig(t, pub, echo.Addr().String())
		_, c, br := r.connect(t, "api.namecheap.com:443")
		_, _ = io.WriteString(c, "x")
		_, _ = br.ReadByte()
		r.s.Stop()
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, err := br.ReadByte(); err != io.EOF {
			t.Fatalf("want EOF, got %v", err)
		}
	})
	t.Run("unreachable upstream", func(t *testing.T) {
		l, _ := net.Listen("tcp", "127.0.0.1:0")
		addr := l.Addr().String()
		_ = l.Close()
		r := newTunnelRig(t, pub, addr)
		resp, _, _ := r.connect(t, "api.namecheap.com:443")
		if resp.StatusCode != http.StatusBadGateway || resp.Header.Get(TunnelHeader) == "" {
			t.Fatalf("status %d", resp.StatusCode)
		}
	})
}

func TestPublicIPRoute(t *testing.T) {
	for want, look := range map[string]func(context.Context) (netip.Addr, error){
		"8.8.4.4": func(context.Context) (netip.Addr, error) { return netip.MustParseAddr("8.8.4.4"), nil },
		"":        func(context.Context) (netip.Addr, error) { return netip.Addr{}, errors.New("disagree") },
	} {
		s := New(Config{StateDir: t.TempDir(), PublicIP: look})
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest("POST", PublicIPRoute, nil))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ip":"`+want+`"`) {
			t.Fatalf("want %q: %d %s", want, rec.Code, rec.Body)
		}
		s.Stop()
	}
}

func TestFactsSayTunnel(t *testing.T) {
	s := New(Config{StateDir: t.TempDir()})
	defer s.Stop()
	if !s.Facts(context.Background()).Tunnel {
		t.Fatal("facts do not say tunnel")
	}
}
