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
