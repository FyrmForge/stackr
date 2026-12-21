package service_test

import (
	"context"
	"errors"
	"testing"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service"
)

func TestParkingAttach(t *testing.T) {
	for _, typ := range []string{"URL", "URL301", "FRAME", "url"} {
		t.Run(typ, func(t *testing.T) {
			ctx := context.Background()
			env, _, _, tl := recordsRig(t)
			const zone = "acme.dev"
			const target = "http://www.acme.dev/Path?x=1"
			env.DNS.Put(zone, libdns.RR{Name: "@", Type: typ, Data: target}, libdns.RR{Name: "www", Type: "CNAME", Data: "parkingpage.namecheap.com."}, libdns.RR{Name: "@", Type: "TXT", Data: "keep"})
			spec := service.DomainSpec{Host: zone}
			_, err := env.Orch.AttachDomain(ctx, tl.ID, spec)
			var taken *service.RecordTaken
			if !errors.As(err, &taken) || len(env.DNS.Zone(zone)) != 3 {
				t.Fatalf("attach: %v, zone: %v", err, env.DNS.Zone(zone))
			}
			if _, err := env.Orch.AttachDomainReplace(ctx, tl.ID, spec, true); err != nil {
				t.Fatal(err)
			}
			z := env.DNS.Zone(zone)
			if len(z) != 3 || !has(z, "@", "A", "198.51.100.1") || !has(z, "www", "CNAME", "parkingpage.namecheap.com.") || !has(z, "@", "TXT", "keep") {
				t.Fatalf("replace: %v", z)
			}
		})
	}
}

func TestParkingMixedAdoption(t *testing.T) {
	env, id := adoptRig(t)
	env.DNS.Put("acme.dev", libdns.RR{Name: "SHOP", Type: "URL301", Data: "https://other.example/"})
	plan, err := env.Orch.PlanManageDNSDomain(context.Background(), nil, id, "acme.dev", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range plan.Adopt {
		if a.Name == "shop" {
			t.Fatalf("adoption offered: %+v", plan)
		}
	}
}

func TestParkingPlan(t *testing.T) {
	ctx := context.Background()
	env, _, _ := dnsRig(t)
	srv, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{Kind: "namecheap", Values: account()})
	if err != nil {
		t.Fatal(err)
	}
	id := srv.Connector.ID
	const zone = "acme.dev"
	env.DNS.Put(zone, libdns.RR{Name: "@", Type: "URL", Data: "http://user:secret@www.acme.dev/private?k=secret#x"}, libdns.RR{Name: "www", Type: "CNAME", Data: "parkingpage.namecheap.com."}, libdns.RR{Name: "@", Type: "TXT", Data: "keep"})
	plan, err := env.Orch.PlanManageDNSDomain(ctx, nil, id, zone, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Writes)+len(plan.Adopt) != 0 || len(plan.Conflicts) != 2 || plan.Conflicts[0].Host != zone || plan.Conflicts[0].Value != "http://www.acme.dev/…" || plan.Conflicts[1].Type != "CNAME" {
		t.Fatalf("%+v", plan)
	}
	if _, err := env.Orch.ManageDNSDomainAdopting(ctx, nil, id, zone, "www.acme.dev", nil, nil); err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	change, err := env.Orch.PlanRescopeDNSDomain(ctx, nil, id, zone, "")
	if err != nil || len(change.Conflicts) != 2 || len(env.DNS.Zone(zone)) != 3 {
		t.Fatalf("%+v %v", change, err)
	}
}

func TestParkingConcurrentAddress(t *testing.T) {
	env, _, _, tl := recordsRig(t)
	env.Orch.WaitDNS()
	const zone = "acme.dev"
	env.DNS.Put(zone, libdns.RR{Name: "x", Type: "URL", Data: "https://other.example/"})
	env.DNS.AfterNextGet(func() {
		env.DNS.Put(zone, libdns.RR{Name: "x", Type: "A", Data: "192.0.2.100"})
	})
	if _, err := env.Orch.AttachDomainReplace(service.WithDomainWait(context.Background()), tl.ID, service.DomainSpec{Host: "x.acme.dev"}, true); err == nil {
		t.Fatal("accepted a concurrent address change")
	}
	env.Orch.WaitDNS()
	z := env.DNS.Zone(zone)
	if len(z) != 2 || !has(z, "x", "URL", "https://other.example/") || !has(z, "x", "A", "192.0.2.100") {
		t.Fatal(z)
	}
}
