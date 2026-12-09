package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
)

// sites_through=proxy and trusted_proxies are checked together, on the values
// the save leaves, whichever order or key.
func TestSitesThroughNeedsTrustedProxies(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	if err := w.orch.SetSetting(ctx, "sites_through", "proxy"); err == nil || !strings.Contains(err.Error(), "Trusted proxies are empty") {
		t.Fatalf("proxy with no trusted proxies: %v", err)
	}
	if err := w.orch.SetSetting(ctx, "sites_through", "both"); err == nil {
		t.Fatal("a value outside direct and proxy accepted")
	}
	must(t, w.orch.SetSettings(ctx, map[string]string{"sites_through": "proxy", "trusted_proxies": "10.0.0.0/8"}))
	if err := w.orch.SetSetting(ctx, "trusted_proxies", ""); err == nil || !strings.Contains(err.Error(), "cannot be empty") {
		t.Fatalf("emptying the list while proxy is set: %v", err)
	}
	must(t, w.orch.SetSettings(ctx, map[string]string{"sites_through": "direct", "trusted_proxies": ""}))
}

// While the server says proxy, direct on a site is for a server admin only;
// a row already direct may be saved again.
func TestDirectNeedsAdminUnderProxy(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.users(t)
	ctx := context.Background()
	must(t, w.orch.SetSettings(ctx, map[string]string{"sites_through": "proxy", "trusted_proxies": "10.0.0.0/8"}))
	api := w.tile(t, "api", false)
	direct := DomainSpec{Host: "a.example.com", Port: 80, Extras: DomainExtras{Through: "direct"}}

	if _, err := w.orch.AttachDomain(asUser("mem", ""), api.ID, direct); !errors.Is(err, errs.ErrRefused) {
		t.Fatalf("member attached a direct site: %v", err)
	}
	d, err := w.orch.AttachDomain(asUser("adm", ""), api.ID, direct)
	must(t, err)
	// a member may save the already direct row, and may tighten it
	if _, err := w.orch.UpdateDomain(asUser("mem", ""), d.ID, direct); err != nil {
		t.Errorf("member re-saved a direct row: %v", err)
	}
	if _, err := w.orch.UpdateDomain(asUser("mem", ""), d.ID, DomainSpec{Host: "a.example.com", Port: 80, Extras: DomainExtras{Through: "proxy"}}); err != nil {
		t.Errorf("member tightened a site: %v", err)
	}
	// ... but not loosen it again
	if _, err := w.orch.UpdateDomain(asUser("mem", ""), d.ID, direct); !errors.Is(err, errs.ErrRefused) {
		t.Errorf("member loosened a site: %v", err)
	}
	// the server default direct leaves everyone free
	must(t, w.orch.SetSettings(ctx, map[string]string{"sites_through": "direct"}))
	if _, err := w.orch.UpdateDomain(asUser("mem", ""), d.ID, direct); err != nil {
		t.Errorf("direct under a direct server: %v", err)
	}
}
