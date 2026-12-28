package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/wgapply"
	"github.com/FyrmForge/stackr/internal/worker"
)

type noRunner struct{}

func (noRunner) Run(context.Context, []byte, string, ...string) ([]byte, error) { return nil, nil }

// heldMesh is a state dir holding a saved mesh that blocks one range.
func heldMesh(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	spec := worker.MeshSpec{Hold: true, Ladders: []worker.LadderSpec{{}}}
	spec.Ladders[0].Subject.Sources = []string{"10.208.7.0/24"}
	spec.Ladders[0].Subject.PrefBase = 10014
	b, err := json.Marshal(spec)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(dir, worker.MeshFile), b, 0o600))
	return dir
}

// ctlMesh is a mesh wired as startMesh wires it, with self as the
// controller's own node.
func ctlMesh(o *Orchestrator, st *store.Store, ctlID string, self MeshNode, dir string) *meshSvc {
	m := newMeshSvc(st, o.meshNodes(ctlID, self, dir))
	m.ctlID, m.saved = ctlID, savedMesh(dir)
	return m
}

// Only the controller is left and its saved mesh holds a range: boot applies,
// and an empty spec is applied once when nothing needs a ladder.
func TestMeshLoneControllerAppliesSavedSpec(t *testing.T) {
	t.Parallel()
	w := quietWorld(t)
	ctx := context.Background()
	ctl, err := w.orch.controllerID(ctx)
	must(t, err)
	dir := heldMesh(t)
	rec := &wgapply.Recorder{}
	srv := worker.New(worker.Config{DockerSock: dir + "/no.sock", StateDir: dir, Runner: noRunner{},
		Mesh: worker.MeshConfig{WG: rec}})
	t.Cleanup(srv.Stop)
	m := ctlMesh(w.orch, w.orch.store, ctl, localMesh{srv}, dir)

	must(t, m.Sync(ctx, "", true))
	has, err := worker.HasSavedMesh(dir)
	must(t, err)
	if has || len(rec.Applied) != 1 {
		t.Fatalf("saved mesh still holds (%v), applies %d", has, len(rec.Applied))
	}
	must(t, m.Sync(ctx, "", true))
	if len(rec.Applied) != 1 {
		t.Errorf("a plain single server got another apply: %d", len(rec.Applied))
	}
}

// An env with no exit left is blocked on a lone controller too, also before
// its containers start; an env with no exit set keeps its own line.
func TestMeshLoneControllerBlocksExitlessEnv(t *testing.T) {
	t.Parallel()
	w := quietWorld(t)
	ctx := context.Background()
	ctl, err := w.orch.controllerID(ctx)
	must(t, err)
	must(t, w.st.Environments.SetSubnet(ctx, w.env, "10.208.7.0/24"))
	self := &fakeMeshNode{}
	dir := t.TempDir()
	m := ctlMesh(w.orch, w.orch.store, ctl, self, dir)
	must(t, m.Sync(ctx, "", true))
	if len(self.pushed) != 0 {
		t.Fatalf("no exit set, yet pushed: %+v", self.pushed)
	}
	must(t, w.st.ExitLadders.Set(ctx, ScopeEnv, w.env, []string{"no-such-placement"}))
	o := &Orchestrator{store: w.orch.store, mesh: m} // its own: the running one is not written to
	m.nodes = o.meshNodes(ctl, self, dir)
	o.ensureMesh(docker.WithNode(ctx, ctl))
	if len(self.pushed) != 1 || len(self.pushed[0].Ladders) != 1 || len(self.pushed[0].Ladders[0].Rungs) != 0 {
		t.Fatalf("pushed = %+v", self.pushed)
	}
}

type brokenMembers struct{ store.OperatedMemberStore }

func (brokenMembers) List(context.Context) ([]store.OperatedMember, error) {
	return nil, errors.New("disk on fire")
}

