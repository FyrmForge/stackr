package service_test

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/adapter"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/example"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// Developer mode registers the example connector, run as a plain HTTP
// server, as a server level kind: a connection is made with its setup
// fields, its zones list, a record lands in its provider, and its tile
// ingress is offered.
func TestDevConnectorEndToEnd(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	provider := example.New(nil)
	srv := httptest.NewServer(adapter.Serve(provider))
	t.Cleanup(srv.Close)
	file := filepath.Join(t.TempDir(), "manifest.yml")
	if err := os.WriteFile(file, example.Manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	env := servicetest.NewWith(t, []service.Option{service.WithDNS(nil)}, func(c *service.Config) {
		c.DevConnector = service.DevConnector{Manifest: file, URL: srv.URL, Token: "dev-token"}
	})

	var kind service.ConnectorKind
	for _, k := range env.Orch.ConnectorKinds() {
		if k.Label == "Example DNS" {
			kind = k
		}
	}
	if kind.Name == "" || !slices.Contains(kind.Caps, connectors.CapDNS) {
		t.Fatalf("kinds = %+v", env.Orch.ConnectorKinds())
	}
	added, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{Kind: kind.Name, Values: map[string]string{"token": "t0k", "account": "acme"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(added.Domains) != 3 || added.Domains[0].Name != "example.com" {
		t.Fatalf("zones = %+v", added.Domains)
	}
	id := added.Connector.ID
	if _, err := env.Orch.ManageDNSDomain(ctx, nil, id, "example.com", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.AddDNSDomainRecord(ctx, nil, id, "example.com", service.CustomRecordIn{Name: "verify", Type: "TXT", Value: "v=1"}); err != nil {
		t.Fatal(err)
	}
	recs, err := env.Orch.DNSDomainRecords(ctx, nil, id, "example.com")
	if err != nil || len(recs.Records) != 1 || recs.Records[0].Host != "verify.example.com" {
		t.Fatalf("records = %+v %v", recs, err)
	}
	conn := provider.New()
	if err := conn.Setup(map[string]string{"token": "t0k"}); err != nil {
		t.Fatal(err)
	}
	p, _ := connectors.DNSOf(conn)
	if held, err := p.Get(ctx, "example.com"); err != nil || len(held) != 1 || held[0].RR().Data != "v=1" {
		t.Fatalf("provider holds %v %v", held, err)
	}
	d, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, id, "example.com", "proxy")
	if err != nil || d.TileIngress != "proxy" {
		t.Fatalf("tile ingress = %+v %v", d, err)
	}
}
