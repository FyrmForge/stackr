package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
	"github.com/FyrmForge/stackr/internal/worker"
)

// exitOf is env's exit ladder on the controller, as routing reads it now.
func exitOf(t *testing.T, st *store.Store, envID string) ([]string, bool) {
	t.Helper()
	ctx := context.Background()
	e, err := st.Environments.Get(ctx, envID)
	must(t, err)
	stk, err := st.Stacks.Get(ctx, e.StackID)
	must(t, err)
	n, err := st.Nodes.Get(ctx, e.NodeID)
	must(t, err)
	l, own, err := envExits(ctx, st, e, stk.OrgID, n)
	must(t, err)
	return l, own
}

// subnet gives an env the network a deploy would have reserved.
func subnet(t *testing.T, st *store.Store, envID, cidr string) {
	t.Helper()
	must(t, st.Environments.SetSubnet(context.Background(), envID, cidr))
}

func secondCtlEnv(t *testing.T, n *twoNodes) Environment {
	t.Helper()
	e, err := n.orch.CreateEnv(context.Background(), n.stack, "other",
		EnvSpec{Type: environment.Static, FromKind: environment.FromBranch, FromBranch: "main"})
	must(t, err)
	return e
}

// Forgetting the only exit of an env takes its internet; an env with no exit
// set keeps its own line.
func TestForgetOnlyExitLeavesNoOwnLine(t *testing.T) {
	// not parallel: it swaps hostUninstall
	n := newTwoNodes(t, withNoMeshNodes())
	ctx := context.Background()
	seedNode(t, n, "h4", `["egress"]`, "10.210.0.0/16")
	addPlacement(t, n, "h4", "h4", true)
	other := secondCtlEnv(t, n)
	must(t, n.orch.SetExits(ctx, nodeExitAdmin(), ScopeEnv, n.dev.ID, []string{"h4"}))

	forgetNow(t, n, "h4")

	if l, own := exitOf(t, n.st, n.dev.ID); own || len(l) != 0 {
		t.Errorf("env with its only exit forgotten: ladder %v own %v", l, own)
	}
	if _, own := exitOf(t, n.st, other.ID); !own {
		t.Error("an env with no exit set lost its own line")
	}
}

func TestExitPlacementWithNoNodeIsNoInternet(t *testing.T) {
	t.Parallel()
	n := newTwoNodes(t, withNoMeshNodes())
	p := addPlacement(t, n, "nowhere", "", true)
	must(t, n.st.ExitLadders.Set(context.Background(), ScopeEnv, n.dev.ID, []string{p.ID}))
	if l, own := exitOf(t, n.st, n.dev.ID); own || len(l) != 0 {
		t.Errorf("ladder %v own %v, want no internet", l, own)
	}
}

type brokenSettings struct{ store.SettingStore }

func (brokenSettings) Get(context.Context, string) (string, bool, error) {
	return "", false, errors.New("disk on fire")
}

func TestExitDefaultGoneOrUnreadable(t *testing.T) {
	t.Parallel()
	n := newTwoNodes(t, withNoMeshNodes())
	ctx := context.Background()
	must(t, n.st.Settings.Set(ctx, "default_exit", "gone-node"))
	if l, own := exitOf(t, n.st, n.dev.ID); own || len(l) != 0 {
		t.Errorf("dead default exit: ladder %v own %v, want no internet", l, own)
	}
	broken := &store.Store{Tables: n.st.Tables}
	broken.Settings = brokenSettings{n.st.Settings}
	e, err := n.st.Environments.Get(ctx, n.dev.ID)
	must(t, err)
	if _, _, err := envExits(ctx, broken, e, "o", mustNode(t, n, n.ctl.ID)); err == nil {
		t.Error("a failed settings read was not returned")
	}
}

