package settings_test

import (
	"context"
	"slices"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// Install-wide knobs: a settings row beats the boot value beats the
// catalogue default (DECIDE 15); a typo is refused, never read as unset.
func TestFlat(t *testing.T) {
	l := settings.New(servicetest.Store(t).Settings, map[string]string{"orphan_retention_days": "7"})
	ctx := context.Background()

	check := func(key string, want int) {
		t.Helper()
		if got, err := l.Int(ctx, key); err != nil || got != want {
			t.Errorf("%s = %d, %v; want %d", key, got, err, want)
		}
	}
	check("workers", 16)              // catalogue default
	check("orphan_retention_days", 7) // boot value over the default
	if err := l.Set(ctx, "orphan_retention_days", "14"); err != nil {
		t.Fatal(err)
	}
	check("orphan_retention_days", 14) // row over the boot value
	for _, bad := range []string{"4 0", "-1", "0", "four"} {
		if err := l.Set(ctx, "workers", bad); err == nil {
			t.Errorf("workers %q accepted", bad)
		} else if _, ok := errs.IsInvalid(err); !ok {
			t.Errorf("workers %q: %v, want Invalid", bad, err)
		}
	}
	check("workers", 16)
	if err := l.Set(ctx, "image_check_interval", "0"); err != nil {
		t.Errorf("image_check_interval 0 (off) refused: %v", err)
	}
	if err := l.Set(ctx, "orphan_retention_days", ""); err != nil {
		t.Fatal(err)
	}
	check("orphan_retention_days", 7)

	if err := l.SetDefaults(ctx, map[string]string{"mem_limit_mb": "256"}); err != nil {
		t.Fatal(err)
	}
	if err := l.SetDefaults(ctx, map[string]string{"mem_limit_mb": "2 56"}); err == nil {
		t.Error("typo in the server rung accepted")
	}
	d, err := l.Defaults(ctx)
	if err != nil || settings.Resolve(d).MemLimitMB != 256 {
		t.Errorf("server rung = %+v, %v", d, err)
	}
}

// root_domain is the installer's boot value until somebody sets it; the
// server file may set it too (the rename itself is the service's).
func TestRootDomainSettable(t *testing.T) {
	l := settings.New(servicetest.Store(t).Settings, map[string]string{"root_domain": "example.com"})
	ctx := context.Background()
	if err := l.Set(ctx, "root_domain", "other.com"); err != nil {
		t.Fatalf("set root_domain: %v", err)
	}
	if got, _ := l.Get(ctx, "root_domain"); got != "other.com" {
		t.Errorf("root_domain = %q, want the row", got)
	}
	if err := l.Set(ctx, "root_domain", ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := l.Get(ctx, "root_domain"); got != "example.com" {
		t.Errorf("root_domain = %q, want the boot value back", got)
	}
}

// The server file's binding is five flat knobs the Settings tab skips; the
// dead dns_env knob is gone.
func TestServerConfigKnobs(t *testing.T) {
	want := []string{
		"server_config_connector", "server_config_repo", "server_config_branch",
		"server_config_path", "server_config_auto",
	}
	for _, k := range settings.Catalogue {
		if k.Key == "dns_env" {
			t.Error("dns_env is still in the catalogue; nothing reads it")
		}
		if i := slices.Index(want, k.Key); i >= 0 {
			want = slices.Delete(want, i, i+1)
			if k.Scopes != settings.Flat || !k.ConfigOnly {
				t.Errorf("%s: scopes %v config-only %v, want a flat config-only knob", k.Key, k.Scopes, k.ConfigOnly)
			}
		} else if k.ConfigOnly {
			t.Errorf("%s is config-only but not a server_config knob", k.Key)
		}
	}
	if len(want) > 0 {
		t.Errorf("missing knobs %v", want)
	}
	l := settings.New(servicetest.Store(t).Settings, nil)
	ctx := context.Background()
	if got, err := l.Get(ctx, "server_config_auto"); err != nil || got != "false" {
		t.Errorf("server_config_auto = %q, %v; want false by default", got, err)
	}
	if err := l.Set(ctx, "server_config_auto", "maybe"); err == nil {
		t.Error("server_config_auto took a non-bool")
	}
	if err := l.Set(ctx, "server_config_repo", "acme/server"); err != nil {
		t.Errorf("server_config_repo: %v", err)
	}
}

// proxy_custom is a JSON array of Caddy route objects; anything else is
// refused at save, so a typo never reaches the proxy.
func TestProxyCustomChecked(t *testing.T) {
	for _, bad := range []string{`{"a":1}`, `[1]`, `[`, `"x"`, `[{"a":1}] x`} {
		if err := settings.Check("proxy_custom", bad); err == nil {
			t.Errorf("proxy_custom %q accepted", bad)
		} else if _, ok := errs.IsInvalid(err); !ok {
			t.Errorf("proxy_custom %q: %v, want Invalid", bad, err)
		}
	}
	for _, ok := range []string{"", "[]", ` [ {"match":[{"host":["a.io"]}]} ] `} {
		if err := settings.Check("proxy_custom", ok); err != nil {
			t.Errorf("proxy_custom %q refused: %v", ok, err)
		}
	}
}

// observe_max_memory refuses a cap under the 256 MB floor.
func TestObserveMaxMemoryFloor(t *testing.T) {
	for _, bad := range []string{"0", "255", "-1", "1g"} {
		if err := settings.Check("observe_max_memory", bad); err == nil {
			t.Errorf("observe_max_memory %q accepted", bad)
		}
	}
	for _, ok := range []string{"", "256", "1024"} {
		if err := settings.Check("observe_max_memory", ok); err != nil {
			t.Errorf("observe_max_memory %q refused: %v", ok, err)
		}
	}
}

// The registry cleanup knobs: the schedule defaults to 04:15, a write of ""
// keeps it off instead of bringing the default back, a bad cron line and a
// keep of 0 are refused.
func TestRegistryCleanKnobs(t *testing.T) {
	l := settings.New(servicetest.Store(t).Settings, nil)
	ctx := context.Background()
	get := func(key string) string {
		t.Helper()
		v, err := l.Get(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if get("registry_cleanup_schedule") != "15 4 * * *" || get("registry_keep") != "3" {
		t.Fatalf("defaults = %q, %q", get("registry_cleanup_schedule"), get("registry_keep"))
	}
	if err := l.Set(ctx, "registry_cleanup_schedule", "0 2 * * *"); err != nil || get("registry_cleanup_schedule") != "0 2 * * *" {
		t.Fatalf("set: %v, %q", err, get("registry_cleanup_schedule"))
	}
	if err := l.Set(ctx, "registry_cleanup_schedule", ""); err != nil || get("registry_cleanup_schedule") != "" {
		t.Fatalf("empty = off: %v, %q", err, get("registry_cleanup_schedule"))
	}
	if l.Set(ctx, "registry_cleanup_schedule", "not cron") == nil || l.Set(ctx, "registry_keep", "0") == nil {
		t.Error("a bad cron line or a keep of 0 was accepted")
	}
	// Other cron knobs still fall back to the default on an empty write.
	if err := l.Set(ctx, "cleanup_schedule", ""); err != nil || get("cleanup_schedule") != "30 4 * * *" {
		t.Errorf("cleanup_schedule empty = %q, %v", get("cleanup_schedule"), err)
	}
}

// A refusal names the knob's label, never its key; the field stays the key
// so a form puts it under the right input. The cascade says it the same way.
func TestRefusalsNameTheLabel(t *testing.T) {
	for _, c := range []struct {
		err  error
		key  string
		want string
	}{
		{settings.Check("observe_metrics_retention", "0"), "observe_metrics_retention", "Metrics retention (days): Use 1 or more."},
		{settings.Check("observe_max_memory", "100"), "observe_max_memory", "Memory cap (MB): Use 256 MB or more."},
		{settings.Check("workers", "two"), "workers", `Job workers: Use a whole number, not "two".`},
		{settings.Set(&settings.Settings{}, "cpu_limit", "-1"), "cpu_limit", "CPU limit (cores): Use 0 or more."},
	} {
		inv, ok := errs.IsInvalid(c.err)
		if !ok || inv.Field != c.key || c.err.Error() != c.want {
			t.Errorf("%v (field %q), want %q on %s", c.err, inv.Field, c.want, c.key)
		}
	}
}

// Clearing the trusted proxies trusts none: the installer's list (the boot
// value) must not come back.
func TestTrustedProxiesClear(t *testing.T) {
	l := settings.New(servicetest.Store(t).Settings, map[string]string{"trusted_proxies": "192.168.1.100/32"})
	ctx := context.Background()
	if v, _ := l.Get(ctx, "trusted_proxies"); v != "192.168.1.100/32" {
		t.Fatalf("boot value = %q", v)
	}
	if err := l.Set(ctx, "trusted_proxies", ""); err != nil {
		t.Fatal(err)
	}
	if v, _ := l.Get(ctx, "trusted_proxies"); v != "" {
		t.Errorf("after clearing = %q, want empty", v)
	}
}

// sites_through is direct or proxy; empty is the default.
func TestSitesThroughValues(t *testing.T) {
	for v, ok := range map[string]bool{"direct": true, "proxy": true, "": true, "Proxy": false, "both": false} {
		if err := settings.Check("sites_through", v); (err == nil) != ok {
			t.Errorf("%q: %v", v, err)
		}
	}
	if settings.Default("sites_through") != "direct" {
		t.Error("the default is direct")
	}
}
