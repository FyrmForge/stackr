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

// A tile with no internet keeps the drop of the addresses its containers were
// made with while they are not running (Docker may start one by itself); the
// VIP goes only when nothing is left to close. A tile with internet is as before.
func TestRouteKeepsPinnedAddressesOfStoppedReplicas(t *testing.T) {
	l, fake, v, base := setup(t)
	tl, err := l.Create(ctx, svc(base, "api"))
	must(t, err)
	fake.Containers = []docker.Container{
		{ID: "pause", State: "running", Nets: map[string]string{"n": "10.0.0.2"}, Labels: map[string]string{tile.LabelTile: tl.ID, tile.LabelRole: "pause"}},
		{ID: "r1", State: "exited", Labels: map[string]string{tile.LabelTile: tl.ID, tile.LabelRole: "replica"}},
	}
	fake.Details = map[string]docker.Detail{
		"pause": {Running: true, Networks: map[string]string{"n": "10.0.0.2"}},
		"r1":    {Pinned: map[string]string{"n": "10.0.0.250", "shared": "10.9.0.250"}},
	}
	want := []string{"10.0.0.250", "10.9.0.250"}
	must(t, l.Route(ctx, tl, "n", nil, true))
	if r, ok := v.set["10.0.0.2"]; !ok || len(r) != 0 || !slices.Equal(v.closed["10.0.0.2"], want) {
		t.Fatalf("Route: replicas %v closed %v", v.set, v.closed)
	}
	delete(v.set, "10.0.0.2")
	must(t, l.RouteFrom(ctx, tl, "n", nil, true, fake.Containers))
	if _, ok := v.set["10.0.0.2"]; !ok || !slices.Equal(v.closed["10.0.0.2"], want) {
		t.Fatalf("RouteFrom: %v %v", v.set, v.closed)
	}
	// open tile: no replicas, no VIP
	must(t, l.RouteFrom(ctx, tl, "n", nil, false, fake.Containers))
	if _, ok := v.set["10.0.0.2"]; ok {
		t.Fatalf("an open tile kept its VIP: %v", v.set)
	}
	// the container is removed: nothing left to close
	must(t, l.RouteFrom(ctx, tl, "n", nil, true, fake.Containers[:1]))
	if _, ok := v.set["10.0.0.2"]; ok {
		t.Fatalf("removed container still closed: %v", v.set)
	}
}

// The early entry outlives the container: a run container is stopped and
// removed before Early(off), on a normal end and on a cancelled context.
func TestRunOnceEarlyOffAfterStopRemove(t *testing.T) {
	for name, cancelled := range map[string]bool{"normal": false, "cancelled": true} {
		t.Run(name, func(t *testing.T) {
			l, fake, _, base := setup(t)
			var off []string
			l.Early = func(_ context.Context, _ store.Tile, id string, v bool) error {
				if !v {
					if !called(fake, "StopRemove") {
						t.Errorf("early off for %s before its StopRemove", id)
					}
					off = append(off, id)
				}
				return nil
			}
			fake.RunID = "r1"
			fake.WaitBlock = cancelled
			tl, err := l.Create(ctx, svc(base, "api"))
			must(t, err)
			rctx, cancel := context.WithCancel(ctx)
			if cancelled {
				cancel()
			}
			defer cancel()
			_, _, _ = l.RunOnce(rctx, tl, docker.ContainerSpec{Name: "run"}, "run1", io.Discard)
			if !slices.Equal(off, []string{"r1"}) || !called(fake, "StopRemove") {
				t.Fatalf("off %v calls %v", off, fake.Calls())
			}
		})
	}
}

