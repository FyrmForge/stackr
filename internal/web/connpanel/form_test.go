package connpanel

import (
	"net/url"
	"slices"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
)

func tsFields() []service.ConnectorField {
	return []service.ConnectorField{
		{Name: "mode", Label: "Control server", Type: service.FieldChoice, Choices: []string{"tailscale", "headscale"}},
		{Name: "tag", Label: "Device tag", Type: service.FieldText, Optional: true, Lower: true, Pattern: "^tag:[a-z0-9-]+$", Message: "Starts with tag:, like tag:stackr."},
		{Name: "reenrol", Label: "Join again", Type: service.FieldSwitch, Optional: true, EditOnly: true},
	}
}

// A required choice starts on its first value, so the guides that depend on it
// show from the first draw.
func TestChoiceStartsOnItsFirstValue(t *testing.T) {
	fs := tsFields()
	if got := choiceDefaults(fs, nil)["mode"]; got != "tailscale" {
		t.Fatalf("default = %q", got)
	}
	if got := choiceDefaults(fs, map[string]string{"mode": "headscale"})["mode"]; got != "headscale" {
		t.Fatalf("kept = %q", got)
	}
	gs := []service.ConnectorGuide{
		{Title: "T", When: &service.ConnectorWhen{Field: "mode", Equals: "tailscale"}},
		{Title: "H", When: &service.ConnectorWhen{Field: "mode", Equals: "headscale"}},
	}
	out := guidesOf(gs, fs, nil)
	if out[0].Hidden || !out[1].Hidden || out[0].Control != "mode" {
		t.Fatalf("guides = %+v", out)
	}
}

// Guide lines carry the typed tag, or the default while there is none.
func TestGuideLinesUseTheTag(t *testing.T) {
	gs := []service.ConnectorGuide{{Title: "T", Steps: []string{"tag {tag|tag:stackr}"}, Code: []string{`{"dst": "{tag|tag:stackr}:80"}`}}}
	if g := guidesOf(gs, tsFields(), nil)[0]; g.Steps[0].Plain != "tag tag:stackr" || g.Code[0].Plain != `{"dst": "tag:stackr:80"}` {
		t.Fatalf("default: %+v", g)
	}
	if g := guidesOf(gs, tsFields(), map[string]string{"tag": "tag:web"})[0]; g.Steps[0].Plain != "tag tag:web" || g.Code[0].Plain != `{"dst": "tag:web:80"}` {
		t.Fatalf("typed: %+v", g)
	}
}

// The add form has no edit only field; the settings form does.
func TestAddFormDropsEditOnlyFields(t *testing.T) {
	fs := tsFields()
	got := addFields(fs)
	if len(got) != 2 || slices.ContainsFunc(got, func(f service.ConnectorField) bool { return f.Name == "reenrol" }) || len(fs) != 3 {
		t.Fatalf("add fields = %+v", got)
	}
}

// The blur check says what the submit would: the pattern's message, nothing
// for a good value, and no field for an unknown or edit only one.
func TestBlurCheckMatchesSubmit(t *testing.T) {
	k := service.ConnectorKind{Steps: []service.ConnectorStep{{Fields: tsFields()}}}
	for _, c := range []struct {
		name, val, want string
		known           bool
	}{
		{"tag", "web", "Starts with tag:, like tag:stackr.", true},
		{"tag", "tag:web", "", true},
		{"tag", "  ", "", true},
		{"mode", "", "Enter the control server.", true},
		{"reenrol", "true", "", false},
		{"nope", "x", "", false},
	} {
		msg, ok := checkField(k, c.name, url.Values{c.name: {c.val}})
		if msg != c.want || ok != c.known {
			t.Errorf("%s=%q: %q %v, want %q %v", c.name, c.val, msg, ok, c.want, c.known)
		}
	}
}

// A refused tag is not copied into the how-to: the default shows until it is valid.
func TestGuideLinesIgnoreARefusedValue(t *testing.T) {
	gs := []service.ConnectorGuide{{Title: "T", Steps: []string{"tag {tag|tag:stackr}"}, Code: []string{`"{tag|tag:stackr}:80"`}}}
	g := guidesOf(gs, tsFields(), map[string]string{"tag": "stackr"})[0]
	if g.Steps[0].Plain != "tag tag:stackr" || g.Code[0].Plain != `"tag:stackr:80"` {
		t.Fatalf("a refused tag was used: %+v", g)
	}
}

// A secret is never posted to the blur check; a plain text field is.
func TestSecretHasNoBlurCheck(t *testing.T) {
	sec := service.ConnectorField{Name: "s", Type: service.FieldSecret, Secret: true}
	txt := service.ConnectorField{Name: "t", Type: service.FieldText}
	if blurURL(sec, "/v/") != "" || blurURL(txt, "/v/") != "/v/t" || blurURL(txt, "") != "" {
		t.Fatalf("blur urls: %q %q %q", blurURL(sec, "/v/"), blurURL(txt, "/v/"), blurURL(txt, ""))
	}
}

// The guide keeps its placeholders as parts so the page can update them as the tag is typed.
func TestGuideLineKeepsItsPlaceholders(t *testing.T) {
	gs := []service.ConnectorGuide{{Title: "T", Code: []string{`a {tag|tag:stackr} b`}}}
	l := guidesOf(gs, tsFields(), map[string]string{"tag": " TAG:Web "})[0].Code[0]
	if len(l.Parts) != 3 || l.Parts[1].Field != "tag" || l.Parts[1].Value != "tag:web" || l.Parts[1].Pattern == "" || !l.Parts[1].Lower || l.Plain != "a tag:web b" {
		t.Fatalf("line = %+v", l)
	}
}

// **text** in a step is bold, markers never reach Plain, and a placeholder keeps working next to it.
func TestGuideStepBold(t *testing.T) {
	gs := []service.ConnectorGuide{{Title: "T", Steps: []string{"**Keys > Auth Keys**: add {tag|tag:stackr}"}, Code: []string{"**a**"}}}
	g := guidesOf(gs, tsFields(), nil)[0]
	p := g.Steps[0].Parts
	if g.Steps[0].Plain != "Keys > Auth Keys: add tag:stackr" || len(p) != 3 || !p[0].Bold || p[0].Text != "Keys > Auth Keys" || p[1].Bold || p[2].Field != "tag" || p[2].Bold {
		t.Fatalf("step = %+v", g.Steps[0])
	}
	if g.Code[0].Plain != "**a**" || g.Code[0].Parts[0].Bold {
		t.Fatalf("code is not markdown: %+v", g.Code[0])
	}
}
