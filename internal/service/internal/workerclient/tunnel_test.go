package workerclient

import (
	"context"
	"crypto/sha256"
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
	"time"

	"github.com/FyrmForge/stackr/internal/clusterca"
	"github.com/FyrmForge/stackr/internal/worker"
)

// outRig is the provider (outbound) tunnel's rig; tunRig below is the
// container tunnel's.
type outRig struct {
	ca     *clusterca.CA
	srv    *httptest.Server
	client *Client
	node   tls.Certificate
	ctl    tls.Certificate
}

// newOutRig is a real worker listener, mTLS as cmd/stackrd builds it, with
// the tunnel seam: resolve says what the API host resolves to, dial where it
// really goes.
func newOutRig(t *testing.T, resolve func(context.Context, string) ([]netip.Addr, error), to string) *outRig {
	t.Helper()
	ca, err := clusterca.NewCA(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	r := &outRig{ca: ca, node: cert(t, ca, "w1"), ctl: cert(t, ca, "")}
	s := worker.New(worker.Config{StateDir: t.TempDir(), Tunnel: worker.TunnelConfig{
		Resolve: resolve,
		Dial: func(ctx context.Context, _ netip.AddrPort) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", to)
		},
	}, PublicIP: func(context.Context) (netip.Addr, error) { return netip.MustParseAddr("8.8.4.4"), nil }})
	t.Cleanup(s.Stop)
	r.srv = httptest.NewUnstartedServer(s.Handler())
	r.srv.TLS = clusterca.ServerConfig(clusterca.StaticRoots(ca.Cert), r.node, nil)
	r.srv.StartTLS()
	t.Cleanup(r.srv.Close)
	r.client = r.clientWith(r.ctl)
	return r
}

func (r *outRig) clientWith(c tls.Certificate) *Client {
	return New(r.srv.Listener.Addr().String(), clusterca.ClientConfig(clusterca.StaticRoots(r.ca.Cert), c, "", nil))
}

func public(context.Context, string) ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
}

// get does an HTTPS GET to the API host over conn and returns the body.
func get(t *testing.T, conn net.Conn, pool *x509.CertPool) string {
	t.Helper()
	tc := tls.Client(conn, &tls.Config{RootCAs: pool, ServerName: "example.com"})
	hc := &http.Client{Transport: &http.Transport{DialTLSContext: func(context.Context, string, string) (net.Conn, error) { return tc, nil }}}
	req, _ := http.NewRequest("GET", "https://api.namecheap.com/x", nil)
	req.Header.Set("Authorization", "Bearer secret-123")
	res, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	return string(b)
}

func TestDialThroughFullTunnel(t *testing.T) {
	var auth string
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_, _ = io.WriteString(w, "hello")
	}))
	defer api.Close()
	r := newOutRig(t, public, api.Listener.Addr().String())
	var seen *x509.Certificate
	r.client.Seen = func(c *x509.Certificate) { seen = c }
	conn, err := r.client.DialThrough(context.Background(), "tcp", "api.namecheap.com:443")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	pool := x509.NewCertPool()
	pool.AddCert(api.Certificate())
	if got := get(t, conn, pool); got != "hello" || auth != "Bearer secret-123" {
		t.Fatalf("%q %q", got, auth)
	}
	if seen == nil {
		t.Fatal("Seen not called")
	}
	// The target's certificate is checked by the caller: a pool without it fails.
	conn2, err := r.client.DialThrough(context.Background(), "tcp", "api.namecheap.com:443")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn2.Close() }()
	tc := tls.Client(conn2, &tls.Config{RootCAs: x509.NewCertPool(), ServerName: "api.namecheap.com"})
	if err := tc.Handshake(); err == nil {
		t.Fatal("an untrusted API certificate was accepted")
	}
}

