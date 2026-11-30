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
		"port":   {Subs: []service.GraphSub{{ID: "t:port:80/tcp", Kind: "port", Name: "80/tcp", Detail: "-> 8080"}}},
		"share":  {Subs: []service.GraphSub{{ID: "t:share:s:/m", Kind: "share", Name: "s/", Detail: "/m"}}},
	} {
		if sig(gn) == base {
			t.Errorf("%s does not change Sig", name)
		}
	}
	a := sig(service.GraphNode{Subs: []service.GraphSub{{ID: "p", Kind: "port", Name: "80/tcp", Detail: "-> 1"}}})
	b := sig(service.GraphNode{Subs: []service.GraphSub{{ID: "p", Kind: "port", Name: "80/tcp", Detail: "-> 2"}}})
	if a == b {
		t.Error("sub detail does not change Sig")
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
