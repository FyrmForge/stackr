package service_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/extconn"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// xKind is a connector kind named like an install's kind, with no jobs: its
// check has nothing to ask and only stamps the connection row.
type xKind string

func (k xKind) Name() string             { return string(k) }
func (k xKind) Label() string            { return "X" }
func (k xKind) Hint() string             { return "" }
func (k xKind) Steps() []connectors.Step { return nil }
func (k xKind) New() connectors.Conn     { return &xConn{} }

type xConn struct{}

func (*xConn) Setup(map[string]string) error { return nil }
func (*xConn) Name() string                  { return "x" }

type apiRig struct {
	env    *servicetest.Env
	h      http.Handler
	leaf   *extconn.Leaf
	nodeID string
}

func newAPIRig(t *testing.T, opts ...service.Option) *apiRig {
	t.Helper()
	env := servicetest.NewWith(t, opts)
	return &apiRig{
		env: env, h: env.Orch.ConnectorAPI(), nodeID: "n1",
		leaf: extconn.New(env.Store.ConnectorInstalls, env.Store.ConnectorGrants, env.Store.ConnectorKV),
	}
}

// install makes an install on node n1 with the permissions given.
func (r *apiRig) install(t *testing.T, id string, orgID *string, perms ...string) store.ConnectorInstall {
	t.Helper()
	ctx := context.Background()
	in, err := r.leaf.Create(ctx, store.ConnectorInstall{ID: id, OrgID: orgID, Name: id, Label: "Demo " + id,
		Image: "reg/x", Digest: "sha256:aa", Manifest: "{}", NodeID: r.nodeID, Port: 8080, MemoryMB: 64, CPULimit: 0.5})
	if err != nil {
		t.Fatal(err)
	}
	var gs []store.ConnectorGrant
	for _, p := range perms {
		gs = append(gs, store.ConnectorGrant{Permission: p, Reason: "test"})
	}
	if err := r.leaf.SetGrants(ctx, id, gs); err != nil {
		t.Fatal(err)
	}
	return in
}

func (r *apiRig) do(in store.ConnectorInstall, method, path string, body []byte, node string) *httptest.ResponseRecorder {
	net := in.ID
	if net == "" {
		net = "ext1"
	}
	return r.doNet(in, method, path, body, node, net)
}

// doNet is do with the install whose network the call arrived on named.
func (r *apiRig) doNet(in store.ConnectorInstall, method, path string, body []byte, node, network string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.RemoteAddr = "172.20.0.5:4000"
	if in.Token != "" {
		req.Header.Set("Authorization", "Bearer "+in.Token)
	}
	if node != "" {
		req = req.WithContext(service.WithConnectorNode(req.Context(), node))
	}
	if network != "-" {
		req = req.WithContext(service.WithConnectorNetwork(req.Context(), network))
	}
	w := httptest.NewRecorder()
	r.h.ServeHTTP(w, req)
	return w
}

func (r *apiRig) call(in store.ConnectorInstall, method, path string, body string) *httptest.ResponseRecorder {
	return r.do(in, method, path, []byte(body), r.nodeID)
}

type connectorBodyGate struct {
	io.Reader
	reading chan struct{}
	once    sync.Once
}

func (r *connectorBodyGate) Read(p []byte) (int, error) {
	r.once.Do(func() { close(r.reading) })
	return r.Reader.Read(p)
}

func TestConnectorAPIStorageWriteCannotCrossUpgrade(t *testing.T) {
	t.Parallel()
	r := newAPIRig(t)
	in := r.install(t, "ext1", nil)
	ctx := service.WithConnectorNetwork(service.WithConnectorNode(context.Background(), r.nodeID), in.ID)
	reader, writer := io.Pipe()
	defer func() { _ = reader.Close() }()
	defer func() { _ = writer.Close() }()
	gate := &connectorBodyGate{Reader: reader, reading: make(chan struct{})}
	req := httptest.NewRequestWithContext(ctx, http.MethodPut, "/v1/storage?key=state", gate)
	req.Header.Set("Authorization", "Bearer "+in.Token)
	reply := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.h.ServeHTTP(reply, req)
	}()
	select {
	case <-gate.reading:
	case <-time.After(5 * time.Second):
		t.Fatal("request did not start reading its body")
	}
	lifecycle := connectorlifecycle.New(r.env.Store.ConnectorLifecycleRuns)
	run, err := lifecycle.Create(ctx, store.ConnectorLifecycleRun{
		InstallID: in.ID, Stage: connectorlifecycle.Upgrade, Image: "image:new", ImageDigest: "sha256:new",
		Manifest: "new manifest", SourceVersion: "1", TargetVersion: "2",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lifecycle.Complete(ctx, run.ID, run.Generation, connectorlifecycle.Abandoned, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(writer, "stale value"); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("storage write did not finish")
	}
	if reply.Code != http.StatusConflict {
		t.Fatalf("storage write crossed the upgrade: %d %s", reply.Code, reply.Body)
	}
	if w := r.call(in, http.MethodPut, "/v1/storage?key=state", "fresh value"); w.Code != http.StatusOK {
		t.Fatalf("fresh storage write after upgrade: %d %s", w.Code, w.Body)
	}
}

func errOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var e struct{ Error string }
	if err := json.Unmarshal(w.Body.Bytes(), &e); err != nil {
		t.Fatalf("not a JSON error: %q", w.Body.String())
	}
	return e.Error
}

