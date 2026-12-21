package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

// loopListen binds the gateway's own host on a free port: tests have no bridge.
func loopListen(addr string) (net.Listener, error) {
	h, _, _ := net.SplitHostPort(addr)
	return net.Listen("tcp4", net.JoinHostPort(h, "0"))
}

func testNet(id string, n int) APINet {
	return APINet{Install: id, Subnet: netip.MustParsePrefix("127." + string(rune('0'+n)) + ".0.0/24"),
		Gateway: netip.MustParseAddr("127." + string(rune('0'+n)) + ".0.1")}
}

// get sends one request from source (empty = the default loopback address).
func get(t *testing.T, addr, source, path string, hdr map[string]string, method string, body io.Reader) (*http.Response, error) {
	t.Helper()
	d := &net.Dialer{Timeout: time.Second}
	if source != "" {
		d.LocalAddr = &net.TCPAddr{IP: net.ParseIP(source)}
	}
	c := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DialContext: d.DialContext, DisableKeepAlives: true}}
	req, _ := http.NewRequest(method, "http://"+addr+path, body)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return c.Do(req)
}

// The listeners follow the networks: one appears with its network, goes with
// it, and a bind that fails is tried again on the next look.
func TestAPISetFollowsNetworks(t *testing.T) {
	var mu sync.Mutex
	nets := []APINet{testNet("a", 5)}
	fail := true
	set := &APISet{Port: 0,
		Find: func(context.Context) ([]APINet, error) { mu.Lock(); defer mu.Unlock(); return nets, nil },
		Handler: func(n APINet) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, n.Install) })
		},
		Listen: func(addr string) (net.Listener, error) {
			mu.Lock()
			defer mu.Unlock()
			if fail {
				return nil, errors.New("cannot assign requested address")
			}
			return loopListen(addr)
		},
	}
	t.Cleanup(set.closeAll)
	ctx := context.Background()
	set.Sync(ctx)
	if _, ok := set.Addr("a"); ok {
		t.Fatal("bound while the bind failed")
	}
	mu.Lock()
	fail = false
	nets = []APINet{testNet("a", 5), testNet("b", 6)}
	mu.Unlock()
	set.Sync(ctx)
	for id, src := range map[string]string{"a": "127.5.0.9", "b": "127.6.0.9"} {
		addr, ok := set.Addr(id)
		if !ok {
			t.Fatalf("no listener for %s", id)
		}
		resp, err := get(t, addr, src, "/x", nil, "GET", nil)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if string(b) != id {
			t.Errorf("%s answered %q", id, b)
		}
	}
	// the install goes: its listener is closed, the other stays
	addrA, _ := set.Addr("a")
	mu.Lock()
	nets = []APINet{testNet("b", 6)}
	mu.Unlock()
	set.Sync(ctx)
	if _, ok := set.Addr("a"); ok {
		t.Error("the listener of a removed install is still there")
	}
	if _, err := get(t, addrA, "127.5.0.9", "/x", nil, "GET", nil); err == nil {
		t.Error("a removed install's address still answers")
	}
	if _, ok := set.Addr("b"); !ok {
		t.Error("the other listener went too")
	}
}

// A look that read the networks before a new one existed must not close the
// listener a later look bound for it, whatever the order they finish in.
func TestAPISetInterleavedSyncs(t *testing.T) {
	entered, gate := make(chan struct{}), make(chan struct{})
	var calls int
	var cmu sync.Mutex
	set := &APISet{Port: 0,
		Find: func(context.Context) ([]APINet, error) {
			cmu.Lock()
			calls++
			first := calls == 1
			cmu.Unlock()
			if first {
				close(entered)
				<-gate
				return nil, nil // read before the network was made
			}
			return []APINet{testNet("a", 5)}, nil
		},
		Handler: func(APINet) http.Handler { return http.NotFoundHandler() },
		Listen:  loopListen,
	}
	t.Cleanup(set.closeAll)
	ctx := context.Background()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); set.Sync(ctx) }()
	<-entered
	second := make(chan struct{})
	go func() { defer wg.Done(); set.Sync(ctx); close(second) }()
	select {
	case <-second: // without the lock this one finishes while the first is still reading
	case <-time.After(100 * time.Millisecond):
	}
	close(gate)
	wg.Wait()
	if _, ok := set.Addr("a"); !ok {
		t.Fatal("the older look closed the newer listener")
	}
}

