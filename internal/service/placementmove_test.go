package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/mesh"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/planfile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

func pmConflict(err error) bool { _, ok := errs.IsConflict(err); return ok }
func pmInvalid(err error) bool  { _, ok := errs.IsInvalid(err); return ok }

type pmFix struct {
	*twoNodes
	admin *Principal
	eu    store.Placement // on the controller, holds dev
	m     *meshSvc
}

func pmAdmin() *Principal {
	return &Principal{User: User{ID: "u-admin"}, Access: authz.User{ID: "u-admin", Active: true, Admin: true}}
}

func (n *pmFix) placement(t *testing.T, name, nodeID string) store.Placement {
	t.Helper()
	p := store.Placement{ID: uuid.NewString(), Name: name, NodeID: nodeID, OpenToAll: true, CreatedAt: time.Now().UTC()}
	must(t, n.st.Placements.Create(context.Background(), p))
	return p
}

// newPMFix is two nodes, placement eu on the controller holding dev, w1 with
// the storage tag, and a mesh that knows both nodes' facts.
func newPMFix(t *testing.T, opts ...Option) *pmFix {
	t.Helper()
	ctx := context.Background()
	var m *meshSvc
	n := &pmFix{twoNodes: newTwoNodes(t, append([]Option{withSetup(func(o *Orchestrator) {
		m = newMeshSvc(o.store, func(string) (MeshNode, bool) { return nil, false })
		ctlID, err := o.controllerID(context.Background())
		must(t, err)
		facts := worker.Facts{Arch: "amd64", DiskFree: 500 << 30, DiskTotal: 1000 << 30, MemFree: 8 << 30}
		m.facts[ctlID], m.facts["w1"] = facts, facts
		o.mesh = m
		o.runMesh = func() {} // a background sync would overwrite the seeded links
	})}, opts...)...), admin: pmAdmin()}
	n.m = m
	w1, err := n.st.Nodes.Get(ctx, "w1")
	must(t, err)
	w1.Tags, w1.WGAddress = `["storage"]`, mesh.ControllerTransit.Next().Next().String() // a live move reaches the node by its transit address
	must(t, n.st.Nodes.Update(ctx, w1))
	n.eu = n.placement(t, "eu", n.ctl.ID)
	must(t, n.st.Environments.SetPlacement(ctx, n.dev.ID, n.eu.ID))
	// what the target answers when dev lands on it
	n.ctlFake.RunID = "old"
	n.ctlFake.Details = map[string]docker.Detail{"old": {Running: true, Networks: map[string]string{n.dev.Network: "10.0.0.2"}}}
	n.wFake.RunID = "new"
	n.wFake.Details = map[string]docker.Detail{"new": {Running: true, Networks: map[string]string{n.dev.Network: "10.209.0.2"}}}
	return n
}

func failed(cs []planfile.Check) []string {
	var out []string
	for _, c := range cs {
		if !c.OK {
			out = append(out, c.Name)
		}
	}
	return out
}

