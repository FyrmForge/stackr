package components

import (
	"strings"
	"testing"
)

// A type-the-name confirm without "what is kept" is a programmer error.
func TestConfirmNeedsKept(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("Confirm with Word and no Kept did not panic")
		}
	}()
	Confirm(ConfirmView{Button: "Delete", Word: "uploads", Action: "/x"})
}

// The ask lists what changes, has one button that names the act, a Cancel,
// and carries the code for the yes; saving the form again carries none.
func TestAskIsOneYesWithTheCode(t *testing.T) {
	html := render(t, Ask(AskView{
		Lines:  []string{"app.example.com becomes public", "acme/shop/prod moves from a to b"},
		Act:    "Make public and move",
		Code:   "deadbeef",
		Action: "/x",
		Target: "#t",
	}))
	for _, want := range []string{"app.example.com becomes public", "acme/shop/prod moves from a to b", "Make public and move", "Cancel", "deadbeef", `hx-post="/x"`, "open"} {
		if !strings.Contains(html, want) {
			t.Errorf("ask lacks %q:\n%s", want, html)
		}
	}
	if n := strings.Count(html, "data-confirm"); n != 1 {
		t.Errorf("%d yes buttons, want one", n)
	}
}
