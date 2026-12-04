package api_test

import (
	"strings"
	"testing"
)

// The install routes: an owner has the org's, an admin the server's, nobody
// the other's; nothing is stored by a plan that fails; an id that is not an
// install of the level is 404 and the body never has to carry a secret.
func TestConnectorInstallRoutes(t *testing.T) {
	w := newWorld(t)
	for _, c := range []struct {
		key, method, path, body string
		want                    int
	}{
		{w.owner, "GET", "/orgs/acme/connector-installs", "", 200},
		{w.owner, "GET", "/orgs/acme/connector-installs/nodes", "", 200},
		{w.admin, "GET", "/admin/connector-installs", "", 200},
		{w.admin, "GET", "/admin/connector-installs/nodes", "", 200},
		{w.owner, "GET", "/admin/connector-installs", "", 403},
		{w.stranger, "GET", "/orgs/acme/connector-installs", "", 404},
		{w.owner, "POST", "/orgs/acme/connector-installs/plan", `{"image":"not an image"}`, 400},
		{w.owner, "POST", "/orgs/acme/connector-installs/plan", `{"image":"x","extra":1}`, 400},
		{w.owner, "POST", "/orgs/acme/connector-installs", `{"image":"ghcr.io/acme/dns:1","digest":"","approved":[]}`, 400},
		{w.admin, "POST", "/admin/connector-installs", `{"image":"ghcr.io/acme/dns:1","digest":"nope","approved":[]}`, 400},
		{w.owner, "GET", "/orgs/acme/connector-installs/x", "", 404},
		{w.admin, "GET", "/admin/connector-installs/x", "", 404},
		{w.owner, "DELETE", "/orgs/acme/connector-installs/x", "", 404},
		{w.owner, "PUT", "/orgs/acme/connector-installs/x/limits", `{"memory_mb":64,"cpu":0.5}`, 404},
		{w.owner, "PUT", "/orgs/acme/connector-installs/x/node", `{"node_id":"n"}`, 404},
	} {
		if code, out := w.do(t, c.key, c.method, c.path, c.body); code != c.want {
			t.Errorf("%s %s = %d %s, want %d", c.method, c.path, code, out, c.want)
		}
	}
	if _, out := w.do(t, w.owner, "GET", "/orgs/acme/connector-installs", ""); strings.TrimSpace(out) != "[]" {
		t.Errorf("an org with no installs lists %q, want []", out)
	}
	_, out := w.do(t, w.owner, "POST", "/orgs/acme/connector-installs/plan", `{"image":"not an image","password":"hunter2"}`)
	if strings.Contains(out, "hunter2") {
		t.Errorf("an error echoes the registry password: %s", out)
	}
}
