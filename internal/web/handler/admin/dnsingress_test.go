package admin_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// A managed domain whose connection offers an ingress shows it with a
// pencil, saves the pick and says no to a name it does not offer; an owner
// is refused.
func TestAdminDomainTileIngress(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	s.DNS.Zones = []service.DNSZone{{Name: "acme.dev", OurDNS: true}}
	s.DNS.OfferProxy()
	root := s.Session(t, s.User(t, "root@x.test", true))
	c, err := s.Orch.AddConnector(ctx, service.ConnectorAdd{Kind: "namecheap", Values: map[string]string{"user": "jo", "key": "k", "client_ip": "203.0.113.7"}})
	if err != nil {
		t.Fatal(err)
	}
	base := "/-/admin/dns/" + c.Connector.ID
	if _, err := s.Orch.ManageDNSDomain(ctx, nil, c.Connector.ID, "acme.dev", nil); err != nil {
		t.Fatal(err)
	}

	body := s.As(t, root, "POST", base+"/domains", nil).Body.String()
	for _, want := range []string{"Tile ingress for new addresses", "Fake proxy", "Hidden behind the proxy.", `hx-post="` + base + `/tile-ingress"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("no %q:\n%s", want, body)
		}
	}

	rec := s.As(t, root, "POST", base+"/tile-ingress", url.Values{"domain": {"acme.dev"}, "ingress": {"proxy"}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Saved.") || !strings.Contains(rec.Body.String(), `value="proxy" checked`) {
		t.Fatalf("save = %d\n%s", rec.Code, rec.Body)
	}
	d, err := s.Orch.DNSDomains(ctx, nil, c.Connector.ID)
	if err != nil || len(d) != 1 || d[0].TileIngress != "proxy" {
		t.Fatalf("saved = %+v %v", d, err)
	}

	rec = s.As(t, root, "POST", base+"/tile-ingress", url.Values{"domain": {"acme.dev"}, "ingress": {"nope"}})
	if body := rec.Body.String(); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(body, `<details open class="group/ing`) {
		t.Fatalf("refusal = %d, want the editor open\n%s", rec.Code, body)
	}

	rec = s.As(t, root, "POST", base+"/tile-ingress", url.Values{"domain": {"acme.dev"}, "ingress": {"direct"}})
	if d, _ := s.Orch.DNSDomains(ctx, nil, c.Connector.ID); rec.Code != http.StatusOK || d[0].TileIngress != "" {
		t.Errorf("direct = %d, saved %q", rec.Code, d[0].TileIngress)
	}

	if rec := s.Do(t, "POST", base+"/tile-ingress", url.Values{"domain": {"acme.dev"}, "ingress": {"proxy"}}); rec.Code != http.StatusForbidden {
		t.Errorf("owner = %d, want 403", rec.Code)
	}
}