// A plan that fails still gives the controller its saved mesh, once.
func TestMeshFailedPlanAppliesSavedSpec(t *testing.T) {
	t.Parallel()
	w := quietWorld(t)
	ctx := context.Background()
	ctl, err := w.orch.controllerID(ctx)
	must(t, err)
	broken := &store.Store{Tables: w.orch.store.Tables}
	broken.OperatedMembers = brokenMembers{}
	self := &fakeMeshNode{}
	m := ctlMesh(w.orch, broken, ctl, self, heldMesh(t))
	for range 2 {
		if err := m.Sync(ctx, "", true); err == nil {
			t.Fatal("plan did not fail")
		}
	}
	if len(self.pushed) != 1 || len(self.pushed[0].Ladders) != 1 {
		t.Fatalf("pushed = %+v", self.pushed)
	}
}

// The worker that was the only exit is forgotten: the controller still gets a
// spec with an empty ladder for that env. A failing worker push does not keep
// it from the controller.
func TestForgetOnlyExitMeshSpec(t *testing.T) {
	// not parallel: it swaps hostUninstall
	n := newTwoNodes(t, withNoMeshNodes())
	ctx := context.Background()
	seedNode(t, n, "h4", `["egress"]`, "10.210.0.0/16")
	addPlacement(t, n, "h4", "h4", true)
	other := secondCtlEnv(t, n)
	subnet(t, n.st, n.dev.ID, "10.208.7.0/24")
	subnet(t, n.st, other.ID, "10.208.8.0/24")
	must(t, n.orch.SetExits(ctx, nodeExitAdmin(), ScopeEnv, n.dev.ID, []string{"h4"}))
	forgetNow(t, n, "h4")

	w1 := mustNode(t, n, "w1")
	w1.WGAddress, w1.WGPublicKey = "10.207.255.7", "wgkey-w1" // on the mesh, so it gets a push
	must(t, n.st.Nodes.Update(ctx, w1))

	self := &fakeMeshNode{}
	m := ctlMesh(n.orch, n.orch.store, n.ctl.ID, self, t.TempDir())
	nodes := m.nodes
	m.nodes = func(id string) (MeshNode, bool) {
		if id == "w1" {
			return &fakeMeshNode{fail: errors.New("offline")}, true
		}
		return nodes(id)
	}
	if err := m.Sync(ctx, "", true); err == nil {
		t.Fatal("the worker push did not fail")
	}
	dev, err := n.st.Environments.Get(ctx, n.dev.ID)
	must(t, err)
	rest, err := n.st.Environments.Get(ctx, other.ID)
	must(t, err)
	if len(self.pushed) != 1 {
		t.Fatalf("controller pushes = %d", len(self.pushed))
	}
	var srcs []string
	for _, l := range self.pushed[0].Ladders {
		srcs = append(srcs, l.Subject.Sources...)
		if len(l.Rungs) != 0 {
			t.Errorf("rungs = %+v", l.Rungs)
		}
	}
	if !slices.Contains(srcs, dev.Subnet) || slices.Contains(srcs, rest.Subnet) {
		t.Errorf("ladders for %v; want %s and not %s", srcs, dev.Subnet, rest.Subnet)
	}
}

// The preview names inherited exits and the default exit.
func TestForgetExitsNamesWhatLosesInternet(t *testing.T) {
	t.Parallel()
	n := newTwoNodes(t, withNoMeshNodes())
	ctx := context.Background()
	adm := nodeExitAdmin()
	seedNode(t, n, "h4", `["egress"]`, "10.210.0.0/16")
	addPlacement(t, n, "h4", "h4", true)

	got, err := n.orch.ForgetExits(ctx, "h4")
	must(t, err)
	if got.Lost == nil || got.NoInternet == nil || len(got.NoInternet) != 0 || got.DefaultExit {
		t.Fatalf("nothing set: %+v", got)
	}
	for _, sc := range [][2]string{{ScopeStack, n.stack}, {ScopeOrg, acmeID(t, n)}} {
		must(t, n.orch.SetExits(ctx, adm, sc[0], sc[1], []string{"h4"}))
		got, err = n.orch.ForgetExits(ctx, "h4")
		must(t, err)
		if !slices.Contains(got.NoInternet, "acme/shop/dev") || got.DefaultExit {
			t.Errorf("%s: %+v", sc[0], got)
		}
		must(t, n.orch.SetExits(ctx, adm, sc[0], sc[1], nil))
	}
	_, err = n.orch.SetDefaultExit(ctx, adm, "h4")
	must(t, err)
	got, err = n.orch.ForgetExits(ctx, "h4")
	must(t, err)
	if !got.DefaultExit || !slices.Contains(got.NoInternet, "acme/shop/dev") {
		t.Errorf("default: %+v", got)
	}
}

