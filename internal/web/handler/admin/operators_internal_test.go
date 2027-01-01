package admin

import (
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
)

// A command shows where each argument ends: spaces and empty arguments in quotes.
func TestQuoteArgs(t *testing.T) {
	got := quoteArgs([]string{"tinykv-op", "set key", "", `say "hi"`, "plain"})
	want := `tinykv-op "set key" "" "say \"hi\"" plain`
	if got != want {
		t.Errorf("quoteArgs = %s, want %s", got, want)
	}
}

// Sources read as words, a link as it was given.
func TestSourceWords(t *testing.T) {
	for in, want := range map[string]string{"paste": "Pasted", "upload": "Uploaded", "cli": "From the CLI", "https://x.test/a.yaml": "https://x.test/a.yaml"} {
		if got := sourceWords(in); got != want {
			t.Errorf("sourceWords(%q) = %q, want %q", in, got, want)
		}
	}
}

// Shared with names the orgs, or says every org or no org.
func TestSharedText(t *testing.T) {
	cases := map[string]struct {
		v    service.OperatorView
		want string
	}{
		"every": {service.OperatorView{AllOrgs: true}, "Every org"},
		"none":  {service.OperatorView{}, "No org yet, only admins see it"},
		"some":  {service.OperatorView{OrgSlugs: []string{"acme", "blue"}}, "acme, blue"},
	}
	for name, c := range cases {
		if got := sharedText(c.v); got != c.want {
			t.Errorf("%s: sharedText = %q, want %q", name, got, c.want)
		}
	}
}

// Slot 0 is a slot: a numbered engine shows its range, and only an engine with
// no slot numbers says so.
func TestSlicesTextNumbering(t *testing.T) {
	if got := slicesText(service.OperatorSlices{Noun: "database", Numbered: true}); got != "database, slots 0 to 0" {
		t.Errorf("slot 0 only = %q", got)
	}
	if got := slicesText(service.OperatorSlices{Noun: "database"}); got != "database, no slot numbers" {
		t.Errorf("no numbers = %q", got)
	}
}