// A look that fails keeps what is bound; a gateway outside its subnet or the
// unspecified address is never bound.
func TestAPISetSafety(t *testing.T) {
	bound := 0
	var fail bool
	set := &APISet{
		Find: func(context.Context) ([]APINet, error) {
			if fail {
				return nil, errors.New("docker is down")
			}
			return []APINet{
				testNet("a", 5),
				{Install: "wild", Subnet: netip.MustParsePrefix("0.0.0.0/0"), Gateway: netip.IPv4Unspecified()},
				{Install: "out", Subnet: netip.MustParsePrefix("127.7.0.0/24"), Gateway: netip.MustParseAddr("127.8.0.1")},
				{Install: "", Subnet: netip.MustParsePrefix("127.9.0.0/24"), Gateway: netip.MustParseAddr("127.9.0.1")},
			}, nil
		},
		Handler: func(APINet) http.Handler { return http.NotFoundHandler() },
		Listen: func(addr string) (net.Listener, error) {
			bound++
			return loopListen(addr)
		},
	}
	t.Cleanup(set.closeAll)
	set.Sync(context.Background())
	if bound != 1 {
		t.Fatalf("%d listeners bound, want 1", bound)
	}
	fail = true
	set.Sync(context.Background())
	if _, ok := set.Addr("a"); !ok {
		t.Error("a failed look took the listener away")
	}
}

// A connection from outside the network's subnet is closed at accept.
func TestAPISetRefusesOutsideSubnet(t *testing.T) {
	set := &APISet{
		Find: func(context.Context) ([]APINet, error) { return []APINet{testNet("a", 5)}, nil },
		Handler: func(APINet) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "in") })
		},
		Listen: loopListen,
	}
	t.Cleanup(set.closeAll)
	set.Sync(context.Background())
	addr, _ := set.Addr("a")
	if resp, err := get(t, addr, "", "/x", nil, "GET", nil); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("a request from 127.0.0.1 got %d, want a closed connection", resp.StatusCode)
	}
	if resp, err := get(t, addr, "127.5.0.77", "/x", nil, "GET", nil); err != nil {
		t.Fatalf("a request from inside: %v", err)
	} else {
		_ = resp.Body.Close()
	}
}

