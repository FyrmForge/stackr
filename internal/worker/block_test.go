package worker

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/exits"
)

// chainFake keeps what the fence and the hold chains contain (the DROP sources
// of their last restore) and whether DOCKER-USER jumps to them, command by
// command. Each entry in fails makes the first command that contains it fail
// and change nothing. after runs after every command.
type chainFake struct {
	inner *meshRunner
	chain map[string][]string
	jump  map[string]bool
	fails []string
	after func()
}

func newChainFake(inner *meshRunner) *chainFake {
	return &chainFake{inner: inner, chain: map[string][]string{}, jump: map[string]bool{}}
}

func (c *chainFake) Run(ctx context.Context, in []byte, name string, args ...string) ([]byte, error) {
	call := name + " " + strings.Join(args, " ") + " " + string(in)
	var out []byte
	var err error
	if i := slices.IndexFunc(c.fails, func(f string) bool { return strings.Contains(call, f) }); i >= 0 {
		c.fails = slices.Delete(c.fails, i, i+1)
		out, err = []byte("injected"), errors.New("injected")
	} else {
		out, err = c.run(ctx, in, name, args)
	}
	if c.after != nil {
		c.after()
	}
	return out, err
}

func (c *chainFake) run(ctx context.Context, in []byte, name string, args []string) ([]byte, error) {
	if name == "iptables-restore" {
		for _, ch := range []string{exits.FenceChain, HoldChain} {
			if strings.Contains(string(in), ":"+ch+" ") {
				c.chain[ch] = dropSources(string(in), ch)
			}
		}
		return nil, nil
	}
	if name != "iptables" {
		return c.inner.Run(ctx, in, name, args...)
	}
	a, _ := strings.CutPrefix(strings.Join(args, " "), "-w 5 ")
	a, _ = strings.CutPrefix(a, "-t filter ")
	last := a[strings.LastIndex(a, " ")+1:]
	switch {
	case a == "-S" || a == "-S DOCKER-USER":
		var out strings.Builder
		for _, ch := range []string{exits.FenceChain, HoldChain} {
			if c.jump[ch] {
				fmt.Fprintf(&out, "-A DOCKER-USER -j %s\n", ch)
			}
		}
		return []byte(out.String()), nil
	case strings.HasPrefix(a, "-I DOCKER-USER 1 -j "):
		c.jump[last] = true
	case strings.HasPrefix(a, "-C DOCKER-USER -j "):
		if !c.jump[last] {
			return nil, errors.New("no such rule")
		}
	case strings.HasPrefix(a, "-D DOCKER-USER -j "):
		if !c.jump[last] {
			return nil, errors.New("no such rule")
		}
		c.jump[last] = false
	case strings.HasPrefix(a, "-F ") || strings.HasPrefix(a, "-X "):
		c.chain[last] = nil
	case strings.HasPrefix(a, "-N ") || strings.HasPrefix(a, "-n -L "):
	default:
		return c.inner.Run(ctx, in, name, args...)
	}
	return nil, nil
}

// dropSources are the sources of the DROP rules a restore script puts in chain.
func dropSources(script, chain string) []string {
	var out []string
	for _, l := range strings.Split(script, "\n") {
		if f := strings.Fields(l); len(f) >= 5 && f[0] == "-A" && f[1] == chain && f[2] == "-s" && f[len(f)-1] == "DROP" {
			out = append(out, f[3])
		}
	}
	return out
}

// in says src is dropped: a chain that holds it counts only with its jump.
func (c *chainFake) in(src string) bool {
	return slices.ContainsFunc([]string{exits.FenceChain, HoldChain}, func(ch string) bool {
		return c.jump[ch] && slices.Contains(c.chain[ch], src)
	})
}

// chainServer is a server whose commands go through a chainFake.
func chainServer(t *testing.T) (*Server, *chainFake) {
	t.Helper()
	s, run, _ := newMeshServer(t, t.TempDir(), &pingFake{})
	c := newChainFake(run)
	s.cfg.Runner = c
	return s, c
}

// blockSpec is meshSpec with only the given NoUplink ranges and no exits.
func blockSpec(no ...string) MeshSpec {
	m := meshSpec()
	m.Links, m.Serves, m.Ladders, m.NoUplink = nil, nil, nil, no
	return m
}

const (
	rangeB = "10.213.7.0/24"
	rangeC = "10.213.8.0/24"
)

// After an apply that could not put the jump in, C is on the hold, and the next
// apply never leaves it in neither.
func TestBlockKeepsRangeAcrossFailedJump(t *testing.T) {
	ctx := context.Background()
	s, c := chainServer(t)
	if err := s.ApplyMesh(ctx, blockSpec(rangeB)); err != nil {
		t.Fatal(err)
	}
	c.jump[exits.FenceChain] = false // Docker dropped the jump
	c.fails = []string{"-I DOCKER-USER 1 -j " + exits.FenceChain, "-I DOCKER-USER 1 -j " + exits.FenceChain}
	if err := s.ApplyMesh(ctx, blockSpec(rangeB, rangeC)); err == nil {
		t.Fatal("jump step did not fail")
	}
	spec := blockSpec(rangeC)
	spec.Links = []exits.Link{newExit("nz")}
	c.fails = []string{"ip link add " + exits.Iface("nz")}
	c.after = func() {
		if !c.in(rangeC) {
			t.Errorf("C in neither: block %v hold %v jumps %v", c.chain[exits.FenceChain], c.chain[HoldChain], c.jump)
		}
	}
	if c.after(); t.Failed() {
		return
	}
	if err := s.ApplyMesh(ctx, spec); err == nil {
		t.Fatal("apply did not fail")
	}
}

