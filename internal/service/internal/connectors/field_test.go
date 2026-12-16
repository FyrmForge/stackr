package connectors

import (
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
)

func TestFieldCheck(t *testing.T) {
	lo, hi := 1.0, 10.0
	num := Field{Name: "n", Type: FieldNumber, Lowest: &lo, Highest: &hi}
	for v, ok := range map[string]bool{"1": true, "10": true, "5.5": true, "0.9": false, "10.1": false, "abc": false, "NaN": false, "Inf": false, "": false} {
		if got := num.Check(v) == ""; got != ok {
			t.Errorf("number %q ok = %v, want %v", v, got, ok)
		}
	}
	if (Field{Type: FieldNumber, Optional: true}).Check("") != "" {
		t.Error("an empty optional number is refused")
	}
	if (Field{Type: FieldNumber}).Check("-1e9") != "" {
		t.Error("an unbounded number is refused")
	}
	sw := Field{Type: FieldSwitch}
	for v, ok := range map[string]bool{"true": true, "false": true, "": true, "on": false, "1": false} {
		if got := sw.Check(v) == ""; got != ok {
			t.Errorf("switch %q ok = %v, want %v", v, got, ok)
		}
	}
	ch := Field{Type: FieldChoice, Choices: []string{"a", "b"}}
	for v, ok := range map[string]bool{"a": true, "b": true, "c": false, "": false, "A": false} {
		if got := ch.Check(v) == ""; got != ok {
			t.Errorf("choice %q ok = %v, want %v", v, got, ok)
		}
	}
	if (Field{Type: FieldText}).Check("") == "" || (Field{Type: FieldSecret}).Check("") == "" {
		t.Error("a required typed field took an empty value")
	}
	if (Field{Name: "x"}).Check("") != "" {
		t.Error("an untyped field is checked")
	}
}

func TestCheckFieldsJoinsPerField(t *testing.T) {
	fs := []Field{{Name: "a", Type: FieldText}, {Name: "b", Type: FieldSwitch}, {Name: "c", Type: FieldText}}
	err := CheckFields(fs, map[string]string{"b": "x"})
	all := errs.Invalids(err)
	if len(all) != 3 || all[0].Field != "a" || all[1].Field != "b" || all[2].Field != "c" {
		t.Fatalf("invalids = %v", all)
	}
	if CheckFields(fs, map[string]string{"a": "1", "c": "2"}) != nil {
		t.Fatal("good values refused")
	}
}

func TestPrune(t *testing.T) {
	w := &When{Field: "mode", Equals: "b"}
	fs := []Field{
		{Name: "mode", Type: FieldChoice, Choices: []string{"a", "b"}},
		{Name: "x", Type: FieldText, When: w},
		{Name: "y", Type: FieldText, When: &When{Field: "x", Equals: "1"}},
	}
	vals := map[string]string{"mode": "a", "x": "1", "y": "2"}
	shown := Prune(fs, vals)
	if len(shown) != 1 || vals["x"] != "" || vals["y"] != "" {
		t.Fatalf("shown %d, vals %v", len(shown), vals)
	}
}

func TestFieldCheckLabelInSentence(t *testing.T) {
	for label, want := range map[string]string{
		"Port": "Enter the port.", "Pre-auth key": "Enter the pre-auth key.", "OAuth client ID": "Enter the OAuth client ID.",
		"SMTP server": "Enter the SMTP server.", "Headscale address": "Enter the Headscale address.", "Tailscale key": "Enter the Tailscale key.",
	} {
		if got := (Field{Label: label, Type: FieldText}).Check(""); got != want {
			t.Errorf("%q: %q, want %q", label, got, want)
		}
	}
}

// A brand word in a label keeps its case.
func TestFieldCheckKeepsBrandWords(t *testing.T) {
	if got := (Field{Label: "Headscale address", Type: FieldText}).Check(""); got != "Enter the Headscale address." {
		t.Errorf("got %q", got)
	}
}

func TestFieldCheckRequiredNamesTheField(t *testing.T) {
	for label, want := range map[string]string{
		"Device tag":          "Enter the device tag.",
		"OAuth client ID":     "Enter the OAuth client ID.",
		"Pre-auth key":        "Enter the pre-auth key.",
		"OAuth client secret": "Enter the OAuth client secret.",
	} {
		f := Field{Label: label, Type: FieldSecret}
		if got := f.Check(""); got != want {
			t.Errorf("%q: %q, want %q", label, got, want)
		}
	}
}

