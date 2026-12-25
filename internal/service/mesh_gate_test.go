package service

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// gateFix: the edge env runs on w1 and exits through the controller. Each
// node's mesh push is a fake the test can make fail.
func gateFix(t *testing.T) (*pmFix, map[string]*fakeMeshNode) {
	t.Helper()
	ctx := context.Background()
	n := newPMFix(t)
	must(t, n.st.Environments.SetSubnet(ctx, n.edge.ID, "10.209.7.0/24"))
	w1, err := n.st.Nodes.Get(ctx, "w1")
	must(t, err)
	w1.Tags = `["storage","egress"]` // an own line needs the node's own egress
	must(t, n.st.Nodes.Update(ctx, w1))
	n.wFake.RunID = "new" // what the node answers when edge's container starts
	n.wFake.Details = map[string]docker.Detail{"new": {Running: true, Networks: map[string]string{n.edge.Network: "10.209.0.2"}}}
	fakes := map[string]*fakeMeshNode{n.ctl.ID: {}, "w1": {}}
	n.m.nodes = func(id string) (MeshNode, bool) { f, ok := fakes[id]; return f, ok }
	must(t, n.st.ExitLadders.Set(ctx, ScopeEnv, n.edge.ID, []string{n.ctl.ID}))
	return n, fakes
}

// gateDeploy runs the edge tile's deploy job, as the job runner does.
func gateDeploy(t *testing.T, n *pmFix) error {
	t.Helper()
	j := store.Job{Kind: string(kindDeploy), Payload: `{"tile_id":"` + n.edgeT.ID + `"}`}
	return n.orch.handlers()[kindDeploy](context.Background(), &jobs.Run{Job: j, Log: io.Discard})
}

// gateCreates counts the containers the node was asked to start.
func gateCreates(n *pmFix) int {
	return len(n.wFake.Specs)
}

// A forced env whose rules never landed on its node does not start.
func TestMeshGateRefusesForcedEnvNeverRuled(t *testing.T) {
	t.Parallel()
	n, fakes := gateFix(t)
	fakes["w1"].fail = errors.New("wg down")
	_ = n.m.Sync(context.Background(), "", true)
	err := gateDeploy(t, n)
	if !errors.Is(err, errs.ErrRefused) || !strings.Contains(err.Error(), "edge must use another server's internet") {
		t.Fatalf("deploy: %v", err)
	}
	if c := gateCreates(n); c != 0 {
		t.Fatalf("containers created: %d", c)
	}
}

// Rules that landed in an earlier apply hold: a later failed apply does not refuse.
func TestMeshGateKeepsEnvRuledByEarlierApply(t *testing.T) {
	t.Parallel()
	n, fakes := gateFix(t)
	must(t, n.m.Sync(context.Background(), "", true))
	fakes["w1"].fail = errors.New("wg down")
	_ = n.m.Sync(context.Background(), "", true)
	if err := gateDeploy(t, n); errors.Is(err, errs.ErrRefused) {
		t.Fatalf("deploy refused: %v", err)
	}
	if c := gateCreates(n); c == 0 {
		t.Fatal("no container created")
	}
}

// An env with its own rung, or with no ladder, keeps its own line: it starts.
func TestMeshGateIgnoresEnvWithOwnLine(t *testing.T) {
	t.Parallel()
	for name, ladder := range map[string][]string{"own rung": {"w1"}, "no ladder": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n, fakes := gateFix(t)
			must(t, n.st.ExitLadders.Set(context.Background(), ScopeEnv, n.edge.ID, ladder))
			fakes["w1"].fail = errors.New("wg down")
			_ = n.m.Sync(context.Background(), "", true)
			if err := gateDeploy(t, n); errors.Is(err, errs.ErrRefused) {
				t.Fatalf("deploy refused: %v", err)
			}
			if c := gateCreates(n); c == 0 {
				t.Fatal("no container created")
			}
		})
	}
}

// Once the rules land, the refused env starts.
func TestMeshGateLiftsWhenRulesLand(t *testing.T) {
	t.Parallel()
	n, fakes := gateFix(t)
	fakes["w1"].fail = errors.New("wg down")
	_ = n.m.Sync(context.Background(), "", true)
	if err := gateDeploy(t, n); !errors.Is(err, errs.ErrRefused) {
		t.Fatalf("deploy before rules: %v", err)
	}
	fakes["w1"].fail = nil
	must(t, n.m.Sync(context.Background(), "", true))
	if err := gateDeploy(t, n); errors.Is(err, errs.ErrRefused) {
		t.Fatalf("deploy after rules: %v", err)
	}
	if c := gateCreates(n); c == 0 {
		t.Fatal("no container created")
	}
}

// A failed apply on the exit's node does not refuse the env on its own node.
func TestMeshGateIgnoresFailureOnExitNode(t *testing.T) {
	t.Parallel()
	n, fakes := gateFix(t)
	must(t, n.m.Sync(context.Background(), "", true))
	fakes[n.ctl.ID].fail = errors.New("wg down")
	_ = n.m.Sync(context.Background(), "", true)
	if err := gateDeploy(t, n); errors.Is(err, errs.ErrRefused) {
		t.Fatalf("deploy refused: %v", err)
	}
}

// The first push is the deploy's own: the check right before the start sees it fail.
func TestMeshGateSeesTheDeploysOwnPushFail(t *testing.T) {
	t.Parallel()
	n, fakes := gateFix(t)
	fakes["w1"].fail = errors.New("wg down")
	if err := gateDeploy(t, n); !errors.Is(err, errs.ErrRefused) {
		t.Fatalf("deploy: %v", err)
	}
	if c := gateCreates(n); c != 0 {
		t.Fatalf("containers created: %d", c)
	}
}

// Rules that still allow the own line do not cover an env that lost it.
func TestMeshGateRefusesEnvThatLostItsOwnLine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n, fakes := gateFix(t)
	must(t, n.st.ExitLadders.Set(ctx, ScopeEnv, n.edge.ID, []string{n.ctl.ID, "w1"}))
	must(t, n.m.Sync(ctx, "", true))
	must(t, n.st.ExitLadders.Set(ctx, ScopeEnv, n.edge.ID, []string{n.ctl.ID}))
	fakes["w1"].fail = errors.New("wg down")
	if err := gateDeploy(t, n); !errors.Is(err, errs.ErrRefused) {
		t.Fatalf("deploy: %v", err)
	}
}
