package volume

import (
	"context"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// A kept (orphaned) volume's data stays on the node it was on when it was
// orphaned, whatever the env does after: a move of the env stamps that node
// on its orphans (StampKept), and a NodeID wins over the scope lookup (at).
// The stamp is never taken off at a rollback: it names the node the data is
// on, which is where the env runs again, so every reader resolves the same.
// A volume that goes live again must not carry one the env does not live on:
// takeBack clears it when it matches and refuses when it does not.

// WithWhere sets how a refusal names a node (the service gives placement names).
func (l *Leaf) WithWhere(f func(ctx context.Context, nodeID string) string) *Leaf {
	l.NodeName = f
	return l
}

// HasFolder says nodeID's disk holds a folder for the volume name, which
// EnsureNamed would bind a missing Docker object to. A node with no disk has
// none. Nothing is made.
func (l *Leaf) HasFolder(ctx context.Context, nodeID, name string) (bool, error) {
	st, err := l.state(ctx, nodeID)
	if err != nil || st == DiskNone {
		return false, err
	}
	rows, err := l.disk.Folders(ctx, nodeID, name)
	return rows[name], err
}

// StampKept puts nodeID on the env's orphans that have no node of their own:
// the env is leaving nodeID, and their data stays there. Held under the
// orphan lock, so a Restore or a deletion meanwhile sees the row whole.
func (l *Leaf) StampKept(ctx context.Context, envID, nodeID string) error {
	l.orphanMu.Lock()
	defer l.orphanMu.Unlock()
	vs, err := l.volumes.ListByScope(ctx, "env", envID)
	if err != nil {
		return err
	}
	for _, v := range vs {
		if v.OrphanedAt == nil || v.NodeID != "" {
			continue
		}
		v.NodeID = nodeID
		if err := l.volumes.Update(ctx, v); err != nil {
			return err
		}
	}
	return nil
}

// takeBack is v before it goes live again (an orphan declared by name or
// restored): its stamp is dropped when the env lives on that node, and the
// take-back is refused when it does not, because the data is on the other
// node and a deploy would make an empty volume under its name.
// ponytail: refuses instead of copying the data over; a node-to-node copy
// belongs to the move flow, not to a declare inside a deploy.
func (l *Leaf) takeBack(ctx context.Context, v store.Volume) (store.Volume, error) {
	if v.NodeID == "" || v.ScopeKind != "env" || l.Node == nil {
		return v, nil
	}
	here, err := l.Node(ctx, v.ScopeKind, v.ScopeID)
	if err != nil {
		return v, err
	}
	if here == v.NodeID {
		v.NodeID = ""
		return v, nil
	}
	where := v.NodeID
	if l.NodeName != nil {
		where = l.NodeName(ctx, v.NodeID)
	}
	return v, errs.Conflictf("The kept volume %s is on %s, not where this env runs. Delete it to use the name here.", v.Slug, where)
}
