package connpanel_test

import (
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/web/connpanel"
)

// The "another org" usage row is text, not a link to the front page.
func TestAnotherOrgUsageHasNoLink(t *testing.T) {
	rows := connpanel.Usages([]service.Usage{{Path: "another org"}, {Org: "acme", Level: service.ScopeOrg, ID: "o1", Path: "acme"}})
	if rows[0].Href != "" {
		t.Errorf("href = %q, want none", rows[0].Href)
	}
	if rows[1].Href != "/acme?drawer=org:o1" {
		t.Errorf("href = %q", rows[1].Href)
	}
}
