package service

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
)

// Closing private serving is judged by what the serving nodes applied, not by
// the error of a partial build: one node down must not hold the disconnect.
func TestDetachProxyJudgedByApplied(t *testing.T) {
	t.Parallel()
	var rig atomic.Pointer[twoNodes]
	var ctlOut atomic.Bool
	n := newTwoNodes(t, withSetup(func(o *Orchestrator) {
		o.sync = &domain.Syncer{
			BuildAll: func(context.Context) (map[string]json.RawMessage, error) {
				r := rig.Load()
				if r == nil {
					return nil, nil
				}
				m := map[string]json.RawMessage{"w1": json.RawMessage(`{}`)}
				if !ctlOut.Load() {
					m[r.ctl.ID] = json.RawMessage(`{}`)
				}
				return m, nil
			},
			PushNode: func(_ context.Context, node string, _ json.RawMessage) error {
				if node == "w1" {
					return errors.New("w1 is down")
				}
				return nil
			},
		}
	}))
	rig.Store(n)
	ctx := context.Background()
	if err := n.orch.detachProxyPrivate(ctx, "inst"); err != nil {
		t.Fatalf("a failed push to another node blocked the detach: %v", err)
	}
	ctlOut.Store(true) // the build left the serving node out: it applied nothing
	if err := n.orch.detachProxyPrivate(ctx, "inst"); err == nil {
		t.Fatal("detached with the serving node's config not applied")
	}
}

// An untagged controller with another default ingress node is not in the
// build: the disconnect waits for the serving node alone.
func TestDetachProxyUntaggedController(t *testing.T) {
	t.Parallel()
	var rig atomic.Pointer[twoNodes]
	n := newTwoNodes(t, withSetup(func(o *Orchestrator) {
		o.sync = &domain.Syncer{
			BuildAll: func(context.Context) (map[string]json.RawMessage, error) {
				if rig.Load() == nil {
					return nil, nil
				}
				return map[string]json.RawMessage{"w1": json.RawMessage(`{}`)}, nil
			},
			PushNode: func(context.Context, string, json.RawMessage) error { return nil },
		}
	}))
	rig.Store(n)
	ctx := context.Background()
	w, err := n.st.Nodes.Get(ctx, "w1")
	must(t, err)
	w.Tags = `["ingress"]`
	must(t, n.st.Nodes.Update(ctx, w))
	c := n.ctl
	c.Tags = `[]`
	must(t, n.st.Nodes.Update(ctx, c))
	must(t, n.st.Settings.Set(ctx, settingDefaultIngress, "w1"))
	if err := n.orch.detachProxyPrivate(ctx, "inst"); err != nil {
		t.Fatalf("waited for a controller that has no proxy config: %v", err)
	}
}
