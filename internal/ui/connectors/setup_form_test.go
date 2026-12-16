package connectors

import (
	"strings"
	"testing"

	c "github.com/FyrmForge/stackr/internal/ui/components"
)

func renderSetup(t *testing.T, v SetupView) string {
	t.Helper()
	var b strings.Builder
	if err := Setup(v).Render(t.Context(), &b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// The control server is radios with their labels, the guides sit right after
// it with no box of their own and a Copy button per code block, and the
// submit names its busy text.
func TestSetupRadiosGuidesAndBusy(t *testing.T) {
	out := renderSetup(t, SetupView{Post: "/p", Total: 1, Connect: "Connect", Steps: []Step{{
		Title: "Connect", Busy: "Joining...",
		Guides: []Guide{{Title: "Make the key", Control: "mode", Equals: "tailscale", Steps: []Line{{Parts: []Part{{Text: "One."}}}}, Code: []Line{{Plain: `"tag:stackr": []`, Parts: []Part{{Text: `"`}, {Field: "tag", Fallback: "tag:stackr", Value: "tag:stackr", Pattern: "^tag:", Lower: true}, {Text: `": []`}}}}}},
		Fields: []Field{
			{FieldView: c.FieldView{Name: "mode", Label: "Control server", Value: "tailscale", Required: true}, Choices: []string{"tailscale", "headscale"}, Labels: map[string]string{"tailscale": "Tailscale", "headscale": "Headscale"}, Radio: true},
			{FieldView: c.FieldView{Name: "tag", Label: "Device tag"}},
		},
	}}})
	if n := strings.Count(out, `type="radio"`); n != 2 || !strings.Contains(out, `value="tailscale" checked`) || strings.Contains(out, `value="headscale" checked`) {
		t.Errorf("radios wrong (%d):\n%s", n, out)
	}
	if !strings.Contains(out, ">Headscale</span>") || strings.Contains(out, "<select") {
		t.Errorf("labels or select wrong:\n%s", out)
	}
	g, mode, tag := strings.Index(out, "Make the key"), strings.Index(out, "Control server"), strings.Index(out, "Device tag")
	if !(mode < g && g < tag) {
		t.Errorf("guide is not right after the control server: mode %d guide %d tag %d", mode, g, tag)
	}
	gd := out[strings.Index(out, "<details"):strings.Index(out, "</details>")]
	if strings.Contains(gd, "panel") || strings.Contains(gd, "border") {
		t.Errorf("guide has its own box: %s", gd)
	}
	if !strings.Contains(gd, "<pre") || !strings.Contains(gd, `data-copy="&#34;tag:stackr&#34;: []"`) {
		t.Errorf("code block or Copy missing: %s", gd)
	}
	if !strings.Contains(out, `data-busy="Joining..."`) {
		t.Errorf("busy text missing:\n%s", out)
	}
}

func TestSetupBusyDefaultAndStoredNote(t *testing.T) {
	out := renderSetup(t, SetupView{Post: "/p", Total: 1, Connect: "Connect", Steps: []Step{{Title: "x", Fields: []Field{
		{FieldView: c.FieldView{Name: "k", Label: "Secret", Type: "password"}, Stored: true},
	}}}})
	if !strings.Contains(out, `data-busy="Connecting..."`) || !strings.Contains(out, "Stored. Type a new secret to replace it.") {
		t.Errorf("rendered:\n%s", out)
	}
}

// The error summary names each refused field as a link that moves focus to it,
// and a radio group carries aria-invalid.
func TestSetupErrorSummaryLinksFields(t *testing.T) {
	out := renderSetup(t, SetupView{Post: "/p", Total: 1, Connect: "Connect", Errors: map[string]string{"oauth_secret": "Enter the OAuth client secret.", "tag": "Enter a tag."},
		Steps: []Step{{Title: "x", Fields: []Field{
			{FieldView: c.FieldView{Name: "oauth_secret", Label: "OAuth client secret", Error: "Enter the OAuth client secret."}},
			{FieldView: c.FieldView{Name: "tag", Label: "Device tag", Error: "Enter a tag."}},
			{FieldView: c.FieldView{Name: "mode", Label: "Mode", Value: "a", Error: "bad"}, Choices: []string{"a", "b"}, Radio: true},
		}}}})
	for _, w := range []string{`Check these fields: `, `href="#oauth_secret" data-focus="oauth_secret"`, `>OAuth client secret</a>, <a href="#tag" data-focus="tag"`, `>Device tag</a>.`, `aria-invalid="true"`, `role="alert" tabindex="-1" autofocus>`} {
		if !strings.Contains(out, w) {
			t.Errorf("missing %q:\n%s", w, out)
		}
	}
}

// One refused field shows its message under the field alone; the summary
// line is for two or more.
func TestSetupErrorSummaryNeedsTwo(t *testing.T) {
	view := func(errs map[string]string) string {
		return renderSetup(t, SetupView{Post: "/p", Total: 1, Connect: "Connect", Errors: errs, Steps: []Step{{Title: "x", Fields: []Field{
			{FieldView: c.FieldView{Name: "a", Label: "A", Error: errs["a"]}},
			{FieldView: c.FieldView{Name: "b", Label: "B", Error: errs["b"]}},
		}}}})
	}
	one := view(map[string]string{"a": "Enter A."})
	if strings.Contains(one, "Check these fields") || !strings.Contains(one, "Enter A.") {
		t.Errorf("one error:\n%s", one)
	}
	if two := view(map[string]string{"a": "Enter A.", "b": "Enter B."}); !strings.Contains(two, "Check these fields") {
		t.Errorf("two errors have no summary:\n%s", two)
	}
}

// A step's busy note shows next to the submit while the form is sent.
func TestSetupBusyNote(t *testing.T) {
	out := renderSetup(t, SetupView{Post: "/p", Total: 1, Connect: "Connect", Steps: []Step{{Title: "x", Busy: "Joining...", BusyNote: "Joining your tailnet, this takes a few seconds."}}})
	if !strings.Contains(out, `role="status"`) || !strings.Contains(out, "Joining your tailnet, this takes a few seconds.") || !strings.Contains(out, "group-[.htmx-request]:flex") || !strings.Contains(out, `class="group break-words"`) {
		t.Errorf("busy note:\n%s", out)
	}
	if strings.Contains(renderSetup(t, SetupView{Post: "/p", Total: 1, Connect: "Connect", Steps: []Step{{Title: "x"}}}), `role="status"`) {
		t.Error("a status line with no note")
	}
}

func TestSetupOptionalLabel(t *testing.T) {
	out := renderSetup(t, SetupView{Post: "/p", Total: 1, Connect: "Connect", Steps: []Step{{Title: "x", Fields: []Field{{FieldView: c.FieldView{Name: "tag", Label: "Device tag", Optional: true}}}}}})
	if !strings.Contains(out, "(optional)") {
		t.Errorf("no optional mark:\n%s", out)
	}
}

// A bold part is a <strong>; every other part, bold or not, is escaped.
func TestLineBoldIsStrongAndEscaped(t *testing.T) {
	var b strings.Builder
	l := Line{Parts: []Part{{Text: "<b>x</b> ", Bold: false}, {Text: "<i>y</i>", Bold: true}}}
	if err := line(l).Render(t.Context(), &b); err != nil {
		t.Fatal(err)
	}
	got := b.String()
	if !strings.Contains(got, "<strong>&lt;i&gt;y&lt;/i&gt;</strong>") || strings.Contains(got, "<b>") || !strings.Contains(got, "&lt;b&gt;x") {
		t.Fatalf("html = %s", got)
	}
}
