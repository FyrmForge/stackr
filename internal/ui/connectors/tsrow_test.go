package connectors

import (
	"context"
	"io"
	"strings"
	"testing"

	c "github.com/FyrmForge/stackr/internal/ui/components"
)

// A job held on the server draws its status line and no form; a failed cleanup
// draws Retry, a confirmed Force and the error.
func TestRowBusyRetryForce(t *testing.T) {
	render := func(r Row) string {
		var b strings.Builder
		if err := RowItem(r).Render(t.Context(), &b); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	busy := render(Row{ID: "x", Kind: "Tailscale", Idle: "Joining", Busy: "Joining your tailnet."})
	for _, want := range []string{"Joining your tailnet.", `role="status"`} {
		if !strings.Contains(busy, want) {
			t.Errorf("busy row lacks %q:\n%s", want, busy)
		}
	}
	if strings.Contains(busy, "Retry") {
		t.Errorf("busy row offers a retry:\n%s", busy)
	}
	failed := render(Row{ID: "x", Kind: "Tailscale", Idle: "Removing", UpdateErr: "The cleanup failed: boom.", Retry: "/r",
		Force: c.ConfirmView{Button: "Force uninstall", Title: "Force?", Action: "/f", Target: "closest li"}})
	for _, want := range []string{`hx-post="/r"`, ">Retry</button>", `hx-post="/f"`, "Force uninstall", "The cleanup failed: boom."} {
		if !strings.Contains(failed, want) {
			t.Errorf("failed row lacks %q:\n%s", want, failed)
		}
	}
}

// A connection that is being joined shows no form, so a reload cannot send a
// second Connect.
func TestSetupJoiningHasNoForm(t *testing.T) {
	out := renderSetup(t, SetupView{Post: "/p", Total: 1, Connect: "Connect", Joining: true,
		Steps: []Step{{Title: "Connect", Fields: []Field{{FieldView: c.FieldView{Name: "tag", Label: "Tag"}}}}}})
	if !strings.Contains(out, "Joining your tailnet") || strings.Contains(out, "<form") || strings.Contains(out, `type="submit"`) {
		t.Fatalf("joining view:\n%s", out)
	}
}

// The Joining dialog redraws itself when the list stream says something changed.
func TestSetupJoiningLive(t *testing.T) {
	out := renderSetup(t, SetupView{Total: 1, Joining: true, JoiningLive: Live{Stream: "/s/live", Reload: "/s/tailscale"}})
	// data-poll-retry asks again after a dropped connection, else the dialog stays on Joining
	for _, want := range []string{`sse-connect="/s/live"`, `hx-get="/s/tailscale"`, `hx-trigger="sse:connectors"`, `data-poll-retry="sse:connectors"`} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
}

func renderComp(t *testing.T, c interface {
	Render(ctx context.Context, w io.Writer) error
}) string {
	t.Helper()
	var b strings.Builder
	if err := c.Render(t.Context(), &b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// The title of a Tailscale row is the connection's name with the kind as a
// small label, and a row with nothing under its title draws no empty button line.
func TestRowTitleNameAndNoEmptyBar(t *testing.T) {
	out := renderComp(t, RowItem(Row{ID: "x", Kind: "Home Headscale", KindLabel: "Tailscale", Name: "box, 100.64.0.1", Settings: "/s"}))
	if !strings.Contains(out, "Home Headscale") || !strings.Contains(out, `text-xs font-normal text-rw-faint">Tailscale</span>`) {
		t.Errorf("title:\n%s", out)
	}
	if bare := renderComp(t, RowItem(Row{ID: "x", Kind: "Tailscale", Idle: "Setup not finished"})); strings.Contains(bare, `<div class="flex flex-wrap items-center gap-2">`) {
		t.Errorf("an empty button line:\n%s", bare)
	}
}

// The Headscale records are in the dialog's lines with Copy and an Applied
// button that has its own busy word; the title follows out of band; while a
// join with new credentials runs the old device is not shown.
func TestTailscaleLinesRecordsTitleAndJoining(t *testing.T) {
	v := TailscaleView{ID: "c1", Name: "Home Headscale", Device: "old, 100.64.0.1", Headscale: true, Records: "[{\"name\":\"a.b\"}]", Hash: "h1", Check: "tailscale dns query a.b", AppliedURL: "/a"}
	out := renderComp(t, TailscaleAnswer(v))
	for _, want := range []string{`data-copy="[{&#34;name&#34;:&#34;a.b&#34;}]"`, `hx-post="/a"`, `name="hash" value="h1"`, `data-busy="Applying"`, `id="connector-dialog-title"`, `hx-swap-oob="true"`, ">Home Headscale</h2>", "old, 100.64.0.1"} {
		if !strings.Contains(out, want) {
			t.Errorf("lines lack %q:\n%s", want, out)
		}
	}
	v.Applied = true
	if done := renderComp(t, Tailscale(v)); strings.Contains(done, `hx-post="/a"`) || !strings.Contains(done, "Applied.") {
		t.Errorf("applied lines:\n%s", done)
	}
	v.Joining = true
	if j := renderComp(t, Tailscale(v)); strings.Contains(j, "old, 100.64.0.1") || !strings.Contains(j, "Joining again. This can take a minute.") {
		t.Errorf("joining lines:\n%s", j)
	}
}

// The pick of an installing kind says Installing as it is sent.
func TestPickerPostKindSaysInstalling(t *testing.T) {
	out := renderComp(t, Picker([]Kind{{Name: "Tailscale", URL: "/t", Post: true}, {Name: "Other", URL: "/o"}}))
	if strings.Count(out, "Installing. This can take a minute.") != 1 || !strings.Contains(out, "group-[.htmx-request]:flex") {
		t.Errorf("picker:\n%s", out)
	}
}

// A failed form comes back with no busy note: it would sit there stale.
func TestSetupBusyNoteGoneAfterFailure(t *testing.T) {
	v := SetupView{Post: "/p", Total: 1, Connect: "Connect", Steps: []Step{{Title: "x", BusyNote: "Joining your tailnet."}}, Errors: map[string]string{"general": "no"}}
	if out := renderSetup(t, v); strings.Contains(out, "Joining your tailnet.") {
		t.Errorf("stale note after a failure:\n%s", out)
	}
}

// The credentials section is open only in the credentials form's own answer.
func TestConnectionCredsOpenOnlyAfterItsOwnAnswer(t *testing.T) {
	render := func(open bool) string {
		var b strings.Builder
		v := ConnectionView{ID: "x", Name: "n", Kind: "k", Update: "/u", Fields: []Field{{Name: "token", Label: "Token", Type: "text"}}, Note: "Renamed.", CredsOpen: open}
		if err := Connection(v).Render(t.Context(), &b); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	if strings.Contains(render(false), "<details open") {
		t.Error("open after another action")
	}
	if !strings.Contains(render(true), "<details open") {
		t.Error("closed after its own answer")
	}
}

// A busy row says so in its badge, not "connected" beside an Updating chip.
func TestRowIdleChipHidesUpdatingChip(t *testing.T) {
	var b strings.Builder
	if err := RowItem(Row{ID: "x", Kind: "T", Idle: "Updating", Updating: true}).Render(t.Context(), &b); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(b.String(), ">Updating</span>"); n != 1 || strings.Contains(b.String(), "connected") {
		t.Errorf("chips:\n%s", b.String())
	}
}

// The credentials form's own error sits in the form, by Save, not at the top of the tab.
func TestConnectionCredsErrorNextToSave(t *testing.T) {
	var b strings.Builder
	v := ConnectionView{ID: "x", Name: "n", Kind: "k", Update: "/u", Fields: []Field{{Name: "token", Label: "Token", Type: "text"}}, Error: "Paste a key.", CredsOpen: true}
	if err := Connection(v).Render(t.Context(), &b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	if n := strings.Count(out, "Paste a key."); n != 1 || strings.Index(out, "Paste a key.") < strings.Index(out, "<form") {
		t.Errorf("error placement (%d):\n%s", n, out)
	}
}
