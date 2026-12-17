package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/planfile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// rehomeFile is the stack file: stackKeys at the top, prodKeys on prod. Every
// env builds from main, so none waits for the one below.
func rehomeFile(stackKeys, prodKeys string) string {
	return "version: 1\nstack: shop\nladder: [dev, edge, prod, qa]\nhead: main\n" + stackKeys +
		"base:\n  tiles:\n    web-dev: {image: nginx:2, port: 80}\n" +
		"environments:\n  dev: {}\n  edge: {branch: main}\n  prod: {branch: main" + prodKeys + "}\n  qa: {branch: main}\n"
}

// rehomeRig is two nodes, the stack file in a config repo, placement w1pl on
// the worker and the envs prod and qa on the controller.
type rehomeRig struct {
	*twoNodes
	w1pl     store.Placement
	prod, qa Environment
	rel      string
}

func newRehomeRig(t *testing.T, stackKeys, prodKeys string) *rehomeRig {
	t.Helper()
	root, gitOpt := testGit(t)
	return newRehomeRigWith(t, root, stackKeys, prodKeys, gitOpt)
}

func newRehomeRigWith(t *testing.T, root, stackKeys, prodKeys string, opts ...Option) *rehomeRig {
	t.Helper()
	ctx := context.Background()
	n := newTwoNodes(t, opts...)
	r := &rehomeRig{twoNodes: n, w1pl: addPlacement(t, n, "w1pl", "w1", true)}
	w1, err := n.st.Nodes.Get(ctx, "w1")
	must(t, err)
	w1.Tags = `["storage"]`
	must(t, n.st.Nodes.Update(ctx, w1))
	spec := EnvSpec{Type: environment.Static, FromKind: environment.FromBranch, FromBranch: "main"}
	r.prod, err = n.orch.CreateEnv(ctx, n.stack, "prod", spec)
	must(t, err)
	r.qa, err = n.orch.CreateEnv(ctx, n.stack, "qa", spec)
	must(t, err)
	sha := gitCommit(t, root, "acme/shop", map[string]string{"stackr-compose.yml": rehomeFile(stackKeys, prodKeys)})
	st, err := n.orch.SetConfigRepo(ctx, n.stack, "", "acme/shop", "main", "")
	must(t, err)
	rel, err := n.orch.releases.Create(ctx, n.stack, "test", []release.Pin{{Slug: release.ConfigSlug, Repo: st.ConfigRepo, CommitSHA: sha}})
	must(t, err)
	r.rel = rel.ID
	// what each node answers when a tile starts there
	n.ctlFake.RunID, n.wFake.RunID = "c-new", "w-new"
	n.ctlFake.Details = map[string]docker.Detail{"c-new": {Running: true, Networks: map[string]string{}}}
	n.wFake.Details = map[string]docker.Detail{"w-new": {Running: true, Networks: map[string]string{}}}
	for _, e := range []Environment{n.dev, r.prod, r.qa} {
		n.ctlFake.Details["c-new"].Networks[e.Network] = "10.208.0.2"
		n.wFake.Details["w-new"].Networks[e.Network] = "10.209.0.2"
	}
	return r
}

func (r *rehomeRig) promote(t *testing.T, by *Principal, e Environment) Job {
	t.Helper()
	j, err := r.orch.Promote(context.Background(), by, e.ID, r.rel)
	must(t, err)
	return r.wait(t, j)
}

func (r *rehomeRig) env(t *testing.T, id string) store.Environment {
	t.Helper()
	e, err := r.st.Environments.Get(context.Background(), id)
	must(t, err)
	return e
}

func (r *rehomeRig) volume(t *testing.T, e Environment, orphaned bool) {
	t.Helper()
	v := store.Volume{ID: uuid.NewString(), ScopeKind: "env", ScopeID: e.ID, Slug: "data", Name: "data-" + e.Slug, CreatedAt: time.Now()}
	if orphaned {
		now := time.Now()
		v.OrphanedAt = &now
	}
	must(t, r.st.Volumes.Create(context.Background(), v))
}

func moveJobs(t *testing.T, n *twoNodes) int {
	t.Helper()
	js, err := n.st.Jobs.ListByState(context.Background(), "queued", "running", "done", "failed", "waiting")
	must(t, err)
	c := 0
	for _, j := range js {
		if j.Kind == string(kindMoveEnv) {
			c++
		}
	}
	return c
}

