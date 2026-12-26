package admin

import (
	"strings"
	"testing"
)

// The shell's password form is abortable: backing out drops the request, so
// no shell opens after Cancel. The other password dialogs stay as they are.
func TestNodeShellAskIsAbortable(t *testing.T) {
	var b strings.Builder
	if err := NodeShellRow(NodeShellView{ID: "n1", Name: "h1", Action: "/x"}).Render(t.Context(), &b); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "data-abort") {
		t.Errorf("shell ask has no data-abort form\n%s", b.String())
	}

	b.Reset()
	if err := MasterKey(MasterKeyView{Gen: 1, Rotate: "/r"}).Render(t.Context(), &b); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), "data-abort") {
		t.Errorf("master key ask must not abort\n%s", b.String())
	}
}

// The Open shell button takes focus only in the row a finished terminal asks
// for; the first render and a refused password keep their own focus.
func TestNodeShellOpenFocusOnlyWhenAsked(t *testing.T) {
	button := func(v NodeShellView) string {
		var b strings.Builder
		if err := NodeShellRow(v).Render(t.Context(), &b); err != nil {
			t.Fatal(err)
		}
		_, tag, found := strings.Cut(b.String(), "data-open")
		if !found {
			t.Fatal("no Open shell button")
		}
		tag, _, _ = strings.Cut(tag, ">")
		return tag
	}
	base := NodeShellView{ID: "n1", Name: "h1", Action: "/x"}
	if got := button(base); strings.Contains(got, "autofocus") {
		t.Errorf("first render focuses the button: %s", got)
	}
	focus := base
	focus.Focus = true
	if got := button(focus); !strings.Contains(got, "autofocus") {
		t.Errorf("row asked to focus leaves the button alone: %s", got)
	}
}

// The terminal carries the words it shows when it ends, by exit reason.
func TestNodeShellTermCarriesWords(t *testing.T) {
	var b strings.Builder
	v := NodeShellView{ID: "n1", Name: "h1", Action: "/x", Socket: "/s", Ticket: "t"}
	if err := NodeShellTab(v).Render(t.Context(), &b); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "words=") || !strings.Contains(b.String(), "Node shells were switched off.") {
		t.Errorf("term-pane has no words\n%s", b.String())
	}
	// every end reason of the service and the pump that a pane can see
	for _, r := range []string{"setting off", "max time", "setting not readable", "idle", "revoked", "panel restart", "node unreachable", "line lost", "panel error"} {
		if shellWords[r] == "" {
			t.Errorf("no words for %q", r)
		}
	}
}
