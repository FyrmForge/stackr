package render

import (
	"fmt"
	"slices"
	"testing"

	"github.com/FyrmForge/stackr/internal/api/stream/wire"
	"github.com/FyrmForge/stackr/internal/service"
)

// The tunnel's events URL already has a query; after= joins it, it never
// starts a second one (that was a 404 and no live tunnel graphs).
func TestWithAfter(t *testing.T) {
	for in, want := range map[string]string{
		"/-/tiles/web/metrics/events":      "/-/tiles/web/metrics/events?after=7",
		"/-/cluster/tunnel/events?a=x&b=y": "/-/cluster/tunnel/events?a=x&b=y&after=7",
	} {
		if got := withAfter(in, 7); got != want {
			t.Errorf("withAfter(%q) = %q, want %q", in, got, want)
		}
	}
}

// The points event may carry only the bodies MetricsAfter sends: renaming one
// of these types breaks here, not on the live socket.
func TestMetricsPointsTypes(t *testing.T) {
	ct, _ := wire.For(wire.Metrics)
	ev, _ := ct.Event("points")
	want := []string{fmt.Sprintf("%T", service.Series{}), fmt.Sprintf("%T", service.TileMetricsOut{})}
	if !slices.Equal(ev.Types, want) {
		t.Fatalf("points allows %v, MetricsAfter sends %v", ev.Types, want)
	}
}