// B is in the block or the hold through every command of a later apply,
// including the hold it rewrites.
func TestBlockRangeHeldAcrossRewrittenHold(t *testing.T) {
	ctx := context.Background()
	s, c := chainServer(t)
	forcedB := forcedSpec("nx")
	c.fails = []string{"ip link add " + exits.Iface("nx")}
	if err := s.ApplyMesh(ctx, forcedB); err == nil {
		t.Fatal("apply did not fail")
	}
	to := forcedSpec("nx", "ny")
	to.Ladders, to.Links = to.Ladders[1:], to.Links[1:]
	to.NoUplink = []string{"10.213.1.0/24"}
	c.fails = []string{"ip link add " + exits.Iface("ny")}
	c.after = func() {
		if !c.in("10.213.1.0/24") {
			t.Errorf("B in neither the block nor the hold: block %v hold %v", c.chain[exits.FenceChain], c.chain[HoldChain])
		}
	}
	if err := s.ApplyMesh(ctx, to); err == nil {
		t.Fatal("apply did not fail")
	}
}

// A forced env that gets its own line while the block is taken down and the
// read back fails is in the block again when its ladder is forced again.
func TestBlockAfterFailedReadBack(t *testing.T) {
	ctx := context.Background()
	s, c := chainServer(t)
	a := "10.213.1.0/24"
	if err := s.ApplyMesh(ctx, forcedSpec("nx")); err != nil {
		t.Fatal(err)
	}
	c.fails = []string{"iptables -w 5 -S", "iptables -w 5 -S"}
	if err := s.ApplyMesh(ctx, withOwn(forcedSpec("nx"))); err == nil {
		t.Fatal("read back did not fail")
	}
	to := forcedSpec("nx")
	to.Links = append(to.Links, newExit("nz"))
	c.fails = []string{"ip link add " + exits.Iface("nz")}
	if err := s.ApplyMesh(ctx, to); err == nil {
		t.Fatal("apply did not fail")
	}
	if !slices.Contains(c.chain[exits.FenceChain], a) {
		t.Fatalf("A not in the block: %v", c.chain[exits.FenceChain])
	}
}

// A forced env whose exit moved is on hold after a failed apply. A later apply
// that frees it, once by clearing it and once by an own line, drops it from
// the hold and the block.
func TestFreedEnvLeavesHold(t *testing.T) {
	a := "10.213.1.0/24"
	cleared := forcedSpec("nx")
	cleared.Links, cleared.Ladders = nil, nil
	for name, free := range map[string]MeshSpec{"cleared": cleared, "own line": withOwn(forcedSpec("nx"))} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s, c := chainServer(t)
			if err := s.ApplyMesh(ctx, forcedSpec("nx")); err != nil {
				t.Fatal(err)
			}
			c.fails = []string{"ip link add " + exits.Iface("ny")}
			if err := s.ApplyMesh(ctx, forcedSpec("ny")); err == nil {
				t.Fatal("apply did not fail")
			}
			if !slices.Contains(c.chain[HoldChain], a) {
				t.Fatalf("A not on hold: %v", c.chain[HoldChain])
			}
			free.Links = append(free.Links, newExit("nz"))
			c.fails = []string{"ip link add " + exits.Iface("nz")}
			if err := s.ApplyMesh(ctx, free); err == nil {
				t.Fatal("apply did not fail")
			}
			if c.in(a) {
				t.Fatalf("A still cut: block %v hold %v", c.chain[exits.FenceChain], c.chain[HoldChain])
			}
		})
	}
}

// The early block write fails once: the end of the apply writes it, and the
// apply succeeds with the block right.
func TestEarlyBlockFailsOnce(t *testing.T) {
	ctx := context.Background()
	s, c := chainServer(t)
	c.fails = []string{"iptables-restore"}
	if err := s.ApplyMesh(ctx, forcedSpec("nx")); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if want := []string{"10.213.1.0/24"}; !slices.Equal(c.chain[exits.FenceChain], want) || !s.mesh.fenceSure {
		t.Fatalf("block %v, sure %v", c.chain[exits.FenceChain], s.mesh.fenceSure)
	}
}

