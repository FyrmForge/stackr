package vip

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// fakeIptables keeps rules per table/chain: enough of -S, -C, -I and -D (by
// spec or number) to see where rules end up after a rebuild.
type fakeIptables struct{ chains map[string][]string }

func (f *fakeIptables) run(argv []string) (string, error) {
	args := argv[1:] // drop "iptables"
	tbl := "filter"
	if args[0] == "-t" {
		tbl, args = args[1], args[2:]
	}
	op, rest := args[0], args[1:]
	key := tbl + "/" + rest[0]
	rules := f.chains[key]
	switch op {
	case "-S":
		if len(rest) > 1 { // -S chain 1: the first rule only
			if len(rules) == 0 {
				return "", nil
			}
			return "-A " + rest[0] + " " + rules[0] + "\n", nil
		}
		out := "-N " + rest[0] + "\n"
		for _, r := range rules {
			out += "-A " + rest[0] + " " + r + "\n"
		}
		return out, nil
	case "-I":
		pos := 1
		spec := rest[1:]
		if n, err := strconv.Atoi(rest[1]); err == nil {
			pos, spec = n, rest[2:]
		}
		f.chains[key] = slices.Insert(rules, pos-1, strings.Join(spec, " "))
	case "-C", "-D":
		spec := strings.Join(rest[1:], " ")
		if n, err := strconv.Atoi(spec); err == nil && op == "-D" {
			if n < 1 || n > len(rules) {
				return "", errors.New("bad rule number")
			}
			f.chains[key] = slices.Delete(rules, n-1, n)
			return "", nil
		}
		i := slices.Index(rules, spec)
		if i < 0 {
			return "no rule", errors.New("exit 1")
		}
		if op == "-D" {
			f.chains[key] = slices.Delete(rules, i, i+1)
		}
	}
	return "", nil
}

func isDoor(r string) bool { return strings.Contains(r, "--comment stackr-move") }

// A rebuild puts the INPUT and forward jumps back at rule 1. The move's door,
// opened before it, must still be ahead of them after every rebuild, or the
// mesh drop in the stackr chains eats the rsync SYN.
func TestDoorStaysAheadOfJumpsAfterARebuild(t *testing.T) {
	ipt := &fakeIptables{chains: map[string][]string{
		"filter/INPUT": {"-j DOCKER-X"}, "filter/DOCKER-USER": {"-j RETURN"},
	}}
	tb := New()
	tb.Restore = func(context.Context, string) error { return nil }
	tb.Exec = func(_ context.Context, argv ...string) error { _, err := ipt.run(argv); return err }
	tb.Read = func(_ context.Context, argv ...string) (string, error) { return ipt.run(argv) }
	ctx := context.Background()
	if err := tb.Rebuild(ctx, nil, testBase); err != nil {
		t.Fatal(err)
	}
	if err := tb.AllowTCP(ctx, "10.207.255.2", 8873, 8874, true); err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 3; round++ {
		if err := tb.Rebuild(ctx, nil, testBase); err != nil {
			t.Fatal(err)
		}
		for chain, jump := range map[string]string{"INPUT": "-j " + InChain, "DOCKER-USER": "-j " + FwdChain} {
			got := ipt.chains["filter/"+chain]
			di, ji := slices.IndexFunc(got, isDoor), slices.Index(got, jump)
			if di != 0 || ji < 0 || di > ji {
				t.Fatalf("round %d %s: the door must come before the jump, got %v", round, chain, got)
			}
			doors := 0
			for _, r := range got {
				if isDoor(r) {
					doors++
				}
			}
			if doors != 1 {
				t.Fatalf("round %d %s: %d doors, want 1: %v", round, chain, doors, got)
			}
		}
	}
	if err := tb.AllowTCP(ctx, "10.207.255.2", 8873, 8874, false); err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"INPUT", "DOCKER-USER"} {
		for _, r := range ipt.chains["filter/"+c] {
			if isDoor(r) {
				t.Errorf("%s still has a door after closing: %v", c, ipt.chains["filter/"+c])
			}
		}
	}
}
