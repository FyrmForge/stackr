package connectors

import (
	"strings"
	"testing"
)

const longRef = "203.0.113.1:5002/stackr-tailscale@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// A long pinned reference shows its short digest, the full one in a title and
// behind Copy, and wraps anywhere: the review never scrolls sideways.
func TestReviewLongRefIsShortWithTitle(t *testing.T) {
	var b strings.Builder
	if err := Review(ReviewView{Image: longRef, Digest: "sha256:0123456789abcdef0123456789abcdef", Nodes: nil, Editable: false}).Render(t.Context(), &b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{
		`stackr-tailscale@sha256:0123456789ab…</span>`,
		`title="` + longRef + `"`,
		`data-copy="` + longRef + `"`,
		"break-all",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "whitespace-nowrap") || strings.Contains(out, longRef+"</span>") {
		t.Errorf("full ref shown or unwrappable:\n%s", out)
	}
}
