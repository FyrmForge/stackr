package deploy_test

import (
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/params"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// A tile with host access parks before any container starts; once the
// stack is granted the host line is a plain bind and privileged is set; a
// revoke parks the next deploy while the running tile stays.
func TestHostAccessGate(t *testing.T) {
	w := setup(t)
	w.f.HostGrants = hostgrant.New(w.st.HostGrants)
	tl := w.tile
	tl.Volumes = "host:/var/run/docker.sock:/var/run/docker.sock:ro"
	tl.Devices = "/dev/dri"
	tl.Privileged = true

	_, err := w.f.Run(ctx, tl, "nginx:1", io.Discard, nil)
	n, ok := errs.IsNeedsApproval(err)
	if !ok || n.Stack != tl.StackID {
		t.Fatalf("run without a grant = %v", err)
	}
	if ask, _ := hostgrant.Parse(n.What); len(ask.Lines) != 4 || !ask.Has(hostgrant.Line(tl.Slug, hostgrant.Privileged)) {
		t.Errorf("asked for %+v (%q)", ask, n.What)
	}
	if len(w.fake.Specs) != 0 {
		t.Fatalf("a container started before approval: %+v", w.fake.Specs)
	}

	now := time.Now()
	must(t, w.st.Users.Create(ctx, store.User{ID: "adm", Email: "a@b.c", Name: "A", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}))
	ask, _ := hostgrant.Parse(n.What)
	_, err = w.f.HostGrants.Approve(ctx, tl.StackID, "adm", ask)
	must(t, err)
	if _, err = w.f.Run(ctx, tl, "nginx:1", io.Discard, nil); err != nil {
		t.Fatalf("run with the grant: %v", err)
	}
	s := w.fake.Specs[len(w.fake.Specs)-1]
	if s.PidsLimit != 4096 {
		t.Errorf("PidsLimit = %d, want the 4096 default", s.PidsLimit)
	}
	if !slices.Contains(s.Volumes, "/var/run/docker.sock:/var/run/docker.sock:ro") || !s.Privileged {
		t.Errorf("spec = binds %v privileged %v", s.Volumes, s.Privileged)
	}

	// A privileged flag the grant does not say is never set.
	g, err := w.f.HostGrants.Row(ctx, tl.StackID)
	must(t, err)
	g.Lines = strings.ReplaceAll(g.Lines, tl.Slug+" privileged", "")
	must(t, w.st.HostGrants.Update(ctx, g))
	if _, err = w.f.Run(ctx, tl, "nginx:1", io.Discard, nil); err == nil {
		t.Fatal("privileged ran on a grant without it")
	}

	must(t, w.f.HostGrants.Revoke(ctx, tl.StackID, ""))
	if _, err = w.f.Run(ctx, tl, "nginx:1", io.Discard, nil); err == nil {
		t.Fatal("a revoked grant still deploys")
	} else if _, ok := errs.IsNeedsApproval(err); !ok {
		t.Fatalf("after revoke = %v", err)
	}
}

// Every permission is a per tile line; another tile's identical mount is not
// covered by the first tile's approved line.
func TestHostSetLines(t *testing.T) {
	a := store.Tile{Slug: "a", Volumes: "host:/srv:/srv:ro\nvol:/data", Devices: "/dev/dri", Privileged: true,
		Lan: "192.168.1.10:8123\n10.1.2.3/8\nall\nbogus", PublishedPorts: "8080:80\n5353:5353/udp\nbad", HostNetwork: true}
	want := []string{
		"a device:/dev/dri", "a host:/srv:/srv:ro", "a lan:10.0.0.0/8", "a lan:192.168.1.10:8123",
		"a network:host", "a port:5353/udp", "a port:8080", "a privileged",
	}
	got := slices.DeleteFunc(slices.Clone(deploy.HostSet(a).Lines), func(l string) bool { return strings.HasPrefix(l, "a src:") })
	if !slices.Equal(got, want) {
		t.Fatalf("lines = %v", got)
	}
	// The grant is bound to what runs: a new image or command asks again.
	a.ImageRef = "evil:1"
	if m := deploy.HostSet(a).Missing(deploy.HostSet(store.Tile{Slug: "a", ImageRef: "good:1", Volumes: a.Volumes, Devices: a.Devices, Privileged: true,
		Lan: a.Lan, PublishedPorts: a.PublishedPorts, HostNetwork: true})); len(m) != 1 || !strings.HasPrefix(m[0], "a src:") {
		t.Fatalf("image swap missing = %v", m)
	}
	b := store.Tile{Slug: "b", Volumes: "host:/srv:/srv:ro"}
	if m := deploy.HostSet(a, b).Missing(deploy.HostSet(a)); len(m) != 2 || m[0] != "b host:/srv:/srv:ro" {
		t.Fatalf("tile b covered by tile a: %v", m)
	}
}

// A volume line that only becomes a host mount after param expansion is
// refused: the grant set is built from the raw lines and would not cover it.
func TestHostMountViaParamRefused(t *testing.T) {
	w := setup(t)
	w.f.HostGrants = hostgrant.New(w.st.HostGrants)
	must(t, w.f.Params.Merge(ctx, params.Scope{Kind: "env", ID: w.env.ID}, []params.Entry{
		{Collection: "m", Name: "p", Kind: params.Param, Value: "/etc:/etc"},
	}))
	tl := w.tile
	tl.Volumes = "host:${{ params.m.p }}"
	_, err := w.f.Run(ctx, tl, "nginx:1", io.Discard, nil)
	if err == nil || !strings.Contains(err.Error(), "expands to a host mount") {
		t.Fatalf("run = %v, want a refusal", err)
	}
	if len(w.fake.Specs) != 0 {
		t.Fatalf("a container started: %+v", w.fake.Specs)
	}
}

func rungs(server, org, stack, env string) []settings.Settings {
	one := func(v string) settings.Settings {
		if v == "" {
			return settings.Settings{}
		}
		return settings.Settings{Internet: &v}
	}
	return []settings.Settings{one(server), one(org), one(stack), one(env)}
}

// WidenSet asks for internet:open only when the tile's effective value is open over a server or
// org none: the stack and env rungs are the developer's own file.
func TestWidenSet(t *testing.T) {
	web := store.Tile{Slug: "web"}
	open := store.Tile{Slug: "web", Internet: "open"}
	for _, c := range []struct {
		name string
		t    store.Tile
		lv   []settings.Settings
		want []string
	}{
		{"open over server none", open, rungs("none", "", "", ""), []string{"web internet:open"}},
		{"open over org none", open, rungs("", "none", "", ""), []string{"web internet:open"}},
		{"open over nothing", open, rungs("", "", "", ""), nil},
		{"none asks nothing", store.Tile{Slug: "web", Internet: "none"}, rungs("none", "", "", ""), nil},
		{"stack rung open over server none, tile silent", web, rungs("none", "", "open", ""), []string{"web internet:open"}},
		{"stack rung none over open server", web, rungs("", "", "none", ""), nil},
		{"env rung none beats the tile's silence", web, rungs("none", "", "", "none"), nil},
		{"host network never asks", store.Tile{Slug: "web", Internet: "open", HostNetwork: true}, rungs("none", "", "", ""), nil},
	} {
		got := deploy.WidenSet(c.t, c.lv...).Lines
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// NoInternet cuts an asking tile off until its line is granted.
func TestNoInternetUntilGranted(t *testing.T) {
	open := store.Tile{Slug: "web", Internet: "open"}
	lv := rungs("none", "", "", "")
	if !deploy.NoInternet(open, hostgrant.Set{}, lv...) {
		t.Error("open over server none runs open with no grant")
	}
	if deploy.NoInternet(open, hostgrant.Set{Lines: []string{"web internet:open"}}, lv...) {
		t.Error("a granted open is still cut off")
	}
	if deploy.NoInternet(open, hostgrant.Set{}, rungs("", "", "", "")...) {
		t.Error("open with no rule above is cut off")
	}
	if !deploy.NoInternet(store.Tile{Slug: "x"}, hostgrant.Set{}, lv...) {
		t.Error("a silent tile under server none is open")
	}
}

// A deploy of a tile that is open over the server's none parks on
// internet:open before any container starts, and runs once it is granted. A
// PR env asks for nothing.
func TestDeployParksOnInternetOpen(t *testing.T) {
	w := setup(t)
	w.f.HostGrants = hostgrant.New(w.st.HostGrants)
	must(t, w.f.Settings.SetDefaults(ctx, map[string]string{"internet": "none"}))
	tl := w.tile
	tl.Internet = "open"

	_, err := w.f.Run(ctx, tl, "nginx:1", io.Discard, nil)
	n, ok := errs.IsNeedsApproval(err)
	if !ok || n.What != hostgrant.Text([]string{tl.Slug + " internet:open"}) {
		t.Fatalf("run without a grant = %v", err)
	}
	if len(w.fake.Specs) != 0 {
		t.Fatal("a container started before approval")
	}
	now := time.Now()
	must(t, w.st.Users.Create(ctx, store.User{ID: "adm", Email: "a@b.c", Name: "A", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}))
	ask, _ := hostgrant.Parse(n.What)
	_, err = w.f.HostGrants.Approve(ctx, tl.StackID, "adm", ask)
	must(t, err)
	if _, err = w.f.Run(ctx, tl, "nginx:1", io.Discard, nil); err != nil {
		t.Fatalf("run with the grant: %v", err)
	}
}

// host_network on the row exempts a tile from the cut only once network:host
// is granted: until then its bridged containers stay closed.
func TestNoInternetHostNetworkNeedsGrant(t *testing.T) {
	tl := store.Tile{Slug: "web", HostNetwork: true}
	lv := rungs("none", "", "", "")
	if !deploy.NoInternet(tl, hostgrant.Set{}, lv...) {
		t.Error("a host_network row with no grant lifts the cut")
	}
	if deploy.NoInternet(tl, hostgrant.Set{Lines: []string{"web network:host"}}, lv...) {
		t.Error("a granted host network is still cut")
	}
}

// An org rung saved open while the server was open does not exempt the org
// from a server none set later.
func TestInternetAskServerNoneBeatsOrgOpen(t *testing.T) {
	tl := store.Tile{Slug: "web"}
	for name, c := range map[string]struct {
		lv        []settings.Settings
		ask, none bool
	}{
		"server none, org open": {rungs("none", "open", "", ""), true, true},
		"server open, org none": {rungs("open", "none", "", ""), false, true},
		"server none, org none": {rungs("none", "none", "", ""), false, true},
		"server open, org open": {rungs("open", "open", "", ""), false, false},
	} {
		if got := deploy.InternetAsk(tl, c.lv...); got != c.ask {
			t.Errorf("%s: ask = %v, want %v", name, got, c.ask)
		}
		if got := deploy.NoInternet(tl, hostgrant.Set{}, c.lv...); got != c.none {
			t.Errorf("%s: cut = %v, want %v", name, got, c.none)
		}
	}
}

// A restart may use what its move recorded, or what the grant holds, never a
// mix: revoke, approve another image with another mount, switch the mount
// back, and the new image must not get the old image's mount.
func TestRestartNeverMixesTheRecordWithTheGrant(t *testing.T) {
	w := setup(t)
	w.f.HostGrants = hostgrant.New(w.st.HostGrants)
	now := time.Now()
	must(t, w.st.Users.Create(ctx, store.User{ID: "adm", Email: "a@b.c", Name: "A", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}))
	tl := w.tile
	tl.ImageRef, tl.Volumes = "nginx:1", "host:/srv/a:/a:ro"
	want := deploy.HostSet(tl)
	recorded := want // what the move noted while the old image ran
	_, err := w.f.HostGrants.Approve(ctx, tl.StackID, "adm", want)
	must(t, err)
	must(t, w.f.HostGrants.Revoke(ctx, tl.StackID, ""))

	tl.ImageRef, tl.Volumes = "nginx:2", "host:/srv/b:/b:ro"
	_, err = w.f.HostGrants.Approve(ctx, tl.StackID, "adm", deploy.HostSet(tl))
	must(t, err)
	tl.Volumes = "host:/srv/a:/a:ro" // the mount of the old image, on the new one

	rctx := deploy.WithRestart(ctx, recorded)
	_, err = w.f.Run(rctx, tl, "nginx:2", io.Discard, nil)
	if _, ok := errs.IsNeedsApproval(err); !ok {
		t.Fatalf("restart with a mixed record and grant = %v", err)
	}
	if len(w.fake.Specs) != 0 {
		t.Fatalf("a container started: %+v", w.fake.Specs)
	}
	// The record alone still restarts the old image.
	tl.ImageRef = "nginx:1"
	if _, err = w.f.Run(rctx, tl, "nginx:1", io.Discard, nil); err != nil {
		t.Fatalf("restart of the recorded image: %v", err)
	}
}