// An env that is forced with no exit left stays on the hold while the uplink
// lookup, and with it every block write, keeps failing.
func TestHoldStaysWhileUplinkUnknown(t *testing.T) {
	ctx := context.Background()
	s, c := chainServer(t)
	if err := s.ApplyMesh(ctx, blockSpec()); err != nil {
		t.Fatal(err)
	}
	to := forcedSpec("nx")
	to.Links, to.Ladders[0].Rungs = nil, nil
	for i := range 3 {
		c.fails = []string{"ip -o route get", "ip -o route get"}
		if err := s.ApplyMesh(ctx, to); err == nil {
			t.Fatal("apply did not fail")
		}
		if !c.in("10.213.1.0/24") {
			t.Fatalf("push %d: env in neither the block nor the hold", i+1)
		}
	}
}

// A block write that fails does not let the hold be rewritten without the env
// an earlier failed apply left on it.
func TestFailedBlockWriteHoldsAll(t *testing.T) {
	ctx := context.Background()
	s, c := chainServer(t)
	if err := s.ApplyMesh(ctx, withOwn(forcedSpec("nx"))); err != nil {
		t.Fatal(err)
	}
	c.fails = []string{"ip -o route get", "ip -o route get"}
	if err := s.ApplyMesh(ctx, forcedSpec("nx")); err == nil {
		t.Fatal("apply did not fail")
	}
	c.fails = []string{"ip -o route get", "ip link add " + exits.Iface("ny")}
	c.after = func() {
		if !c.in("10.213.1.0/24") {
			t.Errorf("env in neither: block %v hold %v", c.chain[exits.FenceChain], c.chain[HoldChain])
		}
	}
	if err := s.ApplyMesh(ctx, forcedSpec("nx", "ny")); err == nil {
		t.Fatal("apply did not fail")
	}
}

// A block the upkeep could not put back is written again by an unchanged apply.
func TestLostBlockWrittenAgain(t *testing.T) {
	ctx := context.Background()
	s, c := chainServer(t)
	if err := s.ApplyMesh(ctx, blockSpec(rangeB)); err != nil {
		t.Fatal(err)
	}
	c.jump[exits.FenceChain] = false // Docker dropped the jump
	c.fails = []string{"-I DOCKER-USER 1 -j " + exits.FenceChain}
	if err := s.Reassert(ctx); err == nil {
		t.Fatal("upkeep did not fail")
	}
	if err := s.ApplyMesh(ctx, blockSpec(rangeB)); err != nil {
		t.Fatal(err)
	}
	if !c.in(rangeB) {
		t.Error("B not in the block")
	}
}

func randEnvSpec(rng *rand.Rand) MeshSpec {
	m := blockSpec()
	for i := range 3 {
		src := fmt.Sprintf("10.213.%d.0/24", i+1)
		name := fmt.Sprintf("e%d", i)
		switch rng.Intn(4) {
		case 1: // forced
			m.Links = append(m.Links, exits.Link{Iface: exits.Iface(name), Port: 52001 + i, PeerKey: "xk",
				Endpoint: "10.207.255.2:52001", Addr: fmt.Sprintf("10.251.%d.1/30", i), Table: 1001 + i, Sources: []string{src}})
			m.Ladders = append(m.Ladders, LadderSpec{Subject: exits.Subject{Sources: []string{src}, PrefBase: 10000 + 2*i},
				Rungs: []exits.Rung{{NodeID: name, Iface: exits.Iface(name), Table: 1001 + i, Target: "10.251.0.2"}}})
		case 2: // own line
			m.Ladders = append(m.Ladders, LadderSpec{Subject: exits.Subject{Sources: []string{src}, PrefBase: 10000 + 2*i},
				Rungs: []exits.Rung{{NodeID: "self", Own: true, Target: "1.1.1.1"}}})
		case 3: // no uplink
			m.NoUplink = append(m.NoUplink, src)
		}
	}
	return m
}

// Random specs and failing commands: a range blocked before the apply and
// blocked in its spec is in the block or the hold after every command.
func TestRandomApplyKeepsBlockedRanges(t *testing.T) {
	failing := []string{"iptables-restore", "iptables -w 5 -S", "-I DOCKER-USER 1 -j " + exits.FenceChain,
		"-I DOCKER-USER 1 -j " + HoldChain, "ip link add", "ip route replace", "ip rule add", "ip -o route get"}
	for seed := 120; seed < 230; seed++ { // 121 and 229 found real leaks
		rng := rand.New(rand.NewSource(int64(seed)))
		s, c := chainServer(t)
		for range 3 {
			spec := randEnvSpec(rng)
			var must []string
			for _, src := range append(slices.Clone(spec.NoUplink), forcedSources(spec.Ladders)...) {
				if c.in(src) {
					must = append(must, src)
				}
			}
			c.fails = nil
			for range rng.Intn(3) { // two in one apply too
				c.fails = append(c.fails, failing[rng.Intn(len(failing))])
			}
			c.after = func() {
				for _, src := range must {
					if !c.in(src) {
						t.Errorf("seed %d: %s in neither the block nor the hold after a command: block %v hold %v",
							seed, src, c.chain[exits.FenceChain], c.chain[HoldChain])
					}
				}
			}
			_ = s.ApplyMesh(context.Background(), spec)
			c.after = nil
			if rng.Intn(3) == 0 {
				_ = s.Reassert(context.Background())
			}
		}
	}
}