// The forward sends only what it should and says which network and source.
func TestConnectorForward(t *testing.T) {
	var got *http.Request
	var gotBody string
	ctl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got, gotBody = r.Clone(context.Background()), string(b)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "evil=1")
		w.Header().Set("Retry-After", "1")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":"slow"}`)
	}))
	defer ctl.Close()
	s := New(Config{StateDir: t.TempDir(), MeshClient: ctl.Client(), MeshURL: ctl.URL + "/"})
	defer s.Stop()
	n := testNet(testInstall, 5)
	set := &APISet{Find: func(context.Context) ([]APINet, error) { return []APINet{n}, nil }, Handler: s.ConnectorForward, Listen: loopListen}
	t.Cleanup(set.closeAll)
	set.Sync(context.Background())
	addr, _ := set.Addr(testInstall)

	resp, err := get(t, addr, "127.5.0.9", "/v1/storage?key=a", map[string]string{
		"Authorization":     "Bearer tok",
		"Content-Type":      "application/octet-stream",
		HeaderInstall:       "someone-else",
		HeaderSource:        "10.0.0.1",
		"X-Forwarded-For":   "10.9.9.9",
		"Cookie":            "s=1",
		"X-Anything-Else":   "x",
		"Connection":        "close",
		"Transfer-Encoding": "identity",
	}, "PUT", strings.NewReader("value"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 429 || string(b) != `{"error":"slow"}` || resp.Header.Get("Retry-After") != "1" ||
		resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("Set-Cookie") != "" {
		t.Errorf("answer %d %q %v", resp.StatusCode, b, resp.Header)
	}
	if got.Method != "PUT" || got.URL.Path != ConnectorAPIPrefix+"/v1/storage" || got.URL.RawQuery != "key=a" || gotBody != "value" {
		t.Errorf("sent %s %s?%s %q", got.Method, got.URL.Path, got.URL.RawQuery, gotBody)
	}
	if got.Header.Get("Authorization") != "Bearer tok" || got.Header.Get("Content-Type") != "application/octet-stream" {
		t.Errorf("headers lost: %v", got.Header)
	}
	if got.Header.Get(HeaderInstall) != testInstall || got.Header.Get(HeaderSource) != "127.5.0.9" {
		t.Errorf("own headers not set: %v", got.Header)
	}
	for _, h := range []string{"X-Forwarded-For", "Cookie", "X-Anything-Else"} {
		if got.Header.Get(h) != "" {
			t.Errorf("%s was forwarded", h)
		}
	}
	// only /v1/ paths, no dot segments, no odd methods, no big bodies
	for _, c := range []struct {
		method, path string
		body         string
		want         int
	}{
		{"GET", "/healthz", "", 404},
		{"GET", "/v1/../x", "", 404},
		{"PATCH", "/v1/storage", "", 405},
		{"PUT", "/v1/storage", strings.Repeat("x", APIMaxBody+1), 413},
	} {
		got = nil
		r, err := get(t, addr, "127.5.0.9", c.path, nil, c.method, strings.NewReader(c.body))
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		if r.StatusCode != c.want || got != nil {
			t.Errorf("%s %s: %d (reached the controller: %v), want %d", c.method, c.path, r.StatusCode, got != nil, c.want)
		}
	}
}

// An answer over the cap is a 502 with a plain JSON error, never a cut body
// with the controller's status.
func TestConnectorForwardAnswerTooLarge(t *testing.T) {
	ctl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(bytes.Repeat([]byte("x"), apiMaxAnswer+1))
	}))
	defer ctl.Close()
	s := New(Config{StateDir: t.TempDir(), MeshClient: ctl.Client(), MeshURL: ctl.URL + "/"})
	defer s.Stop()
	n := testNet(testInstall, 5)
	set := &APISet{Find: func(context.Context) ([]APINet, error) { return []APINet{n}, nil }, Handler: s.ConnectorForward, Listen: loopListen}
	t.Cleanup(set.closeAll)
	set.Sync(context.Background())
	addr, _ := set.Addr(testInstall)
	r, err := get(t, addr, "127.5.0.9", "/v1/storage/keys", nil, "GET", nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if r.StatusCode != http.StatusBadGateway || !json.Valid(b) {
		t.Errorf("%d %q", r.StatusCode, b[:min(len(b), 80)])
	}
}

// No controller address yet is a plain 503, not a hang.
func TestConnectorForwardNoController(t *testing.T) {
	s := New(Config{StateDir: t.TempDir()})
	defer s.Stop()
	n := testNet(testInstall, 5)
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/v1/storage/keys", nil)
	r.RemoteAddr = "127.5.0.9:5000"
	s.ConnectorForward(n).ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("%d", w.Code)
	}
}

// The worker reads its connector networks from Docker, nothing stored.
func TestConnectorNets(t *testing.T) {
	list := `[
	{"Name":"stackr-xconn-` + testInstall + `","Labels":{"stackr.connector":"` + testInstall + `"},"IPAM":{"Config":[{"Subnet":"10.208.4.8/29"}]}},
	{"Name":"stackr-xconn-` + testInstall + `","Labels":{"stackr.connector":"` + testInstall + `"},"IPAM":{"Config":[{"Subnet":"10.208.4.0/31"}]}},
	{"Name":"other","Labels":{"stackr.connector":"` + testInstall + `"},"IPAM":{"Config":[{"Subnet":"10.208.5.0/29"}]}},
	{"Name":"stackr-xconn-x","Labels":{"stackr.connector":"x"},"IPAM":{"Config":[{"Subnet":"10.208.6.0/29"}]}},
	{"Name":"stackr-xconn-22222222-2222-3333-4444-555555555555","Labels":{"stackr.connector":"22222222-2222-3333-4444-555555555555"},"IPAM":{"Config":[{"Subnet":"8.8.8.0/29"}]}}
	]`
	dir := t.TempDir()
	sock := dir + "/d.sock"
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var query string
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Path + "?" + r.URL.Query().Get("filters")
		_, _ = io.WriteString(w, list)
	})}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()
	s := New(Config{DockerSock: sock, StateDir: dir})
	defer s.Stop()
	got, err := s.connectorNets(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// a /31 is too small, a wrong name, a bad id and a public block are skipped
	want := APINet{Install: testInstall, Subnet: netip.MustParsePrefix("10.208.4.8/29"), Gateway: netip.MustParseAddr("10.208.4.9")}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("got %+v, want [%+v]", got, want)
	}
	if query != `/networks?{"label":["stackr.connector"]}` {
		t.Errorf("asked %q", query)
	}
}

