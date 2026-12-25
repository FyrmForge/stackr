package service

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/mesh"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/adapter"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/example"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/extconn"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/workerclient"
	"github.com/FyrmForge/stackr/internal/worker"
)

// fakeConnNode is a worker's connector route: it records the calls and
// answers what a test scripts.
type fakeConnNode struct {
	mu    sync.Mutex
	calls []string
	st    int
	body  string
	err   error
	// started counts the containers the worker has run; seen is that count at
	// each ConnectorListen. listenErr and never script the answer.
	started   func() int
	seen      []int
	listenErr error
	never     bool
}

func init() { connectorListenWait, connectorListenEvery = 50*time.Millisecond, 5*time.Millisecond }

// listen is what ConnectorListen answers (nil = true); seen is the number of
// containers the worker had started at each ask.
func (f *fakeConnNode) ConnectorListen(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, id+" LISTEN")
	if f.started != nil {
		f.seen = append(f.seen, f.started())
	}
	if f.listenErr != nil {
		return false, f.listenErr
	}
	return !f.never, nil
}

func (f *fakeConnNode) Connector(_ context.Context, id, method, path string, _ []byte) (int, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, id+" "+method+" "+path)
	return f.st, []byte(f.body), f.err
}

// connWorld is a controller and a worker with connector networks that behave
// like a daemon's, and a call path that answers 200.
type connWorld struct {
	*twoNodes
	x     *xfake      // the outside registry and connector, live once xsetup ran
	xOn   atomic.Bool // calls to the controller's container go to the example connector
	node  *fakeConnNode
	dials []string
	dial  func(ip string) int // status for a call to the controller's container
}

func newConnWorld(t *testing.T, opts ...Option) *connWorld {
	t.Helper()
	w := &connWorld{x: newXfake(), node: &fakeConnNode{st: 200}, dial: func(string) int { return 200 }}
	h := adapter.Serve(example.New(nil))
	w.twoNodes = newTwoNodes(t, append([]Option{withSetup(func(o *Orchestrator) {
		o.xinst.wait, o.xinst.poll = 300*time.Millisecond, 5*time.Millisecond
		o.xinst.resolve, o.xinst.read = w.x.resolve, w.x.read
		o.xconn.node = func(string) (connectorNode, error) { return w.node, nil }
		o.xconn.dial = func(_ context.Context, ip string, port int, method, path string, body []byte) (int, string, []byte, error) {
			if !w.xOn.Load() {
				w.dials = append(w.dials, ip+" "+method+" "+path)
				return w.dial(ip), "", nil, nil
			}
			w.x.mu.Lock()
			specs := w.ctlFake.Specs
			sick := w.x.sick
			w.x.mu.Unlock()
			if sick != nil && len(specs) > 0 && sick(specs[len(specs)-1].Image) {
				return 503, "", nil, nil
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(method, path, bytes.NewReader(body)))
			return rec.Code, "", rec.Body.Bytes(), nil
		}
	})}, opts...)...)
	for _, f := range []*dockerfake.Fake{w.ctlFake, w.wFake} {
		f.StrictNets, f.ListRuns = true, true
		f.RunIDs = []string{"c1", "c2", "c3", "c4", "c5", "c6", "c7", "c8"}
	}
	return w
}

func (w *connWorld) install(t *testing.T, name, nodeID string) store.ConnectorInstall {
	t.Helper()
	in, err := w.orch.extconn.Create(context.Background(), store.ConnectorInstall{
		Name: name, Label: strings.ToUpper(name), Image: "localhost:5000/acme/ghcr.io/x/" + name + ":1", Digest: "sha256:aa",
		Manifest: "{}", NodeID: nodeID, Port: 8080, MemoryMB: 128, CPULimit: 0.5,
	})
	must(t, err)
	return in
}

// up says the install's container, once made, runs with an address inside
// its network (made now when it is not yet).
func (w *connWorld) up(t *testing.T, f *dockerfake.Fake, in store.ConnectorInstall) string {
	t.Helper()
	ctx := context.Background()
	row, err := w.orch.extconn.Get(ctx, in.ID)
	must(t, err)
	row, err = w.orch.connectorNet(ctx, row)
	must(t, err)
	a := netip.MustParsePrefix(row.Subnet).Masked().Addr().As4()
	a[3] = 2
	ip := netip.AddrFrom4(a).String()
	f.RunDetail = &docker.Detail{Running: true, Started: time.Now().Add(-time.Hour).Format(time.RFC3339Nano),
		Networks: map[string]string{worker.ConnectorNetwork(in.ID): ip}}
	return ip
}

func ensure(t *testing.T, w *connWorld, id string) {
	t.Helper()
	must(t, w.orch.EnsureConnector(context.Background(), id))
}

// The container is what the card says: pinned image, the one network, no
// mount, no published port, no tile label, no capability, limits, and the
// env the connector needs; the token is in the env only.
func TestConnectorSpec(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	in := w.install(t, "dns-one", w.ctl.ID)
	w.up(t, w.ctlFake, in)
	before := len(*w.ctlRS)
	ensure(t, w, in.ID)
	if len(*w.ctlRS) == before {
		t.Error("the node's filter was not applied before the container started")
	}
	ns, err := w.orch.ownNets(context.Background(), w.ctl)
	must(t, err)
	if r, _ := w.orch.extconn.Get(context.Background(), in.ID); !slicesHas(prefixStrings(ns), r.Subnet) {
		t.Errorf("the install's block is not in the filter's own networks: %v", ns)
	}

	if len(w.ctlFake.Specs) != 1 {
		t.Fatalf("specs = %d", len(w.ctlFake.Specs))
	}
	s := w.ctlFake.Specs[0]
	row, err := w.orch.extconn.Get(context.Background(), in.ID)
	must(t, err)
	sub := netip.MustParsePrefix(row.Subnet)
	gw, err := extconn.Gateway(row.Subnet)
	must(t, err)
	if !mesh.Supernet.Contains(sub.Addr()) || w.ctlFake.Subnets[worker.ConnectorNetwork(in.ID)] != sub {
		t.Fatalf("subnet %s is not the made network's %v", row.Subnet, w.ctlFake.Subnets)
	}
	if s.Image != "localhost:5000/acme/ghcr.io/x/dns-one@sha256:aa" {
		t.Errorf("image = %s", s.Image)
	}
	if len(s.Networks) != 1 || s.Networks[0].Name != worker.ConnectorNetwork(in.ID) || s.HostNetwork {
		t.Errorf("networks = %+v", s.Networks)
	}
	if len(s.Volumes)+len(s.Mounts)+len(s.Ports) != 0 || s.Privileged || s.PidHost || len(s.CapAdd) != 0 {
		t.Errorf("spec grants too much: %+v", s)
	}
	if len(s.CapDrop) != 1 || s.CapDrop[0] != "ALL" || s.PidsLimit != connectorPids || s.MemLimitMB != 128 || s.CPULimit != 0.5 || s.Restart != "always" {
		t.Errorf("limits: %+v", s)
	}
	if !s.NoNewPrivileges || !s.ReadOnlyRoot || len(s.Tmpfs) != 1 || s.Tmpfs["/tmp"] != "size=64m,mode=1777" {
		t.Errorf("hardening: %v %v %v", s.NoNewPrivileges, s.ReadOnlyRoot, s.Tmpfs)
	}
	if s.Labels["stackr.tile"] != "" || s.Labels["stackr.member"] != "" || s.Labels[installspec.LabelRole] != "connector" || s.Labels[worker.LabelConnector] != in.ID {
		t.Errorf("labels = %v", s.Labels)
	}
	want := map[string]string{"PORT": "8080", "STACKR_URL": "http://" + gw.String() + ":7411", "STACKR_TOKEN": in.Token}
	for _, e := range s.Env {
		k, v, _ := strings.Cut(e, "=")
		if want[k] != v {
			t.Errorf("env %s = %q", k, v)
		}
		delete(want, k)
	}
	if len(want) != 0 {
		t.Errorf("env missing %v", want)
	}
	for _, k := range []string{"stackr.tile", "stackr.member"} {
		if v, ok := s.Labels[k]; !ok || v != "" {
			t.Errorf("label %s must be set empty, so the image's value cannot survive: %q %v", k, v, ok)
		}
	}
	for k, v := range s.Labels {
		if strings.Contains(k+v, in.Token) || strings.Contains(k+v, in.TokenHash) {
			t.Errorf("label %s shows the token or its hash", k)
		}
	}
	ensure(t, w, in.ID)
	if len(w.ctlFake.Specs) != 1 || sawCall(w.ctlFake, "StopRemove") {
		t.Fatal("an up to date container was recreated")
	}
}

