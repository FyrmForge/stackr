package service_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// newAddrRig is a stack shop whose config repo is on git, with its env dev.
// acme.dev is a managed zone whose connection offers an edge ingress that
// needs a public address; zoneDefault ("" or "edge") is the zone's default.
// The controller is public.
type addrRig struct {
	env   *servicetest.Env
	g     *servicetest.Git
	org   string
	conn  string // the git connection
	dns   string // the DNS connection
	stack string
	// releases are the releases the pushes made so far
	releases map[string]bool
}

func newAddrRig(t *testing.T, zoneDefault string) addrRig {
	t.Helper()
	ctx := context.Background()
	g := servicetest.NewGit(t)
	env := servicetest.NewWith(t, []service.Option{g.Option()})
	env.DNS.Zones = []service.DNSZone{{Name: "acme.dev", OurDNS: true}}
	env.DNS.OfferIngress(connectors.Ingress{Name: "edge", Label: "Edge", NeedsPublicIP: true, MaxDepth: 1}, map[string]string{"proxied": "true"})
	setIP(t, env, "198.51.100.1")
	org := env.Org(t, "acme")
	conn := env.Connector(t, org, "whsec")
	srv, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: nil, Kind: "namecheap", Values: account()})
	must(t, err)
	_, err = env.Orch.ManageDNSDomain(ctx, nil, srv.Connector.ID, "acme.dev", nil)
	must(t, err)
	if zoneDefault != "" {
		_, err = env.Orch.SetDNSDomainTileIngress(ctx, nil, srv.Connector.ID, "acme.dev", zoneDefault)
		must(t, err)
	}
	st, err := env.Orch.CreateStack(ctx, org, "shop", "")
	must(t, err)
	_, err = env.Orch.SetConfigRepo(ctx, st.ID, conn, "acme/shop", "", "")
	must(t, err)
	return addrRig{env: env, g: g, org: org, conn: conn, dns: srv.Connector.ID, stack: st.ID, releases: map[string]bool{}}
}

// owner is a principal of the org's owner role: a stack file that names
// exits needs one to promote.
func (r addrRig) owner() *service.Principal {
	return &service.Principal{Access: authz.User{ID: "owner", Active: true, Roles: map[string]string{r.org: "owner"}}}
}

// push commits file to the config repo and returns the release it made.
func (r addrRig) push(t *testing.T, file string) string {
	t.Helper()
	ctx := context.Background()
	sha := r.g.Commit(t, "acme/shop", "main", map[string]string{"stackr-compose.yml": file})
	body := []byte(`{"ref":"refs/heads/main","after":"` + sha + `",` +
		`"repository":{"clone_url":"https://github.com/acme/shop.git","default_branch":"main"},` +
		`"commits":[{"modified":["stackr-compose.yml"]}]}`)
	mac := hmac.New(sha256.New, []byte("whsec"))
	mac.Write(body)
	must(t, r.env.Orch.Webhook(ctx, r.conn, hook("push", "sha256="+hex.EncodeToString(mac.Sum(nil))), body))
	var made string
	eventually(t, "the push's release", func() bool {
		rs, err := r.env.Orch.Releases(ctx, r.stack)
		must(t, err)
		for _, rel := range rs {
			if !r.releases[rel.ID] {
				r.releases[rel.ID] = true
				made = rel.ID
				return true
			}
		}
		return false
	})
	return made
}

// dev is the env dev of the stack, made by the first push.
func (r addrRig) dev(t *testing.T) string {
	t.Helper()
	es, err := r.env.Orch.Ladder(context.Background(), r.stack)
	must(t, err)
	return es[0].ID
}

// promote runs the promote of rel into dev to done.
func (r addrRig) promote(t *testing.T, rel string) {
	t.Helper()
	ctx := context.Background()
	dev := r.dev(t)
	r.env.Healthy(dev)
	j, err := r.env.Orch.Promote(ctx, r.owner(), dev, rel)
	must(t, err)
	var got service.Job
	eventually(t, "promote "+j.ID+" ended", func() bool {
		got, err = r.env.Orch.GetJob(ctx, j.ID)
		must(t, err)
		return got.State == "done" || got.State == "failed"
	})
	if got.State != "done" {
		t.Fatalf("promote %s: %s", got.State, got.Error)
	}
}

// blockers is what the plan of rel says blocks it.
func (r addrRig) blockers(t *testing.T, rel string) []string {
	t.Helper()
	pp, err := r.env.Orch.PlanPromote(context.Background(), r.owner(), r.dev(t), rel)
	must(t, err)
	return pp.Plan.Blockers
}

// row is the stored row of host on tile mon, if there is one.
func (r addrRig) row(t *testing.T, host string) (store.Domain, bool) {
	t.Helper()
	ctx := context.Background()
	tl, err := r.env.Store.Tiles.GetBySlug(ctx, r.dev(t), "mon")
	must(t, err)
	ds, err := r.env.Store.Domains.ListByTile(ctx, tl.ID)
	must(t, err)
	for _, d := range ds {
		if d.Host == host {
			return d, true
		}
	}
	return store.Domain{}, false
}

