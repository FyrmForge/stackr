package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// tsWorld is a world with the Tailscale install and its one connection bound.
// disconnect is the disconnect alone, which leaves the install (the Remove
// button's path goes on to remove it).
func (w *tsWorld) disconnect(ctx context.Context, force bool) (string, error) {
	b, _, _ := w.orch.tsBindingOf(ctx)
	return w.orch.tsDisconnect(ctx, nil, b, force)
}

type tsWorld struct {
	*connWorld
	in store.ConnectorInstall
	cn string // the connection id
}

func newTSWorld(t *testing.T, opts ...Option) *tsWorld {
	t.Helper()
	w := newConnWorld(t, append([]Option{withSetup(func(o *Orchestrator) { o.ts.wait, o.ts.poll = 150*time.Millisecond, 10*time.Millisecond })}, opts...)...)
	x := xsetup(t, w)
	ctx := context.Background()
	x.release("ghcr.io/acme/ts:1", dg("a"), ingressOnlyManifest("tailscale", "tailscale", true))
	req := installIn(nil, "ghcr.io/acme/ts:1", dg("a"))
	req.Approved = []string{"addresses.read"}
	v, err := w.orch.InstallConnector(ctx, adminP(), req)
	must(t, err)
	in, err := w.orch.extconn.Get(ctx, v.ID)
	must(t, err)
	return &tsWorld{connWorld: w, in: in}
}

// connect saves the one connection the way AddConnector does.
func (w *tsWorld) connect(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	kind := connectorKindPrefix + w.in.ID
	must(t, w.orch.tsGuardAdd(ctx, kind))
	w.cn = "conn1"
	must(t, w.orch.store.Connectors.Create(ctx, store.Connector{ID: w.cn, Kind: kind, Name: "t", Host: kind,
		Settings: `{"name":"Tailscale","settings":{"mode":"tailscale","tag":"tag:stackr"}}`, CreatedAt: time.Now()}))
	must(t, w.orch.tsBindAdded(ctx, kind, w.cn))
}

func (w *tsWorld) call(method, path, body string) *httptest.ResponseRecorder {
	ctx := context.Background()
	in, _ := w.orch.extconn.Get(ctx, w.in.ID)
	req := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
	req.RemoteAddr = "172.20.0.5:4000"
	req.Header.Set("Authorization", "Bearer "+in.Token)
	req = req.WithContext(WithConnectorNetwork(WithConnectorNode(req.Context(), in.NodeID), in.ID))
	rec := httptest.NewRecorder()
	w.orch.ConnectorAPI().ServeHTTP(rec, req)
	return rec
}

func (w *tsWorld) status(t *testing.T, body string) {
	t.Helper()
	if r := w.call("POST", "/v1/status", body); r.Code != 200 {
		t.Fatalf("status: %d %s", r.Code, r.Body)
	}
}

