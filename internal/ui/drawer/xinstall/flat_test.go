package xinstall

import (
	"strings"
	"testing"

	c "github.com/FyrmForge/stackr/internal/ui/components"
	"github.com/FyrmForge/stackr/internal/ui/uitest"
)

// The Settings tab holds its sections flat, with no bordered box inside
// another, and the danger zone says why Remove is not offered.
func TestSettingsSectionsAreFlat(t *testing.T) {
	var b strings.Builder
	v := SettingsView{Base: "/x", Label: "DNS", Node: "ctrl", NodeID: "n1", Nodes: []NodeChoice{{ID: "n1", Name: "ctrl"}},
		Memory: "64", CPU: "0.25", Perms: []Perm{{Name: "a.b", Words: "Do a thing", Reason: "Why."}}, Hosts: []Host{{Host: "h.example", Reason: "r"}}, Connections: 2}
	_ = Settings(v).Render(t.Context(), &b)
	if !strings.Contains(b.String(), "Remove its 2 connections first.") || strings.Contains(b.String(), "Remove connector") {
		t.Fatalf("remove with connections:\n%s", b.String())
	}
	v.Connections, v.Remove = 0, &c.ConfirmView{Button: "Remove connector", Title: "Remove?", Action: "/x/remove"}
	b.Reset()
	_ = Settings(v).Render(t.Context(), &b)
	uitest.NoPanelInCard(t, b.String())
	if !strings.Contains(b.String(), "Remove connector") {
		t.Fatal("no remove button")
	}
}

// The Headscale records file shows with its Applied button until it is
// acked; the panel keeps no bordered box inside another.
func TestTailscalePanel(t *testing.T) {
	render := func(applied bool) string {
		var b strings.Builder
		s := StatusView{Word: "running", TS: &TSView{Mode: "headscale", Phase: "joined", Joined: true, TailnetIP: "100.64.0.1",
			Snippet: "rules", ApplyURL: "/x/headscale-applied",
			Records: &TSRecords{File: "[]", Hash: "abc", Check: "tailscale dns query a.example", Applied: applied}}}
		_ = LiveStatus(s).Render(t.Context(), &b)
		return b.String()
	}
	body := render(false)
	for _, w := range []string{"Headscale", `value="abc"`, ">Applied</button>", "tailscale dns query a.example", "Waiting for you"} {
		if !strings.Contains(body, w) {
			t.Errorf("lacks %q", w)
		}
	}
	if strings.Contains(body, "DNS write covers the whole tailnet.") {
		t.Error("the Tailscale only warning shows in Headscale mode")
	}
	if body = render(true); strings.Contains(body, ">Applied</button>") || !strings.Contains(body, "Applied") {
		t.Errorf("applied state:\n%s", body)
	}
}
