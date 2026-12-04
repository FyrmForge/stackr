package connpanel_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

const proofDNS = "/acme/-/drawer/dns"

// proofSite is a site whose org installed a DNS connector and has a
// connection of its kind; the zone acme.dev is on the account.
func proofSite(t *testing.T) (*webtest.Site, string) {
	t.Helper()
	s := webtest.New(t)
	s.DNS.Zones = []service.DNSZone{{Name: "acme.dev", OurDNS: true}}
	x := s.Connectors(t)
	x.Release("ghcr.io/acme/dns:1", servicetest.Digest("a"), servicetest.Manifest("1.0.0", "addresses.read"))
	rec := s.Do(t, "POST", orgBase+"/install", url.Values{"image": {"ghcr.io/acme/dns:1"}})
	if rec := s.Do(t, "POST", orgBase+"/install/apply", shown(rec.Body.String())); rec.Code != http.StatusOK {
		t.Fatalf("install = %d\n%s", rec.Code, rec.Body)
	}
	rows, _ := s.Store.ConnectorInstalls.ListAll(context.Background())
	got, err := s.Orch.AddConnector(context.Background(), service.ConnectorAdd{OrgID: &s.Org, Kind: "x-" + rows[0].ID, Values: map[string]string{"token": "t"}})
	if err != nil {
		t.Fatal(err)
	}
	return s, got.Connector.ID
}

// The confirm says a check runs, for a connection of an org's own kind only.
func TestManagePlanSaysTheCheckTakesAMinute(t *testing.T) {
	s, id := proofSite(t)
	rec := s.Do(t, "POST", proofDNS+"/"+id+"/preview", url.Values{"domain": {"acme.dev"}, "part": {"all"}})
	need(t, rec.Body.String(), "Checking that acme.dev is yours. This can take a minute.", "group-[.htmx-request]:flex", "group-has-[.htmx-request]/dom:pointer-events-none")
}

// The panel cuts a request at 30 seconds and the client may leave: the check
// goes on, the domain is managed, and the person is told. A failed check
// reaches the same way as a sentence.
func TestManageRunsPastACutRequest(t *testing.T) {
	s, id := proofSite(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cut := cancel
	pass := true
	s.Orch.SetDNSProof(service.DNSProofSeams{
		Lookup: func(_ context.Context, name string) ([]string, error) {
			cut() // the request is cut while the check is waiting
			label, zone, _ := strings.Cut(strings.TrimSuffix(name, "."), ".")
			for _, r := range s.DNS.Zone(zone) {
				if pass && r.Type == "TXT" && r.Name == label {
					return []string{r.Data}, nil
				}
			}
			return nil, nil
		},
		Waits: []time.Duration{time.Millisecond},
		Limit: 5 * time.Second,
	})
	form := url.Values{"domain": {"acme.dev"}, "part": {"all"}}
	rec := s.DoCtx(ctx, t, "POST", proofDNS+"/"+id+"/manage", form)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Saved.") {
		t.Fatalf("manage = %d\n%s", rec.Code, rec.Body)
	}
	if got, _ := s.Orch.UsableDNSDomains(context.Background(), s.Org); len(got) != 1 {
		t.Fatalf("managed = %v", got)
	}
	// unmanaged again, the check finds nothing
	if err := s.Orch.UnmanageDNSDomain(context.Background(), &s.Org, id, "acme.dev"); err != nil {
		t.Fatal(err)
	}
	pass = false
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	cut = cancel2
	rec = s.DoCtx(ctx2, t, "POST", proofDNS+"/"+id+"/manage", form)
	need(t, rec.Body.String(), "stackr could not find its check record for acme.dev in DNS. A domain can only be managed through a connector that really serves it.")
}
