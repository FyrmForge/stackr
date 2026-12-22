package connpanel

import (
	"github.com/labstack/echo/v5"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	ui "github.com/FyrmForge/stackr/internal/ui/connectors"
)

func modeFields() []service.ConnectorField {
	return []service.ConnectorField{
		{Name: "user", Label: "User"},
		{
			Name: "address_mode", Label: "Your server's address", Type: service.FieldChoice, Optional: true,
			Choices: []string{"fixed", "change"}, ChoiceLabels: map[string]string{"fixed": "Fixed", "change": "Can change"},
		},
		{Name: "client_ip", Label: "Calls come from", When: &service.ConnectorWhen{Field: "address_mode", Equals: "fixed"}},
		{
			Name: "through_node", Label: "Send calls through", Type: service.FieldChoice, Optional: true,
			Choices: []string{"", "w1", "w2"}, ChoiceLabels: map[string]string{"": "This server", "w1": "ext", "w2": "lab (offline)"},
			When: &service.ConnectorWhen{Field: "address_mode", Equals: "change"},
		},
	}
}

func drawForm(t *testing.T, fs []service.ConnectorField, vals, errs map[string]string) string {
	t.Helper()
	v := ui.SetupView{Post: "/x", Total: 1, Connect: "Connect", Steps: []ui.Step{{Title: "Allow list", Fields: Panel{}.fieldsOf(echo.New().NewContext(nil, nil), fs, vals, errs, "")}}}
	var b strings.Builder
	if err := ui.Setup(v).Render(t.Context(), &b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// An empty optional mode still shows its first choice picked, so the form
// opens with the allowed IP showing and the node pick hidden; the pair is
// radios with their labels, in a fieldset with a legend.
func TestWhenFieldsOpenOnTheDefaultMode(t *testing.T) {
	out := drawForm(t, modeFields(), map[string]string{}, nil)
	for _, want := range []string{
		`<legend class="label">Your server&#39;s address</legend>`,
		`type="radio" name="address_mode" value="fixed" checked`,
		`value="change"`, `<span>Fixed</span>`, `<span>Can change</span>`,
		`<show-when field="address_mode" equals="fixed" class=`,
		`<show-when field="address_mode" equals="change" hidden`,
		`<span>This server</span>`, `<span>lab (offline)</span>`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, `equals="fixed" hidden`) {
		t.Error("the allowed IP is hidden in fixed mode")
	}
	if strings.Contains(out, "<script") || strings.Contains(out, " onchange=") || strings.Contains(out, " onclick=") {
		t.Error("inline script in the form (CSP)")
	}
}

// A saved change mode hides the IP and shows the node pick with the saved one picked.
func TestWhenFieldsFollowTheSavedMode(t *testing.T) {
	out := drawForm(t, modeFields(), map[string]string{"address_mode": "change", "through_node": "w1"}, nil)
	if !strings.Contains(out, `<show-when field="address_mode" equals="fixed" hidden`) {
		t.Errorf("the allowed IP shows in change mode:\n%s", out)
	}
	if strings.Contains(out, `equals="change" hidden`) {
		t.Error("the node pick is hidden in change mode")
	}
	if !strings.Contains(out, `name="address_mode" value="change" checked`) || !strings.Contains(out, `name="through_node" value="w1" checked`) {
		t.Errorf("the saved values are not picked:\n%s", out)
	}
}

// A field's refusal is shown on a radio group and marks its inputs.
func TestRadioGroupShowsItsError(t *testing.T) {
	out := drawForm(t, modeFields(), map[string]string{"address_mode": "change"}, map[string]string{"through_node": "Pick one of the choices."})
	if !strings.Contains(out, "Pick one of the choices.") || !strings.Contains(out, `aria-invalid="true"`) {
		t.Errorf("no error on the group:\n%s", out)
	}
}

// More than three choices are a select, with the labels, and no second blank.
func TestManyChoicesAreASelect(t *testing.T) {
	fs := modeFields()
	fs[3].Choices = []string{"", "w1", "w2", "w3"}
	fs[3].ChoiceLabels["w3"] = "far"
	out := drawForm(t, fs, map[string]string{"address_mode": "change", "through_node": "w3"}, nil)
	if !strings.Contains(out, `<select id="through_node"`) || !strings.Contains(out, `<option value="w3" selected>far</option>`) {
		t.Errorf("not a select:\n%s", out)
	}
	if n := strings.Count(out, `<option value=""`); n != 1 {
		t.Errorf("%d blank options", n)
	}
}

func TestChoiceDefaults(t *testing.T) {
	got := choiceDefaults(modeFields(), nil)
	if got["address_mode"] != "fixed" || got["through_node"] != "" {
		t.Fatalf("defaults = %v", got)
	}
	if got := choiceDefaults(modeFields(), map[string]string{"address_mode": "change"}); got["address_mode"] != "change" {
		t.Fatalf("a set value was replaced: %v", got)
	}
}
