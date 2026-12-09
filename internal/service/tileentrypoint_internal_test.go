package service

import (
	"context"
	"slices"
	"testing"
)

func TestRefuseServerRefsEntrypoint(t *testing.T) {
	for in, bad := range map[string]bool{
		"sh -c":       false,
		"":            false,
		"sh ${{ x }}": true,
		`sh "open`:    true,
	} {
		err := refuseServerRefs(Tile{Entrypoint: in})
		if (err != nil) != bad {
			t.Errorf("entrypoint %q: err = %v, want refusal %v", in, err, bad)
		}
	}
}

func TestRefuseControlChars(t *testing.T) {
	for _, c := range []struct {
		cmd, ep string
		bad     bool
	}{
		{"run --a", "sh -c", false},
		{"echo a\n\tb\r\n", "", false},
		{"a\x00b", "", true},
		{"a", "b\x00", true},
		{"a\x1bb", "", true},
		{"a\x7f", "", true},
	} {
		err := refuseControlChars(Tile{Command: c.cmd, Entrypoint: c.ep}, true, true)
		if (err != nil) != c.bad {
			t.Errorf("command %q entrypoint %q: err = %v, want refusal %v", c.cmd, c.ep, err, c.bad)
		}
	}
}

// Only the field that changed is looked at: a stored bad Command does not
// block an Entrypoint edit, and the other way round.
func TestRefuseControlCharsOnlyChangedField(t *testing.T) {
	bad := Tile{Command: "a\x00b", Entrypoint: "ok"}
	if err := refuseControlChars(bad, false, true); err != nil {
		t.Errorf("entrypoint edit refused for the stored command: %v", err)
	}
	if err := refuseControlChars(bad, true, false); err == nil {
		t.Error("a changed command with a control character was accepted")
	}
	if err := refuseControlChars(Tile{Command: "ok", Entrypoint: "e\x01"}, true, false); err != nil {
		t.Errorf("command edit refused for the stored entrypoint: %v", err)
	}
}

// The pause ledger lives in settings under backup.paused.<node>.<id>, per node.
func TestPauseLedgerRoundTrip(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	g := pauseLedger{w.orch.store.Settings}
	if was, err := g.Mark(ctx, "n1", "c1"); err != nil || was {
		t.Fatalf("first mark existed = %v, %v", was, err)
	}
	if was, _ := g.Mark(ctx, "n1", "c1"); !was {
		t.Fatal("second mark did not see the record")
	}
	_, _ = g.Mark(ctx, "n2", "c2")
	if ids, err := g.Marked(ctx, "n1"); err != nil || !slices.Equal(ids, []string{"c1"}) {
		t.Fatalf("n1 = %v, %v", ids, err)
	}
	must(t, g.Drop(ctx, "n1")) // a removed node's records go
	if ids, _ := g.Marked(ctx, "n1"); len(ids) != 0 {
		t.Fatalf("after drop = %v", ids)
	}
	if ids, _ := g.Marked(ctx, "n2"); len(ids) != 1 {
		t.Fatalf("n2 = %v", ids)
	}
}
