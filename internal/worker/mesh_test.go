package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/exits"
	"github.com/FyrmForge/stackr/internal/mesh"
	"github.com/FyrmForge/stackr/internal/wgapply"
)

// meshRunner records every command. An iptables -C check fails, so the rule
// gets added, as on a fresh chain.
type meshRunner struct {
	mu    sync.Mutex
	calls []string
}

func (r *meshRunner) Run(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	call := name + " " + strings.Join(args, " ")
	r.calls = append(r.calls, call)
	switch {
	case name == "iptables" && slicesHas(args, "-C"):
		return nil, errors.New("no such rule")
	case name == "ip" && len(args) > 1 && args[1] == "route" && args[0] == "-o":
		return []byte("1.1.1.1 via 10.0.0.1 dev eth0 src 10.0.0.5"), nil
	case name == "ip" && slicesHas(args, "show"):
		// the reply rule is listed once its add went in
		out := "0:\tfrom all lookup local\n"
		if slicesHas(r.calls, replyRule) {
			out += "9999:\tfrom all fwmark 0x4f00 lookup main\n"
		}
		return []byte(out), nil
	}
	return nil, nil
}

func slicesHas(a []string, s string) bool {
	for _, x := range a {
		if x == s {
			return true
		}
	}
	return false
}

func (r *meshRunner) count(sub string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.calls {
		if strings.Contains(c, sub) {
			n++
		}
	}
	return n
}

type pingFake struct {
	mu   sync.Mutex
	down map[string]bool // by iface
}

func (p *pingFake) Ping(_ context.Context, r exits.Rung) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.down[r.Iface] {
		return errors.New("timeout")
	}
	return nil
}

// set is for a running server: its ladder loops ping too.
func (p *pingFake) set(iface string, down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down[iface] = down
}

func meshSpec() MeshSpec {
	iface := exits.Iface("nx")
	return MeshSpec{
		Address:    netip.MustParsePrefix("10.207.255.1/24"),
		ListenPort: 51820,
		Peers: []mesh.Peer{{NodeID: "nx", PublicKey: "pk",
			AllowedIPs: []netip.Prefix{netip.MustParsePrefix("10.209.0.0/16")},
			Candidates: []netip.AddrPort{netip.MustParseAddrPort("203.0.113.5:51820")}}},
		Links: []exits.Link{{Iface: iface, Port: 52001, PeerKey: "xk", Endpoint: "10.207.255.2:52001",
			Addr: "10.251.0.1/30", Table: 1001, Sources: []string{"10.213.1.0/24"}}},
		Serves: []exits.Serve{{Iface: exits.Iface("nc"), Port: 52016, PeerKey: "ck",
			Addr: "10.251.0.6/30", PeerAddr: "10.251.0.5/32", Subnets: []string{"10.213.9.0/24"},
			Table: 1100, Mark: 0x5000, Pref: 20000}},
		Ladders: []LadderSpec{{
			Subject: exits.Subject{Sources: []string{"10.213.1.0/24"}, PrefBase: 10000},
			Rungs: []exits.Rung{
				{NodeID: "nx", Iface: iface, Table: 1001, Target: "10.251.0.2"},
				{NodeID: "self", Own: true, Target: "1.1.1.1"},
			},
		}},
	}
}

func newMeshServer(t *testing.T, dir string, p *pingFake) (*Server, *meshRunner, *wgapply.Recorder) {
	t.Helper()
	run, rec := &meshRunner{}, &wgapply.Recorder{}
	s := New(Config{StateDir: dir, Runner: run, DockerUserPoll: time.Millisecond,
		Mesh: MeshConfig{WG: rec, Pinger: p, LadderEvery: time.Hour, FailoverEvery: time.Hour, ReassertEvery: time.Hour}})
	t.Cleanup(s.Stop)
	return s, run, rec
}