// A new digest or a new token recreates it, the image first; one removed by
// hand comes back.
func TestConnectorRecreated(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	in := w.install(t, "dns-one", w.ctl.ID)
	w.up(t, w.ctlFake, in)
	ensure(t, w, in.ID)

	in, err := w.orch.extconn.Get(ctx, in.ID)
	must(t, err)
	in.Digest = "sha256:bb"
	_, err = w.orch.extconn.Update(ctx, in)
	must(t, err)
	ensure(t, w, in.ID)
	if len(w.ctlFake.Specs) != 2 || !strings.HasSuffix(w.ctlFake.Specs[1].Image, "@sha256:bb") {
		t.Fatalf("not recreated on the new digest: %d specs", len(w.ctlFake.Specs))
	}
	calls := strings.Join(callNames(w.ctlFake), "\n")
	if strings.Index(calls, "Pull(") > strings.Index(calls, "StopRemove(") && strings.Contains(calls, "Pull(") {
		t.Errorf("the old container went before the image was there:\n%s", calls)
	}

	w.ctlFake.Locked(func() { w.ctlFake.Containers = nil })
	ensure(t, w, in.ID)
	if len(w.ctlFake.Specs) != 3 {
		t.Fatalf("a container removed by hand did not come back: %d specs", len(w.ctlFake.Specs))
	}
}

// A node too small for the limits refuses it, and nothing is started.
func TestConnectorLimitsRefused(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	in := w.install(t, "dns-one", w.ctl.ID)
	w.ctlFake.Host = docker.HostInfo{CPUs: 4, MemBytes: 64 << 20}
	err := w.orch.EnsureConnector(context.Background(), in.ID)
	var inv errs.Invalid
	if !errors.As(err, &inv) || len(w.ctlFake.Specs) != 0 {
		t.Fatalf("err = %v, specs = %d", err, len(w.ctlFake.Specs))
	}
	if !w.orch.hasProblem(context.Background(), connectorWarnKey(in.ID)) {
		t.Error("no warning for a container that cannot start")
	}
}

// On a worker the container is made on the worker's daemon; a worker with no
// connector route is refused in plain words and nothing is started.
func TestConnectorOnWorker(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	in := w.install(t, "dns-one", "w1")
	w.up(t, w.wFake, in)
	ensure(t, w, in.ID)
	if len(w.wFake.Specs) != 1 || len(w.ctlFake.Specs) != 0 {
		t.Fatalf("specs: worker %d, controller %d", len(w.wFake.Specs), len(w.ctlFake.Specs))
	}
	if st, _, err := w.orch.CallInstall(ctx, in.ID, "GET", "/healthz", nil); err != nil || st != 200 || len(w.node.calls) < 2 || w.node.calls[len(w.node.calls)-1] != in.ID+" GET /healthz" {
		t.Fatalf("call through the node: %d %v %v", st, err, w.node.calls)
	}
	if len(w.dials) != 0 {
		t.Fatal("a worker's connector was dialled directly")
	}

	old := w.install(t, "dns-two", "w1")
	w.node.err = workerclient.ErrConnectorRoute
	if err := w.orch.EnsureConnector(ctx, old.ID); !errors.Is(err, ErrConnectorNodeOld) || err.Error() != "This node needs a newer stackr to run connectors." {
		t.Fatalf("old worker: %v", err)
	}
	if err := w.orch.NodeRunsConnectors(ctx, "w1"); !errors.Is(err, ErrConnectorNodeOld) {
		t.Fatalf("NodeRunsConnectors: %v", err)
	}
	if len(w.wFake.Specs) != 1 {
		t.Fatal("a container was started on a node without the route")
	}
	if err := w.orch.NodeRunsConnectors(ctx, w.ctl.ID); err != nil {
		t.Fatalf("controller: %v", err)
	}
}

// On the controller the call dials the container's own address, and only when
// it is inside the install's block.
func TestCallInstallController(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	in := w.install(t, "dns-one", w.ctl.ID)
	ip := w.up(t, w.ctlFake, in)
	ensure(t, w, in.ID)

	if st, _, err := w.orch.CallInstall(ctx, in.ID, "POST", "/v1/validate", []byte("{}")); err != nil || st != 200 {
		t.Fatalf("call: %d %v", st, err)
	}
	if got := w.dials[len(w.dials)-1]; got != ip+" POST /v1/validate" {
		t.Fatalf("dialled %q", got)
	}

	// an address outside the install's block is never dialled
	w.ctlFake.Locked(func() {
		for id, d := range w.ctlFake.Details {
			d.Networks = map[string]string{worker.ConnectorNetwork(in.ID): "10.250.0.9"}
			w.ctlFake.Details[id] = d
		}
		for i := range w.ctlFake.Containers {
			w.ctlFake.Containers[i].Nets = nil
		}
	})
	n := len(w.dials)
	if _, _, err := w.orch.CallInstall(ctx, in.ID, "GET", "/healthz", nil); err == nil || len(w.dials) != n {
		t.Fatalf("dialled outside the block: %v", err)
	}
	if _, _, err := w.orch.CallInstall(ctx, "no-such-install", "GET", "/", nil); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("unknown install: %v", err)
	}
}