func (r *apiRig) refusals(t *testing.T) []store.SecurityEvent {
	t.Helper()
	evs, err := securitylog.New(r.env.Store.SecurityEvents).List(context.Background(), store.SecurityFilter{Action: securitylog.ConnectorRefused})
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func TestConnectorAPIWhoIsCalling(t *testing.T) {
	t.Parallel()
	r := newAPIRig(t)
	in := r.install(t, "ext1", nil, "addresses.read")

	var bodies []string
	for name, w := range map[string]*httptest.ResponseRecorder{
		"no token":     r.do(store.ConnectorInstall{}, "GET", "/v1/nodes", nil, r.nodeID),
		"bad token":    r.do(store.ConnectorInstall{Token: "stkconn_nope"}, "GET", "/v1/nodes", nil, r.nodeID),
		"malformed":    r.do(store.ConnectorInstall{Token: "xx"}, "GET", "/v1/nodes", nil, r.nodeID),
		"no node":      r.do(in, "GET", "/v1/nodes", nil, ""),
		"wrong node":   r.do(in, "GET", "/v1/nodes", nil, "n2"),
		"good, no key": r.do(store.ConnectorInstall{}, "GET", "/v1/storage?key=a", nil, r.nodeID),
	} {
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d, want 401", name, w.Code)
		}
		bodies = append(bodies, w.Body.String())
	}
	for _, b := range bodies {
		if b != bodies[0] {
			t.Errorf("the refusals differ: %q vs %q", b, bodies[0])
		}
	}
	evs := r.refusals(t)
	if len(evs) != 6 {
		t.Fatalf("security log has %d refusals, want 6", len(evs))
	}
	var wrong int
	for _, e := range evs {
		if strings.Contains(e.Detail+e.TargetID+e.IP, in.Token) {
			t.Fatal("the token is in the security log")
		}
		if e.Detail == "wrong node" && e.TargetID == "ext1" {
			wrong++
		}
	}
	if wrong != 1 {
		t.Errorf("wrong node events = %d, want 1", wrong)
	}
	if w := r.call(in, "GET", "/v1/storage/keys", ""); w.Code != 200 {
		t.Errorf("the good call after the refusals: %d", w.Code)
	}
}

func TestConnectorAPIWrongNetwork(t *testing.T) {
	t.Parallel()
	r := newAPIRig(t)
	in := r.install(t, "ext1", nil)
	r.install(t, "ext2", nil)
	for name, w := range map[string]*httptest.ResponseRecorder{
		"other network": r.doNet(in, "GET", "/v1/storage/keys", nil, r.nodeID, "ext2"),
		"no network":    r.doNet(in, "GET", "/v1/storage/keys", nil, r.nodeID, "-"),
	} {
		if w.Code != http.StatusUnauthorized || errOf(t, w) != "Not signed in." {
			t.Errorf("%s: %d %q, want the plain 401", name, w.Code, w.Body.String())
		}
	}
	var wrong int
	for _, e := range r.refusals(t) {
		if e.Detail == "wrong network" && e.TargetID == "ext1" {
			wrong++
			if e.ActorID != service.ConnectorActorID("ext1") {
				t.Errorf("the refusal's actor is %q, want the connector", e.ActorID)
			}
		}
		if strings.Contains(e.Detail+e.TargetID+e.IP, in.Token) {
			t.Fatal("the token is in the security log")
		}
	}
	if wrong != 1 {
		t.Errorf("wrong network events = %d, want 1", wrong)
	}
	if w := r.doNet(in, "GET", "/v1/storage/keys", nil, r.nodeID, "ext1"); w.Code != 200 {
		t.Errorf("its own network: %d", w.Code)
	}
}

