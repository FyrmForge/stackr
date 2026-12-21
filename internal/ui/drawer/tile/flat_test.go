package tile

import (
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/ui/uitest"
)

// The settings accordion rows (variables, domains, volumes, image) and the
// access tab's sections hold their rows flat: no panel box inside a card.
func TestTileSettingsAreFlat(t *testing.T) {
	v := View{Node: "t1", Name: "api", Kind: "service", Base: "/o/s/e/-/tiles/api", Tab: "settings", Status: "running"}
	var b strings.Builder
	err := Settings(v, SettingsView{
		Name:    "api",
		Kind:    "service",
		Vals:    map[string]string{"port": "80", "image": "nginx:1", "volumes": ""},
		Open:    "variables",
		Volumes: []VolumeRow{{ID: "v1", Name: "uploads", Drawer: "/d"}},
		Env:     EnvView{Rows: []EnvRow{{Name: "A", Value: "1"}}, Text: "A=1"},
		Domains: &DomainsView{Admin: true, Rows: []DomainRow{{ID: "d1", Host: "api.acme.dev", Port: "80", Ingress: &TileIngressView{
			Picked: "proxy", Label: "Fake proxy", Why: "From acme.dev.", Edit: "/o/s/e/-/tiles/api/domains/d1/tile-ingress",
			Choices: []IngressChoice{{Name: "direct", Label: "Direct"}, {Name: "proxy", Label: "Fake proxy", Hint: "Hidden."}},
		}}}},
		Image: &ImageView{Ref: "nginx:1"},
	}).Render(t.Context(), &b)
	if err != nil {
		t.Fatal(err)
	}
	if err := Access(v, AccessView{Entries: []AccessEntry{{Slice: "main"}}}).Render(t.Context(), &b); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"uploads", "api.acme.dev", "Tile ingress", "tile-ingress-d1", "nginx:1", "main"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %s rendered", want)
		}
	}
	uitest.NoPanelInCard(t, b.String())
}

func TestTileIngressReadShowsPrivateBlockedAndSource(t *testing.T) {
	var b strings.Builder
	err := ingressRead(TileIngressView{
		Picked: "tailscale", Label: "Tailscale", Private: true,
		Blocked: "Tailscale is not connected.", Why: "From tier prod.",
	}, false).Render(t.Context(), &b)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Tailscale", "Private", "Tailscale is not connected.", "From tier prod."} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %q rendered", want)
		}
	}
}