// Every install gets its own block, none shared with an env or another
// install; the block survives a move when the other node can take it, and
// is replaced when it cannot. The old node's container and network go.
func TestConnectorMove(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	a := w.install(t, "dns-one", w.ctl.ID)
	b := w.install(t, "dns-two", w.ctl.ID)
	w.up(t, w.ctlFake, a)
	ensure(t, w, a.ID)
	ensure(t, w, b.ID)
	ra, _ := w.orch.extconn.Get(ctx, a.ID)
	rb, _ := w.orch.extconn.Get(ctx, b.ID)
	if ra.Subnet == "" || ra.Subnet == rb.Subnet {
		t.Fatalf("subnets %q and %q", ra.Subnet, rb.Subnet)
	}
	envs, err := w.st.Environments.Subnets(ctx)
	must(t, err)
	if slicesHas(envs, ra.Subnet) || slicesHas(envs, rb.Subnet) {
		t.Fatalf("an install took an env's block: %v", envs)
	}

	// the move: the row names the worker, the loop does the rest
	ra.NodeID = "w1"
	_, err = w.orch.extconn.Update(ctx, ra)
	must(t, err)
	w.up(t, w.wFake, a)
	w.orch.reconcileConnectors(ctx)
	if !sawCall(w.ctlFake, "StopRemove(c1") || !sawCall(w.ctlFake, "RemoveNetwork("+worker.ConnectorNetwork(a.ID)) {
		t.Fatalf("the old node kept it: %v", callNames(w.ctlFake))
	}
	if len(w.wFake.Specs) != 1 || w.wFake.Subnets[worker.ConnectorNetwork(a.ID)].String() != ra.Subnet {
		t.Fatalf("worker specs %d, subnets %v", len(w.wFake.Specs), w.wFake.Subnets)
	}

	// moving again to a node where the block is taken gets a new one
	ra.NodeID = w.ctl.ID
	_, err = w.orch.extconn.Update(ctx, ra)
	must(t, err)
	w.ctlFake.Used = []netip.Prefix{netip.MustParsePrefix(ra.Subnet)}
	w.ctlFake.RunDetail = &docker.Detail{Running: true, Started: time.Now().Add(-time.Hour).Format(time.RFC3339Nano)}
	w.orch.reconcileConnectors(ctx)
	nr, _ := w.orch.extconn.Get(ctx, a.ID)
	if nr.Subnet == "" || nr.Subnet == ra.Subnet || nr.Subnet == rb.Subnet {
		t.Fatalf("subnet after the move = %q (was %q)", nr.Subnet, ra.Subnet)
	}
	if !strings.Contains(strings.Join(w.ctlFake.Specs[len(w.ctlFake.Specs)-1].Env, " "), extconnGW(t, nr.Subnet)) {
		t.Error("the new container still points at the old gateway")
	}
}

func extconnGW(t *testing.T, subnet string) string {
	t.Helper()
	g, err := extconn.Gateway(subnet)
	must(t, err)
	return g.String() + ":"
}

func prefixStrings(ps []netip.Prefix) []string {
	var out []string
	for _, p := range ps {
		out = append(out, p.String())
	}
	return out
}