func TestDialThroughRefused(t *testing.T) {
	r := newOutRig(t, public, "127.0.0.1:1")
	if _, err := r.client.DialThrough(context.Background(), "tcp", "evil.example.com:443"); !errors.Is(err, ErrTunnelRefused) {
		t.Fatalf("host: %v", err)
	}
	if _, err := r.client.DialThrough(context.Background(), "tcp", "api.namecheap.com:22"); !errors.Is(err, ErrTunnelRefused) {
		t.Fatalf("port: %v", err)
	}
	// The node cannot reach the target at all.
	if _, err := r.client.DialThrough(context.Background(), "tcp", "api.namecheap.com:443"); !errors.Is(err, ErrNodeUnreachable) {
		t.Fatalf("dead target: %v", err)
	}
}

// Only the controller's certificate gets in: another node's does not, and
// neither does one from another CA.
func TestDialThroughOnlyController(t *testing.T) {
	r := newOutRig(t, public, "127.0.0.1:1")
	other, _ := clusterca.NewCA(time.Now())
	for name, c := range map[string]tls.Certificate{
		"another node": cert(t, r.ca, "w2"),
		"another CA":   cert(t, other, ""),
	} {
		cl := r.clientWith(c)
		conn, err := cl.DialThrough(context.Background(), "tcp", "api.namecheap.com:443")
		if err == nil {
			_ = conn.Close()
			t.Fatalf("%s got a tunnel", name)
		}
		if _, err := cl.PublicIP(context.Background()); err == nil {
			t.Fatalf("%s reached the node", name)
		}
	}
}

func TestDialThroughOldAgent(t *testing.T) {
	// An older agent hands a CONNECT to Docker: some answer, no tunnel header.
	for _, code := range []int{404, 200, 400} {
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(worker.VersionHeader, "1")
			w.WriteHeader(code)
		}))
		c := New(ts.Listener.Addr().String(), ts.Client().Transport.(*http.Transport).TLSClientConfig)
		if _, err := c.DialThrough(context.Background(), "tcp", "api.namecheap.com:443"); !errors.Is(err, ErrAgentTooOld) {
			t.Fatalf("status %d: %v", code, err)
		}
		if _, err := c.PublicIP(context.Background()); code == 404 && !IsNotFound(err) {
			t.Fatalf("public ip on an old agent: %v", err)
		}
		ts.Close()
	}
	// An agent with only the container tunnel refuses any host: the tunnel
	// header without the outbound one is still too old.
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(worker.TunnelHeader, "1")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer ts.Close()
	c := New(ts.Listener.Addr().String(), ts.Client().Transport.(*http.Transport).TLSClientConfig)
	if _, err := c.DialThrough(context.Background(), "tcp", "api.namecheap.com:443"); !errors.Is(err, ErrAgentTooOld) {
		t.Fatalf("container-only agent: %v", err)
	}
}

func TestDialThroughNodeOffline(t *testing.T) {
	r := newOutRig(t, public, "127.0.0.1:1")
	r.srv.Close()
	if _, err := r.client.DialThrough(context.Background(), "tcp", "api.namecheap.com:443"); !errors.Is(err, ErrNodeUnreachable) {
		t.Fatalf("%v", err)
	}
}

func TestDialThroughContext(t *testing.T) {
	var once sync.Once
	started := make(chan struct{})
	r := newOutRig(t, func(ctx context.Context, _ string) ([]netip.Addr, error) {
		once.Do(func() { close(started) })
		<-ctx.Done()
		return nil, ctx.Err()
	}, "127.0.0.1:1")
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := r.client.DialThrough(ctx, "tcp", "api.namecheap.com:443")
		errc <- err
	}()
	<-started
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("%v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not end the dial")
	}
	// A deadline does too.
	dctx, dcancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer dcancel()
	if _, err := r.client.DialThrough(dctx, "tcp", "api.namecheap.com:443"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline: %v", err)
	}
}

func TestPublicIPCall(t *testing.T) {
	r := newOutRig(t, public, "127.0.0.1:1")
	ip, err := r.client.PublicIP(context.Background())
	if err != nil || ip != "8.8.4.4" || strings.Contains(ip, " ") {
		t.Fatalf("%q %v", ip, err)
	}
}

var (
	idTile = strings.Repeat("a", 64)
	idSys  = strings.Repeat("b", 64)
	idConn = strings.Repeat("c", 64)
	idStop = strings.Repeat("d", 64)
	idSlow = strings.Repeat("e", 64)
	idBad  = strings.Repeat("f", 64)
)

