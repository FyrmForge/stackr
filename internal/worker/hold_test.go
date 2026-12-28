package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/exits"
)

const holdFlush = "-F STACKR-EXITHOLD"

// A good apply lifts the boot hold and marks the saved mesh as one to hold; a
// failed apply leaves the hold alone.
func TestApplyMeshLiftsHold(t *testing.T) {
	ctx := context.Background()
	s, run, _ := newMeshServer(t, t.TempDir(), &pingFake{})
	if err := s.ApplyMesh(ctx, exitOnlySpec()); err != nil {
		t.Fatal(err)
	}
	if run.count(holdFlush) != 1 || run.count("-D DOCKER-USER -j STACKR-EXITHOLD") != 1 {
		t.Errorf("hold not lifted:\n%s", strings.Join(run.calls, "\n"))
	}
	lift := slices.Index(run.calls, "iptables -w 5 -D DOCKER-USER -j STACKR-EXITHOLD")
	routed := slices.Index(run.calls, "ip rule add pref 10001 from 10.213.1.0/24 lookup 1001")
	if routed < 0 || lift < routed {
		t.Errorf("lift at %d, last exit rule at %d", lift, routed)
	}
	b, err := os.ReadFile(s.meshPath())
	if err != nil || !strings.Contains(string(b), `"hold":true`) {
		t.Errorf("saved mesh = %s, %v", b, err)
	}

	s2, run2, _ := newMeshServer(t, t.TempDir(), &pingFake{})
	s2.cfg.Runner = failOn{run2, "ip link add"}
	if err := s2.ApplyMesh(ctx, exitOnlySpec()); err == nil {
		t.Fatal("apply did not fail")
	}
	if run2.count(holdFlush) != 0 {
		t.Error("a failed apply lifted the hold")
	}
}

// A jump that will not come out fails the apply, so it is tried again.
func TestApplyMeshReportsStuckHold(t *testing.T) {
	s, run, _ := newMeshServer(t, t.TempDir(), &pingFake{})
	s.cfg.Runner = stuckHold{run}
	if err := s.ApplyMesh(context.Background(), meshSpec()); err == nil {
		t.Fatal("a held node applied as good")
	}
}

type stuckHold struct{ Runner }

func (h stuckHold) Run(ctx context.Context, in []byte, name string, args ...string) ([]byte, error) {
	out, err := h.Runner.Run(ctx, in, name, args...)
	if slices.Contains(args, "-S") {
		return []byte("-A DOCKER-USER -j STACKR-EXITHOLD\n"), err
	}
	return out, err
}

// What C11 asks: an empty spec does not count as a saved mesh.
func TestHasSavedMesh(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s, _, _ := newMeshServer(t, dir, &pingFake{})
	want := func(w bool) {
		t.Helper()
		if got, err := HasSavedMesh(dir); got != w || err != nil {
			t.Fatalf("HasSavedMesh = %v, %v, want %v", got, err, w)
		}
	}
	want(false)
	if err := s.ApplyMesh(ctx, exitOnlySpec()); err != nil {
		t.Fatal(err)
	}
	want(true)
	if err := s.ApplyMesh(ctx, MeshSpec{}); err != nil {
		t.Fatal(err)
	}
	want(false)
}

type failOn struct {
	Runner
	sub string
}

func (f failOn) Run(ctx context.Context, in []byte, name string, args ...string) ([]byte, error) {
	out, err := f.Runner.Run(ctx, in, name, args...)
	if strings.Contains(name+" "+strings.Join(args, " ")+" "+string(in), f.sub) {
		return nil, errors.New("failed")
	}
	return out, err
}

