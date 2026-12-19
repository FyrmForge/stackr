package placement_test

import (
	"context"
	"strings"
	"testing"

	"github.com/a-h/templ"

	ui "github.com/FyrmForge/stackr/internal/ui/placement"
)

func render(t *testing.T, c templ.Component) string {
	t.Helper()
	var sb strings.Builder
	if err := c.Render(context.Background(), &sb); err != nil {
		t.Fatal(err)
	}
	return sb.String()
}

func TestCancelledMoveProgressShowsOneNeutralResult(t *testing.T) {
	v := ui.ProgressView{
		Env: "prod", To: "eu-db", BackupMove: true, State: "rolled_back", Cancelled: true,
		Error: "The move stopped before changing the source. Review the plan before trying again.",
		Steps: []ui.StepView{{Label: "Stop the source", State: "waiting"}},
	}
	for _, progress := range []templ.Component{ui.Progress(v), ui.ProgressBody(v)} {
		body := render(t, progress)
		if strings.Count(body, "Move cancelled. The source is unchanged.") != 1 ||
			!strings.Contains(body, `class="banner" role="status"`) ||
			strings.Contains(body, "banner-danger") || strings.Contains(body, v.Error) || strings.Contains(body, "waiting") {
			t.Fatalf("cancellation was shown as a failure: %s", body)
		}
	}
	v.Cancelled = false
	body := render(t, ui.ProgressBody(v))
	if strings.Count(body, v.Error) != 1 || !strings.Contains(body, `class="banner banner-danger" role="alert"`) {
		t.Fatalf("a real failure was not shown: %s", body)
	}
}

func TestReleaseRepairProgressAndReview(t *testing.T) {
	progress := ui.ProgressView{State: "needs_attention", Repair: "/move/repair-review?move_id=m1"}
	body := render(t, ui.ProgressBody(progress))
	if !strings.Contains(body, `hx-get="/move/repair-review?move_id=m1"`) || !strings.Contains(body, "Review release repair") || !strings.Contains(body, "min-h-11") {
		t.Fatalf("eligible repair lacks a review action: %s", body)
	}
	progress.Repair, progress.RecoveryReason = "", "The move has no saved repair review."
	body = render(t, ui.ProgressBody(progress))
	if strings.Contains(body, "Review release repair") || !strings.Contains(body, progress.RecoveryReason) {
		t.Fatalf("ineligible repair is not explained: %s", body)
	}
	progress.RecoveryReason, progress.State, progress.Repairing = "", "starting", true
	body = render(t, ui.ProgressBody(progress))
	if strings.Contains(body, "Review release repair") || !strings.Contains(body, "Repairing the approved release. Deployment jobs remain paused.") {
		t.Fatalf("running repair is not shown: %s", body)
	}
	view := ui.MoveRepairView{
		Action: "/move/recover", Target: "far", Release: "17", ReviewURL: "/move/repair-review?move_id=m1",
		Values: `{"review":"reviewed","confirmed":"true"}`,
		Tiles:  []ui.MoveRepairTile{{Tile: "web", Replicas: "1, 3"}},
	}
	body = render(t, ui.MoveRepairReview(view))
	for _, want := range []string{"Repair release 17?", "far", "web", "Replicas 1, 3", "keeps the source copy and backups", `hx-post="/move/recover"`, "reviewed"} {
		if !strings.Contains(body, want) {
			t.Errorf("repair review lacks %q", want)
		}
	}
}

// The pin change dialog asks to confirm only when every check passed; a
// failing check lists itself and offers no Confirm.
func TestMoveDialog(t *testing.T) {
	v := ui.MoveView{
		Action: "/acme/shop/prod/-/placement/move", Env: "prod", From: "eu-prod", To: "eu-db",
		Envs:     []ui.MoveLine{{Path: "acme/shop/prod", Detail: "2 volumes"}},
		Checks:   []ui.CheckLine{{Name: "tags", OK: true}, {Name: "disk", OK: false, Detail: "needs 9 GB"}},
		Downtime: "20 s", Vals: `{"placement":"eu-db","confirm":"prod"}`,
	}
	body := render(t, ui.Move(v))
	for _, w := range []string{"cannot move to eu-db yet", "needs 9 GB", "Fail", "Pass", "acme/shop/prod"} {
		if !strings.Contains(body, w) {
			t.Errorf("blocked dialog lacks %q", w)
		}
	}
	if strings.Contains(body, "confirm-dialog") {
		t.Error("a failing check still offers Confirm")
	}
	v.OK, v.Checks[1].OK = true, true
	body = render(t, ui.Move(v))
	for _, w := range []string{"confirm-dialog", "Move prod to eu-db?", "Stops for 20 s", "/acme/shop/prod/-/placement/move"} {
		if !strings.Contains(body, w) {
			t.Errorf("confirm dialog lacks %q", w)
		}
	}
}