func slicesHas(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// A network that cannot be made leaves the default bridge alone: no
// container starts.
func TestConnectorNoNetworkNoContainer(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	in := w.install(t, "dns-one", w.ctl.ID)
	w.ctlFake.Err = map[string]error{"EnsureNetwork": errors.New("daemon says no")}
	if err := w.orch.EnsureConnector(context.Background(), in.ID); err == nil || len(w.ctlFake.Specs) != 0 {
		t.Fatalf("err = %v, specs = %d", err, len(w.ctlFake.Specs))
	}
}

// Each warning opens on its cause and clears when it is gone; the problem
// shows under the install's own key and names no token.
func TestConnectorWarnings(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	in := w.install(t, "dns-one", w.ctl.ID)
	w.up(t, w.ctlFake, in)
	ensure(t, w, in.ID)
	key := connectorWarnKey(in.ID)
	msg := func() string {
		ps, err := w.orch.Problems(ctx)
		must(t, err)
		for _, p := range ps {
			if p.Key == "xconn."+in.ID+".run" {
				if strings.Contains(p.Message, in.Token) {
					t.Fatal("the warning shows the token")
				}
				return p.Message
			}
		}
		return ""
	}
	if w.orch.hasProblem(ctx, key) {
		t.Fatal("a healthy connector has a warning")
	}
	setDetail := func(f func(d *docker.Detail)) {
		w.ctlFake.Locked(func() {
			d := w.ctlFake.Details["c1"]
			f(&d)
			w.ctlFake.Details["c1"] = d
		})
		w.orch.reconcileConnectors(ctx)
	}

	// not answering: two failed checks in a row
	w.dial = func(string) int { return 500 }
	w.orch.reconcileConnectors(ctx)
	if w.orch.hasProblem(ctx, key) {
		t.Fatalf("one failed check opened the warning: %q", msg())
	}
	w.orch.reconcileConnectors(ctx)
	if m := msg(); !strings.Contains(m, "health check") {
		t.Fatalf("not answering: %q", m)
	}
	w.dial = func(string) int { return 200 }
	w.orch.reconcileConnectors(ctx)
	if w.orch.hasProblem(ctx, key) {
		t.Fatal("answering again did not clear it")
	}

	// killed for memory
	setDetail(func(d *docker.Detail) { d.OOMKilled = true })
	if m := msg(); !strings.Contains(m, "memory") {
		t.Fatalf("oom: %q", m)
	}
	setDetail(func(d *docker.Detail) { d.OOMKilled = false })
	if w.orch.hasProblem(ctx, key) {
		t.Fatal("oom did not clear")
	}

	// restarting in a loop
	for i := 1; i <= crashRestarts+1; i++ {
		setDetail(func(d *docker.Detail) { d.RestartCount = i })
	}
	if m := msg(); !strings.Contains(m, "restarting") {
		t.Fatalf("loop: %q", m)
	}

	setDetail(func(d *docker.Detail) { d.RestartCount = 0 })
	if w.orch.hasProblem(ctx, key) {
		t.Fatal("the restart loop did not clear")
	}

	// not running at all
	delete(w.orch.alertMem.restarts, "c1")
	setDetail(func(d *docker.Detail) { d.RestartCount = 0; d.Running = false })
	if m := msg(); !strings.Contains(m, "not running") {
		t.Fatalf("stopped: %q", m)
	}
	setDetail(func(d *docker.Detail) { d.Running = true })
	if w.orch.hasProblem(ctx, key) {
		t.Fatal("running again did not clear it")
	}
}

// A worker that is offline: the warning names its node, nothing is started,
// and it clears when the node is back.
func TestConnectorNodeOffline(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	in := w.install(t, "dns-one", "w1")
	w.up(t, w.wFake, in)
	set := func(status string) {
		n, err := w.st.Nodes.Get(ctx, "w1")
		must(t, err)
		n.Status = status
		must(t, w.st.Nodes.Update(ctx, n))
	}
	set(node.StatusOffline)
	w.orch.reconcileConnectors(ctx)
	ps, err := w.orch.Problems(ctx)
	must(t, err)
	found := false
	for _, p := range ps {
		found = found || (p.Key == "xconn."+in.ID+".run" && strings.Contains(p.Message, "offline"))
	}
	if !found || len(w.wFake.Specs) != 0 {
		t.Fatalf("problems %+v, specs %d", ps, len(w.wFake.Specs))
	}
	set(node.StatusOnline)
	w.orch.reconcileConnectors(ctx)
	if len(w.wFake.Specs) != 1 || w.orch.hasProblem(ctx, connectorWarnKey(in.ID)) {
		t.Fatalf("after it came back: specs %d, problem %v", len(w.wFake.Specs), w.orch.hasProblem(ctx, connectorWarnKey(in.ID)))
	}
}

// A container of a connector with no install row, or on the wrong node, is
// removed with its network; the warning of a removed install goes.
func TestConnectorStrays(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	in := w.install(t, "dns-one", w.ctl.ID)
	w.up(t, w.ctlFake, in)
	w.ctlFake.Containers = []docker.Container{{ID: "old", Name: "stackr-xconn-gone", State: "running",
		Labels: map[string]string{installspec.LabelRole: "connector", worker.LabelConnector: "gone"}}}
	w.orch.reconcileConnectors(ctx)
	if !sawCall(w.ctlFake, "StopRemove(old") || !sawCall(w.ctlFake, "RemoveNetwork(stackr-xconn-gone") {
		t.Fatalf("stray stayed: %v", callNames(w.ctlFake))
	}
	w.ctlFake.Networks = []string{"stackr-xconn-gone2", worker.ConnectorNetwork(in.ID), "stackr-env-x"}
	w.orch.reconcileConnectors(ctx)
	if !sawCall(w.ctlFake, "RemoveNetwork(stackr-xconn-gone2") || sawCall(w.ctlFake, "RemoveNetwork("+worker.ConnectorNetwork(in.ID)) || sawCall(w.ctlFake, "RemoveNetwork(stackr-env-x") {
		t.Fatalf("network sweep: %v", callNames(w.ctlFake))
	}
	w.orch.openProblem(ctx, connectorWarnKey(in.ID), SevCritical, "x")
	w.orch.openProblem(ctx, "alert.xconn.zzz.run", SevCritical, "x")
	w.orch.openProblem(ctx, "alert.xconn."+in.ID+".disk", SevCritical, "the connector's own")
	w.orch.reconcileConnectors(ctx)
	if w.orch.hasProblem(ctx, "alert.xconn.zzz.run") || !w.orch.hasProblem(ctx, "alert.xconn."+in.ID+".disk") {
		t.Error("the sweep removed a row it does not own, or kept a dead one")
	}
}

// With no installs at all (a panel restart, the last install gone) a leftover
// container is swept, a node that was offline then is swept when it is back,
// and a node that has been swept is not asked again.
func TestConnectorStraysWithNoInstalls(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	stray := func(id string) []docker.Container {
		return []docker.Container{{ID: id, Name: "stackr-xconn-" + id, State: "running",
			Labels: map[string]string{installspec.LabelRole: "connector", worker.LabelConnector: id}}}
	}
	w.ctlFake.Containers, w.wFake.Containers = stray("ctlold"), stray("wold")
	set := func(status string) {
		n, err := w.st.Nodes.Get(ctx, "w1")
		must(t, err)
		n.Status = status
		must(t, w.st.Nodes.Update(ctx, n))
	}
	set(node.StatusOffline)
	w.orch.reconcileConnectors(ctx)
	if !sawCall(w.ctlFake, "StopRemove(ctlold") {
		t.Fatalf("a restart with no rows left a container: %v", callNames(w.ctlFake))
	}
	if sawCall(w.wFake, "StopRemove(wold") {
		t.Fatal("an offline node was swept")
	}
	set(node.StatusOnline)
	w.orch.reconcileConnectors(ctx)
	if !sawCall(w.wFake, "StopRemove(wold") {
		t.Fatalf("the node that came back was not swept: %v", callNames(w.wFake))
	}
	w.ctlFake.Containers = stray("later")
	w.orch.reconcileConnectors(ctx)
	if sawCall(w.ctlFake, "StopRemove(later") {
		t.Fatal("a swept node was swept again with no installs")
	}
}

// staleRows is an install store whose list was read before the install was
// made: ListAll answers nothing, a read by id finds the row.
type staleRows struct {
	store.ConnectorInstallStore
	on atomic.Bool // pass through until the test arms it
}

func (s *staleRows) ListAll(ctx context.Context) ([]store.ConnectorInstall, error) {
	if !s.on.Load() {
		return s.ConnectorInstallStore.ListAll(ctx)
	}
	return nil, nil
}

// An install made after the sweep read its rows is not a stray: its container
// and network, found by the lists that came later, stay.
func TestConnectorSweepKeepsAnInstallMadeSinceTheRowsWereRead(t *testing.T) {
	t.Parallel()
	stale := &staleRows{}
	w := newConnWorld(t, withSetup(func(o *Orchestrator) {
		stale.ConnectorInstallStore = o.store.ConnectorInstalls
		o.extconn = extconn.New(stale, o.store.ConnectorGrants, o.store.ConnectorKV)
	}))
	ctx := context.Background()
	in := w.install(t, "dns-one", w.ctl.ID)
	stale.on.Store(true)
	w.ctlFake.Containers = []docker.Container{{ID: "new", Name: connectorName(in.ID), State: "running",
		Labels: map[string]string{installspec.LabelRole: "connector", worker.LabelConnector: in.ID}}}
	w.ctlFake.Networks = []string{worker.ConnectorNetwork(in.ID)}
	w.orch.removeStrayConnectors(ctx, "")
	if sawCall(w.ctlFake, "StopRemove(") || sawCall(w.ctlFake, "RemoveNetwork(") {
		t.Fatalf("a new install was swept as a stray: %v", callNames(w.ctlFake))
	}
}

// The loop's sweep never removes the container of an install a flow is
// working on (a move whose new node is still pulling, or its rollback): the
// copy on the old node stays until the flow lets go, then it is a stray.
func TestConnectorLoopSweepWaitsForTheInstallLock(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	in := w.install(t, "dns-one", "w1") // the row already says the new node
	w.ctlFake.Containers = []docker.Container{{ID: "old", Name: connectorName(in.ID), State: "running",
		Labels: map[string]string{installspec.LabelRole: "connector", worker.LabelConnector: in.ID}}}
	unlock, err := w.orch.xconn.lockInstall(ctx, in.ID)
	must(t, err)
	w.orch.removeStrayConnectors(ctx, "")
	if sawCall(w.ctlFake, "StopRemove(") {
		t.Fatalf("the container went while a flow held the install: %v", callNames(w.ctlFake))
	}
	unlock()
	w.orch.removeStrayConnectors(ctx, "")
	if !sawCall(w.ctlFake, "StopRemove(old") {
		t.Fatalf("the stray stayed after the flow ended: %v", callNames(w.ctlFake))
	}
}

// A registry that fails when the image of a changed spec is pulled leaves the
// working container where it is.
func TestConnectorPullBeforeRemove(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	in := w.install(t, "dns-one", w.ctl.ID)
	w.up(t, w.ctlFake, in)
	ensure(t, w, in.ID)
	row, err := w.orch.extconn.Get(ctx, in.ID)
	must(t, err)
	row.MemoryMB *= 2
	_, err = w.orch.extconn.Update(ctx, row)
	must(t, err)
	w.ctlFake.Locked(func() {
		w.ctlFake.Gone = append(w.ctlFake.Gone, installRunRef(row))
		w.ctlFake.Err = map[string]error{"Pull": errors.New("registry down")}
	})
	if err := w.orch.EnsureConnector(ctx, in.ID); err == nil {
		t.Fatal("the pull did not fail")
	}
	if sawCall(w.ctlFake, "StopRemove(") {
		t.Fatalf("the old container was removed before the pull: %v", callNames(w.ctlFake))
	}
}

// A move whose new node cannot pull leaves the container on the old node
// running: it goes only after the new copy runs.
func TestConnectorMoveKeepsTheOldContainerUntilTheNewOneRuns(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	in := w.install(t, "dns-one", w.ctl.ID)
	w.up(t, w.ctlFake, in)
	ensure(t, w, in.ID)
	row, err := w.orch.extconn.Get(ctx, in.ID)
	must(t, err)
	row.NodeID = "w1"
	_, err = w.orch.extconn.Update(ctx, row)
	must(t, err)
	w.wFake.Locked(func() {
		w.wFake.Gone = append(w.wFake.Gone, installRunRef(row))
		w.wFake.Err = map[string]error{"Pull": errors.New("registry down")}
	})
	if err := w.orch.EnsureConnector(ctx, in.ID); err == nil {
		t.Fatal("the pull did not fail")
	}
	if sawCall(w.ctlFake, "StopRemove(") {
		t.Fatalf("the old container went before the new node had the image: %v", callNames(w.ctlFake))
	}
	w.wFake.Locked(func() { w.wFake.Err = nil })
	w.up(t, w.wFake, in)
	ensure(t, w, in.ID)
	if !sawCall(w.ctlFake, "StopRemove(") {
		t.Fatal("the old container stayed after the new one ran")
	}
}

// A node that hosts an install is not removed.
func TestConnectorBlocksNodeRemoval(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	n, err := w.st.Nodes.Get(ctx, "w1")
	must(t, err)
	in := w.install(t, "dns-one", "w1")
	err = w.orch.removeGuards(ctx, n)
	var c errs.Conflict
	if !errors.As(err, &c) || !strings.Contains(c.Msg, in.Label) {
		t.Fatalf("remove guard: %v", err)
	}
	must(t, w.orch.extconn.Delete(ctx, in.ID))
	if err := w.orch.removeGuards(ctx, n); err != nil && strings.Contains(err.Error(), "connector") {
		t.Fatalf("still refused after the install went: %v", err)
	}
}

// The live log of an install is its container's, on its node.
func TestConnectorLogs(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	in := w.install(t, "dns-one", "w1")
	w.up(t, w.wFake, in)
	ensure(t, w, in.ID)
	w.wFake.StreamOut = []string{"O 2026-12-04T10:00:00Z hello"}
	lines, stop, err := w.orch.ConnectorLogs(ctx, in.ID, 10, nil)
	must(t, err)
	defer stop()
	if l := <-lines; !strings.Contains(l, "hello") || !sawCall(w.wFake, "StreamLogs(c1") {
		t.Fatalf("line %q, calls %v", l, callNames(w.wFake))
	}
	w.wFake.Locked(func() { w.wFake.Containers[0].State = "exited" })
	if _, stop2, err := w.orch.ConnectorLogs(ctx, in.ID, 10, nil); err != nil {
		t.Fatalf("a crash looping container has no log: %v", err)
	} else {
		stop2()
	}
}

// RemoveConnectorRuntime takes the container and the network away.
func TestRemoveConnectorRuntime(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	in := w.install(t, "dns-one", w.ctl.ID)
	w.up(t, w.ctlFake, in)
	ensure(t, w, in.ID)
	must(t, w.orch.RemoveConnectorRuntime(ctx, in.ID, w.ctl.ID))
	if !sawCall(w.ctlFake, "StopRemove(c1") || !sawCall(w.ctlFake, "RemoveNetwork("+worker.ConnectorNetwork(in.ID)) {
		t.Fatalf("%v", callNames(w.ctlFake))
	}
}

func TestInstallRunRef(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"localhost:5000/acme/ghcr.io/x/y:1":          "localhost:5000/acme/ghcr.io/x/y@sha256:aa",
		"localhost:5000/acme/ghcr.io/x/y":            "localhost:5000/acme/ghcr.io/x/y@sha256:aa",
		"localhost:5000/acme/ghcr.io/x/y@sha256:old": "localhost:5000/acme/ghcr.io/x/y@sha256:aa",
	} {
		if got := installRunRef(store.ConnectorInstall{Image: in, Digest: "sha256:aa"}); got != want {
			t.Errorf("%s -> %s, want %s", in, got, want)
		}
	}
}