func cert(t *testing.T, ca *clusterca.CA, node string) tls.Certificate {
	t.Helper()
	key, _ := clusterca.NewKey()
	csr, _ := clusterca.NewCSR(key)
	var iss clusterca.Issued
	var err error
	if node == "" {
		iss, err = ca.IssueController(csr, time.Now())
	} else {
		iss, err = ca.IssueNode(csr, node, time.Now())
	}
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := clusterca.KeyPEM(key)
	c, err := tls.X509KeyPair(iss.CertPEM, kb)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

type tunRig struct {
	ca        *clusterca.CA
	s         *worker.Server
	srv       *httptest.Server
	client    *Client
	container net.Listener // where every good dial really goes
	dials     atomic.Int32
	dockerCtx chan struct{} // closed when the docker call of idSlow was cancelled
	stall     time.Duration // the node's stall limit and tick, 0 = its defaults
	tick      time.Duration
	maxWrite  atomic.Int64
	delay     func(netip.AddrPort) time.Duration // a good dial takes this long
	closed    chan struct{}                      // gets a value when the node closes a dialled container conn
}

// closeConn tells the rig when the node closes it.
type closeConn struct {
	net.Conn
	closed   chan struct{}
	maxWrite *atomic.Int64 // the biggest single Write the node made to the container
}

func (c *closeConn) Write(p []byte) (int, error) {
	if n := int64(len(p)); n > c.maxWrite.Load() {
		c.maxWrite.Store(n)
	}
	return c.Conn.Write(p)
}

func (c *closeConn) CloseWrite() error { return c.Conn.(*net.TCPConn).CloseWrite() }

func (c *closeConn) Close() error {
	select {
	case c.closed <- struct{}{}:
	default:
	}
	return c.Conn.Close()
}

func newTunRig(t *testing.T, lim ...time.Duration) *tunRig {
	t.Helper()
	ca, err := clusterca.NewCA(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	r := &tunRig{ca: ca, dockerCtx: make(chan struct{}), closed: make(chan struct{}, 1)}
	if len(lim) == 2 {
		r.stall, r.tick = lim[0], lim[1]
	}
	if r.container, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.container.Close() })

	dir, _ := os.MkdirTemp("", "wc")
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, _ := net.Listen("unix", sock)
	d := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		id := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, "/containers/"), "/json")
		labels := map[string]string{"stackr.tile": "t1"}
		running := true
		switch id {
		case idSys:
			labels["stackr.system"] = "panel"
		case idConn:
			labels["stackr.connector"] = "x"
		case idStop:
			running = false
		case idBad: // dockerd in trouble
			w.WriteHeader(http.StatusInternalServerError)
			return
		case idSlow:
			<-req.Context().Done()
			once.Do(func() { close(r.dockerCtx) })
			return
		case idTile:
		default:
			http.NotFound(w, req)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id": id, "State": map[string]any{"Running": running}, "Config": map[string]any{"Labels": labels},
			"NetworkSettings": map[string]any{"Networks": map[string]any{"n": map[string]string{"IPAddress": "10.1.2.3"}}},
		})
	})}
	go func() { _ = d.Serve(ln) }()
	t.Cleanup(func() { _ = d.Close() })

	r.s = worker.New(worker.Config{StateDir: t.TempDir(), DockerSock: sock, Tunnel: worker.TunnelConfig{Stall: r.stall, StallTick: r.tick,
		Dial: func(ctx context.Context, ap netip.AddrPort) (net.Conn, error) {
			r.dials.Add(1)
			if ap.Port() == 1 { // a dead port
				return nil, errors.New("refused")
			}
			if r.delay != nil {
				select {
				case <-time.After(r.delay(ap)):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			c, err := (&net.Dialer{}).DialContext(ctx, "tcp", r.container.Addr().String())
			if err != nil {
				return nil, err
			}
			return &closeConn{c, r.closed, &r.maxWrite}, nil
		},
	}})
	t.Cleanup(r.s.Stop)
	r.srv = httptest.NewUnstartedServer(r.s.Handler())
	r.srv.TLS = clusterca.ServerConfig(clusterca.StaticRoots(ca.Cert), cert(t, ca, "w1"), nil)
	r.srv.StartTLS()
	t.Cleanup(r.srv.Close)
	r.client = r.clientWith(cert(t, ca, ""))
	return r
}

func (r *tunRig) clientWith(c tls.Certificate) *Client {
	return New(r.srv.Listener.Addr().String(), clusterca.ClientConfig(clusterca.StaticRoots(r.ca.Cert), c, "", nil))
}

// open dials the tile container and accepts the container's end.
func (r *tunRig) open(t *testing.T) (panel, container net.Conn) {
	t.Helper()
	panel, err := r.client.DialContainer(context.Background(), idTile, 5432)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = panel.Close() })
	container, err = r.container.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = container.Close() })
	return panel, container
}

