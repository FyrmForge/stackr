package vip

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

func TestRender(t *testing.T) {
	got := Render(
		map[string]Entry{"10.0.0.9": {Replicas: []string{"10.0.0.3"}}, "10.0.0.5": {Replicas: []string{"10.0.0.3"}}},
		map[string]Entry{"10.0.0.5": {Replicas: []string{"10.0.0.6", "10.0.0.7", "10.0.0.8"}}, "10.0.1.2": {Replicas: []string{"10.0.1.3"}}},
		Base{},
	)
	want := `*nat
:STACKR-VIP - [0:0]
:STKR-10.0.0.5 - [0:0]
:STKR-10.0.1.2 - [0:0]
:STKR-10.0.0.9 - [0:0]
-A STACKR-VIP -d 10.0.0.5/32 -j STKR-10.0.0.5
-A STKR-10.0.0.5 -m statistic --mode random --probability 0.33333 -j DNAT --to-destination 10.0.0.6
-A STKR-10.0.0.5 -m statistic --mode random --probability 0.50000 -j DNAT --to-destination 10.0.0.7
-A STKR-10.0.0.5 -j DNAT --to-destination 10.0.0.8
-A STACKR-VIP -d 10.0.1.2/32 -j STKR-10.0.1.2
-A STKR-10.0.1.2 -j DNAT --to-destination 10.0.1.3
-X STKR-10.0.0.9
COMMIT
`
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if got := Render(nil, nil, Base{}); got != "*nat\n:STACKR-VIP - [0:0]\nCOMMIT\n" {
		t.Fatalf("empty: %q", got)
	}
}

