package service

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
)

func closedRouter(f *dockerfake.Fake) *DockerRouter {
	r := NewRouter(map[string]Docker{"n": f})
	r.Closed = func(context.Context, string) (bool, error) { return true, nil }
	r.Used = func(context.Context) (map[netip.Addr]bool, error) { return map[netip.Addr]bool{}, nil }
	f.Addrs = map[string][2]string{"net": {"", "10.208.3.0/24"}}
	f.Networks = []string{"net"} // layout 2
	return r
}

var closedSpec = docker.ContainerSpec{
	Name: "web-1", Image: "nginx:1", Labels: map[string]string{tile.LabelTile: "t1", tile.LabelRole: "replica"},
	Networks: []docker.NetAttach{{Name: "net"}},
}

// A network made since the last rules rebuild: the rules are built, with its
// closed range, before the container exists; a failed build refuses the create.
func TestGateBuildsRulesBeforeAClosedCreate(t *testing.T) {
	t.Parallel()
	ctx := WithNode(context.Background(), "n")
	f := dockerfake.New()
	r := closedRouter(f)
	var asked []netip.Prefix
	var specsAtAsk int
	r.Rules = func(_ context.Context, c []netip.Prefix) error {
		asked, specsAtAsk = c, len(f.Specs)
		return nil
	}
	if _, err := r.Create(ctx, closedSpec); err != nil {
		t.Fatal(err)
	}
	want := netip.MustParsePrefix("10.208.3.192/26")
	if len(asked) != 1 || asked[0] != want || specsAtAsk != 0 || len(f.Specs) != 1 {
		t.Fatalf("rules asked for %v with %d specs made, %d after; want %s first", asked, specsAtAsk, len(f.Specs), want)
	}

	f2 := dockerfake.New()
	r2 := closedRouter(f2)
	r2.Rules = func(context.Context, []netip.Prefix) error { return errors.New("restore failed") }
	if _, err := r2.Create(ctx, closedSpec); err == nil || len(f2.Specs) != 0 {
		t.Fatalf("create = %v with %d specs, want a refusal and none", err, len(f2.Specs))
	}
}

// The orchestrator's hook rebuilds only for a range its applied rules lack.
func TestClosedRulesReadySkipsACoveredRange(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	node := ctlNode(t, w.orch).ID
	ctx := WithNode(context.Background(), node)
	rng := netip.MustParsePrefix("10.208.3.192/26")
	w.orch.closedApplied.Store(node, []netip.Prefix{rng})
	if err := w.orch.closedRulesReady(ctx, []netip.Prefix{rng}); err != nil {
		t.Fatal(err)
	}
	w.fake.Err = map[string]error{"List": errors.New("docker down")}
	if err := w.orch.closedRulesReady(ctx, []netip.Prefix{netip.MustParsePrefix("10.208.4.192/26")}); err != nil {
		// the world's VIP is a stub: nothing to rebuild, no error
		t.Fatal(err)
	}
}

// A failed owner read on Connect is the caller's error, never "no owner".
func TestConnectRefusesWhenTheOwnerCannotBeRead(t *testing.T) {
	t.Parallel()
	f := dockerfake.New()
	r := closedRouter(f)
	f.Err = map[string]error{"List": errors.New("docker down")}
	err := r.Connect(WithNode(context.Background(), "n"), "net", "c1", nil, "")
	if err == nil {
		t.Fatal("connect went through with an unreadable owner")
	}
	for _, c := range f.Calls() {
		if c.Method == "Connect" {
			t.Fatal("Connect reached the daemon")
		}
	}
}

// Start of an existing container of a closed tile with an open address
// removes it and errors; one in the closed range starts; an unreadable
// container is refused.
func TestStartRefusesAStaleOpenContainer(t *testing.T) {
	t.Parallel()
	ctx := WithNode(context.Background(), "n")
	for name, tc := range map[string]struct {
		nets, pinned map[string]string
		inspect      error
		want         error
		removed      bool
	}{
		"open address":            {nets: map[string]string{"net": "10.208.3.5"}, want: ErrStaleOpen, removed: true},
		"stopped, pinned open":    {nets: map[string]string{"net": ""}, pinned: map[string]string{"net": "10.208.3.5"}, want: ErrStaleOpen, removed: true},
		"stopped, unpinned":       {nets: map[string]string{"net": ""}, want: ErrStaleOpen, removed: true},
		"stopped, pinned closed":  {nets: map[string]string{"net": ""}, pinned: map[string]string{"net": "10.208.3.200"}},
		"running in closed range": {nets: map[string]string{"net": "10.208.3.200"}},
		"unreadable":              {nets: map[string]string{"net": "10.208.3.5"}, inspect: errors.New("daemon down"), want: errors.New("daemon down")},
	} {
		t.Run(name, func(t *testing.T) {
			f := dockerfake.New()
			r := closedRouter(f)
			f.Containers = []docker.Container{{ID: "c1", Name: "c1", State: "exited", Labels: map[string]string{tile.LabelTile: "t1", tile.LabelRole: "replica"}}}
			f.Details = map[string]docker.Detail{"c1": {Networks: tc.nets, Pinned: tc.pinned}}
			if tc.inspect != nil {
				f.Err = map[string]error{"Inspect": tc.inspect}
			}
			err := r.Start(ctx, "c1")
			if (tc.want == nil) != (err == nil) || (tc.want == ErrStaleOpen && !errors.Is(err, ErrStaleOpen)) {
				t.Fatalf("start = %v, want %v", err, tc.want)
			}
			var gone, started bool
			for _, c := range f.Calls() {
				gone = gone || c.Method == "StopRemove"
				started = started || c.Method == "Start"
			}
			if gone != tc.removed || started != (tc.want == nil) {
				t.Errorf("removed %v started %v, want removed %v started %v", gone, started, tc.removed, tc.want == nil)
			}
		})
	}
}

func TestStartWithoutRemovalRetainsAStaleOpenRepairReplica(t *testing.T) {
	t.Parallel()
	ctx := WithNode(t.Context(), "n")
	f := dockerfake.New()
	r := closedRouter(f)
	f.Containers = []docker.Container{{ID: "repair", State: "created",
		Labels: map[string]string{tile.LabelTile: "t1", tile.LabelRole: "replica"}}}
	f.Details = map[string]docker.Detail{"repair": {Networks: map[string]string{"net": ""},
		Pinned: map[string]string{"net": "10.208.3.5"}}}
	if err := r.StartWithoutRemoval(ctx, "repair"); !pmConflict(err) {
		t.Fatalf("accepted a repair replica with an open address: %v", err)
	}
	for _, c := range f.Calls() {
		if c.Method == "Start" || c.Method == "StopRemove" || c.Method == "RemoveStopped" {
			t.Fatalf("repair start changed the stale-open container: %+v", c)
		}
	}
}
