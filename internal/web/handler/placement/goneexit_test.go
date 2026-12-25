package placement_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/service"
)

// An exit whose node was forgotten is named as gone on the org's Placement tab.
func TestOrgExitOfForgottenNodeIsGone(t *testing.T) {
	b := newBrowser(t, "owner")
	ctx := t.Context()
	adm := &service.Principal{Access: authz.User{ID: "a", Active: true, Admin: true}}
	h4 := b.env.Worker(t, "h4", "issuer")
	if err := b.env.Orch.SaveNodeTags(ctx, adm, h4, []string{"egress"}, nil); err != nil {
		t.Fatal(err)
	}
	_, err := b.env.Orch.CreatePlacement(ctx, adm, service.PlacementSpec{Name: "h4", Node: "h4", OpenToAll: true})
	if err != nil {
		t.Fatal(err)
	}
	if rec := b.do(t, "POST", "/acme/-/placement/exits/add", url.Values{"placement": {"h4"}}); rec.Code != http.StatusOK {
		t.Fatalf("add exit = %d\n%s", rec.Code, rec.Body)
	}
	if _, err := b.env.Orch.ForgetNodeRef(ctx, adm, h4); err != nil {
		t.Fatal(err)
	}
	var body string
	for range 500 { // the forget is a job: the node goes when it ends
		body = b.do(t, "GET", "/acme/-/placement", nil).Body.String()
		if strings.Contains(body, ">h4 (gone)</span>") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("forgotten exit not named as gone:\n%s", body)
}
