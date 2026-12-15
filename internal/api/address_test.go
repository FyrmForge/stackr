package api_test

import (
	"strings"
	"testing"
)

// The address verbs are server admin only, like the node public IP route.
func TestAddressAPI(t *testing.T) {
	w := newWorld(t)
	for _, p := range []struct{ method, path string }{
		{"GET", "/admin/address-changes"},
		{"POST", "/admin/address-changes/x/move-now"},
		{"POST", "/admin/address-changes/x/dismiss"},
		{"GET", "/admin/nodes/x/address-plan"},
		{"POST", "/admin/nodes/x/keep-address"},
	} {
		if code, _ := w.do(t, "", p.method, p.path, ""); code != 401 {
			t.Errorf("%s %s anonymous = %d, want 401", p.method, p.path, code)
		}
		if code, body := w.do(t, w.owner, p.method, p.path, ""); code != 403 || strings.Contains(body, "203.") {
			t.Errorf("%s %s owner = %d %s, want 403", p.method, p.path, code, body)
		}
	}
	if code, body := w.do(t, w.admin, "GET", "/admin/address-changes", ""); code != 200 || strings.TrimSpace(body) != "[]" {
		t.Errorf("list = %d %s, want an empty list", code, body)
	}
	for _, p := range []struct{ method, path string }{
		{"POST", "/admin/address-changes/nope/move-now"},
		{"POST", "/admin/address-changes/nope/dismiss"},
		{"GET", "/admin/nodes/nope/address-plan"},
		{"POST", "/admin/nodes/nope/keep-address"},
	} {
		if code, _ := w.do(t, w.admin, p.method, p.path, ""); code != 404 {
			t.Errorf("%s %s admin = %d, want 404", p.method, p.path, code)
		}
	}
}