// Each check fails alone, except the mesh link: a link to a node that is
// down was last measured while it was up, so it fails with that node.
func TestPlacementMoveChecksFailAlone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name, want string // want: the failed checks, comma separated
		arrange    func(t *testing.T, n *pmFix)
	}{
		{"all pass", "", func(*testing.T, *pmFix) {}},
		{"target online", "target online", func(t *testing.T, n *pmFix) {
			w1, _ := n.st.Nodes.Get(ctx, "w1")
			w1.Status = node.StatusOffline
			must(t, n.st.Nodes.Update(ctx, w1))
		}},
		{"mesh link", "", func(_ *testing.T, n *pmFix) {
			n.m.up = map[[2]string]bool{mesh.PairKey(n.ctl.ID, "w1"): false}
		}},
		{"tags", "tags", func(t *testing.T, n *pmFix) {
			must(t, n.st.IngressPicks.Set(ctx, "env", n.dev.ID, n.eu.ID)) // eu is an ingress override
		}},
		{"disk", "disk", func(t *testing.T, n *pmFix) {
			must(t, n.st.Volumes.Create(ctx, store.Volume{ID: "v1", ScopeKind: "env", ScopeID: n.dev.ID, Slug: "data", Name: "data", CreatedAt: time.Now()}))
			n.ctlFake.Volumes = []docker.VolumeInfo{{Name: "data", SizeBytes: 5 << 30}}
			n.m.facts["w1"] = worker.Facts{Arch: "amd64", DiskFree: 1 << 30, DiskTotal: 100 << 30, MemFree: 8 << 30}
		}},
		{"memory", "memory", func(t *testing.T, n *pmFix) {
			tl := n.devT
			tl.MemLimitMB = 4096
			must(t, n.st.Tiles.Update(ctx, tl))
			n.m.facts["w1"] = worker.Facts{Arch: "amd64", DiskFree: 500 << 30, DiskTotal: 1000 << 30, MemFree: 1 << 30}
		}},
		{"cpu arch", "cpu arch", func(_ *testing.T, n *pmFix) {
			n.m.facts["w1"] = worker.Facts{Arch: "arm64", DiskFree: 500 << 30, DiskTotal: 1000 << 30, MemFree: 8 << 30}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			n, _ := backupMoveFixture(t, true)
			c.arrange(t, n)
			plan, err := n.orch.PlanPlacementMove(ctx, "eu", "w1")
			must(t, err)
			got := failed(plan.Checks)
			if strings.Join(got, ",") != c.want {
				t.Fatalf("failed = %v, want %q\n%+v", got, c.want, plan.Checks)
			}
			if plan.OK != (c.want == "") {
				t.Errorf("OK = %t", plan.OK)
			}
			if len(plan.Envs) != 1 || plan.From != n.ctl.Name || plan.To != "w1" || plan.OK && plan.Envs[0].Downtime != backupMoveDowntime {
				t.Errorf("plan = %+v", plan)
			}
		})
	}

	t.Run("source online", func(t *testing.T) {
		n := newPMFix(t)
		pw := n.placement(t, "edge-pl", "w1")
		must(t, n.st.Environments.SetPlacement(ctx, n.edge.ID, pw.ID))
		w1, _ := n.st.Nodes.Get(ctx, "w1")
		w1.Status = node.StatusOffline
		must(t, n.st.Nodes.Update(ctx, w1))
		plan, err := n.orch.PlanPlacementMove(ctx, "edge-pl", n.ctl.Name)
		must(t, err)
		if got := failed(plan.Checks); !slices.Equal(got, []string{"source online"}) {
			t.Fatalf("failed = %v\n%+v", got, plan.Checks)
		}
		if _, err := n.orch.MovePlacement(ctx, n.admin, "edge-pl", n.ctl.Name, "edge-pl", false); !pmConflict(err) {
			t.Errorf("a blocked move = %v, want a conflict", err)
		}
	})
}

func TestMovePlacementRequiresReviewedEnvironmentMoves(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	if _, err := n.orch.MovePlacement(ctx, n.admin, "eu", "w1", "nope", false); !pmInvalid(err) {
		t.Fatalf("wrong confirm = %v", err)
	}
	if _, err := n.orch.MovePlacement(ctx, nil, "eu", "w1", "eu", false); err == nil {
		t.Fatal("moved with no principal")
	}
	if j, err := n.orch.MovePlacement(ctx, n.admin, "eu", "w1", "eu", false); !pmConflict(err) || j.ID != "" {
		t.Fatalf("unreviewed placement change = %+v, %v", j, err)
	}
	e, err := n.st.Environments.Get(ctx, n.dev.ID)
	must(t, err)
	p, err := n.st.Placements.GetByName(ctx, "eu")
	must(t, err)
	if e.NodeID != n.ctl.ID || p.NodeID != n.ctl.ID {
		t.Fatalf("unreviewed move changed the placement: env=%q placement=%q", e.NodeID, p.NodeID)
	}
	if st, err := n.orch.PlacementMove(ctx, "eu"); st != nil || err != nil {
		t.Fatalf("unreviewed move created a record: %+v, %v", st, err)
	}
}

