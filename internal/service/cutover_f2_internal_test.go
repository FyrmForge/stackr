package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
)

// A push counts only once every node that runs a proxy applied it, not just
// the nodes that serve the host, and a failed push keeps the wait going: the
// next look pushes again and judges by what the nodes applied.
func TestCutoverPushNeedsEveryProxyNode(t *testing.T) {
	t.Parallel()
	var rig atomic.Pointer[twoNodes]
	var w1Up atomic.Bool
	n := newTwoNodes(t, withSetup(func(o *Orchestrator) {
		o.sync = &domain.Syncer{
			BuildAll: func(context.Context) (map[string]json.RawMessage, error) {
				r := rig.Load()
				if r == nil { // the boot push, before the rig is known
					return nil, nil
				}
				return map[string]json.RawMessage{r.ctl.ID: json.RawMessage(`{}`), "w1": json.RawMessage(`{}`)}, nil
			},
			PushNode: func(_ context.Context, node string, _ json.RawMessage) error {
				if node == "w1" && !w1Up.Load() {
					return errors.New("w1 is down")
				}
				return nil
			},
		}
	}))
	rig.Store(n)
	ctx := context.Background()
	w, err := n.st.Nodes.Get(ctx, "w1")
	must(t, err)
	w.Tags = `["ingress"]`
	must(t, n.st.Nodes.Update(ctx, w))
	o := n.orch

	// the host is served by the controller alone; w1 closes it too
	ok, why, err := o.cutoverPushAcked(ctx, "shop/x", []string{n.ctl.ID})
	if err != nil || ok || !strings.Contains(why, "w1") {
		t.Fatalf("ok=%t why=%q err=%v: acked with a proxy node behind", ok, why, err)
	}
	if _, kept := o.cutoverBase("shop/x"); !kept {
		t.Fatal("a failed push dropped the wait: the next look would start over")
	}
	w1Up.Store(true)
	o.CutoverPauseOverForTest()
	if ok, why, err = o.cutoverPushAcked(ctx, "shop/x", []string{n.ctl.ID}); err != nil || !ok {
		t.Fatalf("ok=%t why=%q err=%v: not acked after every node applied", ok, why, err)
	}
}

// A node that stays offline is pushed to once per pause, however often the
// records syncs kick the wait.
func TestCutoverPushNotRepeatedWithinPause(t *testing.T) {
	t.Parallel()
	var rig atomic.Pointer[twoNodes]
	var pushes atomic.Int32
	n := newTwoNodes(t, withSetup(func(o *Orchestrator) {
		o.sync = &domain.Syncer{
			BuildAll: func(context.Context) (map[string]json.RawMessage, error) {
				r := rig.Load()
				if r == nil {
					return nil, nil
				}
				return map[string]json.RawMessage{r.ctl.ID: json.RawMessage(`{}`), "w1": json.RawMessage(`{}`)}, nil
			},
			PushNode: func(_ context.Context, node string, _ json.RawMessage) error {
				if node == "w1" {
					pushes.Add(1)
					return errors.New("w1 is down")
				}
				return nil
			},
		}
	}))
	n.orch.trustAsync.Wait() // the boot chores push to the node too: not the pushes this test counts
	rig.Store(n)
	ctx := context.Background()
	w, err := n.st.Nodes.Get(ctx, "w1")
	must(t, err)
	w.Tags = `["ingress"]`
	must(t, n.st.Nodes.Update(ctx, w))
	o := n.orch
	for i := 0; i < 5; i++ {
		if ok, _, _ := o.cutoverPushAcked(ctx, "shop/x", []string{n.ctl.ID}); ok {
			t.Fatal("acked with w1 offline")
		}
	}
	if got := pushes.Load(); got != 1 {
		t.Fatalf("%d pushes to the offline node in one pause, want 1", got)
	}
	o.CutoverPauseOverForTest()
	_, _, _ = o.cutoverPushAcked(ctx, "shop/x", []string{n.ctl.ID})
	if got := pushes.Load(); got != 2 {
		t.Fatalf("%d pushes after the pause, want 2", got)
	}
}
