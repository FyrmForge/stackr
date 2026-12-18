package service_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// A host written with a trailing dot is the same host: another org that holds
// docs.acme.dev cannot be joined on docs.acme.dev./login by writing the dot.
func TestTrailingDotHostIsTheSameHostForOwnership(t *testing.T) {
	t.Parallel()
	z := newZoneRig(t)
	ctx := context.Background()
	theirs := z.env.Tile(t, z.other)
	must(t, z.env.Store.Domains.Create(ctx, store.Domain{ID: "theirs", TileID: theirs.ID, Host: "docs.elsewhere.org", Path: "/", HTTPS: true, ProxyJSON: "{}", CreatedAt: time.Now()}))
	if d, err := z.env.Orch.AttachDomain(ctx, z.tile.ID, service.DomainSpec{Host: "docs.elsewhere.org.", Path: "/login", Port: 80}); err == nil {
		t.Errorf("attach took %s%s of another org's host", d.Host, d.Path)
	}
	ds, err := z.env.Store.Domains.ListByTile(ctx, z.tile.ID)
	must(t, err)
	if _, err := z.env.Orch.UpdateDomain(ctx, ds[0].ID, service.DomainSpec{Host: "Docs.Elsewhere.org.", Path: "/login", Port: 80}); err == nil {
		t.Error("edit moved a row onto another org's host")
	}
}

// A resource rename written with a trailing dot lands on the canonical host,
// for the resource and the rows under it: no dotted name reaches a row.
func TestResourceRenameWithATrailingDotStoresNoDot(t *testing.T) {
	t.Parallel()
	z := newZoneRig(t)
	ctx := context.Background()
	st, err := z.env.Store.Stacks.Get(ctx, z.tile.Stack)
	must(t, err)
	res, err := z.env.Orch.CreateDomainResource(ctx, "org", st.OrgID, "sub.acme.dev", false, "")
	must(t, err)
	auto, err := z.env.Orch.AttachDomain(ctx, z.tile.ID, service.DomainSpec{Auto: true})
	must(t, err)
	got, err := z.env.Orch.RenameDomainResource(ctx, res.ID, "Sub2.acme.dev.")
	if err != nil {
		var cn *service.ConfirmNeeded
		if !errors.As(err, &cn) {
			t.Fatal(err)
		}
		got, err = z.env.Orch.RenameDomainResource(ctx, res.ID, "Sub2.acme.dev.", cn.Code)
		must(t, err)
	}
	row, err := z.env.Store.Domains.Get(ctx, auto.ID)
	must(t, err)
	if got.Host != "sub2.acme.dev" || strings.HasSuffix(row.Host, ".") || !strings.HasSuffix(row.Host, ".sub2.acme.dev") {
		t.Errorf("resource %q, row %q: want canonical hosts", got.Host, row.Host)
	}
}
