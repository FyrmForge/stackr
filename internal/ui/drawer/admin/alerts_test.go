package admin

import (
	"strings"
	"testing"
)

// The heartbeat URL is a secret: its form posts natively as well as through
// htmx, so a script-less submit does not put the URL in the address bar.
func TestHeartbeatFormPostsNatively(t *testing.T) {
	var b strings.Builder
	if err := Alerts(AlertsView{HeartbeatSave: "/hb"}).Render(t.Context(), &b); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), ` method="post" action="/hb"`) {
		t.Errorf("heartbeat form without a native post: %s", b.String())
	}
}

// A package URL can be a signed download link.
func TestRecipeFormPostsNatively(t *testing.T) {
	var b strings.Builder
	if err := recipeForm(RecipeForm{Action: "/ext"}, "Save", false).Render(t.Context(), &b); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), ` method="post" action="/ext"`) {
		t.Errorf("recipe form without a native post: %s", b.String())
	}
}
