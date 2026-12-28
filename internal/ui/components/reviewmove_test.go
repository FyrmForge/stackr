package components

import (
	"strings"
	"testing"
)

func TestReviewMoveNamesKeptVolumes(t *testing.T) {
	v := ReviewMove{From: "h3", To: "h4", Stays: "old-data"}
	if out := renderStr(t, reviewMove(v)); !strings.Contains(out, "Kept volumes stay on h3: old-data.") {
		t.Error("the review does not name the kept volume")
	}
	v.Stays = ""
	if out := renderStr(t, reviewMove(v)); strings.Contains(out, "Kept volumes") {
		t.Error("a kept volumes line with none kept")
	}
}
