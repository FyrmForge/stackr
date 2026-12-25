package service

import (
	"context"
	"errors"
	"slices"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// The cluster-wide default ingress and default exit are install settings
// holding a node id. Ingress falls back to the controller when the setting is
// unset or names a node that is gone or lost the tag. Exits fall back to the
// own uplink only when unset: a dead default exit is no internet.
const (
	settingDefaultIngress = "default_ingress"
	settingDefaultExit    = "default_exit"

	auditDefaultIngress = "node.default-ingress"
	auditDefaultExit    = "node.default-exit"
)

// defaultNode is the node id the setting names when it is still a live node
// with the tag, else "".
func defaultNode(ctx context.Context, st *store.Store, key, tag string) string {
	id, set, err := st.Settings.Get(ctx, key)
	if err != nil || !set || id == "" {
		return ""
	}
	n, err := st.Nodes.Get(ctx, id)
	if err != nil || n.Status == node.StatusPending || !slices.Contains(node.Tags(n), tag) {
		return ""
	}
	return n.ID
}

// defaultExit is the one reading of the default exit: the stored node id,
// "" = none set. gone means no node tagged egress answers to it.
func defaultExit(ctx context.Context, st *store.Store) (id string, gone bool, err error) {
	id, set, err := st.Settings.Get(ctx, settingDefaultExit)
	if err != nil || !set || id == "" {
		return "", false, err
	}
	n, err := st.Nodes.Get(ctx, id)
	if errors.Is(err, errs.ErrNotFound) {
		return id, true, nil
	}
	if err != nil {
		return "", false, err
	}
	return id, n.Status == node.StatusPending || !hasEgress(n), nil
}

// defaultExitIDs is the stored default exit as a ladder, nil = none set.
func defaultExitIDs(ctx context.Context, st *store.Store) []string {
	if id, _, err := defaultExit(ctx, st); err == nil && id != "" {
		return []string{id}
	}
	return nil
}

// exitName is the node's name, also for a forgotten one.
func exitName(ctx context.Context, st *store.Store, id string) string {
	if n, err := st.Nodes.Get(ctx, id); err == nil {
		return n.Name
	}
	fs, _ := st.ForgottenNodes.List(ctx)
	for _, f := range fs {
		if f.ID == id {
			return f.Name
		}
	}
	return id
}

// DefaultIngress is the node id the panel route and unpicked routes enter by.
func (o *Orchestrator) DefaultIngress(ctx context.Context) (string, error) {
	if id := defaultNode(ctx, o.store, settingDefaultIngress, node.TagIngress); id != "" {
		return id, nil
	}
	return o.controllerID(ctx)
}

// DefaultExit is the stored default exit node id, gone or not; "" = each
// node's own uplink.
func (o *Orchestrator) DefaultExit(ctx context.Context) string {
	id, _, _ := defaultExit(ctx, o.store)
	return id
}

// DefaultsOut is the cluster defaults, by node name ("" = none set). ExitGone
// means no node tagged egress answers to Exit: apps using it have no internet.
type DefaultsOut struct {
	Ingress  string `json:"ingress"`
	Exit     string `json:"exit"`
	ExitGone bool   `json:"exit_gone"`
}

func (o *Orchestrator) Defaults(ctx context.Context) (DefaultsOut, error) {
	ing, err := o.DefaultIngress(ctx)
	if err != nil {
		return DefaultsOut{}, err
	}
	out := DefaultsOut{Ingress: o.nodeName(ctx, ing)}
	x, gone, err := defaultExit(ctx, o.store)
	if err != nil {
		return DefaultsOut{}, err
	}
	if x != "" {
		out.Exit, out.ExitGone = exitName(ctx, o.store, x), gone
	}
	return out, nil
}

// SetDefaultExit moves the default exit to a node tagged egress; ref "" clears
// it (every node goes out its own uplink again).
func (o *Orchestrator) SetDefaultExit(ctx context.Context, by *Principal, ref string) (DefaultsOut, error) {
	return o.setDefault(ctx, by, ref, node.TagEgress, settingDefaultExit, auditDefaultExit)
}

func (o *Orchestrator) setDefault(ctx context.Context, by *Principal, ref, tag, key, action string) (DefaultsOut, error) {
	if err := nodeAdmin(by); err != nil {
		return DefaultsOut{}, err
	}
	id := ""
	if ref != "" {
		n, err := o.nodeByRef(ctx, ref)
		if err != nil {
			if name, gone, kerr := o.keptServer(ctx, ref); kerr == nil && gone {
				return DefaultsOut{}, errs.Refusedf("%s is gone. Pick another server.", name)
			}
			return DefaultsOut{}, err
		}
		if n.Status == node.StatusPending {
			return DefaultsOut{}, errs.ErrNotFound
		}
		if !slices.Contains(node.Tags(n), tag) {
			return DefaultsOut{}, errs.Invalidf("node", "%s is not tagged %s", n.Name, tag)
		}
		id = n.ID
	} else if key == settingDefaultIngress {
		return DefaultsOut{}, errs.Invalidf("node", "name the node to make the default ingress")
	}
	err := o.store.Tx(ctx, func(tx store.Tx) error {
		var err error
		if id == "" {
			err = tx.Settings.Delete(ctx, key)
		} else {
			err = tx.Settings.Set(ctx, key, id)
		}
		if err != nil {
			return err
		}
		return audit(tx).Append(ctx, securitylog.Event{
			Action: action, ActorID: by.User.ID, KeyID: by.KeyID,
			TargetKind: "node", TargetID: id, Detail: "node " + ref,
		})
	})
	if err != nil {
		return DefaultsOut{}, err
	}
	o.kickMesh()
	if o.sync != nil {
		_ = o.sync.Sync(ctx) // ponytail: best effort; the periodic sync repairs a miss
	}
	return o.Defaults(ctx)
}
