package api_test

import (
	"encoding/json"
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

// The public-ip body takes an optional address_mode: without it an address is
// Fixed and "" clears it; with it the node goes Automatic or Off.
func TestNodePublicIPBodyMode(t *testing.T) {
	w := newWorld(t)
	_, body := w.do(t, w.admin, "GET", "/nodes", "")
	var ns []struct{ Name string }
	if err := json.Unmarshal([]byte(body), &ns); err != nil || len(ns) != 1 {
		t.Fatalf("nodes = %s (%v)", body, err)
	}
	path := "/admin/nodes/" + ns[0].Name + "/public-ip"
	for _, c := range []struct {
		body, mode string
		watched    bool
		code       int
	}{
		{`{"public_ip":"203.0.113.9"}`, "fixed", true, 200},
		{`{"public_ip":""}`, "automatic", true, 200},
		{`{"public_ip":"","address_mode":"off"}`, "off", false, 200},
		{`{"public_ip":"203.0.113.9","address_mode":"fixed"}`, "fixed", false, 200},
		{`{"public_ip":"","address_mode":"automatic"}`, "automatic", true, 200},
		{`{"address_mode":"sometimes"}`, "", false, 400},
		{`{"public_ip":"203.0.113.9","address_mode":"off"}`, "", false, 400},
	} {
		code, out := w.do(t, w.admin, "PUT", path, c.body)
		if code != c.code {
			t.Errorf("%s = %d %s, want %d", c.body, code, out, c.code)
			continue
		}
		if code != 200 {
			continue
		}
		var n struct {
			Mode    string `json:"address_mode"`
			Watched bool   `json:"address_watched"`
		}
		if err := json.Unmarshal([]byte(out), &n); err != nil || n.Mode != c.mode || n.Watched != c.watched {
			t.Errorf("%s: mode %q watched %v (%v), want %q %v", c.body, n.Mode, n.Watched, err, c.mode, c.watched)
		}
	}
}
