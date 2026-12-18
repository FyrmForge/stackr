package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// breakWorker makes starting the connector on the worker fail (or work again).
func (w *tsWorld) breakWorker(on bool) {
	if !on {
		w.wFake.Edit(func() { w.wFake.Err = nil })
		return
	}
	w.wFake.Edit(func() {
		w.wFake.Err = map[string]error{"EnsureNetwork(stackr-xconn-" + w.in.ID + ")": errors.New("daemon busy")}
	})
}

func (w *tsWorld) followProblem() string {
	raw, _, _ := w.orch.store.Settings.Get(context.Background(), problemKey(warnKey(w.in.ID, "follow_default")))
	return raw
}

func (w *tsWorld) installNode() string {
	in, _ := w.orch.extconn.Get(context.Background(), w.in.ID)
	return in.NodeID
}

// The default ingress changed and the panel restarted before the move: the beat finds the difference and moves it.
func TestTSFollowBeatMovesAfterARestart(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	w.status(t, `{"phase":"joined","listener_ok":true}`)
	w.defaultIngressTo(t, "w1") // the setting changed, nothing moved
	if w.installNode() == "w1" {
		t.Fatal("moved before the beat")
	}
	w.orch.tsFollowWatchAt(context.Background(), time.Now())
	if w.installNode() != "w1" {
		t.Fatalf("the beat did not move the connector: %s", w.installNode())
	}
}

// A move that fails is tried again after the gap and not before, says what is true meanwhile, and clears itself.
func TestTSFollowBeatRetriesAndClears(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	w.status(t, `{"phase":"joined","listener_ok":true}`)
	w.defaultIngressTo(t, "w1")
	w.breakWorker(true)
	now := time.Now()
	w.orch.tsFollowWatchAt(ctx, now)
	p := w.followProblem()
	if w.installNode() == "w1" || !strings.Contains(p, "still on") || !strings.Contains(p, "private sites stay closed") || !strings.Contains(p, "Last try:") {
		t.Fatalf("node %s problem %q", w.installNode(), p)
	}
	starts := len(callNames(w.wFake))
	w.orch.tsFollowWatchAt(ctx, now.Add(tsPauseRetry-time.Second))
	if got := len(callNames(w.wFake)); got != starts {
		t.Fatal("tried again inside the gap")
	}
	w.breakWorker(false)
	w.orch.tsFollowWatchAt(ctx, now.Add(tsPauseRetry))
	if w.installNode() != "w1" || w.followProblem() != "" {
		t.Fatalf("not followed after the gap: node %s problem %q", w.installNode(), w.followProblem())
	}
}

// The default moved back: the problem clears without a move.
func TestTSFollowBeatClearsWhenTheDefaultMovesBack(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	w.status(t, `{"phase":"joined","listener_ok":true}`)
	w.defaultIngressTo(t, "w1")
	w.breakWorker(true)
	w.orch.tsFollowWatchAt(ctx, time.Now())
	if w.followProblem() == "" {
		t.Fatal("no problem")
	}
	w.defaultIngressTo(t, "")
	w.orch.tsFollowWatchAt(ctx, time.Now())
	if w.followProblem() != "" || w.installNode() == "w1" {
		t.Fatalf("problem %q node %s", w.followProblem(), w.installNode())
	}
}

// It does not fight a job on the install, nor a connection that is being removed.
func TestTSFollowBeatLeavesJobsAndRemovalAlone(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	w.status(t, `{"phase":"joined","listener_ok":true}`)
	w.defaultIngressTo(t, "w1")
	w.orch.ts.startUpdate(w.in.ID)
	w.orch.tsFollowWatchAt(ctx, time.Now())
	if w.installNode() == "w1" {
		t.Fatal("moved during an update")
	}
	w.orch.ts.endUpdate(w.in.ID, "")
	b, _, _ := w.orch.tsBindingOf(ctx)
	b.State = tsRemoving
	must(t, w.orch.saveTSBinding(ctx, b))
	w.orch.tsFollowWatchAt(ctx, time.Now().Add(time.Hour))
	if w.installNode() == "w1" {
		t.Fatal("moved a connection that is being removed")
	}
}