func TestTSHandoffAndStatus(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	ctx := context.Background()
	// no connection yet: nothing to hand off, and nothing to report
	for _, c := range [][3]string{{"GET", "/v1/handoff", ""}, {"POST", "/v1/status", `{"phase":"joined"}`}} {
		if r := w.call(c[0], c[1], c[2]); c[0] == "GET" && r.Code != http.StatusNotFound {
			t.Fatalf("%s unbound: %d", c[1], r.Code)
		}
	}
	w.connect(t)
	type handoff struct {
		State        string
		ConnectionID string `json:"connection_id"`
		Settings     map[string]string
		Listener     string
		StateKey     string `json:"state_key"`
	}
	get := func() handoff {
		r := w.call("GET", "/v1/handoff", "")
		var h handoff
		if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &h) != nil {
			t.Fatalf("handoff: %d %s", r.Code, r.Body)
		}
		return h
	}
	h := get()
	if h.State != "run" || h.ConnectionID != w.cn || h.Settings["mode"] != "tailscale" || h.Listener == "" || len(h.StateKey) < 40 {
		t.Fatalf("handoff = %+v", h)
	}
	if again := get(); again.StateKey != h.StateKey {
		t.Error("the state key changed between calls")
	}
	if other, err := w.orch.tsStateKey(ctx, "other"); err != nil || other == h.StateKey {
		t.Errorf("two installs share a state key (err %v)", err)
	}
	// the key is sealed, so a master key rotation re-seals it and it stays
	if raw, _, _ := w.st.Settings.Get(ctx, tsStateKeyPrefix+w.in.ID); raw == h.StateKey || raw == "" {
		t.Error("the state key is not sealed at rest")
	}
	// status drives readiness and the listener warning
	w.status(t, `{"phase":"joined","tailnet_ip":"100.64.0.7","listener_ok":false}`)
	if s, _ := w.orch.tsRuntimeOf(w.in.ID); s.Ready() || !w.orch.hasProblem(ctx, warnKey(w.in.ID, "listener")) {
		t.Fatalf("joined without a listener is ready or silent: %+v", s)
	}
	w.status(t, `{"phase":"joined","tailnet_ip":"100.64.0.7","listener_ok":true}`)
	if s, _ := w.orch.tsRuntimeOf(w.in.ID); !s.Ready() || w.orch.hasProblem(ctx, warnKey(w.in.ID, "listener")) {
		t.Fatalf("joined with a listener is not ready: %+v", s)
	}
	for _, bad := range []string{`{"phase":"gone"}`, `{"phase":"joined","tailnet_ip":"x"}`, `{"phase":"joined","cleanup":"maybe"}`} {
		if r := w.call("POST", "/v1/status", bad); r.Code != 400 {
			t.Errorf("%s answered %d", bad, r.Code)
		}
	}
	// removing flips the handoff to cleanup
	b, _, _ := w.orch.tsBindingOf(ctx)
	b.State = tsRemoving
	must(t, w.orch.saveTSBinding(ctx, b))
	b.Detached = true
	must(t, w.orch.saveTSBinding(ctx, b))
	if h := get(); h.State != "cleanup" {
		t.Fatalf("handoff while removing = %+v", h)
	}
}

// An install that is not the bound one gets 404 on both calls.
func TestTSHandoffUnboundInstall(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	in := w.install(t, "plain", w.ctl.ID)
	got, err := w.orch.extconn.Get(ctx, in.ID)
	must(t, err)
	for _, c := range [][3]string{{"GET", "/v1/handoff", ""}, {"POST", "/v1/status", `{"phase":"joined"}`}} {
		req := httptest.NewRequest(c[0], c[1], bytes.NewReader([]byte(c[2])))
		req.Header.Set("Authorization", "Bearer "+got.Token)
		req = req.WithContext(WithConnectorNetwork(WithConnectorNode(req.Context(), got.NodeID), got.ID))
		rec := httptest.NewRecorder()
		w.orch.ConnectorAPI().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s: %d", c[0], c[1], rec.Code)
		}
	}
}

// The old container is stopped and confirmed gone before the row names the
// new node; an old node that cannot be asked refuses the move.
func TestTSMoveFence(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	key, err := w.orch.tsStateKey(ctx, w.in.ID)
	must(t, err)
	if len(w.ctlFake.Specs) != 1 {
		t.Fatalf("controller runs %d containers", len(w.ctlFake.Specs))
	}
	w.status(t, `{"phase":"joined","listener_ok":true}`)
	w.defaultIngressTo(t, "w1")
	if _, err := w.orch.MoveConnector(ctx, adminP(), nil, w.in.ID, "w1"); err != nil {
		t.Fatal(err)
	}
	if !sawCall(w.ctlFake, "StopRemove(") || len(w.wFake.Specs) != 1 {
		t.Fatalf("move: ctl %v, worker specs %d", callNames(w.ctlFake), len(w.wFake.Specs))
	}
	if _, ok := w.orch.tsRuntimeOf(w.in.ID); ok {
		t.Error("the old runtime status survived the move")
	}
	if again, _ := w.orch.tsStateKey(ctx, w.in.ID); again != key {
		t.Error("the state key changed with the move")
	}
	// the old node (the worker) goes offline: moving off it is refused
	n, err := w.st.Nodes.Get(ctx, "w1")
	must(t, err)
	n.Status = "offline"
	must(t, w.st.Nodes.Update(ctx, n))
	stops := func() (n int) {
		for _, c := range callNames(w.wFake) {
			if strings.HasPrefix(c, "StopRemove(") {
				n++
			}
		}
		return n
	}
	before := stops()
	w.defaultIngressTo(t, "")
	_, err = w.orch.MoveConnector(ctx, adminP(), nil, w.in.ID, w.ctl.ID)
	if _, ok := errs.IsConflict(err); !ok {
		t.Fatalf("move off an offline node: %v", err)
	}
	if cur, _ := w.orch.extconn.Get(ctx, w.in.ID); cur.NodeID != "w1" || stops() != before {
		t.Fatalf("a refused move changed something: node %s", cur.NodeID)
	}
}