func TestMovePlacementNoEnvsRepointsAtOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	n.placement(t, "empty", n.ctl.ID)
	before := n.pushes.Load()
	j, err := n.orch.MovePlacement(ctx, n.admin, "empty", "w1", "empty", false)
	must(t, err)
	if j.ID != "" {
		t.Errorf("job = %+v, want none", j)
	}
	p, _ := n.st.Placements.GetByName(ctx, "empty")
	if p.NodeID != "w1" {
		t.Errorf("placement on %q", p.NodeID)
	}
	if st, _ := n.orch.PlacementMove(ctx, "empty"); st == nil || st.State != "done" {
		t.Errorf("status = %+v", st)
	}
	// an ingress pick on it now enters on w1: the routes went out with the repoint
	if n.pushes.Load() == before {
		t.Error("the repoint pushed no routes")
	}
}

// A legacy move already admitted before the new protocol can settle,
// including a rollback. A fresh attempt needs a new backup review.
func TestLegacyPlacementMoveFailureNeedsNewReview(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	n.wFake.Err = map[string]error{"Run": context.DeadlineExceeded}
	pm, err := n.orch.pmBegin(ctx, n.admin, n.eu, "w1", false)
	must(t, err)
	m, err := n.orch.moveFlow().Begin(ctx, move.Request{EnvID: n.dev.ID, From: n.ctl.ID, To: "w1"})
	must(t, err)
	m.PlacementMoveID = &pm.ID
	must(t, n.st.Moves.Update(ctx, m))
	j, err := n.orch.enqueueMove(ctx, m, n.admin.User.ID, n.admin.KeyID)
	must(t, err)
	if j = n.wait(t, j); j.State != job.Done {
		t.Fatalf("legacy move job = %s %q", j.State, j.Error)
	}
	p, _ := n.st.Placements.GetByName(ctx, "eu")
	e, _ := n.st.Environments.Get(ctx, n.dev.ID)
	if p.NodeID != n.ctl.ID || e.NodeID != n.ctl.ID {
		t.Fatalf("placement on %q, env on %q; want the controller", p.NodeID, e.NodeID)
	}
	st, err := n.orch.PlacementMove(ctx, "eu")
	must(t, err)
	if st == nil || st.State != "failed" || st.Error == "" || st.Done != 0 {
		t.Fatalf("status = %+v", st)
	}
	if _, err := n.orch.RetryPlacementMove(ctx, n.admin, "eu"); !pmConflict(err) {
		t.Fatalf("legacy retry without backup review = %v", err)
	}
}

// D6: a placement with no node gets one, and its waiting env deploys there.
func TestPlacementNodeSetDeploysWaitingEnvs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	wait := n.placement(t, "wait", "")
	must(t, n.st.Environments.SetNode(ctx, n.dev.ID, ""))
	must(t, n.st.Environments.SetPlacement(ctx, n.dev.ID, wait.ID))

	plan, err := n.orch.PlanPlacementMove(ctx, "wait", "w1")
	must(t, err)
	if !plan.OK || len(plan.Envs) != 1 || !strings.Contains(plan.Envs[0].Downtime, "waiting") || plan.From != "" {
		t.Fatalf("plan = %+v", plan)
	}
	if _, err := n.orch.MovePlacement(ctx, n.admin, "wait", "w1", "wait", false); err != nil {
		t.Fatal(err)
	}
	p, _ := n.st.Placements.GetByName(ctx, "wait")
	e, _ := n.orch.envs.Get(ctx, n.dev.ID)
	if p.NodeID != "w1" || e.NodeID != "w1" {
		t.Fatalf("placement on %q, env on %q; want w1", p.NodeID, e.NodeID)
	}
	js, err := n.st.Jobs.ListTouching(ctx, []string{n.devT.ID}, string(kindDeploy), 10)
	must(t, err)
	if len(js) != 1 {
		t.Fatalf("deploy jobs = %d, want 1", len(js))
	}
	n.wait(t, js[0])
	if err := n.orch.placementNodeSet(ctx, n.admin, wait.ID, "w1"); err == nil {
		t.Error("gave a node to a placement that has one")
	}
}

