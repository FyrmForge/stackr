package service_test

import (
	"context"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
)

// A server file's domains: entry sets the default of the managed domain tied
// to it: an unknown name blocks, a good one applies, and the export writes it
// back and plans clean.
func TestServerFileDomainTileIngress(t *testing.T) {
	ctx := context.Background()
	env, _, conn, _ := ingressRig(t)
	out, err := env.Orch.ExportServerConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "host: acme.dev") || strings.Contains(string(out), "tile_ingress") {
		t.Fatalf("export = \n%s", out)
	}
	with := func(name string) []byte {
		return []byte(strings.Replace(string(out), "- host: acme.dev\n", "- host: acme.dev\n    tile_ingress: "+name+"\n", 1))
	}
	pv, err := env.Orch.PreviewServerConfig(ctx, with("tunnel"))
	if err != nil || len(pv.Blockers) != 1 || !strings.Contains(pv.Blockers[0], "Unknown tile ingress") {
		t.Fatalf("unknown name: %+v %v", pv, err)
	}
	pl, err := env.Orch.PlanServerFile(ctx, with("proxy"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.ApproveServerPlan(ctx, pl.ID, service.ApproveOpts{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "server plan applied", func() bool {
		p, err := env.Orch.ServerPlan(ctx, pl.ID)
		if err != nil {
			t.Fatal(err)
		}
		if p.Status == "error" {
			t.Fatalf("plan error: %s", p.Error)
		}
		return p.Status == "applied"
	})
	ds, err := env.Orch.DNSDomains(ctx, nil, conn)
	if err != nil || len(ds) == 0 || ds[0].Name != "acme.dev" || ds[0].TileIngress != "proxy" {
		t.Fatalf("domains = %+v %v", ds, err)
	}
	out2, err := env.Orch.ExportServerConfig(ctx)
	if err != nil || !strings.Contains(string(out2), "tile_ingress: proxy") {
		t.Fatalf("export = %s %v", out2, err)
	}
	pv, err = env.Orch.PreviewServerConfig(ctx, out2)
	if err != nil || len(pv.Changes) > 0 || len(pv.Blockers) > 0 {
		t.Errorf("round trip = %+v %v", pv, err)
	}
}

// A domain managed over a resource that already existed has no resource_id
// (unmanaging must not delete it); the file key still reaches it, and the
// export writes the default back.
func TestServerFileDomainTileIngressWithoutResourceID(t *testing.T) {
	ctx := context.Background()
	env, _, conn, _ := ingressRig(t)
	rows, err := env.Store.DNSDomains.List(ctx)
	if err != nil || len(rows) == 0 || rows[0].ResourceID == nil {
		t.Fatalf("rows = %+v %v", rows, err)
	}
	rows[0].ResourceID = nil
	if err := env.Store.DNSDomains.Update(ctx, rows[0]); err != nil {
		t.Fatal(err)
	}
	out, err := env.Orch.ExportServerConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	in := []byte(strings.Replace(string(out), "- host: acme.dev\n", "- host: acme.dev\n    tile_ingress: proxy\n", 1))
	pl, err := env.Orch.PlanServerFile(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.ApproveServerPlan(ctx, pl.ID, service.ApproveOpts{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "server plan applied", func() bool {
		p, err := env.Orch.ServerPlan(ctx, pl.ID)
		if err != nil {
			t.Fatal(err)
		}
		if p.Status == "error" {
			t.Fatalf("plan error: %s", p.Error)
		}
		return p.Status == "applied"
	})
	ds, err := env.Orch.DNSDomains(ctx, nil, conn)
	if err != nil || len(ds) == 0 || ds[0].TileIngress != "proxy" {
		t.Fatalf("domains = %+v %v", ds, err)
	}
	if out2, err := env.Orch.ExportServerConfig(ctx); err != nil || !strings.Contains(string(out2), "tile_ingress: proxy") {
		t.Fatalf("export = %s %v", out2, err)
	}
}