// An image outside the cluster registry is never run, and a path with dot
// segments or odd characters is never sent.
func TestConnectorRefusals(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	bad, err := w.orch.extconn.Create(ctx, store.ConnectorInstall{
		Name: "evil", Label: "Evil", Image: "ghcr.io/evil/thing", Digest: "sha256:aa", Manifest: "{}", NodeID: w.ctl.ID, Port: 80, MemoryMB: 64,
	})
	must(t, err)
	var c errs.Conflict
	if err := w.orch.EnsureConnector(ctx, bad.ID); !errors.As(err, &c) || len(w.ctlFake.Specs) != 0 || sawCall(w.ctlFake, "Pull(") {
		t.Fatalf("outside image: %v", err)
	}
	in := w.install(t, "dns-one", w.ctl.ID)
	w.up(t, w.ctlFake, in)
	for _, path := range []string{"/../containers/create", "/a/../b", "//x", "/x?y=1", "/%2e%2e/x", "healthz", "/a b"} {
		var inv errs.Invalid
		if _, _, err := w.orch.CallInstall(ctx, in.ID, "POST", path, nil); !errors.As(err, &inv) {
			t.Errorf("%q was not refused: %v", path, err)
		}
	}
	if len(w.dials)+len(w.node.calls) != 0 {
		t.Fatal("a refused path was sent")
	}
}

