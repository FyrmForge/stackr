package service

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/fakehost"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func (r *fhRig) downgrade(net string) {
	r.t.Helper()
	r.orch.docker.(*DockerRouter).clients[r.node].(*fakehost.Docker).DowngradeNetwork(net)
}

func (r *fhRig) layout2() bool {
	r.t.Helper()
	ns, err := r.orch.docker.ListNetworks(WithNode(r.ctx, r.node), map[string]string{docker.LabelLayout: "2"})
	must(r.t, err)
	for _, n := range ns {
		if n == r.env.Network {
			return true
		}
	}
	return false
}

func (r *fhRig) pauseAddr(tl Tile) string {
	r.t.Helper()
	cs, err := r.orch.docker.List(WithNode(r.ctx, r.node), map[string]string{tile.LabelTile: tl.ID, tile.LabelRole: "pause"})
	must(r.t, err)
	for _, c := range cs {
		return c.Nets[r.env.Network]
	}
	return ""
}

// settle waits for the job to end, whichever way.
func (r *fhRig) settle(j Job) {
	r.t.Helper()
	for range 3000 {
		var err error
		j, err = r.orch.GetJob(r.ctx, j.ID)
		must(r.t, err)
		if j.State == job.Done || j.State == job.Failed || j.State == job.Cancelled {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.t.Fatalf("job %s did not end: %s", j.ID, j.State)
}

func (r *fhRig) waitJobs(rows []Redeploy) {
	r.t.Helper()
	for _, rd := range rows {
		for i := range 1000 {
			j, err := r.orch.GetJob(r.ctx, rd.Job)
			must(r.t, err)
			if j.State == job.Done {
				break
			}
			if j.State == job.Failed || j.State == job.Cancelled {
				r.t.Fatalf("job %s = %s %q", rd.Tile, j.State, j.Error)
			}
			time.Sleep(10 * time.Millisecond)
			if i == 999 {
				r.t.Fatalf("job %s did not finish: %s", rd.Tile, j.State)
			}
		}
	}
}

// An env on a layout 1 network upgrades to layout 2 on the same subnet and
// keeps its VIP; a second call changes nothing.
func TestUpgradeEnvNetworksKeepsVIP(t *testing.T) {
	t.Parallel()
	r := newFHRig(t)
	tl := r.deploy("web", "open", 2)
	r.env, _ = r.st.Environments.Get(r.ctx, r.env.ID)
	vip := r.pauseAddr(tl)
	if vip == "" {
		t.Fatal("no VIP pinned on the pause container")
	}
	r.downgrade(r.env.Network)
	nu, err := r.orch.EnvNetwork(r.ctx, r.env.ID)
	must(t, err)
	if !nu.Needed || !strings.Contains(nu.Message, "one-time network upgrade") {
		t.Fatalf("EnvNetwork = %+v, want an upgrade needed", nu)
	}
	rows, err := r.orch.UpgradeEnvNetworks(r.ctx, adminP(), r.env.ID)
	must(t, err)
	if len(rows) != 1 {
		t.Fatalf("redeploys = %v, want the one tile", rows)
	}
	r.waitJobs(rows)
	if !r.layout2() {
		t.Error("network is not layout 2 after the upgrade")
	}
	if got := r.pauseAddr(tl); got != vip {
		t.Errorf("VIP = %q, want %q kept", got, vip)
	}
	e2, _ := r.st.Environments.Get(r.ctx, r.env.ID)
	if e2.Subnet != r.env.Subnet {
		t.Errorf("subnet %s, want %s kept", e2.Subnet, r.env.Subnet)
	}
	if rows, err = r.orch.UpgradeEnvNetworks(r.ctx, adminP(), r.env.ID); err != nil || len(rows) != 0 {
		t.Errorf("second upgrade = %v, %v, want a no-op", rows, err)
	}
}

// A deploy of a none tile on a layout 1 network fails before it starts
// anything, with the upgrade message.
func TestDeployNoneTileOnLayout1FailsEarly(t *testing.T) {
	t.Parallel()
	r := newFHRig(t)
	r.deploy("web", "open", 1)
	r.env, _ = r.st.Environments.Get(r.ctx, r.env.ID)
	r.downgrade(r.env.Network)
	before, err := r.orch.docker.List(WithNode(r.ctx, r.node), nil)
	must(t, err)
	tl, err := r.orch.CreateTile(r.ctx, Tile{
		StackID: r.stack, EnvironmentID: r.env.ID, Name: "db", Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80,
	})
	must(t, err)
	tl.Internet = "none"
	must(t, r.st.Tiles.Update(r.ctx, tl))
	j, err := r.orch.Deploy(r.ctx, tl.ID)
	must(t, err)
	for range 1000 {
		if j, err = r.orch.GetJob(r.ctx, j.ID); err != nil {
			t.Fatal(err)
		}
		if j.State == job.Done || j.State == job.Failed {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if j.State != job.Failed || !strings.Contains(j.Error, "Environment dev needs a one-time network upgrade before a tile can run without internet. All its tiles restart once.") {
		t.Fatalf("job = %s %q, want the upgrade message", j.State, j.Error)
	}
	after, err := r.orch.docker.List(WithNode(r.ctx, r.node), nil)
	must(t, err)
	if len(after) != len(before) {
		t.Errorf("%d containers after, %d before: the refused deploy started something", len(after), len(before))
	}
}

type noRemove struct{ Docker }

func (noRemove) RemoveNetwork(context.Context, string) error { return errors.New("network is busy") }

// When the network cannot be removed after the containers went, the tiles
// are still redeployed and the error comes back with them.
func TestUpgradeEnvNetworksFailureStillRedeploys(t *testing.T) {
	t.Parallel()
	r := newFHRig(t)
	r.deploy("web", "open", 1)
	r.env, _ = r.st.Environments.Get(r.ctx, r.env.ID)
	r.downgrade(r.env.Network)
	rt := r.orch.docker.(*DockerRouter)
	rt.Set(r.node, noRemove{rt.clients[r.node]})
	rows, err := r.orch.UpgradeEnvNetworks(r.ctx, adminP(), r.env.ID)
	if err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("err = %v, want the remove failure", err)
	}
	if len(rows) != 1 {
		t.Fatalf("redeploys = %v, want the tile still queued", rows)
	}
}

// A closed tile made new on a layout 1 network reads the same message as
// the pre-check when the router refuses it.
func TestFriendlyUpgradeError(t *testing.T) {
	t.Parallel()
	r := newFHRig(t)
	tl := r.deploy("web", "open", 1)
	r.env, _ = r.st.Environments.Get(r.ctx, r.env.ID)
	r.downgrade(r.env.Network)
	tl.Internet = "none"
	must(t, r.st.Tiles.Update(r.ctx, tl))
	err := r.orch.friendlyUpgrade(WithNode(r.ctx, r.node), r.env.ID, fmt.Errorf("%w: n", ErrNetworkUpgrade))
	if err == nil || !strings.Contains(err.Error(), "Environment dev needs a one-time network upgrade") {
		t.Fatalf("err = %v, want the friendly message", err)
	}
}

// The upgrade removes an operated Postgres's containers and queues its
// deploy, which makes the primary and its pooler again; the data volumes are
// not touched. (The fake host cannot answer a readiness check, so the deploy
// itself is not awaited.)
func TestUpgradeEnvNetworksOperated(t *testing.T) {
	t.Parallel()
	r := newFHRig(t, withSetup(func(o *Orchestrator) {
		o.engines.ReadyWait, o.engines.ReadyPoll = 20*time.Millisecond, time.Millisecond // the fake host cannot answer readiness: the deploy ends
	}))
	pg, err := r.orch.CreateOperatedTile(r.ctx, Tile{EnvironmentID: r.env.ID, Name: "pg"}, "postgres", 0)
	must(t, err)
	j, err := r.orch.Deploy(r.ctx, pg.ID)
	must(t, err)
	ctx := WithNode(r.ctx, r.node)
	r.settle(j) // a deploy still running would put containers on the network under the upgrade
	r.env, _ = r.st.Environments.Get(r.ctx, r.env.ID)
	vols := func() []string {
		vs, err := r.orch.docker.ListVolumes(ctx, nil)
		must(t, err)
		var names []string
		for _, v := range vs {
			names = append(names, v.Name)
		}
		slices.Sort(names)
		return names
	}
	before := vols()
	r.downgrade(r.env.Network)
	rows, err := r.orch.UpgradeEnvNetworks(r.ctx, adminP(), r.env.ID)
	must(t, err)
	if len(rows) != 1 || rows[0].Tile != "pg" {
		t.Fatalf("redeploys = %v, want pg", rows)
	}
	if !r.layout2() {
		t.Error("network is not layout 2")
	}
	if !slices.Equal(before, vols()) {
		t.Errorf("volumes %v, want %v", vols(), before)
	}
}

// A member on another node keeps the upgrade from starting.
func TestUpgradeEnvNetworksRefusesRemoteMember(t *testing.T) {
	t.Parallel()
	r := newFHRig(t)
	pg, err := r.orch.CreateOperatedTile(r.ctx, Tile{EnvironmentID: r.env.ID, Name: "pg"}, "postgres", 0)
	must(t, err)
	_, err = r.orch.Deploy(r.ctx, pg.ID)
	must(t, err)
	for range 500 {
		if cs, _ := r.orch.docker.List(WithNode(r.ctx, r.node), map[string]string{tile.LabelTile: pg.ID}); len(cs) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	inst, err := r.st.OperatedInstances.GetByTile(r.ctx, pg.ID)
	must(t, err)
	m := store.OperatedMember{ID: "m2", InstanceID: inst.ID, Role: "replica", NodeID: "elsewhere", State: "running", SyncMode: "auto", CreatedAt: time.Now()}
	if err := r.st.OperatedMembers.Create(r.ctx, m); err != nil {
		t.Skipf("cannot make a remote member row here: %v", err)
	}
	r.env, _ = r.st.Environments.Get(r.ctx, r.env.ID)
	r.downgrade(r.env.Network)
	if _, err := r.orch.UpgradeEnvNetworks(r.ctx, adminP(), r.env.ID); err == nil || !strings.Contains(err.Error(), "another node") {
		t.Fatalf("err = %v, want the member on another node refused", err)
	}
}

// Saving none on a tile, a stack or the server default is refused while a
// network the tile would join is on layout 1, with the upgrade message.
func TestSavingNoneRefusedOnLayout1(t *testing.T) {
	t.Parallel()
	r := newFHRig(t)
	tl := r.deploy("web", "open", 1)
	r.env, _ = r.st.Environments.Get(r.ctx, r.env.ID)
	r.downgrade(r.env.Network)
	const want = "one-time network upgrade"
	_, _, err := r.orch.UpdateTile(r.ctx, tl.ID, func(t *Tile) error { t.Internet = "none"; return nil })
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("tile save = %v, want the upgrade message", err)
	}
	if _, err = r.orch.SetStackSettings(r.ctx, r.stack, `{"internet":"none"}`); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("stack save = %v, want the upgrade message", err)
	}
	if err = r.orch.SetSettingDefaults(r.ctx, map[string]string{"internet": "none"}); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("server default save = %v, want the upgrade message", err)
	}
	if got, _ := r.st.Tiles.Get(r.ctx, tl.ID); got.Internet != "open" {
		t.Errorf("tile internet = %q, want the refused save not stored", got.Internet)
	}
	_, err = r.orch.UpgradeEnvNetworks(r.ctx, adminP(), r.env.ID)
	must(t, err)
	if _, _, err = r.orch.UpdateTile(r.ctx, tl.ID, func(t *Tile) error { t.Internet = "none"; return nil }); err != nil {
		t.Fatalf("tile save after the upgrade = %v", err)
	}
}

// A deploy of an open tile is not held back by a closed sibling on a layout 1
// network; the closed one is refused, and its open replicas stop.
func TestOpenTileDeployIgnoresClosedSibling(t *testing.T) {
	t.Parallel()
	r := newFHRig(t)
	open := r.deploy("web", "open", 1)
	closed := r.deploy("db", "open", 1)
	r.env, _ = r.st.Environments.Get(r.ctx, r.env.ID)
	r.downgrade(r.env.Network)
	closed.Internet = "none"
	must(t, r.st.Tiles.Update(r.ctx, closed))
	nctx := WithNode(r.ctx, r.node)
	if err := r.orch.checkTileLayout(nctx, open.ID); err != nil {
		t.Fatalf("open tile check = %v, want none", err)
	}
	if err := r.orch.checkTileLayout(nctx, closed.ID); err == nil || !strings.Contains(err.Error(), "one-time network upgrade") {
		t.Fatalf("closed tile check = %v, want the upgrade message", err)
	}
	cs, err := r.orch.docker.List(nctx, map[string]string{tile.LabelTile: closed.ID, tile.LabelRole: "replica"})
	must(t, err)
	for _, c := range cs {
		if c.State == "running" {
			t.Errorf("replica %s of the refused closed tile still runs", c.Name)
		}
	}
}

// A key for one stack may not upgrade a network another stack's tiles share.
func TestUpgradeRefusedWithoutRightsOnASharer(t *testing.T) {
	t.Parallel()
	r := newFHRig(t)
	r.deploy("web", "open", 1)
	r.env, _ = r.st.Environments.Get(r.ctx, r.env.ID)
	r.downgrade(r.env.Network)
	stack, err := r.orch.stacks.Get(r.ctx, r.stack)
	must(t, err)
	other := adminP()
	other.Access.Admin = false
	other.Access.Roles = map[string]string{stack.OrgID: "owner"}
	other.Access.Key, other.Access.KeyStack = true, "some-other-stack"
	if _, err := r.orch.UpgradeEnvNetworks(r.ctx, other, r.env.ID); err == nil || !strings.Contains(err.Error(), "dev") {
		t.Fatalf("upgrade = %v, want a refusal naming the env", err)
	}
	if r.layout2() {
		t.Fatal("the refused upgrade rebuilt the network")
	}
}

type cancelOnRemove struct {
	Docker
	cancel func()
}

func (c cancelOnRemove) StopRemove(ctx context.Context, id string) error {
	c.cancel()
	return c.Docker.StopRemove(ctx, id)
}

// A retry after an upgrade that was cut off after the tiles went down still
// queues their redeploys; a request that was cancelled does not stop it.
func TestUpgradeRetryRevivesDownTiles(t *testing.T) {
	t.Parallel()
	r := newFHRig(t)
	tl := r.deploy("web", "open", 1)
	r.env, _ = r.st.Environments.Get(r.ctx, r.env.ID)
	nctx := WithNode(r.ctx, r.node)
	cs, err := r.orch.docker.List(nctx, map[string]string{tile.LabelTile: tl.ID})
	must(t, err)
	for _, c := range cs { // the cut-off run took everything down; the network is already layout 2
		must(t, r.orch.docker.StopRemove(nctx, c.ID))
	}
	rows, err := r.orch.UpgradeEnvNetworks(r.ctx, adminP(), r.env.ID)
	must(t, err)
	if len(rows) != 1 || rows[0].Tile != "web" {
		t.Fatalf("redeploys = %v, want the down tile queued", rows)
	}
	r.waitJobs(rows)

	r.downgrade(r.env.Network)
	cancelled, cancel := context.WithCancel(r.ctx)
	rt := r.orch.docker.(*DockerRouter)
	rt.Set(r.node, cancelOnRemove{rt.clients[r.node], cancel}) // the request goes away mid-upgrade
	rows, err = r.orch.UpgradeEnvNetworks(cancelled, adminP(), r.env.ID)
	must(t, err)
	if len(rows) != 1 || !r.layout2() {
		t.Fatalf("cancelled request: redeploys %v, layout2 %v; want the upgrade finished", rows, r.layout2())
	}
}

// Revoking an internet:open grant redeploys the tiles that are none now.
func TestRevokeOpenGrantRedeploysTheTile(t *testing.T) {
	t.Parallel()
	w, tl := widenRig(t)
	ctx := context.Background()
	must(t, w.orch.settings.SetDefaults(ctx, map[string]string{"internet": "none"}))
	tl.Internet = "open"
	must(t, w.st.Tiles.Update(ctx, tl))
	must(t, w.orch.grantLines(ctx, w.stack, "adm", hostgrant.Set{Lines: []string{"mon internet:open"}}))
	w.fake.Containers = append(w.fake.Containers, docker.Container{
		ID: "c-mon", Name: "c-mon", State: "running",
		Labels: map[string]string{tile.LabelTile: tl.ID, tile.LabelRole: "replica"},
	})
	cctx, got := CollectRedeploys(ctx)
	must(t, w.orch.RevokeHostGrant(cctx, w.stack, "mon", "adm"))
	if rows := got(); len(rows) != 1 || rows[0].Tile != "mon" {
		t.Fatalf("redeploys = %v, want mon", rows)
	}
}

// The rebuild's safety net: a running container of a closed tile with an open
// address is removed; an open tile's is left alone.
func TestStopOpenStraysOfAClosedTile(t *testing.T) {
	t.Parallel()
	r := newFHRig(t)
	web := r.deploy("web", "open", 1)
	api := r.deploy("api", "open", 1)
	r.env, _ = r.st.Environments.Get(r.ctx, r.env.ID)
	web.Internet = "none"
	must(t, r.st.Tiles.Update(r.ctx, web))
	nctx := WithNode(r.ctx, r.node)
	rows, err := r.orch.docker.List(nctx, nil)
	must(t, err)
	closed := []netip.Prefix{docker.ClosedRange(netip.MustParsePrefix(r.env.Subnet))}
	r.orch.stopOpenStrays(nctx, rows, closed)
	for _, tl := range []Tile{web, api} {
		cs, err := r.orch.docker.List(nctx, map[string]string{tile.LabelTile: tl.ID, tile.LabelRole: "replica"})
		must(t, err)
		if want := tl.ID == api.ID; (len(cs) == 1) != want {
			t.Errorf("%s has %d replicas after the net, want it removed only for the closed tile", tl.Slug, len(cs))
		}
	}
}

// A key with rights on env A of stack X may not upgrade a network shared with
// env B of stack Y it has no rights on; nothing is stopped.
func TestUpgradeRefusedForASharingEnvOfAnotherStack(t *testing.T) {
	t.Parallel()
	r := newFHRig(t)
	r.deploy("web", "open", 1)
	r.env, _ = r.st.Environments.Get(r.ctx, r.env.ID)
	stackX, err := r.orch.stacks.Get(r.ctx, r.stack)
	must(t, err)
	// stack Y, env B: a tile there sits on env A's network
	yID := uuid.NewString()
	must(t, r.st.Stacks.Create(r.ctx, store.Stack{ID: yID, OrgID: stackX.OrgID, Name: "other", Slug: "other", Settings: "{}", CreatedAt: time.Now()}))
	eb, err := r.orch.CreateEnv(r.ctx, yID, "stage", EnvSpec{Type: environment.Static, FromKind: environment.FromBranch, FromBranch: "main"})
	must(t, err)
	b, err := r.orch.CreateTile(r.ctx, Tile{StackID: yID, EnvironmentID: eb.ID, Name: "side", Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80})
	must(t, err)
	nctx := WithNode(r.ctx, r.node)
	id, err := r.orch.docker.Run(nctx, docker.ContainerSpec{
		Name: "side-1", Image: "nginx:1", Labels: map[string]string{tile.LabelTile: b.ID, tile.LabelRole: "replica"},
		Networks: []docker.NetAttach{{Name: r.env.Network}},
	})
	must(t, err)
	r.downgrade(r.env.Network)
	key := &Principal{Access: authz.User{ID: "k", Active: true, Roles: map[string]string{stackX.OrgID: "owner"}, Key: true, KeyStack: r.stack}}
	before, err := r.orch.docker.List(nctx, nil)
	must(t, err)
	_, err = r.orch.UpgradeEnvNetworks(r.ctx, key, r.env.ID)
	if err == nil || !strings.Contains(err.Error(), "other/stage") {
		t.Fatalf("upgrade = %v, want a refusal naming other/stage", err)
	}
	after, err := r.orch.docker.List(nctx, nil)
	must(t, err)
	if len(after) != len(before) {
		t.Errorf("%d containers after, %d before: the refused upgrade stopped something (side %s)", len(after), len(before), id)
	}
	for _, c := range after {
		if c.State != "running" && c.Labels[tile.LabelRole] == "replica" {
			t.Errorf("%s was stopped", c.Name)
		}
	}
}
