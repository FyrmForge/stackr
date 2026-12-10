package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
)

// A failure ends only with a clean run that started after it was recorded:
// not one already going, not one that left a node unpushed.
func TestDomainApplySettled(t *testing.T) {
	var a domainApply
	a.set("d", "Proxy update failed on edge.", 5, true)
	a.set("p", "", 0, false) // applying: never ended by a run
	a.set("s", "", 5, true)  // applying, a soft node unpushed: a clean later run ends it
	a.set("n", "Records are taken.", 0, false)
	a.settled(5, true)
	a.settled(6, false)
	if st := a.state["d"]; st.why == "" {
		t.Fatal("a stale or unclean run ended the failure")
	}
	a.settled(6, true)
	if _, ok := a.state["d"]; ok {
		t.Error("a clean later run left the failure")
	}
	if _, ok := a.state["s"]; ok {
		t.Error("a clean later run left the soft retry wait")
	}
	if _, ok := a.state["p"]; !ok {
		t.Error("a run ended an applying row")
	}
	if _, ok := a.state["n"]; !ok {
		t.Error("a clean push ended a DNS failure")
	}
	a.prune(func() (map[string]bool, bool) { return map[string]bool{}, true })
	if len(a.state) != 0 {
		t.Errorf("a deleted domain's state stayed: %v", a.state)
	}
}

// A DNS error keeps its own short text; only a node's failed push says
// "Proxy update failed"; anything else is a plain line.
func TestDomainApplyShortWhy(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	np := &NoPublicIP{Node: "edge", Hosts: []string{"a.io"}}
	if got := w.orch.shortWhy(ctx, errors.Join(np)); !strings.Contains(got, "no public IP") || strings.Contains(got, "Proxy") {
		t.Errorf("dns error: %q", got)
	}
	if got := w.orch.shortWhy(ctx, &domain.NodePushError{Node: "gone", Err: errors.New("boom")}); got != "Proxy update failed on a node." {
		t.Errorf("push error: %q", got)
	}
	if got := w.orch.shortWhy(ctx, errors.New("secret detail")); got != "Update failed." {
		t.Errorf("other error: %q", got)
	}
}
