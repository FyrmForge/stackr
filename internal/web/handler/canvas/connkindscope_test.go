package canvas_test

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// A server level installed kind is offered at the server level alone: the
// org's picker does not list it and its add route, posted by hand, is 404.
func TestServerKindNotOfferedToOrgs(t *testing.T) {
	file := filepath.Join(t.TempDir(), "manifest.yml")
	b, err := os.ReadFile("../../../service/internal/extmanifest/testdata/connector-manifest.yml")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, b, 0o600); err != nil {
		t.Fatal(err)
	}
	s := webtest.NewWith(t, nil, func(c *service.Config) {
		c.DevConnector = service.DevConnector{Manifest: file, URL: "http://127.0.0.1:1"}
	})
	root := s.Session(t, s.User(t, "root@x.test", true))
	if body := s.As(t, root, "GET", "/-/admin/connectors/new", nil).Body.String(); !strings.Contains(body, "/connectors/new/x-dev") {
		t.Fatalf("the server picker lacks the kind:\n%s", body)
	}
	if rec := s.As(t, root, "GET", "/-/admin/connectors/new/x-dev", nil); rec.Code != http.StatusOK {
		t.Errorf("server form = %d", rec.Code)
	}
	if body := s.Do(t, "GET", "/acme/-/drawer/connectors/new", nil).Body.String(); strings.Contains(body, "x-dev") {
		t.Errorf("the org picker offers a server level kind:\n%s", body)
	}
	for _, method := range []string{"GET", "POST"} {
		if rec := s.Do(t, method, "/acme/-/drawer/connectors/new/x-dev", url.Values{"token": {"t"}}); rec.Code != http.StatusNotFound {
			t.Errorf("org %s of a server level kind = %d, want 404", method, rec.Code)
		}
	}
}
