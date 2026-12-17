package service_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// A rename that keeps a private ingress onto a name it cannot serve is
// refused, never turned public.
func TestRenameKeepsPrivateIngressOrRefuses(t *testing.T) {
	t.Parallel()
	r := newTSRig(t)
	ctx := context.Background()
	d, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: "shop.acme.dev", TileIngress: "tailscale"})
	must(t, err)
	_, err = r.env.Orch.UpdateDomain(ctx, d.ID, service.DomainSpec{Host: "shop.elsewhere.org", KeepTileIngress: true})
	if _, ok := errs.IsInvalid(err); !ok || !strings.Contains(err.Error(), "domain stackr manages") {
		t.Fatalf("rename to an unmanaged name = %v", err)
	}
	got, err := r.env.Store.Domains.Get(ctx, d.ID)
	must(t, err)
	if got.Host != "shop.acme.dev" || got.TileIngress != "tailscale" {
		t.Errorf("row changed: %+v", got)
	}
	if _, err := r.env.Orch.UpdateDomain(ctx, d.ID, service.DomainSpec{Host: "www.acme.dev", KeepTileIngress: true}); err != nil {
		t.Errorf("rename to an eligible name = %v", err)
	}
}

// A name an L4 pass-through route covers, or a row with its own Caddy config,
// cannot be private: it would stay reachable in public.
func TestTailscaleRefusedOverPassthroughAndRawCaddy(t *testing.T) {
	t.Parallel()
	r := newTSRig(t)
	ctx := context.Background()
	must(t, r.env.Store.Domains.Create(ctx, store.Domain{ID: "raw", TileID: r.dev.ID, Host: "raw.acme.dev", Path: "/", HTTPS: true, ProxyJSON: "{}", RawCaddy: `{"handler":"static_response"}`, CreatedAt: time.Now()}))
	if err := r.env.Orch.CheckTileIngress(ctx, r.org, "raw.acme.dev", "tailscale"); err == nil {
		t.Error("tailscale accepted on a row with raw Caddy")
	} else if _, ok := errs.IsConflict(err); !ok {
		t.Errorf("raw caddy: %v", err)
	}
	_, err := r.env.Orch.CreateExternalRoute(ctx, service.ExternalRouteSpec{Host: "pt.acme.dev", Mode: "passthrough", Target: "10.0.0.5:443"})
	must(t, err)
	if err := r.env.Orch.CheckTileIngress(ctx, r.org, "pt.acme.dev", "tailscale"); err == nil {
		t.Error("tailscale accepted under a pass-through route")
	} else if _, ok := errs.IsConflict(err); !ok {
		t.Errorf("passthrough: %v", err)
	}
}

// A tier default of tailscale is refused while a host the tier covers sits
// outside the managed domains: it could never be private, only shut.
func TestTierDefaultTailscaleRefusedForUnmanagedHost(t *testing.T) {
	t.Parallel()
	r := newTSRig(t)
	ctx := context.Background()
	must(t, r.env.Store.Domains.Create(ctx, store.Domain{ID: "out", TileID: r.dev.ID, Host: "shop.elsewhere.org", Path: "/", HTTPS: true, ProxyJSON: "{}", CreatedAt: time.Now()}))
	env, err := r.env.Store.Environments.Get(ctx, r.dev.Env)
	must(t, err)
	_, err = r.env.Orch.SetTierIngress(ctx, r.org, env.Slug, "tailscale", env.Slug)
	if _, ok := errs.IsInvalid(err); !ok || !strings.Contains(err.Error(), "shop.elsewhere.org") {
		t.Fatalf("SetTierIngress = %v", err)
	}
}

// A save with no host is refused like any other bad host, it never panics.
func TestUpdateDomainWithoutAHostIsRefused(t *testing.T) {
	r := newTSRig(t)
	d, err := r.env.Orch.AttachDomain(context.Background(), r.dev.ID, service.DomainSpec{Host: "shop.acme.dev"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.env.Orch.UpdateDomain(context.Background(), d.ID, service.DomainSpec{})
	if _, ok := errs.IsInvalid(err); !ok {
		t.Errorf("update without a host = %v, want a refusal on the host", err)
	}
}
