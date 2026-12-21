package worker

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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
			if resp.Header.Get(TunnelHeader) == "" || resp.Header.Get(OutboundHeader) == "" {
				t.Fatal("answer lacks the tunnel or outbound header")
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
	if f := s.Facts(context.Background()); !f.Tunnel || !f.Outbound {
		t.Fatal("facts do not say tunnel and outbound")
	}
}

var (
	idTile  = strings.Repeat("a", 64)
	idSys   = strings.Repeat("b", 64)
	idConn  = strings.Repeat("c", 64)
	idStop  = strings.Repeat("d", 64)
	idHost  = strings.Repeat("e", 64)
	idTwo   = strings.Repeat("f", 64)
	idLie   = strings.Repeat("1", 64)
	idPlain = strings.Repeat("2", 64)
)

func ctr(id string, running bool, labels map[string]string, mode string, nets map[string]string) map[string]any {
	ns := map[string]any{}
	for k, v := range nets {
		ns[k] = map[string]string{"IPAddress": v}
	}
	return map[string]any{
		"Id":              id,
		"State":           map[string]any{"Running": running},
		"Config":          map[string]any{"Labels": labels},
		"HostConfig":      map[string]any{"NetworkMode": mode},
		"NetworkSettings": map[string]any{"Networks": ns},
	}
}

var tunnelDockerMu sync.Mutex // guards the maps tunnelDocker serves, a test may change one

// tunnelDocker is a fake Docker socket answering GET /containers/<id>/json.
func tunnelDocker(t *testing.T, cs map[string]map[string]any) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "tn")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /containers/{id}/json", func(w http.ResponseWriter, r *http.Request) {
		tunnelDockerMu.Lock()
		c, ok := cs[r.PathValue("id")]
		tunnelDockerMu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(c)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return sock
}

func tileCtr(id string, running bool, nets map[string]string) map[string]any {
	return ctr(id, running, map[string]string{"stackr.tile": "t1", "stackr.role": "replica"}, "default", nets)
}

type tunRig struct {
	s     *Server
	addr  string
	dials atomic.Int32
	mu    sync.Mutex
	got   []netip.AddrPort
	fail  func(netip.AddrPort) bool          // dial error for these
	hang  func(netip.AddrPort) bool          // dial waits for its ctx
	after func()                             // runs after every good dial
	delay func(netip.AddrPort) time.Duration // a good dial takes this long
	to    string                             // where a good dial really goes
}