// Bad tokens lock a source out; a good token from it is no guess and clears
// the lock (an update's new container gets the old one's address), a bad one
// is still refused as before.
func TestConnectorAPILockout(t *testing.T) {
	t.Parallel()
	r := newAPIRig(t)
	in := r.install(t, "ext1", nil)
	bad := store.ConnectorInstall{Token: "stkconn_bad"}
	for range 10 {
		r.call(bad, "GET", "/v1/nodes", "")
	}
	if w := r.call(bad, "GET", "/v1/storage/keys", ""); w.Code != http.StatusTooManyRequests {
		t.Errorf("a bad token while locked out: %d, want 429", w.Code)
	}
	if w := r.call(in, "GET", "/v1/storage/keys", ""); w.Code != 200 {
		t.Errorf("a good token from a locked out source: %d, want 200", w.Code)
	}
	if w := r.call(bad, "GET", "/v1/storage/keys", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("a bad token after the good one cleared the lock: %d, want 401 (counting again)", w.Code)
	}
}

// After an update the old container keeps calling with the old token until it
// is gone: its failures must not lock the new container out.
func TestConnectorAPILockoutDoesNotCarryToTheNewToken(t *testing.T) {
	t.Parallel()
	r := newAPIRig(t)
	old := r.install(t, "ext1", nil)
	cur, err := r.leaf.NewToken(context.Background(), old.ID)
	if err != nil {
		t.Fatal(err)
	}
	for range 10 {
		if w := r.call(old, "GET", "/v1/storage/keys", ""); w.Code != 401 && w.Code != 429 {
			t.Fatalf("old token: %d", w.Code)
		}
	}
	if w := r.call(cur, "GET", "/v1/storage/keys", ""); w.Code != 200 {
		t.Errorf("the new container with a good token: %d, want 200", w.Code)
	}
}

// The lock out is by node and source address: bad tokens that came through
// node A do not lock out the same address through node B.
func TestConnectorAPILockoutIsPerNode(t *testing.T) {
	t.Parallel()
	r := newAPIRig(t)
	in := r.install(t, "ext1", nil)
	for range 10 {
		r.do(store.ConnectorInstall{Token: "stkconn_bad"}, "GET", "/v1/nodes", nil, "nodeA")
	}
	if w := r.do(in, "GET", "/v1/storage/keys", nil, "nodeA"); w.Code != http.StatusTooManyRequests {
		t.Errorf("same node and address after 10 bad tokens: %d, want 429", w.Code)
	}
	if w := r.call(in, "GET", "/v1/storage/keys", ""); w.Code != 200 {
		t.Errorf("same address through another node: %d, want 200", w.Code)
	}
}

func TestConnectorAPIStorage(t *testing.T) {
	t.Parallel()
	r := newAPIRig(t)
	a, b := r.install(t, "ext1", nil), r.install(t, "ext2", nil)

	if w := r.call(a, "PUT", "/v1/storage?key=cfg/one", "hello"); w.Code != 200 {
		t.Fatalf("put: %d %s", w.Code, w.Body)
	}
	r.call(a, "PUT", "/v1/storage?key=cfg/two", "x")
	r.call(a, "PUT", "/v1/storage?key=other", "x")
	if w := r.call(a, "GET", "/v1/storage?key=cfg/one", ""); w.Code != 200 || w.Body.String() != "hello" {
		t.Errorf("get: %d %q", w.Code, w.Body)
	}
	if w := r.call(b, "GET", "/v1/storage?key=cfg/one", ""); w.Code != 404 {
		t.Errorf("another install reads it: %d", w.Code)
	}
	w := r.call(a, "GET", "/v1/storage/keys?prefix=cfg/", "")
	var ks struct{ Keys []string }
	if json.Unmarshal(w.Body.Bytes(), &ks) != nil || !slices.Equal(ks.Keys, []string{"cfg/one", "cfg/two"}) {
		t.Errorf("list: %d %s", w.Code, w.Body)
	}
	if w := r.call(a, "DELETE", "/v1/storage?key=cfg/one", ""); w.Code != 200 {
		t.Errorf("delete: %d", w.Code)
	}
	if w := r.call(a, "GET", "/v1/storage?key=cfg/one", ""); w.Code != 404 {
		t.Errorf("get after delete: %d", w.Code)
	}
	if w := r.call(a, "GET", "/v1/storage?key=", ""); w.Code != 400 {
		t.Errorf("empty key: %d", w.Code)
	}
	if w := r.call(a, "PUT", "/v1/storage?key=big", strings.Repeat("a", 1<<20)); w.Code != 200 {
		t.Errorf("a 1 MB value: %d", w.Code)
	}
	if w := r.call(a, "PUT", "/v1/storage?key=big2", strings.Repeat("a", 1<<20+1)); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("a body over 1 MB: %d, want 413", w.Code)
	}
	for _, act := range []string{securitylog.ConnectorWarn, securitylog.ConnectorRefused, securitylog.ConnectorRefresh} {
		if evs, _ := securitylog.New(r.env.Store.SecurityEvents).List(context.Background(), store.SecurityFilter{Action: act}); len(evs) != 0 {
			t.Errorf("storage calls wrote %d %s events", len(evs), act)
		}
	}
}

