package service

import (
	"context"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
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

// A row that says direct is direct under the proxy setting: no through guard,
// for a member and in a PR env too.
func TestDirectIsDirectUnderProxy(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.users(t)
	ctx := context.Background()
	must(t, w.orch.SetSettings(ctx, map[string]string{"sites_through": "proxy", "trusted_proxies": "10.0.0.0/8"}))
	api := w.tile(t, "api", false)
	pr := w.newEnv(t, "pr-1", "ephemeral")
	prTile, err := w.orch.CreateTile(ctx, Tile{StackID: w.stack, EnvironmentID: pr, Name: "web", Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80})
	must(t, err)
	direct := DomainExtras{Through: "direct"}
	if _, err := w.orch.AttachDomain(asUser("mem", ""), api.ID, DomainSpec{Host: "a.example.com", Port: 80, Extras: direct}); err != nil {
		t.Fatalf("member attached a direct site: %v", err)
	}
	if _, err := w.orch.AttachDomain(ctx, prTile.ID, DomainSpec{Host: "pr.example.com", Port: 80, Extras: direct}); err != nil {
		t.Fatalf("PR env direct site: %v", err)
	}
	must(t, w.orch.SyncProxy(ctx))
	if strings.Contains(w.lastPush(), "remote_ip") {
		t.Fatalf("a direct row is guarded: %s", w.lastPush())
	}
	if _, err := w.orch.AttachDomain(ctx, api.ID, DomainSpec{Host: "b.example.com", Port: 80}); err != nil {
		t.Fatal(err)
	}
	must(t, w.orch.SyncProxy(ctx))
	if !strings.Contains(w.lastPush(), "remote_ip") {
		t.Fatal("a row with no through is not guarded under proxy")
	}
}
