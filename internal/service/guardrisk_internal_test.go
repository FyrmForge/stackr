package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/planfile"
)

// A plan stored without the hosts it opens (before they were data) may open
// nothing: the same change now carrying Opens needs a new plan.
func TestNewRiskComparesOpensAndMoves(t *testing.T) {
	was := planfile.Plan{Changes: []planfile.Change{{Kind: "tier-ingress", Tile: "dev", Impact: "1 address(es) move: a.example.com"}}}
	stored, err := json.Marshal(was)
	if err != nil {
		t.Fatal(err)
	}
	now := planfile.Plan{Changes: []planfile.Change{{Kind: "tier-ingress", Tile: "dev", Impact: was.Changes[0].Impact, Opens: "a.example.com"}}}
	if err := newRisk(string(stored), true, now); err == nil || !strings.Contains(err.Error(), "plan again") {
		t.Fatalf("opens that the stored plan lacked = %v, want plan again", err)
	}
	now.Changes[0].Opens, now.Changes[0].Moves = "", "api/dev"
	if err := newRisk(string(stored), true, now); err == nil {
		t.Fatal("moves that the stored plan lacked passed")
	}
	now.Changes[0].Moves = ""
	if err := newRisk(string(stored), true, now); err != nil {
		t.Fatalf("an unchanged plan = %v", err)
	}
}