// D8: a repoint off a forgotten node rehomes the env, deploys it and queues
// the restore of its newest backup.
func TestMovePlacementRestoresAfterForget(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	must(t, n.st.ForgottenNodes.Create(ctx, store.ForgottenNode{ID: "gone", Name: "h3", ForgottenAt: time.Now()}))
	lost := n.placement(t, "lost", "gone")
	must(t, n.st.Environments.SetNode(ctx, n.edge.ID, "gone"))
	must(t, n.st.Environments.SetPlacement(ctx, n.edge.ID, lost.ID))
	must(t, n.st.Volumes.Create(ctx, store.Volume{ID: "v-lost", ScopeKind: "env", ScopeID: n.edge.ID, Slug: "data", Name: "data", CreatedAt: time.Now()}))
	vid := "v-lost"
	// no backup of data yet: the disk check fails overridably and names it
	plan, err := n.orch.PlanPlacementMove(ctx, "lost", "w1")
	must(t, err)
	if got := failed(plan.Checks); plan.OK || !slices.Equal(got, []string{"disk"}) || !plan.Checks[3].Overridable ||
		!strings.Contains(plan.Checks[3].Detail, "no backup for data; it starts empty") {
		t.Fatalf("restore with no backup: failed %v\n%+v", got, plan.Checks)
	}
	if _, err := n.orch.MovePlacement(ctx, n.admin, "lost", "w1", "lost", false); !pmInvalid(err) || !strings.Contains(err.Error(), "data") {
		t.Fatalf("restore with no backup, not acknowledged: %v", err)
	}
	must(t, n.st.BackupDests.Create(ctx, store.BackupDest{ID: "d", Kind: "s3", Name: "d", Endpoint: "e", Bucket: "b", AccessKey: "a", SecretKey: "s", CreatedAt: time.Now()}))
	must(t, n.st.BackupRuns.Create(ctx, store.BackupRun{ID: "r1", Kind: "volume", VolumeID: &vid, DestID: "d", Status: backup.Done, ObjectKey: "k.tar.age", CreatedAt: time.Now()}))

	plan, err = n.orch.PlanPlacementMove(ctx, "lost", "w1")
	must(t, err)
	if !plan.Restore || !plan.OK || plan.From != "h3" || len(plan.Envs) != 1 || plan.Envs[0].Bytes != -1 {
		t.Fatalf("plan = %+v", plan)
	}
	j, err := n.orch.MovePlacement(ctx, n.admin, "lost", "w1", "lost", false)
	must(t, err)
	if j.ID == "" {
		t.Fatal("no deploy job")
	}
	e, _ := n.orch.envs.Get(ctx, n.edge.ID)
	p, _ := n.st.Placements.GetByName(ctx, "lost")
	if e.NodeID != "w1" || p.NodeID != "w1" {
		t.Fatalf("env on %q, placement on %q; want w1", e.NodeID, p.NodeID)
	}
	pm, err := n.st.PlacementMoves.Latest(ctx, lost.ID)
	must(t, err)
	if pm.State != "done" || !pm.Restore || pm.Error != "" {
		t.Errorf("move row = %+v", pm)
	}
	rs, err := n.st.Jobs.ListByState(ctx, "queued", "running", "done", "failed", "waiting")
	must(t, err)
	// the restore comes first and holds the tile, so its deploy waits for it
	slices.Reverse(rs) // oldest first
	ri := slices.IndexFunc(rs, func(j store.Job) bool { return j.Kind == string(kindRestore) })
	di := slices.IndexFunc(rs, func(j store.Job) bool {
		return j.Kind == string(kindDeploy) && slices.Contains(j.LockSet, n.edgeT.ID)
	})
	switch {
	case ri < 0 || di < 0:
		t.Fatalf("restore at %d, deploy at %d among %d jobs", ri, di, len(rs))
	case ri > di:
		t.Errorf("the deploy was queued before the restore")
	case !slices.Contains(rs[ri].LockSet, n.edgeT.ID):
		t.Errorf("restore locks %v, not the tile %s", rs[ri].LockSet, n.edgeT.ID)
	}
}