func TestRemoveDefaultExitNodeRefused(t *testing.T) {
	// not parallel: it swaps hostUninstall
	n := newTwoNodes(t, withNoMeshNodes())
	ctx := context.Background()
	seedNode(t, n, "h4", `["egress"]`, "10.210.0.0/16")
	nodeFake(t, n, "h4")
	fakeUninstall(t, nil)
	_, err := n.orch.SetDefaultExit(ctx, nodeExitAdmin(), "h4")
	must(t, err)
	if _, err := n.orch.RemoveNode(ctx, adminP(), "h4"); !isConflict(err) {
		t.Fatalf("remove the default exit = %v, want conflict", err)
	}
}

// The first boot of a new version clears exits that point at nothing, once, so
// the upgrade changes nobody's internet.
func TestExitUpgradeClearsDeadOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	boot := func() *Orchestrator {
		t.Helper()
		o, err := New(Config{DataDir: dir, SecretsKey: testKey, Conntrack: dir + "/nf_conntrack"},
			WithDocker(dockerfake.New()), WithVIP(vipStub{}),
			WithHostInterfaces(func() []worker.Iface { return nil }),
			WithProxy(func(context.Context, json.RawMessage) error { return nil }))
		must(t, err)
		return o
	}
	must(t, boot().Close())
	st := storetest.Open(t, dbAt(dir))
	ctl := storetest.Controller(t, st)
	now := time.Now().UTC()
	must(t, st.Orgs.Create(ctx, store.Org{ID: "o1", Name: "acme", Slug: "acme", EnvColors: "{}", Settings: "{}", CreatedAt: now}))
	must(t, st.Stacks.Create(ctx, store.Stack{ID: "s1", OrgID: "o1", Name: "shop", Slug: "shop", Settings: "{}", CreatedAt: now}))
	must(t, st.Environments.Create(ctx, store.Environment{ID: "e1", StackID: "s1", NodeID: ctl.ID, Name: "dev", Slug: "dev",
		Type: "static", Settings: "{}", Network: "n1", FromKind: "branch", FromBranch: "main", CreatedAt: now}))
	p := store.Placement{ID: "p1", Name: "nowhere", OpenToAll: true, CreatedAt: now}
	must(t, st.Placements.Create(ctx, p))
	must(t, st.ExitLadders.Set(ctx, "stack", "s1", []string{p.ID}))
	must(t, st.Settings.Set(ctx, "default_exit", "gone-node"))
	must(t, st.ForgottenNodes.Create(ctx, store.ForgottenNode{ID: "gone-node", Name: "h9", ForgottenAt: now}))
	must(t, st.Settings.Delete(ctx, "upgrade.dead_exits")) // as an older version left it

	o := boot()
	if _, set, err := st.Settings.Get(ctx, "default_exit"); err != nil || set {
		t.Errorf("dead default exit kept (set %v, err %v)", set, err)
	}
	if rs, err := st.ExitLadders.List(ctx, "stack", "s1"); err != nil || len(rs) != 0 {
		t.Errorf("rungs %v, err %v", rs, err)
	}
	if _, own := exitOf(t, st, "e1"); !own {
		t.Error("the upgrade took an env's internet")
	}
	ps, err := o.Problems(ctx)
	must(t, err)
	var keys []string
	for _, p := range ps {
		keys = append(keys, p.Key)
	}
	i := slices.Index(keys, "exitstale")
	if i < 0 {
		t.Fatalf("problems = %v", keys)
	}
	want := "Exits set to a gone server: 2. Apps on their own line: 1. The security log names them."
	if ps[i].Message != want {
		t.Errorf("message = %q", ps[i].Message)
	}
	must(t, o.Close())

	// Once: a later dead exit is not cleared.
	must(t, st.Settings.Set(ctx, "default_exit", "gone-node"))
	must(t, boot().Close())
	if v, _, err := st.Settings.Get(ctx, "default_exit"); err != nil || v != "gone-node" {
		t.Errorf("second boot touched the default exit: %q %v", v, err)
	}
}

