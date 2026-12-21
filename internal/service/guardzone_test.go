package service_test

import (
	"context"
	"errors"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// A managed domain whose default is private holds its addresses closed. Every
// road that takes that default away from them, or the addresses from the
// domain, names them first and opens nothing without the code of exactly that
// list; a list that grew since the code was handed out is asked again.
func TestGuardZoneRoads(t *testing.T) {
	t.Parallel()
	const host = "shop.acme.dev"
	ctx := context.Background()
	type road struct {
		name string
		do   func(env zoneRig, confirm string) error
	}
	roads := []road{
		{"zone default", func(z zoneRig, c string) error {
			_, err := z.env.Orch.SetDNSDomainTileIngress(ctx, nil, z.conn, "acme.dev", "", c)
			return err
		}},
		{"rescope", func(z zoneRig, c string) error {
			from := ""
			_, err := z.env.Orch.RescopeDNSDomain(ctx, nil, z.conn, "acme.dev", service.DNSScope("acme.dev", "stackr"), &from, nil, c)
			return err
		}},
		{"manage for fewer orgs", func(z zoneRig, c string) error {
			_, err := z.env.Orch.ManageDNSDomainAdopting(ctx, nil, z.conn, "acme.dev", "", []string{z.other}, nil, c)
			return err
		}},
	}
	for _, rd := range roads {
		t.Run(rd.name, func(t *testing.T) {
			t.Parallel()
			z := newZoneRig(t)
			asked := func(c string) *service.ConfirmNeeded {
				t.Helper()
				err := rd.do(z, c)
				var cn *service.ConfirmNeeded
				if !errors.As(err, &cn) {
					t.Fatalf("confirm %q: err = %v, want the list", c, err)
				}
				if !z.private(t, host) {
					t.Fatalf("confirm %q: a refused change opened %s", c, host)
				}
				return cn
			}
			cn := asked("")
			if len(cn.Flips) != 1 || cn.Flips[0].Host != host || cn.Flips[0].ToPrivate {
				t.Fatalf("flips = %+v, want %s named", cn.Flips, host)
			}
			_ = asked("00000000")
			_, err := z.env.Orch.AttachDomain(ctx, z.tile.ID, service.DomainSpec{Host: "api.acme.dev"})
			must(t, err)
			again := asked(cn.Code)
			if again.Code == cn.Code || len(again.Flips) != 2 {
				t.Fatalf("grown set: %d flips, code %s then %s", len(again.Flips), cn.Code, again.Code)
			}
			must(t, rd.do(z, again.Code))
			if z.private(t, host) {
				t.Errorf("after the right code %s is still private", host)
			}
		})
	}
}

// Unmanaging a domain stays refused while an address sits in it: nothing can
// fall out of a private default that way.
func TestUnmanageKeepsPrivateAddressesClosed(t *testing.T) {
	t.Parallel()
	z := newZoneRig(t)
	err := z.env.Orch.UnmanageDNSDomain(context.Background(), nil, z.conn, "acme.dev")
	if err == nil {
		t.Fatal("unmanaged a domain with an address in it")
	}
	if !z.private(t, "shop.acme.dev") {
		t.Error("the address opened")
	}
}

type zoneRig struct {
	env         *servicetest.Env
	tile        servicetest.Tile
	conn, other string
}

// newZoneRig is acme.dev managed with a private default and one address in
// it, shop.acme.dev. (The panel refuses a private default for a managed
// domain; a connector that offers a private ingress, or old data, has one.)
func newZoneRig(t *testing.T) zoneRig {
	t.Helper()
	env, _, other, tl := recordsRig(t)
	ctx := context.Background()
	cs, err := env.Orch.DNSConnectors(ctx, nil)
	if err != nil || len(cs) != 1 {
		t.Fatalf("connectors %v %v", cs, err)
	}
	_, err = env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev"})
	must(t, err)
	zone, err := env.Store.DNSDomains.GetByName(ctx, "acme.dev")
	must(t, err)
	must(t, env.Store.DNSDomains.SetTileIngress(ctx, zone.ID, "tailscale"))
	z := zoneRig{env: env, tile: tl, conn: cs[0].ID, other: other}
	if !z.private(t, "shop.acme.dev") {
		t.Fatal("setup: the address is not private")
	}
	return z
}

func (z zoneRig) private(t *testing.T, host string) bool {
	t.Helper()
	p, err := z.env.Orch.IngressPlanForTest(context.Background())
	must(t, err)
	h, ok := p.Hosts[host]
	if !ok {
		t.Fatalf("host %s not in the plan", host)
	}
	return h.Private
}

// A row that moves to another name takes its site along: a private address
// that leaves for a name in no private domain opens it, and the row's id is
// what says the old name is gone (a domain resource rename moves rows so).
func TestRenamedRowOpeningItsSiteIsNamed(t *testing.T) {
	t.Parallel()
	z := newZoneRig(t)
	ctx := context.Background()
	ds, err := z.env.Store.Domains.ListByTile(ctx, z.tile.ID)
	must(t, err)
	if len(ds) != 1 {
		t.Fatalf("rows = %d", len(ds))
	}
	flips, err := z.env.Orch.PlanFlipsForTest(ctx, service.HostChange{Rows: []service.HostRow{{ID: ds[0].ID, Host: "shop.elsewhere.org"}}})
	must(t, err)
	if len(flips) != 1 || flips[0].Host != "shop.elsewhere.org" || flips[0].ToPrivate {
		t.Fatalf("flips = %+v, want the new name opened", flips)
	}
	// a rename inside the private domain opens nothing
	flips, err = z.env.Orch.PlanFlipsForTest(ctx, service.HostChange{Rows: []service.HostRow{{ID: ds[0].ID, Host: "www.acme.dev"}}})
	must(t, err)
	if len(flips) != 0 {
		t.Errorf("flips = %+v, want none", flips)
	}
}