func wantEnd(t *testing.T, c net.Conn, what string) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("%s: conn not closed: %v", what, err)
	}
}

type halfCloser interface{ CloseWrite() error }

func TestDialContainerStream(t *testing.T) {
	r := newTunRig(t)
	var seen *x509.Certificate
	r.client.Seen = func(c *x509.Certificate) { seen = c }
	panel, ctr := r.open(t)
	if seen == nil {
		t.Fatal("Seen not called")
	}
	if _, ok := panel.(halfCloser); !ok {
		t.Fatal("no CloseWrite")
	}
	for _, c := range []struct {
		name     string
		from, to net.Conn
	}{{"panel to container", panel, ctr}, {"container to panel", ctr, panel}} {
		go func() { _, _ = io.WriteString(c.from, "hello") }()
		b := make([]byte, 5)
		if _, err := io.ReadFull(c.to, b); err != nil || string(b) != "hello" {
			t.Fatalf("%s: %q %v", c.name, b, err)
		}
	}
}

// A server that answers only after it saw the end of the request, with a
// reply far bigger than any buffer: the half-close must reach it, and the
// answer must still come back whole.
func TestDialContainerHalfClose(t *testing.T) {
	r := newTunRig(t)
	panel, ctr := r.open(t)
	reply := make([]byte, 6<<20)
	for i := range reply {
		reply[i] = byte(i * 7)
	}
	want := sha256.Sum256(reply)
	go func() {
		q, _ := io.ReadAll(ctr) // returns on the half-close only
		if string(q) != "query" {
			_ = ctr.Close()
			return
		}
		_, _ = ctr.Write(reply)
		_ = ctr.(*net.TCPConn).CloseWrite()
	}()
	_, _ = io.WriteString(panel, "query")
	if err := panel.(halfCloser).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	n, err := io.Copy(h, panel)
	if err != nil || int(n) != len(reply) || [32]byte(h.Sum(nil)) != want {
		t.Fatalf("got %d bytes, %v", n, err)
	}
}

// The other direction: the container ends its side first, the panel's bytes still arrive.
func TestDialContainerHalfCloseFromContainer(t *testing.T) {
	r := newTunRig(t)
	panel, ctr := r.open(t)
	_ = ctr.(*net.TCPConn).CloseWrite()
	if b, err := io.ReadAll(panel); err != nil || len(b) != 0 {
		t.Fatalf("%q %v", b, err)
	}
	big := make([]byte, 3<<20)
	go func() { _, _ = panel.Write(big); _ = panel.(halfCloser).CloseWrite() }()
	n, err := io.Copy(io.Discard, ctr)
	if err != nil || int(n) != len(big) {
		t.Fatalf("%d %v", n, err)
	}
}

