package service_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// The private server serves the panel only in Tailnet mode. While Public it
// has only the exact HEAD probe for the connector's readiness check.
func TestPanelServedOnPrivateListener(t *testing.T) {
	t.Parallel()
	r := newPrivRig(t)
	ctx := context.Background()
	r.attached(privAddr)
	must(t, r.env.Orch.SetSetting(ctx, "panel_domain", "stkr.acme.dev"))
	privRoutes := func(cfg string) string {
		var c struct {
			Apps struct {
				HTTP struct {
					Servers map[string]struct {
						Routes []json.RawMessage `json:"routes"`
					} `json:"servers"`
				} `json:"http"`
			} `json:"apps"`
		}
		must(t, json.Unmarshal([]byte(cfg), &c))
		var out []string
		for _, rt := range c.Apps.HTTP.Servers["private"].Routes {
			out = append(out, string(rt))
		}
		return strings.Join(out, "\n")
	}
	assertPublic := func(cfg string) {
		t.Helper()
		p := privRoutes(cfg)
		probes := 0
		for _, route := range strings.Split(p, "\n") {
			if strings.Contains(route, `"host":["stkr.acme.dev"],"method":["HEAD"],"path":["/.well-known/stackr-panel-preflight/`) &&
				strings.Contains(route, `"handler":"static_response","status_code":204`) && !strings.Contains(route, `"handler":"reverse_proxy"`) {
				probes++
			}
		}
		if probes != 1 || strings.Count(p, "stkr.acme.dev") != 1 {
			t.Errorf("private listener should offer only the panel HEAD probe in Public mode: %s", p)
		}
		if !strings.Contains(cfg, `"host":["stkr.acme.dev","registry.stkr.acme.dev"]`) {
			t.Error("missing the public panel and registry routes")
		}
	}
	assertPublic(r.config(t))
	// The render uses the persisted choice after access preflight has passed.
	must(t, r.env.Store.Settings.Set(ctx, "panel_tailscale", "true"))
	cfg := r.config(t)
	p := privRoutes(cfg)
	if strings.Count(p, `"host":["stkr.acme.dev"]`) != 2 || !strings.Contains(p, `"handler":"reverse_proxy"`) || strings.Contains(p, "registry.stkr.acme.dev") {
		t.Errorf("private routes: %s", p)
	}
	if strings.Contains(cfg, `"host":["stkr.acme.dev","registry.stkr.acme.dev"]`) {
		t.Error("found the public panel route while tailnet-only")
	}
	if !strings.Contains(cfg, `"stkr.acme.dev."`) {
		t.Error("missing the public panel denial")
	}
	must(t, r.env.Store.Settings.Set(ctx, "panel_tailscale", "false"))
	assertPublic(r.config(t))
}
