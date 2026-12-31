package canvas

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	ui "github.com/FyrmForge/stackr/internal/ui/graph"
)

// A volume's first or last schedule moves the "No backup" strip: the stream
// must see it, on the card and on the sub-tile under a service.
func TestSigSeesNoBackup(t *testing.T) {
	sig := func(node, sub bool) string {
		n := ui.Node{ID: "v1", Kind: "volume", Name: "data"}
		envCard(&n, service.GraphNode{
			ID: "v1", Kind: "volume", Name: "data", NoBackup: node,
			Subs: []service.GraphSub{{ID: "v2", Kind: "volume", Name: "up", NoBackup: sub}},
		}, "/o", service.HostGrant{})
		return Sig(ui.View{Nodes: []ui.Node{n}})
	}
	base := sig(false, false)
	if sig(true, false) == base {
		t.Error("node NoBackup does not change Sig")
	}
	if sig(false, true) == base {
		t.Error("sub NoBackup does not change Sig")
	}
}

// A cap change, a first finished backup and a port or share row all redraw.
func TestSigSeesCardFacts(t *testing.T) {
	day := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	sig := func(gn service.GraphNode) string {
		n := ui.Node{ID: "v1", Kind: "volume", Name: "data"}
		gn.ID, gn.Kind, gn.Name = "v1", "volume", "data"
		envCard(&n, gn, "/o", service.HostGrant{})
		return Sig(ui.View{Nodes: []ui.Node{n}})
	}
	base := sig(service.GraphNode{})
	for name, gn := range map[string]service.GraphNode{
		"cap":    {CapMB: 2048},
		"backup": {LastBackup: &day},
		"port":   {Ports: []service.GraphPort{{Name: "80/tcp", To: 8080}}},
		"share":  {Subs: []service.GraphSub{{ID: "t:share:s:/m", Kind: "share", Name: "s/", Detail: "/m"}}},
	} {
		if sig(gn) == base {
			t.Errorf("%s does not change Sig", name)
		}
	}
	a := sig(service.GraphNode{Ports: []service.GraphPort{{Name: "80/tcp", To: 1}}})
	b := sig(service.GraphNode{Ports: []service.GraphPort{{Name: "80/tcp", To: 2}}})
	if a == b {
		t.Error("a port's container side does not change Sig")
	}
}

// A share strip opens the org drawer on its Shares row.
func TestShareStripOpensShares(t *testing.T) {
	n := ui.Node{ID: "s1", Kind: "service", Name: "web"}
	envCard(&n, service.GraphNode{ID: "s1", Kind: "service", Name: "web", Slug: "web",
		Subs: []service.GraphSub{{ID: "s1:share:nas:/m", Kind: "share", Name: "nas", Detail: "/m"}}}, "/acme/shop/dev", service.HostGrant{})
	if got, want := n.Subs[0].Drawer, "/acme/-/drawer?tab=storage&open=shares"; got != want {
		t.Errorf("share strip drawer = %q, want %q", got, want)
	}
}

// A card's access chip never names the image-and-command line: a tile whose
// only access is a share mount has none, a privileged one still does.
func TestCardAccessChipSkipsSource(t *testing.T) {
	chip := func(lines ...string) string {
		n := ui.Node{ID: "s1", Kind: "service", Name: "web"}
		envCard(&n, service.GraphNode{ID: "s1", Kind: "service", Name: "web", Slug: "web"}, "/o", service.HostGrant{Lines: lines})
		var sb strings.Builder
		if err := n.Card.Render(context.Background(), &sb); err != nil {
			t.Fatal(err)
		}
		return sb.String()
	}
	if out := chip("web share:photos@1.2.3.4", "web src:abc"); strings.Contains(out, "source") || strings.Contains(out, "share") {
		t.Errorf("share + src shows an access chip: %s", out)
	}
	if out := chip("web privileged", "web src:abc"); !strings.Contains(out, "privileged") || strings.Contains(out, "source") {
		t.Errorf("privileged + src chip wrong: %s", out)
	}
}

// Ports are text on the tile with the full list in its title; the server
// card names its chip and has no drawer, and neither draws a sub-tile row.
func TestCardPortsAndServer(t *testing.T) {
	render := func(gn service.GraphNode) (ui.Node, string) {
		n := ui.Node{ID: gn.ID, Kind: gn.Kind, Name: gn.Name}
		envCard(&n, gn, "/o", service.HostGrant{})
		var sb strings.Builder
		if err := n.Card.Render(context.Background(), &sb); err != nil {
			t.Fatal(err)
		}
		return n, sb.String()
	}
	_, out := render(service.GraphNode{ID: "t1", Kind: "service", Name: "dns", Slug: "dns",
		Ports: []service.GraphPort{{Name: "53/udp", To: 53}, {Name: "53/tcp", To: 53}}})
	if !strings.Contains(out, ">53/udp, 53/tcp<") || !strings.Contains(out, `title="53/udp -&gt; 53, 53/tcp -&gt; 53"`) ||
		strings.Contains(out, "graph-node-sub") {
		t.Errorf("tile card = %s", out)
	}
	n, out := render(service.GraphNode{ID: "server", Kind: "server", Name: "home", Detail: "192.0.2.14", System: true, Chip: "NAT", Aside: "LAN only"})
	if n.Drawer != "" || strings.Contains(out, "hx-get") || strings.Contains(out, "tabindex") || !strings.Contains(out, ">NAT<") || !strings.Contains(out, ">LAN only<") {
		t.Errorf("server card = %s (drawer %q)", out, n.Drawer)
	}
}

// The footer's note line sits over the head's last row: no ports text under it.
func TestPortsTextYieldsToNote(t *testing.T) {
	text := func(fail string) bool {
		gn := service.GraphNode{ID: "t1", Kind: "service", Name: "dns", Slug: "dns", Fail: fail,
			Ports: []service.GraphPort{{Name: "53/udp", To: 53}}}
		n := ui.Node{ID: gn.ID, Kind: gn.Kind, Name: gn.Name}
		envCard(&n, gn, "/o", service.HostGrant{})
		var sb strings.Builder
		if err := n.Card.Render(context.Background(), &sb); err != nil {
			t.Fatal(err)
		}
		return strings.Contains(sb.String(), ">53/udp<")
	}
	if !text("") || text("boom") {
		t.Error("ports text must show without a failure and hide with one")
	}
}