func TestDialContainerErrors(t *testing.T) {
	r := newTunRig(t)
	for _, c := range []struct {
		name string
		id   string
		port int
		want error
	}{
		{"system", idSys, 80, ErrTunnelRefused},
		{"connector", idConn, 80, ErrTunnelRefused},
		{"a name", "web", 80, ErrTunnelRefused},
		{"port 0", idTile, 0, ErrTunnelRefused},
		{"port 65536", idTile, 65536, ErrTunnelRefused},
		{"unknown", strings.Repeat("9", 64), 80, ErrContainerNotRunning},
		{"stopped", idStop, 80, ErrContainerNotRunning},
		{"dead port", idTile, 1, ErrContainerUnreachable},
		{"docker fails", idBad, 80, ErrAgentFailed},
	} {
		before := r.dials.Load()
		conn, err := r.client.DialContainer(context.Background(), c.id, c.port)
		if !errors.Is(err, c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
		if conn != nil {
			_ = conn.Close()
		}
		if got := r.dials.Load() - before; (c.want != ErrContainerUnreachable) != (got == 0) {
			t.Errorf("%s: %d dials", c.name, got)
		}
	}
}

func TestDialContainerOldAgent(t *testing.T) {
	// An older agent hands a CONNECT to Docker: some answer, no tunnel header.
	for _, code := range []int{404, 200, 400, 502} {
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(worker.VersionHeader, "1")
			w.WriteHeader(code)
		}))
		c := New(ts.Listener.Addr().String(), ts.Client().Transport.(*http.Transport).TLSClientConfig)
		if _, err := c.DialContainer(context.Background(), idTile, 80); !errors.Is(err, ErrAgentTooOld) {
			t.Fatalf("status %d: %v", code, err)
		}
		ts.Close()
	}
}

func TestDialContainerNodeOffline(t *testing.T) {
	r := newTunRig(t)
	r.srv.Close()
	if _, err := r.client.DialContainer(context.Background(), idTile, 80); !errors.Is(err, ErrNodeUnreachable) {
		t.Fatalf("%v", err)
	}
}

// Only the controller's certificate gets in: another node's does not, and
// neither does one from another CA; and the client verifies the node.
func TestDialContainerOnlyController(t *testing.T) {
	r := newTunRig(t)
	other, _ := clusterca.NewCA(time.Now())
	for name, c := range map[string]tls.Certificate{
		"another node": cert(t, r.ca, "w2"),
		"another CA":   cert(t, other, ""),
	} {
		conn, err := r.clientWith(c).DialContainer(context.Background(), idTile, 80)
		if err == nil {
			_ = conn.Close()
			t.Fatalf("%s got a tunnel", name)
		}
	}
	wrong := New(r.srv.Listener.Addr().String(), clusterca.ClientConfig(clusterca.StaticRoots(other.Cert), cert(t, other, ""), "", nil))
	if conn, err := wrong.DialContainer(context.Background(), idTile, 80); err == nil {
		_ = conn.Close()
		t.Fatal("a node of another CA was trusted")
	}
}

func TestDialContainerContext(t *testing.T) {
	r := newTunRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := r.client.DialContainer(ctx, idSlow, 80) // docker never answers
		errc <- err
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("%v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not end the dial")
	}
	select {
	case <-r.dockerCtx: // the worker side stopped too
	case <-time.After(3 * time.Second):
		t.Fatal("the node kept working for a caller that left")
	}
	dctx, dcancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer dcancel()
	if _, err := r.client.DialContainer(dctx, idSlow, 80); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline: %v", err)
	}
}

