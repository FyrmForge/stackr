package main

import (
	"strings"
	"testing"
)

// A slice whose drop takes a backup first asks in the server's words.
func TestTileRmAsksTheServersQuestion(t *testing.T) {
	const q = "Drop cut and delete its data? stackr backs up store first, which stops it briefly for every app on it."
	r := fake(t, map[string]string{"/slice": `{"remove_confirm":"` + q + `"}`})
	code, _, errw := cli(t, "tile", "rm", "cut", "--stack", "shop", "--env", "dev")
	if code == 0 || !strings.Contains(errw, q) || len(writes(r)) != 0 {
		t.Fatalf("tile rm = %d %s %q", code, errw, writes(r))
	}
}