// A value of only spaces is empty: refused when required, fine when optional.
func TestFieldCheckWhitespaceIsEmpty(t *testing.T) {
	if (Field{Label: "Key", Type: FieldSecret}).Check("   \t") != "Enter the key." {
		t.Error("spaces passed a required field")
	}
	if (Field{Type: FieldText, Optional: true, Pattern: "^x$", Message: "No."}).Check("  ") != "" {
		t.Error("spaces failed an optional pattern field")
	}
}

func TestFieldCheckPattern(t *testing.T) {
	cases := []struct {
		name, pattern, msg string
		good, bad          []string
	}{
		{"tag", `^tag:[a-z0-9-]+$`, "Starts with tag:, like tag:stackr.", []string{"tag:stackr", "tag:a-1", " tag:x "}, []string{"stackr", "tag:", "tag:Up", "tag:a b"}},
		{"device", `^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`, "Lowercase letters, digits and hyphens, no hyphen at the ends.", []string{"stackr", "a", "a-b"}, []string{"-a", "a-", "A", "a_b", "a.b"}},
		{"address", `^https://[^/?#@]+/?$`, "Starts with https://, no path.", []string{"https://hs.example.com", "https://hs.example.com/", "https://hs.example.com:8443"}, []string{"http://hs.example.com", "https://hs.example.com/x", "hs.example.com", "https://u@hs.example.com"}},
	}
	for _, c := range cases {
		f := Field{Name: c.name, Label: c.name, Type: FieldText, Optional: true, Pattern: c.pattern, Message: c.msg}
		for _, v := range c.good {
			if got := f.Check(v); got != "" {
				t.Errorf("%s %q refused: %s", c.name, v, got)
			}
		}
		for _, v := range c.bad {
			if got := f.Check(v); got != c.msg {
				t.Errorf("%s %q = %q, want the message", c.name, v, got)
			}
		}
	}
}

func TestFillGuideLine(t *testing.T) {
	line := `{"src": "{tag|tag:stackr}", "n": "{tag|tag:stackr}"} {"x": 1}`
	if got := Fill(line, nil); got != `{"src": "tag:stackr", "n": "tag:stackr"} {"x": 1}` {
		t.Errorf("default: %s", got)
	}
	if got := Fill(line, map[string]string{"tag": " tag:web "}); got != `{"src": "tag:web", "n": "tag:web"} {"x": 1}` {
		t.Errorf("value: %s", got)
	}
}

// Every field error comes back in one round, not one per submit.
func TestCheckFieldsReportsAllShapeErrors(t *testing.T) {
	fs := []Field{
		{Name: "id", Label: "OAuth client ID", Type: FieldText},
		{Name: "secret", Label: "OAuth client secret", Type: FieldSecret},
		{Name: "tag", Label: "Device tag", Type: FieldText, Optional: true, Pattern: `^tag:[a-z0-9-]+$`, Message: "Starts with tag:, like tag:stackr."},
	}
	all := errs.Invalids(CheckFields(fs, map[string]string{"tag": "web"}))
	if len(all) != 3 || all[0].Msg != "Enter the OAuth client ID." || all[1].Msg != "Enter the OAuth client secret." || all[2].Field != "tag" {
		t.Fatalf("invalids = %v", all)
	}
}

// The tag pattern is the connector's own, on a trimmed lower cased value.
func TestFieldCheckLowerAndNotPattern(t *testing.T) {
	tag := Field{Label: "Device tag", Type: FieldText, Optional: true, Lower: true, Pattern: `^tag:[a-z][a-z0-9-]{0,62}$`, Message: "Enter a tag that starts with tag:, like tag:stackr."}
	for v, ok := range map[string]bool{"tag:stackr": true, " TAG:Web ": true, "tag:1a": false, "stackr": false, "tag:": false} { //nolint:gocritic // the space is the case under test
		if got := tag.Check(v) == ""; got != ok {
			t.Errorf("tag %q ok = %v, want %v", v, got, ok)
		}
	}
	vals := map[string]string{"tag": " TAG:Web ", "other": " X "}
	Normalize([]Field{{Name: "tag", Lower: true}, {Name: "other"}}, vals)
	if vals["tag"] != "tag:web" || vals["other"] != " X " {
		t.Errorf("normalized = %v", vals)
	}
	id := Field{Label: "OAuth client ID", Type: FieldText, NotPattern: `(?i)^tskey-`, NotMessage: "This is the secret. Paste the client ID."}
	if id.Check("tskey-client-abc") != "This is the secret. Paste the client ID." || id.Check("TSKEY-x") == "" || id.Check("k7Lm2") != "" {
		t.Error("not_pattern wrong")
	}
}
