package stream

import (
	"context"
	"errors"
	"testing"
)

// Flips sends when the state's mark moves. With the page's mark the first read is compared with
// it (a change between draw and connect is sent); without one the first read is the base.
func TestFlips(t *testing.T) {
	ctx := context.Background()
	state, fail := "a", false
	read := func(context.Context) (string, error) {
		if fail {
			return "", errors.New("down")
		}
		return state, nil
	}
	step := func(poll func(context.Context) ([]Msg, error), want int) {
		t.Helper()
		if m, _ := poll(ctx); len(m) != want {
			t.Fatalf("got %d events, want %d", len(m), want)
		}
	}

	same := Flips("x", 0, Mark("a"), read)
	step(same, 0) // the page drew what is there
	step(same, 0)
	state = "b"
	step(same, 1)
	step(same, 0)
	fail = true
	step(same, 0) // a failed read keeps the last state
	fail = false
	step(same, 0)
	state = "a"
	step(same, 1) // and back again is a change too

	late := Flips("x", 0, Mark("a"), read) // drawn "a", read "a" -> "b" before connecting
	state = "b"
	step(late, 1)
	step(late, 0)

	bare := Flips("x", 0, "", read)
	step(bare, 0) // no mark: the first read is the base
	state = "c"
	step(bare, 1)

	if Mark("a") == Mark("b") || Mark("") == "" {
		t.Error("marks are not told apart or empty")
	}
}