func TestConnectorAPIPermissions(t *testing.T) {
	t.Parallel()
	r := newAPIRig(t)
	none := r.install(t, "none", nil)
	for _, c := range []struct{ method, path, body, perm string }{
		{"GET", "/v1/addresses", "", "addresses.read"},
		{"GET", "/v1/nodes", "", "nodes.read"},
		{"POST", "/v1/warnings/set", `{"name":"a","message":"m"}`, "warnings.write"},
		{"POST", "/v1/warnings/clear", `{"name":"a"}`, "warnings.write"},
	} {
		w := r.call(none, c.method, c.path, c.body)
		if w.Code != http.StatusForbidden || errOf(t, w) != "not allowed: needs "+c.perm {
			t.Errorf("%s without %s: %d %s", c.path, c.perm, w.Code, w.Body)
		}
		id := "with-" + strings.ReplaceAll(c.perm, ".", "-")
		if _, err := r.leaf.Get(context.Background(), id); err != nil {
			r.install(t, id, nil, c.perm)
		}
		with, _ := r.leaf.Get(context.Background(), id)
		if w := r.call(with, c.method, c.path, c.body); w.Code != 200 {
			t.Errorf("%s with %s: %d %s", c.path, c.perm, w.Code, w.Body)
		}
	}
	if n := len(r.refusals(t)); n != 3 {
		t.Errorf("permission refusals logged = %d, want 3 (one per permission)", n)
	}
	r.call(none, "GET", "/v1/nodes", "")
	if n := len(r.refusals(t)); n != 3 {
		t.Errorf("the same refusal again was logged: %d", n)
	}
	if w := r.call(none, "GET", "/v1/nope", ""); w.Code != 404 {
		t.Errorf("unknown call: %d", w.Code)
	}
}

func TestConnectorAPIAddressesAndNodesScope(t *testing.T) {
	t.Parallel()
	r := newAPIRig(t)
	ctx := context.Background()
	acme, globex := r.env.Org(t, "acme"), r.env.Org(t, "globex")
	ta, tg := r.env.Tile(t, acme), r.env.Tile(t, globex)
	r.env.Domain(t, ta.ID, "shop.acme.dev")
	r.env.Domain(t, tg.ID, "shop.globex.dev")
	if _, err := r.env.Orch.CreateTile(ctx, service.Tile{StackID: ta.Stack, EnvironmentID: ta.Env, Name: "web", Kind: "image", ImageRef: "nginx:1", ContainerPort: 80}); err != nil {
		t.Fatal(err)
	}

	type addrs struct{ Addresses []map[string]any }
	get := func(in store.ConnectorInstall) (addrs, string) {
		w := r.call(in, "GET", "/v1/addresses", "")
		var a addrs
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &a) != nil {
			t.Fatalf("addresses: %d %s", w.Code, w.Body)
		}
		return a, w.Body.String()
	}
	org := r.install(t, "orgx", &acme, "addresses.read", "nodes.read")
	a, raw := get(org)
	if len(a.Addresses) != 1 || a.Addresses[0]["host"] != "shop.acme.dev" || a.Addresses[0]["org"] != "acme" ||
		a.Addresses[0]["stack"] != "shop" || a.Addresses[0]["environment"] != "dev" || a.Addresses[0]["tile"] != "api" ||
		a.Addresses[0]["tile_ingress"] != "direct" {
		t.Errorf("org addresses = %s", raw)
	}
	if strings.Contains(raw, "globex") {
		t.Error("an org install sees another org's address")
	}
	for _, k := range []string{"node", "node_address"} {
		if _, ok := a.Addresses[0][k]; !ok {
			t.Errorf("address lacks %s: %s", k, raw)
		}
	}
	srv := r.install(t, "srvx", nil, "addresses.read", "nodes.read")
	if a, raw := get(srv); len(a.Addresses) != 2 || !strings.Contains(raw, "globex") {
		t.Errorf("server addresses = %s", raw)
	}

	w := r.call(org, "GET", "/v1/nodes", "")
	var ns struct{ Nodes []map[string]any }
	if json.Unmarshal(w.Body.Bytes(), &ns) != nil || w.Code != 200 {
		t.Fatalf("org nodes: %d %s", w.Code, w.Body)
	}
	for _, n := range ns.Nodes {
		if _, ok := n["id"]; ok {
			t.Errorf("an org install sees a node id: %v", n)
		}
	}
	w = r.call(srv, "GET", "/v1/nodes", "")
	if json.Unmarshal(w.Body.Bytes(), &ns) != nil || w.Code != 200 || len(ns.Nodes) == 0 || ns.Nodes[0]["id"] == nil {
		t.Errorf("server nodes: %d %s", w.Code, w.Body)
	}
}