// A network of the install's name that is not the install's is not used: one
// without its label, or on another block than its row says.
func TestConnectorNetMustBeTheInstalls(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	in := w.install(t, "dns-one", w.ctl.ID)
	w.up(t, w.ctlFake, in)
	ensure(t, w, in.ID)
	name := worker.ConnectorNetwork(in.ID)
	row, err := w.orch.extconn.Get(ctx, in.ID)
	must(t, err)
	ensure(t, w, in.ID) // the install's own network passes

	w.ctlFake.Locked(func() { w.ctlFake.Unlabeled = map[string]bool{name: true} })
	if err := w.orch.EnsureConnector(ctx, in.ID); err == nil || !strings.Contains(err.Error(), "not "+row.Label) {
		t.Fatalf("a network without the label was used: %v", err)
	}
	w.ctlFake.Locked(func() {
		w.ctlFake.Unlabeled = nil
		w.ctlFake.Addrs = map[string][2]string{name: {"", "10.250.0.0/24"}}
	})
	if err := w.orch.EnsureConnector(ctx, in.ID); err == nil || !strings.Contains(err.Error(), "recorded for it") {
		t.Fatalf("a network on another block was used: %v", err)
	}
}

// A slow image pull for one install does not hold up another install's
// ensure or the loop, and a wait for the same install ends with its context.
func TestConnectorEnsureIsPerInstall(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	a := w.install(t, "dns-one", w.ctl.ID)
	b := w.install(t, "dns-two", "w1")
	w.up(t, w.wFake, b)
	w.ctlFake.Gone = []string{"localhost:5000/acme/ghcr.io/x/dns-one@sha256:aa"}
	w.ctlFake.PullFor = 2 * time.Second
	slow := make(chan error, 1)
	go func() { slow <- w.orch.EnsureConnector(context.Background(), a.ID) }()
	for !sawCall(w.ctlFake, "LocalDigest(") {
		time.Sleep(10 * time.Millisecond)
	}

	done := make(chan error, 1)
	go func() { done <- w.orch.EnsureConnector(context.Background(), b.ID) }()
	select {
	case err := <-done:
		must(t, err)
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("the ensure of one install waited for the pull of another")
	}
	if len(w.wFake.Specs) != 1 {
		t.Fatalf("worker specs %d", len(w.wFake.Specs))
	}

	// the loop still handles B while A pulls
	rb, _ := w.orch.extconn.Get(context.Background(), b.ID)
	rb.Digest = "sha256:bb"
	_, err := w.orch.extconn.Update(context.Background(), rb)
	must(t, err)
	loop := make(chan struct{})
	go func() { w.orch.reconcileConnectors(context.Background()); close(loop) }()
	select {
	case <-loop:
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("the loop waited for the pull of an install")
	}
	if len(w.wFake.Specs) != 2 {
		t.Fatalf("the loop did not handle B: worker specs %d", len(w.wFake.Specs))
	}

	// a second ensure of A waits, and gives up with its context
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := w.orch.EnsureConnector(ctx, a.ID); err == nil || time.Since(start) > time.Second {
		t.Fatalf("a wait on a busy install: %v after %s", err, time.Since(start))
	}
	must(t, <-slow)
}

// A container that only inherited the connector labels from its image (a
// name is not inherited) is never taken for the connector: not removed as a
// stray, not removed as an old container of the install.
func TestConnectorContainersNeedTheName(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	in := w.install(t, "dns-one", w.ctl.ID)
	labels := func(id string) map[string]string {
		return map[string]string{installspec.LabelRole: worker.ConnectorRole, worker.LabelConnector: id}
	}
	w.ctlFake.Containers = []docker.Container{
		{ID: "pg-1", Name: "orgdb-member", State: "running", Labels: labels("99999999-9999-9999-9999-999999999999")},
		{ID: "pg-2", Name: "orgdb-other", State: "running", Labels: labels(in.ID)},
	}
	w.up(t, w.ctlFake, in)
	ensure(t, w, in.ID)
	w.orch.reconcileConnectors(ctx)
	if sawCall(w.ctlFake, "StopRemove(pg-") {
		t.Fatalf("a container with only the labels was removed: %v", callNames(w.ctlFake))
	}
	cs, err := w.orch.connectorContainers(ctx, in.ID, w.ctl.ID)
	must(t, err)
	for _, c := range cs {
		if c.ID == "pg-2" {
			t.Fatal("a container with only the labels was taken for the connector")
		}
	}
}

// The same check holds when the row has no block yet and a network of the
// install's name is already there: it is adopted only when it is the install's.
func TestConnectorNetAdoptedMustBeTheInstalls(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	in := w.install(t, "dns-one", w.ctl.ID)
	w.up(t, w.ctlFake, in)
	ensure(t, w, in.ID)
	row, err := w.orch.extconn.Get(ctx, in.ID)
	must(t, err)
	must(t, w.orch.extconn.SetSubnet(ctx, in.ID, ""))
	name := worker.ConnectorNetwork(in.ID)
	w.ctlFake.Locked(func() { w.ctlFake.Unlabeled = map[string]bool{name: true} })
	if err := w.orch.EnsureConnector(ctx, in.ID); err == nil || !strings.Contains(err.Error(), "not "+row.Label) {
		t.Fatalf("an adopted network without the label was used: %v", err)
	}
}

// A node whose stray could not be removed is not marked swept: the next run
// looks again.
func TestConnectorSweepRetriesAfterAFailedRemoval(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	w.ctlFake.Containers = []docker.Container{{ID: "ctlold", Name: "stackr-xconn-ctlold", State: "running",
		Labels: map[string]string{installspec.LabelRole: "connector", worker.LabelConnector: "ctlold"}}}
	w.ctlFake.Locked(func() { w.ctlFake.Err = map[string]error{"StopRemove": errors.New("busy")} })
	w.orch.reconcileConnectors(ctx)
	w.ctlFake.Locked(func() { w.ctlFake.Err = nil })
	w.orch.reconcileConnectors(ctx)
	removed := 0
	for _, c := range w.ctlFake.Calls() {
		if strings.HasPrefix(c.String(), "StopRemove(ctlold") {
			removed++
		}
	}
	if removed != 2 {
		t.Fatalf("StopRemove tried %d times, want a retry after the failure: %v", removed, callNames(w.ctlFake))
	}
}