func problemKeys(t *testing.T, o *Orchestrator) []string {
	t.Helper()
	ps, err := o.Problems(context.Background())
	must(t, err)
	var keys []string
	for _, p := range ps {
		keys = append(keys, p.Key)
	}
	return keys
}

// The mesh pass opens and closes the exit problems by itself; a dead default
// exit is one problem, not one per env.
func TestMeshReportsExitProblems(t *testing.T) {
	// not parallel: it swaps hostUninstall
	n := newTwoNodes(t, withSetup(func(o *Orchestrator) {
		o.mesh.nodes = func(string) (MeshNode, bool) { return nil, false }
	}))
	ctx := context.Background()
	adm := nodeExitAdmin()
	seedNode(t, n, "h4", `["egress"]`, "10.210.0.0/16")
	seedNode(t, n, "h5", `["egress"]`, "10.211.0.0/16")
	addPlacement(t, n, "h4", "h4", true)
	subnet(t, n.st, n.dev.ID, "10.208.7.0/24")
	must(t, n.orch.SetExits(ctx, adm, ScopeEnv, n.dev.ID, []string{"h4"}))
	forgetNow(t, n, "h4")
	key := "exitgone." + n.dev.ID
	sync := func() []string {
		t.Helper()
		must(t, n.orch.mesh.Sync(ctx, "", false))
		return problemKeys(t, n.orch)
	}
	if ks := sync(); !slices.Contains(ks, key) || slices.Contains(ks, "exitgone.default") {
		t.Fatalf("after the forget: %v", ks)
	}
	must(t, n.orch.SetExits(ctx, adm, ScopeEnv, n.dev.ID, nil))
	if ks := sync(); slices.Contains(ks, key) {
		t.Errorf("exit unset, problem stays: %v", ks)
	}

	_, err := n.orch.SetDefaultExit(ctx, adm, "h5")
	must(t, err)
	// A default cut off until it rejoins is one problem too.
	h5 := mustNode(t, n, "h5")
	h5.Status = StateNeedsRejoin
	must(t, n.st.Nodes.Update(ctx, h5))
	if ks := sync(); !slices.Contains(ks, "exitgone.default") || slices.Contains(ks, key) {
		t.Fatalf("default waiting to rejoin: %v", ks)
	}
	h5.Status = node.StatusOnline
	must(t, n.st.Nodes.Update(ctx, h5))
	forgetNow(t, n, "h5")
	if ks := sync(); !slices.Contains(ks, "exitgone.default") || slices.Contains(ks, key) {
		t.Fatalf("dead default: %v", ks)
	}
	d, err := n.orch.Defaults(ctx)
	must(t, err)
	if d.Exit != "h5" {
		t.Errorf("Defaults().Exit = %q, want the dead node's name", d.Exit)
	}
	_, err = n.orch.SetDefaultExit(ctx, adm, "")
	must(t, err)
	if ks := sync(); slices.Contains(ks, "exitgone.default") {
		t.Errorf("default cleared, problem stays: %v", ks)
	}
}

