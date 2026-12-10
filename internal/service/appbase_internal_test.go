package service

import (
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
)

// A connection made after the panel moved registers the new host with its
// provider (the manifest's hook and setup_url, the webhook sync): the
// panel_domain setting swaps BaseURL's host, keeping scheme and port.
func TestAppBaseFollowsPanelHost(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ base, panel, want string }{
		{"https://old.example.com", "new.example.com", "https://new.example.com"},
		{"https://old.example.com:8443/", "new.example.com", "https://new.example.com:8443"},
		{"https://old.example.com/", "", "https://old.example.com"},
	} {
		if got := withHost(c.base, c.panel); got != c.want {
			t.Errorf("%s + %q = %s, want %s", c.base, c.panel, got, c.want)
		}
	}
}

// Turning account mail off while the provider is down must not need the
// provider: only a switch-off with every other field unchanged skips the
// live check.
func TestSwitchedOff(t *testing.T) {
	t.Parallel()
	fs := []connectors.Field{{Name: "host"}, {Name: "account_mail"}}
	cur := map[string]string{"host": "a", "account_mail": "true"}
	for _, c := range []struct {
		vals map[string]string
		want bool
	}{
		{map[string]string{"host": "a", "account_mail": "false"}, true},
		{map[string]string{"host": "b", "account_mail": "false"}, false},
		{map[string]string{"host": "a", "account_mail": "true"}, false},
	} {
		if got := switchedOff(fs, cur, c.vals); got != c.want {
			t.Errorf("%v = %v, want %v", c.vals, got, c.want)
		}
	}
}
