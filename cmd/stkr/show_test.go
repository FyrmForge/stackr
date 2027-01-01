package main

import (
	"bytes"
	"strings"
	"testing"
)

// A "name?" column shows only when a row has it: postgres lists keep theirs.
func TestOptionalColumns(t *testing.T) {
	for state, want := range map[string]bool{"": false, "pending": true} {
		var out bytes.Buffer
		row := map[string]any{"consumer": "api"}
		if state != "" {
			row["state"] = state
		}
		if err := (&app{out: &out}).show([]any{row}, "consumer", "state?"); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(out.String(), "pending"); got != want || strings.Contains(out.String(), "n/a") {
			t.Errorf("state %q: %q", state, out.String())
		}
	}
}
