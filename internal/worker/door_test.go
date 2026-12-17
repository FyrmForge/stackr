package worker

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// iptabler is a small stateful iptables: per-chain rule lists, enough of -S,
// -C, -I and -D (by spec or by number) to see where rules end up.
type iptabler struct {
	mu     sync.Mutex
	chains map[string][]string // "filter/INPUT" or "nat/PREROUTING" -> rules
}

func newIptabler() *iptabler {
	return &iptabler{chains: map[string][]string{}}
}

func (f *iptabler) Run(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if name != "iptables" {
		return nil, nil
	}
	tbl := "filter"
	if len(args) > 1 && args[0] == "-t" {
		tbl, args = args[1], args[2:]
	}
	op, rest := args[0], args[1:]
	key := tbl + "/" + rest[0]
	rules := f.chains[key]
	switch op {
	case "-S":
		out := "-N " + rest[0] + "\n"
		for _, r := range rules {
			out += "-A " + rest[0] + " " + r + "\n"
		}
		return []byte(out), nil
	case "-I":
		pos, _ := strconv.Atoi(rest[1])
		spec := strings.Join(rest[2:], " ")
		f.chains[key] = slices.Insert(rules, pos-1, spec)
		return nil, nil
	case "-C", "-D":
		if n, err := strconv.Atoi(strings.Join(rest[1:], " ")); err == nil && op == "-D" {
			if n < 1 || n > len(rules) {
				return nil, errors.New("bad rule number")
			}
			f.chains[key] = slices.Delete(rules, n-1, n)
			return nil, nil
		}
		i := slices.Index(rules, strings.Join(rest[1:], " "))
		if i < 0 {
			return []byte("no rule"), errors.New("exit 1")
		}
		if op == "-D" {
			f.chains[key] = slices.Delete(rules, i, i+1)
		}
		return nil, nil
	}
	return nil, nil
}

func (f *iptabler) rules(tbl, chain string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.chains[tbl+"/"+chain])
}

// A rules push puts stackr's jumps back at rule 1; the move's door must still
// be ahead of them afterwards, or the mesh drop in STACKR-IN/FWD eats the SYN.
func TestDoorStaysAheadOfJumpsAfterAPush(t *testing.T) {
	ipt := newiptablerWithDocker()
	s := New(Config{Runner: ipt, StateDir: t.TempDir()})
	ctx := context.Background()
	if err := s.allowRules(ctx, AllowTCP{Src: "10.1.0.2", Lo: 8873, Hi: 8874, On: true}); err != nil {
		t.Fatal(err)
	}
	const payload = "*filter\n-I INPUT 1 -j STACKR-IN\n-I DOCKER-USER 1 -j STACKR-FWD\nCOMMIT\n"
	for round := 0; round < 3; round++ { // every rebuild, and the 30 s reassert
		if err := s.jumpsFirst(ctx, payload); err != nil {
			t.Fatal(err)
		}
		for chain, jump := range map[string]string{"INPUT": "-j STACKR-IN", "DOCKER-USER": "-j STACKR-FWD"} {
			got := ipt.rules("filter", chain)
			di, ji := slices.IndexFunc(got, isDoor), slices.Index(got, jump)
			if di != 0 || ji < 0 || di > ji {
				t.Fatalf("round %d %s: door must come before the jump, got %v", round, chain, got)
			}
			if n := countFunc(got, isDoor); n != 1 {
				t.Fatalf("round %d %s: %d doors, want 1: %v", round, chain, n, got)
			}
		}
	}
}

// Closing the door after the lift removes it everywhere: nothing is left open.
func TestDoorClosesAfterALift(t *testing.T) {
	ipt := newiptablerWithDocker()
	s := New(Config{Runner: ipt, StateDir: t.TempDir()})
	ctx := context.Background()
	a := AllowTCP{Src: "10.1.0.2", Lo: 8873, Hi: 8874, On: true}
	_ = s.allowRules(ctx, a)
	_ = s.jumpsFirst(ctx, "*filter\n-I INPUT 1 -j STACKR-IN\n-I DOCKER-USER 1 -j STACKR-FWD\nCOMMIT\n")
	a.On = false
	if err := s.allowRules(ctx, a); err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"INPUT", "DOCKER-USER"} {
		if n := countFunc(ipt.rules("filter", c), isDoor); n != 0 {
			t.Errorf("%s still has %d doors", c, n)
		}
	}
}

func newiptablerWithDocker() *iptabler {
	f := newIptabler()
	f.chains["filter/INPUT"] = []string{"-j DOCKER-X"}
	f.chains["filter/DOCKER-USER"] = []string{"-j RETURN"}
	return f
}

func isDoor(r string) bool { return strings.Contains(r, "--comment "+moveComment) }

func countFunc(rs []string, f func(string) bool) (n int) {
	for _, r := range rs {
		if f(r) {
			n++
		}
	}
	return n
}