func TestApplyMeshAndReplay(t *testing.T) {
	dir := t.TempDir()
	ping := &pingFake{}
	s, run, rec := newMeshServer(t, dir, ping)
	ctx := context.Background()
	if err := s.ApplyMesh(ctx, meshSpec()); err != nil {
		t.Fatal(err)
	}
	cfg, ok := rec.Last()
	if !ok || cfg.PrivateKey == "" || cfg.Iface != mesh.Iface || len(cfg.Peers) != 1 {
		t.Fatalf("wg config = %+v", cfg)
	}
	// The spec says 51820 (an old controller); the node keeps its own port.
	if cfg.ListenPort != mesh.DefaultPort {
		t.Fatalf("listen port = %d, want %d", cfg.ListenPort, mesh.DefaultPort)
	}
	for _, want := range []string{
		"ip link add " + exits.Iface("nx") + " type wireguard", // client link
		"ip link add " + exits.Iface("nc") + " type wireguard", // exit side
		"-I STACKR-NAT 1 -o " + exits.Iface("nx"),
		"-A STACKR-XM-" + exits.Iface("nc"),
		"-o eth0 -j MASQUERADE", // uplink found from the route
	} {
		if run.count(want) == 0 {
			t.Errorf("no call containing %q in\n%s", want, strings.Join(run.calls, "\n"))
		}
	}
	// First tick done before ApplyMesh returned: the exit rung is routed.
	if run.count("ip rule add pref 10001 from 10.213.1.0/24 lookup 1001") != 1 {
		t.Errorf("ladder not routed over the exit:\n%s", strings.Join(run.calls, "\n"))
	}
	info, err := s.MeshInfo()
	if err != nil || info.WGPublic == "" || info.ExitPublic == "" || info.WGPublic == info.ExitPublic {
		t.Fatalf("info = %+v, %v", info, err)
	}
	if len(info.Ladders) != 1 || info.Ladders[0].State.NodeID != "nx" {
		t.Errorf("ladders = %+v", info.Ladders)
	}

	// The same push again changes nothing on the node.
	links := run.count("ip link add")
	if err := s.ApplyMesh(ctx, meshSpec()); err != nil {
		t.Fatal(err)
	}
	if run.count("ip link add") != links {
		t.Error("an unchanged push rebuilt a link")
	}

	// A new process on the same state dir restores wg, links and ladders.
	s.Stop()
	s2, run2, rec2 := newMeshServer(t, dir, &pingFake{})
	if err := s2.replayState(ctx); err != nil {
		t.Fatal(err)
	}
	cfg2, ok := rec2.Last()
	if !ok || cfg2.PrivateKey != cfg.PrivateKey {
		t.Errorf("replayed wg config = %+v", cfg2)
	}
	if run2.count("ip link add "+exits.Iface("nx")) != 1 || run2.count("ip link add "+exits.Iface("nc")) != 1 {
		t.Errorf("links not restored:\n%s", strings.Join(run2.calls, "\n"))
	}
	if run2.count("ip rule add pref 10001") != 1 {
		t.Errorf("ladder not restored:\n%s", strings.Join(run2.calls, "\n"))
	}
}

func TestReplayMesh(t *testing.T) {
	dir := t.TempDir()
	s, _, rec := newMeshServer(t, dir, &pingFake{})
	if err := s.ReplayMesh(); err != nil {
		t.Fatal(err)
	}
	if _, ok := rec.Last(); ok {
		t.Fatal("no saved mesh applied a config")
	}
	if err := s.ApplyMesh(context.Background(), meshSpec()); err != nil {
		t.Fatal(err)
	}
	want, _ := rec.Last()
	s.Stop()
	s2, _, rec2 := newMeshServer(t, dir, &pingFake{})
	if err := s2.ReplayMesh(); err != nil {
		t.Fatal(err)
	}
	got, ok := rec2.Last()
	if !ok || got.PrivateKey != want.PrivateKey || got.Iface != mesh.Iface {
		t.Errorf("replayed wg config = %+v, want %+v", got, want)
	}
}

func TestMeshFailsOverAndClears(t *testing.T) {
	ping := &pingFake{down: map[string]bool{exits.Iface("nx"): true}}
	s, run, _ := newMeshServer(t, t.TempDir(), ping)
	ctx := context.Background()
	if err := s.ApplyMesh(ctx, meshSpec()); err != nil {
		t.Fatal(err)
	}
	// The exit is down at the first tick, so the own uplink (second rung) is
	// live: the subject's rules are only removed, never added.
	if run.count("ip rule add pref 10001") != 0 {
		t.Errorf("routed over a dead exit:\n%s", strings.Join(run.calls, "\n"))
	}
	if st := mustInfo(t, s).Ladders[0].State; st.NodeID != "self" {
		t.Errorf("live rung = %+v", st)
	}

	// Dropping the ladder and the links clears everything.
	if err := s.ApplyMesh(ctx, MeshSpec{Address: meshSpec().Address, ListenPort: 51820}); err != nil {
		t.Fatal(err)
	}
	if run.count("ip link del "+exits.Iface("nx")) < 2 { // Up's quiet del, then Down
		t.Errorf("link not removed:\n%s", strings.Join(run.calls, "\n"))
	}
	if run.count("ip rule del pref 10000") == 0 {
		t.Error("ladder rules not cleared")
	}
	if len(mustInfo(t, s).Ladders) != 0 {
		t.Error("ladder still running")
	}
}

func mustInfo(t *testing.T, s *Server) MeshInfo {
	t.Helper()
	i, err := s.MeshInfo()
	if err != nil {
		t.Fatal(err)
	}
	return i
}

func TestIPTablesPushReassertsExitRules(t *testing.T) {
	s, run, _ := newMeshServer(t, t.TempDir(), &pingFake{})
	if err := s.ApplyMesh(context.Background(), meshSpec()); err != nil {
		t.Fatal(err)
	}
	before, links := run.count("-I STACKR-NAT 1 -o "+exits.Iface("nx")), run.count("ip link add")
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/v1/iptables", "text/plain", strings.NewReader("*nat\n:STACKR-NAT - [0:0]\nCOMMIT\n"))
	if err != nil || resp.StatusCode != 204 {
		t.Fatalf("push = %v, %v", resp, err)
	}
	if run.count("-I STACKR-NAT 1 -o "+exits.Iface("nx")) != before+1 {
		t.Error("exit rule not added back after the chain was redeclared")
	}
	if run.count("ip link add") != links {
		t.Error("reassert rebuilt a link")
	}
}

