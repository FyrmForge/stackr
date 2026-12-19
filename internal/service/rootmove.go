package service

import (
	"context"
	"strings"
)

// RootMove is what moving the root domain renames: asked about before the save.
type RootMove struct {
	Old, To string
	Impact  RenameImpact
	Moves   [][2]string
}

func bareRootHost(s string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "*.")
}

// RootMoveOf is the move a save of root_domain next makes, nil when it moves
// no host (or the old root has no instance row to count).
func (o *Orchestrator) RootMoveOf(ctx context.Context, next string) *RootMove {
	ss, err := o.ServerSettings(ctx)
	if err != nil {
		return nil
	}
	var old string
	for _, s := range ss {
		if s.Key == "root_domain" {
			old = bareRootHost(s.Effective)
		}
	}
	if old == "" || bareRootHost(next) == old {
		return nil
	}
	all, err := o.AllDomainResources(ctx)
	if err != nil {
		return nil
	}
	for _, r := range all {
		if r.Level != "instance" || r.Host != old {
			continue
		}
		imp, err := o.DomainResourceImpact(ctx, r.ID)
		if err != nil || (imp.Hosts == 0 && imp.Resources < 2) {
			return nil
		}
		m := &RootMove{Old: old, To: bareRootHost(next), Impact: imp}
		m.Moves, _ = o.DomainResourceMoves(ctx, r.ID, m.To)
		return m
	}
	return nil
}
