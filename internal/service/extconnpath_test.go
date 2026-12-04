package service

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/extconn"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

const (
	pathInstall  = "aaaaaaaa-1111-2222-3333-444444444444"
	pathInstall2 = "bbbbbbbb-1111-2222-3333-444444444444"
)

type pathRig struct {
	o     *Orchestrator
	w1    *x509.Certificate // worker w1, the install's node
	w2    *x509.Certificate // worker w2
	token string
}

func newPathRig(t *testing.T) *pathRig {
	t.Helper()
	o, own := renewRig(t) // node w1
	ctx := context.Background()
	must(t, o.store.Nodes.Create(ctx, store.Node{
		ID: "w2", Name: "w2", Slug: "w2", Role: node.Worker, Tags: "[]", RangeCIDR: "10.210.0.0/16", WGAddress: "10.207.255.3",
		WGPublicKey: "wg-w2", Status: node.StatusOnline, CreatedAt: time.Now(),
	}))
	leaf := func(c tlsCert) *x509.Certificate {
		x, err := x509.ParseCertificate(c.Certificate[0])
		must(t, err)
		return x
	}
	r := &pathRig{o: o, w1: leaf(own), w2: leaf(nodeCertAt(t, o, "w2", time.Now()))}
	in, err := o.extconn.Create(ctx, store.ConnectorInstall{ID: pathInstall, Name: "demo", Label: "Demo", Image: "reg/x", Digest: "sha256:aa",
		Manifest: "{}", NodeID: "w1", Port: 8080, MemoryMB: 64, CPULimit: 0.5, Subnet: "10.208.9.8/29"})
	must(t, err)
	r.token = in.Token
	_, err = o.extconn.Create(ctx, store.ConnectorInstall{ID: pathInstall2, Name: "other", Label: "Other", Image: "reg/x", Digest: "sha256:aa",
		Manifest: "{}", NodeID: "w1", Port: 8080, MemoryMB: 64, CPULimit: 0.5, Subnet: "10.208.9.16/29"})
	must(t, err)
	return r
}

type tlsCert = tls.Certificate

// meshRT carries a request to the mesh listener's handler as if over mTLS
// with peer's certificate.
type meshRT struct {
	h    http.Handler
	peer *x509.Certificate
}

func (m meshRT) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	r := req.Clone(req.Context())
	r.RequestURI = req.URL.RequestURI()
	if m.peer != nil {
		r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{m.peer}}
	}
	r.RemoteAddr = "10.207.255.2:5555"
	if r.Body == nil {
		r.Body = http.NoBody
	}
	m.h.ServeHTTP(rec, r)
	return rec.Result(), nil
}

func (r *pathRig) mesh(peer *x509.Certificate, install, source, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, worker.ConnectorAPIPrefix+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+r.token)
	if install != "" {
		req.Header.Set(worker.HeaderInstall, install)
	}
	if source != "" {
		req.Header.Set(worker.HeaderSource, source)
	}
	if peer != nil {
		req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{peer}}
	}
	w := httptest.NewRecorder()
	r.o.meshHandler().ServeHTTP(w, req)
	return w
}

func (r *pathRig) refusals(t *testing.T) []store.SecurityEvent {
	t.Helper()
	evs, err := securitylog.New(r.o.store.SecurityEvents).List(context.Background(), store.SecurityFilter{Action: securitylog.ConnectorRefused})
	must(t, err)
	return evs
}

