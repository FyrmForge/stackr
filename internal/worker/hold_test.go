package worker

import (
	"context"
	"errors"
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
	if err := s.ApplyMesh(ctx, meshSpec()); err != nil {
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
	if err := s2.ApplyMesh(ctx, meshSpec()); err == nil {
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
	if err := s.ApplyMesh(ctx, meshSpec()); err != nil {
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
	if strings.Contains(name+" "+strings.Join(args, " "), f.sub) {
		return nil, errors.New("failed")
	}
	return out, err
}

// The replay holds first, before anything that can fail, and lifts once the
// exits are back.
func TestReplayHoldsFirst(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s, _, _ := newMeshServer(t, dir, &pingFake{})
	if err := s.ApplyMesh(ctx, meshSpec()); err != nil {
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
	blackRule    = "10001:\tfrom 10.213.1.0/24 blackhole\n"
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

// The panel's own node brings back the interface only. After a restart the
// kernel still routes by the last run's rules and nothing is held; after a
// reboot, or when unsure, it holds until a push.
func TestReplayMeshHoldsOnlyWithoutRules(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s, _, _ := newMeshServer(t, dir, &pingFake{})
	forced := meshSpec()
	forced.Ladders[0].Rungs = forced.Ladders[0].Rungs[:1] // the exit alone
	if err := s.ApplyMesh(ctx, forced); err != nil {
		t.Fatal(err)
	}
	s.Stop()
	for name, tc := range map[string]struct {
		out  string
		err  error
		held bool
	}{
		"routed":       {suppressRule + tableRule, nil, false},
		"blackholed":   {suppressRule + blackRule, nil, false},
		"no rules":     {"0:\tfrom all lookup local\n", nil, true},
		"one missing":  {suppressRule, nil, true},
		"other source": {suppressRule + "10001:\tfrom 10.213.2.0/24 lookup 1001\n", nil, true},
		"other table":  {suppressRule + "10001:\tfrom 10.213.1.0/24 lookup 254\n", nil, true},
		"show fails":   {suppressRule + tableRule, errors.New("failed"), true},
	} {
		s2, run, _ := newMeshServer(t, dir, &pingFake{})
		s2.cfg.Runner = ruleShow{run, tc.out, tc.err}
		if err := s2.ReplayMesh(); err != nil {
			t.Fatal(err)
		}
		if got := run.count("iptables-restore") == 1; got != tc.held || run.count(holdFlush) != 0 {
			t.Errorf("%s: held = %v, want %v: %q", name, got, tc.held, run.calls)
		}
		s2.Stop()
	}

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
	if err := s.ApplyMesh(ctx, meshSpec()); err != nil {
		t.Fatal(err)
	}
	s.Stop()
	s2, run, _ := newMeshServer(t, dir, &pingFake{})
	if err := s2.ApplyMesh(ctx, meshSpec()); err != nil {
		t.Fatal(err)
	}
	held := slices.Index(run.calls, "iptables -w 5 -I DOCKER-USER 1 -j STACKR-EXITHOLD")
	changed := slices.IndexFunc(run.calls, func(c string) bool {
		return strings.HasPrefix(c, "ip link") || strings.HasPrefix(c, "ip rule") || strings.HasPrefix(c, "iptables -t")
	})
	lift := slices.Index(run.calls, "iptables -w 5 "+holdFlush)
	if held < 0 || held > changed || lift < changed {
		t.Fatalf("hold at %d, first change at %d, lift at %d:\n%s", held, changed, lift, strings.Join(run.calls, "\n"))
	}
	n := run.count("iptables-restore")
	if err := s2.ApplyMesh(ctx, meshSpec()); err != nil {
		t.Fatal(err)
	}
	if run.count("iptables-restore") != n {
		t.Error("a later apply held again")
	}

	// the ladder's first tick cannot set its rules: the hold stays
	s3, run3, _ := newMeshServer(t, dir, &pingFake{})
	s3.cfg.Runner = failOn{run3, "ip rule add"}
	if err := s3.ApplyMesh(ctx, meshSpec()); err == nil {
		t.Fatal("apply did not fail")
	}
	if run3.count("iptables-restore") != 1 || run3.count(holdFlush) != 0 {
		t.Errorf("failed tick: %q", run3.calls)
	}
}

// userChain is DOCKER-USER, enough of iptables to see the order of its jumps.
type userChain struct {
	rules   []string
	deletes int
}

func (u *userChain) Run(_ context.Context, _ []byte, _ string, args ...string) ([]byte, error) {
	op, rest := args[2], args[4:]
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
