package web_test

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// Every form that can answer with an ask: the yes posts exactly what was
// typed plus the code, and what stays on screen behind the dialog (Cancel)
// is what was typed too, open and marked still to save. One table, the
// answer read as the browser reads it.
func TestAskedFormsKeepWhatWasTyped(t *testing.T) {
	type form struct {
		name   string
		setup  func(t *testing.T, s *webtest.Site)
		page   string // where the form is drawn
		action string // the form's hx-post, query left off
		typed  func(v url.Values)
	}
	forms := []form{
		{
			name:   "tile ingress of a domain row",
			setup:  func(t *testing.T, s *webtest.Site) { openRow(t, s, "tailscale") },
			page:   "/acme/shop/dev/-/tiles/api?tab=settings",
			action: "/acme/shop/dev/-/tiles/api/domains/{row}/tile-ingress",
			typed:  func(v url.Values) { v.Set("ingress", "direct") },
		},
		{
			name:   "tier defaults",
			setup:  privateTier,
			page:   "/acme/-/drawer?tab=general&open=tiers",
			action: "/acme/-/drawer/tiers/dev/defaults",
			typed:  func(v url.Values) { v.Set("ingress", "direct"); v.Set("locked", "1") },
		},
	}
	for _, f := range forms {
		t.Run(f.name, func(t *testing.T) {
			s := webtest.New(t)
			f.setup(t, s)
			if strings.Contains(f.action, "{row}") {
				ds, err := s.Orch.Domains(context.Background(), s.Tile.ID)
				if err != nil || len(ds) == 0 {
					t.Fatalf("domains %v %v", ds, err)
				}
				f.action = strings.ReplaceAll(f.action, "{row}", ds[0].ID)
			}
			drawn := s.Do(t, "GET", f.page, nil).Body.String()
			first := webtest.FormAt(t, drawn, f.action)
			f.typed(first.Form)
			rec := s.Do(t, "POST", first.Path, first.Form)
			if rec.Code != http.StatusUnprocessableEntity && rec.Code != http.StatusOK {
				t.Fatalf("first post = %d\n%s", rec.Code, rec.Body)
			}
			body := rec.Body.String()
			yes := webtest.YesOf(t, body)
			code := yes.Form.Get("confirm")
			if code == "" {
				t.Fatalf("the yes carries no code: %v", yes.Form)
			}
			want := maps.Clone(first.Form)
			want.Set("confirm", code)
			if yes.Path != first.Path || !sameForm(yes.Form, want) {
				t.Errorf("the yes posts %s %v\nwant %s %v", yes.Path, yes.Form, first.Path, want)
			}
			kept := webtest.FormAt(t, body, f.action)
			if !sameForm(kept.Form, first.Form) {
				t.Errorf("behind the dialog the form holds %v, was typed %v", kept.Form, first.Form)
			}
			if !kept.Refused {
				t.Errorf("behind the dialog the form is not marked still to save")
			}
		})
	}
}

func sameForm(a, b url.Values) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv := b[k]
		if len(av) != len(bv) {
			return false
		}
		for i := range av {
			if av[i] != bv[i] {
				return false
			}
		}
	}
	return true
}

// openRow is a row on a managed domain with its own tile ingress (Tailscale
// opens nothing, "Direct" opens it); "" = the row takes its tier's.
func openRow(t *testing.T, s *webtest.Site, ingress string) {
	t.Helper()
	ctx := context.Background()
	s.Tailscale(t)
	s.DNS.Zones = []service.DNSZone{{Name: "acme.dev", OurDNS: true}}
	s.DNS.OfferProxy()
	ns, _ := s.Store.Nodes.List(ctx)
	ns[0].PublicIP = "198.51.100.1"
	if err := s.Store.Nodes.Update(ctx, ns[0]); err != nil {
		t.Fatal(err)
	}
	c, err := s.Orch.AddConnector(ctx, service.ConnectorAdd{Kind: "namecheap", Values: map[string]string{"user": "jo", "key": "k", "client_ip": "203.0.113.7"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Orch.ManageDNSDomain(ctx, nil, c.Connector.ID, "acme.dev", nil); err != nil {
		t.Fatal(err)
	}
	_, _, err = s.Orch.UpdateTile(ctx, s.Tile.ID, func(tl *service.Tile) error { tl.ContainerPort = 80; return nil })
	if err != nil {
		t.Fatal(err)
	}
	d, err := s.Orch.AttachDomain(ctx, s.Tile.ID, service.DomainSpec{Host: "shop.acme.dev"})
	if err != nil {
		t.Fatal(err)
	}
	row, err := s.Store.Domains.Get(ctx, d.ID)
	if err == nil {
		row.TileIngress = ingress
		err = s.Store.Domains.Update(ctx, row)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// privateTier is the tier dev holding the env shop/dev, with a row on a
// managed domain, set to Tailscale: "Direct" opens the row.
func privateTier(t *testing.T, s *webtest.Site) {
	t.Helper()
	ctx := context.Background()
	openRow(t, s, "")
	if _, err := s.Orch.CreateTier(ctx, s.Org, "dev"); err != nil {
		t.Fatal(err)
	}
	var cn *service.ConfirmNeeded
	_, err := s.Orch.SetTierIngress(ctx, s.Org, "dev", "tailscale", "")
	if !errors.As(err, &cn) {
		t.Fatalf("closing the row asks: %v", err)
	}
	if _, err := s.Orch.SetTierIngress(ctx, s.Org, "dev", "tailscale", cn.Code); err != nil {
		t.Fatal(err)
	}
}