func TestTable(t *testing.T) {
	var scripts []string
	var argvs []string
	jumped := false
	tb := New()
	tb.built = true // these tests drive Set directly
	tb.Restore = func(_ context.Context, s string) error {
		scripts = append(scripts, s)
		return nil
	}
	tb.Exec = func(_ context.Context, argv ...string) error {
		argvs = append(argvs, strings.Join(argv, " "))
		if argv[5] == "-C" && !jumped {
			return context.Canceled // any error: the jump is missing
		}
		if argv[5] == "-I" && argv[6] == "OUTPUT" {
			jumped = true
		}
		return nil
	}
	ctx := context.Background()
	if err := tb.Set(ctx, "10.0.0.5", []string{"10.0.0.6"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := tb.Set(ctx, "10.0.0.9", []string{"10.0.0.10"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := tb.Remove(ctx, "10.0.0.5"); err != nil {
		t.Fatal(err)
	}
	last := scripts[len(scripts)-1]
	if strings.Contains(last, "-d 10.0.0.5/32") || !strings.Contains(last, "-X STKR-10.0.0.5") ||
		!strings.Contains(last, "10.0.0.10") {
		t.Fatalf("after remove:\n%s", last)
	}
	wantArgv := []string{
		"iptables -w 5 -t nat -C PREROUTING -j STACKR-VIP",
		"iptables -w 5 -t nat -I PREROUTING -j STACKR-VIP",
		"iptables -w 5 -t nat -C OUTPUT -j STACKR-VIP",
		"iptables -w 5 -t nat -I OUTPUT -j STACKR-VIP",
		"iptables -w 5 -t nat -C PREROUTING -j STACKR-VIP",
		"iptables -w 5 -t nat -C OUTPUT -j STACKR-VIP",
	}
	if strings.Join(argvs[:6], "\n") != strings.Join(wantArgv, "\n") {
		t.Fatalf("argv:\n%s", strings.Join(argvs, "\n"))
	}
	if err := tb.Set(ctx, "10.0.0.5", []string{"10.0.0.6\n-F"}, nil); err == nil {
		t.Fatal("non-IP accepted")
	}
	if err := tb.Rebuild(ctx, map[string]Entry{}, Base{}); err != nil {
		t.Fatal(err)
	}
	if last := scripts[len(scripts)-1]; !strings.Contains(last, "-X STKR-10.0.0.9") {
		t.Fatalf("rebuild did not clear:\n%s", last)
	}
}

// The real apply declares STACKR-FWD, which flushes the boot fallback in it:
// no separate removal step exists to skip.
func TestFilterFlushesBootFallback(t *testing.T) {
	got := Render(nil, nil, Base{Range: netip.MustParsePrefix("10.208.0.0/12")})
	if !strings.Contains(got, ":STACKR-FWD - [0:0]\n") {
		t.Fatalf("the apply does not declare STACKR-FWD:\n%s", got)
	}
}

func TestSaveAfterApply(t *testing.T) {
	var saved []string
	tb := &Table{vips: map[string]Entry{}}
	tb.built = true // these tests drive Set directly
	tb.Restore = func(context.Context, string) error { return nil }
	tb.Exec = func(context.Context, ...string) error { return nil }
	tb.Read = func(context.Context, ...string) (string, error) { return "", nil }
	tb.Save = func(s string) error { saved = append(saved, s); return nil }
	if err := tb.Set(context.Background(), "10.208.0.2", []string{"10.208.0.3"}, nil); err != nil {
		t.Fatal(err)
	}
	if len(saved) != 1 || !strings.Contains(saved[0], "10.208.0.3") {
		t.Fatalf("saved = %q", saved)
	}
	tb.Restore = func(context.Context, string) error { return errors.New("restore failed") }
	_ = tb.Set(context.Background(), "10.208.0.4", []string{"10.208.0.5"}, nil)
	if len(saved) != 1 {
		t.Fatal("a failed apply was saved")
	}
}

// The first rebuild after start saves even when the rules are the ones already
// applied, so a damaged saved file heals without a rule change.
func TestRebuildSavesUnchangedRules(t *testing.T) {
	var saved int
	tb := &Table{vips: map[string]Entry{}}
	tb.built = true // these tests drive Set directly
	tb.Restore = func(context.Context, string) error { return nil }
	tb.Exec = func(context.Context, ...string) error { return nil }
	tb.Read = func(context.Context, ...string) (string, error) { return "", nil }
	tb.Save = func(string) error { saved++; return nil }
	all := map[string]Entry{"10.208.0.2": {Replicas: []string{"10.208.0.3"}}}
	for range 2 {
		if err := tb.Rebuild(context.Background(), all, Base{}); err != nil {
			t.Fatal(err)
		}
	}
	if saved != 2 {
		t.Fatalf("saved %d times, want 2", saved)
	}
}

// A table with no Range renders no filter table, yet its apply (and the saved
// state a worker replays) still flushes STACKR-FWD, so a boot fallback does
// not outlive a running stackr.
func TestNoRangeApplyClearsBootFallback(t *testing.T) {
	var sent, saved string
	tb := &Table{vips: map[string]Entry{}}
	tb.built = true // these tests drive Set directly
	tb.Restore = func(_ context.Context, s string) error { sent = s; return nil }
	tb.Exec = func(context.Context, ...string) error { return nil }
	tb.Read = func(context.Context, ...string) (string, error) { return "", nil }
	tb.Save = func(s string) error { saved = s; return nil }
	if err := tb.Set(context.Background(), "10.208.0.2", []string{"10.208.0.3"}, nil); err != nil {
		t.Fatal(err)
	}
	const clear = "*filter\n:STACKR-FWD - [0:0]\nCOMMIT\n"
	for name, got := range map[string]string{"apply": sent, "save": saved, "full": tb.Full()} {
		if !strings.HasSuffix(got, clear) || strings.Contains(got, "-A STACKR-FWD") {
			t.Errorf("%s does not flush STACKR-FWD:\n%s", name, got)
		}
	}
}

// Set, Remove and Allow on a table that was never rebuilt only record their
// state: a ruleset rendered from the zero base would flush STACKR-FWD. The
// first Merge or Rebuild applies it, even with no Range, and marks it built.
func TestNothingAppliedBeforeFirstRebuild(t *testing.T) {
	ctx := context.Background()
	tb := New()
	var scripts []string
	fail := true
	tb.Restore = func(_ context.Context, s string) error {
		if fail {
			return errors.New("restore refused")
		}
		scripts = append(scripts, s)
		return nil
	}
	tb.Exec = func(_ context.Context, argv ...string) error { // -D finds nothing
		if slices.Contains(argv, "-D") {
			return context.Canceled
		}
		return nil
	}
	if err := tb.Set(ctx, "10.0.0.2", []string{"10.0.0.3"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := tb.Set(ctx, "10.0.0.4", []string{"10.0.0.5"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := tb.Remove(ctx, "10.0.0.4"); err != nil {
		t.Fatal(err)
	}
	if err := tb.Allow(ctx, "10.0.0.9", []string{"lan:192.168.1.10"}); err != nil {
		t.Fatal(err)
	}
	if len(scripts) != 0 || tb.Built() || len(tb.EarlyKeys()) != 1 {
		t.Fatalf("applied before the first rebuild: %v", scripts)
	}
	// a failed first Merge leaves it unbuilt
	if err := tb.Merge(ctx, nil, nil, Base{}); err == nil || tb.Built() {
		t.Fatalf("a failed merge built the table: %v", err)
	}
	fail = false
	// no Range: the boot fallback is still cleared, and the table is built
	if err := tb.Merge(ctx, nil, nil, Base{}); err != nil {
		t.Fatal(err)
	}
	if len(scripts) != 1 || !tb.Built() || !strings.Contains(scripts[0], "STKR-10.0.0.2") ||
		strings.Contains(scripts[0], "STKR-10.0.0.4") || !strings.Contains(scripts[0], "*filter\n:STACKR-FWD - [0:0]\nCOMMIT\n") {
		t.Fatalf("first merge: built=%v %v", tb.Built(), scripts)
	}
	// built: Allow applies now
	if err := tb.Allow(ctx, "10.0.0.8", []string{"lan:192.168.1.10"}); err != nil || len(scripts) != 2 {
		t.Fatalf("allow after build: %v %v", err, scripts)
	}
	// a Rebuild with a Range carries the declared early lan rule
	tb2 := New()
	tb2.Restore = func(_ context.Context, s string) error { scripts = append(scripts, s); return nil }
	tb2.Exec = tb.Exec
	_ = tb2.Allow(ctx, "10.0.0.9", []string{"lan:192.168.1.10"})
	n := len(scripts)
	if err := tb2.Rebuild(ctx, nil, Base{Range: netip.MustParsePrefix("10.0.0.0/8")}); err != nil {
		t.Fatal(err)
	}
	if len(scripts) != n+1 || !strings.Contains(scripts[n], "-s 10.0.0.9/32 -d 192.168.1.10/32 -j RETURN") {
		t.Fatalf("rebuild lacks the declared rule: %v", scripts[n:])
	}
}
