package main

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

// A replaced device is reported once with its name, mode and what retire did,
// so stackr can leave the owner a note for a node it could not delete.
func TestRetiredDeviceIsReportedOnce(t *testing.T) {
	r, _, s, _ := tsRuntime(t)
	rec := &statusRec{}
	r.St = rec
	s.Mode = modeHeadscale // Headscale: nothing is deleted through an API
	old, pend := stubNode(t, s, "nOLD", new(int)), stubNode(t, s, "nNEW", new(int))
	old.selfFn = func(context.Context) (string, string) { return "nOLD", "old-name" }
	r.node, r.pending = old, pend
	if err := r.adopt(context.Background(), testKey, s); err != nil {
		t.Fatal(err)
	}
	r.retire(context.Background())
	r.post(context.Background(), Status{Phase: "joined"})
	if g := rec.last; g.RetiredName != "old-name" || g.RetiredMode != modeHeadscale || !g.RetiredLoggedOut || g.RetiredDeleted {
		t.Fatalf("status = %+v", g)
	}
	r.post(context.Background(), Status{Phase: "joined", DeviceName: "x"})
	if rec.last.RetiredName != "" {
		t.Fatalf("sent again: %+v", rec.last)
	}
}

// The control server out of reach for over a minute is a warning, cleared when it answers; Check now says so too.
func TestControlLostWarnsAfterGraceAndClears(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(testKey)
	r, _, raw := headscaleTagRuntime(t, "Running", []string{"tag:stackr"})
	rec := &statusRec{}
	r.St, r.Warn = rec, newWarner(rec)
	online := false
	r.node.ctrlFn = func(context.Context) (bool, bool) { return online, true }
	h := &Handoff{State: "run", Settings: raw, StateKey: key}
	r.run(context.Background(), h)
	if _, has := rec.set[wControl]; has || r.ControlLost() != "" {
		t.Fatalf("warned at once: %v", rec.set)
	}
	r.ctrlDown = time.Now().Add(-2 * controlGrace)
	r.run(context.Background(), h)
	if !strings.Contains(rec.set[wControl], "Can't reach Headscale") || r.ControlLost() == "" {
		t.Fatalf("no warning: %v", rec.set)
	}
	s := &Server{RT: r}
	if _, err := s.validate(context.Background(), wireReq{Settings: raw}); err == nil || !strings.Contains(err.Error(), "Can't reach Headscale") {
		t.Fatalf("check now = %v", err)
	}
	online = true
	r.run(context.Background(), h)
	if _, has := rec.set[wControl]; has || r.ControlLost() != "" {
		t.Fatalf("not cleared: %v", rec.set)
	}
}

// A pass that ends before it looks at the control server (state unusable) says
// nothing of it: the old outage's text no longer refuses Check now, and its clock restarts.
func TestControlLostForgottenByPassThatDoesNotLook(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(testKey)
	r, _, raw := headscaleTagRuntime(t, "Running", []string{"tag:stackr"})
	rec := &statusRec{}
	r.St, r.Warn = rec, newWarner(rec)
	r.node.ctrlFn = func(context.Context) (bool, bool) { return false, true }
	r.ctrlDown = time.Now().Add(-2 * controlGrace)
	r.run(context.Background(), &Handoff{State: "run", Settings: raw, StateKey: key})
	if r.ControlLost() == "" {
		t.Fatal("no warning to forget")
	}
	r.run(context.Background(), &Handoff{State: "run", Settings: raw, StateKey: "bad"})
	if r.ControlLost() != "" || !r.ctrlDown.IsZero() {
		t.Fatalf("outage kept: %q %v", r.ControlLost(), r.ctrlDown)
	}
}