// Two tries at once (the click and the beat): the one that comes second finds the connector on the
// default ingress, which is no failure and leaves no problem.
func TestTSFollowSecondTryIsNoFailure(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	w.status(t, `{"phase":"joined","listener_ok":true}`)
	w.defaultIngressTo(t, "w1")
	stale, err := w.orch.extconn.Get(ctx, w.in.ID)
	must(t, err)
	must(t, w.orch.tsMoveToDefault(ctx, nil, stale, "w1", time.Now()))
	if err := w.orch.tsMoveToDefault(ctx, nil, stale, "w1", time.Now()); err != nil || w.followProblem() != "" {
		t.Fatalf("second try = %v, problem %q", err, w.followProblem())
	}
}

// The problem outlives a panel restart, what the beat remembers does not: a removal still clears it.
func TestTSFollowProblemGoesWithTheBindingAfterARestart(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	w.status(t, `{"phase":"joined","listener_ok":true}`)
	w.defaultIngressTo(t, "w1")
	w.breakWorker(true)
	w.orch.tsFollowWatchAt(ctx, time.Now())
	w.orch.ts.mu.Lock()
	clear(w.orch.ts.follow) // the restart
	w.orch.ts.mu.Unlock()
	must(t, w.orch.dropTSBinding(ctx))
	if p := w.followProblem(); p != "" {
		t.Fatalf("problem left behind: %q", p)
	}
}

// A removal that started after the beat looked: the move itself refuses a connection that is being removed.
func TestTSMoveRefusesAConnectionBeingRemoved(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	w.defaultIngressTo(t, "w1")
	b, _, _ := w.orch.tsBindingOf(ctx)
	b.State = tsRemoving
	must(t, w.orch.saveTSBinding(ctx, b))
	if _, err := w.orch.moveConnector(ctx, nil, nil, w.in.ID, "w1"); err == nil || w.installNode() == "w1" {
		t.Fatalf("moved: %v node %s", err, w.installNode())
	}
}

// The panel stopped after the uninstall removed the connection and before it removed the install: the beat finishes it.
func TestTSUninstallResumesAfterARestart(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	b, _, _ := w.orch.tsBindingOf(ctx)
	b.State, b.Uninstalling = tsRemoving, true
	must(t, w.orch.saveTSBinding(ctx, b))
	must(t, w.orch.tsFinishRemoval(ctx, nil, b, "")) // the connection is gone, the binding is free again
	if b, _, _ := w.orch.tsBindingOf(ctx); b.State != tsActive || b.ConnectorID != "" || !b.Uninstalling {
		t.Fatalf("binding = %+v", b)
	}
	w.orch.reconcileConnectors(ctx)
	if _, err := w.orch.extconn.Get(ctx, w.in.ID); !errorsIsNotFound(err) {
		t.Fatalf("the install stayed: %v", err)
	}
	if _, bound, _ := w.orch.tsBindingOf(ctx); bound {
		t.Fatal("the binding stayed")
	}
}

// A plain disconnect leaves the install; and a connection added meanwhile is never removed with an old uninstall.
func TestTSPlainDisconnectAndNewConnectionAreNotUninstalled(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	b, _, _ := w.orch.tsBindingOf(ctx)
	b.State = tsRemoving
	must(t, w.orch.saveTSBinding(ctx, b))
	must(t, w.orch.tsFinishRemoval(ctx, nil, b, ""))
	w.orch.reconcileConnectors(ctx)
	if _, err := w.orch.extconn.Get(ctx, w.in.ID); err != nil {
		t.Fatalf("a plain disconnect removed the install: %v", err)
	}
	// an uninstall intent, then a new connection: refused while it stands, and a binding that gained a connection drops it
	b, _, _ = w.orch.tsBindingOf(ctx)
	b.Uninstalling = true
	must(t, w.orch.saveTSBinding(ctx, b))
	if err := w.orch.tsGuardAdd(ctx, connectorKindPrefix+w.in.ID); err == nil {
		t.Fatal("a connection was added while the uninstall stands")
	}
	b.Uninstalling = false
	must(t, w.orch.saveTSBinding(ctx, b))
	w.connect(t)
	if b, _, _ := w.orch.tsBindingOf(ctx); b.Uninstalling || b.ConnectorID == "" {
		t.Fatalf("binding = %+v", b)
	}
	w.orch.reconcileConnectors(ctx)
	if _, err := w.orch.extconn.Get(ctx, w.in.ID); err != nil {
		t.Fatalf("the new connection's install was removed: %v", err)
	}
}