func newTunRig(t *testing.T, cs map[string]map[string]any, meshAddr, to string) *tunRig {
	t.Helper()
	r := &tunRig{to: to}
	r.s = New(Config{StateDir: t.TempDir(), DockerSock: tunnelDocker(t, cs), Addr: meshAddr, Tunnel: TunnelConfig{
		Dial: func(ctx context.Context, ap netip.AddrPort) (net.Conn, error) {
			r.dials.Add(1)
			r.mu.Lock()
			r.got = append(r.got, ap)
			r.mu.Unlock()
			if r.fail != nil && r.fail(ap) {
				return nil, net.ErrClosed
			}
			if r.hang != nil && r.hang(ap) {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			if r.delay != nil {
				select {
				case <-time.After(r.delay(ap)):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			c, err := (&net.Dialer{}).DialContext(ctx, "tcp", r.to)
			if err == nil && r.after != nil {
				r.after()
			}
			return c, err
		},
	}})
	ts := httptest.NewUnstartedServer(r.s.Handler())
	ts.Config.ReadHeaderTimeout = 200 * time.Millisecond // a deadline the hijack must not keep
	ts.Start()
	t.Cleanup(ts.Close)
	t.Cleanup(r.s.Stop)
	r.addr = ts.Listener.Addr().String()
	return r
}

func (r *tunRig) connect(t *testing.T, authority string) (*http.Response, net.Conn, *bufio.Reader) {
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

func sink(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()
	return ln.Addr().String()
}

// Authorities net/http lets through to the handler are tested above; these
// are the odd ones, straight at the check.
func TestTunnelTarget(t *testing.T) {
	for _, a := range []string{idTile + ":-1", idTile + ":http", idTile + ":+80", idTile + ": 80", idTile + ":80:80", ":80", "", idTile + ":"} {
		if _, _, ok := tunnelTarget(a); ok {
			t.Errorf("%q accepted", a)
		}
	}
	if id, port, ok := tunnelTarget(idTile + ":80"); id != idTile || port != 80 || !ok {
		t.Errorf("%q %d %v", id, port, ok)
	}
}

func TestTunnelRoute(t *testing.T) {
	good := map[string]string{"net": "10.1.2.3"}
	cs := map[string]map[string]any{
		idTile:  tileCtr(idTile, true, good),
		idPlain: ctr(idPlain, true, map[string]string{"stackr.role": "replica"}, "default", good),
		idSys:   ctr(idSys, true, map[string]string{"stackr.tile": "t1", "stackr.system": "panel"}, "default", good),
		idConn:  ctr(idConn, true, map[string]string{"stackr.tile": "t1", "stackr.connector": "x"}, "default", good),
		idStop:  tileCtr(idStop, false, good),
		idHost:  ctr(idHost, true, map[string]string{"stackr.tile": "t1"}, "host", nil),
		idTwo: tileCtr(idTwo, true, map[string]string{
			"b-net": "10.9.0.2", "a-net": "10.9.0.1", "c-pub": "8.8.8.8", "d-lo": "127.0.0.1", "e-none": "",
		}),
		idLie:                         tileCtr(idTile, true, good), // Docker answers another id
		"web":                         tileCtr(idTile, true, good),
		strings.Repeat("a", 64) + "x": tileCtr(idTile, true, good),
	}
	cases := []struct {
		name, authority string
		code            int
		dialled         []string // in order; nil = nothing dialled
		mesh            string
		fail            string // dial error for this address
	}{
		{"ok", idTile + ":5432", 200, []string{"10.1.2.3:5432"}, "10.0.0.1:9", ""},
		{"not a tile", idPlain + ":80", 403, nil, "", ""},
		{"system", idSys + ":80", 403, nil, "", ""},
		{"connector", idConn + ":80", 403, nil, "", ""},
		{"docker answers another id", idLie + ":80", 403, nil, "", ""},
		{"name", "web:80", 403, nil, "", ""},
		{"short id", strings.Repeat("a", 12) + ":80", 403, nil, "", ""},
		{"prefix", strings.Repeat("a", 63) + ":80", 403, nil, "", ""},
		{"upper case", strings.ToUpper(idTile) + ":80", 403, nil, "", ""},
		{"too long", idTile + "a:80", 403, nil, "", ""},
		{"ipv4", "10.1.2.3:80", 403, nil, "", ""},
		{"loopback", "127.0.0.1:80", 403, nil, "", ""},
		{"ipv6", "[::1]:80", 403, nil, "", ""},
		{"host with dot", "evil.example.com:443", 403, nil, "", ""}, // allowed API hosts are the provider tunnel's
		{"port 0", idTile + ":0", 403, nil, "", ""},
		{"port 65536", idTile + ":65536", 403, nil, "", ""},
		{"port padded", idTile + ":0080", 403, nil, "", ""},
		{"no port", idTile, 403, nil, "", ""},
		{"port 1", idTile + ":1", 200, []string{"10.1.2.3:1"}, "", ""},
		{"port 65535", idTile + ":65535", 200, []string{"10.1.2.3:65535"}, "", ""},
		{"unknown", strings.Repeat("9", 64) + ":80", 404, nil, "", ""},
		{"not running", idStop + ":80", 404, nil, "", ""},
		{"dead port", idTile + ":80", 502, []string{"10.1.2.3:80"}, "", "10.1.2.3:80"},
		{"networks sorted, public and loopback skipped", idTwo + ":80", 200, []string{"10.9.0.1:80"}, "", ""},
		{"falls through to the next network", idTwo + ":80", 200, []string{"10.9.0.1:80", "10.9.0.2:80"}, "", "10.9.0.1:80"},
		{"all networks dead", idTwo + ":80", 502, []string{"10.9.0.1:80", "10.9.0.2:80"}, "", "any"},
		{"host network goes to the mesh host", idHost + ":8080", 200, []string{"10.0.0.1:8080"}, "10.0.0.1:9000", ""},
		{"host network, loopback mesh", idHost + ":8080", 502, nil, "127.0.0.1:9000", ""},
		{"host network, unspecified mesh", idHost + ":8080", 502, nil, "0.0.0.0:9000", ""},
		{"host network, no mesh", idHost + ":8080", 502, nil, "", ""},
	}
	to := sink(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mesh := tc.mesh
			if mesh == "" {
				mesh = "10.0.0.1:9000"
			}
			if tc.name == "host network, no mesh" {
				mesh = ""
			}
			r := newTunRig(t, cs, mesh, to)
			r.fail = func(ap netip.AddrPort) bool { return tc.fail == "any" || ap.String() == tc.fail }
			resp, c, br := r.connect(t, tc.authority)
			if resp.Header.Get(TunnelHeader) == "" {
				t.Fatal("answer lacks the tunnel header")
			}
			if resp.StatusCode != tc.code {
				t.Fatalf("status %d, want %d", resp.StatusCode, tc.code)
			}
			var got []string
			for _, a := range r.got {
				got = append(got, a.String())
			}
			if strings.Join(got, ",") != strings.Join(tc.dialled, ",") {
				t.Fatalf("dialled %v, want %v", got, tc.dialled)
			}
			if tc.code == 200 {
				time.Sleep(400 * time.Millisecond) // silent past the header timeout
				_, _ = io.WriteString(c, "hi")
				b := make([]byte, 2)
				if _, err := io.ReadFull(br, b); err != nil || string(b) != "hi" {
					t.Fatalf("%q %v", b, err)
				}
			}
		})
	}
}

// Bytes sent right behind the CONNECT head, before the 200, reach the container.
func TestTunnelReadAhead(t *testing.T) {
	cs := map[string]map[string]any{idTile: tileCtr(idTile, true, map[string]string{"n": "10.1.2.3"})}
	r := newTunRig(t, cs, "10.0.0.1:9000", sink(t))
	c, err := net.Dial("tcp", r.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	a := idTile + ":80"
	_, _ = io.WriteString(c, "CONNECT "+a+" HTTP/1.1\r\nHost: "+a+"\r\n\r\nEARLY") // one write
	br := bufio.NewReader(c)
	if resp, err := http.ReadResponse(br, nil); err != nil || resp.StatusCode != 200 {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	b := make([]byte, 5) // the sink echoes
	if _, err := io.ReadFull(br, b); err != nil || string(b) != "EARLY" {
		t.Fatalf("%q %v", b, err)
	}
}

// The docker socket answering nothing is a 503 (not a 502, which is the
// container's port), not a hang or a 403.
func TestTunnelDockerDown(t *testing.T) {
	r := newTunRig(t, nil, "10.0.0.1:9", "127.0.0.1:1")
	r.s.cfg.DockerSock = filepath.Join(t.TempDir(), "none.sock")
	resp, _, _ := r.connect(t, idTile+":80")
	if resp.StatusCode != 503 || resp.Header.Get(TunnelHeader) == "" || r.dials.Load() != 0 {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

// pipeRig is a pipe between a panel side and a container side, both ends
// real TCP, the panel's over TLS as on the node. done closes when pipe returns.
type pipeRig struct {
	panel     net.Conn // the panel's end, TLS
	container net.Conn // the container's end
	done      chan struct{}
	cancel    context.CancelFunc
}

func newPipeRig(t *testing.T, lim ...time.Duration) *pipeRig {
	t.Helper()
	ts := httptest.NewTLSServer(nil)
	t.Cleanup(ts.Close)
	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	tl, _ := net.Listen("tcp", "127.0.0.1:0")
	sl := tls.NewListener(tl, ts.TLS)
	cl, _ := net.Listen("tcp", "127.0.0.1:0")
	defer func() { _ = tl.Close(); _ = cl.Close() }()
	type res struct {
		c   net.Conn
		err error
	}
	acc := func(l net.Listener) chan res {
		ch := make(chan res, 1)
		go func() {
			c, err := l.Accept()
			if tc, ok := c.(*tls.Conn); ok && err == nil {
				err = tc.Handshake() // the dial below waits for it
			}
			ch <- res{c, err}
		}()
		return ch
	}
	inCh, ctrCh := acc(sl), acc(cl)
	panel, err := tls.Dial("tcp", tl.Addr().String(), &tls.Config{RootCAs: pool, ServerName: "example.com"})
	if err != nil {
		t.Fatal(err)
	}
	ctrSide, err := net.Dial("tcp", cl.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	in, out := <-inCh, <-ctrCh
	if in.err != nil || out.err != nil {
		t.Fatal(in.err, out.err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &pipeRig{panel: panel, container: ctrSide, done: make(chan struct{}), cancel: cancel}
	t.Cleanup(func() { cancel(); _ = panel.Close(); _ = ctrSide.Close() })
	go func() {
		defer close(p.done)
		if len(lim) == 2 {
			pipeWith(ctx, in.c, bufio.NewReader(in.c), out.c, lim[0], lim[1])
			return
		}
		pipe(ctx, in.c, bufio.NewReader(in.c), out.c)
	}()
	return p
}

func (p *pipeRig) wantDone(t *testing.T, why string) {
	t.Helper()
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		t.Fatalf("pipe did not return: %s", why)
	}
}

func (p *pipeRig) wantClosed(t *testing.T, c net.Conn) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil || os.IsTimeout(err) {
		t.Fatalf("conn not closed: %v", err)
	}
}

func TestPipeEnds(t *testing.T) {
	t.Run("bytes both ways", func(t *testing.T) {
		p := newPipeRig(t)
		_, _ = p.panel.Write([]byte("ping"))
		b := make([]byte, 4)
		if _, err := io.ReadFull(p.container, b); err != nil || string(b) != "ping" {
			t.Fatalf("%q %v", b, err)
		}
		_, _ = p.container.Write([]byte("pong"))
		if _, err := io.ReadFull(p.panel, b); err != nil || string(b) != "pong" {
			t.Fatalf("%q %v", b, err)
		}
	})
	t.Run("panel closes", func(t *testing.T) {
		p := newPipeRig(t)
		_ = p.panel.Close()
		p.wantClosed(t, p.container)
		p.wantDone(t, "panel closed")
	})
	t.Run("container closes", func(t *testing.T) {
		p := newPipeRig(t)
		_ = p.container.Close()
		p.wantClosed(t, p.panel) // the panel sees the end, and ends its own side
		_ = p.panel.Close()
		p.wantDone(t, "container closed")
	})
	t.Run("panel half-close reaches the container, which still answers", func(t *testing.T) {
		p := newPipeRig(t)
		_, _ = p.panel.Write([]byte("q"))
		_ = p.panel.(*tls.Conn).CloseWrite()
		b, err := io.ReadAll(p.container) // EOF only if the half-close came through
		if err != nil || string(b) != "q" {
			t.Fatalf("%q %v", b, err)
		}
		_, _ = p.container.Write([]byte("answer"))
		_ = p.container.(*net.TCPConn).CloseWrite()
		b, err = io.ReadAll(p.panel)
		if err != nil || string(b) != "answer" {
			t.Fatalf("%q %v", b, err)
		}
		p.wantDone(t, "both halves ended")
	})
	t.Run("container half-close, panel keeps writing", func(t *testing.T) {
		p := newPipeRig(t)
		_ = p.container.(*net.TCPConn).CloseWrite()
		if b, err := io.ReadAll(p.panel); err != nil || len(b) != 0 {
			t.Fatalf("%q %v", b, err)
		}
		_, _ = p.panel.Write([]byte("late"))
		b := make([]byte, 4)
		if _, err := io.ReadFull(p.container, b); err != nil || string(b) != "late" {
			t.Fatalf("%q %v", b, err)
		}
		_ = p.panel.Close()
		p.wantDone(t, "panel closed after the container's half-close")
	})
	// The panel half-closes, then closes (or dies) while the container stays
	// silent and ignores the half-close: nobody reads the panel conn any more.
	t.Run("half-close then full close against a silent container", func(t *testing.T) {
		p := newPipeRig(t)
		_ = p.panel.(*tls.Conn).CloseWrite()
		time.Sleep(100 * time.Millisecond) // the pipe has seen the EOF
		_ = p.panel.Close()
		p.wantClosed(t, p.container)
		p.wantDone(t, "panel gone after its half-close")
	})
	t.Run("context ends it", func(t *testing.T) {
		p := newPipeRig(t)
		p.cancel()
		p.wantClosed(t, p.container)
		p.wantClosed(t, p.panel)
		p.wantDone(t, "ctx")
	})
	t.Run("context ends it after a half-close", func(t *testing.T) {
		p := newPipeRig(t)
		_ = p.panel.(*tls.Conn).CloseWrite()
		time.Sleep(100 * time.Millisecond)
		p.cancel()
		p.wantClosed(t, p.container)
		p.wantDone(t, "ctx after half-close")
	})
}

// Fake time: a connection silent for ten minutes, and a paused reader, are not cut.
func TestPipeNoIdleLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		panel, in := net.Pipe()
		out, ctr := net.Pipe()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { pipe(ctx, in, in, out); close(done) }()
		time.Sleep(10 * time.Minute)
		go func() { _, _ = panel.Write([]byte("late")) }()
		b := make([]byte, 4)
		if _, err := io.ReadFull(ctr, b); err != nil || string(b) != "late" {
			t.Fatalf("%q %v", b, err)
		}
		time.Sleep(10 * time.Minute) // the other direction too
		go func() { _, _ = ctr.Write([]byte("back")) }()
		if _, err := io.ReadFull(panel, b); err != nil || string(b) != "back" {
			t.Fatalf("%q %v", b, err)
		}
		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("pipe did not return")
		}
		_ = panel.Close()
		_ = ctr.Close()
	})
}

// The address was given to someone else between the inspect and the dial:
// the answer is 404 and nothing crosses the conn that was dialled.
func TestTunnelAddressMoved(t *testing.T) {
	cs := map[string]map[string]any{idTile: tileCtr(idTile, true, map[string]string{"n": "10.1.2.3"})}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer func() { _ = ln.Close() }()
	got := make(chan []byte, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		b, _ := io.ReadAll(c) // ends when the node closes it
		got <- b
	}()
	r := newTunRig(t, cs, "10.0.0.1:9000", ln.Addr().String())
	r.after = func() {
		tunnelDockerMu.Lock()
		cs[idTile] = tileCtr(idTile, true, map[string]string{"n": "10.5.5.5"})
		tunnelDockerMu.Unlock()
	}
	resp, c, br := r.connect(t, idTile+":80")
	if resp.StatusCode != 404 || resp.Header.Get(TunnelHeader) == "" {
		t.Fatalf("status %d", resp.StatusCode)
	}
	_, _ = io.WriteString(c, "secret") // nothing is relayed to the moved address
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _ = io.Copy(io.Discard, br)
	select {
	case b := <-got:
		if len(b) != 0 {
			t.Fatalf("the container conn got %q", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the dialled conn was not closed")
	}
	// Stopped in between: also 404.
	r.after = func() {
		tunnelDockerMu.Lock()
		cs[idTile] = tileCtr(idTile, false, map[string]string{"n": "10.1.2.3"})
		tunnelDockerMu.Unlock()
	}
	tunnelDockerMu.Lock()
	cs[idTile] = tileCtr(idTile, true, map[string]string{"n": "10.1.2.3"})
	tunnelDockerMu.Unlock()
	if resp, _, _ := r.connect(t, idTile+":80"); resp.StatusCode != 404 {
		t.Fatalf("stopped: status %d", resp.StatusCode)
	}
}

// Each address gets its share of the limit: a first one that hangs does not
// use up the time of the second.
func TestTunnelDialShare(t *testing.T) {
	old := tunnelDialTimeout
	tunnelDialTimeout = 800 * time.Millisecond
	t.Cleanup(func() { tunnelDialTimeout = old })
	cs := map[string]map[string]any{idTile: tileCtr(idTile, true, map[string]string{"a": "10.1.2.3", "b": "10.1.2.4"})}
	r := newTunRig(t, cs, "10.0.0.1:9000", sink(t))
	r.hang = func(ap netip.AddrPort) bool { return ap.Addr().String() == "10.1.2.3" }
	start := time.Now()
	resp, _, _ := r.connect(t, idTile+":80")
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if d := time.Since(start); d < 350*time.Millisecond || d > 790*time.Millisecond {
		t.Fatalf("took %v: the first address should wait its half, 400ms", d)
	}
}

// One docker client for all calls: its conn is reused, and one that dockerd
// closed (a restart) is retried.
func TestTunnelDockerPool(t *testing.T) {
	dir, _ := os.MkdirTemp("", "tn")
	defer func() { _ = os.RemoveAll(dir) }()
	sock := filepath.Join(dir, "d.sock")
	var accepts atomic.Int32
	serve := func() *http.Server {
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(tileCtr(idTile, true, map[string]string{"n": "10.1.2.3"}))
		}), ConnState: func(_ net.Conn, st http.ConnState) {
			if st == http.StateNew {
				accepts.Add(1)
			}
		}}
		go func() { _ = srv.Serve(ln) }()
		return srv
	}
	srv := serve()
	s := New(Config{StateDir: t.TempDir(), DockerSock: sock})
	defer s.Stop()
	for range 3 {
		if _, code := s.inspect(context.Background(), idTile); code != 0 {
			t.Fatalf("code %d", code)
		}
	}
	if n := accepts.Load(); n != 1 {
		t.Fatalf("%d docker conns for 3 calls", n)
	}
	_ = srv.Close() // dockerd restarts: the pooled conn is dead
	_ = os.Remove(sock)
	srv = serve()
	defer func() { _ = srv.Close() }()
	if _, code := s.inspect(context.Background(), idTile); code != 0 {
		t.Fatalf("after a restart: code %d", code)
	}
}

// The time one address did not use goes to the next: the first refuses at
// once, the second answers after more than half of the limit.
func TestTunnelDialShareCarriesOver(t *testing.T) {
	old := tunnelDialTimeout
	tunnelDialTimeout = 800 * time.Millisecond
	t.Cleanup(func() { tunnelDialTimeout = old })
	cs := map[string]map[string]any{idTile: tileCtr(idTile, true, map[string]string{"a": "10.1.2.3", "b": "10.1.2.4"})}
	r := newTunRig(t, cs, "10.0.0.1:9000", sink(t))
	r.fail = func(ap netip.AddrPort) bool { return ap.Addr().String() == "10.1.2.3" }
	r.delay = func(netip.AddrPort) time.Duration { return 600 * time.Millisecond }
	if resp, _, _ := r.connect(t, idTile+":80"); resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
}
