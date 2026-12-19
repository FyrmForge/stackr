package service

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func jobWords(m *extmanifest.Manifest) []string {
	var out []string
	for _, j := range jobsOf(m) {
		out = append(out, j.Words)
	}
	return out
}

// A connector whose ingresses are all private puts sites on a tailnet; one
// with a public ingress still offers ways onto the internet.
func TestJobsOfPrivateIngressSaysTailnet(t *testing.T) {
	t.Parallel()
	no := false
	m := &extmanifest.Manifest{Jobs: []string{"tile_ingress"}, TileIngress: []extmanifest.TileIngress{{Name: "tailscale", PublicRecords: &no}}}
	if got := jobWords(m); !slices.Equal(got, []string{"Puts your sites on your tailnet"}) {
		t.Errorf("private: %v", got)
	}
	m.TileIngress = append(m.TileIngress, extmanifest.TileIngress{Name: "proxy"})
	if got := jobWords(m); !slices.Equal(got, []string{"Offers ways to put a site on the internet"}) {
		t.Errorf("mixed: %v", got)
	}
}

// In Headscale mode the connector reaches the person's Headscale, so the
// install's hosts name it; in Tailscale mode they do not.
func TestInstallHostsNameTheHeadscale(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	ctx := context.Background()
	w.connect(t)
	hosts := func() []string {
		var out []string
		for _, h := range w.orch.installView(ctx, w.in).Hosts {
			out = append(out, h.Host)
		}
		return out
	}
	if slices.Contains(hosts(), "hs.example.com") {
		t.Fatalf("tailscale mode: %v", hosts())
	}
	must(t, w.orch.store.Connectors.Create(ctx, store.Connector{ID: "hs1", Kind: connectorKindPrefix + w.in.ID, Name: "h", Host: "h",
		Settings: `{"name":"Headscale","settings":{"mode":"headscale","control_url":"https://hs.example.com"}}`, CreatedAt: time.Now()}))
	b, _, _ := w.orch.tsBindingOf(ctx)
	b.ConnectorID = "hs1"
	must(t, w.orch.saveTSBinding(ctx, b))
	if !slices.Contains(hosts(), "hs.example.com") {
		t.Errorf("headscale mode: %v", hosts())
	}
}
