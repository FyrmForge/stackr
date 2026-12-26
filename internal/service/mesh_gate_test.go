package service

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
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

// A failed apply may have changed the node's rules: the deploy after it tries
// the apply again, and is refused when that fails too.
func TestMeshGateRetriesAfterFailedApply(t *testing.T) {
	t.Parallel()
	n, fakes := gateFix(t)
	must(t, n.m.Sync(context.Background(), "", true))
	fakes["w1"].fail = errors.New("wg down")
	_ = n.m.Sync(context.Background(), "", true)
	if err := gateDeploy(t, n); !errors.Is(err, errs.ErrRefused) {
		t.Fatalf("deploy after a failed apply: %v", err)
	}
	if c := gateCreates(n); c != 0 {
		t.Fatalf("containers created: %d", c)
	}
	fakes["w1"].fail = nil
	if err := gateDeploy(t, n); err != nil {
		t.Fatalf("deploy after the retry: %v", err)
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

// The plan fails, so no apply is known: the forced env is refused.
func TestMeshGateRefusesWhenPlanFails(t *testing.T) {
	t.Parallel()
	n, _ := gateFix(t)
	broken := &store.Store{Tables: n.st.Tables}
	broken.OperatedMembers = brokenMembers{}
	n.m.st = broken
	if err := gateDeploy(t, n); !errors.Is(err, errs.ErrRefused) {
		t.Fatalf("deploy with a failing plan: %v", err)
	}
	if c := gateCreates(n); c != 0 {
		t.Fatalf("containers created: %d", c)
	}
}

// The node has no mesh client: nothing is known, so the forced env is refused.
func TestMeshGateRefusesWhenClientUnavailable(t *testing.T) {
	t.Parallel()
	n, fakes := gateFix(t)
	delete(fakes, "w1")
	if err := gateDeploy(t, n); !errors.Is(err, errs.ErrRefused) {
		t.Fatalf("deploy without a client: %v", err)
	}
	if c := gateCreates(n); c != 0 {
		t.Fatalf("containers created: %d", c)
	}
}

// A healthy node is synced by the gate itself: a first start and a start after
// a panel restart (no ruled state) are not refused, and the rules get pushed.
func TestMeshGateSyncsOnFirstStartAndRestart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n, fakes := gateFix(t)
	if err := n.orch.runGateTile(ctx, n.edgeT.ID); err != nil {
		t.Fatalf("first start: %v", err)
	}
	if len(fakes["w1"].pushed) == 0 {
		t.Fatal("first start pushed no rules")
	}
	n.m.mu.Lock()
	n.m.ruled, n.m.pushed = map[string]map[string]bool{}, map[string][32]byte{}
	n.m.mu.Unlock()
	if err := gateDeploy(t, n); err != nil {
		t.Fatalf("deploy after restart: %v", err)
	}
	if err := n.orch.runGateTile(ctx, n.edgeT.ID); err != nil {
		t.Fatalf("run after restart: %v", err)
	}
}

// An env that does not use another server's line is never pushed for.
func TestMeshGateNotForcedNeverPushes(t *testing.T) {
	t.Parallel()
	for name, ladder := range map[string][]string{"own rung": {"w1"}, "no ladder": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			n, fakes := gateFix(t)
			must(t, n.st.ExitLadders.Set(ctx, ScopeEnv, n.edge.ID, ladder))
			if err := n.orch.runGateTile(ctx, n.edgeT.ID); err != nil {
				t.Fatalf("gate: %v", err)
			}
			if len(fakes["w1"].pushed) != 0 {
				t.Fatalf("pushed %d specs for an env that is not forced", len(fakes["w1"].pushed))
			}
		})
	}
}

// quietMeshNode takes each push but answers no facts, so what a test knows of
// the node stays.
type quietMeshNode struct{ fakeMeshNode }

func (*quietMeshNode) Facts(context.Context) (worker.Facts, error) {
	return worker.Facts{}, errors.New("no facts")
}

// fakeMeshNodes gives every node a mesh client that takes each push.
func fakeMeshNodes() MeshNodes {
	var mu sync.Mutex
	fakes := map[string]MeshNode{}
	return func(id string) (MeshNode, bool) {
		mu.Lock()
		defer mu.Unlock()
		if fakes[id] == nil {
			fakes[id] = &quietMeshNode{}
		}
		return fakes[id], true
	}
}

// A new env (no subnet yet) is not refused at the job's start: its first
// deploy makes the network, and the check before the container start reads
// the env again.
func TestMeshGateEmptySubnetFirstDeployStarts(t *testing.T) {
	t.Parallel()
	n, _ := gateFix(t)
	must(t, n.st.Environments.SetSubnet(context.Background(), n.edge.ID, ""))
	n.wFake.StrictNets = true // a network needs its subnet from the node's range
	if err := gateDeploy(t, n); err != nil {
		t.Fatalf("first deploy: %v", err)
	}
	if c := gateCreates(n); c == 0 {
		t.Fatal("no container created")
	}
}

// The same first deploy with the node's apply failing creates no container.
func TestMeshGateEmptySubnetLateCheckRefuses(t *testing.T) {
	t.Parallel()
	n, fakes := gateFix(t)
	must(t, n.st.Environments.SetSubnet(context.Background(), n.edge.ID, ""))
	n.wFake.StrictNets = true
	fakes["w1"].fail = errors.New("wg down")
	err := gateDeploy(t, n)
	if !errors.Is(err, errs.ErrRefused) {
		t.Fatalf("first deploy with a failing apply: %v", err)
	}
	if c := gateCreates(n); c != 0 {
		t.Fatalf("containers created: %d", c)
	}
}
