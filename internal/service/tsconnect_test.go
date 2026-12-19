package service_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
)

// The tailscale ingress is picked only while a connector is connected. The
// check is the one the drawer, the API and a stack file all go through.
func TestTileIngressTailscaleNeedsConnector(t *testing.T) {
	t.Parallel()
	r := newTSRig(t)
	ctx := context.Background()
	d, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: "shop.acme.dev", TileIngress: "direct"})
	must(t, err)

	r.binding(t, "active", "") // installed, not connected
	_, err = r.env.Orch.SetDomainTileIngress(ctx, d.ID, "tailscale")
	if bad, ok := errs.IsInvalid(err); !ok || bad.Field != "tile_ingress" || !strings.Contains(err.Error(), "Connect it in Admin > Connectors first") {
		t.Fatalf("save with no connection: %v", err)
	}
	if err := r.env.Orch.CheckTileIngress(ctx, r.org, "shop.acme.dev", "tailscale"); err == nil {
		t.Error("stack file check accepted tailscale with no connection")
	}
	ds, err := r.env.Orch.Domains(ctx, r.dev.ID)
	must(t, err)
	choice := func() (service.TileIngressChoice, bool) {
		out, err := r.env.Orch.TileIngressOf(ctx, r.dev.Env, ds)
		must(t, err)
		i := slices.IndexFunc(out[d.ID].Choices, func(c service.TileIngressChoice) bool { return c.Name == "tailscale" })
		if i < 0 {
			return service.TileIngressChoice{}, false
		}
		return out[d.ID].Choices[i], true
	}
	if c, ok := choice(); !ok || !c.Disabled {
		t.Errorf("tailscale choice = %+v %t, want listed and disabled", c, ok)
	}

	r.binding(t, "active", r.conn)
	if _, err = r.env.Orch.SetDomainTileIngress(ctx, d.ID, "tailscale"); err != nil {
		t.Fatalf("save with a connection: %v", err)
	}
	if c, _ := choice(); c.Disabled {
		t.Error("tailscale choice disabled while connected")
	}
}

// A problem for a host closed because Tailscale is not connected sends the
// admin to Connectors; one closed for another reason keeps Open domains.
func TestBlockedHostProblemLink(t *testing.T) {
	t.Parallel()
	r := newPrivRig(t)
	ctx := context.Background()
	r.attached(privAddr)
	link := func() (href, text string) {
		ps, err := r.env.Orch.Problems(ctx)
		must(t, err)
		i := slices.IndexFunc(ps, func(p service.Problem) bool { return strings.HasPrefix(p.Key, "ingress.blocked.") })
		if i < 0 {
			t.Fatalf("no blocked problem in %+v", ps)
		}
		return ps[i].Link, ps[i].LinkText
	}
	r.binding(t, "active", "")
	r.config(t)
	if href, text := link(); href != "/-/admin/connectors" || text != "Connect Tailscale" {
		t.Errorf("not connected: %q %q", href, text)
	}
	r.binding(t, "removing", r.conn) // a different reason
	r.config(t)
	if href, text := link(); href != "/-/admin/domains" || text != "Open domains" {
		t.Errorf("being removed: %q %q", href, text)
	}
}

// The link follows the binding, not the problem's words: a closed host whose
// problem reads differently still sends the admin to connect Tailscale.
func TestBlockedHostProblemLinkIgnoresWording(t *testing.T) {
	t.Parallel()
	r := newPrivRig(t)
	ctx := context.Background()
	r.binding(t, "active", "")
	must(t, r.env.Store.Settings.Set(ctx, "problem.ingress.blocked.other.example.com",
		`{"severity":"warning","message":"Closed for reasons in other words.","since":"2026-01-01T00:00:00Z"}`))
	ps, err := r.env.Orch.Problems(ctx)
	must(t, err)
	i := slices.IndexFunc(ps, func(p service.Problem) bool { return p.Key == "ingress.blocked.other.example.com" })
	if i < 0 || ps[i].Link != "/-/admin/connectors" || ps[i].LinkText != "Connect Tailscale" {
		t.Fatalf("problems = %+v", ps)
	}
}

// The panel over Tailscale cannot be turned on without a connected
// connector; one already on that loses it raises a problem to connect it.
func TestPanelTailscaleNeedsConnector(t *testing.T) {
	t.Parallel()
	r := newPrivRig(t)
	ctx := context.Background()
	r.attached(privAddr)
	must(t, r.env.Orch.SetSetting(ctx, "panel_domain", "panel.acme.dev"))

	r.binding(t, "active", "")
	err := r.env.Orch.SetSetting(ctx, "panel_tailscale", "true")
	if bad, ok := errs.IsInvalid(err); !ok || bad.Field != "panel_tailscale" || bad.Msg != "Connect Tailscale first." {
		t.Fatalf("turn on with no connection: %v", err)
	}

	r.binding(t, "active", r.conn)
	if err := r.env.Orch.SetSetting(ctx, "panel_tailscale", "true"); err == nil {
		t.Fatal("the panel went private before a passing listener check")
	}
	must(t, r.env.Store.Settings.Set(ctx, "panel_tailscale", "true"))
	r.config(t)
	if rows, _ := r.env.Store.Settings.ListPrefix(ctx, "problem.panel.tailscale"); len(rows) != 0 {
		t.Fatalf("problem while served: %v", rows)
	}

	r.binding(t, "active", "")                                     // the connector goes while it is on
	must(t, r.env.Orch.SetSetting(ctx, "panel_tailscale", "true")) // saving it again is not refused
	r.config(t)
	ps, err := r.env.Orch.Problems(ctx)
	must(t, err)
	i := slices.IndexFunc(ps, func(p service.Problem) bool { return p.Key == "panel.tailscale" })
	if i < 0 || ps[i].Link != "/-/admin/connectors" || ps[i].LinkText != "Connect Tailscale" {
		t.Fatalf("panel problem = %+v", ps)
	}

	r.binding(t, "active", r.conn)
	r.config(t)
	if rows, _ := r.env.Store.Settings.ListPrefix(ctx, "problem.panel.tailscale"); len(rows) != 0 {
		t.Errorf("problem kept once served: %v", rows)
	}
}