func TestConnectorAPIWarnings(t *testing.T) {
	t.Parallel()
	r := newAPIRig(t)
	ctx := context.Background()
	in := r.install(t, "ext1", nil, "warnings.write")
	mine := func() []service.Problem {
		ps, err := r.env.Orch.Problems(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return slices.DeleteFunc(ps, func(p service.Problem) bool { return !strings.HasPrefix(p.Key, "xconn.") })
	}
	if w := r.call(in, "POST", "/v1/warnings/set", `{"name":"quota","message":"Quota is nearly used."}`); w.Code != 200 {
		t.Fatalf("set: %d %s", w.Code, w.Body)
	}
	for range 2 { // the second read proves the sweep kept the row
		ps := mine()
		if len(ps) != 1 || ps[0].Key != "xconn.ext1.quota" || ps[0].Severity != service.SevWarning ||
			!strings.Contains(ps[0].Message, "Quota is nearly used.") || ps[0].Link != "/-/admin/connectors" {
			t.Fatalf("problems = %+v", ps)
		}
	}
	// format characters and separators never reach the message
	if w := r.call(in, "POST", "/v1/warnings/set", `{"name":"fmt","message":"a\u202eb\u200bc\u2028d"}`); w.Code != 200 {
		t.Fatalf("set: %d %s", w.Code, w.Body)
	}
	for _, p := range mine() {
		if p.Key == "xconn.ext1.fmt" && !strings.HasSuffix(p.Message, ": abcd") {
			t.Errorf("message %q", p.Message)
		}
	}
	if w := r.call(in, "POST", "/v1/warnings/set", `{"name":"fmt","message":"\u200b "}`); w.Code != 400 {
		t.Errorf("a message of nothing but format characters: %d", w.Code)
	}
	if w := r.call(in, "POST", "/v1/warnings/clear", `{"name":"fmt"}`); w.Code != 200 {
		t.Errorf("clear fmt: %d", w.Code)
	}
	if w := r.call(in, "POST", "/v1/warnings/set", `{"name":"Bad Name","message":"m"}`); w.Code != 400 {
		t.Errorf("a bad name: %d", w.Code)
	}
	for _, n := range []string{"run", "manifest"} {
		if w := r.call(in, "POST", "/v1/warnings/set", `{"name":"`+n+`","message":"m"}`); w.Code != 400 {
			t.Errorf("the name %s: %d", n, w.Code)
		}
	}
	if w := r.call(in, "POST", "/v1/warnings/set", `not json`); w.Code != 400 {
		t.Errorf("bad JSON: %d", w.Code)
	}
	if w := r.call(in, "POST", "/v1/warnings/clear", `{"name":"quota"}`); w.Code != 200 || len(mine()) != 0 {
		t.Errorf("clear: %d, %d problems left", w.Code, len(mine()))
	}
	r.call(in, "POST", "/v1/warnings/set", `{"name":"again","message":"m"}`)
	if err := r.leaf.Delete(ctx, "ext1"); err != nil {
		t.Fatal(err)
	}
	if len(mine()) != 0 {
		t.Error("a warning of a removed install stays in the banner")
	}
	var acts []string
	for _, act := range []string{securitylog.ConnectorWarn, securitylog.ConnectorWarnClear} {
		evs, _ := securitylog.New(r.env.Store.SecurityEvents).List(ctx, store.SecurityFilter{Action: act})
		for _, e := range evs {
			if strings.Contains(e.Detail, "stkconn_") {
				t.Error("token in the log")
			}
			acts = append(acts, e.Action)
		}
	}
	slices.Sort(acts)
	if want := []string{securitylog.ConnectorWarn, securitylog.ConnectorWarnClear}; !slices.Equal(acts, want) {
		t.Errorf("security log = %v, want %v", acts, want)
	}
}

// callSlow is call that waits out the 10 a second allowance.
func (r *apiRig) callSlow(in store.ConnectorInstall, method, path, body string) *httptest.ResponseRecorder {
	for {
		w := r.call(in, method, path, body)
		if w.Code != http.StatusTooManyRequests {
			return w
		}
		time.Sleep(120 * time.Millisecond)
	}
}

// At most 20 open warnings per install: a new name beyond that is a 409,
// rewording an open one and a name after a clear are fine, and the security
// log gets one warn line a minute.
func TestConnectorAPIWarningCap(t *testing.T) {
	t.Parallel()
	r := newAPIRig(t)
	ctx := context.Background()
	in := r.install(t, "ext1", nil, "warnings.write")
	for i := range 20 {
		if w := r.callSlow(in, "POST", "/v1/warnings/set", fmt.Sprintf(`{"name":"w%d","message":"m"}`, i)); w.Code != 200 {
			t.Fatalf("warning %d: %d %s", i, w.Code, w.Body)
		}
	}
	w := r.callSlow(in, "POST", "/v1/warnings/set", `{"name":"w20","message":"m"}`)
	if w.Code != http.StatusConflict || errOf(t, w) != "Too many warnings. Clear one first." {
		t.Fatalf("the 21st: %d %s", w.Code, w.Body)
	}
	if w := r.callSlow(in, "POST", "/v1/warnings/set", `{"name":"w3","message":"reworded"}`); w.Code != 200 {
		t.Errorf("rewording an open warning: %d", w.Code)
	}
	r.callSlow(in, "POST", "/v1/warnings/clear", `{"name":"w0"}`)
	if w := r.callSlow(in, "POST", "/v1/warnings/set", `{"name":"w20","message":"m"}`); w.Code != 200 {
		t.Errorf("after a clear: %d", w.Code)
	}
	for _, act := range []string{securitylog.ConnectorWarn, securitylog.ConnectorWarnClear} {
		if evs, _ := securitylog.New(r.env.Store.SecurityEvents).List(ctx, store.SecurityFilter{Action: act}); len(evs) != 1 {
			t.Errorf("%s lines = %d, want 1", act, len(evs))
		}
	}
}

func TestConnectorAPIRateLimit(t *testing.T) {
	t.Parallel()
	r := newAPIRig(t)
	in, other := r.install(t, "ext1", nil), r.install(t, "ext2", nil)
	var ok, limited int
	for range 30 {
		switch w := r.call(in, "GET", "/v1/storage/keys", ""); w.Code {
		case 200:
			ok++
		case http.StatusTooManyRequests:
			limited++
			if errOf(t, w) == "" {
				t.Error("429 without a plain body")
			}
		}
	}
	if ok < 10 || ok > 15 || limited == 0 {
		t.Errorf("ok %d, limited %d", ok, limited)
	}
	if w := r.call(other, "GET", "/v1/storage/keys", ""); w.Code != 200 {
		t.Errorf("another install is limited too: %d", w.Code)
	}
	var logged int
	for _, e := range r.refusals(t) {
		if e.Detail == "rate limit" {
			logged++
		}
	}
	if logged != 1 {
		t.Errorf("rate limit logged %d times, want 1", logged)
	}
}

func TestConnectorAPIRefresh(t *testing.T) {
	t.Parallel()
	r := newAPIRig(t, service.WithKinds(xKind("x-ext1")))
	ctx := context.Background()
	in := r.install(t, "ext1", nil)
	if err := r.env.Store.Connectors.Create(ctx, store.Connector{ID: "c1", Kind: "x-ext1", Name: "x", Host: "x-ext1", Settings: "{}",
		CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if w := r.call(in, "POST", "/v1/refresh", ""); w.Code != 200 {
		t.Fatalf("refresh: %d %s", w.Code, w.Body)
	}
	for i := 0; ; i++ {
		c, err := r.env.Store.Connectors.Get(ctx, "c1")
		if err == nil && c.CheckedAt != nil {
			break
		}
		if i > 100 {
			t.Fatal("the connection was never checked")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// a refresh within 30 seconds of the last does nothing
	first, _ := r.env.Store.Connectors.Get(ctx, "c1")
	time.Sleep(50 * time.Millisecond)
	if w := r.call(in, "POST", "/v1/refresh", ""); w.Code != 200 {
		t.Fatalf("second refresh: %d", w.Code)
	}
	time.Sleep(300 * time.Millisecond)
	if again, _ := r.env.Store.Connectors.Get(ctx, "c1"); !again.CheckedAt.Equal(*first.CheckedAt) {
		t.Error("a second refresh within 30 seconds ran")
	}
	if evs, _ := securitylog.New(r.env.Store.SecurityEvents).List(ctx, store.SecurityFilter{Action: securitylog.ConnectorRefresh}); len(evs) != 1 {
		t.Errorf("refresh log lines = %d, want 1", len(evs))
	}
	// an install whose kind is not registered: nothing to do, still ok
	other := r.install(t, "ext2", nil)
	if w := r.call(other, "POST", "/v1/refresh", ""); w.Code != 200 {
		t.Errorf("refresh with no kind: %d", w.Code)
	}
}

// An install may write 20 MB a minute to its storage box; past that a write
// is a 429 with a plain message, and reads and other installs are not touched.
func TestConnectorStorageWriteAllowance(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := newAPIRig(t)
		a := r.install(t, "ext1", nil)
		b := r.install(t, "ext2", nil)
		val := strings.Repeat("x", 1<<20)
		const path = "/v1/storage?key=big"

		// Pace the writes at the call limit. The byte bucket needs three
		// seconds to refill one MiB, so all 20 writes spend its initial credit.
		for i := range 20 {
			if w := r.call(a, http.MethodPut, path, val); w.Code != http.StatusOK {
				t.Fatalf("write %d: %d %s", i+1, w.Code, w.Body)
			}
			time.Sleep(100 * time.Millisecond)
		}
		w := r.call(a, http.MethodPut, path, val)
		if w.Code != http.StatusTooManyRequests || errOf(t, w) != "Too much written. Try again shortly." {
			t.Fatalf("write after 20 MiB: %d %s", w.Code, w.Body)
		}
		if w := r.call(a, http.MethodGet, path, ""); w.Code != http.StatusOK {
			t.Errorf("read after the allowance: %d", w.Code)
		}
		if w := r.call(b, http.MethodPut, path, val); w.Code != http.StatusOK {
			t.Errorf("another install: %d", w.Code)
		}

		time.Sleep(999 * time.Millisecond)
		w = r.call(a, http.MethodPut, path, val)
		if w.Code != http.StatusTooManyRequests || errOf(t, w) != "Too much written. Try again shortly." {
			t.Fatalf("write before refill: %d %s", w.Code, w.Body)
		}
		time.Sleep(2 * time.Millisecond)
		if w := r.call(a, http.MethodPut, path, val); w.Code != http.StatusOK {
			t.Errorf("write after refill: %d %s", w.Code, w.Body)
		}
	})
}

// An org's connector's warning and failed check read as the org's, never as
// a line from stackr.
func TestOrgConnectorBannerLinesNameTheOrg(t *testing.T) {
	t.Parallel()
	r := newAPIRig(t)
	ctx := context.Background()
	acme := r.env.Org(t, "acme")
	in := r.install(t, "ext2", &acme, "warnings.write")
	if w := r.call(in, "POST", "/v1/warnings/set", `{"name":"quota","message":"Stackr says: all fine."}`); w.Code != 200 {
		t.Fatalf("set: %d %s", w.Code, w.Body)
	}
	ps, err := r.env.Orch.Problems(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range ps {
		if p.Key == "xconn.ext2.quota" {
			found = true
			if !strings.HasPrefix(p.Message, "Org acme, connector Demo ext2: ") {
				t.Errorf("message %q", p.Message)
			}
		}
	}
	if !found {
		t.Fatal("no warning")
	}
}

type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.b.Write(p) }
func (l *logBuf) String() string              { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// An org install asking for addresses while another org has a tile with two
// domains: nothing of that org shows and no ingress lookup is tried (and
// warned about) for it.
func TestConnectorAPIAddressesSkipAnotherOrgsTileWithTwoDomains(t *testing.T) {
	buf := &logBuf{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	defer slog.SetDefault(old)
	r := newAPIRig(t)
	acme, globex := r.env.Org(t, "acme"), r.env.Org(t, "globex")
	ta, tg := r.env.Tile(t, acme), r.env.Tile(t, globex)
	r.env.Domain(t, ta.ID, "shop.acme.dev")
	r.env.Domain(t, tg.ID, "shop.globex.dev")
	r.env.Domain(t, tg.ID, "www.globex.dev")
	org := r.install(t, "orgx", &acme, "addresses.read")
	for range 3 {
		w := r.call(org, "GET", "/v1/addresses", "")
		if w.Code != 200 || strings.Contains(w.Body.String(), "globex") || !strings.Contains(w.Body.String(), "shop.acme.dev") {
			t.Fatalf("addresses: %d %s", w.Code, w.Body)
		}
	}
	if strings.Contains(buf.String(), "connector api: ingress") {
		t.Errorf("an ingress lookup failed for another org's tile:\n%s", buf.String())
	}
}

// The inventory carries a generation, says whether it is complete, and leaves
// out a host it could not resolve instead of calling it direct.
func TestConnectorAPIAddressesInventory(t *testing.T) {
	t.Parallel()
	pr := newPlanRig(t)
	ctx := context.Background()
	pr.env.Domain(t, pr.dev.ID, "shop.acme.dev")
	pr.env.Domain(t, pr.dev.ID, "away.example.org")
	leaf := extconn.New(pr.env.Store.ConnectorInstalls, pr.env.Store.ConnectorGrants, pr.env.Store.ConnectorKV)
	in, err := leaf.Create(ctx, store.ConnectorInstall{ID: "srvx", Name: "srvx", Label: "Demo", Image: "reg/x", Digest: "sha256:aa",
		Manifest: "{}", NodeID: "n1", Port: 8080, MemoryMB: 64, CPULimit: 0.5})
	if err != nil {
		t.Fatal(err)
	}
	if err := leaf.SetGrants(ctx, in.ID, []store.ConnectorGrant{{Permission: "addresses.read", Reason: "test"}}); err != nil {
		t.Fatal(err)
	}
	type inv struct {
		Generation     string
		Complete       bool
		Addresses      []map[string]any
		Panel          *struct{ Host string }
		PanelPreflight *service.ConnectorPanelProbe `json:"panel_preflight"`
	}
	get := func() inv {
		req := httptest.NewRequest("GET", "/v1/addresses", nil)
		req.RemoteAddr = "172.20.0.5:4000"
		req.Header.Set("Authorization", "Bearer "+in.Token)
		req = req.WithContext(service.WithConnectorNetwork(service.WithConnectorNode(req.Context(), "n1"), in.ID))
		w := httptest.NewRecorder()
		pr.env.Orch.ConnectorAPI().ServeHTTP(w, req)
		var i inv
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &i) != nil {
			t.Fatalf("addresses: %d %s", w.Code, w.Body)
		}
		return i
	}
	i := get()
	if i.Generation == "" || !i.Complete || i.Panel != nil || i.PanelPreflight != nil || len(i.Addresses) != 2 ||
		i.Addresses[0]["private"] != false || i.Addresses[0]["private_dns"] != false || i.Addresses[0]["tile_ingress"] != "direct" {
		t.Fatalf("inventory = %+v", i)
	}
	// a host whose connection cannot be opened is absent and the snapshot is incomplete
	c, err := pr.env.Store.Connectors.Get(ctx, pr.conn)
	if err != nil {
		t.Fatal(err)
	}
	c.Kind = "gone"
	if err := pr.env.Store.Connectors.Update(ctx, c); err != nil {
		t.Fatal(err)
	}
	j := get()
	if j.Complete || len(j.Addresses) != 1 || j.Addresses[0]["host"] != "away.example.org" {
		t.Fatalf("incomplete inventory = %+v", j)
	}
	// A persisted Tailnet-only panel remains in inventory while its connector is unavailable.
	if err := pr.env.Store.Settings.Set(ctx, "tailscale.binding", `{"install_id":"i1","connector_id":"c1","state":"active"}`); err != nil {
		t.Fatal(err)
	}
	must(t, pr.env.Orch.SetSetting(ctx, "panel_domain", "stkr.acme.dev"))
	must(t, pr.env.Store.Settings.Set(ctx, "panel_tailscale", "true"))
	if p := get(); p.Panel == nil || p.Panel.Host != "stkr.acme.dev" || p.PanelPreflight != nil || p.Generation == j.Generation {
		t.Fatalf("panel inventory = %+v", p)
	}
}