// The gateway is the one Docker reports, not one computed from the subnet.
func TestConnectorNetsReadTheGateway(t *testing.T) {
	list := `[{"Name":"stackr-xconn-` + testInstall + `","Labels":{"stackr.connector":"` + testInstall + `"},"IPAM":{"Config":[{"Subnet":"10.208.3.0/24","Gateway":"10.208.3.128"}]}}]`
	dir := t.TempDir()
	sock := dir + "/d.sock"
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, list) })}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()
	s := New(Config{DockerSock: sock, StateDir: dir})
	defer s.Stop()
	got, err := s.connectorNets(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Gateway != netip.MustParseAddr("10.208.3.128") {
		t.Fatalf("got %+v, want the reported gateway 10.208.3.128", got)
	}
}

// A failed bind is a warning, once per install and error text, not every look.
func TestAPISetWarnsOnceOnBindFailure(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(old) })
	cause := "cannot assign requested address"
	set := &APISet{
		Find:    func(context.Context) ([]APINet, error) { return []APINet{testNet("a", 5)}, nil },
		Handler: func(APINet) http.Handler { return http.NotFoundHandler() },
		Listen:  func(string) (net.Listener, error) { return nil, errors.New(cause) },
	}
	t.Cleanup(set.closeAll)
	for range 3 {
		set.Sync(context.Background())
	}
	if n := strings.Count(buf.String(), cause); n != 1 {
		t.Fatalf("%d warnings for one failure, want 1:\n%s", n, buf.String())
	}
	cause = "another reason"
	set.Sync(context.Background())
	if n := strings.Count(buf.String(), "another reason"); n != 1 {
		t.Fatalf("a new error text was not logged: %d\n%s", n, buf.String())
	}
}

// The listen route looks at the networks at once and says whether the
// install's listener is up.
func TestConnectorListenRoute(t *testing.T) {
	s := New(Config{StateDir: t.TempDir()})
	h := s.Handler()
	if rec := do(h, "POST", ConnectorListenRoute+testInstall, ""); rec.Code != http.StatusServiceUnavailable || rec.Header().Get(ConnectorHeader) != "1" {
		t.Fatalf("before the set is up: %d %v", rec.Code, rec.Header())
	}
	var mu sync.Mutex
	nets := []APINet{}
	set := &APISet{Find: func(context.Context) ([]APINet, error) { mu.Lock(); defer mu.Unlock(); return nets, nil },
		Handler: func(APINet) http.Handler { return http.NotFoundHandler() }, Listen: loopListen}
	t.Cleanup(set.closeAll)
	s.apiSet.Store(set)
	if rec := do(h, "POST", ConnectorListenRoute+testInstall, ""); rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"listening":false}` {
		t.Fatalf("no network: %d %q", rec.Code, rec.Body.String())
	}
	mu.Lock()
	nets = []APINet{testNet(testInstall, 5)}
	mu.Unlock()
	if rec := do(h, "POST", ConnectorListenRoute+testInstall, ""); rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"listening":true}` {
		t.Fatalf("network up: %d %q", rec.Code, rec.Body.String())
	}
	if rec := do(h, "GET", ConnectorListenRoute+testInstall, ""); rec.Code == 200 {
		t.Fatal("a GET was accepted")
	}
	if rec := do(h, "POST", ConnectorListenRoute+"nope", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad id: %d", rec.Code)
	}
}
