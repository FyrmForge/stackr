package admin_test

import (
	"net/http"
	"net/url"
	"testing"
)

func TestAdminLegacyTailscaleRemovalRequiresLifecycle(t *testing.T) {
	s, do, base := tsModal(t)
	ctx := t.Context()
	for _, path := range []string{base + "/delete", base + "/tailscale/force", "/-/admin/connectors/tailscale/uninstall"} {
		code, body := do("POST", path, url.Values{"row": {"1"}})
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("%s = %d %s", path, code, body)
		}
		tsHas(t, body, "lifecycle removal review")
	}
	if rows, err := s.Store.ConnectorInstalls.ListAll(ctx); err != nil || len(rows) != 1 {
		t.Fatalf("legacy endpoint changed installs: %v %v", rows, err)
	}
}
