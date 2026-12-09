package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
)

// A container with no owner label is refused, by name.
func TestGateRefusesAnOwnerlessContainer(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := WithNode(context.Background(), ctlNode(t, w.orch).ID)
	for _, run := range []func(context.Context, docker.ContainerSpec) (string, error){w.orch.docker.Create, w.orch.docker.Run} {
		_, err := run(ctx, docker.ContainerSpec{Name: "stray", Image: "nginx:1", Labels: map[string]string{tile.LabelTile: ""}})
		if err == nil || !strings.Contains(err.Error(), `"stray"`) {
			t.Fatalf("ownerless create = %v, want a refusal naming it", err)
		}
	}
}

// A closed tile on a network of the first layout gets ErrNetworkUpgrade and
// no container.
func TestGateClosedTileOnLayout1Network(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	tl := w.tile(t, "web", false)
	tl.Internet = "none"
	must(t, w.st.Tiles.Update(ctx, tl))
	w.fake.Addrs = map[string][2]string{"n": {"", "10.208.3.0/24"}} // a pool network; no layout label listed
	before := len(w.fake.Specs)
	_, err := w.orch.docker.Create(WithNode(ctx, ctlNode(t, w.orch).ID), docker.ContainerSpec{
		Name: "web-1", Image: "nginx:1", Labels: map[string]string{tile.LabelTile: tl.ID, tile.LabelRole: "replica"},
		Networks: []docker.NetAttach{{Name: "n"}},
	})
	if !errors.Is(err, ErrNetworkUpgrade) || !strings.Contains(err.Error(), "n") || len(w.fake.Specs) != before {
		t.Fatalf("create = %v with %d specs made, want ErrNetworkUpgrade and none", err, len(w.fake.Specs)-before)
	}
}

// A standby of a closed Postgres tile is made inside the closed range.
func TestGateStandbyOfClosedTile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	m := pgOn(t, n)
	m, err := n.orch.operated.SetMajor(ctx, m, 17)
	must(t, err)
	dt, err := n.st.Tiles.Get(ctx, n.devT.ID)
	must(t, err)
	dt.ImageRef, dt.Internet = "postgres:17", "none"
	must(t, n.st.Tiles.Update(ctx, dt))
	net := operated.Network(m.ID)
	n.wFake.Addrs = map[string][2]string{net: {"", "10.209.4.0/24"}}
	n.wFake.Networks = []string{net} // listed with the layout label
	if _, err := n.orch.AddStandby(ctx, adminP(), n.devT.ID, "w1"); err != nil {
		t.Fatal(err)
	}
	for _, s := range n.wFake.Specs {
		if s.Labels[LabelMember] != "" && !slices.Equal(s.DNS, []string{"192.0.2.53"}) {
			t.Errorf("standby DNS = %v, want only 192.0.2.53", s.DNS)
		}
		for _, a := range s.Networks {
			if s.Labels[LabelMember] != "" && !inClosed(t, a.IPv4, "10.209.4.0/24") {
				t.Errorf("standby on %s at %q (%s), want the closed range", a.Name, a.IPv4, net)
			}
		}
	}
}

func inClosed(t *testing.T, ip, subnet string) bool {
	t.Helper()
	a, err := netip.ParseAddr(ip)
	return err == nil && docker.ClosedRange(netip.MustParsePrefix(subnet)).Contains(a)
}

// fhRig is a panel on the fake host with a stack and one tile per call.
type fhRig struct {
	t     *testing.T
	orch  *Orchestrator
	st    *store.Store
	ctx   context.Context
	stack string
	env   store.Environment
	node  string
}

func newFHRig(t *testing.T, opts ...Option) *fhRig {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	orch, err := New(
		Config{DataDir: dir, SecretsKey: testKey, FakeHost: filepath.Join(dir, "fake")},
		append([]Option{
			WithProxy(func(context.Context, json.RawMessage) error { return nil }),
			withSetup(func(o *Orchestrator) {
				o.tiles.Gate = tile.Gate{Poll: 5 * time.Millisecond, Grace: 10 * time.Millisecond, Deadline: time.Second}
			}),
		}, opts...)...,
	)
	must(t, err)
	t.Cleanup(func() { _ = orch.Close() })
	st := storetest.Open(t, dbAt(dir))
	org, stack := uuid.NewString(), uuid.NewString()
	now := time.Now()
	must(t, st.Orgs.Create(ctx, store.Org{ID: org, Name: "acme", Slug: "acme", EnvColors: "{}", Settings: "{}", CreatedAt: now}))
	must(t, st.Stacks.Create(ctx, store.Stack{ID: stack, OrgID: org, Name: "shop", Slug: "shop", Settings: "{}", CreatedAt: now}))
	e, err := orch.CreateEnv(ctx, stack, "dev", EnvSpec{Type: environment.Static, FromKind: environment.FromBranch, FromBranch: "main"})
	must(t, err)
	return &fhRig{t: t, orch: orch, st: st, ctx: ctx, stack: stack, env: e, node: ctlNode(t, orch).ID}
}

