package connectors

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
)

func TestPruneDropsHiddenFieldsOfAMode(t *testing.T) {
	fs := []Field{
		{Name: "mode"},
		{Name: "ip", When: &When{Field: "mode", Equals: "fixed"}},
		{Name: "node", When: &When{Field: "mode", Equals: "change"}},
		{Name: "deep", When: &When{Field: "node", Equals: "n1"}},
	}
	vals := map[string]string{"mode": "fixed", "ip": "1.2.3.4", "node": "n1", "deep": "x"}
	shown := Prune(fs, vals)
	if len(shown) != 2 || vals["node"] != "" || vals["deep"] != "" || vals["ip"] != "1.2.3.4" {
		t.Fatalf("%v %v", shown, vals)
	}
}

func TestCallerRefusedIsRefused(t *testing.T) {
	err := fmt.Errorf("wrapped: %w", CallerRefused{Provider: "Namecheap"})
	if !errors.Is(err, errs.ErrRefused) || strings.Contains(err.Error(), "<") {
		t.Fatal(err)
	}
	if _, ok := OutboundOf(struct{}{}); ok {
		t.Fatal("not an outbound")
	}
}
