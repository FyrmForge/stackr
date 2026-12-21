package service_test

import (
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

func TestClearPanelHostnameUsesEffectiveInstallerValue(t *testing.T) {
	for _, tc := range []struct {
		name, boot       string
		private, blocked bool
	}{
		{"private without an installer hostname", "", true, true},
		{"private with an installer hostname", "boot.example.com", true, false},
		{"private with an invalid installer hostname", "localhost", true, true},
		{"public without an installer hostname", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := servicetest.New(t, func(cfg *service.Config) { cfg.PanelDomain = tc.boot })
			ctx := t.Context()
			const saved = "saved.example.com"
			must(t, env.Orch.SetSetting(ctx, "panel_domain", saved))
			if tc.private {
				must(t, env.Store.Settings.Set(ctx, "panel_tailscale", "true"))
			}
			plan, err := env.Orch.PreviewServerConfig(ctx, []byte("version: 1\nsettings:\n  panel_domain: ''\n"))
			must(t, err)
			if tc.blocked {
				if len(plan.Blockers) != 1 || !strings.Contains(plan.Blockers[0], "Tailnet-only panel access needs a panel hostname") {
					t.Fatalf("preview blockers = %v", plan.Blockers)
				}
				err := env.Orch.SetSetting(ctx, "panel_domain", "  ")
				if _, ok := errs.IsInvalid(err); !ok {
					t.Fatalf("clear returned %v", err)
				}
				host, err := env.Orch.Setting(ctx, "panel_domain")
				must(t, err)
				if host != saved {
					t.Fatalf("effective hostname changed to %q", host)
				}
				must(t, service.RecoverPublicPanel(ctx, env.Config, saved))
				return
			}
			if len(plan.Blockers) != 0 || len(plan.Changes) != 1 {
				t.Fatalf("preview = %+v", plan)
			}
			change := plan.Changes[0]
			if tc.boot == "" && (!strings.Contains(change.Impact, "stops serving") || strings.Contains(change.Impact, "installer")) {
				t.Fatalf("preview impact = %q", change.Impact)
			}
			if tc.boot != "" && (!strings.Contains(change.Impact, tc.boot) || change.New != tc.boot) {
				t.Fatalf("preview change = %+v", change)
			}
			must(t, env.Orch.SetSetting(ctx, "panel_domain", ""))
			host, err := env.Orch.Setting(ctx, "panel_domain")
			must(t, err)
			if host != tc.boot {
				t.Fatalf("effective hostname = %q, want %q", host, tc.boot)
			}
			if tc.private {
				must(t, service.RecoverPublicPanel(ctx, env.Config, tc.boot))
			}
		})
	}
}