// deploy makes a tile with internet and replicas and deploys it.
func (r *fhRig) deploy(name, internet string, replicas int) store.Tile {
	r.t.Helper()
	tl, err := r.orch.CreateTile(r.ctx, Tile{
		StackID: r.stack, EnvironmentID: r.env.ID, Name: name, Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80,
	})
	must(r.t, err)
	tl.Internet, tl.Replicas = internet, replicas // the stored value, as the input refusal keeps none off
	must(r.t, r.st.Tiles.Update(r.ctx, tl))
	j, err := r.orch.Deploy(r.ctx, tl.ID)
	must(r.t, err)
	for range 1000 {
		if j, err = r.orch.GetJob(r.ctx, j.ID); err != nil {
			r.t.Fatal(err)
		}
		if j.State == job.Done || j.State == job.Failed || j.State == job.Cancelled {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if j.State != job.Done {
		r.t.Fatalf("deploy %s = %s %q", name, j.State, j.Error)
	}
	return tl
}

// addrs are the addresses the tile's replicas hold, by network.
func (r *fhRig) addrs(tl store.Tile) []map[string]string {
	r.t.Helper()
	cs, err := r.orch.docker.List(WithNode(r.ctx, r.node), map[string]string{tile.LabelTile: tl.ID, tile.LabelRole: "replica"})
	must(r.t, err)
	var out []map[string]string
	for _, c := range cs {
		out = append(out, c.Nets)
	}
	return out
}

func TestGateClosedTileLandsInTheClosedRange(t *testing.T) {
	t.Parallel()
	r := newFHRig(t)
	tl := r.deploy("web", "none", 2)
	r.env, _ = r.st.Environments.Get(r.ctx, r.env.ID)
	rows := r.addrs(tl)
	if len(rows) != 2 {
		t.Fatalf("replicas = %d, want 2", len(rows))
	}
	seen := map[string]bool{}
	for _, nets := range rows {
		if len(nets) == 0 {
			t.Fatal("a replica on no network")
		}
		for net, ip := range nets {
			if !inClosed(t, ip, r.env.Subnet) || seen[ip] {
				t.Errorf("replica on %s at %s, want a distinct address in the closed range", net, ip)
			}
			seen[ip] = true
		}
	}

	// ingress: the domain connects the replicas to the ingress network
	_, err := r.orch.AttachDomain(r.ctx, tl.ID, DomainSpec{Host: "web.example.com"})
	must(t, err)
	var onIngress bool
	for _, nets := range r.addrs(tl) {
		for net, ip := range nets {
			if net != "" && !strings.Contains(r.env.Network, net) {
				onIngress = true
				_, cidr, err := r.orch.docker.MemberAddr(WithNode(r.ctx, r.node), net, "-")
				must(t, err)
				if !inClosed(t, ip, cidr) {
					t.Errorf("replica on ingress network %s at %s, want the closed range of %s", net, ip, cidr)
				}
			}
		}
	}
	if !onIngress {
		t.Error("no replica joined an ingress network")
	}
}

func TestGateOpenTileNeverLandsInTheClosedRange(t *testing.T) {
	t.Parallel()
	r := newFHRig(t)
	tl := r.deploy("web", "open", 2)
	r.env, _ = r.st.Environments.Get(r.ctx, r.env.ID)
	for _, nets := range r.addrs(tl) {
		for net, ip := range nets {
			_, cidr, err := r.orch.docker.MemberAddr(WithNode(r.ctx, r.node), net, "-")
			must(t, err)
			if inClosed(t, ip, cidr) {
				t.Errorf("open replica on %s at %s, inside the closed range", net, ip)
			}
		}
	}
}

// The promoted primary of a closed tile is pinned at the stable closed address
// the caller asked for; an open tile's stays in the lower half.
func TestGatePromotedPrimaryPin(t *testing.T) {
	t.Parallel()
	for _, internet := range []string{"none", ""} {
		t.Run("internet="+internet, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			r := newFailRig(t, false)
			o := r.n.orch
			tl := r.tile()
			tl.Internet = internet
			must(t, r.n.st.Tiles.Update(ctx, tl))
			_, standby := r.members()
			r.cidr = standby.Subnet
			for _, f := range []*dockerfake.Fake{r.n.ctlFake, r.n.wFake} {
				f.Networks = []string{operated.Network(r.inst.ID)} // listed with the layout label
			}
			_, err := doSwitchover(o, ctx, adminP(), r.inst.TileID, "w1")
			must(t, err)
			p, _ := r.members()
			var promoted docker.ContainerSpec
			for _, s := range r.specs {
				if s.Labels[tile.LabelTile] != "" && s.Labels[LabelMember] == p.ID && s.Labels[tile.LabelRole] == "replica" {
					promoted = s
				}
			}
			ip := promoted.Networks[0].IPv4
			sub := netip.MustParsePrefix(p.Subnet)
			switch {
			case internet == "none" && (ip == "" || !docker.ClosedRange(sub).Contains(netip.MustParseAddr(ip))):
				t.Errorf("closed primary pinned at %q, want an address in %s", ip, docker.ClosedRange(sub))
			case internet == "" && (ip == "" || docker.ClosedRange(sub).Contains(netip.MustParseAddr(ip))):
				t.Errorf("open primary pinned at %q, want the lower half", ip)
			}
		})
	}
}
