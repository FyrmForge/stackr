package service_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// panel_tailscale serves the panel's exact host on the private server (no
// registry. host); off, only the public servers carry it.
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
	if p := privRoutes(r.config(t)); strings.Contains(p, "stkr.acme.dev") {
		t.Errorf("panel on the private server while off: %s", p)
	}
	must(t, r.env.Orch.SetSetting(ctx, "panel_tailscale", "true"))
	cfg := r.config(t)
	p := privRoutes(cfg)
	if !strings.Contains(p, `"host":["stkr.acme.dev"]`) || strings.Contains(p, "registry.stkr.acme.dev") {
		t.Errorf("private routes: %s", p)
	}
	if !strings.Contains(cfg, `"host":["stkr.acme.dev","registry.stkr.acme.dev"]`) {
		t.Errorf("public panel route changed: %s", cfg)
	}
}
