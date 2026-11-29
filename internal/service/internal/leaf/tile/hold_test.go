package tile_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func TestHoldBeforeRun(t *testing.T) {
	l, fake, _, base := setup(t)
	var order []string
	l.Hold = func(_ context.Context, _ store.Tile, name string, nets []docker.NetAttach) ([]docker.NetAttach, error) {
		order = append(order, "hold")
		if len(fake.Calls()) != 0 {
			t.Errorf("docker was called before the hold: %v", fake.Calls())
		}
		out := slices.Clone(nets)
		out[0].IPv4 = "10.0.0.250"
		return out, nil
	}
	fake.RunID = "c1"
	fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy"}}
	tl, err := l.Create(ctx, svc(base, "api"))
	must(t, err)
	if _, err := l.Start(ctx, tl, docker.ContainerSpec{Name: "api-1", Networks: []docker.NetAttach{{Name: "n"}}}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(order) != 1 || fake.Specs[0].Networks[0].IPv4 != "10.0.0.250" {
		t.Fatalf("hold %v, spec %+v", order, fake.Specs)
	}
	if calls := fake.Calls(); calls[0].Method != "Run" || len(order) == 0 {
		t.Fatalf("calls %v", calls)
	}
}

// The hold comes before the create, and a failed hold means no container.
func TestHoldFailureStopsTheStart(t *testing.T) {
	l, fake, _, base := setup(t)
	l.Hold = func(context.Context, store.Tile, string, []docker.NetAttach) ([]docker.NetAttach, error) {
		return nil, errors.New("no iptables")
	}
	tl, err := l.Create(ctx, svc(base, "api"))
	must(t, err)
	spec := docker.ContainerSpec{Name: "api-1", Networks: []docker.NetAttach{{Name: "n"}}}
	if _, err := l.Start(ctx, tl, spec, io.Discard); err == nil || !strings.Contains(err.Error(), "firewall rules") {
		t.Fatalf("start = %v", err)
	}
	if _, err := l.CreateReplica(ctx, tl, spec); err == nil {
		t.Fatal("create went through")
	}
	if _, _, err := runOnce(l, tl, spec); err == nil {
		t.Fatal("run went through")
	}
	for _, m := range []string{"Run", "Create", "Start"} {
		if called(fake, m) {
			t.Errorf("%s was called", m)
		}
	}
}

func runOnce(l *tile.Leaf, tl store.Tile, spec docker.ContainerSpec) (int, docker.Usage, error) {
	return l.RunOnce(ctx, tl, spec, "run1", io.Discard)
}

// One-off runs and created replicas get the pinned addresses; a refused run
// releases the hold; a taken address picks again, a bounded number of times.
func TestHoldRunOnceAndRepick(t *testing.T) {
	l, fake, _, base := setup(t)
	var events []string
	n := 0
	l.Hold = func(_ context.Context, _ store.Tile, name string, nets []docker.NetAttach) ([]docker.NetAttach, error) {
		n++
		events = append(events, "hold")
		out := slices.Clone(nets)
		out[0].IPv4 = "10.0.0." + string(rune('0'+n))
		return out, nil
	}
	l.Unhold = func(context.Context, store.Tile, string) { events = append(events, "unhold") }
	fake.RunID = "r1"
	tl, err := l.Create(ctx, svc(base, "api"))
	must(t, err)
	spec := docker.ContainerSpec{Name: "api-run", Networks: []docker.NetAttach{{Name: "n"}}}
	if _, _, err := runOnce(l, tl, spec); err != nil {
		t.Fatal(err)
	}
	if fake.Specs[0].Networks[0].IPv4 != "10.0.0.1" {
		t.Fatalf("run spec %+v", fake.Specs[0].Networks)
	}
	// Created replica: pinned, and the hold made before the create.
	if _, err := l.CreateReplica(ctx, tl, spec); err != nil || fake.Specs[1].Networks[0].IPv4 != "10.0.0.2" {
		t.Fatalf("create: %v %+v", err, fake.Specs)
	}
	// Address in use: the hold is released and a new address is picked, up to 5 times.
	fake.Err = map[string]error{"Run": errors.New("Address already in use")}
	events, n = nil, 0
	if _, _, err := runOnce(l, tl, spec); err == nil {
		t.Fatal("endless retries succeeded")
	}
	if n != 5 || strings.Count(strings.Join(events, ","), "unhold") != 5 {
		t.Fatalf("holds %d, events %v", n, events)
	}
	// Another error is not retried; the hold is released.
	fake.Err = map[string]error{"Run": errors.New("no such image")}
	events, n = nil, 0
	if _, _, err := runOnce(l, tl, spec); err == nil || n != 1 || !slices.Equal(events, []string{"hold", "unhold"}) {
		t.Fatalf("n %d events %v err %v", n, events, err)
	}
}

// A start that fails after Create (Launch) releases the hold through Early(off),
// before the container is removed; Hold is not called for Launch.
func TestLaunchFailureTellsEarlyOff(t *testing.T) {
	l, fake, _, base := setup(t)
	var off []string
	l.Early = func(_ context.Context, _ store.Tile, id string, v bool) error {
		if !v {
			off = append(off, id)
		}
		return nil
	}
	fake.RunID = "c1"
	fake.Err = map[string]error{"Start": errors.New("boom")}
	tl, err := l.Create(ctx, svc(base, "api"))
	must(t, err)
	id, err := l.CreateReplica(ctx, tl, docker.ContainerSpec{Name: "api-1"})
	must(t, err)
	if err := l.Launch(ctx, tl, id, io.Discard); err == nil {
		t.Fatal("launch passed")
	}
	if !slices.Equal(off, []string{"c1"}) {
		t.Fatalf("early off: %v", off)
	}
}

// A stopped container made with pinned addresses gets its hold back before it
// starts, and the hold is released when the start fails; one without pins and
// a host-network tile are left alone.
func TestStartContainerHoldsPinned(t *testing.T) {
	l, fake, _, base := setup(t)
	tl, err := l.Create(ctx, svc(base, "api"))
	must(t, err)
	fake.Containers = []docker.Container{{ID: "c1", Labels: map[string]string{tile.LabelTile: tl.ID}}}
	fake.Details = map[string]docker.Detail{"c1": {
		Name: "api-1", Networks: map[string]string{"n": ""}, Pinned: map[string]string{"n": "10.0.0.9"},
	}}
	var got []docker.NetAttach
	var events []string
	l.Hold = func(_ context.Context, _ store.Tile, name string, nets []docker.NetAttach) ([]docker.NetAttach, error) {
		got = nets
		events = append(events, "hold "+name)
		return nets, nil
	}
	l.Unhold = func(_ context.Context, _ store.Tile, name string) { events = append(events, "unhold "+name) }
	must(t, l.StartContainer(ctx, tl.ID, "c1"))
	if len(got) != 1 || got[0].IPv4 != "10.0.0.9" || !slices.Equal(events, []string{"hold api-1"}) {
		t.Fatalf("hold %v events %v", got, events)
	}
	events = nil
	fake.Err = map[string]error{"Start": errors.New("boom")}
	if err := l.StartContainer(ctx, tl.ID, "c1"); err == nil || !slices.Equal(events, []string{"hold api-1", "unhold api-1"}) {
		t.Fatalf("failed start: %v %v", err, events)
	}
	// No pins (made before the tile lost its internet): nothing to hold.
	events = nil
	fake.Err = nil
	fake.Details["c1"] = docker.Detail{Name: "api-1", Networks: map[string]string{"n": ""}}
	must(t, l.StartContainer(ctx, tl.ID, "c1"))
	if len(events) != 0 {
		t.Fatalf("events %v", events)
	}
}
