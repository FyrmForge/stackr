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
