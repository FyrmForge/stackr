package canvas

import (
	"testing"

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