func TestMeshConnectorAPI(t *testing.T) {
	t.Parallel()
	r := newPathRig(t)
	ctl, err := x509.ParseCertificate(r.o.cluster.cert().Certificate[0])
	must(t, err)

	// the certificate decides who may call at all
	for name, peer := range map[string]*x509.Certificate{"no certificate": nil, "a controller certificate": ctl} {
		if w := r.mesh(peer, pathInstall, "10.208.9.10", "GET", "/v1/storage/keys", ""); w.Code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", name, w.Code)
		}
	}
	revoked := nodeCertAt(t, r.o, "w1", time.Now())
	rl, err := x509.ParseCertificate(revoked.Certificate[0])
	must(t, err)
	must(t, r.o.store.NodeCerts.Create(context.Background(), store.NodeCert{Serial: serialOf(rl), NodeID: "w1", Role: "worker", NotAfter: rl.NotAfter, CreatedAt: time.Now()}))
	must(t, r.o.store.NodeCerts.Revoke(context.Background(), serialOf(rl), time.Now()))
	if w := r.mesh(rl, pathInstall, "10.208.9.10", "GET", "/v1/storage/keys", ""); w.Code != http.StatusForbidden {
		t.Errorf("a revoked certificate: %d, want 403", w.Code)
	}
	if n := len(r.refusals(t)); n != 0 {
		t.Errorf("refused certificates reached the handler: %d log lines", n)
	}

	// malformed headers never reach the handler
	for name, c := range map[string][2]string{
		"no install":  {"", "10.208.9.10"},
		"odd install": {"../x", "10.208.9.10"},
		"no source":   {pathInstall, ""},
		"odd source":  {pathInstall, "not-an-ip"},
	} {
		if w := r.mesh(r.w1, c[0], c[1], "GET", "/v1/storage/keys", ""); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, w.Code)
		}
	}
	if w := r.mesh(r.w1, pathInstall, "10.208.9.10", "GET", "/../v1/x", ""); w.Code == http.StatusOK {
		t.Errorf("a path outside /v1/ was served")
	}

	// the good call: node from the certificate, network from the header
	if w := r.mesh(r.w1, pathInstall, "10.208.9.10", "PUT", "/v1/storage?key=a", "hello"); w.Code != 200 {
		t.Fatalf("put: %d %s", w.Code, w.Body)
	}
	if w := r.mesh(r.w1, pathInstall, "10.208.9.10", "GET", "/v1/storage?key=a", ""); w.Code != 200 || w.Body.String() != "hello" {
		t.Fatalf("get: %d %q", w.Code, w.Body)
	}

	// another node's certificate cannot use this install's token, whatever the headers say
	req := httptest.NewRequest("GET", worker.ConnectorAPIPrefix+"/v1/storage?key=a", nil)
	req.Header.Set("Authorization", "Bearer "+r.token)
	req.Header.Set(worker.HeaderInstall, pathInstall)
	req.Header.Set(worker.HeaderSource, "10.208.9.10")
	req.Header.Set("X-Stackr-Node", "w1")
	req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{r.w2}}
	w := httptest.NewRecorder()
	r.o.meshHandler().ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("a token through another node: %d, want 401", w.Code)
	}

	// a good token from the right node but the wrong network
	w = r.mesh(r.w1, pathInstall2, "10.208.9.18", "GET", "/v1/storage?key=a", "")
	if w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), "hello") {
		t.Errorf("wrong network: %d %q", w.Code, w.Body)
	}
	var wrongNode, wrongNet int
	for _, e := range r.refusals(t) {
		switch {
		case e.Detail == "wrong_node" && e.TargetID == pathInstall && e.IP == "10.208.9.10":
			wrongNode++
		case e.Detail == "wrong_network" && e.TargetID == pathInstall && e.IP == "10.208.9.18":
			wrongNet++
		}
		if strings.Contains(e.Detail+e.TargetID+e.IP, r.token) {
			t.Fatal("the token is in the security log")
		}
	}
	if wrongNode != 1 || wrongNet != 1 {
		t.Errorf("security log: wrong_node %d, wrong_network %d, want 1 and 1 (source from the header, install from the token)", wrongNode, wrongNet)
	}
}

func loopListen(addr string) (net.Listener, error) {
	h, _, _ := net.SplitHostPort(addr)
	return net.Listen("tcp4", net.JoinHostPort(h, "0"))
}

func fromSource(source string) *http.Client {
	d := &net.Dialer{Timeout: time.Second, LocalAddr: &net.TCPAddr{IP: net.ParseIP(source)}}
	return &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DialContext: d.DialContext, DisableKeepAlives: true}}
}

