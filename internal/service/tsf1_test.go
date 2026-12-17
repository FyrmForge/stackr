package service_test

import (
	"context"
	"errors"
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
	t.Parallel()
	r := newTSRig(t)
	d, err := r.env.Orch.AttachDomain(context.Background(), r.dev.ID, service.DomainSpec{Host: "shop.acme.dev"})
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range []string{"", "direct", "tailscale"} { // never a question about a site with no name
		_, err = r.env.Orch.UpdateDomain(context.Background(), d.ID, service.DomainSpec{TileIngress: in})
		if bad, ok := errs.IsInvalid(err); !ok || bad.Field != "host" {
			t.Errorf("update without a host, ingress %q = %v, want a refusal on the host", in, err)
		}
	}
}

// A host no managed domain covers is closed under a Tailscale default: its row
// still offers Direct, which asks with the host's name and then opens it.
func TestClosedUnmanagedHostCanBeMadeDirect(t *testing.T) {
	t.Parallel()
	r := newTSRig(t)
	ctx := context.Background()
	env, err := r.env.Store.Environments.Get(ctx, r.dev.Env)
	must(t, err)
	_, err = r.env.Orch.SetTierIngress(ctx, r.org, env.Slug, "tailscale", env.Slug)
	if cn := new(service.ConfirmNeeded); errors.As(err, &cn) {
		_, err = r.env.Orch.SetTierIngress(ctx, r.org, env.Slug, "tailscale", cn.Code)
	}
	must(t, err)
	must(t, r.env.Store.Domains.Create(ctx, store.Domain{ID: "out", TileID: r.dev.ID, Host: "shop.elsewhere.org", Path: "/", ContainerPort: 80, HTTPS: true, ProxyJSON: "{}", CreatedAt: time.Now()}))
	row := func() service.TileIngressView {
		t.Helper()
		ds, err := r.env.Orch.Domains(ctx, r.dev.ID)
		must(t, err)
		vs, err := r.env.Orch.TileIngressOf(ctx, r.dev.Env, ds)
		must(t, err)
		return vs["out"]
	}
	v := row()
	if !v.Private || v.Blocked == "" || len(v.Choices) == 0 || v.Choices[0].Name != "direct" {
		t.Fatalf("closed row = %+v, want it closed with Direct on offer", v)
	}
	_, err = r.env.Orch.SetDomainTileIngress(ctx, "out", "direct")
	cn := new(service.ConfirmNeeded)
	if !errors.As(err, &cn) || !strings.Contains(strings.Join(cn.Lines(), " "), "shop.elsewhere.org becomes public") {
		t.Fatalf("direct without a yes = %v", err)
	}
	_, err = r.env.Orch.SetDomainTileIngress(ctx, "out", "direct", cn.Code)
	must(t, err)
	if v := row(); v.Private || v.Blocked != "" {
		t.Errorf("after the yes = %+v, want it open", v)
	}
}
