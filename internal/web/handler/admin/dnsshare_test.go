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

// "Only these orgs" with no org ticked is refused on its field: the service
// reads an empty list as every org, so saving it would open the domain wider
// than the person chose. The form stays on what was picked, the domain stays
// as it was.
func TestShareOnlyWithNoOrgIsRefused(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	s.DNS.Zones = []service.DNSZone{{Name: "acme.dev", OurDNS: true}}
	root := s.Session(t, s.User(t, "root@x.test", true))
	c, err := s.Orch.AddConnector(ctx, service.ConnectorAdd{Kind: "namecheap", Values: map[string]string{"user": "jo", "key": panelKey, "client_ip": "203.0.113.7"}})
	if err != nil {
		t.Fatal(err)
	}
	base := "/-/admin/dns/" + c.Connector.ID
	if rec := s.As(t, root, "POST", base+"/manage", url.Values{"domain": {"acme.dev"}, "scope": {"only"}, "org": {s.Org}}); rec.Code != http.StatusOK {
		t.Fatalf("manage = %d\n%s", rec.Code, rec.Body)
	}
	rec := s.As(t, root, "POST", base+"/manage", url.Values{"domain": {"acme.dev"}, "scope": {"only"}})
	body := rec.Body.String()
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(body, "Tick at least one org.") {
		t.Fatalf("save with none ticked = %d\n%s", rec.Code, body)
	}
	if !strings.Contains(body, `name="scope" value="only" checked`) {
		t.Errorf("the form does not stay on Only these orgs:\n%s", body)
	}
	ds, err := s.Orch.DNSDomains(ctx, nil, c.Connector.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ds[0].ShareAll || len(ds[0].OrgIDs) != 1 {
		t.Errorf("the refused save changed who may use it: all %v, orgs %v", ds[0].ShareAll, ds[0].OrgIDs)
	}
	// Every org still saves
	if rec := s.As(t, root, "POST", base+"/manage", url.Values{"domain": {"acme.dev"}, "scope": {"all"}}); rec.Code != http.StatusOK {
		t.Errorf("every org = %d\n%s", rec.Code, rec.Body)
	}
}
