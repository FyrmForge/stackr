package admin_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// A default exit whose server is gone shows on the traffic tab by name, and
// Clear empties it through the existing default exit route.
func TestAdminDeadDefaultExitClears(t *testing.T) {
	s := webtest.New(t)
	root := s.Session(t, s.User(t, "root@x.test", true))
	h4 := s.Worker(t, "h4", "fp")
	if rec := s.As(t, root, "POST", "/-/admin/nodes/"+h4+"/tags", url.Values{"tag": {"egress"}}); rec.Code != http.StatusOK {
		t.Fatalf("tag h4 = %d\n%s", rec.Code, rec.Body)
	}
	if rec := s.As(t, root, "POST", "/-/admin/nodes/default-exit", url.Values{"node": {h4}}); rec.Code != http.StatusOK {
		t.Fatalf("default exit = %d\n%s", rec.Code, rec.Body)
	}
	// the server goes away while the setting still names it
	if err := s.Store.Settings.Set(t.Context(), "default_exit", "gone-h4"); err != nil {
		t.Fatal(err)
	}
	rec := s.As(t, root, "GET", "/-/admin/traffic", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "gone-h4 is gone.") || !strings.Contains(rec.Body.String(), ">Clear<") {
		t.Fatalf("traffic = %d\n%s", rec.Code, rec.Body)
	}
	if rec := s.As(t, root, "POST", "/-/admin/nodes/default-exit", url.Values{"node": {""}}); rec.Code != http.StatusOK {
		t.Fatalf("clear = %d\n%s", rec.Code, rec.Body)
	}
	if id := s.Orch.DefaultExit(t.Context()); id != "" {
		t.Errorf("default exit after clear = %q", id)
	}
}
