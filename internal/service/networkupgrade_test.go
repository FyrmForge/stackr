package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/fakehost"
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
	rows, err := r.orch.UpgradeEnvNetworks(r.ctx, r.env.ID)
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
	if rows, err = r.orch.UpgradeEnvNetworks(r.ctx, r.env.ID); err != nil || len(rows) != 0 {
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
	rows, err := r.orch.UpgradeEnvNetworks(r.ctx, r.env.ID)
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
	r := newFHRig(t)
	pg, err := r.orch.CreateOperatedTile(r.ctx, Tile{EnvironmentID: r.env.ID, Name: "pg"}, "postgres", 0)
	must(t, err)
	_, err = r.orch.Deploy(r.ctx, pg.ID)
	must(t, err)
	ctx := WithNode(r.ctx, r.node)
	for range 500 {
		if cs, _ := r.orch.docker.List(ctx, map[string]string{tile.LabelTile: pg.ID, tile.LabelRole: "replica"}); len(cs) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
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
	rows, err := r.orch.UpgradeEnvNetworks(r.ctx, r.env.ID)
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
	if _, err := r.orch.UpgradeEnvNetworks(r.ctx, r.env.ID); err == nil || !strings.Contains(err.Error(), "another node") {
		t.Fatalf("err = %v, want the member on another node refused", err)
	}
}
