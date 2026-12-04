package connectors

import (
	"strings"
	"testing"
)

// An installed kind carries the "installed" chip in the picker; a built in one does not.
func TestPickerMarksInstalledKinds(t *testing.T) {
	var b strings.Builder
	err := Picker([]Kind{{Name: "Cloudflare", URL: "/a"}, {Name: "Mine", URL: "/b", Installed: true}}).Render(t.Context(), &b)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(b.String(), "installed"); got != 1 {
		t.Fatalf("installed chips = %d", got)
	}
	if i, j := strings.Index(b.String(), "Mine"), strings.Index(b.String(), "installed"); j < i {
		t.Fatal("the chip is not on the installed kind's row")
	}
}
