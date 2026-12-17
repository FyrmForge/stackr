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
