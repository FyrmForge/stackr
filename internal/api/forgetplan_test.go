package api_test

import (
	"strings"
	"testing"
)

// The forget preview names the apps that lose their internet when a node is
// forgotten: an env whose only exit is that node, inherited from its org.
func TestForgetPlanNamesTheAppsThatLoseInternet(t *testing.T) {
	w := newWorld(t)
	worker := w.env.Worker(t, "exitw", "iss")
	if code, body := w.do(t, w.admin, "PUT", "/admin/nodes/"+worker+"/tags", `{"add":["egress"]}`); code != 200 {
		t.Fatalf("tag egress = %d %s", code, body)
	}
	if code, body := w.do(t, w.admin, "POST", "/admin/placements", `{"name":"exit-place","node":"exitw","orgs":["acme"]}`); code != 201 {
		t.Fatalf("create placement = %d %s", code, body)
	}
	if code, body := w.do(t, w.owner, "PUT", "/orgs/acme/exits", `{"placements":["exit-place"]}`); code != 200 {
		t.Fatalf("org exits = %d %s", code, body)
	}
	path := "/admin/nodes/" + worker + "/forget-plan"
	code, body := w.do(t, w.admin, "GET", path, "")
	if code != 200 || !strings.Contains(body, `"no_internet":["acme/shop/dev"]`) || !strings.Contains(body, `"lost":[]`) || !strings.Contains(body, `"default_exit":false`) {
		t.Errorf("forget plan = %d %s", code, body)
	}
	if code, _ := w.do(t, "", "GET", path, ""); code != 401 {
		t.Errorf("anonymous forget plan = %d, want 401", code)
	}
	if code, _ := w.do(t, w.owner, "GET", path, ""); code != 403 {
		t.Errorf("owner forget plan = %d, want 403", code)
	}
}
