package admin

import (
	"bytes"
	"strings"
	"testing"
)

// A reader sees the list and an operator's page with no import, share or remove controls.
func TestOperatorsReaderHasNoWriteControls(t *testing.T) {
	v := OperatorsView{
		Rows:   []OperatorRow{{Name: "tinykv", Label: "TinyKV", Version: "1.0.0", Revision: "1", Shared: "Every org", Href: "/-/admin/operators/tinykv"}},
		Import: ImportForm{Action: "/-/admin/operators/review"},
		Detail: &OperatorDetail{Name: "tinykv", Label: "TinyKV", Shared: "Every org", ShareAction: "/-/admin/operators/tinykv/share"},
	}
	var b bytes.Buffer
	if err := Operators(v).Render(t.Context(), &b); err != nil {
		t.Fatal(err)
	}
	got := b.String()
	for _, no := range []string{`name="yaml"`, "/review", "/share", "/delete", "Remove"} {
		if strings.Contains(got, no) {
			t.Errorf("reader view has %q", no)
		}
	}
}

// A script is drawn as escaped text inside its block that scrolls itself.
func TestOperatorScriptBlockEscapes(t *testing.T) {
	v := OperatorsView{Write: true, Review: &OperatorReview{
		File:   OperatorFile{Name: "tinykv", Actions: []OperatorRun{{Name: "ready", Script: "echo <b>x</b>", Timeout: "5"}}},
		Action: "/-/admin/operators",
	}}
	var b bytes.Buffer
	if err := Operators(v).Render(t.Context(), &b); err != nil {
		t.Fatal(err)
	}
	got := b.String()
	if !strings.Contains(got, "echo &lt;b&gt;x&lt;/b&gt;") || strings.Contains(got, "<b>x</b>") {
		t.Errorf("script not escaped:\n%s", got)
	}
	if !strings.Contains(got, "overflow-x-auto") {
		t.Error("script block does not scroll sideways")
	}
}