// A failed cleanup keeps the connection and the removing binding; once the
// connector reports done the loop finishes the removal. Force skips cleanup.
func TestTSDisconnectKeepsRowUntilCleaned(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()

	w.status(t, `{"phase":"joined","listener_ok":true}`)
	if err := w.orch.RemoveConnector(ctx, nil, w.cn); err == nil {
		t.Fatal("removed without a cleanup")
	}
	b, _, _ := w.orch.tsBindingOf(ctx)
	if b.State != tsRemoving || b.ConnectorID != w.cn || b.CleanupError == "" || !w.orch.hasProblem(ctx, warnKey(w.in.ID, "cleanup")) {
		t.Fatalf("binding = %+v", b)
	}
	if _, err := w.orch.conns.Of(ctx, nil, w.cn); err != nil {
		t.Fatalf("the connection went: %v", err)
	}
	if r := w.call("GET", "/v1/handoff", ""); !bytes.Contains(r.Body.Bytes(), []byte(`"cleanup"`)) {
		t.Fatalf("handoff = %s", r.Body)
	}
	// the connector reports done: the loop completes the removal
	w.status(t, `{"phase":"joined","cleanup":"done"}`)
	w.orch.reconcileConnectors(ctx)
	// the retry ends as the Remove button does: connection, binding and install gone, the note written
	if b, bound, _ := w.orch.tsBindingOf(ctx); bound || w.orch.hasProblem(ctx, warnKey(w.in.ID, "cleanup")) {
		t.Fatalf("binding after retry = %+v", b)
	}
	if _, err := w.orch.conns.Of(ctx, nil, w.cn); !errorsIsNotFound(err) {
		t.Fatalf("the connection stayed: %v", err)
	}
	if _, err := w.orch.extconn.Get(ctx, w.in.ID); !errorsIsNotFound(err) {
		t.Fatalf("the install stayed: %v", err)
	}
	if got := w.orch.TailscaleLeftovers(ctx); len(got) == 0 {
		t.Fatal("no leftover note")
	}
	// a new connection is allowed again; force finishes without cleanup
	w = newTSWorld(t)
	w.connect(t)
	note, err := w.disconnect(ctx, true)
	if err != nil || !strings.HasPrefix(note, "Removed without cleanup. Delete the device ") || !strings.HasSuffix(note, " in Tailscale by hand.") {
		t.Fatalf("force: %q %v", note, err)
	}
	if b, _, _ = w.orch.tsBindingOf(ctx); b.ConnectorID != "" || b.State != tsActive {
		t.Fatalf("binding after force = %+v", b)
	}
	// and with a cleanup the owner is told about the device
	w.connect(t)
	w.status(t, `{"phase":"joined","cleanup":"none"}`)
	go func() {
		time.Sleep(40 * time.Millisecond)
		w.status(t, `{"phase":"joined","cleanup":"done"}`)
	}()
	if note, err := w.disconnect(ctx, false); err != nil || note != "Could not log out. Delete stackr in Tailscale Machines." {
		t.Fatalf("clean disconnect: %q %v", note, err)
	}
}

func errorsIsNotFound(err error) bool { return err != nil && err.Error() == errs.ErrNotFound.Error() }

// Removing the bound install with its connection runs the same cleanup.
func TestTSInstallRemovalCleansUpFirst(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	if err := w.orch.RemoveConnectorInstall(ctx, adminP(), nil, w.in.ID); err == nil {
		t.Fatal("the install went with no cleanup")
	}
	if _, err := w.orch.extconn.Get(ctx, w.in.ID); err != nil {
		t.Fatalf("install: %v", err)
	}
	w.status(t, `{"phase":"joined","cleanup":"done"}`)
	must(t, w.orch.RemoveConnectorInstall(ctx, adminP(), nil, w.in.ID))
	if _, ok, _ := w.orch.tsBindingOf(ctx); ok {
		t.Error("the binding outlived the install")
	}
}

