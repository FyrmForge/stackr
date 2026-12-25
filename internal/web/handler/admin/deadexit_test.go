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

// The gone default exit is the selected option, named as gone. Saving the
// form as it stands is refused and leaves the setting as it is.
func TestAdminDeadDefaultExitSelectedAndRefusesSave(t *testing.T) {
	s := webtest.New(t)
	root := s.Session(t, s.User(t, "root@x.test", true))
	h4 := s.Worker(t, "h4", "fp")
	if rec := s.As(t, root, "POST", "/-/admin/nodes/"+h4+"/tags", url.Values{"tag": {"egress"}}); rec.Code != http.StatusOK {
		t.Fatalf("tag h4 = %d\n%s", rec.Code, rec.Body)
	}
	if err := s.Store.Settings.Set(t.Context(), "default_exit", "gone-h4"); err != nil {
		t.Fatal(err)
	}
	forgottenNode(t, s, "gone-h4", "gone-h4")
	body := s.As(t, root, "GET", "/-/admin/traffic", nil).Body.String()
	if !strings.Contains(body, `selected>gone-h4 (gone)</option>`) {
		t.Errorf("gone exit not selected by name:\n%s", body)
	}
	rec := s.As(t, root, "POST", "/-/admin/nodes/default-exit", url.Values{"node": {"gone-h4"}})
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "gone-h4 is gone.") {
		t.Errorf("save unchanged = %d\n%s", rec.Code, rec.Body)
	}
	if id := s.Orch.DefaultExit(t.Context()); id != "gone-h4" {
		t.Errorf("default exit after refused save = %q", id)
	}
}