// A spec with NoUplink fences those env ranges off the uplink, a rebuilt
// DOCKER-USER gets the jump back, and dropping the field takes the fence away.
func TestMeshFence(t *testing.T) {
	s, run, spy := spiedServer(t, t.TempDir())
	ctx := context.Background()
	spec := meshSpec()
	spec.NoUplink = []string{"10.213.1.0/24"}
	if err := s.ApplyMesh(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fenceScript(spy), "-A STACKR-FENCE -s 10.213.1.0/24 -o eth0 -j DROP") {
		t.Errorf("no fence:\n%s", fenceScript(spy))
	}
	jumps, restores := run.count("-I DOCKER-USER 1 -j STACKR-FENCE"), fenceRestores(spy)
	if err := s.ApplyMesh(ctx, spec); err != nil || fenceRestores(spy) != restores {
		t.Errorf("unchanged push refilled the fence: %v", err)
	}
	if err := s.Reassert(ctx); err != nil || run.count("-I DOCKER-USER 1 -j STACKR-FENCE") != jumps+1 {
		t.Errorf("reassert did not put the jump back: %v", err)
	}
	spec.NoUplink = nil
	if err := s.ApplyMesh(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if run.count("-X STACKR-FENCE") != 1 {
		t.Errorf("fence not removed:\n%s", strings.Join(run.calls, "\n"))
	}
}

// spiedServer is a test server whose iptables-restore scripts are kept.
func spiedServer(t *testing.T, dir string) (*Server, *meshRunner, *holdSpy) {
	t.Helper()
	s, run, _ := newMeshServer(t, dir, &pingFake{})
	spy := &holdSpy{Runner: run}
	s.cfg.Runner = spy
	return s, run, spy
}

// fenceScript is the last fence restore the spy saw, "" when none.
func fenceScript(spy *holdSpy) string {
	var out string
	for _, s := range spy.scripts {
		if strings.Contains(s, ":"+exits.FenceChain+" ") {
			out = s
		}
	}
	return out
}

func fenceRestores(spy *holdSpy) int {
	n := 0
	for _, s := range spy.scripts {
		if strings.Contains(s, ":"+exits.FenceChain+" ") {
			n++
		}
	}
	return n
}

// wantNoFenceRemoval fails on any flush, delete or chain removal of the fence.
func wantNoFenceRemoval(t *testing.T, run *meshRunner) {
	t.Helper()
	for _, c := range run.calls {
		if strings.Contains(c, "-F STACKR-FENCE") || strings.Contains(c, "-X STACKR-FENCE") || strings.Contains(c, "-D DOCKER-USER -j STACKR-FENCE") {
			t.Errorf("fence taken down: %s", c)
		}
	}
}

// A forced exit's ranges are in the fence from the first apply, and the fence
// stays while the ladder switches its exit down and back.
func TestForcedExitFenceStaysThroughSwitch(t *testing.T) {
	ctx := context.Background()
	ping := &pingFake{down: map[string]bool{}}
	s, run, _ := newMeshServer(t, t.TempDir(), ping)
	spy := &holdSpy{Runner: run}
	s.cfg.Runner = spy
	if err := s.ApplyMesh(ctx, forcedSpec("nx")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fenceScript(spy), "-A STACKR-FENCE -s 10.213.1.0/24 -o eth0 -j DROP") {
		t.Fatalf("no fence for the forced env:\n%s", fenceScript(spy))
	}
	scripts := len(spy.scripts)
	run.calls = nil
	ping.set(exits.Iface("nx"), true)
	for range 3 { // failAfter
		_, _ = s.mesh.ladders[10000].l.Tick(ctx)
	}
	if run.count("blackhole") == 0 {
		t.Fatalf("the ladder did not switch:\n%s", strings.Join(run.calls, "\n"))
	}
	ping.set(exits.Iface("nx"), false)
	_, _ = s.mesh.ladders[10000].l.Tick(ctx)
	if run.count("lookup 1001") == 0 {
		t.Fatalf("the ladder did not switch back:\n%s", strings.Join(run.calls, "\n"))
	}
	wantNoFenceRemoval(t, run)
	if len(spy.scripts) != scripts || run.count("STACKR-FENCE") != 0 {
		t.Errorf("the fence was touched by the switch:\n%s", strings.Join(run.calls, "\n"))
	}
}

// An env whose ladder has an own line rung is not fenced.
func TestForcedFenceSkipsOwnLineEnv(t *testing.T) {
	s, _, spy := spiedServer(t, t.TempDir())
	spec := forcedSpec("nx", "ny")
	spec.Ladders[1].Rungs = append(spec.Ladders[1].Rungs, exits.Rung{NodeID: "self", Own: true, Target: "1.1.1.1"})
	if err := s.ApplyMesh(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	fence := fenceScript(spy)
	if !strings.Contains(fence, "-s 10.213.1.0/24 -o eth0 -j DROP") || strings.Contains(fence, "10.213.2.0/24") {
		t.Errorf("fence:\n%s", fence)
	}
}

// A range both forced and in NoUplink is in the fence once.
func TestForcedFenceNoUplinkOnce(t *testing.T) {
	s, _, spy := spiedServer(t, t.TempDir())
	spec := forcedSpec("nx")
	spec.NoUplink = []string{"10.213.1.0/24"}
	if err := s.ApplyMesh(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(fenceScript(spy), "-s 10.213.1.0/24 -o eth0 -j DROP"); n != 1 {
		t.Errorf("%d drops for one range:\n%s", n, fenceScript(spy))
	}
}

// A second forced env is added by one restore: the fence is never taken down.
func TestForcedFenceGrowsByRestore(t *testing.T) {
	ctx := context.Background()
	s, run, spy := applied(t, forcedSpec("nx"))
	if err := s.ApplyMesh(ctx, forcedSpec("nx", "ny")); err != nil {
		t.Fatal(err)
	}
	wantNoFenceRemoval(t, run)
	if fence := fenceScript(spy); !strings.Contains(fence, "10.213.1.0/24 -o eth0") || !strings.Contains(fence, "10.213.2.0/24 -o eth0") {
		t.Errorf("new fence:\n%s", fence)
	}
}

// A restore that fails leaves the old fence and nothing is taken down; the
// next good apply puts the new one in.
func TestForcedFenceFailedRestoreKeepsOld(t *testing.T) {
	ctx := context.Background()
	s, run, spy := applied(t, forcedSpec("nx"))
	s.cfg.Runner = failOn{spy, exits.FenceChain}
	if err := s.ApplyMesh(ctx, forcedSpec("nx", "ny")); err == nil {
		t.Fatal("apply did not fail")
	}
	wantNoFenceRemoval(t, run)
	s.cfg.Runner, spy.scripts = spy, nil
	if err := s.ApplyMesh(ctx, forcedSpec("nx", "ny")); err != nil {
		t.Fatal(err)
	}
	if fence := fenceScript(spy); !strings.Contains(fence, "10.213.2.0/24 -o eth0") || fenceRestores(spy) != 1 {
		t.Errorf("retry did not restore the new fence:\n%s", fence)
	}
}

// stuckFenceJump answers the read back of DOCKER-USER with the fence jump
// while *stuck is set, as a jump the kernel would not let go of.
type stuckFenceJump struct {
	Runner
	stuck *bool
}

func (f stuckFenceJump) Run(ctx context.Context, in []byte, name string, args ...string) ([]byte, error) {
	if *f.stuck && slicesHas(args, "-S") {
		return []byte("-A DOCKER-USER -j STACKR-FENCE\n"), nil
	}
	return f.Runner.Run(ctx, in, name, args...)
}

// failJump fails the fence's jump into DOCKER-USER while *on is set.
type failJump struct {
	Runner
	on *bool
}

func (f failJump) Run(ctx context.Context, in []byte, name string, args ...string) ([]byte, error) {
	if *f.on && slicesHas(args, "-I") && slicesHas(args, "DOCKER-USER") && slicesHas(args, exits.FenceChain) {
		return nil, errors.New("failed")
	}
	return f.Runner.Run(ctx, in, name, args...)
}

// A fence jump that stays after the removal fails the apply, and the next
// apply with the same spec runs the removal again.
func TestFenceRemovalChecksJump(t *testing.T) {
	ctx := context.Background()
	s, run, spy := applied(t, forcedSpec("nx"))
	stuck := true
	s.cfg.Runner = stuckFenceJump{Runner: spy, stuck: &stuck}
	if err := s.ApplyMesh(ctx, withOwn(forcedSpec("nx"))); err == nil {
		t.Fatal("a jump that stayed passed the removal")
	}
	stuck = false
	run.calls = nil
	if err := s.ApplyMesh(ctx, withOwn(forcedSpec("nx"))); err != nil {
		t.Fatal(err)
	}
	if run.count("-X STACKR-FENCE") != 1 {
		t.Errorf("removal not run again:\n%s", strings.Join(run.calls, "\n"))
	}
}

// The restore works and the jump fails: the old spec is applied again and its
// block is restored, not skipped as unchanged.
func TestFenceJumpFailureRetriesOldBlock(t *testing.T) {
	ctx := context.Background()
	s, _, spy := applied(t, forcedSpec("nx"))
	failing := true
	s.cfg.Runner = failJump{Runner: spy, on: &failing}
	if err := s.ApplyMesh(ctx, forcedSpec("nx", "ny")); err == nil {
		t.Fatal("apply did not fail")
	}
	failing = false
	s.cfg.Runner, spy.scripts = spy, nil
	if err := s.ApplyMesh(ctx, forcedSpec("nx")); err != nil {
		t.Fatal(err)
	}
	if fence := fenceScript(spy); !strings.Contains(fence, "10.213.1.0/24 -o eth0") || strings.Contains(fence, "10.213.2.0") {
		t.Errorf("old block not restored:\n%s", fence)
	}
}

// A new process does not know the fence it left in the kernel: an apply with
// nothing to fence still takes it down.
func TestFreshProcessClearsOldFence(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s, _, _ := newMeshServer(t, dir, &pingFake{})
	spec := meshSpec()
	spec.NoUplink = []string{"10.213.9.0/24"}
	if err := s.ApplyMesh(ctx, spec); err != nil {
		t.Fatal(err)
	}
	s.Stop()
	s2, run, _ := newMeshServer(t, dir, &pingFake{})
	if err := s2.ApplyMesh(ctx, meshSpec()); err != nil {
		t.Fatal(err)
	}
	if run.count("-X STACKR-FENCE") != 1 {
		t.Errorf("old fence left in place:\n%s", strings.Join(run.calls, "\n"))
	}
}

func TestMeshEndpoint(t *testing.T) {
	s, _, _ := newMeshServer(t, t.TempDir(), &pingFake{})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	b, _ := json.Marshal(meshSpec())
	resp, err := http.Post(srv.URL+"/v1/mesh", "application/json", bytes.NewReader(b))
	if err != nil || resp.StatusCode != 204 {
		t.Fatalf("POST /v1/mesh = %v, %v", resp, err)
	}
	var info MeshInfo
	resp, err = http.Get(srv.URL + "/v1/mesh")
	if err != nil || json.NewDecoder(resp.Body).Decode(&info) != nil || info.WGPublic == "" {
		t.Fatalf("GET /v1/mesh = %+v, %v", info, err)
	}

	// No applier: 501, like /v1/wg.
	bare := httptest.NewServer(New(Config{StateDir: t.TempDir(), Runner: &meshRunner{}}).Handler())
	defer bare.Close()
	resp, _ = http.Post(bare.URL+"/v1/mesh", "application/json", bytes.NewReader(b))
	if resp.StatusCode != 501 {
		t.Errorf("without wg = %d, want 501", resp.StatusCode)
	}
}

// A new process whose first push differs from what the last run left (the
// panel's own node after an upgrade) tears down the old serve and drops the
// old ladder's rules, after the new ladder has routed its env.
func TestFirstPushClearsWhatTheLastRunLeft(t *testing.T) {
	dir, ctx := t.TempDir(), context.Background()
	s, _, _ := newMeshServer(t, dir, &pingFake{})
	if err := s.ApplyMesh(ctx, meshSpec()); err != nil {
		t.Fatal(err)
	}
	s.Stop()
	next := meshSpec()
	next.Serves[0].Iface = exits.ServeIface("nc")
	next.Ladders[0].Subject.PrefBase = 10002
	s2, run, _ := newMeshServer(t, dir, &pingFake{})
	if err := s2.ApplyMesh(ctx, next); err != nil {
		t.Fatal(err)
	}
	added, dropped := -1, -1
	for i, c := range run.calls {
		switch c {
		case "ip rule add pref 10003 from 10.213.1.0/24 lookup 1001":
			added = i
		case "ip rule del pref 10000":
			dropped = i
		}
	}
	if added < 0 || dropped < added || run.count("ip rule del pref 10001") != 1 {
		t.Errorf("new rule at %d, old dropped at %d:\n%s", added, dropped, strings.Join(run.calls, "\n"))
	}
	if !downBeforeUp(run, exits.Iface("nc"), exits.ServeIface("nc")) {
		t.Errorf("old serve not torn down before the new one binds its port:\n%s", strings.Join(run.calls, "\n"))
	}
	// the unchanged link is built again: a reboot may have taken it
	if run.count("ip link add "+exits.Iface("nx")) != 1 {
		t.Error("the link was not rebuilt")
	}

	// Within one process too: a renamed serve (same port) goes before its
	// successor comes up.
	again := next
	again.Serves = append([]exits.Serve(nil), next.Serves...)
	again.Serves[0].Iface = exits.Iface("nc")
	run.mu.Lock()
	run.calls = nil
	run.mu.Unlock()
	if err := s2.ApplyMesh(ctx, again); err != nil {
		t.Fatal(err)
	}
	if !downBeforeUp(run, exits.ServeIface("nc"), exits.Iface("nc")) || run.count("ip link add "+exits.Iface("nx")) != 0 {
		t.Errorf("rename in one process:\n%s", strings.Join(run.calls, "\n"))
	}
}

// downBeforeUp reports whether old was deleted before new was added.
func downBeforeUp(run *meshRunner, old, new string) bool {
	run.mu.Lock()
	defer run.mu.Unlock()
	del, add := -1, -1
	for i, c := range run.calls {
		if c == "ip link del "+old && del < 0 {
			del = i
		}
		if c == "ip link add "+new+" type wireguard" {
			add = i
		}
	}
	return del >= 0 && add > del
}

// A failed ping is one line in the ladder's reason, never ping's raw output.
func TestPingErrOneLine(t *testing.T) {
	loss := "PING 1.1.1.1 (1.1.1.1) 56(84) bytes of data.\n\n--- 1.1.1.1 ping statistics ---\n1 packets transmitted, 0 received, 100% packet loss, time 0ms\n"
	for _, c := range []struct{ out, want string }{
		{loss, "no reply to ping"},
		{"ping: SO_BINDTODEVICE wgx-1: No such device\n", "ping: SO_BINDTODEVICE wgx-1: No such device"},
		{"", "ping: exit status 2"},
	} {
		if got := pingErr([]byte(c.out), errors.New("exit status 2")).Error(); got != c.want {
			t.Errorf("pingErr(%q) = %q, want %q", c.out, got, c.want)
		}
	}
}

// callIndex is the first recorded command equal to c, -1 when none ran.
func callIndex(calls []string, c string) int {
	for i, x := range calls {
		if x == c {
			return i
		}
	}
	return -1
}

const replyRule = "ip rule add pref 9999 fwmark 0x4f00 lookup main"

// A forced env's reply rules go in before its ladder routes it.
func TestPortRepliesBeforeLadder(t *testing.T) {
	s, run, _ := newMeshServer(t, t.TempDir(), &pingFake{})
	if err := s.ApplyMesh(context.Background(), forcedSpec("nx")); err != nil {
		t.Fatal(err)
	}
	reply, ladder := callIndex(run.calls, replyRule), callIndex(run.calls, "ip rule add pref 10000 from 10.213.1.0/24 lookup main suppress_prefixlength 0")
	if reply < 0 || ladder < 0 || reply > ladder {
		t.Errorf("reply rule at %d, ladder at %d:\n%s", reply, ladder, strings.Join(run.calls, "\n"))
	}
	if run.count("-A PREROUTING -j STACKR-REPLY") != 1 {
		t.Errorf("jump not appended once:\n%s", strings.Join(run.calls, "\n"))
	}
}

// An env with an own line rung gets them too; a node without ladders does not.
func TestPortRepliesOnlyWithLadders(t *testing.T) {
	s, run, _ := newMeshServer(t, t.TempDir(), &pingFake{})
	if err := s.ApplyMesh(context.Background(), meshSpec()); err != nil {
		t.Fatal(err)
	}
	if run.count(replyRule) != 1 {
		t.Errorf("own line env has no reply rule:\n%s", strings.Join(run.calls, "\n"))
	}
	s2, run2, _ := newMeshServer(t, t.TempDir(), &pingFake{})
	if err := s2.ApplyMesh(context.Background(), MeshSpec{Address: meshSpec().Address, ListenPort: 51820}); err != nil {
		t.Fatal(err)
	}
	if run2.count("STACKR-REPLY") != 0 || run2.count("fwmark 0x4f00") != 0 {
		t.Errorf("node without ladders runs reply rules:\n%s", strings.Join(run2.calls, "\n"))
	}
}

// An unchanged push runs no reply command.
func TestPortRepliesUnchangedPushRunsNothing(t *testing.T) {
	ctx := context.Background()
	s, run, _ := newMeshServer(t, t.TempDir(), &pingFake{})
	if err := s.ApplyMesh(ctx, forcedSpec("nx")); err != nil {
		t.Fatal(err)
	}
	run.calls = nil
	if err := s.ApplyMesh(ctx, forcedSpec("nx")); err != nil {
		t.Fatal(err)
	}
	if run.count("STACKR-REPLY") != 0 || run.count("fwmark 0x4f00") != 0 {
		t.Errorf("unchanged push ran reply commands:\n%s", strings.Join(run.calls, "\n"))
	}
}

// A reassert puts a missing jump back.
func TestPortRepliesReassert(t *testing.T) {
	ctx := context.Background()
	s, run, _ := newMeshServer(t, t.TempDir(), &pingFake{})
	if err := s.ApplyMesh(ctx, forcedSpec("nx")); err != nil {
		t.Fatal(err)
	}
	run.calls = nil
	if err := s.Reassert(ctx); err != nil {
		t.Fatal(err)
	}
	if run.count("-A PREROUTING -j STACKR-REPLY") != 1 {
		t.Errorf("reassert did not put the jump back:\n%s", strings.Join(run.calls, "\n"))
	}
}

// A new process on the same state dir runs the reply rules again.
func TestPortRepliesAfterRestart(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s, _, _ := newMeshServer(t, dir, &pingFake{})
	if err := s.ApplyMesh(ctx, forcedSpec("nx")); err != nil {
		t.Fatal(err)
	}
	s.Stop()
	s2, run, _ := newMeshServer(t, dir, &pingFake{})
	if err := s2.ApplyMesh(ctx, forcedSpec("nx")); err != nil {
		t.Fatal(err)
	}
	if run.count(replyRule) != 1 {
		t.Errorf("restarted process did not run the reply rules:\n%s", strings.Join(run.calls, "\n"))
	}
}

// A failing reply rule is logged: the exits, the fence and the hold end up as
// without it, and the apply is good.
func TestPortRepliesFailureKeepsExits(t *testing.T) {
	ctx := context.Background()
	s, run, spy := spiedServer(t, t.TempDir())
	s.cfg.Runner = failOn{spy, "STACKR-REPLY"}
	spec := forcedSpec("nx")
	spec.NoUplink = []string{"10.213.9.0/24"}
	if err := s.ApplyMesh(ctx, spec); err != nil {
		t.Fatalf("a failing reply rule failed the apply: %v", err)
	}
	if run.count("STACKR-REPLY") == 0 {
		t.Error("no reply rule was tried")
	}
	if len(mustInfo(t, s).Ladders) != 1 || run.count("ip rule add pref 10000") == 0 {
		t.Error("ladder not routed")
	}
	if !strings.Contains(fenceScript(spy), "10.213.9.0/24 -o eth0") {
		t.Errorf("fence missing:\n%s", fenceScript(spy))
	}
	if run.count(holdFlush) != 1 {
		t.Error("hold not lifted")
	}
	if _, err := os.Stat(s.meshPath()); err != nil {
		t.Errorf("spec not saved: %v", err)
	}
}

// failRead fails every read back of the filter table (iptables -S) while *on.
type failRead struct {
	Runner
	on *bool
}

func (f failRead) Run(ctx context.Context, in []byte, name string, args ...string) ([]byte, error) {
	if *f.on && slicesHas(args, "-S") {
		return nil, errors.New("failed")
	}
	return f.Runner.Run(ctx, in, name, args...)
}

// readOut answers the read back of the filter table with out.
type readOut struct {
	Runner
	out string
}

func (f readOut) Run(ctx context.Context, in []byte, name string, args ...string) ([]byte, error) {
	if slicesHas(args, "-S") {
		return []byte(f.out), nil
	}
	return f.Runner.Run(ctx, in, name, args...)
}

// dropReplyRule refuses the reply rule add without an error to the caller,
// as a kernel that refuses it quietly would look.
type dropReplyRule struct {
	Runner
	on *bool
}

func (f dropReplyRule) Run(ctx context.Context, in []byte, name string, args ...string) ([]byte, error) {
	if *f.on && name+" "+strings.Join(args, " ") == replyRule {
		return nil, errors.New("refused")
	}
	return f.Runner.Run(ctx, in, name, args...)
}

// A failed read back fails the removal and leaves the block as it was.
func TestFenceRemovalReadFails(t *testing.T) {
	ctx := context.Background()
	s, _, spy := applied(t, forcedSpec("nx"))
	failing := true
	s.cfg.Runner = failRead{Runner: spy, on: &failing}
	if err := s.ApplyMesh(ctx, withOwn(forcedSpec("nx"))); err == nil {
		t.Fatal("a failed read back passed the removal")
	}
	if s.mesh.fenceSure || len(s.mesh.fence.Sources) != 1 {
		t.Errorf("fence sure %v, sources %v", s.mesh.fenceSure, s.mesh.fence.Sources)
	}
}

// The removal runs again on the next apply after a failed read back.
func TestFenceRemovalRetriedAfterFailedRead(t *testing.T) {
	ctx := context.Background()
	s, run, spy := applied(t, forcedSpec("nx"))
	failing := true
	s.cfg.Runner = failRead{Runner: spy, on: &failing}
	if err := s.ApplyMesh(ctx, withOwn(forcedSpec("nx"))); err == nil {
		t.Fatal("apply did not fail")
	}
	failing = false
	s.cfg.Runner = spy
	run.calls = nil
	if err := s.ApplyMesh(ctx, withOwn(forcedSpec("nx"))); err != nil {
		t.Fatal(err)
	}
	if run.count("-X STACKR-FENCE") != 1 || !s.mesh.fenceSure || len(s.mesh.fence.Sources) != 0 {
		t.Errorf("removal not run again:\n%s", strings.Join(run.calls, "\n"))
	}
}

// Only the whole line -A DOCKER-USER -j STACKR-FENCE is the jump, not a chain
// with a longer name.
func TestFenceReadMatchesExactLine(t *testing.T) {
	ctx := context.Background()
	s, _, spy := applied(t, forcedSpec("nx"))
	s.cfg.Runner = readOut{Runner: spy, out: "-A DOCKER-USER -j STACKR-FENCE2\n"}
	if err := s.ApplyMesh(ctx, withOwn(forcedSpec("nx"))); err != nil {
		t.Fatalf("a longer chain name stopped the removal: %v", err)
	}
	if !s.mesh.fenceSure {
		t.Error("fence not known after the removal")
	}
}

// A block emptied behind the worker's back is restored by reassert, contents
// and jump.
func TestReassertRefillsBlock(t *testing.T) {
	s, run, spy := applied(t, forcedSpec("nx"))
	if err := s.Reassert(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fenceScript(spy), "-A STACKR-FENCE -s 10.213.1.0/24 -o eth0 -j DROP") {
		t.Errorf("block not restored:\n%s", fenceScript(spy))
	}
	if run.count("-I DOCKER-USER 1 -j STACKR-FENCE") != 1 {
		t.Errorf("jump not put back:\n%s", strings.Join(run.calls, "\n"))
	}
}

// A refill that fails (no DOCKER-USER after a flush) is reported, and the rules
// that do not need it come back all the same, the block on the next tick.
func TestReassertGoesOnWithoutTheBlock(t *testing.T) {
	ctx := context.Background()
	s, run, spy := applied(t, forcedSpec("nx"))
	run.calls = nil
	s.cfg.Runner = failOn{spy, "-I DOCKER-USER 1 -j " + exits.FenceChain}
	if err := s.Reassert(ctx); err == nil {
		t.Error("the failed refill was not reported")
	}
	for _, want := range []string{"-I STACKR-NAT 1 -o " + exits.Iface("nx"), "-A PREROUTING -j STACKR-REPLY"} {
		if run.count(want) != 1 {
			t.Errorf("not put back: %s", want)
		}
	}
	s.cfg.Runner, spy.scripts = spy, nil
	if err := s.Reassert(ctx); err != nil || fenceRestores(spy) != 1 {
		t.Errorf("next tick did not refill the block: %v", err)
	}
}

// While the kernel's fence is not known, reassert leaves it alone.
func TestReassertLeavesUnsureBlock(t *testing.T) {
	s, run, spy := applied(t, forcedSpec("nx"))
	s.mesh.fenceSure = false
	if err := s.Reassert(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fenceRestores(spy) != 0 || run.count("STACKR-FENCE") != 0 {
		t.Errorf("reassert touched an unsure block:\n%s", strings.Join(run.calls, "\n"))
	}
}

// A reply rule the kernel does not list is logged: replySure stays false and
// the upkeep puts it in.
func TestPortReplyRuleMissing(t *testing.T) {
	ctx := context.Background()
	s, run, _ := newMeshServer(t, t.TempDir(), &pingFake{})
	refused := true
	s.cfg.Runner = dropReplyRule{Runner: run, on: &refused}
	if err := s.ApplyMesh(ctx, forcedSpec("nx")); err != nil {
		t.Fatal(err)
	}
	if s.mesh.replySure {
		t.Fatal("replySure without the rule listed")
	}
	refused = false
	s.cfg.Runner = run
	if err := s.Reassert(ctx); err != nil {
		t.Fatal(err)
	}
	if !s.mesh.replySure || run.count(replyRule) != 1 {
		t.Errorf("the upkeep did not put the rule in:\n%s", strings.Join(run.calls, "\n"))
	}
}

// newExit is an exit of an env that has no ladder, its link add can fail.
func newExit(name string) exits.Link {
	return exits.Link{Iface: exits.Iface(name), Port: 52009, PeerKey: "xk", Endpoint: "10.207.255.2:52009",
		Addr: "10.251.9.1/30", Table: 1009, Sources: []string{"10.213.5.0/24"}}
}

// An env that gets its own line is let out of the block before a later step
// fails, and a refill after that does not put its range back.
func TestFenceShrinksBeforeFailedApply(t *testing.T) {
	ctx := context.Background()
	s, _, spy := applied(t, forcedSpec("nx", "ny"))
	to := withOwn(forcedSpec("nx", "ny"))
	to.Links = append(to.Links, newExit("nz"))
	s.cfg.Runner = failOn{spy, "ip link add " + exits.Iface("nz")}
	if err := s.ApplyMesh(ctx, to); err == nil {
		t.Fatal("apply did not fail")
	}
	s.cfg.Runner = spy
	if want := []string{"10.213.2.0/24"}; !slices.Equal(s.mesh.fence.Sources, want) {
		t.Fatalf("block %v, want %v", s.mesh.fence.Sources, want)
	}
	if err := s.Reassert(ctx); err != nil {
		t.Fatal(err)
	}
	if script := fenceScript(spy); !strings.Contains(script, "-s 10.213.2.0/24") || strings.Contains(script, "-s 10.213.1.0/24") {
		t.Fatalf("refill:\n%s", script)
	}
}

// Same as TestFenceShrinksBeforeFailedApply, on a fresh process that only has
// the saved mesh.
func TestFenceShrinksBeforeFailedApplyFresh(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	first, _, _ := newMeshServer(t, dir, &pingFake{})
	if err := first.ApplyMesh(ctx, forcedSpec("nx", "ny")); err != nil {
		t.Fatal(err)
	}
	s, _, _ := newMeshServer(t, dir, &pingFake{})
	spy := &holdSpy{Runner: s.cfg.Runner}
	to := withOwn(forcedSpec("nx", "ny"))
	to.Links = append(to.Links, newExit("nz"))
	s.cfg.Runner = failOn{spy, "ip link add " + exits.Iface("nz")}
	if err := s.ApplyMesh(ctx, to); err == nil {
		t.Fatal("apply did not fail")
	}
	if script := fenceScript(spy); !strings.Contains(script, "-s 10.213.2.0/24") || strings.Contains(script, "-s 10.213.1.0/24") {
		t.Fatalf("block:\n%s", script)
	}
}

// An env whose ladder goes away is in neither the block nor the hold when a
// later step fails.
func TestGoneLadderLeavesBlockAndHold(t *testing.T) {
	ctx := context.Background()
	s, _, spy := applied(t, forcedSpec("nx", "ny"))
	to := forcedSpec("nx")
	to.Links = append(to.Links, newExit("nz"))
	s.cfg.Runner = failOn{spy, "ip link add " + exits.Iface("nz")}
	if err := s.ApplyMesh(ctx, to); err == nil {
		t.Fatal("apply did not fail")
	}
	if want := []string{"10.213.1.0/24"}; !slices.Equal(s.mesh.fence.Sources, want) {
		t.Fatalf("block %v, want %v", s.mesh.fence.Sources, want)
	}
	if spy.held() != "" {
		t.Fatalf("held %q", spy.held())
	}
}

// An env that goes from forced to no uplink stays in the block when a later
// step fails, and is held while its ladder is gone.
func TestForcedToNoUplinkStaysBlocked(t *testing.T) {
	ctx := context.Background()
	s, _, spy := applied(t, forcedSpec("nx"))
	to := forcedSpec("nx")
	to.Ladders, to.NoUplink = nil, []string{"10.213.1.0/24"}
	to.Links = append(to.Links, newExit("nz"))
	s.cfg.Runner = failOn{spy, "ip link add " + exits.Iface("nz")}
	if err := s.ApplyMesh(ctx, to); err == nil {
		t.Fatal("apply did not fail")
	}
	if want := []string{"10.213.1.0/24"}; !slices.Equal(s.mesh.fence.Sources, want) {
		t.Fatalf("block %v, want %v", s.mesh.fence.Sources, want)
	}
	if spy.held() != "10.213.1.0/24" {
		t.Fatalf("held %q", spy.held())
	}
}

// A new forced env is in the block before its ladder runs.
func TestNewForcedEnvNotFencedBeforeLadder(t *testing.T) {
	ctx := context.Background()
	s, _, spy := applied(t, forcedSpec("nx"))
	to := forcedSpec("nx", "ny")
	s.cfg.Runner = failOn{spy, "ip link add " + exits.Iface("ny")}
	if err := s.ApplyMesh(ctx, to); err == nil {
		t.Fatal("apply did not fail")
	}
	if script := fenceScript(spy); !strings.Contains(script, "-s 10.213.2.0/24") {
		t.Fatalf("block:\n%s", script)
	}
}