// A restore whose volume has no backup goes on once acknowledged: the volume
// starts empty, the deploy's job log and the security log say so. A short
// disk is not overridable.
func TestMovePlacementStartEmpty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	must(t, n.st.ForgottenNodes.Create(ctx, store.ForgottenNode{ID: "gone", Name: "h3", ForgottenAt: time.Now()}))
	lost := n.placement(t, "lost", "gone")
	must(t, n.st.Environments.SetNode(ctx, n.edge.ID, "gone"))
	must(t, n.st.Environments.SetPlacement(ctx, n.edge.ID, lost.ID))
	must(t, n.st.Volumes.Create(ctx, store.Volume{ID: "v-lost", ScopeKind: "env", ScopeID: n.edge.ID, Slug: "data", Name: "data", CreatedAt: time.Now()}))

	// a second volume with a 10 GB backup that w1 has no room for
	must(t, n.st.Volumes.Create(ctx, store.Volume{ID: "v-big", ScopeKind: "env", ScopeID: n.edge.ID, Slug: "big", Name: "big", CreatedAt: time.Now()}))
	big := "v-big"
	must(t, n.st.BackupDests.Create(ctx, store.BackupDest{ID: "d", Kind: "s3", Name: "d", Endpoint: "e", Bucket: "b", AccessKey: "a", SecretKey: "s", CreatedAt: time.Now()}))
	must(t, n.st.BackupRuns.Create(ctx, store.BackupRun{ID: "r1", Kind: "volume", VolumeID: &big, DestID: "d", Status: backup.Done, ObjectKey: "k.tar.age", SizeBytes: 10 << 30, CreatedAt: time.Now()}))
	n.m.facts["w1"] = worker.Facts{Arch: "amd64", DiskFree: 1 << 30, DiskTotal: 100 << 30, MemFree: 8 << 30}
	plan, err := n.orch.PlanPlacementMove(ctx, "lost", "w1")
	must(t, err)
	if plan.Checks[3].OK || plan.Checks[3].Overridable {
		t.Fatalf("a short disk is overridable: %+v", plan.Checks[3])
	}
	if _, err := n.orch.MovePlacement(ctx, n.admin, "lost", "w1", "lost", true); !pmConflict(err) {
		t.Fatalf("short disk, acknowledged: %v", err)
	}
	n.m.facts["w1"] = worker.Facts{Arch: "amd64", DiskFree: 500 << 30, DiskTotal: 1000 << 30, MemFree: 8 << 30}

	j, err := n.orch.MovePlacement(ctx, n.admin, "lost", "w1", "lost", true)
	must(t, err)
	if e, _ := n.orch.envs.Get(ctx, n.edge.ID); e.NodeID != "w1" || j.ID == "" {
		t.Fatalf("env on %q, job %q", e.NodeID, j.ID)
	}
	js, err := n.st.Jobs.ListTouching(ctx, []string{n.edgeT.ID}, string(kindDeploy), 10)
	must(t, err)
	if len(js) != 1 {
		t.Fatalf("deploy jobs = %d, want 1", len(js))
	}
	var p tileJob
	must(t, json.Unmarshal([]byte(js[0].Payload), &p))
	if !strings.Contains(p.Note, "no backup for data; it starts empty") {
		t.Errorf("deploy note = %q", p.Note)
	}
	evs, err := n.orch.SecurityLog(ctx, SecurityFilter{Action: auditEnvRestore, TargetID: n.edge.ID})
	must(t, err)
	if !slices.ContainsFunc(evs, func(e SecurityEvent) bool { return strings.Contains(e.Detail, "no backup for data; it starts empty") }) {
		t.Errorf("env security log = %+v", evs)
	}
	evs, err = n.orch.SecurityLog(ctx, SecurityFilter{Action: auditPlacementMove, TargetID: lost.ID})
	must(t, err)
	if len(evs) != 1 || !strings.Contains(evs[0].Detail, "acknowledged: no backup for data") {
		t.Errorf("placement security log = %+v", evs)
	}
}