// The replay holds first, before anything that can fail, and lifts once the
// exits are back.
func TestReplayHoldsFirst(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s, _, _ := newMeshServer(t, dir, &pingFake{})
	if err := s.ApplyMesh(ctx, exitOnlySpec()); err != nil {
		t.Fatal(err)
	}
	s.Stop()
	first := []string{"iptables-restore -w 5 --noflush",
		"iptables -w 5 -C DOCKER-USER -j STACKR-EXITHOLD", "iptables -w 5 -I DOCKER-USER 1 -j STACKR-EXITHOLD"}

	s2, run, _ := newMeshServer(t, dir, &pingFake{})
	if err := s2.replayState(ctx); err != nil {
		t.Fatal(err)
	}
	if len(run.calls) < 3 || !slices.Equal(run.calls[:3], first) {
		t.Fatalf("replay starts with %q", run.calls[:min(3, len(run.calls))])
	}
	if run.count(holdFlush) != 1 {
		t.Error("replay did not lift the hold")
	}

	// a damaged applied state stops the replay, not the hold
	if err := os.WriteFile(s.statePath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	s4, run4, _ := newMeshServer(t, dir, &pingFake{})
	if err := s4.replayState(ctx); err == nil {
		t.Fatal("damaged state replayed")
	}
	if !slices.Equal(run4.calls, first) {
		t.Fatalf("damaged state: %q", run4.calls)
	}
}

const (
	suppressRule = "10000:\tfrom 10.213.1.0/24 lookup main suppress_prefixlength 0\n"
	tableRule    = "10001:\tfrom 10.213.1.0/24 lookup 1001\n"
)

// ruleShow answers `ip rule show`.
type ruleShow struct {
	Runner
	out string
	err error
}

func (r ruleShow) Run(ctx context.Context, in []byte, name string, args ...string) ([]byte, error) {
	out, err := r.Runner.Run(ctx, in, name, args...)
	if name == "ip" && slices.Equal(args, []string{"rule", "show"}) {
		return []byte(r.out), r.err
	}
	return out, err
}

// The panel's own node brings back the interface only, and holds until a push
// also when the last run's rules are still there: their table may be empty.
func TestReplayMeshAlwaysHolds(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s, _, _ := newMeshServer(t, dir, &pingFake{})
	if err := s.ApplyMesh(ctx, exitOnlySpec()); err != nil {
		t.Fatal(err)
	}
	s.Stop()
	s2, run2, _ := newMeshServer(t, dir, &pingFake{})
	s2.cfg.Runner = ruleShow{run2, suppressRule + tableRule, nil}
	if err := s2.ReplayMesh(); err != nil {
		t.Fatal(err)
	}
	if run2.count("iptables-restore") != 1 || run2.count(holdFlush) != 0 {
		t.Errorf("not held: %q", run2.calls)
	}
	s2.Stop()

	// an env that may use the own line has no rules while it does: nothing to hold
	own := t.TempDir()
	s3, _, _ := newMeshServer(t, own, &pingFake{})
	if err := s3.ApplyMesh(ctx, meshSpec()); err != nil {
		t.Fatal(err)
	}
	s3.Stop()
	s4, run, _ := newMeshServer(t, own, &pingFake{})
	if err := s4.ReplayMesh(); err != nil {
		t.Fatal(err)
	}
	if run.count("iptables") != 0 {
		t.Errorf("own line allowed: %q", run.calls)
	}
}

// The first apply of a process rebuilds links and rules: held from before the
// first of them until the end, and not again by later applies.
func TestFreshApplyHoldsWhileRebuilding(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s, _, _ := newMeshServer(t, dir, &pingFake{})
	if err := s.ApplyMesh(ctx, exitOnlySpec()); err != nil {
		t.Fatal(err)
	}
	s.Stop()
	s2, run, _ := newMeshServer(t, dir, &pingFake{})
	if err := s2.ApplyMesh(ctx, exitOnlySpec()); err != nil {
		t.Fatal(err)
	}
	held := slices.Index(run.calls, "iptables -w 5 -I DOCKER-USER 1 -j STACKR-EXITHOLD")
	changed := slices.IndexFunc(run.calls, func(c string) bool {
		return strings.HasPrefix(c, "ip link") || strings.HasPrefix(c, "ip rule") || ruleChange(c)
	})
	lift := slices.Index(run.calls, "iptables -w 5 "+holdFlush)
	if held < 0 || held > changed || lift < changed {
		t.Fatalf("hold at %d, first change at %d, lift at %d:\n%s", held, changed, lift, strings.Join(run.calls, "\n"))
	}
	n := run.count("iptables-restore")
	if err := s2.ApplyMesh(ctx, exitOnlySpec()); err != nil {
		t.Fatal(err)
	}
	if run.count("iptables-restore") != n {
		t.Error("a later apply held again")
	}

	// the ladder's first tick cannot set its rules: the hold stays
	s3, run3, _ := newMeshServer(t, dir, &pingFake{})
	s3.cfg.Runner = failOn{run3, "ip rule add"}
	if err := s3.ApplyMesh(ctx, exitOnlySpec()); err == nil {
		t.Fatal("apply did not fail")
	}
	if run3.count("iptables-restore") != 2 || // the block and the hold
		run3.count(holdFlush) != 0 {
		t.Errorf("failed tick: %q", run3.calls)
	}
}

// userChain is DOCKER-USER, enough of iptables to see the order of its jumps.
type userChain struct {
	rules   []string
	deletes int
}

func (u *userChain) Run(_ context.Context, _ []byte, _ string, args ...string) ([]byte, error) {
	op, rest := args[4], args[6:]
	switch op {
	case "-S":
		out := "-N DOCKER-USER\n"
		for _, r := range u.rules {
			out += "-A DOCKER-USER " + r + "\n"
		}
		return []byte(out), nil
	case "-D":
		i := slices.Index(u.rules, strings.Join(rest, " "))
		if i < 0 {
			return nil, errors.New("no rule")
		}
		u.rules, u.deletes = slices.Delete(u.rules, i, i+1), u.deletes+1
	case "-I":
		pos, err := strconv.Atoi(rest[0])
		if err != nil || pos-1 > len(u.rules) {
			return nil, errors.New("index too big")
		}
		u.rules = slices.Insert(u.rules, pos-1, strings.Join(rest[1:], " "))
	}
	return nil, nil
}

func TestJumpsFirstKeepsHoldFirst(t *testing.T) {
	const jumps = "*filter\n-I DOCKER-USER 1 -j STACKR-FWD\nCOMMIT\n"
	hold, fwd, fence := "-j STACKR-EXITHOLD", "-j STACKR-FWD", "-j "+exits.FenceChain
	u := &userChain{rules: []string{hold, "-j RETURN", fwd}}
	s := &Server{cfg: Config{Runner: u}}
	if err := s.jumpsFirst(context.Background(), jumps); err != nil {
		t.Fatal(err)
	}
	if want := []string{hold, fwd, "-j RETURN"}; !slices.Equal(u.rules, want) {
		t.Fatalf("DOCKER-USER = %q", u.rules)
	}
	u.deletes = 0
	if err := s.jumpsFirst(context.Background(), jumps); err != nil || u.deletes != 0 {
		t.Fatalf("a settled chain was touched: %d deletes, %v", u.deletes, err)
	}
	// a copy above the hold is still a stray copy
	u.rules = []string{fwd, hold, fwd, fence}
	if err := s.jumpsFirst(context.Background(), jumps); err != nil {
		t.Fatal(err)
	}
	if want := []string{hold, fwd, fence}; !slices.Equal(u.rules, want) {
		t.Fatalf("DOCKER-USER = %q", u.rules)
	}
}

const holdJump = "iptables -w 5 -I DOCKER-USER 1 -j STACKR-EXITHOLD"

// forcedSpec has one env per exit id, each with that exit alone.
func forcedSpec(exitOfEnv ...string) MeshSpec {
	m := meshSpec()
	m.Links, m.Serves, m.Ladders = nil, nil, nil
	for i, x := range exitOfEnv {
		src, iface := fmt.Sprintf("10.213.%d.0/24", i+1), exits.Iface(x)
		j := slices.IndexFunc(m.Links, func(l exits.Link) bool { return l.Iface == iface })
		if j < 0 {
			j, m.Links = len(m.Links), append(m.Links, exits.Link{Iface: iface, Port: 52001 + i, PeerKey: "xk",
				Endpoint: "10.207.255.2:52001", Addr: fmt.Sprintf("10.251.%d.1/30", i), Table: 1001 + i})
		}
		m.Links[j].Sources = append(m.Links[j].Sources, src)
		m.Ladders = append(m.Ladders, LadderSpec{
			Subject: exits.Subject{Sources: []string{src}, PrefBase: 10000 + 2*i},
			Rungs:   []exits.Rung{{NodeID: x, Iface: iface, Table: m.Links[j].Table, Target: "10.251.0.2"}},
		})
	}
	return m
}

// holdSpy keeps the chain scripts the hold writes.
type holdSpy struct {
	Runner
	scripts []string
}

func (h *holdSpy) Run(ctx context.Context, in []byte, name string, args ...string) ([]byte, error) {
	if name == "iptables-restore" {
		h.scripts = append(h.scripts, string(in))
	}
	return h.Runner.Run(ctx, in, name, args...)
}

// held is what the last hold script drops, "" when there was none.
func (h *holdSpy) held() string {
	var hold string
	for _, s := range h.scripts {
		if strings.Contains(s, ":"+HoldChain+" ") {
			hold = s
		}
	}
	var out []string
	for _, l := range strings.Split(hold, "\n") {
		if f := strings.Fields(l); len(f) == 6 && f[5] == "DROP" {
			out = append(out, f[3])
		}
	}
	return strings.Join(out, " ")
}

// applied is a server that has applied spec, with its records emptied.
func applied(t *testing.T, spec MeshSpec) (*Server, *meshRunner, *holdSpy) {
	t.Helper()
	s, run, _ := newMeshServer(t, t.TempDir(), &pingFake{})
	spy := &holdSpy{Runner: run}
	s.cfg.Runner = spy
	if err := s.ApplyMesh(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	spy.scripts = nil
	run.mu.Lock()
	run.calls = nil
	run.mu.Unlock()
	return s, run, spy
}

// wantHeld checks that exactly want was held, from before the first link or
// rule command, and lifted after the last one.
func wantHeld(t *testing.T, run *meshRunner, spy *holdSpy, want string) {
	t.Helper()
	if got := spy.held(); got != want {
		t.Fatalf("held %q, want %q", got, want)
	}
	change := func(c string) bool {
		return strings.HasPrefix(c, "ip link") || strings.HasPrefix(c, "ip rule") || strings.HasPrefix(c, "ip route")
	}
	held, first := slices.Index(run.calls, holdJump), slices.IndexFunc(run.calls, change)
	lift, last := slices.Index(run.calls, "iptables -w 5 "+holdFlush), -1
	for i, c := range run.calls {
		if change(c) {
			last = i
		}
	}
	if held < 0 || held > first || lift < last {
		t.Fatalf("hold at %d, changes %d to %d, lift at %d:\n%s", held, first, last, lift, strings.Join(run.calls, "\n"))
	}
}

// A later apply holds only the envs it is about to disturb.
func TestApplyMeshHoldsWhatItDisturbs(t *testing.T) {
	gone := forcedSpec("nx")
	gone.Links, gone.Ladders[0].Rungs = nil, nil
	moved := forcedSpec("nx", "ny")
	moved.Links[0].Endpoint = "10.207.255.3:52001"
	// one env with two exits: the first ladder routes through nx and ny
	twoExit := forcedSpec("nx", "ny")
	twoExit.Ladders = twoExit.Ladders[:1]
	twoExit.Ladders[0].Rungs = append(twoExit.Ladders[0].Rungs,
		exits.Rung{NodeID: "ny", Iface: exits.Iface("ny"), Table: twoExit.Links[1].Table, Target: "10.251.0.2"})
	swapped := twoExit
	swapped.Ladders = slices.Clone(twoExit.Ladders)
	swapped.Ladders[0].Rungs = slices.Clone(twoExit.Ladders[0].Rungs)
	slices.Reverse(swapped.Ladders[0].Rungs)
	for name, tc := range map[string]struct {
		from, to MeshSpec
		held     string
	}{
		"exit removed, ladder empty":   {forcedSpec("nx"), gone, "10.213.1.0/24"},
		"second env joins the exit":    {forcedSpec("nx"), forcedSpec("nx", "nx"), "10.213.1.0/24 10.213.2.0/24"},
		"new forced env":               {forcedSpec("nx"), forcedSpec("nx", "ny"), "10.213.2.0/24"},
		"the other exit is left alone": {forcedSpec("nx", "ny"), moved, "10.213.1.0/24"},
		"exit moves to another iface":  {forcedSpec("nx"), forcedSpec("ny"), "10.213.1.0/24"},
		"env gets a second exit":       {forcedSpec("nx"), twoExit, "10.213.1.0/24"},
		"env loses one of two exits":   {twoExit, forcedSpec("nx"), "10.213.1.0/24"},
		"two exits swap order":         {twoExit, swapped, "10.213.1.0/24"},
		"own line rung lost":           {withOwn(forcedSpec("nx")), forcedSpec("nx"), "10.213.1.0/24"},
	} {
		t.Run(name, func(t *testing.T) {
			s, run, spy := applied(t, tc.from)
			if err := s.ApplyMesh(context.Background(), tc.to); err != nil {
				t.Fatal(err)
			}
			wantHeld(t, run, spy, tc.held)
			// a failing step keeps the hold for the same envs
			s, _, spy = applied(t, tc.from)
			s.cfg.Runner = failOn{failOn{spy, "ip rule"}, "ip link add"} // one case changes only a link
			if err := s.ApplyMesh(context.Background(), tc.to); err == nil {
				t.Fatal("apply did not fail")
			}
			if spy.held() != tc.held {
				t.Errorf("failed apply held %q, want %q", spy.held(), tc.held)
			}
		})
	}
}

// No hold when nothing is disturbed, or for an env that may use the own line.
func TestApplyMeshNoNeedlessHold(t *testing.T) {
	own := meshSpec()
	own.Links = nil
	own.Ladders[0].Rungs = own.Ladders[0].Rungs[1:]
	cleared := forcedSpec("nx")
	cleared.Links, cleared.Ladders = nil, nil
	for name, tc := range map[string]struct{ from, to MeshSpec }{
		"nothing changed":  {forcedSpec("nx"), forcedSpec("nx")},
		"own line allowed": {meshSpec(), own},
		"own line added":   {forcedSpec("nx"), withOwn(forcedSpec("nx"))},
		"exit cleared":     {forcedSpec("nx"), cleared},
	} {
		s, run, spy := applied(t, tc.from)
		if err := s.ApplyMesh(context.Background(), tc.to); err != nil {
			t.Fatal(err)
		}
		if len(spy.scripts) != 0 || run.count(holdJump) != 0 {
			t.Errorf("%s: held %q", name, spy.held())
		}
	}
}

// A failed apply keeps the hold, another one holds the same env again, and the
// next good one lifts it.
func TestApplyMeshFailedKeepsHold(t *testing.T) {
	ctx := context.Background()
	s, run, spy := applied(t, forcedSpec("nx"))
	to := forcedSpec("ny")
	s.cfg.Runner = failOn{spy, "ip rule"}
	for range 2 {
		spy.scripts = nil
		if err := s.ApplyMesh(ctx, to); err == nil {
			t.Fatal("apply did not fail")
		}
		if spy.held() != "10.213.1.0/24" || run.count(holdFlush) != 0 {
			t.Fatalf("held %q, lifted %d times", spy.held(), run.count(holdFlush))
		}
	}
	s.cfg.Runner = spy
	if err := s.ApplyMesh(ctx, to); err != nil {
		t.Fatal(err)
	}
	if run.count(holdFlush) != 1 {
		t.Error("the good apply did not lift")
	}
}

// Going back to the last good spec after a failed apply builds the half
// rebuilt link again before the lift.
func TestApplyMeshRebuildsHeldLink(t *testing.T) {
	ctx := context.Background()
	s, run, spy := applied(t, forcedSpec("nx"))
	s.cfg.Runner = failOn{spy, "ip link add"}
	if err := s.ApplyMesh(ctx, forcedSpec("nx", "nx")); err == nil {
		t.Fatal("apply did not fail")
	}
	s.cfg.Runner = spy
	spy.scripts, run.calls = nil, nil
	if err := s.ApplyMesh(ctx, forcedSpec("nx")); err != nil {
		t.Fatal(err)
	}
	wantHeld(t, run, spy, "10.213.1.0/24")
	if run.count("ip link add "+exits.Iface("nx")) != 1 {
		t.Errorf("link not rebuilt:\n%s", strings.Join(run.calls, "\n"))
	}
}

// Going back after a failed apply that left another ladder running holds the
// env while its own is built again.
func TestApplyMeshHoldsReplacedLadder(t *testing.T) {
	ctx := context.Background()
	s, _, spy := applied(t, forcedSpec("nx"))
	to := forcedSpec("nx")
	to.Ladders[0].Rungs[0].Target, to.NoUplink = "10.251.0.9", []string{"10.213.9.0/24"}
	s.cfg.Runner = failOn{spy, exits.FenceChain}
	if err := s.ApplyMesh(ctx, to); err == nil {
		t.Fatal("apply did not fail")
	}
	s.cfg.Runner, spy.scripts = spy, nil
	if err := s.ApplyMesh(ctx, forcedSpec("nx")); err != nil {
		t.Fatal(err)
	}
	if spy.held() != "10.213.1.0/24" {
		t.Errorf("held %q", spy.held())
	}
}

// exitOnlySpec is meshSpec with the exit as the only rung.
func exitOnlySpec() MeshSpec {
	m := meshSpec()
	m.Ladders[0].Rungs = m.Ladders[0].Rungs[:1]
	return m
}

func TestHoldSkipsEnvsAllowedOnTheOwnLine(t *testing.T) {
	own, forced := meshSpec(), exitOnlySpec()
	own.Hold, forced.Hold = true, true
	if got := holdScript(&own); got != "" {
		t.Errorf("held an env that may use the own line:\n%s", got)
	}
	if !strings.Contains(holdScript(&forced), "-s 10.213.1.0/24 -j DROP") {
		t.Error("a forced env is not held")
	}
}

func withOwn(m MeshSpec) MeshSpec {
	m.Ladders[0].Rungs = append(m.Ladders[0].Rungs, exits.Rung{NodeID: "self", Own: true, Target: "1.1.1.1"})
	return m
}

// failApply applies spec and fails it at its last step, the fence.
func failApply(t *testing.T, s *Server, spy *holdSpy, spec MeshSpec) {
	t.Helper()
	spec.NoUplink = []string{"10.213.9.0/24"}
	s.cfg.Runner = failOn{spy, exits.FenceChain}
	if err := s.ApplyMesh(context.Background(), spec); err == nil {
		t.Fatal("apply did not fail")
	}
	s.cfg.Runner, spy.scripts = spy, nil
}

// An env and exit only a failed apply knows are held while the exit is built
// again.
func TestApplyMeshHoldsEnvOfFailedApply(t *testing.T) {
	s, run, spy := applied(t, forcedSpec("nx"))
	to := forcedSpec("nx", "ny")
	failApply(t, s, spy, to)
	run.calls = nil
	if err := s.ApplyMesh(context.Background(), to); err != nil {
		t.Fatal(err)
	}
	wantHeld(t, run, spy, "10.213.2.0/24")
}

// An env that just lost its own line rung is held when its link does not come
// back up.
func TestApplyMeshHoldsNewlyForced(t *testing.T) {
	s, run, spy := applied(t, withOwn(forcedSpec("nx")))
	to := forcedSpec("nx")
	to.Links[0].Endpoint = "10.207.255.3:52001"
	s.cfg.Runner = failOn{spy, "ip link add"}
	if err := s.ApplyMesh(context.Background(), to); err == nil {
		t.Fatal("apply did not fail")
	}
	if spy.held() != "10.213.1.0/24" || run.count(holdFlush) != 0 {
		t.Errorf("held %q, lifted %d times", spy.held(), run.count(holdFlush))
	}
}

// A serve a failed apply changed is built again on the way back.
func TestApplyMeshRebuildsDirtyServe(t *testing.T) {
	s, run, spy := applied(t, meshSpec())
	to := meshSpec()
	to.Serves[0].Subnets = []string{"10.213.8.0/24"}
	failApply(t, s, spy, to)
	run.calls = nil
	if err := s.ApplyMesh(context.Background(), meshSpec()); err != nil {
		t.Fatal(err)
	}
	if run.count("ip link add "+exits.Iface("nc")) != 1 {
		t.Errorf("serve not rebuilt:\n%s", strings.Join(run.calls, "\n"))
	}
}

// A link only a failed apply added is torn down when the spec drops it.
func TestApplyMeshTearsDownDirtyLink(t *testing.T) {
	s, run, spy := applied(t, forcedSpec("nx"))
	failApply(t, s, spy, forcedSpec("nx", "ny"))
	run.calls = nil
	if err := s.ApplyMesh(context.Background(), forcedSpec("nx")); err != nil {
		t.Fatal(err)
	}
	if run.count("ip link del "+exits.Iface("ny")) != 1 || run.count("ip route flush table 1002") != 1 {
		t.Errorf("link not torn down:\n%s", strings.Join(run.calls, "\n"))
	}
}

// The first apply after a restart holds a forced env the saved mesh does not
// have.
func TestFreshApplyHoldsNewEnv(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s, _, _ := newMeshServer(t, dir, &pingFake{})
	if err := s.ApplyMesh(ctx, forcedSpec("nx")); err != nil {
		t.Fatal(err)
	}
	s.Stop()
	s2, run, _ := newMeshServer(t, dir, &pingFake{})
	spy := &holdSpy{Runner: run}
	s2.cfg.Runner = spy
	if err := s2.ApplyMesh(ctx, forcedSpec("nx", "ny")); err != nil {
		t.Fatal(err)
	}
	wantHeld(t, run, spy, "10.213.1.0/24 10.213.2.0/24")
}

// ruleChange says c changes a rule that is not the block's.
func ruleChange(c string) bool {
	return strings.HasPrefix(c, "iptables -w 5 -t") && !strings.Contains(c, exits.FenceChain)
}

// An apply that cannot put its hold in changes nothing but the block, and leaves nothing to
// clean up.
func TestApplyMeshStopsWithoutHold(t *testing.T) {
	ctx := context.Background()
	for _, broken := range []string{"iptables-restore", "-I DOCKER-USER 1 -j STACKR-EXITHOLD"} {
		s, run, spy := applied(t, forcedSpec("nx"))
		s.cfg.Runner = failOn{spy, broken}
		if err := s.ApplyMesh(ctx, forcedSpec("nx", "ny")); err == nil {
			t.Fatalf("%s: apply did not fail", broken)
		}
		for _, c := range run.calls {
			if strings.HasPrefix(c, "ip ") && !strings.HasPrefix(c, "ip -o route get") || strings.HasPrefix(c, "wg ") || ruleChange(c) {
				t.Errorf("%s: changed without a hold: %s", broken, c)
			}
		}
		if broken == "iptables-restore" {
			s.cfg.Runner = spy // the block has to be written again
		}
		// nothing touched, so no hold is needed and none can fail it
		if err := s.ApplyMesh(ctx, forcedSpec("nx")); err != nil {
			t.Fatalf("%s: %v", broken, err)
		}
		if run.count(exits.Iface("ny"))+run.count("table 1002") != 0 {
			t.Errorf("%s: cleaned up what was never built: %q", broken, run.calls)
		}
	}
}

// noUserChain is a box where Docker has not made DOCKER-USER yet.
type noUserChain struct {
	Runner
	made bool
}

func (n *noUserChain) Run(ctx context.Context, in []byte, name string, args ...string) ([]byte, error) {
	out, err := n.Runner.Run(ctx, in, name, args...)
	n.made = n.made || slices.Contains(args, "-N") && slices.Contains(args, "DOCKER-USER")
	if !n.made && slices.Contains(args, "-I") && slices.Contains(args, "DOCKER-USER") {
		return nil, errors.New("no chain")
	}
	return out, err
}

func TestApplyMeshMakesUserChain(t *testing.T) {
	s, run, _ := newMeshServer(t, t.TempDir(), &pingFake{})
	s.cfg.Runner = &noUserChain{Runner: run}
	if err := s.ApplyMesh(context.Background(), forcedSpec("nx")); err != nil {
		t.Fatal(err)
	}
}