// A new default ingress node takes the connector along.
func TestTSDefaultIngressMovesTheConnector(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	adm := adminP()
	must(t, w.orch.SetNodeTags(ctx, adm, "w1", []string{"ingress"}))
	if _, err := w.orch.SetDefaultIngress(ctx, adm, "w1", "w1"); err != nil {
		t.Fatal(err)
	}
	if cur, _ := w.orch.extconn.Get(ctx, w.in.ID); cur.NodeID != "w1" || len(w.wFake.Specs) != 1 {
		t.Fatalf("connector on %s, worker specs %d", cur.NodeID, len(w.wFake.Specs))
	}
	// the listener of the handoff is the worker's: the install network's gateway
	var h struct{ Listener string }
	r := w.call("GET", "/v1/handoff", "")
	must(t, json.Unmarshal(r.Body.Bytes(), &h))
	cur, _ := w.orch.extconn.Get(ctx, w.in.ID)
	if want := privateListenAddr(cur, true).String(); h.Listener != want {
		t.Fatalf("listener = %q, want %q", h.Listener, want)
	}
}

// The install follows the default ingress whether or not it is connected, so
// a connection added later finds it on the default ingress node.
func TestTSUnboundInstallFollowsDefaultIngress(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	ctx := context.Background()
	adm := adminP()
	w.connect(t)
	_, err := w.disconnect(ctx, true)
	must(t, err)
	must(t, w.orch.SetNodeTags(ctx, adm, "w1", []string{"ingress"}))
	if _, err := w.orch.SetDefaultIngress(ctx, adm, "w1", "w1"); err != nil {
		t.Fatal(err)
	}
	if cur, _ := w.orch.extconn.Get(ctx, w.in.ID); cur.NodeID != "w1" {
		t.Fatalf("unbound install on %s, want w1", cur.NodeID)
	}
	// left behind (as before the fix): binding a connection moves it first
	cur, _ := w.orch.extconn.Get(ctx, w.in.ID)
	cur.NodeID = w.in.NodeID
	_, err = w.orch.extconn.Update(ctx, cur)
	must(t, err)
	w.connect(t)
	if cur, _ := w.orch.extconn.Get(ctx, w.in.ID); cur.NodeID != "w1" {
		t.Fatalf("install on %s after bind, want w1", cur.NodeID)
	}
}

type plainKind struct {
	xKindT
	setups *atomic.Int32
	delay  time.Duration // Setup takes this long
}

func (k plainKind) New() connectors.Conn { return plainConn{k.setups, k.delay} }

type plainConn struct {
	setups *atomic.Int32
	delay  time.Duration
}

func (c plainConn) Setup(map[string]string) error {
	if c.setups != nil {
		c.setups.Add(1)
	}
	time.Sleep(c.delay)
	return nil
}
func (plainConn) Name() string { return "ts" }

// AddConnector binds the new connection of the Tailscale kind and refuses a second.
func TestTSAddConnectorBinds(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	ctx := context.Background()
	kind := connectorKindPrefix + w.in.ID
	must(t, w.orch.ReplaceConnectorKind(plainKind{xKindT: xKindT{kind}}, ConnectorOwner{Scope: connectors.ServerScope}))
	added, err := w.orch.AddConnector(ctx, ConnectorAdd{Kind: kind})
	must(t, err)
	if b, _, _ := w.orch.tsBindingOf(ctx); b.ConnectorID != added.Connector.ID {
		t.Fatalf("binding = %+v, connection %s", b, added.Connector.ID)
	}
	if _, err := w.orch.AddConnector(ctx, ConnectorAdd{Kind: kind}); !isConflict(err) {
		t.Fatalf("second connection: %v", err)
	}
	if got := kindNames(w.orch.ConnectorKindsFor(ctx, nil, "")); slices.Contains(got, kind) {
		t.Fatalf("the add dialog still offers the connected Tailscale kind: %v", got)
	}
	if n, _ := w.orch.connectionsOf(ctx, kind); n != 1 {
		t.Fatalf("%d connections", n)
	}
}

// callIndex is the position of the first call with the prefix at or after from, or -1.
func callIndex(names []string, prefix string, from int) int {
	for i := from; i < len(names); i++ {
		if strings.HasPrefix(names[i], prefix) {
			return i
		}
	}
	return -1
}

