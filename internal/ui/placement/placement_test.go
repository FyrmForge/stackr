package placement_test

import (
	"context"
	"strings"
	"testing"
	"time"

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

// The pin change dialog asks to confirm only when every check passed; a
// failing check lists itself and offers no Confirm.
func TestMoveDialog(t *testing.T) {
	v := ui.MoveView{
		Action: "/acme/shop/prod/-/placement/move", Env: "prod", From: "eu-prod", To: "eu-db",
		Envs:   []ui.MoveLine{{Path: "acme/shop/prod", Detail: "eu-prod to eu-db, 2 volumes, stops about 20 s"}},
		Checks: []ui.CheckLine{{Name: "disk", OK: false, Detail: "needs 9 GB"}},
		Vals:   `{"placement":"eu-db","confirm":"prod"}`,
	}
	body := render(t, ui.Move(v))
	for _, w := range []string{"cannot move to eu-db yet", "needs 9 GB", "Fail", "acme/shop/prod"} {
		if !strings.Contains(body, w) {
			t.Errorf("blocked dialog lacks %q", w)
		}
	}
	if strings.Contains(body, "confirm-dialog") {
		t.Error("a failing check still offers Confirm")
	}
	v.OK, v.Checks = true, nil
	body = render(t, ui.Move(v))
	for _, w := range []string{"confirm-dialog", "Move prod to eu-db?", "stops about 20 s", "/acme/shop/prod/-/placement/move"} {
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

// The Runs on box is one line in a move, with no Save, no Saved. and no poll;
// a viewer who may not change anything gets no button, in any state.
func TestRunsOnBox(t *testing.T) {
	box := func(r ui.Runs, base string) string {
		return render(t, ui.Placement(ui.View{Base: base, Scope: "env", RunsOn: true, Runs: r, Live: "/p", Stream: "/p/live", Note: "", Pin: "x", Nodes: []ui.Option{{ID: "a", Name: "a"}}}))
	}
	for name, tc := range map[string]struct {
		r    ui.Runs
		want string
	}{
		"queued": {ui.Runs{State: "queued", Target: "eu-prod", JobHref: "/j"}, "Moving to eu-prod, waiting to start"},
		"moving": {ui.Runs{State: "moving", Target: "eu-prod", Step: 2, Steps: 5, JobHref: "/j"}, "Moving to eu-prod, step 2 of 5"},
		"back":   {ui.Runs{State: "back", Target: "eu", Step: 2, Steps: 4}, "Moving back to eu, step 2 of 4"},
		"many":   {ui.Runs{State: "many", Target: "eu-prod", Done: 1, Total: 3}, "Moving to eu-prod, 1 of 3 envs done"},
		"failed": {ui.Runs{State: "failed", Target: "eu-prod", Reason: "disk full", Still: "default", Retry: "/r"}, "Could not move to eu-prod: disk full. Still runs on default."},
	} {
		body := box(tc.r, "/p")
		if !strings.Contains(body, tc.want) {
			t.Errorf("%s: lacks %q\n%s", name, tc.want, body)
		}
		part, _, _ := strings.Cut(body, ">Ingress<")
		for _, bad := range []string{">Save<", "Saved.", "every ", ">Change<", `id="runs-on"`, `class="banner"`} {
			if strings.Contains(part, bad) && (name != "failed" || bad != ">Change<") { // failed offers Change
				t.Errorf("%s: has %q", name, bad)
			}
		}
	}
	if b := box(ui.Runs{State: "moving", Target: "x", Step: 1, Steps: 4, JobHref: "/j"}, "/p"); !strings.Contains(b, ">Job log<") {
		t.Error("moving has no Job log link")
	}
	if b := box(ui.Runs{State: "failed", Target: "x", Still: "y", Retry: "/r"}, "/p"); !strings.Contains(b, "Try again") {
		t.Error("an owner has no Try again")
	}
	if b := box(ui.Runs{State: "failed", Target: "x", Still: "y"}, ""); strings.Contains(b, "Try again") {
		t.Error("a viewer has Try again")
	}
	if b := box(ui.Runs{State: "rest", Name: "eu", From: "stack", Inherited: true}, ""); strings.Contains(b, "Change") || !strings.Contains(b, "Inherited from stack") {
		t.Errorf("viewer's rest line:\n%s", b)
	}
}

// Host folder warnings show in the move dialog, one per line, and never block.
func TestMoveDialogWarnings(t *testing.T) {
	v := ui.MoveView{Action: "/m", Env: "prod", From: "a", To: "b", OK: true, Vals: `{}`, Warnings: []string{"/srv/media is not copied.", "/srv/x is not copied."}}
	body := render(t, ui.Move(v))
	if strings.Count(body, "is not copied.") != 2 || !strings.Contains(body, "confirm-dialog") {
		t.Errorf("warnings:\n%s", body)
	}
}

// Under a stack, each env that moves or did not move has a plain line, with
// the log and Try again where they apply, and Try again posts to this box.
func TestRunsOnEnvLines(t *testing.T) {
	r := ui.Runs{State: "many", Target: "eu-prod", Done: 1, Total: 3, Retry: "/s/-/placement/move/retry", Envs: []ui.RunsEnv{
		{Path: "shop/qa", State: "moving", Step: 2, Steps: 5, JobHref: "/j"},
		{Path: "shop/prod", State: "failed", Target: "eu-prod", Reason: "disk full.", Still: "default", EnvID: "e1"},
		{Path: "shop/old", State: "stopped", Reason: "node down", EnvID: "e2", Open: "/o/shop/old/-/placement"},
	}}
	body := render(t, ui.Placement(ui.View{Base: "/s/-/placement", Scope: "stack", RunsOn: true, Runs: r}))
	for _, w := range []string{
		"Moving to eu-prod, 1 of 3 envs done", "shop/qa: step 2 of 5", ">Job log<",
		"shop/prod: could not move to eu-prod: disk full. Still runs on default.", `hx-post="/s/-/placement/move/retry"`, "&#34;env&#34;:&#34;e1&#34;",
		"shop/old: stopped, the data is not copied back: node down.", `href="/o/shop/old/-/placement"`,
	} {
		if !strings.Contains(body, w) {
			t.Errorf("lacks %q\n%s", w, body)
		}
	}
	r.Target = ""
	if body = render(t, ui.Placement(ui.View{Base: "/s/-/placement", Scope: "stack", RunsOn: true, Runs: r})); !strings.Contains(body, "Moving, 1 of 3 envs done") || !strings.Contains(body, "shop/qa to") && strings.Contains(body, "shop/qa: step") == false {
		t.Errorf("mixed targets:\n%s", body)
	}
	if body = render(t, ui.Placement(ui.View{Scope: "stack", RunsOn: true, Runs: r})); strings.Contains(body, "Try again") {
		t.Error("a viewer has Try again in a line")
	}
}

// A stopped env offers Start the old copy with its own confirm: the env slug
// typed, and the time since which changes are lost.
func TestRunsOnStoppedOldCopy(t *testing.T) {
	since := time.Date(2026, 12, 17, 14, 32, 0, 0, time.UTC)
	r := ui.Runs{State: "stopped", Target: "eu-prod", Reason: "node down", Retry: "/r", OldCopy: "/p/move/old-copy", Slug: "prod", Since: since}
	body := render(t, ui.Placement(ui.View{Base: "/p", Scope: "env", RunsOn: true, Runs: r}))
	for _, w := range []string{"Stopped. The move to eu-prod did not finish and the data is not copied back: node down. The newest data is on eu-prod.", "Start the old copy", "Changes made since", "14:32", "are lost", `hx-post="/p/move/old-copy"`, `word="prod"`, "Try again"} {
		if !strings.Contains(body, w) {
			t.Errorf("lacks %q", w)
		}
	}
	r.Newer = []string{"pg-data"}
	if body = render(t, ui.Placement(ui.View{Base: "/p", Scope: "env", RunsOn: true, Runs: r})); !strings.Contains(body, "The newest data is on eu-prod, except pg-data, which came back.") {
		t.Error("the box says the newest data is all on the target although pg-data is back")
	}
	r.Newer = nil
	r.OldCopy = ""
	if body = render(t, ui.Placement(ui.View{Base: "/p", Scope: "env", RunsOn: true, Runs: r})); strings.Contains(body, "Start the old copy") {
		t.Error("a viewer can start the old copy")
	}
}

// An inherited placement with no level behind it says only Inherited.
func TestRunsOnInheritedWording(t *testing.T) {
	for from, want := range map[string]string{"": "Inherited", "org": "Inherited from org"} {
		body := render(t, ui.Placement(ui.View{Base: "/p", Scope: "env", RunsOn: true, Runs: ui.Runs{State: "rest", Name: "eu", Inherited: true, From: from}}))
		if !strings.Contains(body, ">"+want+"<") {
			t.Errorf("from %q: lacks %q", from, want)
		}
	}
}

// The old copy confirm says which volumes already hold the newer data; Try
// again comes first and is the primary button.
func TestRunsOnOldCopyNewer(t *testing.T) {
	r := ui.Runs{State: "stopped", Target: "eu-prod", Retry: "/r", OldCopy: "/oc", Slug: "prod", Newer: []string{"db"}}
	body := render(t, ui.Placement(ui.View{Base: "/p", Scope: "env", RunsOn: true, Runs: r}))
	if !strings.Contains(body, "db already has the newer data, the rest does not.") {
		t.Errorf("no newer line\n%s", body)
	}
	if i, j := strings.Index(body, "Try again"), strings.Index(body, "Start the old copy"); i < 0 || j < 0 || i > j || !strings.Contains(body[:i], "btn-primary") {
		t.Error("Try again is not first and primary")
	}
	if strings.Contains(body, "The old copy stays as it is") {
		t.Error("the confirm still says the old copy stays as it is")
	}
	r.Newer = []string{"db", "cache"}
	if body = render(t, ui.Placement(ui.View{Base: "/p", Scope: "env", RunsOn: true, Runs: r})); !strings.Contains(body, "db, cache already have the newer data, the rest does not.") {
		t.Error("plural newer line")
	}
	r.Newer = nil
	if body = render(t, ui.Placement(ui.View{Base: "/p", Scope: "env", RunsOn: true, Runs: r})); strings.Contains(body, "newer data") {
		t.Error("newer line with nothing newer")
	}
}

// A copy back's progress says the env stays stopped; a forward move says it
// starts again where it was.
func TestProgressCopyBackWording(t *testing.T) {
	v := ui.ProgressView{Env: "prod", State: "running"}
	if b := render(t, ui.Progress(v)); !strings.Contains(b, "If it fails, prod starts again where it was.") {
		t.Errorf("forward move:\n%s", b)
	}
	v.Back = true
	b := render(t, ui.Progress(v))
	if !strings.Contains(b, "prod stays stopped until its data is back.") || strings.Contains(b, "starts again") {
		t.Errorf("copy back:\n%s", b)
	}
}

// A failed move offers Try again and Change; Change opens the picker in
// place, Cancel brings the failed line back. Stuck and stopped have no
// Change, and a stack box keeps its own Change while an env below failed.
func TestRunsOnFailedChange(t *testing.T) {
	r := ui.Runs{State: "failed", Target: "eu-prod", Reason: "disk full", Still: "default", Retry: "/r", Inherit: "Inherit (default)"}
	body := render(t, ui.Placement(ui.View{Base: "/p", Scope: "env", RunsOn: true, Runs: r, Nodes: []ui.Option{{ID: "default", Name: "default"}}}))
	i, j := strings.Index(body, "Try again"), strings.Index(body, ">Change<")
	if i < 0 || j < 0 || i > j || !strings.Contains(body, `hx-get="/p?edit=1"`) {
		t.Errorf("failed has no Try again then Change\n%s", body)
	}
	body = render(t, ui.Placement(ui.View{Base: "/p", Scope: "env", RunsOn: true, Runs: r, Edit: true, Nodes: []ui.Option{{ID: "default", Name: "default"}}}))
	for _, w := range []string{`id="runs-on"`, ">Save<", ">Cancel<", `hx-get="/p?back=1"`} {
		if !strings.Contains(body, w) {
			t.Errorf("picker over a failed move lacks %q", w)
		}
	}
	if strings.Contains(body, "Could not move") {
		t.Error("the failed line shows beside the open picker")
	}
	for _, st := range []string{"stuck", "stopped"} {
		r.State = st
		if b := render(t, ui.Placement(ui.View{Base: "/p", Scope: "env", RunsOn: true, Runs: r})); strings.Contains(b, ">Change<") {
			t.Errorf("%s has Change", st)
		}
	}
	s := ui.Runs{State: "rest", Name: "default", Own: "default", Retry: "/r", Envs: []ui.RunsEnv{{Path: "shop/prod", State: "failed", Target: "eu-prod", Still: "default", EnvID: "e1"}}}
	if b := render(t, ui.Placement(ui.View{Base: "/s/-/placement", Scope: "stack", RunsOn: true, Runs: s})); !strings.Contains(b, ">Change<") || !strings.Contains(b, "shop/prod: could not move") {
		t.Errorf("stack box with a failed env\n%s", b)
	}
}

// A waiting move says so on its live line; no reason says only "Waiting.".
func TestRunsOnWaitingWording(t *testing.T) {
	line := func(w string) string {
		return render(t, ui.Placement(ui.View{Scope: "env", RunsOn: true, Runs: ui.Runs{State: "moving", Target: "eu-prod", Step: 4, Steps: 5, Waiting: w}}))
	}
	if b := line("elevated access for web"); !strings.Contains(b, "Moving to eu-prod, step 4 of 5. Waiting for elevated access for web.") {
		t.Errorf("no reason:\n%s", b)
	}
	if b := line("waiting"); !strings.Contains(b, "step 4 of 5. Waiting.") {
		t.Errorf("no plain waiting:\n%s", b)
	}
	if b := line(""); strings.Contains(b, "Waiting") {
		t.Errorf("a running move waits:\n%s", b)
	}
}

// A move that did not finish says where the env is, or nothing when nobody
// can tell.
func TestStuckSaysWhereItIs(t *testing.T) {
	for _, c := range []struct {
		still      string
		down       bool
		want, lack string
	}{
		{"", false, "did not finish.", "Still runs on"},
		{"default", false, "Still runs on default.", "It is stopped."},
		{"default", true, "It is stopped.", "Still runs on"},
	} {
		r := ui.Runs{State: "stuck", Name: "default", Own: "default", Target: "eu-prod", Still: c.still, Down: c.down, Retry: "/r"}
		b := render(t, ui.Placement(ui.View{Base: "/p", Scope: "env", RunsOn: true, Runs: r}))
		if !strings.Contains(b, c.want) || strings.Contains(b, c.lack) {
			t.Errorf("still %q down %t: want %q, not %q", c.still, c.down, c.want, c.lack)
		}
	}
}