// The beat's resume finds a connection added since it looked: it stops and removes nothing.
func TestTSResumeLeavesAConnectionAddedMeanwhile(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.WithValue(context.Background(), resumeKey{}, true)
	for _, flag := range []bool{false, true} {
		b, _, _ := w.orch.tsBindingOf(ctx)
		b.Uninstalling = flag
		must(t, w.orch.saveTSBinding(ctx, b))
		if _, err := w.orch.removeConnectorInstall(ctx, nil, nil, w.in.ID, false, true); err != nil {
			t.Fatal(err)
		}
		b, bound, _ := w.orch.tsBindingOf(ctx)
		if !bound || b.ConnectorID == "" || b.Uninstalling != flag {
			t.Fatalf("flag %t: binding = %+v", flag, b)
		}
		if _, err := w.orch.extconn.Get(ctx, w.in.ID); err != nil {
			t.Fatalf("flag %t: install removed: %v", flag, err)
		}
	}
}

// A caller that fails its check never touches the intent of an uninstall in progress.
func TestTSRefusedCallerKeepsTheUninstallIntent(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	b, _, _ := w.orch.tsBindingOf(ctx)
	b.Uninstalling = true
	must(t, w.orch.saveTSBinding(ctx, b))
	if _, err := w.orch.removeConnectorInstall(ctx, &Principal{User: User{ID: "u-nobody"}}, nil, w.in.ID, false, false); err == nil {
		t.Fatal("the uninstall of a stranger went through")
	}
	if b, _, _ := w.orch.tsBindingOf(ctx); !b.Uninstalling {
		t.Fatalf("binding = %+v", b)
	}
}

// A resumed uninstall that fails stopping the container leaves the intent for the next beat.
func TestTSResumeFailureKeepsTheIntent(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	b, _, _ := w.orch.tsBindingOf(ctx)
	b.State, b.Uninstalling = tsRemoving, true
	must(t, w.orch.saveTSBinding(ctx, b))
	must(t, w.orch.tsFinishRemoval(ctx, nil, b, ""))
	boom := map[string]error{"RemoveNetwork(stackr-xconn-" + w.in.ID + ")": errors.New("daemon busy")}
	w.wFake.Edit(func() { w.wFake.Err = boom })
	w.ctlFake.Edit(func() { w.ctlFake.Err = boom })
	w.orch.reconcileConnectors(ctx)
	if !w.orch.tsUninstallMarked(ctx, w.in.ID) { // the binding went with the drop: the marker is the intent
		t.Fatal("no intent left after the failed resume")
	}
	w.wFake.Edit(func() { w.wFake.Err = nil })
	w.ctlFake.Edit(func() { w.ctlFake.Err = nil })
	w.orch.reconcileConnectors(ctx)
	if _, err := w.orch.extconn.Get(ctx, w.in.ID); !errorsIsNotFound(err) {
		t.Fatalf("the install stayed: %v", err)
	}
}

// A removal begun by the version before the flag existed (removing, no flag) still ends in the uninstall.
func TestTSOldRemovingBindingIsUninstalled(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	b, _, _ := w.orch.tsBindingOf(ctx)
	b.State, b.Uninstalling = tsRemoving, false
	must(t, w.orch.saveTSBinding(ctx, b))
	must(t, w.orch.conns.Remove(ctx, nil, w.cn))
	w.orch.reconcileConnectors(ctx)
	if _, err := w.orch.extconn.Get(ctx, w.in.ID); !errorsIsNotFound(err) {
		t.Fatalf("the install stayed: %v", err)
	}
}
