package tile

import (
	"regexp"
	"strings"
	"testing"
)

// Tailscale with no connector is a disabled choice that points at Connectors.
func TestTileIngressTailscaleChoiceDisabled(t *testing.T) {
	v := View{Node: "t1", Name: "api", Kind: "service", Base: "/o/s/e/-/tiles/api", Tab: "settings", Status: "running"}
	var b strings.Builder
	err := Settings(v, SettingsView{
		Name: "api", Kind: "service", Open: "network",
		Vals: map[string]string{"port": "80", "image": "nginx:1"},
		Domains: &DomainsView{Admin: true, Rows: []DomainRow{{ID: "d1", Host: "api.acme.dev", Port: "80", Ingress: &TileIngressView{
			Picked: "direct", Label: "Direct", Edit: "/o/s/e/-/tiles/api/domains/d1/tile-ingress",
			Choices: []IngressChoice{{Name: "direct", Label: "Direct"}, {Name: "tailscale", Label: "Tailscale", Disabled: true}},
		}}}},
		Image: &ImageView{Ref: "nginx:1"},
	}).Render(t.Context(), &b)
	if err != nil {
		t.Fatal(err)
	}
	out := b.String()
	if !regexp.MustCompile(`<input[^>]*value="tailscale"[^>]* disabled`).MatchString(out) || !strings.Contains(out, `href="/-/admin/connectors"`) || !strings.Contains(out, "Connect Tailscale first.") {
		t.Errorf("tailscale choice not disabled with the connectors hint:\n%s", out)
	}
}

// A Tailscale address is reached by the tailnet only, not "server default, anyone".
func TestAccessReadTailnetOnly(t *testing.T) {
	for _, c := range []struct {
		a    DomainAccessView
		want string
	}{
		{DomainAccessView{Mode: "anyone"}, "Server default, anyone"},
		{DomainAccessView{Mode: "anyone", TailnetOnly: true}, "Tailnet only"},
		{DomainAccessView{Mode: "only", Addresses: []string{"a", "b"}, TailnetOnly: true}, "Tailnet only, 2 addresses"},
	} {
		if got := c.a.Read(); got != c.want {
			t.Errorf("Read() = %q, want %q", got, c.want)
		}
	}
	if (DomainAccessView{Mode: "anyone", TailnetOnly: true}).Quiet() {
		t.Error("a tailnet only row is not quiet")
	}
}