// An env stuck on a forgotten node can be cleaned up: a tile's volumes edit
// and a volume delete change the rows and send nothing to that node.
func TestForgottenNodeEditsAreRecordOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	must(t, n.st.ForgottenNodes.Create(ctx, store.ForgottenNode{ID: "gone", Name: "h3", ForgottenAt: time.Now()}))
	must(t, n.st.Environments.SetNode(ctx, n.edge.ID, "gone"))
	must(t, n.st.Volumes.Create(ctx, store.Volume{ID: "v-lost", ScopeKind: "env", ScopeID: n.edge.ID, Slug: "data", Name: "data", CreatedAt: time.Now()}))
	tl := n.edgeT
	tl.Volumes = "data:/data"
	must(t, n.st.Tiles.Update(ctx, tl))

	if _, err := n.orch.DeleteVolume(ctx, "v-lost", false); !pmConflict(err) {
		t.Fatalf("deleted a mounted volume: %v", err)
	}
	if _, j, err := n.orch.UpdateTile(ctx, tl.ID, func(t *Tile) error { t.Volumes = ""; return nil }); err != nil || j != nil {
		t.Fatalf("detach on a forgotten node: job %v, %v", j, err)
	}
	if _, err := n.orch.DeleteVolume(ctx, "v-lost", false); err != nil {
		t.Fatalf("delete on a forgotten node: %v", err)
	}
	if _, err := n.st.Volumes.Get(ctx, "v-lost"); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("volume row left: %v", err)
	}
}

// D4: a pin change that moves an env needs the plan confirmed; one that does
// not just records the placement. The plan never names a node.
func TestEnvPinMove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n, _ := backupMoveFixture(t, true)
	stopPlacementTile(n.ctlFake, n.devT.ID)
	n.placement(t, "pw", "w1")

	same, err := n.orch.PlanEnvPin(ctx, n.dev.ID, "eu")
	must(t, err)
	if len(same.Envs) != 0 || !same.OK {
		t.Fatalf("same-node plan = %+v", same)
	}
	plan, err := n.orch.PlanEnvPin(ctx, n.dev.ID, "pw")
	must(t, err)
	if len(plan.Envs) != 1 || !plan.OK || plan.From != "eu" || plan.To != "pw" || plan.Placement != "acme/shop/dev" {
		t.Fatalf("plan = %+v", plan)
	}
	for _, c := range plan.Checks {
		if strings.Contains(c.Detail, "w1") || strings.Contains(c.Detail, n.ctl.Name) {
			t.Errorf("check %q names a node: %q", c.Name, c.Detail)
		}
	}
	if (&MoveNeeded{Plans: []PlacementMovePlan{plan}}).Error() == "" {
		t.Error("empty MoveNeeded message")
	}
	if _, err := n.orch.MoveEnvToPlacement(ctx, n.admin, n.dev.ID, "pw", "nope"); !pmInvalid(err) {
		t.Fatalf("wrong confirm = %v", err)
	}
	if j, err := n.orch.MoveEnvToPlacement(ctx, n.admin, n.dev.ID, "pw", "dev"); !pmConflict(err) || j.ID != "" {
		t.Fatalf("env moved without a backup review: %+v, %v", j, err)
	}
	e, _ := n.orch.envs.Get(ctx, n.dev.ID)
	if e.NodeID != n.ctl.ID || e.PlacementID != n.eu.ID {
		t.Fatalf("unreviewed move changed the environment: %+v", e)
	}

	// no node change: recorded without a confirm
	other := n.placement(t, "pw2", n.ctl.ID)
	if j, err := n.orch.MoveEnvToPlacement(ctx, n.admin, n.dev.ID, "pw2", ""); err != nil || j.ID != "" {
		t.Fatalf("same-node pin = %+v, %v", j, err)
	}
	if e, _ = n.orch.envs.Get(ctx, n.dev.ID); e.PlacementID != other.ID {
		t.Errorf("placement = %q", e.PlacementID)
	}
	if _, err := n.orch.PlanEnvPin(ctx, n.dev.ID, "nowhere"); err == nil {
		t.Error("planned a pin to a placement that does not exist")
	}
}

