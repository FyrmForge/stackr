package service

import (
	"context"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/worker"
)

// On a server with a public address a panel domain must already answer with
// it; a name that answers elsewhere, or not at all, is refused.
func TestPanelDomainMustPointHere(t *testing.T) {
	fakeDNS(t, map[string][]string{"here.acme.dev": {"203.0.113.9"}, "away.acme.dev": {"198.51.100.1"}})
	w := newWorld(t, WithHostInterfaces(func() []worker.Iface {
		return []worker.Iface{{Name: "eth0", Public: true, Prefixes: []string{"203.0.113.9/24"}}}
	}))
	ctx := context.Background()
	for _, bad := range []string{"away.acme.dev", "gone.acme.dev"} {
		if err := w.orch.SetSetting(ctx, "panel_domain", bad); err == nil || !strings.Contains(err.Error(), "does not point at this server yet") {
			t.Errorf("%s = %v, want a refusal", bad, err)
		}
	}
	must(t, w.orch.SetSetting(ctx, "panel_domain", "here.acme.dev"))
}