// A server that is only offline is not a dead one, and a boot cut in the
// middle of the upgrade repeats all of it.
func TestExitUpgradeKeepsOfflineAndSurvivesACut(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	boot := func() (*Orchestrator, error) {
		return New(Config{DataDir: dir, SecretsKey: testKey, Conntrack: dir + "/nf_conntrack"},
			WithDocker(dockerfake.New()), WithVIP(vipStub{}),
			WithHostInterfaces(func() []worker.Iface { return nil }),
			WithProxy(func(context.Context, json.RawMessage) error { return nil }))
	}
	o, err := boot()
	must(t, err)
	must(t, o.Close())
	st := storetest.Open(t, dbAt(dir))
	now := time.Now().UTC()
	must(t, st.Nodes.Create(ctx, store.Node{ID: "off", Name: "off", Slug: "off", Role: "worker", Tags: `["egress"]`,
		RangeCIDR: "10.210.0.0/16", Status: "offline", CreatedAt: now}))
	must(t, st.Orgs.Create(ctx, store.Org{ID: "o1", Name: "acme", Slug: "acme", EnvColors: "{}", Settings: "{}", CreatedAt: now}))
	for _, p := range []store.Placement{{ID: "p-off", Name: "off", NodeID: "off"}, {ID: "p-none", Name: "nowhere"}} {
		p.OpenToAll, p.CreatedAt = true, now
		must(t, st.Placements.Create(ctx, p))
	}
	must(t, st.ExitLadders.Set(ctx, "org", "o1", []string{"p-off"}))
	must(t, st.Settings.Set(ctx, "default_exit", "off"))
	must(t, st.Settings.Delete(ctx, "upgrade.dead_exits"))

	o, err = boot()
	must(t, err)
	if v, _, err := st.Settings.Get(ctx, "default_exit"); err != nil || v != "off" {
		t.Errorf("offline default exit: %q %v", v, err)
	}
	if rs, err := st.ExitLadders.List(ctx, "org", "o1"); err != nil || len(rs) != 1 {
		t.Errorf("offline rung: %v %v", rs, err)
	}
	if ks := problemKeys(t, o); slices.Contains(ks, "exitstale") {
		t.Errorf("problems = %v", ks)
	}
	must(t, o.Close())

	must(t, st.ExitLadders.Set(ctx, "org", "o1", []string{"p-none"}))
	must(t, st.Settings.Set(ctx, "default_exit", "gone-node"))
	must(t, st.Settings.Delete(ctx, "upgrade.dead_exits"))
	_, err = st.DB().ExecContext(ctx, `CREATE TRIGGER cut BEFORE INSERT ON settings
		WHEN NEW.key = 'upgrade.dead_exits' BEGIN SELECT RAISE(ABORT, 'cut'); END`)
	must(t, err)
	if o, err := boot(); err == nil {
		_ = o.Close()
		t.Fatal("boot went on past a failed upgrade step")
	}
	if v, _, err := st.Settings.Get(ctx, "default_exit"); err != nil || v != "gone-node" {
		t.Errorf("cut boot left a half change: %q %v", v, err)
	}
	if rs, err := st.ExitLadders.List(ctx, "org", "o1"); err != nil || len(rs) != 1 {
		t.Errorf("cut boot left a half change: %v %v", rs, err)
	}
	_, err = st.DB().ExecContext(ctx, `DROP TRIGGER cut`)
	must(t, err)
	o, err = boot()
	must(t, err)
	t.Cleanup(func() { _ = o.Close() })
	if _, set, _ := st.Settings.Get(ctx, "default_exit"); set {
		t.Error("the repeat kept the dead default")
	}
	if rs, _ := st.ExitLadders.List(ctx, "org", "o1"); len(rs) != 0 {
		t.Errorf("the repeat kept %v", rs)
	}
	if ks := problemKeys(t, o); !slices.Contains(ks, "exitstale") {
		t.Errorf("problems = %v", ks)
	}
}

// Two forgotten exits in one list: each can still be taken out.
func TestExitRemoveWithTwoForgottenPlacements(t *testing.T) {
	// not parallel: it swaps hostUninstall
	n := newTwoNodes(t, withNoMeshNodes())
	ctx := context.Background()
	adm := nodeExitAdmin()
	seedNode(t, n, "h4", `["egress"]`, "10.210.0.0/16")
	seedNode(t, n, "h5", `["egress"]`, "10.211.0.0/16")
	addPlacement(t, n, "h4", "h4", true)
	addPlacement(t, n, "h5", "h5", true)
	must(t, n.orch.SetExits(ctx, adm, ScopeEnv, n.dev.ID, []string{"h4", "h5"}))
	forgetNow(t, n, "h4")
	forgetNow(t, n, "h5")
	must(t, n.orch.ExitsRemove(ctx, adm, ScopeEnv, n.dev.ID, "h4"))
}
