package service_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// movesRig is an org whose one env runs on the controller, with a placement
// "plain" on a worker the file can pin to.
func movesRig(t *testing.T) (orgRig, servicetest.Tile, store.Placement) {
	t.Helper()
	ctx := context.Background()
	router := service.NewRouter(nil)
	r := newOrgRig(t, service.WithDocker(router))
	nodes, err := r.env.Store.Nodes.List(ctx)
	must(t, err)
	for _, n := range nodes {
		router.Set(n.ID, r.env.Docker)
	}
	w := r.env.Worker(t, "w1", "root")
	router.Set(w, r.env.Docker)
	pl := store.Placement{ID: "pl-plain", Name: "plain", NodeID: w, OpenToAll: true, CreatedAt: time.Now()}
	must(t, r.env.Store.Placements.Create(ctx, pl))
	tl := r.env.Tile(t, r.org)
	return r, tl, pl
}

func (r orgRig) movedTo(t *testing.T, envID, placement string) {
	t.Helper()
	ctx := context.Background()
	eventually(t, "the env is filed under the new placement", func() bool {
		e, err := r.env.Store.Environments.Get(ctx, envID)
		must(t, err)
		return e.PlacementID == placement
	})
	js, err := r.env.Store.Jobs.ListRecent(ctx, 50)
	must(t, err)
	if len(js) == 0 {
		t.Error("no job was queued to move the env")
	}
}

// An org file whose org pin moves envs plans, is approved and applies: the
// approver saw the move, so the apply's guard lets it queue.
func TestOrgFileOrgPinThatMovesEnvsApplies(t *testing.T) {
	r, tl, pl := movesRig(t)
	r.orgFile(t, "version: 1\norg: acme\npin: plain\n")
	r.bind(t, false)
	p := r.plans(t)[0]
	if !strings.Contains(p.Plan, `"kind":"pin"`) || !strings.Contains(p.Plan, `"moves":"`) {
		t.Fatalf("plan does not carry the moved envs as data: %s", p.Plan)
	}
	if _, err := r.env.Orch.ApproveOrgPlan(context.Background(), p.ID, service.ApproveOpts{Confirm: true}); err != nil {
		t.Fatal(err)
	}
	r.applied(t, p.ID)
	r.movedTo(t, tl.Env, pl.ID)
}

// The same for a tier pin that moves the envs of the tier.
func TestOrgFileTierPinThatMovesEnvsApplies(t *testing.T) {
	r, tl, pl := movesRig(t)
	ctx := context.Background()
	_, err := r.env.Orch.CreateTier(ctx, r.org, "dev")
	must(t, err)
	r.orgFile(t, "version: 1\norg: acme\ntiers:\n  dev: {locked: false, pin: plain}\n")
	r.bind(t, false)
	p := r.plans(t)[0]
	if !strings.Contains(p.Plan, `"kind":"tier-pin"`) {
		t.Fatalf("plan has no tier pin: %s", p.Plan)
	}
	if _, err := r.env.Orch.ApproveOrgPlan(ctx, p.ID, service.ApproveOpts{Confirm: true}); err != nil {
		t.Fatal(err)
	}
	r.applied(t, p.ID)
	r.movedTo(t, tl.Env, pl.ID)
}

// A tier renamed onto the slug of an env pulls that env under its pin: the
// rename moves it, the plan carries it as data, and the apply queues it.
func TestOrgFileTierRenameThatMovesEnvsApplies(t *testing.T) {
	r, tl, pl := movesRig(t)
	ctx := context.Background()
	prod, err := r.env.Orch.CreateEnv(ctx, tl.Stack, "prod", service.EnvSpec{Type: "static", FromKind: "branch", FromBranch: "main"})
	must(t, err)
	_, err = r.env.Orch.CreateTile(ctx, service.Tile{StackID: tl.Stack, EnvironmentID: prod.ID, Name: "web", Kind: "image", ImageRef: "nginx:1", ContainerPort: 80})
	must(t, err)
	st, err := r.env.Orch.CreateTier(ctx, r.org, "stage")
	must(t, err)
	st.PlacementID = &pl.ID
	must(t, r.env.Store.Tiers.Update(ctx, st))
	r.orgFile(t, "version: 1\norg: acme\ntiers:\n  prod: {locked: true, pin: plain}\nmoved:\n  - from: tier.stage\n    to: tier.prod\n")
	r.bind(t, false)
	p := r.plans(t)[0]
	if !strings.Contains(p.Plan, `"kind":"tier-rename"`) || !strings.Contains(p.Plan, `"moves":"`) {
		t.Fatalf("plan does not carry the moved env as data: %s", p.Plan)
	}
	if _, err := r.env.Orch.ApproveOrgPlan(ctx, p.ID, service.ApproveOpts{Confirm: true}); err != nil {
		t.Fatal(err)
	}
	r.applied(t, p.ID)
	r.movedTo(t, prod.ID, pl.ID)
}

// A tier renamed onto an env's slug and pinned in the same commit: the env
// ends on the new pin, and the pin's row names that move, not only the rename.
func TestOrgFileTierRenameAndPinNamesTheMove(t *testing.T) {
	r, tl, pl := movesRig(t)
	ctx := context.Background()
	_, err := r.env.Orch.CreateTier(ctx, r.org, "stage")
	must(t, err)
	r.orgFile(t, "version: 1\norg: acme\ntiers:\n  dev: {locked: true, pin: plain}\nmoved:\n  - from: tier.stage\n    to: tier.dev\n")
	r.bind(t, false)
	p := r.plans(t)[0]
	i := strings.Index(p.Plan, `"kind":"tier-pin"`)
	if i < 0 || !strings.Contains(p.Plan[i:], `"moves":"`) {
		t.Fatalf("the pin row does not name the move: %s", p.Plan)
	}
	if _, err := r.env.Orch.ApproveOrgPlan(ctx, p.ID, service.ApproveOpts{Confirm: true}); err != nil {
		t.Fatal(err)
	}
	r.applied(t, p.ID)
	r.movedTo(t, tl.Env, pl.ID)
}

// A tier renamed onto an env's slug and un-pinned in one commit moves the env
// twice (onto the old pin with the rename, off it with the pin step), though
// the end state is where it started. The pin row counts the second move.
func TestOrgFileTierRenameThenUnpinNamesTheSecondMove(t *testing.T) {
	r, tl, pl := movesRig(t)
	ctx := context.Background()
	st, err := r.env.Orch.CreateTier(ctx, r.org, "stage")
	must(t, err)
	st.PlacementID = &pl.ID
	must(t, r.env.Store.Tiers.Update(ctx, st))
	r.orgFile(t, "version: 1\norg: acme\ntiers:\n  dev: {locked: true}\nmoved:\n  - from: tier.stage\n    to: tier.dev\n")
	r.bind(t, false)
	p := r.plans(t)[0]
	i := strings.Index(p.Plan, `"kind":"tier-pin"`)
	if i < 0 || !strings.Contains(p.Plan[i:], `"moves":"`) {
		t.Fatalf("the pin row does not name the move back: %s", p.Plan)
	}
	if _, err := r.env.Orch.ApproveOrgPlan(ctx, p.ID, service.ApproveOpts{Confirm: true}); err != nil {
		t.Fatal(err)
	}
	r.applied(t, p.ID)
	_ = tl
}
