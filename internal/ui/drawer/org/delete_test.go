package org

import (
	"net/url"
	"strings"
	"testing"

	c "github.com/FyrmForge/stackr/internal/ui/components"
)

// A refused org delete (the last org, say) shows its reason in the open
// Delete row, outside the closed dialog.
func TestRefusedDeleteShowsReason(t *testing.T) {
	const msg = "The last organization cannot be deleted."
	ctx := c.WithRefused(t.Context(), &c.Refused{Row: "delete", Msg: msg})
	ctx = c.WithPosted(ctx, "/acme/-/drawer/delete")
	var b strings.Builder
	v := SettingsView{Name: "acme", Slug: "acme", Rename: "/acme/-/drawer/rename",
		Delete: c.ConfirmView{Button: "Delete org", Title: "Delete acme?", Word: "acme", Kept: []string{"x"}, Action: "/acme/-/drawer/delete", Target: "#drawer-root"}}
	if err := Settings(v).Render(ctx, &b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	i := strings.Index(out, msg)
	if i < 0 {
		t.Fatalf("no reason in\n%s", out)
	}
	if strings.Count(out[:i], "<dialog") != strings.Count(out[:i], "</dialog>") {
		t.Errorf("the reason sits inside the closed dialog\n%s", out[i-300:i+100])
	}
	if !strings.Contains(out, `data-acc="delete" open`) {
		t.Errorf("the Delete row is not open\n%s", out)
	}
}

// The only org on the server says up front that it cannot be deleted, with
// no button that would be refused.
func TestLastOrgSaysItCannotBeDeleted(t *testing.T) {
	var b strings.Builder
	v := SettingsView{Name: "acme", Slug: "acme", Rename: "/acme/-/drawer/rename", Last: true,
		Delete: c.ConfirmView{Button: "Delete org", Title: "Delete acme?", Word: "acme", Kept: []string{"x"}, Action: "/d"}}
	if err := Settings(v).Render(t.Context(), &b); err != nil {
		t.Fatal(err)
	}
	if out := b.String(); !strings.Contains(out, "The last organization cannot be deleted.") || strings.Contains(out, "<confirm-dialog") {
		t.Errorf("last org delete\n%s", out)
	}
}

// A domain rename that asks keeps the host typed in the row it came from,
// and only there: Cancel does not empty it.
func TestDomainRenameAskKeepsTheTypedHost(t *testing.T) {
	ask := &c.AskView{Action: "/o/d/1/rename", Lines: []string{"x.dev becomes public"}, Act: "Make public", Code: "abc"}
	ctx := c.WithRefused(t.Context(), &c.Refused{Msg: "x", Vals: url.Values{"host": {"new.dev"}}, Ask: ask})
	var b strings.Builder
	err := Domains(DomainsView{Rows: []DomainRow{
		{Host: "a.dev", Level: "org", Rename: "/o/d/1/rename"},
		{Host: "b.dev", Level: "org", Rename: "/o/d/2/rename"},
	}}).Render(ctx, &b)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(b.String(), `value="new.dev"`); n != 1 || !strings.Contains(b.String(), `id="rename-a.dev" name="host" type="text" required placeholder="new host" value="new.dev"`) {
		t.Errorf("typed host kept %d times, want once in the first row:\n%s", n, b.String())
	}
}

// A tier rename that asks redraws the tier's Defaults form with the stored
// picks: saving it after Cancel must not empty them.
func TestTierRenameAskKeepsTheStoredDefaults(t *testing.T) {
	var b strings.Builder
	err := Tiers(TiersView{Base: "/o/tiers", CanPin: true, Places: []PlaceOpt{{Value: "eu", Label: "eu"}}, Rows: []TierRow{{
		Slug: "live", Set: "tailscale", Pin: "eu", Locked: true,
		Choices: []Opt{{Value: "tailscale", Label: "Tailscale"}},
		Typed:   &TierTyped{Name: "prod"},
	}}}).Render(t.Context(), &b)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`value="tailscale" selected`, `value="eu" selected`, `name="locked" value="1" checked`, `value="prod"`} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %s in\n%s", want, b.String())
		}
	}
}