// An env with nothing on it takes the file's pin in the promote itself: it
// is deployed on the pinned node, never on the old one, and no move job runs.
func TestEmptyEnvLandsOnPinnedNodeByThePromote(t *testing.T) {
	t.Parallel()
	r := newRehomeRig(t, "", ", pin: w1pl")
	ctx := context.Background()
	pp, err := r.orch.PlanPromote(ctx, adminP(), r.prod.ID, r.rel)
	must(t, err)
	if len(pp.Plan.Blockers) != 0 || len(pp.Plan.Moves) != 0 || !pp.CanDeploy {
		t.Fatalf("plan of an empty env = blockers %v, moves %v", pp.Plan.Blockers, pp.Plan.Moves)
	}
	if j := r.promote(t, adminP(), r.prod); j.State != job.Done {
		t.Fatalf("promote = %s %q", j.State, j.Error)
	}
	e := r.env(t, r.prod.ID)
	if e.NodeID != "w1" || e.PlacementID != r.w1pl.ID || e.PinPlacementID == nil || *e.PinPlacementID != r.w1pl.ID {
		t.Errorf("env = node %q placement %q pin %v, want w1 and %s", e.NodeID, e.PlacementID, e.PinPlacementID, r.w1pl.ID)
	}
	for _, c := range []string{"EnsureNetwork(" + r.prod.Network, "Run(", "Pull("} {
		if !sawCall(r.wFake, c) {
			t.Errorf("the new node never saw %s: %v", c, callNames(r.wFake))
		}
		if sawCall(r.ctlFake, c) {
			t.Errorf("the old node saw %s: %v", c, callNames(r.ctlFake))
		}
	}
	if n := moveJobs(t, r.twoNodes); n != 0 {
		t.Errorf("%d move-env jobs, want none", n)
	}
}

// The same when the pin is the stack key: the promoted env (the bottom
// rung) is re-homed, the stack row is written after, and a filled env the
// pin covers is listed as a move, not taken along.
func TestStackPinRehomesPromotedEnvAndListsFilledOnes(t *testing.T) {
	t.Parallel()
	r := newRehomeRig(t, "pin: w1pl\n", "")
	ctx := context.Background()
	r.volume(t, r.prod, false)
	r.volume(t, r.qa, true) // an orphaned volume is data too
	pp, err := r.orch.PlanPromote(ctx, adminP(), r.n().dev.ID, r.rel)
	must(t, err)
	var paths []string
	for _, m := range pp.Plan.Moves {
		paths = append(paths, m.Path)
	}
	if !slices.Equal(paths, []string{"shop/prod", "shop/qa"}) {
		t.Fatalf("moves = %v, want the two filled envs and not dev\nplan = %+v", paths, pp.Plan)
	}
	if len(pp.Plan.MoveBlockers) != 2 || strings.Contains(strings.Join(pp.Plan.Blockers, " "), "Placement tab") {
		t.Errorf("move blockers = %v, blockers = %v", pp.Plan.MoveBlockers, pp.Plan.Blockers)
	}
	if m := pp.Plan.Moves[0]; m.To != "w1pl" || m.EnvID != r.prod.ID || m.Volumes != 1 || m.Downtime == "" {
		t.Errorf("move = %+v", m)
	}
	if !strings.Contains(pp.Plan.MoveBlockers[0], "shop/prod moves to w1pl and stops for ") || !strings.HasSuffix(pp.Plan.MoveBlockers[0], ". Confirm the move to promote.") {
		t.Errorf("blocker = %q", pp.Plan.MoveBlockers[0])
	}
	if j := r.promote(t, adminP(), r.n().dev); j.State != job.Failed {
		t.Fatalf("promote with filled envs unconfirmed = %s %q, want it blocked", j.State, j.Error)
	}
	if e := r.env(t, r.prod.ID); e.NodeID == "w1" {
		t.Error("a filled env was moved by the promote")
	}
}

func (r *rehomeRig) n() *twoNodes { return r.twoNodes }

// Only empty envs are covered by the stack pin: dev is re-homed by the
// promote, the stack row follows, and the other empty ones take the existing
// path to the node.
func TestStackPinOfEmptyEnvs(t *testing.T) {
	t.Parallel()
	r := newRehomeRig(t, "pin: w1pl\n", "")
	ctx := context.Background()
	if j := r.promote(t, adminP(), r.n().dev); j.State != job.Done {
		t.Fatalf("promote = %s %q", j.State, j.Error)
	}
	dev := r.env(t, r.n().dev.ID)
	if dev.NodeID != "w1" || dev.PlacementID != r.w1pl.ID {
		t.Errorf("dev = node %q placement %q, want the pinned node", dev.NodeID, dev.PlacementID)
	}
	st, err := r.st.Stacks.Get(ctx, r.stack)
	must(t, err)
	if st.PlacementID == nil || *st.PlacementID != r.w1pl.ID {
		t.Errorf("stack pin = %v, want w1pl", st.PlacementID)
	}
	if sawCall(r.ctlFake, "Run(") {
		t.Errorf("a container started on the old node: %v", callNames(r.ctlFake))
	}
	if !sawCall(r.wFake, "Run(") {
		t.Errorf("no container on the pinned node: %v", callNames(r.wFake))
	}
}

