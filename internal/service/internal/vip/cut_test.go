package vip

import (
	"context"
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
	// a tile turns none
	must(tb.Rebuild(ctx, map[string]Entry{"10.208.1.9": {Replicas: []string{"10.208.1.10"}, Close: []string{"10.208.1.10"}}},
		base(PortRule{Proto: "tcp", Port: 5432, Sources: []netip.Prefix{src}})))
	if len(*got) != 1 || (*got)[0][0].Src != "10.208.1.10" || len((*got)[0][0].Own) != 1 {
		t.Fatalf("none tile: %+v", *got)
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
