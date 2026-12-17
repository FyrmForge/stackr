package placement_test

import (
	"testing"

	ui "github.com/FyrmForge/stackr/internal/ui/placement"
)

func TestHead(t *testing.T) {
	for _, c := range []struct{ state, target, want string }{
		{"rest", "", "runs on eu · ingress eu"},
		{"moving", "eu-prod", "moving to eu-prod"},
		{"queued", "eu-prod", "moving to eu-prod"},
		{"many", "", "moving"},
		{"failed", "eu-prod", "move failed"},
		{"stuck", "eu-prod", "move stopped"},
	} {
		if got := ui.Head("runs on eu · ingress eu", c.state, c.target); got != c.want {
			t.Errorf("%s: %q, want %q", c.state, got, c.want)
		}
	}
}
