package servicetest

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/adapter"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Tailscale binds a Tailscale install and connection the way an install
// leaves the store, so "tailscale" is a tile ingress the guard knows.
func (e *Env) Tailscale(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	ns, err := e.Store.Nodes.List(ctx)
	if err != nil || len(ns) == 0 {
		t.Fatalf("nodes %v %v", ns, err)
	}
	install, conn, no := uuid.NewString(), uuid.NewString(), false
	if err := e.Store.ConnectorInstalls.Create(ctx, store.ConnectorInstall{
		ID: install, Name: "tailscale", Label: "Tailscale", Image: "localhost:5000/x/tailscale:1", Digest: "sha256:aa",
		Manifest: "{}", NodeID: ns[0].ID, Port: 8080, MemoryMB: 256, CPULimit: 0.25, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	k := adapter.NewKind(install, &extmanifest.Manifest{
		Contract: 1, Name: "tailscale", Label: "Tailscale", Jobs: []string{"tile_ingress"},
		TileIngress: []extmanifest.TileIngress{{Name: "tailscale", Label: "Tailscale", PublicRecords: &no}},
		Network:     []extmanifest.NetworkAsk{{StackrProxy: true, Reason: "Private listener."}},
	}, nil)
	if err := e.Orch.AddConnectorKind(k, connectors.Owner{Scope: connectors.ServerScope}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.Connectors.Create(ctx, store.Connector{
		ID: conn, Kind: k.Name(), Name: "Tailscale", Host: k.Name(), Settings: `{"name":"tailnet","settings":{}}`,
		Capabilities: store.StringList{"tile_ingress"}, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]string{"install_id": install, "connector_id": conn, "state": "active"})
	if err := e.Store.Settings.Set(ctx, "tailscale.binding", string(b)); err != nil {
		t.Fatal(err)
	}
}
