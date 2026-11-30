package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// switchNoneOff turns "internet: none" off for one sequential test (the
// package runs with it on): no t.Parallel in the tests that call it, so the
// parallel ones resume only after the cleanup.
func switchNoneOff(t *testing.T) {
	t.Helper()
	SetInternetNoneForTests(false)
	t.Cleanup(func() { SetInternetNoneForTests(true) })
}

// failGrants is a grant store whose read fails.
type failGrants struct{ store.HostGrantStore }

func (failGrants) GetByStack(context.Context, string) (store.HostGrant, error) {
	return store.HostGrant{}, errors.New("read failed")
}

const noneOffMsg = "internet: none is not available yet"

// With the switch off a tile is refused none on create and on update, and
// takes "" and open.
func TestNoneOffRefusedOnTile(t *testing.T) {
	switchNoneOff(t)
	w, tl := widenRig(t)
	ctx := context.Background()
	mk := func(v string) error {
		_, err := w.orch.CreateTile(ctx, Tile{StackID: tl.StackID, EnvironmentID: tl.EnvironmentID, Name: "n" + v, Kind: "image", ImageRef: "nginx:1", ContainerPort: 80, Internet: v})
		return err
	}
	if err := mk("none"); err == nil || !strings.Contains(err.Error(), noneOffMsg) {
		t.Fatalf("create none = %v", err)
	}
	for _, v := range []string{"", "open"} {
		if err := mk(v); err != nil {
			t.Fatalf("create %q: %v", v, err)
		}
	}
	_, _, err := w.orch.UpdateTile(ctx, tl.ID, func(x *Tile) error { x.Internet = "none"; return nil })
	if err == nil || !strings.Contains(err.Error(), noneOffMsg) {
		t.Fatalf("update none = %v", err)
	}
	if _, ok := errs.IsInvalid(err); !ok {
		t.Fatalf("update none is not a refusal: %v", err)
	}
	for _, v := range []string{"", "open"} {
		if _, _, err := w.orch.UpdateTile(ctx, tl.ID, func(x *Tile) error { x.Internet = v; return nil }); err != nil {
			t.Fatalf("update %q: %v", v, err)
		}
	}
}

// A row that already holds none (a test cluster from before) is not cut off:
// no drop in a rebuild or an early hold, and no internet:open ask for an open
// tile under a stored server none.
func TestNoneOffStoredNoneIsOpen(t *testing.T) {
	ctx := context.Background()
	SetInternetNoneForTests(true) // the server rung can only be written with it on
	r := lanRig(t)
	must(t, r.orch.settings.SetDefaults(ctx, map[string]string{"internet": "none"}))
	a, b := r.tiles["a"], r.tiles["b"]
	a.Internet = "none"
	b.Internet = "open"
	must(t, r.st.Tiles.Update(ctx, a))
	must(t, r.st.Tiles.Update(ctx, b))
	switchNoneOff(t)
	r.fake.Details["ra"] = docker.Detail{Running: true, Networks: map[string]string{"n": "10.0.0.3"}}
	r.fake.Containers[1].Nets = map[string]string{"n": "10.0.0.3"}
	must(t, r.orch.rebuildVIPs(ctx))
	if s := lastScript(r); strings.Contains(s, "-s 10.0.0.3/32 -j DROP") {
		t.Fatalf("a stored none dropped a tile:\n%s", s)
	}
	r.fake.Details["rnew"] = docker.Detail{Running: true, Networks: map[string]string{"n": "10.0.0.20"}}
	_ = r.orch.earlyLan(ctx, a, "rnew", true)
	if s := lastScript(r); strings.Contains(s, "-s 10.0.0.20/32 -j DROP") {
		t.Fatalf("an early hold dropped a stored none:\n%s", s)
	}
	// a failing grant read closes nothing while none is off
	r.orch.hostgrant = hostgrant.New(failGrants{r.st.HostGrants})
	nets, err := r.orch.holdNone(ctx, a, "ra", []docker.NetAttach{{Name: "n"}})
	if err != nil || len(nets) != 1 || nets[0].IPv4 != "" {
		t.Fatalf("hold after a grant read error = %+v, %v", nets, err)
	}
	r.fake.Details["rerr"] = docker.Detail{Running: true, Networks: map[string]string{"n": "10.0.0.21"}}
	_ = r.orch.earlyLan(ctx, a, "rerr", true)
	if s := lastScript(r); strings.Contains(s, "-s 10.0.0.21/32 -j DROP") {
		t.Fatalf("a grant read error dropped a tile:\n%s", s)
	}
	r.orch.hostgrant = hostgrant.New(r.st.HostGrants)
	e, err := r.orch.envs.Get(ctx, b.EnvironmentID)
	must(t, err)
	g, err := r.orch.hostgrant.Of(ctx, b.StackID)
	must(t, err)
	if none, err := r.orch.tileNoInternet(ctx, a, e, g); err != nil || none {
		t.Fatalf("tileNoInternet(a) = %v, %v", none, err)
	}
	st, err := r.orch.stacks.Get(ctx, b.StackID)
	must(t, err)
	wd, err := r.orch.deploy.Widen(ctx, st, e, b)
	must(t, err)
	for _, l := range wd.Lines {
		if _, p := hostgrant.Split(l); p == hostgrant.InternetOpen {
			t.Fatalf("an open tile asks for internet:open: %v", wd.Lines)
		}
	}
}

// Removing every published port takes the allow list with it; clearing the
// list alone while ports remain is still refused.
func TestPortsClearedTakeAllowList(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name string
		edit func(*Tile)
		ok   bool
	}{
		{"ports only", func(x *Tile) { x.PublishedPorts = "" }, true},
		{"both", func(x *Tile) { x.PublishedPorts, x.PublishedAllow = "", "" }, true},
		{"allow only", func(x *Tile) { x.PublishedAllow = "" }, false},
	} {
		w, tl := widenRig(t)
		_, _, err := w.orch.UpdateTile(ctx, tl.ID, func(x *Tile) error { x.PublishedPorts, x.PublishedAllow = "5432:5432", "10.0.0.1"; return nil })
		must(t, err)
		got, _, err := w.orch.UpdateTile(ctx, tl.ID, func(x *Tile) error { c.edit(x); return nil })
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok = %v", c.name, err, c.ok)
			continue
		}
		if c.ok && (got.PublishedPorts != "" || got.PublishedAllow != "") {
			t.Errorf("%s: ports %q allow %q left", c.name, got.PublishedPorts, got.PublishedAllow)
		}
	}
}
