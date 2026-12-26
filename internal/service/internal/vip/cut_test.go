package vip

import (
	"context"
	"encoding/json"
	"net/netip"
	"slices"
	"testing"

	"github.com/FyrmForge/stackr/internal/worker"
)

func cutTable(t *testing.T) (*Table, *[][]worker.Cut) {
	t.Helper()
	tb := New()
	tb.built = true // these tests drive Set directly
	tb.Restore = func(context.Context, string) error { return nil }
	tb.Exec = func(_ context.Context, argv ...string) error { // -D finds nothing
		if slices.Contains(argv, "-D") {
			return context.Canceled
		}
		return nil
	}
	tb.Read = func(context.Context, ...string) (string, error) { return "", context.Canceled }
	var got [][]worker.Cut
	tb.Flush = func(_ context.Context, c []worker.Cut) error { got = append(got, c); return nil }
	return tb, &got
}

func base(ports ...PortRule) Base {
	return Base{Range: netip.MustParsePrefix("10.208.0.0/12"), Own: []netip.Prefix{netip.MustParsePrefix("10.208.1.0/24")}, Ports: ports}
}

// A rule that tightens cuts the established flows it no longer admits; one
// that did not change cuts nothing; a failed flush is retried.
func TestTighteningCutsFlows(t *testing.T) {
	ctx := context.Background()
	tb, got := cutTable(t)
	src := netip.MustParsePrefix("203.0.113.0/24")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(tb.Rebuild(ctx, nil, base(PortRule{Proto: "tcp", Port: 5432, Sources: []netip.Prefix{src, netip.MustParsePrefix("198.51.100.7/32")}})))
	*got = nil
	must(tb.Rebuild(ctx, nil, base(PortRule{Proto: "tcp", Port: 5432, Sources: []netip.Prefix{src}})))
	if len(*got) != 1 || len((*got)[0]) != 1 || (*got)[0][0].Port != 5432 || len((*got)[0][0].Keep) != 1 {
		t.Fatalf("shrunk list: %+v", *got)
	}
	*got = nil
	must(tb.Rebuild(ctx, nil, base(PortRule{Proto: "tcp", Port: 5432, Sources: []netip.Prefix{src}})))
	if len(*got) != 0 {
		t.Fatalf("an unchanged rule flushed: %+v", *got)
	}
	// a failed flush leaves the cut pending for the next apply
	n := 0
	tb.Flush = func(_ context.Context, c []worker.Cut) error {
		n++
		if n == 1 {
			return context.DeadlineExceeded
		}
		if len(c) != 1 {
			t.Errorf("retry carries %+v", c)
		}
		return nil
	}
	if err := tb.Rebuild(ctx, nil, base(PortRule{Proto: "tcp", Port: 5432, Closed: true})); err == nil {
		t.Fatal("a failed flush was hidden")
	}
	must(tb.Rebuild(ctx, nil, base(PortRule{Proto: "tcp", Port: 5432, Closed: true})))
	if n != 2 {
		t.Fatalf("flush ran %d times", n)
	}
}

// wire is a cut as an older worker reads it: its JSON fields.
func wire(t *testing.T, batches [][]worker.Cut) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, b := range batches {
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		var m []map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m...)
	}
	return out
}

func lanBase() Base {
	b := base()
	b.Cluster = b.Range
	return b
}

// entry is one VIP routed to replica 10.208.2.10 with the given lan grants.
func entry(lan ...string) map[string]Entry {
	return map[string]Entry{"10.208.5.1": {Replicas: []string{"10.208.2.10"}, Lan: lan}}
}

// lanCuts builds the table with before, applies after and returns the cuts
// that change flushed.
func lanCuts(t *testing.T, before, after map[string]Entry) []map[string]any {
	t.Helper()
	ctx := context.Background()
	tb, got := cutTable(t)
	if err := tb.Rebuild(ctx, before, lanBase()); err != nil {
		t.Fatal(err)
	}
	*got = nil
	if err := tb.Rebuild(ctx, after, lanBase()); err != nil {
		t.Fatal(err)
	}
	return wire(t, *got)
}

