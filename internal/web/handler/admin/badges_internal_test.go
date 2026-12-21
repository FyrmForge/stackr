package admin

import (
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	ui "github.com/FyrmForge/stackr/internal/ui/drawer/admin"
)

// A problem inside a group still counts on the section it is fixed in.
func TestBadgesCountGroupMembers(t *testing.T) {
	t.Parallel()
	crit := service.SevCritical
	bs := badges([]service.Problem{{Severity: crit, Link: service.ProblemsHref, Members: []service.Problem{
		{Severity: crit, Link: ui.Base + "/backups"}, {Severity: crit, Link: "/acme/shop/dev"},
	}}})
	if bs["overview"].N != 1 || bs["backups"].N != 1 || !bs["backups"].Critical || len(bs) != 2 {
		t.Errorf("badges %+v", bs)
	}
}

// A problem whose link opens a connection's dialog (?settings=) still counts
// on the section the dialog sits in, and a Tailscale one on Domains.
func TestBadgesCountTailscaleLinks(t *testing.T) {
	t.Parallel()
	warn := service.SevWarning
	bs := badges([]service.Problem{
		{Severity: warn, Link: ui.Base + "/connectors?settings=c1"},
		{Severity: warn, Link: ui.Base + "/domains"},
	})
	if bs["connectors"].N != 1 || bs["domains"].N != 1 || bs["overview"].N != 2 {
		t.Errorf("badges %+v", bs)
	}
}