func call(t *testing.T, c *http.Client, addr, token, method, path, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, "http://"+addr+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// The whole path on a worker: a connector on its network, the node's
// listener, the forward, the mesh case, the handler, the storage box.
func TestConnectorAPIEndToEnd(t *testing.T) {
	t.Parallel()
	r := newPathRig(t)
	ctx := context.Background()
	in, err := r.o.extconn.Get(ctx, pathInstall)
	must(t, err)
	in.Subnet = "127.5.0.0/24" // a loopback block stands in for the bridge
	_, err = r.o.extconn.Update(ctx, in)
	must(t, err)

	ws := worker.New(worker.Config{StateDir: t.TempDir(), MeshURL: "https://controller.invalid",
		MeshClient: &http.Client{Transport: meshRT{h: r.o.meshHandler(), peer: r.w1}}})
	defer ws.Stop()
	n := worker.APINet{Install: pathInstall, Subnet: netip.MustParsePrefix("127.5.0.0/24"), Gateway: netip.MustParseAddr("127.5.0.1")}
	set := &worker.APISet{Find: func(context.Context) ([]worker.APINet, error) { return []worker.APINet{n}, nil },
		Handler: ws.ConnectorForward, Listen: loopListen}
	set.Sync(ctx)
	addr, ok := set.Addr(pathInstall)
	if !ok {
		t.Fatal("no listener")
	}
	conn := fromSource("127.5.0.9")
	if code, body := call(t, conn, addr, r.token, "PUT", "/v1/storage?key=k1", "value one"); code != 200 {
		t.Fatalf("put: %d %s", code, body)
	}
	if code, body := call(t, conn, addr, r.token, "GET", "/v1/storage?key=k1", ""); code != 200 || body != "value one" {
		t.Fatalf("get: %d %q", code, body)
	}
	if code, body := call(t, conn, addr, r.token, "GET", "/v1/storage/keys", ""); code != 200 || !strings.Contains(body, `"k1"`) {
		t.Fatalf("keys: %d %q", code, body)
	}
	if code, _ := call(t, conn, addr, "stkconn_wrong", "GET", "/v1/storage/keys", ""); code != http.StatusUnauthorized {
		t.Errorf("a wrong token: %d, want 401", code)
	}
	// a call from outside the subnet never gets an answer
	if _, err := fromSource("127.0.0.1").Get("http://" + addr + "/v1/storage/keys"); err == nil {
		t.Error("a stranger got an answer")
	}
	// the same token from another install's network is no good
	other := worker.APINet{Install: pathInstall2, Subnet: netip.MustParsePrefix("127.6.0.0/24"), Gateway: netip.MustParseAddr("127.6.0.1")}
	set2 := &worker.APISet{Find: func(context.Context) ([]worker.APINet, error) { return []worker.APINet{other}, nil },
		Handler: ws.ConnectorForward, Listen: loopListen}
	set2.Sync(ctx)
	addr2, _ := set2.Addr(pathInstall2)
	if code, _ := call(t, fromSource("127.6.0.9"), addr2, r.token, "GET", "/v1/storage?key=k1", ""); code != http.StatusUnauthorized {
		t.Errorf("a stolen token on another network: %d, want 401", code)
	}
	if !bytes.Contains([]byte(r.refusalDetails(t)), []byte("wrong_network")) {
		t.Errorf("no wrong_network line in the security log")
	}
}

func (r *pathRig) refusalDetails(t *testing.T) string {
	var b strings.Builder
	for _, e := range r.refusals(t) {
		b.WriteString(e.Detail + "\n")
	}
	return b.String()
}

// On the controller the listener follows the install rows and hands the call
// straight to the handler.
func TestControllerConnectorListeners(t *testing.T) {
	t.Parallel()
	r := newPathRig(t)
	o, ctx := r.o, context.Background()
	ctlID, err := o.controllerID(ctx)
	must(t, err)
	// w1's installs are not the controller's
	if nets, err := o.connectorNets(ctx); err != nil || len(nets) != 0 {
		t.Fatalf("nets %v %v, want none", nets, err)
	}
	in, err := o.extconn.Create(ctx, store.ConnectorInstall{ID: "cccccccc-1111-2222-3333-444444444444", Name: "c", Label: "C", Image: "reg/x",
		Digest: "sha256:aa", Manifest: "{}", NodeID: ctlID, Port: 8080, MemoryMB: 64, CPULimit: 0.5}) // no network yet
	must(t, err)
	if nets, _ := o.connectorNets(ctx); len(nets) != 0 {
		t.Fatalf("an install with no network got a listener: %v", nets)
	}
	in.Subnet = "127.5.0.0/24"
	_, err = o.extconn.Update(ctx, in)
	must(t, err)
	set := &worker.APISet{Find: o.connectorNets, Handler: o.connectorLocal, Listen: loopListen}
	set.Sync(ctx)
	addr, ok := set.Addr(in.ID)
	if !ok {
		t.Fatal("no listener for the install")
	}
	conn := fromSource("127.5.0.9")
	if code, body := call(t, conn, addr, in.Token, "PUT", "/v1/storage?key=k", "v"); code != 200 {
		t.Fatalf("put: %d %s", code, body)
	}
	if code, body := call(t, conn, addr, in.Token, "GET", "/v1/storage?key=k", ""); code != 200 || body != "v" {
		t.Fatalf("get: %d %q", code, body)
	}
	// another install's token on this network is refused
	if code, _ := call(t, conn, addr, r.token, "GET", "/v1/storage/keys", ""); code != http.StatusUnauthorized {
		t.Errorf("another install's token: %d, want 401", code)
	}
	must(t, o.extconn.Delete(ctx, in.ID))
	set.Sync(ctx)
	if _, ok := set.Addr(in.ID); ok {
		t.Error("the listener of a deleted install is still there")
	}
}

// The filter gets one network per install of the node, with the gateway the
// container is told; an install with no network yet or on another node adds none.
func TestFilterConnectorNets(t *testing.T) {
	t.Parallel()
	r := newPathRig(t)
	ctx := context.Background()
	w1, err := r.o.store.Nodes.Get(ctx, "w1")
	must(t, err)
	got, err := r.o.connectorNetsOf(ctx, w1)
	must(t, err)
	if len(got) != 2 {
		t.Fatalf("got %+v", got)
	}
	for _, c := range got {
		if c.Gateway != c.Subnet.Addr().Next() {
			t.Errorf("gateway %s of %s", c.Gateway, c.Subnet)
		}
	}
	w2, _ := r.o.store.Nodes.Get(ctx, "w2")
	if got, _ := r.o.connectorNetsOf(ctx, w2); len(got) != 0 {
		t.Errorf("w2 got %+v", got)
	}
	if worker.ConnectorAPIPort != extconn.APIPort {
		t.Error("the worker's API port differs from extconn.APIPort")
	}
}

type deadlineWriter struct {
	*httptest.ResponseRecorder
	set []time.Time
}

func (d *deadlineWriter) SetReadDeadline(t time.Time) error { d.set = append(d.set, t); return nil }

// The connector API case of the mesh listener bounds the body read; the other
// mesh cases are left as they were.
func TestMeshConnectorBodyDeadline(t *testing.T) {
	t.Parallel()
	o := &Orchestrator{}
	w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	o.meshHandler().ServeHTTP(w, httptest.NewRequest("POST", worker.ConnectorAPIPrefix+"/v1/storage", nil))
	if len(w.set) != 1 || time.Until(w.set[0]) > 15*time.Second || time.Until(w.set[0]) < 10*time.Second {
		t.Fatalf("read deadline set %v", w.set)
	}
	w = &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	o.meshHandler().ServeHTTP(w, httptest.NewRequest("POST", "/elsewhere", nil))
	if len(w.set) != 0 {
		t.Fatal("another mesh case got a deadline")
	}
}