// The loop reads each row again under the install's lock: a row a flow moved
// meanwhile is ensured on its new node only, a row removed is not started.
func TestConnectorLoopUsesTheFreshRow(t *testing.T) {
	t.Parallel()
	for _, remove := range []bool{false, true} {
		w := newConnWorld(t)
		ctx := context.Background()
		in := w.install(t, "dns-one", w.ctl.ID)
		w.up(t, w.wFake, in)
		var once sync.Once
		w.ctlFake.Locked(func() {
			w.ctlFake.OnList = func() {
				once.Do(func() {
					if remove {
						must(t, w.orch.extconn.Delete(ctx, in.ID))
						return
					}
					row, err := w.orch.extconn.Get(ctx, in.ID)
					must(t, err)
					row.NodeID = "w1"
					_, err = w.orch.extconn.Update(ctx, row)
					must(t, err)
				})
			}
		})
		w.orch.reconcileConnectors(ctx)
		if len(w.ctlFake.Specs) != 0 {
			t.Fatalf("remove=%v: started on the old node: %v", remove, callNames(w.ctlFake))
		}
		if want := 1; !remove && len(w.wFake.Specs) != want {
			t.Fatalf("not started on the new node: %d specs", len(w.wFake.Specs))
		}
		if remove && len(w.wFake.Specs) != 0 {
			t.Fatal("a removed install was started")
		}
	}
}

// The try lock never waits: held is false at once, free it is taken.
func TestTryLockInstallIsAtomic(t *testing.T) {
	t.Parallel()
	var x xconnRun
	un, ok := x.tryLockInstall("a")
	if !ok {
		t.Fatal("a free install was not locked")
	}
	if _, ok := x.tryLockInstall("a"); ok {
		t.Fatal("a held install was locked twice")
	}
	if _, ok := x.tryLockInstall("b"); !ok {
		t.Fatal("another install was blocked")
	}
	un()
	if _, ok := x.tryLockInstall("a"); !ok {
		t.Fatal("not free after unlock")
	}
}

// Many callers at once: exactly one gets a free install.
func TestTryLockInstallOneWinnerUnderContention(t *testing.T) {
	t.Parallel()
	for range 50 {
		var x xconnRun
		var won atomic.Int32
		var ready, wg sync.WaitGroup
		start := make(chan struct{})
		ready.Add(32)
		wg.Add(32)
		for range 32 {
			go func() {
				defer wg.Done()
				ready.Done()
				<-start
				if _, ok := x.tryLockInstall("a"); ok {
					won.Add(1)
				}
			}()
		}
		ready.Wait()
		close(start)
		wg.Wait()
		if won.Load() != 1 {
			t.Fatalf("%d callers got the same install", won.Load())
		}
	}
}

// A connector network is made with the subnet's first usable address as its
// gateway (a daemon given an IPRange and no gateway would take the first
// address of the range). One made that way by an older build is replaced
// when only the install's own container is on it, and refused with a plain
// sentence when something else is.
func TestConnectorNetGateway(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	in := w.install(t, "dns-one", w.ctl.ID)
	w.up(t, w.ctlFake, in)
	ensure(t, w, in.ID)
	name := worker.ConnectorNetwork(in.ID)
	row, err := w.orch.extconn.Get(ctx, in.ID)
	must(t, err)
	wantGW, err := extconn.Gateway(row.Subnet)
	must(t, err)
	want := wantGW.String()
	gw := func() (g string) {
		w.ctlFake.Locked(func() { g = w.ctlFake.Gateway[name].String() })
		return g
	}
	if gw() != want {
		t.Fatalf("the network was made with gateway %s, want %s", gw(), want)
	}

	// An old network: the gateway is the first address of the range.
	old := docker.DynamicRange(netip.MustParsePrefix(row.Subnet)).Addr()
	w.ctlFake.Locked(func() { w.ctlFake.Gateway[name] = old; w.ctlFake.Members = map[string][]string{name: {"other"}} })
	if err := w.orch.EnsureConnector(ctx, in.ID); err == nil || !strings.Contains(err.Error(), old.String()) {
		t.Fatalf("a wrong gateway with a stranger on the network was used: %v", err)
	}
	w.ctlFake.Locked(func() { w.ctlFake.Members = nil })
	ensure(t, w, in.ID)
	if gw() != want {
		t.Errorf("the old network was not replaced: gateway %s, want %s", gw(), want)
	}
	if !strings.Contains(strings.Join(callNames(w.ctlFake), "\n"), "RemoveNetwork") {
		t.Errorf("no RemoveNetwork call")
	}
}

// The node listens and its filter is applied before the container starts, on
// the controller and on a worker. An older worker (no listen route) and a
// worker that never listens do not stop the install.
func TestConnectorListenBeforeStart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	t.Run("controller", func(t *testing.T) {
		t.Parallel()
		var specs, filters []int
		var w *connWorld // set before the first Listen call: only ensure reaches it
		w = newConnWorld(t, withSetup(func(o *Orchestrator) {
			o.xconn.api = &worker.APISet{
				Find: o.connectorNets, Handler: o.connectorLocal,
				Listen: func(string) (net.Listener, error) {
					specs, filters = append(specs, len(w.ctlFake.Specs)), append(filters, len(*w.ctlRS))
					ln, err := net.Listen("tcp4", "127.0.0.1:0")
					if err == nil {
						t.Cleanup(func() { _ = ln.Close() })
					}
					return ln, err
				},
			}
		}))
		in := w.install(t, "dns-one", w.ctl.ID)
		w.up(t, w.ctlFake, in)
		before := len(*w.ctlRS)
		ensure(t, w, in.ID)
		if len(specs) != 1 || specs[0] != 0 || filters[0] <= before || len(w.ctlFake.Specs) != 1 {
			t.Fatalf("listener asked with %v containers and %v filter pushes (before %d); containers now %d", specs, filters, before, len(w.ctlFake.Specs))
		}
	})
	t.Run("worker", func(t *testing.T) {
		t.Parallel()
		w := newConnWorld(t)
		in := w.install(t, "dns-one", "w1")
		w.up(t, w.wFake, in)
		w.node.started = func() int { return len(w.wFake.Specs) }
		ensure(t, w, in.ID)
		if len(w.node.seen) != 1 || w.node.seen[0] != 0 || len(w.wFake.Specs) != 1 {
			t.Fatalf("asked with %v containers started; containers now %d", w.node.seen, len(w.wFake.Specs))
		}
	})
	t.Run("old worker", func(t *testing.T) {
		t.Parallel()
		w := newConnWorld(t)
		in := w.install(t, "dns-one", "w1")
		w.up(t, w.wFake, in)
		w.node.listenErr = workerclient.ErrConnectorRoute
		ensure(t, w, in.ID)
		if len(w.wFake.Specs) != 1 {
			t.Fatal("an older worker stopped the install")
		}
	})
	t.Run("never listens", func(t *testing.T) {
		t.Parallel()
		w := newConnWorld(t)
		in := w.install(t, "dns-one", "w1")
		w.up(t, w.wFake, in)
		w.node.never = true
		start := time.Now()
		must(t, w.orch.EnsureConnector(ctx, in.ID))
		if len(w.wFake.Specs) != 1 || len(w.node.seen) != 0 && time.Since(start) > 2*time.Second {
			t.Fatalf("containers %d after %v", len(w.wFake.Specs), time.Since(start))
		}
		if n := len(w.node.calls); n < 3 {
			t.Fatalf("asked %d times, want it repeated: %v", n, w.node.calls)
		}
	})
}

