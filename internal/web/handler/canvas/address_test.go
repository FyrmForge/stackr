package canvas_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// An org sees one line per address change that moved its own records:
// no other org's domains, no addresses, no nodes, no buttons.
func TestOrgConnectorsAddressLine(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	s.DNS.Zones = []service.DNSZone{{Name: "shop.io", OurDNS: true}, {Name: "acme.dev", OurDNS: true}}
	account := map[string]string{"user": "jo", "key": "k", "client_ip": "203.0.113.7"}
	srv, err := s.Orch.AddConnector(ctx, service.ConnectorAdd{Kind: "namecheap", Values: account})
	if err != nil {
		t.Fatal(err)
	}
	beta := s.Env.Org(t, "beta")
	if _, err := s.Orch.ManageDNSDomain(ctx, nil, srv.Connector.ID, "acme.dev", []string{beta}); err != nil {
		t.Fatal(err)
	}
	own, err := s.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: &s.Org, Kind: "namecheap", Values: account})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Orch.ManageDNSDomainAdopting(ctx, &s.Org, own.Connector.ID, "shop.io", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	moved := func(zone string, names ...string) map[string]any {
		var ms []map[string]any
		for _, n := range names {
			ms = append(ms, map[string]any{"Name": n, "Type": "A"})
		}
		return map[string]any{"Zone": zone, "Old": "198.51.100.7", "New": "203.0.113.9", "Moved": ms}
	}
	b, _ := json.Marshal(map[string]any{"changes": []map[string]any{{
		"ID": "c1", "Old": "198.51.100.7", "New": "203.0.113.9", "At": now, "DoneAt": now, "Nodes": []string{"secretnode"},
		"Done": []map[string]any{moved("shop.io", "a", "b"), moved("acme.dev", "x", "y", "z")},
	}}})
	if err := s.Store.Settings.Set(ctx, "address.moves", string(b)); err != nil {
		t.Fatal(err)
	}
	body := s.Do(t, "GET", "/acme/-/drawer?tab=connectors", nil).Body.String()
	if !strings.Contains(body, now.Format("02-01")+": The server&#39;s address changed. 2 records in shop.io moved.") {
		t.Errorf("no line for the org's own domain:\n%s", body)
	}
	for _, leak := range []string{"acme.dev", "198.51.100.7", "203.0.113.9", "secretnode", "Move now", "Dismiss"} {
		if strings.Contains(body, leak) {
			t.Errorf("the org sees %q", leak)
		}
	}
}