// The org list names placements, never nodes.
func TestOffers(t *testing.T) {
	body := render(t, ui.Placement(ui.View{Scope: "org", RunsOn: true, Offers: []ui.Offer{
		{Name: "eu-prod", Tags: "ingress", Public: true, Usable: true},
		{Name: "eu-db", Tags: "storage", Why: "offline"},
	}}))
	for _, w := range []string{"eu-prod", "ingress", "eu-db", "offline", "Usable"} {
		if !strings.Contains(body, w) {
			t.Errorf("list lacks %q", w)
		}
	}
}

// An idle move's dialog asks for no typed word.
func TestMoveDialogIdleTypesNothing(t *testing.T) {
	v := ui.MoveView{Action: "/m", Env: "prod", From: "a", To: "b", OK: true, Idle: true, Vals: `{}`}
	if body := render(t, ui.Move(v)); strings.Contains(body, "to confirm") {
		t.Error("an idle move asks for a typed word")
	}
	v.Idle = false
	if body := render(t, ui.Move(v)); !strings.Contains(body, "to confirm") {
		t.Error("a busy move lost its typed word")
	}
}

// The DNS list gives each hand-managed record a copy button, lists managed
// hosts apart with a ticked repoint, and offers Check again.
func TestDNSList(t *testing.T) {
	body := render(t, ui.DNS(ui.DNSView{
		Hand:        []ui.DNSHost{{Host: "shop.example.com", Rows: []ui.DNSRow{{Type: "A", Name: "shop.example.com", Value: "198.51.100.2"}}, Now: "198.51.100.1"}},
		Managed:     []ui.DNSHost{{Host: "app.acme.dev", Old: "198.51.100.1", New: "198.51.100.2", OK: true}},
		Connectors:  "Namecheap",
		CheckAction: "/acme/-/placement/dnscheck", CheckVals: `{}`,
	}))
	for _, w := range []string{`data-copy="198.51.100.2"`, "Repointed for you", "198.51.100.1 to 198.51.100.2", "Let Namecheap repoint these", `name="repoint"`, "checked", "Check again", "Matches"} {
		if !strings.Contains(body, w) {
			t.Errorf("dns list lacks %q", w)
		}
	}
}

// Hosts onto a node with no public IP are listed apart with the note: no
// repoint, no record rows, no repoint tick.
func TestDNSListHeldHosts(t *testing.T) {
	body := render(t, ui.DNS(ui.DNSView{
		Held: []ui.DNSHost{{Host: "shop.example.com", Note: "Node h4 has no public IP address; records are left as they are"}},
	}))
	for _, w := range []string{"Left as they are", "shop.example.com", "Node h4 has no public IP address"} {
		if !strings.Contains(body, w) {
			t.Errorf("dns list lacks %q", w)
		}
	}
	for _, w := range []string{"Repointed for you", "Point these hosts here", `name="repoint"`} {
		if strings.Contains(body, w) {
			t.Errorf("dns list has %q for a held host", w)
		}
	}
}

// What a level sets itself is changed: a pin (never an env's, which always
// has one), an ingress, its own exits; the tab marks that section's field.
func TestChanged(t *testing.T) {
	for _, c := range []struct {
		scope, pin, ingress string
		inherited           bool
		rungs               int
		want                bool
	}{
		{"stack", "", "", true, 1, false},
		{"stack", "eu", "", true, 0, true},
		{"env", "eu", "", true, 0, false},
		{"env", "eu", "h4", true, 0, true},
		{"tile", "", "", false, 2, true},
	} {
		if got := ui.Changed(c.scope, c.pin, c.ingress, c.inherited, c.rungs); got != c.want {
			t.Errorf("%+v = %v", c, got)
		}
	}
	body := render(t, ui.Placement(ui.View{Scope: "env", RunsOn: true, Pin: "p1", Ingress: "p2", Inherited: true}))
	if strings.Count(body, "data-field data-changed") != 1 || !strings.Contains(body, `data-field data-changed><form hx-target="#placement" hx-swap="outerHTML" class="flex flex-wrap items-center gap-2"><label for="ingress-node"`) {
		t.Errorf("only the env's ingress pick should be marked:\n%s", body)
	}
}