// Empty means no containers and no data; anything that cannot be told is not.
func TestEnvEmptyRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	r := &rehomeRig{twoNodes: n}
	fresh := func(name string) Environment {
		t.Helper()
		e, err := n.orch.CreateEnv(ctx, n.stack, name, EnvSpec{Type: environment.Static, FromKind: environment.FromBranch, FromBranch: "main"})
		must(t, err)
		return e
	}
	rawTile := func(e Environment, kind, vols string) store.Tile {
		t.Helper()
		now := time.Now()
		tl := store.Tile{
			ID: uuid.NewString(), StackID: n.stack, EnvironmentID: e.ID, Name: "x", Slug: "x", Kind: kind, Volumes: vols,
			EnvJSON: "{}", BuildArgs: "{}", Replicas: 1, UpdatePolicy: "manual", CreatedAt: now, UpdatedAt: now,
		}
		must(t, n.st.Tiles.Create(ctx, tl))
		return tl
	}
	for _, c := range []struct {
		name  string
		want  bool
		build func(e Environment)
	}{
		{"nothing on it", true, func(Environment) {}},
		{"tile rows and no container", true, func(e Environment) { n.tile(t, e) }},
		{"a volume row", false, func(e Environment) { r.volume(t, e, false) }},
		{"only an orphaned volume", false, func(e Environment) { r.volume(t, e, true) }},
		{"an operated instance row", false, func(e Environment) {
			tl := rawTile(e, tile.Operated, "")
			must(t, n.st.OperatedInstances.Create(ctx, store.OperatedInstance{ID: uuid.NewString(), TileID: tl.ID, Engine: "postgres", CreatedAt: time.Now()}))
		}},
		{"a host mount", false, func(e Environment) { rawTile(e, tile.Image, "host:/srv/data:/data") }},
		{"a stopped container", false, func(e Environment) {
			tl := n.tile(t, e)
			n.ctlFake.Edit(func() {
				n.ctlFake.Containers = append(n.ctlFake.Containers, docker.Container{ID: "old-" + e.Slug, State: "exited", Labels: map[string]string{tile.LabelTile: tl.ID}})
			})
		}},
		{"a docker error", false, func(e Environment) {
			n.tile(t, e)
			n.ctlFake.Edit(func() { n.ctlFake.Err = map[string]error{"List": errors.New("daemon down")} })
		}},
	} {
		e := fresh(strings.ReplaceAll(c.name, " ", "-"))
		n.ctlFake.Edit(func() { n.ctlFake.Err = nil })
		c.build(e)
		if got := n.orch.envEmpty(ctx, e.ID); got != c.want {
			t.Errorf("%s: empty = %v, want %v", c.name, got, c.want)
		}
	}

	// no node at all: nothing ever ran, so no daemon is asked and a volume row holds no data
	n.ctlFake.Edit(func() { n.ctlFake.Err = map[string]error{"List": errors.New("daemon down")} })
	e := fresh("waiting")
	n.tile(t, e)
	must(t, n.st.Environments.SetNode(ctx, e.ID, ""))
	if !n.orch.envEmpty(ctx, e.ID) {
		t.Error("an env with no node and no volume rows is empty")
	}
	r.volume(t, e, false)
	if !n.orch.envEmpty(ctx, e.ID) {
		t.Error("a volume row of an env that never had a node holds no data")
	}
	if n.orch.envEmpty(ctx, "gone") {
		t.Error("a missing env cannot be told: not empty")
	}
}

// Only the target's checks count for an empty env: an offline old node never
// blocks it, an offline target does.
func TestEmptyEnvChecksAreTheTargets(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newRehomeRig(t, "", ", pin: w1pl")
	setStatus := func(s string) {
		t.Helper()
		w1, err := r.st.Nodes.Get(ctx, "w1")
		must(t, err)
		w1.Status = s
		must(t, r.st.Nodes.Update(ctx, w1))
	}
	// prod runs (on paper) on the offline worker and is pinned to the controller
	eu := addPlacement(t, r.twoNodes, "eu", r.ctl.ID, true)
	must(t, r.st.Environments.SetNode(ctx, r.prod.ID, "w1"))
	must(t, r.st.Environments.SetPlacement(ctx, r.prod.ID, r.w1pl.ID))
	setStatus(node.StatusOffline)
	mf, err := r.orch.pinMoves(ctx, mustFacts(t, r), "eu", map[string]store.Environment{"shop/prod": r.env(t, r.prod.ID)})
	must(t, err)
	if m, ok := mf["shop/prod"]; !ok || !m.Empty || failed(m.Checks) != nil {
		t.Errorf("offline old node: fact = %+v (%v), want an empty env with passing checks", m, ok)
	}

	// the other way round: prod on the controller, the target offline
	must(t, r.st.Environments.SetNode(ctx, r.prod.ID, r.ctl.ID))
	must(t, r.st.Environments.SetPlacement(ctx, r.prod.ID, eu.ID))
	mf, err = r.orch.pinMoves(ctx, mustFacts(t, r), "w1pl", map[string]store.Environment{"shop/prod": r.env(t, r.prod.ID)})
	must(t, err)
	if m := mf["shop/prod"]; !m.Empty || !slices.Contains(failed(m.Checks), "target online") {
		t.Errorf("offline target: fact = %+v, want target online to fail", m)
	}
}