func namesWith(names []string, prefix string) (n int) {
	for _, c := range names {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// Disconnect closes private serving once, before the connector is cleaned up:
// the proxy leaves the install's network while the connection still exists.
func TestTSDisconnectDetachesProxyOnce(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	w.status(t, `{"phase":"joined","cleanup":"none"}`)
	go func() {
		time.Sleep(40 * time.Millisecond)
		w.status(t, `{"phase":"joined","cleanup":"done"}`)
	}()
	if _, err := w.orch.RemoveConnectorNote(ctx, nil, w.cn, false); err != nil {
		t.Fatal(err)
	}
	if n := namesWith(callNames(w.ctlFake), "Disconnect("); n != 1 {
		t.Fatalf("disconnect calls %d: %v", n, callNames(w.ctlFake))
	}
}

// Connecting joins the proxy to the install's network at once, not at the
// next proxy push (a reinstalled connector has a new network).
func TestTSConnectAttachesProxy(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	if n := namesWith(callNames(w.ctlFake), "Connect("); n < 1 {
		t.Fatalf("no attach on connect: %v", callNames(w.ctlFake))
	}
}

// Removing an install that has no connection still takes the proxy off its
// network before the network goes.
func TestTSInstallRemovalNoConnectionDetaches(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	ctx := context.Background()
	must(t, w.orch.saveTSBinding(ctx, tsBinding{InstallID: w.in.ID, State: tsActive}))
	must(t, w.orch.RemoveConnectorInstall(ctx, adminP(), nil, w.in.ID))
	names := callNames(w.ctlFake)
	d, rm := callIndex(names, "Disconnect(", 0), callIndex(names, "RemoveNetwork(", 0)
	if d < 0 || rm < 0 || d > rm || namesWith(names, "Disconnect(") != 1 {
		t.Fatalf("detach before the network goes: %v", names)
	}
}

// A move detaches once after the old container is gone, attaches once when
// the install runs on the new node, and a failed attach does not fail it.
func TestTSMoveDetachesAndAttaches(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	w.status(t, `{"phase":"joined","listener_ok":true}`)
	w.defaultIngressTo(t, "w1")
	if _, err := w.orch.MoveConnector(ctx, adminP(), nil, w.in.ID, "w1"); err != nil {
		t.Fatal(err)
	}
	names := callNames(w.ctlFake)
	s, d := callIndex(names, "StopRemove(", 0), callIndex(names, "Disconnect(", 0)
	if s < 0 || d < s || namesWith(names, "Disconnect(") != 1 {
		t.Fatalf("move off the controller: %v", names)
	}
	// the proxy joined the network while the install ran on the controller (on
	// connect, or a push that ran meanwhile); nothing joins once it is on the worker
	if namesWith(names[s:], "Connect(") != 0 {
		t.Errorf("attached for a worker install: %v", names)
	}
	before := namesWith(names, "Connect(")
	// back to the controller, the default ingress: the proxy joins its network
	w.status(t, `{"phase":"joined","listener_ok":true}`)
	w.defaultIngressTo(t, "")
	if _, err := w.orch.MoveConnector(ctx, adminP(), nil, w.in.ID, w.ctl.ID); err != nil {
		t.Fatalf("a failed attach failed the move: %v", err)
	}
	names = callNames(w.ctlFake)
	if n := namesWith(names, "Connect("); n <= before {
		t.Fatalf("no attach after the move: %v", names)
	}
}

// A crash after the connection row went but before the binding was freed
// leaves the binding removing with a dead id: the loop finishes it.
func TestTSRetryFinishesWhenConnectionGone(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	b, _, _ := w.orch.tsBindingOf(ctx)
	b.State, b.Uninstalling = tsRemoving, true // the uninstall that began the removal set it
	must(t, w.orch.saveTSBinding(ctx, b))
	must(t, w.orch.conns.Remove(ctx, nil, w.cn))
	w.orch.reconcileConnectors(ctx)
	if b, bound, _ := w.orch.tsBindingOf(ctx); bound {
		t.Fatalf("binding = %+v", b)
	}
	if _, err := w.orch.extconn.Get(ctx, w.in.ID); !errorsIsNotFound(err) {
		t.Fatalf("the install stayed: %v", err)
	}
}

// The Tailscale uninstall names the install: any other id is refused and
// nothing is touched.
func TestUninstallTailscaleNeedsTheBoundInstall(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	for _, id := range []string{"", "other"} {
		if _, err := w.orch.UninstallTailscale(ctx, adminP(), id, true); err == nil {
			t.Fatalf("uninstall of %q went through", id)
		}
	}
	if b, _, _ := w.orch.tsBindingOf(ctx); b.State != tsActive || b.ConnectorID != w.cn {
		t.Fatalf("binding = %+v", b)
	}
}

// The installed view carries the stackr_proxy ask the plan showed.
func TestInstallViewCarriesStackrProxy(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	v, err := w.orch.ConnectorInstallOf(context.Background(), adminP(), nil, w.in.ID)
	if err != nil || !v.StackrProxy {
		t.Fatalf("view stackr_proxy = %t, err %v", v.StackrProxy, err)
	}
}

// Dropping the binding takes the install's sealed state key with it.
func TestTSDropBindingForgetsStateKey(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	_, err := w.orch.tsStateKey(ctx, w.in.ID)
	must(t, err)
	must(t, w.orch.dropTSBinding(ctx))
	if v, err := w.st.Settings.GetSealed(ctx, tsStateKeyPrefix+w.in.ID); err != nil || v != "" {
		t.Errorf("state key survived: %q, %v", v, err)
	}
	if _, ok, _ := w.orch.tsBindingOf(ctx); ok {
		t.Error("binding survived")
	}
}

// A second add is refused before the connector's Setup runs: Setup is what
// mints a key and joins a device, so it must not run for a refused add.
func TestTSAddConnectorGuardRunsBeforeSetup(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	ctx := context.Background()
	kind := connectorKindPrefix + w.in.ID
	var setups atomic.Int32
	must(t, w.orch.ReplaceConnectorKind(plainKind{xKindT: xKindT{kind}, setups: &setups}, ConnectorOwner{Scope: connectors.ServerScope}))
	if got := kindNames(w.orch.ConnectorKindsFor(ctx, nil, "")); !slices.Contains(got, kind) {
		t.Fatalf("the add dialog hides the Tailscale kind before it is connected: %v", got)
	}
	_, err := w.orch.AddConnector(ctx, ConnectorAdd{Kind: kind})
	must(t, err)
	if setups.Load() != 1 {
		t.Fatalf("setups = %d, want 1", setups.Load())
	}
	if _, err := w.orch.AddConnector(ctx, ConnectorAdd{Kind: kind}); !isConflict(err) {
		t.Fatalf("second connection: %v", err)
	}
	if setups.Load() != 1 {
		t.Fatalf("the refused add ran Setup: %d setups", setups.Load())
	}
}

// Two adds at once: one is refused and Setup (which joins a device) runs once.
func TestTSConcurrentAddsRunSetupOnce(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	ctx := context.Background()
	kind := connectorKindPrefix + w.in.ID
	var setups atomic.Int32
	must(t, w.orch.ReplaceConnectorKind(plainKind{xKindT: xKindT{kind}, setups: &setups, delay: 200 * time.Millisecond}, ConnectorOwner{Scope: connectors.ServerScope}))
	var wg sync.WaitGroup
	errsOut := make([]error, 2)
	for i := range errsOut {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errsOut[i] = w.orch.AddConnector(ctx, ConnectorAdd{Kind: kind})
		}()
	}
	wg.Wait()
	refused := 0
	for _, e := range errsOut {
		if isConflict(e) {
			refused++
		} else if e != nil {
			t.Fatalf("unexpected error: %v", e)
		}
	}
	if refused != 1 || setups.Load() != 1 {
		t.Fatalf("refused %d, setups %d: %v", refused, setups.Load(), errsOut)
	}
}

// The generic delete of the bound Tailscale connection removes the install
// too, after the connector's cleanup (which logs the device out).
func TestDeleteServerConnectorUninstallsTailscale(t *testing.T) {
	t.Parallel()
	for _, loggedOut := range []bool{true, false} {
		w := newTSWorld(t)
		w.connect(t)
		ctx := context.Background()
		go func() {
			for i := 0; i < 100; i++ { // the connector sees state=cleanup in its handoff, then reports
				time.Sleep(10 * time.Millisecond)
				if r := w.call("GET", "/v1/handoff", ""); bytes.Contains(r.Body.Bytes(), []byte(`"cleanup"`)) {
					break
				}
			}
			w.status(t, fmt.Sprintf(`{"phase":"joined","cleanup":"done","logged_out":%v}`, loggedOut))
		}()
		must(t, w.orch.DeleteServerConnector(ctx, w.cn))
		if _, bound, _ := w.orch.tsBindingOf(ctx); bound {
			t.Fatalf("loggedOut=%v: binding stayed", loggedOut)
		}
		if _, err := w.orch.extconn.Get(ctx, w.in.ID); !errors.Is(err, errs.ErrNotFound) {
			t.Fatalf("loggedOut=%v: install stayed: %v", loggedOut, err)
		}
		if _, err := w.orch.conns.Of(ctx, nil, w.cn); !errorsIsNotFound(err) {
			t.Fatalf("loggedOut=%v: connection stayed: %v", loggedOut, err)
		}
	}
}

// After a removal the note says what is left to delete by hand, with the name the
// tailnet gave; it is stored, survives a reload and goes on Dismiss.
func TestUninstallTailscaleLeftoverNote(t *testing.T) {
	t.Parallel()
	const ts, hs = "Logged out. Delete stackr-test-1 in Tailscale Machines.", "Logged out. Delete node stackr-test-1 in Headscale (headscale nodes delete)."
	for _, c := range []struct {
		mode, status, note string
	}{
		{"tailscale", `"logged_out":true,"device_deleted":true`, ""},
		{"tailscale", `"logged_out":true`, ts},
		{"tailscale", `"logged_out":false`, "Could not log out. Delete stackr-test-1 in Tailscale Machines."},
		{"headscale", `"logged_out":true`, hs},
	} {
		w := newTSWorld(t)
		w.connect(t)
		ctx := context.Background()
		must(t, w.orch.store.Connectors.SetSettings(ctx, w.cn, `{"name":"Tailscale","settings":{"mode":"`+c.mode+`","tag":"tag:stackr","device_name":"stackr-test"}}`))
		go func() {
			time.Sleep(40 * time.Millisecond)
			w.status(t, `{"phase":"joined","cleanup":"done","device_name":"stackr-test-1",`+c.status+`}`)
		}()
		note, err := w.orch.UninstallTailscale(ctx, adminP(), w.in.ID, false)
		stored := strings.Join(w.orch.TailscaleLeftovers(ctx), "\n")
		if err != nil || note != c.note || stored != c.note {
			t.Fatalf("%s %s: note %q stored %q err %v", c.mode, c.status, note, stored, err)
		}
		if c.note == "" {
			continue
		}
		must(t, w.orch.DismissTailscaleLeftover(ctx, adminP(), c.note))
		if got := w.orch.TailscaleLeftovers(ctx); len(got) != 0 {
			t.Fatalf("dismissed note stayed: %q", got)
		}
	}
}

// Removing the bound Tailscale install turns the panel switch off and closes its alert;
// a binding that merely goes inactive keeps it.
func TestPanelTailscaleOffWhenBindingRemoved(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	must(t, w.orch.store.Settings.Set(ctx, "panel_domain", "panel.example.com"))
	must(t, w.orch.store.Settings.Set(ctx, "panel_tailscale", "true"))
	w.orch.openProblem(ctx, panelTSAlert, SevWarning, "x")
	// the connector offline: the binding stays, so does the switch
	w.status(t, `{"phase":"joining"}`)
	if v, _ := w.orch.settings.Get(ctx, "panel_tailscale"); v != "true" {
		t.Fatalf("switch flipped without removal: %q", v)
	}
	if _, err := w.orch.UninstallTailscale(ctx, adminP(), w.in.ID, true); err != nil {
		t.Fatal(err)
	}
	if v, _ := w.orch.settings.Get(ctx, "panel_tailscale"); v != "false" {
		t.Errorf("panel_tailscale = %q", v)
	}
	plan, err := w.orch.ingressPlan(ctx)
	must(t, err)
	if plan.Panel != nil {
		t.Error("plan still has a Panel entry")
	}
	if w.orch.hasProblem(ctx, panelTSAlert) {
		t.Error("alert stayed open")
	}
}

// A probe where no host passed still says which generation it ran against, so
// the failure reasons of that generation are read (and a failed probe pushes again).
func TestTSStatusKeepsTheGenerationWhenNothingPassed(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	w.status(t, `{"phase":"joined","tailnet_ip":"100.64.0.7","listener_ok":true,"probed":[],"probed_generation":"g7","probe_failed":{"a.example.com":"the site answers 502"}}`)
	s, _ := w.orch.tsRuntimeOf(w.in.ID)
	if s.ProbedGen != "g7" || s.ProbeFailed["a.example.com"] == "" || s.ProbedOK("a.example.com", time.Now()) {
		t.Fatalf("run = %+v, want generation g7 with the failure and no host passed", s)
	}
}
