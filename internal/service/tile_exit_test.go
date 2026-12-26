package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
)

// An app cannot have its own exit yet: a new tile ladder is refused, while a
// stored one still reads and clears.
func TestTileExitNewLadderRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	err := n.orch.SetExits(ctx, pmAdmin(), ScopeTile, n.devT.ID, []string{OwnRung})
	var inv errs.Invalid
	if !errors.As(err, &inv) || !strings.Contains(inv.Msg, "An app cannot have its own exit yet.") {
		t.Fatalf("new tile exit: %v", err)
	}
	if rs, _ := n.st.ExitLadders.List(ctx, ScopeTile, n.devT.ID); len(rs) != 0 {
		t.Fatalf("refused exit was stored: %+v", rs)
	}
}

func TestTileExitStoredRowReadsAndClears(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	must(t, n.st.ExitLadders.Set(ctx, ScopeTile, n.devT.ID, []string{OwnRung}))
	out, err := n.orch.ExitGet(ctx, ScopeTile, n.devT.ID)
	must(t, err)
	if len(out.Exits) != 1 {
		t.Fatalf("stored tile exit reads as %+v", out.Exits)
	}
	must(t, n.orch.SetExits(ctx, pmAdmin(), ScopeTile, n.devT.ID, nil))
	if rs, _ := n.st.ExitLadders.List(ctx, ScopeTile, n.devT.ID); len(rs) != 0 {
		t.Fatalf("stored tile exit not cleared: %+v", rs)
	}
}
