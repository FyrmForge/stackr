package workerclient

import (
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
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/clusterca"
	"github.com/FyrmForge/stackr/internal/worker"
)

type tunRig struct {
	ca     *clusterca.CA
	srv    *httptest.Server
	client *Client
	node   tls.Certificate
	ctl    tls.Certificate
}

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

// newTunRig is a real worker listener, mTLS as cmd/stackrd builds it, with
// the tunnel seam: resolve says what the API host resolves to, dial where it
// really goes.
func newTunRig(t *testing.T, resolve func(context.Context, string) ([]netip.Addr, error), to string) *tunRig {
	t.Helper()
	ca, err := clusterca.NewCA(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	r := &tunRig{ca: ca, node: cert(t, ca, "w1"), ctl: cert(t, ca, "")}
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

func (r *tunRig) clientWith(c tls.Certificate) *Client {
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
	r := newTunRig(t, public, api.Listener.Addr().String())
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
	r := newTunRig(t, public, "127.0.0.1:1")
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
	r := newTunRig(t, public, "127.0.0.1:1")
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
}

func TestDialThroughNodeOffline(t *testing.T) {
	r := newTunRig(t, public, "127.0.0.1:1")
	r.srv.Close()
	if _, err := r.client.DialThrough(context.Background(), "tcp", "api.namecheap.com:443"); !errors.Is(err, ErrNodeUnreachable) {
		t.Fatalf("%v", err)
	}
}

func TestDialThroughContext(t *testing.T) {
	var once sync.Once
	started := make(chan struct{})
	r := newTunRig(t, func(ctx context.Context, _ string) ([]netip.Addr, error) {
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
	r := newTunRig(t, public, "127.0.0.1:1")
	ip, err := r.client.PublicIP(context.Background())
	if err != nil || ip != "8.8.4.4" || strings.Contains(ip, " ") {
		t.Fatalf("%q %v", ip, err)
	}
}