// moveChecks is the contract's entry point: node-named checks for a list of envs.
func TestMoveChecksNamesNodes(t *testing.T) {
	t.Parallel()
	n := newPMFix(t)
	cs, err := n.orch.moveChecks(context.Background(), []string{n.dev.ID}, n.ctl.ID, "w1")
	must(t, err)
	if len(cs) != 7 || len(failed(cs)) != 0 || cs[0].Name != "target online" || !strings.Contains(cs[0].Detail, "w1") {
		t.Fatalf("checks = %+v", cs)
	}
}

// Applying a file cannot start a move that lacks a reviewed backup plan.
func TestFilePinRequiresReviewedBackupMove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	stopPlacementTile(n.ctlFake, n.devT.ID)
	n.placement(t, "pw", "w1")
	st, err := n.st.Stacks.Get(ctx, n.stack)
	must(t, err)
	if err := n.orch.setPin(ctx, ScopeOrg, st.OrgID, "pw", nil); !pmConflict(err) {
		t.Fatalf("file started an unreviewed move: %v", err)
	}
	js, err := n.st.Jobs.ListTouching(ctx, []string{n.devT.ID}, string(kindMoveEnv), 10)
	must(t, err)
	if len(js) != 0 {
		t.Fatalf("file queued %d move jobs without a backup review", len(js))
	}
	e, err := n.st.Environments.Get(ctx, n.dev.ID)
	must(t, err)
	og, err := n.st.Orgs.Get(ctx, st.OrgID)
	must(t, err)
	if e.NodeID != n.ctl.ID || e.PlacementID != n.eu.ID || og.PlacementID != nil {
		t.Fatalf("unreviewed file changed the pin: env %+v org pin %v", e, og.PlacementID)
	}
}

// The forgotten-node rebuild: when its restore fails, the deploy queued behind
// it refuses to start the app on the empty volume.
func TestMovePlacementFailedRestoreKeepsAppDown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	must(t, n.st.ForgottenNodes.Create(ctx, store.ForgottenNode{ID: "gone", Name: "h3", ForgottenAt: time.Now()}))
	lost := n.placement(t, "lost", "gone")
	must(t, n.st.Environments.SetNode(ctx, n.edge.ID, "gone"))
	must(t, n.st.Environments.SetPlacement(ctx, n.edge.ID, lost.ID))
	must(t, n.st.Volumes.Create(ctx, store.Volume{ID: "v-lost", ScopeKind: "env", ScopeID: n.edge.ID, Slug: "data", Name: "data", CreatedAt: time.Now()}))
	vid := "v-lost"
	must(t, n.st.BackupDests.Create(ctx, store.BackupDest{ID: "d", Kind: "s3", Name: "d", Endpoint: "e", Bucket: "b", AccessKey: "a", SecretKey: "s", CreatedAt: time.Now()}))
	must(t, n.st.BackupRuns.Create(ctx, store.BackupRun{ID: "r1", Kind: "volume", VolumeID: &vid, DestID: "d", Status: backup.Done, ObjectKey: "k.tar.age", CreatedAt: time.Now()}))
	_, err := n.orch.MovePlacement(ctx, n.admin, "lost", "w1", "lost", false)
	must(t, err)

	js, err := n.st.Jobs.ListByState(ctx)
	must(t, err)
	var rs, ds []store.Job
	for _, j := range js {
		switch {
		case j.Kind == string(kindRestore):
			rs = append(rs, j)
		case j.Kind == string(kindDeploy) && slices.Contains(j.LockSet, n.edgeT.ID):
			ds = append(ds, j)
		}
	}
	if len(rs) != 1 || len(ds) != 1 {
		t.Fatalf("restores %d, deploys %d; want 1 and 1", len(rs), len(ds))
	}
	// the archive is gone when the restore runs
	rs[0].State = job.Failed
	must(t, n.st.Jobs.Update(ctx, rs[0]))
	err = n.orch.handlers()[kindDeploy](ctx, &jobs.Run{Job: ds[0], Log: io.Discard})
	if err == nil || !strings.Contains(err.Error(), "data") {
		t.Fatalf("deploy behind a failed restore: %v", err)
	}
	for _, c := range n.wFake.Calls() {
		if c.Method == "Create" {
			t.Fatalf("a container was created: %+v", c)
		}
	}
}
