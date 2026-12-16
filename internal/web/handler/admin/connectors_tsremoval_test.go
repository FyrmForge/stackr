package admin_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// A removal whose cleanup failed shows the error on its row with Retry and a
// confirmed Force uninstall; Force ends the removal, install and all, and the
// row goes with the answer.
func TestAdminTailscaleRemovalRowRetryForce(t *testing.T) {
	s, do, base := tsModal(t)
	ctx := context.Background()
	raw, _, err := s.Store.Settings.Get(ctx, "tailscale.binding")
	if err != nil {
		t.Fatal(err)
	}
	var b map[string]any
	if err := json.Unmarshal([]byte(raw), &b); err != nil {
		t.Fatal(err)
	}
	b["state"], b["cleanup_error"], b["detached"] = "removing", "boom.", true
	patched, _ := json.Marshal(b)
	if err := s.Store.Settings.Set(ctx, "tailscale.binding", string(patched)); err != nil {
		t.Fatal(err)
	}
	_, list := do("GET", "/-/admin/connectors", nil)
	tsHas(t, list, "Not removed", "The cleanup failed: boom.", `hx-post="`+base+`/tailscale/retry"`, ">Retry</button>",
		`hx-post="`+base+`/tailscale/force"`, "Force uninstall", `hx-target="closest li"`,
		"stackr removes the split DNS entries it can reach. Delete the device in Tailscale yourself.")
	tsLacks(t, list, "It skips the cleanup")

	code, body := do("POST", base+"/tailscale/force", url.Values{"row": {"1"}})
	if code != http.StatusOK || body != "" {
		t.Fatalf("force: %d %q", code, body)
	}
	_, list = do("GET", "/-/admin/connectors", nil)
	tsLacks(t, list, "Removing", "Force uninstall")
	if rows, _ := s.Store.ConnectorInstalls.ListAll(ctx); len(rows) != 0 {
		t.Fatalf("the install stayed: %d", len(rows))
	}
	if code, body := do("POST", base+"/tailscale/retry", url.Values{"row": {"1"}}); code != http.StatusOK || !strings.Contains(body, "already removed") {
		t.Fatalf("retry of nothing = %d", code)
	}
}

// Remove on the connection answers at once, whatever the connector's cleanup
// takes: the list says Removing and working from then on (held by the server,
// so also after a reload), and a second Remove is refused.
func TestAdminTailscaleRemoveAnswersAtOnce(t *testing.T) {
	_, do, base := tsModal(t)
	code, body := do("POST", base+"/delete", url.Values{})
	if code != http.StatusOK {
		t.Fatalf("remove: %d %s", code, body)
	}
	tsHas(t, body, "Removing Tailscale.", "Removing. This can take a minute.")
	for range 2 { // and again on a reload
		_, list := do("GET", "/-/admin/connectors", nil)
		tsHas(t, list, "Removing. This can take a minute.")
		tsLacks(t, list, ">Remove</button>")
	}
	if code, body := do("POST", base+"/delete", url.Values{}); code != http.StatusUnprocessableEntity {
		t.Fatalf("second remove: %d %s", code, body)
	}
}

// Retry of a connection that is not being removed is refused on its row.
func TestAdminTailscaleRetryNotRemoving(t *testing.T) {
	_, do, base := tsModal(t)
	code, body := do("POST", base+"/tailscale/retry", url.Values{"row": {"1"}})
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("retry: %d %s", code, body)
	}
	tsHas(t, body, "Tailscale is not being removed.")
}

// While the old Tailscale is still being removed the add dialog says why it cannot be picked and
// draws itself again when the list changes; once the removal is over it can be picked.
func TestAdminTailscalePickWaitsForRemoval(t *testing.T) {
	s, do, base := tsModal(t)
	ctx := context.Background()
	raw, _, err := s.Store.Settings.Get(ctx, "tailscale.binding")
	if err != nil {
		t.Fatal(err)
	}
	var b map[string]any
	if err := json.Unmarshal([]byte(raw), &b); err != nil {
		t.Fatal(err)
	}
	b["state"], b["cleanup_error"], b["detached"] = "removing", "boom.", true
	patched, _ := json.Marshal(b)
	if err := s.Store.Settings.Set(ctx, "tailscale.binding", string(patched)); err != nil {
		t.Fatal(err)
	}
	_, picker := do("GET", "/-/admin/connectors/new", nil)
	tsHas(t, picker, "Being removed. You can add it when that is done.", "disabled",
		`sse-connect="/-/admin/connectors/live?was=`, `hx-get="/-/admin/connectors/new?pick=1"`, `hx-trigger="sse:connectors"`)
	tsLacks(t, picker, `hx-post="/-/admin/connectors/tailscale"`)
	do("POST", base+"/tailscale/force", url.Values{"row": {"1"}})
	_, picker = do("GET", "/-/admin/connectors/new?pick=1", nil)
	tsHas(t, picker, `hx-post="/-/admin/connectors/tailscale"`)
	tsLacks(t, picker, "Being removed", "sse-connect")
}
