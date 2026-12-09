package service

import (
	"context"
	"errors"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// A rebuild whose budget ran out while it read the flows applies nothing.
func TestVIPFlowsReadFailsWhenTheBudgetRanOut(t *testing.T) {
	n := store.Node{Name: "w1"}
	if err := vipFlowsRead(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := vipFlowsRead(ctx, n); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}