// ctx bounds the setup only: cancelling it afterwards leaves the conn alone.
func TestDialContainerCtxAfterSetup(t *testing.T) {
	r := newTunRig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	panel, err := r.client.DialContainer(ctx, idTile, 80)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = panel.Close() }()
	ctr, _ := r.container.Accept()
	defer func() { _ = ctr.Close() }()
	cancel()
	time.Sleep(600 * time.Millisecond) // past the deadline too
	go func() { _, _ = io.WriteString(panel, "still") }()
	b := make([]byte, 5)
	_ = ctr.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(ctr, b); err != nil || string(b) != "still" {
		t.Fatalf("%q %v", b, err)
	}
	// and the other way, with no deadline of ours: the conn must carry none of its own
	_ = panel.SetReadDeadline(time.Time{})
	go func() { time.Sleep(100 * time.Millisecond); _, _ = io.WriteString(ctr, "back") }()
	done := make(chan error, 1)
	go func() { _, err := io.ReadFull(panel, b[:4]); done <- err }()
	select {
	case err := <-done:
		if err != nil || string(b[:4]) != "back" {
			t.Fatalf("%q %v", b[:4], err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no answer")
	}
}

// A banner the server sends right behind the 200, in the same read, is not lost.
func TestDialContainerReadAhead(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _, _ := w.(http.Hijacker).Hijack()
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\n"+worker.TunnelHeader+": 1\r\n\r\nBANNER")
		time.Sleep(time.Second)
		_ = c.Close()
	}))
	defer ts.Close()
	c := New(ts.Listener.Addr().String(), ts.Client().Transport.(*http.Transport).TLSClientConfig)
	conn, err := c.DialContainer(context.Background(), idTile, 80)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	b := make([]byte, 6)
	if _, err := io.ReadFull(conn, b); err != nil || string(b) != "BANNER" {
		t.Fatalf("%q %v", b, err)
	}
}

func TestDialContainerNoLeaks(t *testing.T) {
	t.Run("panel closes", func(t *testing.T) {
		panel, ctr := newTunRig(t).open(t)
		_ = panel.Close()
		wantEnd(t, ctr, "container")
	})
	t.Run("container closes", func(t *testing.T) {
		panel, ctr := newTunRig(t).open(t)
		_ = ctr.Close()
		wantEnd(t, panel, "panel")
	})
	// The panel half-closes and goes away, the container stays silent and
	// ignores the half-close: its conn must still be closed by the node.
	t.Run("half-close then close, silent container", func(t *testing.T) {
		r := newTunRig(t)
		panel, ctr := r.open(t)
		_ = panel.(halfCloser).CloseWrite()
		_ = ctr.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.Copy(io.Discard, ctr); err != nil { // the half-close, as EOF
			t.Fatal(err)
		}
		select { // the container says nothing, the node still has both conns open
		case <-r.closed:
			t.Fatal("closed before the panel left")
		case <-time.After(200 * time.Millisecond):
		}
		_ = panel.Close()
		select {
		case <-r.closed:
		case <-time.After(5 * time.Second):
			t.Fatal("the node kept the container conn open")
		}
	})
	t.Run("node stops", func(t *testing.T) {
		r := newTunRig(t)
		panel, ctr := r.open(t)
		r.s.Stop()
		wantEnd(t, panel, "panel")
		wantEnd(t, ctr, "container")
	})
}

// Uploads reach the container in TLS-record sized writes (16 KB is the most a
// TLS Read gives), not the 4 KB of a bufio buffer; the same goes for what the
// panel reads. The MB/s is logged for comparison.
func TestDialContainerWriteSizes(t *testing.T) {
	r := newTunRig(t)
	panel, ctr := r.open(t)
	const total = 128 << 20
	start := time.Now()
	go func() {
		buf := make([]byte, 1<<20)
		for n := 0; n < total; n += len(buf) {
			if _, err := panel.Write(buf); err != nil {
				return
			}
		}
		_ = panel.(halfCloser).CloseWrite()
	}()
	if n, err := io.Copy(io.Discard, ctr); err != nil || n != total {
		t.Fatalf("%d %v", n, err)
	}
	t.Logf("upload %.0f MB/s, biggest write %d", total/1e6/time.Since(start).Seconds(), r.maxWrite.Load())
	if w := r.maxWrite.Load(); w <= 4096 || w > 32<<10 {
		t.Fatalf("biggest write %d, want a TLS record (up to 16 KB)", w)
	}
	// the panel side: a Read with a big buffer is not cut to the 4 KB bufio's
	go func() { _, _ = ctr.Write(make([]byte, 8<<20)); _ = ctr.(*net.TCPConn).CloseWrite() }()
	var most, got int
	buf := make([]byte, 64<<10)
	for {
		n, err := panel.Read(buf)
		got += n
		most = max(most, n)
		if err != nil {
			break
		}
	}
	if got != 8<<20 || most <= 4096 {
		t.Fatalf("read %d bytes, biggest read %d", got, most)
	}
}
