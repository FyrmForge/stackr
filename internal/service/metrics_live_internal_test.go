package service

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/api/stream/wire"
	"github.com/FyrmForge/stackr/internal/service/internal/metrics"
)

// An open graph gets only its own series of the newest round, and only once.
func TestMetricsAfterScope(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(2_000_000, 0)
	tile := "b3d7aa59-c598-45e3"
	o := &Orchestrator{}
	o.metrics.seq, o.metrics.last = 7, []metrics.Point{
		{Key: "node:a", Name: "cpu_pct", T: t0, V: 1},
		{Key: "node:b", Name: "cpu_pct", T: t0, V: 2},
		{Key: LinkKey("b", "a"), Name: "rtt_ms", T: t0, V: 3},
		{Key: "tile:" + tile, Name: "mem", T: t0, V: 4},
		{Key: "ctr:" + tile + "/stackr-web-b3d7aa59-abc123-1", Name: "mem", T: t0, V: 5},
		{Key: "ctr:other/stackr-web-other-1", Name: "mem", T: t0, V: 6},
		{Key: "tile:other", Name: "mem", T: t0, V: 7},
	}
	body, seq := o.MetricsAfter(MetricsScope{key: "node:a"}, 6)
	if s, ok := body.(Series); !ok || seq != 7 || len(s) != 1 || s["cpu_pct"][0].V != 1 {
		t.Fatalf("node = %v %d", body, seq)
	}
	if body, _ := o.MetricsAfter(MetricsScope{key: "node:a"}, 7); body != nil {
		t.Fatalf("a seen round came again: %v", body)
	}
	if body, _ := o.MetricsAfter(MetricsScope{key: LinkKey("a", "b")}, 6); body.(Series)["rtt_ms"][0].V != 3 {
		t.Fatalf("link = %v", body)
	}
	body, _ = o.MetricsAfter(MetricsScope{key: "tile:" + tile, tile: tile}, 6)
	tm, ok := body.(TileMetricsOut)
	if !ok || len(tm.Tile) != 1 || tm.Tile["mem"][0].V != 4 || len(tm.Replicas) != 1 || tm.Replicas["abc123-1"]["mem"][0].V != 5 {
		t.Fatalf("tile = %+v", body)
	}
	if body, _ := o.MetricsAfter(MetricsScope{key: "node:zzz"}, 6); body != nil {
		t.Fatalf("empty scope sent %v", body)
	}
}

// A finished run's points are stored and wait for the next round's graphs.
func TestRunPointsReachGraphs(t *testing.T) {
	t.Parallel()
	o := &Orchestrator{cfg: Config{Metrics: &metrics.Memory{}}}
	o.writeRunPoints(context.Background(), []metrics.Point{{Key: "tile:t1", Name: "run_s", T: time.Now(), V: 3}})
	if len(o.metrics.runs) != 1 {
		t.Fatalf("queued = %v", o.metrics.runs)
	}
	got, err := o.metricsStore().Query(context.Background(), "tile:t1", time.Now().Add(-time.Hour), time.Now().Add(time.Minute), time.Minute)
	if err != nil || len(got["run_s"]) != 1 {
		t.Fatalf("stored = %v %v", got, err)
	}
}

// The points event may carry only the bodies MetricsAfter really returns, so
// the contract is checked against what it sends for a node and a tile scope.
func TestMetricsPointsBodyTypes(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(2_000_000, 0)
	o := &Orchestrator{}
	o.metrics.seq, o.metrics.last = 1, []metrics.Point{
		{Key: "node:a", Name: "cpu_pct", T: t0, V: 1},
		{Key: "tile:t", Name: "mem", T: t0, V: 2},
	}
	nodeBody, _ := o.MetricsAfter(MetricsScope{key: "node:a"}, 0)
	tileBody, _ := o.MetricsAfter(MetricsScope{key: "tile:t", tile: "t"}, 0)
	ct, _ := wire.For(wire.Metrics)
	ev, _ := ct.Event("points")
	got := []string{fmt.Sprintf("%T", nodeBody), fmt.Sprintf("%T", tileBody)}
	if !slices.Equal(ev.Types, got) {
		t.Fatalf("points allows %v, MetricsAfter sends %v", ev.Types, got)
	}
}