func mustFacts(t *testing.T, r *rehomeRig) (f planfile.PlacementFacts) {
	t.Helper()
	og, err := r.st.Orgs.GetBySlug(context.Background(), "acme")
	must(t, err)
	f, err = r.orch.placementFacts(context.Background(), og.ID)
	must(t, err)
	return f
}

// Whoever may not place never moves or re-homes anything: a member's promote
// and a push's automatic one stay blocked, for an empty env too.
func TestEmptyEnvStillNeedsAnOwner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newRehomeRig(t, "", ", pin: w1pl")
	member := &Principal{User: User{ID: "m"}, Access: ownerP(acmeID(t, r.twoNodes)).Access}
	member.Access.Roles = map[string]string{acmeID(t, r.twoNodes): "member"}
	pp, err := r.orch.PlanPromote(ctx, member, r.prod.ID, r.rel)
	must(t, err)
	if pp.CanDeploy || !slices.Contains(pp.Plan.Blockers, promote.NeedsOwner) {
		t.Errorf("member plan blockers = %v", pp.Plan.Blockers)
	}
	// a push's promote: no principal, MayPlace false
	j, err := r.orch.enqueuePromote(ctx, r.prod.ID, r.rel, false, false)
	must(t, err)
	if j = r.wait(t, j); j.State != job.Failed || !strings.Contains(j.Error, promote.NeedsOwner) {
		t.Errorf("automatic promote = %s %q, want it blocked on the owner", j.State, j.Error)
	}
	if e := r.env(t, r.prod.ID); e.NodeID == "w1" || e.PlacementID == r.w1pl.ID || e.PinPlacementID != nil {
		t.Errorf("a blocked promote re-homed the env: %+v", e)
	}
}

// An automatic promote or a bare call of a filled env keeps blocking: the
// move waits for its confirm.
func TestFilledEnvPromoteStaysBlocked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newRehomeRig(t, "", ", pin: w1pl")
	r.volume(t, r.prod, false)
	j, err := r.orch.enqueuePromote(ctx, r.prod.ID, r.rel, true, true)
	must(t, err)
	if j = r.wait(t, j); j.State != job.Failed || !strings.Contains(j.Error, "shop/prod moves to w1pl") {
		t.Errorf("promote of a filled env = %s %q", j.State, j.Error)
	}
	if e := r.env(t, r.prod.ID); e.NodeID == "w1" {
		t.Error("the env moved")
	}
}

// The re-home checks again: an env that filled up since the plan is refused,
// and one whose target is down is too; nothing is written either way.
func TestRehomeRefusesWhatChanged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newRehomeRig(t, "", ", pin: w1pl")
	w := promote.PlacementWrite{Scope: ScopeEnv, ScopeID: r.prod.ID, Field: "pin", Refs: []string{"w1pl"}}
	unchanged := func(why string) {
		t.Helper()
		if e := r.env(t, r.prod.ID); e.NodeID != r.ctl.ID || e.PlacementID == r.w1pl.ID || e.PinPlacementID != nil {
			t.Errorf("%s: env was written: %+v", why, e)
		}
	}
	r.volume(t, r.prod, false)
	if _, err := r.orch.rehomeEnv(ctx, r.prod.ID, w); !pmConflict(err) {
		t.Errorf("filled env = %v, want a conflict", err)
	}
	unchanged("filled")
	must(t, r.st.Volumes.Delete(ctx, mustVolume(t, r, r.prod)))

	w1, err := r.st.Nodes.Get(ctx, "w1")
	must(t, err)
	w1.Status = node.StatusOffline
	must(t, r.st.Nodes.Update(ctx, w1))
	if _, err := r.orch.rehomeEnv(ctx, r.prod.ID, w); err == nil {
		t.Error("offline target: want a refusal")
	}
	unchanged("offline target")
}

func mustVolume(t *testing.T, r *rehomeRig, e Environment) string {
	t.Helper()
	vs, err := r.st.Volumes.ListByScope(context.Background(), "env", e.ID)
	must(t, err)
	if len(vs) != 1 {
		t.Fatalf("volumes = %v", vs)
	}
	return vs[0].ID
}