// A placement may still name a server that was forgotten. On a lone server
// nothing was enforced, so its rung goes; beside another server that env had
// no internet, and clearing the rung would let it out.
func TestExitUpgradeRungOnAForgottenServer(t *testing.T) {
	t.Parallel()
	n := newTwoNodes(t, withNoMeshNodes())
	ctx := context.Background()
	p := addPlacement(t, n, "old", "h9", true)
	must(t, n.st.ExitLadders.Set(ctx, ScopeEnv, n.dev.ID, []string{p.ID}))

	must(t, clearDeadExits(ctx, n.st))
	if _, own := exitOf(t, n.st, n.dev.ID); own {
		t.Error("two servers: the upgrade opened the own line")
	}
	must(t, n.st.Nodes.Delete(ctx, "w1"))
	must(t, clearDeadExits(ctx, n.st))
	if _, own := exitOf(t, n.st, n.dev.ID); !own {
		t.Error("lone server: the upgrade took an env's internet")
	}
}

// A default exit that is still rejoining is not gone: the upgrade keeps it.
func TestExitUpgradeKeepsRejoiningDefault(t *testing.T) {
	t.Parallel()
	n := newTwoNodes(t, withNoMeshNodes())
	ctx := context.Background()
	must(t, n.st.Nodes.Create(ctx, store.Node{ID: "rj", Name: "rj", Slug: "rj", Role: node.Worker,
		Tags: `["egress"]`, Status: node.StatusPending, WGAddress: "10.209.0.9", CreatedAt: time.Now()}))
	must(t, n.st.Settings.Set(ctx, settingDefaultExit, "rj"))

	must(t, clearDeadExits(ctx, n.st))
	if id, set, _ := n.st.Settings.Get(ctx, settingDefaultExit); !set || id != "rj" {
		t.Errorf("rejoining default exit was cleared: %q %v", id, set)
	}
}

// A long list of cleared exits keeps its count in the notice, and every name
// stays in the security log: the notice itself is cut by oneLine.
func TestExitUpgradeNoticeKeepsEveryName(t *testing.T) {
	t.Parallel()
	n := newTwoNodes(t, withNoMeshNodes())
	ctx := context.Background()
	must(t, n.st.Nodes.Delete(ctx, "w1"))
	var ids []string
	for i := range 12 {
		p := addPlacement(t, n, fmt.Sprintf("old-placement-%02d-with-a-long-environment-path", i), "h9", true)
		ids = append(ids, p.ID)
	}
	must(t, n.st.ExitLadders.Set(ctx, ScopeEnv, n.dev.ID, ids))

	must(t, clearDeadExits(ctx, n.st))
	raw, ok, err := n.st.Settings.Get(ctx, problemKey(alertExitStale))
	must(t, err)
	var row problemRow
	must(t, json.Unmarshal([]byte(raw), &row))
	if !ok || !strings.Contains(row.Message, "12") || strings.Contains(row.Message, "…") {
		t.Errorf("notice does not show the count: %q", row.Message)
	}
	evs, err := securitylog.New(n.st.SecurityEvents).List(ctx, securitylog.Filter{})
	must(t, err)
	found := false
	for _, e := range evs {
		found = found || strings.Contains(e.Detail, "old-placement-11-")
	}
	if !found {
		t.Error("security log lost the names of the cleared exits")
	}
}
