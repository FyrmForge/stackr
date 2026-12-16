package tile_test

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// "Tile ingress": the row reads as text with a pencil, a save lands and the
// read row follows, a refusal redraws the editor open with 422, and a
// viewer is refused.
func TestDomainTileIngress(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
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
	setPort(t, s, 80)
	d, err := s.Orch.AttachDomain(ctx, s.Tile.ID, service.DomainSpec{Host: "shop.acme.dev"})
	if err != nil {
		t.Fatal(err)
	}
	deep, err := s.Orch.AttachDomain(ctx, s.Tile.ID, service.DomainSpec{Host: "app.example.org"})
	if err != nil {
		t.Fatal(err)
	}
	at := drawer + "/domains/" + d.ID + "/tile-ingress?open=network"
	body := s.Do(t, "GET", drawer+"?tab=settings", nil).Body.String()
	if !strings.Contains(body, `id="tile-ingress-`+d.ID+`"`) || !strings.Contains(body, `hx-post="`+at+`"`) || !strings.Contains(body, `value="proxy"`) {
		t.Fatalf("read state\n%s", body)
	}
	if strings.Contains(body, "tile-ingress-"+deep.ID) {
		t.Errorf("an address outside every managed domain has no row")
	}
	rec := s.Do(t, "POST", at, url.Values{"ingress": {"proxy"}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Fake proxy") {
		t.Fatalf("save = %d\n%s", rec.Code, rec.Body)
	}
	if ds, _ := s.Orch.Domains(ctx, s.Tile.ID); ds[0].TileIngress != "proxy" && ds[1].TileIngress != "proxy" {
		t.Errorf("not stored: %+v", ds)
	}
	rec = s.Do(t, "POST", at, url.Values{"ingress": {"nope"}})
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), "<details class=\"group/acc\" open") {
		t.Fatalf("refusal = %d\n%s", rec.Code, rec.Body)
	}
	viewer := s.User(t, "viewer@acme.test", false)
	s.Member(t, s.Org, viewer, "viewer")
	if rec = s.As(t, s.Session(t, viewer), "POST", at, url.Values{"ingress": {"direct"}}); rec.Code != 403 {
		t.Errorf("viewer save = %d, want 403", rec.Code)
	}
}

// An address whose tile ingress is Tailscale reads "Tailnet only" on the tile's page.
func TestDomainAccessSaysTailnetOnly(t *testing.T) {
	s := webtest.New(t)
	setPort(t, s, 80)
	ctx := context.Background()
	d, err := s.Orch.AttachDomain(ctx, s.Tile.ID, service.DomainSpec{Host: "app.example.org"})
	if err != nil {
		t.Fatal(err)
	}
	row, err := s.Store.Domains.Get(ctx, d.ID) // no tailnet is connected here, the check is the service's
	if err == nil {
		row.TileIngress = "tailscale"
		err = s.Store.Domains.Update(ctx, row)
	}
	if err != nil {
		t.Fatal(err)
	}
	if body := s.Do(t, "GET", drawer+"?tab=settings", nil).Body.String(); !strings.Contains(body, "Tailnet only") {
		t.Fatalf("no tailnet line\n%s", body)
	}
}