// A removed lan grant cuts the replica's flows to that range and port, with
// the cluster ranges as Own so an older worker cuts wider, not weaker.
func TestLanRevokeCutsReplicaFlows(t *testing.T) {
	cs := lanCuts(t, entry("lan:192.168.1.0/24:8123"), entry())
	if len(cs) != 1 {
		t.Fatalf("removed grant cut %d times: %+v", len(cs), cs)
	}
	c := cs[0]
	if c["src"] != "10.208.2.10" || c["dst"] != "192.168.1.0/24" || c["dst_port"] != float64(8123) {
		t.Fatalf("removed grant cut: %+v", c)
	}
	if own, _ := c["own"].([]any); !slices.Contains(own, any("10.208.0.0/12")) {
		t.Fatalf("own lacks the cluster range: %+v", c["own"])
	}
}

// A grant that stays cuts nothing.
func TestLanKeptGrantCutsNothing(t *testing.T) {
	if cs := lanCuts(t, entry("lan:192.168.1.0/24:8123"), entry("lan:192.168.1.0/24:8123")); len(cs) != 0 {
		t.Fatalf("a kept grant cut: %+v", cs)
	}
}

// A wide range that goes while a smaller one inside it stays is cut once,
// to the wide range: the still allowed flows are cut too and reconnect.
func TestLanWideRangeCutsOnce(t *testing.T) {
	cs := lanCuts(t, entry("lan:192.168.0.0/16", "lan:192.168.1.0/24"), entry("lan:192.168.1.0/24"))
	if len(cs) != 1 || cs[0]["dst"] != "192.168.0.0/16" {
		t.Fatalf("wide range goes: %+v", cs)
	}
	if _, ok := cs[0]["dst_port"]; ok {
		t.Fatalf("a grant without a port carries one: %+v", cs[0])
	}
}

// An early grant that goes is cut while its replica is routed.
func TestLanRevokeCutsEarlyGrant(t *testing.T) {
	ctx := context.Background()
	tb, got := cutTable(t)
	if err := tb.Rebuild(ctx, nil, lanBase()); err != nil {
		t.Fatal(err)
	}
	if err := tb.Allow(ctx, "10.208.2.10", []string{"lan:192.168.1.0/24:8123"}); err != nil {
		t.Fatal(err)
	}
	*got = nil
	if err := tb.Rebuild(ctx, entry(), lanBase()); err != nil {
		t.Fatal(err)
	}
	cs := wire(t, *got)
	if len(cs) != 1 || cs[0]["src"] != "10.208.2.10" || cs[0]["dst"] != "192.168.1.0/24" {
		t.Fatalf("early grant goes: %+v", cs)
	}
}

// A replica that left the table has no flows worth cutting.
func TestLanCutOnlyForLiveReplicas(t *testing.T) {
	if cs := lanCuts(t, entry("lan:192.168.1.0/24:8123"), nil); len(cs) != 0 {
		t.Fatalf("a removed replica was cut: %+v", cs)
	}
}

// The first build has no earlier state, so it cuts nothing.
func TestLanFirstBuildCutsNothing(t *testing.T) {
	ctx := context.Background()
	tb, got := cutTable(t)
	if err := tb.Rebuild(ctx, entry("lan:192.168.1.0/24:8123"), lanBase()); err != nil {
		t.Fatal(err)
	}
	if len(*got) != 0 {
		t.Fatalf("first build cut: %+v", wire(t, *got))
	}
}

// A failed lan cut stays pending and goes out with the next apply.
func TestLanCutRetried(t *testing.T) {
	ctx := context.Background()
	tb, got := cutTable(t)
	if err := tb.Rebuild(ctx, entry("lan:192.168.1.0/24:8123"), lanBase()); err != nil {
		t.Fatal(err)
	}
	n := 0
	tb.Flush = func(_ context.Context, c []worker.Cut) error {
		n++
		if n == 1 {
			return context.DeadlineExceeded
		}
		*got = append(*got, c)
		return nil
	}
	if err := tb.Rebuild(ctx, entry(), lanBase()); err == nil {
		t.Fatal("a failed flush was hidden")
	}
	if err := tb.Rebuild(ctx, entry(), lanBase()); err != nil {
		t.Fatal(err)
	}
	if cs := wire(t, *got); len(cs) != 1 || cs[0]["dst"] != "192.168.1.0/24" {
		t.Fatalf("retry carries %+v", cs)
	}
}
