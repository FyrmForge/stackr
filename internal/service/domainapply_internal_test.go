package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
)

// A deleted domain's state goes at the next prune.
func TestDomainApplyPrune(t *testing.T) {
	var a domainApply
	a.set("d", applyState{why: "Proxy update failed on edge.", gen: 5, fin: true})
	a.set("p", applyState{})
	a.prune(func() (map[string]bool, bool) { return map[string]bool{"p": true}, true })
	if _, ok := a.state["d"]; ok {
		t.Error("a deleted domain's state stayed")
	}
	if _, ok := a.state["s"]; ok {
		t.Error("a clean later run left the soft retry wait")
	}
	if _, ok := a.state["p"]; !ok {
		t.Error("a live domain's state went")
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