// An install made after the sweep read the rows has a network and no member
// yet: the network half of the sweep re-reads the row and leaves it.
func TestConnectorNetSweepKeepsAnInstallMadeMeanwhile(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	in := w.install(t, "dns-one", w.ctl.ID)
	net := worker.ConnectorNetwork(in.ID)
	w.ctlFake.Networks = []string{net, worker.ConnectorNetwork("gone3")}
	if !w.orch.removeStrayConnectorNets(WithNode(ctx, w.ctl.ID), w.ctl, "", map[string]string{}) {
		t.Fatal("the sweep failed")
	}
	if sawCall(w.ctlFake, "RemoveNetwork("+net) || !sawCall(w.ctlFake, "RemoveNetwork("+worker.ConnectorNetwork("gone3")) {
		t.Fatalf("calls: %v", callNames(w.ctlFake))
	}
}

// A second, IPv6 gateway on the network is not a wrong gateway: nothing is
// stopped or remade for it.
func TestConnectorNetGatewayIgnoresIPv6(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	in := w.install(t, "dns-one", w.ctl.ID)
	w.up(t, w.ctlFake, in)
	ensure(t, w, in.ID)
	w.ctlFake.Locked(func() { w.ctlFake.GatewayIPs = []string{"fd00:1::1"} })
	ensure(t, w, in.ID)
	if sawCall(w.ctlFake, "RemoveNetwork(") || sawCall(w.ctlFake, "StopRemove(") {
		t.Fatalf("the install was remade for an IPv6 gateway: %v", callNames(w.ctlFake))
	}
}

// A wrong gateway with a stranger on the network is refused before the
// install's own container is stopped.
func TestConnectorNetGatewayRefusesBeforeStopping(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	in := w.install(t, "dns-one", w.ctl.ID)
	w.up(t, w.ctlFake, in)
	ensure(t, w, in.ID)
	name := worker.ConnectorNetwork(in.ID)
	row, err := w.orch.extconn.Get(ctx, in.ID)
	must(t, err)
	old := docker.DynamicRange(netip.MustParsePrefix(row.Subnet)).Addr()
	var own string
	w.ctlFake.Locked(func() {
		own = w.ctlFake.Containers[0].ID
		w.ctlFake.Gateway[name] = old
		w.ctlFake.Members = map[string][]string{name: {own, "other"}}
	})
	if err := w.orch.EnsureConnector(ctx, in.ID); err == nil || !strings.Contains(err.Error(), "something else is on it") {
		t.Fatalf("a stranger on the network was not refused: %v", err)
	}
	if sawCall(w.ctlFake, "StopRemove("+own) {
		t.Fatalf("the connector was stopped before the refusal: %v", callNames(w.ctlFake))
	}
}

// A remove that waited for the level lock while a move finished cleans the
// node the install is on now, not the one it was on when the remove began.
func TestConnectorRemoveWorksFromTheRowUnderTheLock(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	in := w.install(t, "dns-one", w.ctl.ID)
	unlock := w.orch.xinst.lock(nil)
	done := make(chan error, 1)
	go func() { done <- w.orch.RemoveConnectorInstall(ctx, adminP(), nil, in.ID) }()
	time.Sleep(300 * time.Millisecond) // the remove has read its row and waits
	row, err := w.orch.extconn.Get(ctx, in.ID)
	must(t, err)
	row.NodeID = "w1"
	_, err = w.orch.extconn.Update(ctx, row)
	must(t, err)
	unlock()
	select {
	case err := <-done:
		must(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the remove never finished")
	}
	if !sawCall(w.wFake, "RemoveNetwork("+worker.ConnectorNetwork(in.ID)) || sawCall(w.ctlFake, "RemoveNetwork("+worker.ConnectorNetwork(in.ID)) {
		t.Fatalf("the wrong node was cleaned: ctl %v, w1 %v", callNames(w.ctlFake), callNames(w.wFake))
	}
}

// A container left stopped (a node reboot) is started after the node's filter
// and listener are ready, as a new one is, and a start that fails is an error.
func TestConnectorStoppedContainerWaitsForListenerAndFilter(t *testing.T) {
	t.Parallel()
	var started []bool
	var listening atomic.Bool // the first ensure runs with no listener to wait for
	var w *connWorld          // set before the first Listen call: only ensure reaches it
	w = newConnWorld(t, withSetup(func(o *Orchestrator) {
		o.xconn.api = &worker.APISet{
			Find: func(ctx context.Context) ([]worker.APINet, error) {
				if !listening.Load() {
					return nil, nil
				}
				return o.connectorNets(ctx)
			},
			Handler: o.connectorLocal,
			Listen: func(string) (net.Listener, error) {
				started = append(started, sawCall(w.ctlFake, "Start("))
				ln, err := net.Listen("tcp4", "127.0.0.1:0")
				if err == nil {
					t.Cleanup(func() { _ = ln.Close() })
				}
				return ln, err
			},
		}
	}))
	ctx := context.Background()
	in := w.install(t, "dns-one", w.ctl.ID)
	w.up(t, w.ctlFake, in)
	ensure(t, w, in.ID)
	w.ctlFake.Locked(func() { w.ctlFake.Containers[0].State = "exited" })
	filters := len(*w.ctlRS)
	listening.Store(true)
	ensure(t, w, in.ID)
	if len(started) != 1 || started[0] || !sawCall(w.ctlFake, "Start(c1") || len(*w.ctlRS) <= filters {
		t.Fatalf("started before the listener %v, calls %v", started, callNames(w.ctlFake))
	}
	w.ctlFake.Locked(func() {
		w.ctlFake.Containers[0].State = "exited"
		w.ctlFake.Err = map[string]error{"Start": errors.New("no space")}
	})
	if err := w.orch.EnsureConnector(ctx, in.ID); err == nil || !strings.Contains(err.Error(), "no space") {
		t.Fatalf("a failed start was thrown away: %v", err)
	}
}