// picked is the ingress view of host's row on tile mon.
func (r addrRig) picked(t *testing.T, host string) service.TileIngressView {
	t.Helper()
	ctx := context.Background()
	dev := r.dev(t)
	tl, err := r.env.Store.Tiles.GetBySlug(ctx, dev, "mon")
	must(t, err)
	ds, err := r.env.Orch.Domains(ctx, tl.ID)
	must(t, err)
	for _, d := range ds {
		if d.Host == host {
			vs, err := r.env.Orch.TileIngressOf(ctx, dev, []service.Domain{d})
			must(t, err)
			return vs[d.ID]
		}
	}
	t.Fatalf("no row for %s", host)
	return service.TileIngressView{}
}

// stackFile is a stack file with tile mon in dev and the given domain rows,
// each "host ingress" ("-" = the row names none, "" = no row at all).
func stackFile(rows ...string) string {
	y := "version: 1\nstack: shop\nladder:\n  - dev\nhead: main\nexits: [own]\nbase:\n  tiles:\n    mon:\n      image: nginx:1\n      port: 80\n"
	var doms []string
	for _, r := range rows {
		if r != "" {
			doms = append(doms, r)
		}
	}
	if len(doms) > 0 {
		y += "      domains:\n"
	}
	for _, r := range doms {
		host, ing, _ := strings.Cut(r, " ")
		y += "        - host: " + host + "\n          path: /" + strings.SplitN(host, ".", 2)[0] + "\n"
		if ing != "" && ing != "-" {
			y += "          tile_ingress: " + ing + "\n"
		}
	}
	return y
}

func noCheck(bs []string) bool {
	for _, b := range bs {
		if strings.Contains(b, "could not be checked") {
			return true
		}
	}
	return false
}

// A new proxied address on a new tile is judged on its own: the plan has no
// blockers at all, the promote applies it, and the same file plans and
// promotes again. Then the row is edited, removed and added again, each
// step a push, a clean plan and a promote to done.
func TestPromoteNewProxiedAddressNotBlocked(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, zone, row string
	}{
		{"file names the ingress", "", "shop.acme.dev edge"},
		{"zone default", "edge", "shop.acme.dev -"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newAddrRig(t, c.zone)
			// step pushes the rows, plans them clean and promotes them to done
			step := func(want string, rows ...string) string {
				t.Helper()
				rel := r.push(t, stackFile(rows...))
				if bs := r.blockers(t, rel); len(bs) != 0 {
					t.Fatalf("blockers: %v", bs)
				}
				r.promote(t, rel)
				if want == "" {
					if _, ok := r.row(t, "shop.acme.dev"); ok {
						t.Fatal("the row is still there")
					}
				} else if v := r.picked(t, "shop.acme.dev"); v.Picked != want {
					t.Fatalf("picked = %+v, want %s", v, want)
				}
				return rel
			}
			rel := step("edge", c.row)
			// the same release again: clean plan, promote to done
			if bs := r.blockers(t, rel); len(bs) != 0 {
				t.Fatalf("second plan blockers: %v", bs)
			}
			r.promote(t, rel)
			step("direct", "shop.acme.dev direct")
			step("edge", c.row)
			step("", "")
			step("edge", c.row)
		})
	}
}

// A new domain row on a tile that already exists is not blocked either. Once
// stored it is judged on the tile's own ingress pick, here a private node, so
// it goes direct.
func TestPromoteNewDomainOnExistingTileNotBlocked(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t, "")
	ctx := context.Background()
	first := r.push(t, stackFile("shop.acme.dev direct"))
	if bs := r.blockers(t, first); len(bs) != 0 {
		t.Fatalf("first blockers: %v", bs)
	}
	r.promote(t, first)
	tl, err := r.env.Store.Tiles.GetBySlug(ctx, r.dev(t), "mon")
	must(t, err)
	must(t, r.env.Store.IngressPicks.Set(ctx, service.ScopeTile, tl.ID, pinNode(t, r.env, "10.0.0.5")))

	second := r.push(t, stackFile("shop.acme.dev direct", "api.acme.dev edge"))
	if bs := r.blockers(t, second); len(bs) != 0 {
		t.Fatalf("blockers: %v", bs)
	}
	r.promote(t, second)
	if v := r.picked(t, "api.acme.dev"); v.Picked != "direct" || v.Why != "Needs a public address." {
		t.Errorf("view = %+v", v)
	}
}

// A connection that cannot be opened still blocks a new proxied address: its
// state is unknown, so the plan refuses to say it is fine.
func TestPromoteNewProxiedAddressBrokenConnectionBlocked(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t, "edge")
	ctx := context.Background()
	c, err := r.env.Store.Connectors.Get(ctx, r.dns)
	must(t, err)
	c.Kind = "gone"
	must(t, r.env.Store.Connectors.Update(ctx, c))
	rel := r.push(t, stackFile("shop.acme.dev -"))
	if bs := r.blockers(t, rel); !noCheck(bs) {
		t.Fatalf("blockers = %v, want the could not be checked refusal", bs)
	}
}

// pinNode is a worker node with the address ip and a placement on it, whose
// id is what an ingress pick stores.
func pinNode(t *testing.T, env *servicetest.Env, ip string) string {
	t.Helper()
	ctx := context.Background()
	must(t, env.Store.Nodes.Create(ctx, store.Node{ID: "pin", Name: "pin", Slug: "pin", Role: "worker", Tags: "[]", RangeCIDR: "10.214.0.0/16", Status: "online", PublicIP: ip, CreatedAt: time.Now()}))
	must(t, env.Store.Placements.Create(ctx, store.Placement{ID: "pin-p", Name: "pin", NodeID: "pin", OpenToAll: true, CreatedAt: time.Now()}))
	return "pin-p"
}