// A container that could not be removed may still run: its early entry (the
// DROP) stays, on a gate failure and at the end of a run.
func TestEarlyKeptWhenStopRemoveFails(t *testing.T) {
	l, fake, _, base := setup(t)
	var off []string
	l.Early = func(_ context.Context, _ store.Tile, id string, v bool) error {
		if !v {
			off = append(off, id)
		}
		return nil
	}
	fake.Err = map[string]error{"StopRemove": errors.New("daemon busy")}
	fake.RunID = "bad"
	fake.Details = map[string]docker.Detail{"bad": {Running: true, Health: "unhealthy"}}
	tl, err := l.Create(ctx, svc(base, "api"))
	must(t, err)
	if _, err := l.Start(ctx, tl, docker.ContainerSpec{Name: "api-1"}, io.Discard); err == nil {
		t.Fatal("gate passed")
	}
	fake.RunID = "r1"
	_, _, _ = l.RunOnce(ctx, tl, docker.ContainerSpec{Name: "run"}, "run1", io.Discard)
	if len(off) != 0 {
		t.Fatalf("early off with the container still there: %v", off)
	}
}

// A failed early(on) is fatal: the replica at its gate and a run container
// are stopped and the call fails, as StartContainer does.
func TestEarlyOnFailureIsFatal(t *testing.T) {
	l, fake, _, base := setup(t)
	l.Early = func(_ context.Context, _ store.Tile, _ string, v bool) error {
		if v {
			return errors.New("no rules")
		}
		return nil
	}
	fake.RunID = "c1"
	fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy"}}
	tl, err := l.Create(ctx, svc(base, "api"))
	must(t, err)
	if _, err := l.Start(ctx, tl, docker.ContainerSpec{Name: "api-1"}, io.Discard); err == nil || !called(fake, "StopRemove") {
		t.Fatalf("the gate went on without its rules: %v", err)
	}
	if _, _, err := l.RunOnce(ctx, tl, docker.ContainerSpec{Name: "run"}, "run1", io.Discard); err == nil {
		t.Fatal("a run went on without its rules")
	}
}

// A container that could not be stopped keeps its hold.
func TestStartContainerKeepsHoldWhenStopFails(t *testing.T) {
	l, fake, _, base := setup(t)
	tl, err := l.Create(ctx, svc(base, "api"))
	must(t, err)
	fake.Containers = []docker.Container{{ID: "c1", Labels: map[string]string{tile.LabelTile: tl.ID}}}
	var unheld int
	l.Unhold = func(context.Context, store.Tile, string) { unheld++ }
	l.Early = func(context.Context, store.Tile, string, bool) error { return errors.New("no rules") }
	fake.Err = map[string]error{"Stop": errors.New("daemon busy")}
	if err := l.StartContainer(ctx, tl.ID, "c1"); err == nil {
		t.Fatal("start went on")
	}
	if unheld != 0 {
		t.Fatalf("hold released with the container possibly running: %d", unheld)
	}
}

// A stopped none replica whose Inspect fails (not "no such container") is a
// failed read: the rules stay as they are; a vanished one is just skipped.
func TestRouteFromUnreadableStoppedReplicaFails(t *testing.T) {
	l, fake, v, base := setup(t)
	tl, err := l.Create(ctx, svc(base, "api"))
	must(t, err)
	fake.Containers = []docker.Container{
		{ID: "pause", State: "running", Nets: map[string]string{"n": "10.0.0.2"}, Labels: map[string]string{tile.LabelTile: tl.ID, tile.LabelRole: "pause"}},
		{ID: "r1", State: "exited", Labels: map[string]string{tile.LabelTile: tl.ID, tile.LabelRole: "replica"}},
	}
	fake.Err = map[string]error{"Inspect(r1)": errors.New("daemon busy")}
	if err := l.RouteFrom(ctx, tl, "n", nil, true, fake.Containers); err == nil || len(v.set) != 0 {
		t.Fatalf("unreadable replica: err %v set %v", err, v.set)
	}
	fake.Err = map[string]error{"Inspect(r1)": docker.ErrNotFound}
	if err := l.RouteFrom(ctx, tl, "n", nil, true, fake.Containers); err != nil {
		t.Fatalf("a vanished replica failed the route: %v", err)
	}
}
