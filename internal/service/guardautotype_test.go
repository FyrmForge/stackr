package service_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// An env that cannot confirm (ephemeral) renames, but its generated host that would open a private one stays put.
func TestEphemeralEnvRenameDoesNotOpenAPrivateHostUnasked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	z := newZoneRig(t)
	st, err := z.env.Store.Stacks.Get(ctx, z.tile.Stack)
	must(t, err)
	_, err = z.env.Orch.CreateDomainResource(ctx, "org", st.OrgID, "sub.acme.dev", true, "")
	must(t, err)
	auto, err := z.env.Orch.AttachDomain(ctx, z.tile.ID, service.DomainSpec{Auto: true})
	must(t, err)
	row, err := z.env.Store.Domains.Get(ctx, auto.ID)
	must(t, err)
	row.TileIngress = "direct"
	must(t, z.env.Store.Domains.Update(ctx, row))
	en, err := z.env.Store.Environments.Get(ctx, z.tile.Env)
	must(t, err)
	next := strings.Replace(auto.Host, "."+en.Slug+".", ".qb.", 1)
	if next == auto.Host {
		t.Fatalf("setup: %s has no env label", auto.Host)
	}
	must(t, z.env.Store.Domains.Create(ctx, store.Domain{ID: "sitter", TileID: z.tile.ID, Host: next, Path: "/s", HTTPS: true, ProxyJSON: "{}", TileIngress: "tailscale", CreatedAt: time.Now()}))
	en.Type = "ephemeral"
	must(t, z.env.Store.Environments.Update(ctx, en))
	_, _, _, err = z.env.Orch.RenameEnvMove(ctx, nil, z.tile.Env, "qb", "")
	got, _ := z.env.Store.Domains.Get(ctx, "sitter")
	if err == nil && got.TileIngress != "tailscale" {
		t.Fatalf("rename went in unasked and the private sitter %s is now %q", next, got.TileIngress)
	}
}
