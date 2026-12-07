package service

import (
	"context"
	"testing"
)

// A rename of the domain resource keeps the ingress an address names, on the
// renamed row and on the redirect left at the old host.
func TestRenameKeepsTileIngress(t *testing.T) {
	t.Parallel()
	w := newRenameWorld(t)
	ctx := context.Background()
	row, err := w.orch.domains.Get(ctx, w.auto.ID)
	must(t, err)
	row.TileIngress = "proxy"
	must(t, w.orch.store.Domains.Update(ctx, row))

	_, err = w.orch.RenameDomainResource(ctx, w.inst.ID, "new.io")
	must(t, err)
	got, err := w.orch.domains.Get(ctx, w.auto.ID)
	must(t, err)
	if got.Host != "api.shop.acme.new.io" || got.TileIngress != "proxy" {
		t.Errorf("renamed row = %+v, want proxy kept", got)
	}
	if red := w.redirect(t, "api.shop.acme.example.com"); red.TileIngress != "proxy" {
		t.Errorf("redirect row = %+v, want proxy kept", red)
	}
}
