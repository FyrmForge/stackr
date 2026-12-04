package service_test

import (
	"context"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
)

// An env whose address comes in through an ingress gets one entry card,
// a plain line to the proxy and the chip on the tile; a direct one gets none.
func TestCanvasEntryCard(t *testing.T) {
	t.Parallel()
	env, tl, conn, _ := ingressRig(t)
	ctx := context.Background()
	scope := service.CanvasScope{Kind: service.CanvasEnv, ID: tl.Env}
	if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev"}); err != nil {
		t.Fatal(err)
	}
	v, err := env.Orch.Canvas(ctx, scope, service.ShowAll)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range v.Nodes {
		if n.Kind == "entry" || n.Via != "" {
			t.Fatalf("direct address drew %+v", n)
		}
	}
	if _, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "proxy"); err != nil {
		t.Fatal(err)
	}
	if v, err = env.Orch.Canvas(ctx, scope, service.ShowAll); err != nil {
		t.Fatal(err)
	}
	var entry, via string
	for _, n := range v.Nodes {
		switch {
		case n.Kind == "entry":
			entry = n.ID
			if n.Detail != "proxy" || n.Name == "" || !n.System {
				t.Errorf("entry card %+v", n)
			}
		case n.ID == tl.ID:
			via = n.Via
		}
	}
	if entry != "entry:"+conn || via == "" {
		t.Fatalf("entry %q via %q", entry, via)
	}
	found := false
	for _, e := range v.Edges {
		found = found || e.Kind == "entry" && e.From == entry && e.To == "proxy"
	}
	if !found {
		t.Error("no line from the entry card to the proxy")
	}
}
