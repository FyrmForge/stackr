package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
	"github.com/FyrmForge/stackr/internal/service/internal/vip"
	"github.com/FyrmForge/stackr/internal/worker"
)

// A panel restart gives a fresh vip.Table; without the boot rebuild the first
// route redeclares STACKR-VIP and drops every other tile's jump.
func TestRebuildVIPsKeepsOtherTiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	fake := dockerfake.New()
	var scripts []string
	table := vip.New() // the restarted panel's empty table
	table.Restore = func(_ context.Context, s string) error { scripts = append(scripts, s); return nil }
	table.Exec = func(_ context.Context, argv ...string) error { // -D finds nothing, like iptables with no jump
		if slices.Contains(argv, "-D") {
			return context.Canceled
		}
		return nil
	}
	orch, err := New(
		Config{DataDir: dir, SecretsKey: testKey, Conntrack: dir + "/nf_conntrack"},
		WithDocker(fake),
		WithVIP(table),
		WithProxy(func(context.Context, json.RawMessage) error { return nil }),
	)
	must(t, err)
	t.Cleanup(func() { _ = orch.Close() })
	st := storetest.Open(t, dbAt(dir))
	org, stack, env := uuid.NewString(), uuid.NewString(), uuid.NewString()
	now := time.Now()
	must(t, st.Orgs.Create(ctx, store.Org{ID: org, Name: "acme", Slug: "acme", EnvColors: "{}", Settings: "{}", CreatedAt: now}))
	must(t, st.Stacks.Create(ctx, store.Stack{ID: stack, OrgID: org, Name: "shop", Slug: "shop", Settings: "{}", CreatedAt: now}))
	must(t, st.Environments.Create(ctx, store.Environment{
		NodeID: storetest.Controller(t, st).ID,
		ID:     env, StackID: stack, Name: "dev", Slug: "dev", Type: "static", Settings: "{}",
		Network: "n", FromKind: "branch", FromBranch: "main", CreatedAt: now,
	}))
	tiles := map[string]store.Tile{}
	for _, slug := range []string{"a", "b"} {
		tl := bootTile(stack, env, slug)
		must(t, st.Tiles.Create(ctx, tl))
		tiles[slug] = tl
		fake.Containers = append(fake.Containers,
			docker.Container{ID: "p" + slug, State: "running", Labels: map[string]string{tile.LabelTile: tl.ID, tile.LabelRole: "pause"}},
			docker.Container{ID: "r" + slug, State: "running", Labels: map[string]string{tile.LabelTile: tl.ID, tile.LabelRole: "replica"}})
	}
	fake.Details = map[string]docker.Detail{
		"pa": {Running: true, Networks: map[string]string{"n": "10.0.0.2"}},
		"ra": {Running: true, Networks: map[string]string{"n": "10.0.0.3"}},
		"pb": {Running: true, Networks: map[string]string{"n": "10.0.0.4"}},
		"rb": {Running: true, Networks: map[string]string{"n": "10.0.0.5"}},
	}
	// A third tile whose pause container is gone is skipped, not fatal.
	gone := bootTile(stack, env, "gone")
	must(t, st.Tiles.Create(ctx, gone))

	must(t, orch.rebuildVIPs(ctx))
	scripts = nil
	must(t, orch.tiles.Route(ctx, tiles["a"], "n", nil, false))
	if len(scripts) != 1 {
		t.Fatalf("restore calls = %d, want 1", len(scripts))
	}
	for _, want := range []string{"-d 10.0.0.2/32", "-d 10.0.0.4/32", "--to-destination 10.0.0.5"} {
		if !strings.Contains(scripts[0], want) {
			t.Errorf("script after routing a lacks %q:\n%s", want, scripts[0])
		}
	}
}

// ctlNode is the controller row of a test panel.
func ctlNode(t *testing.T, o *Orchestrator) store.Node {
	t.Helper()
	n, err := o.nodeLeaf().Controller(context.Background())
	must(t, err)
	return n
}

// ctlCtx is a ctx on the controller, as a job's is.
func ctlCtx(t *testing.T, o *Orchestrator) context.Context {
	t.Helper()
	return docker.WithNode(context.Background(), ctlNode(t, o).ID)
}

func bootTile(stackID, envID, slug string) store.Tile {
	return store.Tile{
		ID: uuid.NewString(), StackID: stackID, EnvironmentID: envID, Name: slug, Slug: slug,
		Kind: tile.Image, ImageRef: "nginx:1", EnvJSON: "{}", BuildArgs: "{}", Replicas: 1,
		UpdatePolicy: "manual", CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
}

// bootRig is a panel with a fresh vip.Table and two routed tiles, a and b.
type bootRig struct {
	orch    *Orchestrator
	fake    *dockerfake.Fake
	table   *vip.Table
	scripts *[]string
	st      *store.Store
	stack   string
	env     string
	tiles   map[string]store.Tile
}

func newBootRig(t *testing.T) bootRig {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	fake := dockerfake.New()
	fake.Details = map[string]docker.Detail{} // before New: its boot goroutines read the fake
	fake.Err = map[string]error{}
	scripts := &[]string{}
	table := vip.New()
	table.Restore = func(ctx context.Context, s string) error {
		*scripts = append(*scripts, s)
		return ctx.Err()
	}
	table.Exec = func(_ context.Context, argv ...string) error { // -D finds nothing, like iptables with no jump
		if slices.Contains(argv, "-D") {
			return context.Canceled
		}
		return nil
	}
	orch, err := New(
		Config{DataDir: dir, SecretsKey: testKey, Conntrack: dir + "/nf_conntrack"},
		WithDocker(fake),
		WithVIP(table),
		WithProxy(func(context.Context, json.RawMessage) error { return nil }),
	)
	must(t, err)
	t.Cleanup(func() { _ = orch.Close() })
	st := storetest.Open(t, dbAt(dir))
	org, stack, env := uuid.NewString(), uuid.NewString(), uuid.NewString()
	now := time.Now()
	must(t, st.Orgs.Create(ctx, store.Org{ID: org, Name: "acme", Slug: "acme", EnvColors: "{}", Settings: "{}", CreatedAt: now}))
	must(t, st.Stacks.Create(ctx, store.Stack{ID: stack, OrgID: org, Name: "shop", Slug: "shop", Settings: "{}", CreatedAt: now}))
	must(t, st.Environments.Create(ctx, store.Environment{
		NodeID: storetest.Controller(t, st).ID,
		ID:     env, StackID: stack, Name: "dev", Slug: "dev", Type: "static", Settings: "{}",
		Network: "n", FromKind: "branch", FromBranch: "main", CreatedAt: now,
	}))
	r := bootRig{orch: orch, fake: fake, table: table, scripts: scripts, st: st, stack: stack, env: env, tiles: map[string]store.Tile{}}
	for i, slug := range []string{"a", "b"} {
		r.addTile(t, slug, "10.0.0."+string(rune('2'+2*i)), "10.0.0."+string(rune('3'+2*i)))
	}
	*scripts = nil // New's own boot rebuild saw an empty Docker
	return r
}

// addTile creates a tile row, its pause container and one replica.
func (r bootRig) addTile(t *testing.T, slug, pauseIP, replicaIP string) {
	t.Helper()
	tl := bootTile(r.stack, r.env, slug)
	must(t, r.st.Tiles.Create(context.Background(), tl))
	r.tiles[slug] = tl
	r.fake.Containers = append(r.fake.Containers,
		docker.Container{ID: "p" + slug, State: "running", Labels: map[string]string{tile.LabelTile: tl.ID, tile.LabelRole: "pause"}},
		docker.Container{ID: "r" + slug, State: "running", Labels: map[string]string{tile.LabelTile: tl.ID, tile.LabelRole: "replica"}})
	r.fake.Details["p"+slug] = docker.Detail{Running: true, Networks: map[string]string{"n": pauseIP}}
	r.fake.Details["r"+slug] = docker.Detail{Running: true, Networks: map[string]string{"n": replicaIP}}
}

// A slow Docker spends the boot context; the rebuild has its own, so a boot
// context that is already done must not fail it.
func TestRebuildVIPsOwnContext(t *testing.T) {
	t.Parallel()
	r := newBootRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	must(t, r.orch.rebuildVIPs(ctx))
	if len(*r.scripts) != 1 || !strings.Contains((*r.scripts)[0], "-d 10.0.0.2/32") {
		t.Fatalf("rebuild under a done boot ctx applied %v", *r.scripts)
	}
}

// A tile skipped for a transient read error must not lose its kernel rules:
// the table keeps its previous entries, nothing is removed.
func TestRebuildVIPsTransientErrorKeepsRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newBootRig(t)
	must(t, r.orch.rebuildVIPs(ctx))
	*r.scripts = nil
	r.fake.Err["Inspect"] = errors.New("docker busy")
	_ = r.orch.rebuildVIPs(ctx)
	for _, s := range *r.scripts {
		if strings.Contains(s, "-X ") || !strings.Contains(s, "-d 10.0.0.2/32") || !strings.Contains(s, "-d 10.0.0.4/32") {
			t.Fatalf("rebuild after a transient error dropped rules:\n%s", s)
		}
	}
}

// One tile whose pause container has no address on its env network is skipped
// with its previous rules kept; the other tiles are still rebuilt.
func TestRebuildVIPsUnaddressedPauseSkipsOnlyThatTile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newBootRig(t)
	must(t, r.orch.rebuildVIPs(ctx))
	*r.scripts = nil
	r.fake.Details["pa"] = docker.Detail{Running: true, Networks: map[string]string{}}
	r.fake.Details["rb"] = docker.Detail{Running: true, Networks: map[string]string{"n": "10.0.0.7"}}
	_ = r.orch.rebuildVIPs(ctx)
	if len(*r.scripts) != 1 {
		t.Fatalf("restore calls = %d, want 1: %v", len(*r.scripts), *r.scripts)
	}
	s := (*r.scripts)[0]
	for _, want := range []string{"-d 10.0.0.2/32", "--to-destination 10.0.0.3", "-d 10.0.0.4/32", "--to-destination 10.0.0.7"} {
		if !strings.Contains(s, want) {
			t.Errorf("script lacks %q (a kept or a rebuilt rule):\n%s", want, s)
		}
	}
	if strings.Contains(s, "-X ") {
		t.Errorf("script removed a chain:\n%s", s)
	}
}

// One tile with a non-IPv4 address must not empty the table for the rest.
func TestRebuildVIPsBadAddressSkipsOnlyThatTile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newBootRig(t)
	r.addTile(t, "v6", "fd00::2", "fd00::3")
	must(t, r.orch.rebuildVIPs(ctx))
	if len(*r.scripts) != 1 {
		t.Fatalf("restore calls = %d, want 1 (the v6 tile must not fail the rebuild)", len(*r.scripts))
	}
	for _, want := range []string{"-d 10.0.0.2/32", "-d 10.0.0.4/32"} {
		if !strings.Contains((*r.scripts)[0], want) {
			t.Errorf("script lacks %q:\n%s", want, (*r.scripts)[0])
		}
	}
}

// A pause container whose tile row is gone is skipped; the others still apply.
func TestRebuildVIPsPauseWithoutTileRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newBootRig(t)
	r.fake.Containers = append(r.fake.Containers,
		docker.Container{ID: "pz", State: "running", Labels: map[string]string{tile.LabelTile: uuid.NewString(), tile.LabelRole: "pause"}})
	r.fake.Details["pz"] = docker.Detail{Running: true, Networks: map[string]string{"n": "10.0.0.9"}}
	must(t, r.orch.rebuildVIPs(ctx))
	if len(*r.scripts) != 1 || !strings.Contains((*r.scripts)[0], "-d 10.0.0.4/32") {
		t.Fatalf("rebuild with an orphan pause applied %v", *r.scripts)
	}
}

// After a host reboot the boot rebuild may run before containers are up;
// the minute tick re-routes from Docker once they are.
func TestWatchTickRebuildsVIPs(t *testing.T) {
	t.Parallel()
	r := newBootRig(t)
	must(t, r.orch.watchTick(context.Background()))
	if len(*r.scripts) == 0 || !strings.Contains((*r.scripts)[len(*r.scripts)-1], "-d 10.0.0.4/32") {
		t.Fatalf("watchTick did not rebuild the VIP table: %v", *r.scripts)
	}
}

// Docker dials a loopback resolver from the host, so only the others need a
// firewall exception.
func TestResolvers(t *testing.T) {
	t.Parallel()
	conf := "# x\nnameserver 127.0.0.53\nnameserver 192.168.1.1\nnameserver fe80::1\nsearch lan\nnameserver 1.1.1.1\n"
	if got := worker.ParseResolvers(conf); len(got) != 2 || got[0] != "192.168.1.1" || got[1] != "1.1.1.1" {
		t.Fatalf("got %v", got)
	}
}

// lanRig gives tile a a lan ask and tile b another; only what the stack's
// grant holds may reach the VIP table.
func lanRig(t *testing.T) bootRig {
	t.Helper()
	r := newBootRig(t)
	for slug, lan := range map[string]string{"a": "192.168.1.50:445", "b": "192.168.1.60:80"} {
		tl := r.tiles[slug]
		tl.Lan = lan
		must(t, r.st.Tiles.Update(context.Background(), tl))
		r.tiles[slug] = tl
	}
	now := time.Now()
	must(t, r.st.Users.Create(context.Background(), store.User{ID: "adm", Email: "adm@b.c", Name: "A", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}))
	return r
}

func lastScript(r bootRig) string { return (*r.scripts)[len(*r.scripts)-1] }

// A granted lan line reaches the rules of that tile's replica only; an
// ungranted one never does; revoke rebuilds without it at once.
func TestLanGrantReachesRulesAndRevokeCutsIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	grant := hostgrant.Set{Lines: []string{"a lan:192.168.1.50:445"}}
	if _, err := r.orch.hostgrant.Approve(ctx, r.stack, "adm", grant); err != nil {
		t.Fatal(err)
	}
	must(t, r.orch.rebuildVIPs(ctx))
	s := lastScript(r)
	if !strings.Contains(s, "-s 10.0.0.3/32 -d 192.168.1.50") {
		t.Fatalf("granted lan line missing for a's replica:\n%s", s)
	}
	if strings.Contains(s, "192.168.1.60") || strings.Contains(s, "-s 10.0.0.5/32 -d 192.168.1") {
		t.Fatalf("ungranted lan line reached the rules:\n%s", s)
	}
	*r.scripts = nil
	must(t, r.orch.RevokeHostGrant(ctx, r.stack, "a", ""))
	r.orch.vipAsync.Wait()
	if len(*r.scripts) != 1 || strings.Contains(lastScript(r), "192.168.1.50") {
		t.Fatalf("revoke did not rebuild without the lan rule: %v", *r.scripts)
	}
}

// Approve applies the lan rules at once, without a redeploy.
func TestApproveHostGrantRebuildsRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	must(t, r.orch.rebuildVIPs(ctx))
	*r.scripts = nil
	if _, err := r.orch.hostgrant.Approve(ctx, r.stack, "adm", hostgrant.Set{Lines: []string{"a lan:192.168.1.50:445"}}); err != nil {
		t.Fatal(err)
	}
	r.orch.rerouteVIPs(ctx) // what ApproveHostGrant calls after it grants
	if !strings.Contains(lastScript(r), "-s 10.0.0.3/32 -d 192.168.1.50") {
		t.Fatalf("approval not applied:\n%s", lastScript(r))
	}
}

// The minute tick applies the iptables script once: VIPs and filter base together.
func TestWatchTickAppliesOnce(t *testing.T) {
	t.Parallel()
	r := newBootRig(t)
	must(t, r.orch.watchTick(context.Background()))
	if len(*r.scripts) != 1 {
		t.Fatalf("watchTick applied %d scripts, want 1", len(*r.scripts))
	}
}

// On a systemd-resolved host both files are read: the stub is loopback and
// skipped, the real upstream sits in the second.
func TestResolversReadsBothResolvConfs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a, b := dir+"/a", dir+"/b"
	must(t, os.WriteFile(a, []byte("nameserver 127.0.0.53\nnameserver 192.168.1.1\n"), 0o600))
	must(t, os.WriteFile(b, []byte("nameserver 192.168.1.1\nnameserver 9.9.9.9\n"), 0o600))
	got := worker.Resolvers(a, b, dir+"/missing")
	if !slices.Equal(got, []string{"192.168.1.1", "9.9.9.9"}) {
		t.Fatalf("got %v", got)
	}
}

// A worker's table carries its own resolvers and none of the controller's
// Caddy, front proxy or panel port (a remote box has no 192.168.1.100).
func TestVipBaseWorkerUsesItsOwnFacts(t *testing.T) {
	ctx := context.Background()
	n := newTwoNodes(t)
	must(t, n.orch.SetSetting(ctx, "trusted_proxies", "192.168.1.100"))
	w, err := n.st.Nodes.Get(ctx, "w1")
	must(t, err)
	n.orch.factsCache.Store(w.ID, cachedFacts{f: worker.Facts{Resolvers: []string{"185.12.64.1"}}, at: time.Now()})
	b, err := n.orch.vipBase(ctx, w, nil)
	must(t, err)
	if !slices.Equal(b.Resolvers, []string{"185.12.64.1"}) || len(b.Front) != 0 || b.ProxyIP != "" || b.WGPanelPort != 0 {
		t.Fatalf("resolvers %v front %v proxy %q panel %d", b.Resolvers, b.Front, b.ProxyIP, b.WGPanelPort)
	}
}

// The cloudflare keyword reaches the firewall as its IPv4 ranges only.
func TestVipBaseExpandsCloudflare(t *testing.T) {
	t.Parallel()
	r := newBootRig(t)
	must(t, r.orch.SetSetting(context.Background(), "trusted_proxies", "192.168.1.100,cloudflare"))
	b, _ := r.orch.vipBase(context.Background(), ctlNode(t, r.orch), nil)
	got := b.Front
	if len(got) != 1+len(domain.CloudflareV4) || got[0] != "192.168.1.100" || !slices.Contains(got, "173.245.48.0/20") {
		t.Fatalf("front = %v", got)
	}
}

// A partial rebuild (one tile unreadable) still drops a deleted tile's VIP
// and the VIP of a tile with no replicas, and keeps the unreadable tile's.
func TestRebuildVIPsPartialDropsStale(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newBootRig(t)
	r.addTile(t, "c", "10.0.0.6", "10.0.0.7")
	r.addTile(t, "d", "10.0.0.8", "10.0.0.9")
	must(t, r.orch.rebuildVIPs(ctx))
	*r.scripts = nil
	must(t, r.st.Tiles.Delete(ctx, r.tiles["c"].ID))                                                   // c: row gone, pause left
	r.fake.Details["rd"] = docker.Detail{Running: false, Networks: map[string]string{"n": "10.0.0.9"}} // d: no replicas
	r.fake.Details["pa"] = docker.Detail{Running: true, Networks: map[string]string{}}                 // a: unreadable
	_ = r.orch.rebuildVIPs(ctx)
	s := lastScript(r)
	if !strings.Contains(s, "-A STACKR-VIP -d 10.0.0.2/32") || !strings.Contains(s, "-A STACKR-VIP -d 10.0.0.4/32") {
		t.Errorf("kept or healthy VIPs missing:\n%s", s)
	}
	for _, gone := range []string{"10.0.0.6", "10.0.0.8"} {
		if strings.Contains(s, "-A STACKR-VIP -d "+gone+"/32") {
			t.Errorf("stale VIP %s survived a partial rebuild:\n%s", gone, s)
		}
	}
}

// The tick and the async revoke rebuild one at a time.
func TestRebuildVIPsSerialised(t *testing.T) {
	t.Parallel()
	r := newBootRig(t)
	l := r.orch.vipLock(docker.WithNode(context.Background(), storetest.Controller(t, r.st).ID))
	l.Lock()
	done := make(chan error)
	go func() { done <- r.orch.rebuildVIPs(context.Background()) }()
	select {
	case err := <-done:
		t.Fatalf("rebuild ran while another held the lock (err %v)", err)
	case <-time.After(50 * time.Millisecond):
	}
	l.Unlock()
	must(t, <-done)
}

// holdW1 makes w1's table block in Restore until release is called; entered
// gets one value per Restore that reached it.
func holdW1(t *testing.T, n *twoNodes) (entered chan struct{}, release func()) {
	t.Helper()
	gate := make(chan struct{})
	entered = make(chan struct{}, 8)
	n.orch.vip.(*nodeVIPs).tables["w1"].(*vip.Table).Restore = func(ctx context.Context, _ string) error {
		entered <- struct{}{}
		select {
		case <-gate:
		case <-ctx.Done():
		}
		return nil
	}
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	return entered, release
}

// A node that hangs holds up only itself: the others rebuild at once.
func TestRebuildVIPsSlowNodeDoesNotBlockOthers(t *testing.T) {
	t.Parallel()
	n := newTwoNodes(t)
	ctlDone := make(chan struct{}, 8)
	n.orch.vip.(*nodeVIPs).tables[n.ctl.ID].(*vip.Table).Restore = func(context.Context, string) error {
		ctlDone <- struct{}{}
		return nil
	}
	entered, release := holdW1(t, n)
	done := make(chan error, 1)
	go func() { done <- n.orch.rebuildVIPs(context.Background()) }()
	<-entered // w1 is stuck inside its rebuild
	select {
	case <-ctlDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the controller's rebuild waited for the stuck node")
	}
	release()
	must(t, <-done)
}

// A node's tick and its async revoke rebuild run one at a time, on that
// node's lock alone.
func TestRebuildVIPsSerialisedPerNode(t *testing.T) {
	n := newTwoNodes(t)
	entered, release := holdW1(t, n)
	done := make(chan error, 1)
	go func() { done <- n.orch.rebuildVIPs(context.Background()) }() // the tick
	<-entered
	n.orch.rerouteVIPsAsync(context.Background()) // the revoke
	select {
	case <-entered:
		t.Fatal("a second rebuild ran on w1 while the first held its lock")
	case <-time.After(100 * time.Millisecond):
	}
	ctl := n.orch.vipLock(docker.WithNode(context.Background(), n.ctl.ID)).(*sync.Mutex)
	deadline := time.Now().Add(5 * time.Second)
	for !ctl.TryLock() { // the controller's own rebuild may hold it for a moment
		if time.Now().After(deadline) {
			t.Fatal("the controller's lock was held by w1's rebuild")
		}
		time.Sleep(time.Millisecond)
	}
	ctl.Unlock()
	release()
	must(t, <-done)
	n.orch.vipAsync.Wait()
	if len(entered) != 1 {
		t.Fatalf("w1 restored %d more times after the release, want 1", len(entered))
	}
}

// A starting replica gets its tile's granted lan rules before it is routed,
// and loses them when it goes.
func TestEarlyLanRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	if _, err := r.orch.hostgrant.Approve(ctx, r.stack, "adm", hostgrant.Set{Lines: []string{"a lan:192.168.1.50:445"}}); err != nil {
		t.Fatal(err)
	}
	must(t, r.orch.rebuildVIPs(ctx))
	r.fake.Details["rnew"] = docker.Detail{Running: true, Networks: map[string]string{"n": "10.0.0.20"}}
	_ = r.orch.earlyLan(ctx, r.tiles["a"], "rnew", true)
	if !strings.Contains(lastScript(r), "-s 10.0.0.20/32 -d 192.168.1.50") {
		t.Fatalf("early replica has no lan rule:\n%s", lastScript(r))
	}
	_ = r.orch.earlyLan(ctx, r.tiles["a"], "rnew", false)
	if strings.Contains(lastScript(r), "10.0.0.20") {
		t.Fatalf("early rule outlived the replica:\n%s", lastScript(r))
	}
}

// The panel lock uses the port the panel listens on.
func TestVipBasePanelPort(t *testing.T) {
	t.Parallel()
	r := newBootRig(t)
	r.orch.cfg.PanelPort = 9191
	b, _ := r.orch.vipBase(context.Background(), ctlNode(t, r.orch), nil)
	if got := b.PanelPort; got != 9191 {
		t.Fatalf("panel port %d", got)
	}
}

// A run container loses its early rule on exit even though Docker has
// cleared its address by then.
func TestEarlyLanClearedAfterStop(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	if _, err := r.orch.hostgrant.Approve(ctx, r.stack, "adm", hostgrant.Set{Lines: []string{"a lan:192.168.1.50:445"}}); err != nil {
		t.Fatal(err)
	}
	must(t, r.orch.rebuildVIPs(ctx))
	r.fake.Details["rnew"] = docker.Detail{Running: true, Networks: map[string]string{"n": "10.0.0.20"}}
	_ = r.orch.earlyLan(ctx, r.tiles["a"], "rnew", true)
	must(t, r.fake.StopRemove(ctx, "rnew"))
	_ = r.orch.earlyLan(ctx, r.tiles["a"], "rnew", false)
	must(t, r.orch.rebuildVIPs(ctx))
	if strings.Contains(lastScript(r), "10.0.0.20") {
		t.Fatalf("early rule outlived the stopped run:\n%s", lastScript(r))
	}
}

// A revoke while the container still runs cuts its rule at the next rebuild;
// a crashed container's entry is dropped there too.
func TestEarlyLanRevokeAndCrashAtRebuild(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	if _, err := r.orch.hostgrant.Approve(ctx, r.stack, "adm", hostgrant.Set{Lines: []string{"a lan:192.168.1.50:445"}}); err != nil {
		t.Fatal(err)
	}
	r.fake.Details["rnew"] = docker.Detail{Running: true, Networks: map[string]string{"n": "10.0.0.20"}}
	r.fake.Details["rdead"] = docker.Detail{Running: true, Networks: map[string]string{"n": "10.0.0.21"}}
	_ = r.orch.earlyLan(ctx, r.tiles["a"], "rnew", true)
	_ = r.orch.earlyLan(ctx, r.tiles["a"], "rdead", true)
	must(t, r.orch.rebuildVIPs(ctx))
	s := lastScript(r)
	if !strings.Contains(s, "-s 10.0.0.20/32 -d 192.168.1.50") || !strings.Contains(s, "-s 10.0.0.21/32 -d 192.168.1.50") {
		t.Fatalf("early rules missing:\n%s", s)
	}
	must(t, r.fake.Stop(ctx, "rdead")) // crashed, no gate-failure callback
	must(t, r.orch.RevokeHostGrant(ctx, r.stack, "a", ""))
	r.orch.vipAsync.Wait()
	if s := lastScript(r); strings.Contains(s, "10.0.0.20") || strings.Contains(s, "10.0.0.21") {
		t.Fatalf("early rules survived revoke or crash:\n%s", s)
	}
}

// A recreated proxy starts on no ingress network: the tick that sees its new
// start time joins it to each domain tile's network before the push.
func TestWatchTickRejoinsIngressOnProxyRestart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newBootRig(t)
	tl := r.tiles["a"]
	must(t, r.st.Domains.Create(ctx, domainRow(tl.ID, "a.acme.io", nil)))
	r.fake.Details[ProxyContainer] = docker.Detail{Running: true, Started: "t1"}
	must(t, r.orch.watchTick(ctx)) // first sight counts as a start
	r.fake.Details[ProxyContainer] = docker.Detail{Running: true, Started: "t2"}
	n := len(r.fake.Calls())
	must(t, r.orch.watchTick(ctx))
	want := "Connect(" + domain.Ingress(tl.ID) + ", " + ProxyContainer + ", )"
	if !slices.ContainsFunc(r.fake.Calls()[n:], func(c dockerfake.Call) bool { return c.String() == want }) {
		t.Fatalf("proxy not rejoined: %v", r.fake.Calls()[n:])
	}
	n = len(r.fake.Calls())
	must(t, r.orch.watchTick(ctx)) // same start time: no rejoin
	for _, c := range r.fake.Calls()[n:] {
		if c.Method == "Connect" {
			t.Fatalf("rejoined without a restart: %v", c)
		}
	}
}

// inspectHook runs fn on every Inspect, to land another call in the gap
// between a read and the Allow that follows it.
type inspectHook struct {
	Docker
	fn func(id string)
}

func (h inspectHook) Inspect(ctx context.Context, id string) (docker.Detail, error) {
	d, err := h.Docker.Inspect(ctx, id)
	if h.fn != nil {
		h.fn(id)
	}
	return d, err
}

func earlyRig(t *testing.T) bootRig {
	t.Helper()
	r := lanRig(t)
	if _, err := r.orch.hostgrant.Approve(context.Background(), r.stack, "adm", hostgrant.Set{Lines: []string{"a lan:192.168.1.50:445"}}); err != nil {
		t.Fatal(err)
	}
	must(t, r.orch.rebuildVIPs(context.Background()))
	r.fake.Details["rnew"] = docker.Detail{Running: true, Networks: map[string]string{"n": "10.0.0.20"}}
	return r
}

// The off path lands between the sweep's snapshot and its Allow: the sweep
// must not put the cleared rule back.
func TestSweepEarlyOffPathInterleaved(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := earlyRig(t)
	_ = r.orch.earlyLan(ctx, r.tiles["a"], "rnew", true)
	h := inspectHook{Docker: r.orch.docker}
	h.fn = func(id string) {
		if id == "rnew" {
			h.fn = nil
			_ = r.orch.earlyLan(ctx, r.tiles["a"], "rnew", false)
		}
	}
	r.orch.docker = &h
	r.orch.sweepEarly(ctx, ctlNode(t, r.orch).ID)
	if strings.Contains(lastScript(r), "10.0.0.20") {
		t.Fatalf("sweep re-added a cleared early rule:\n%s", lastScript(r))
	}
	if len(r.orch.earlyIPs) != 0 {
		t.Fatalf("early entries left: %v", r.orch.earlyIPs)
	}
}

// A revoke lands after the on path's first reads: the rule must not be added.
func TestEarlyLanOnPathRevokedMeanwhile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := earlyRig(t)
	h := inspectHook{Docker: r.orch.docker}
	h.fn = func(string) { must(t, r.orch.hostgrant.Revoke(ctx, r.stack, "a")) }
	r.orch.docker = &h
	_ = r.orch.earlyLan(ctx, r.tiles["a"], "rnew", true)
	if strings.Contains(lastScript(r), "10.0.0.20") || len(r.orch.earlyIPs) != 0 {
		t.Fatalf("stale early rule added after revoke:\n%s", lastScript(r))
	}
}

// Once a VIP routes the replica its early entry is forgotten.
func TestEarlyEntryDroppedWhenRouted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := earlyRig(t)
	r.fake.Details["rnew"] = docker.Detail{Running: true, Networks: map[string]string{"n": "10.0.0.3"}} // a's routed replica
	_ = r.orch.earlyLan(ctx, r.tiles["a"], "rnew", true)
	if len(r.orch.earlyIPs) != 1 {
		t.Fatalf("early entry missing: %v", r.orch.earlyIPs)
	}
	must(t, r.orch.rebuildVIPs(ctx))
	if len(r.orch.earlyIPs) != 0 {
		t.Fatalf("routed replica still tracked: %v", r.orch.earlyIPs)
	}
}

// A finished deploy pushes the flows now, not at the minute tick.
func TestAfterDeployRebuildsRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newBootRig(t)
	must(t, r.orch.rebuildVIPs(ctx))
	*r.scripts = nil
	must(t, r.orch.afterDeploy(ctx, []string{r.tiles["a"].ID}, false))
	r.orch.vipAsync.Wait()
	if len(*r.scripts) == 0 {
		t.Fatal("deploy did not request a flow rebuild")
	}
}

// portRig is a boot rig whose tile a publishes 5432 with a source list.
func portRig(t *testing.T, allow string) bootRig {
	t.Helper()
	r := newBootRig(t)
	tl := r.tiles["a"]
	tl.PublishedPorts, tl.PublishedAllow = "5432:5432", allow
	must(t, r.st.Tiles.Update(context.Background(), tl))
	r.tiles["a"] = tl
	return r
}

// A tile's port sources reach the node's rules; the ports a running container
// really binds are limited too; a change rewrites the rules with no redeploy.
func TestPortSourcesReachRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := portRig(t, "203.0.113.0/24\n198.51.100.7")
	d := r.fake.Details["ra"]
	d.Ports = []string{"0.0.0.0:6000 -> 5432/tcp"} // the parked port change still runs the old binding
	r.fake.Details["ra"] = d
	must(t, r.orch.rebuildVIPs(ctx))
	s := lastScript(r)
	for _, want := range []string{
		"-A STACKR-FWD -m conntrack --ctstate DNAT ! --ctorigdst 10.208.0.0/12 -j STACKR-PUB",
		"-A STACKR-PUB -p tcp -m conntrack --ctorigdstport 5432 -s 203.0.113.0/24 -j RETURN",
		"-A STACKR-PUB -p tcp -m conntrack --ctorigdstport 5432 -s 198.51.100.7/32 -j RETURN",
		"-A STACKR-PUB -p tcp -m conntrack --ctorigdstport 5432 -j DROP",
		"-A STACKR-PUB -p tcp -m conntrack --ctorigdstport 6000 -s 203.0.113.0/24 -j RETURN",
		"-A STACKR-PUB -p tcp -m conntrack --ctorigdstport 6000 -j DROP",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("rules lack %q:\n%s", want, s)
		}
	}
	// b has no list: its ports stay open
	if strings.Count(s, "-A STACKR-PUB ") != 6 {
		t.Errorf("unexpected PUB rules:\n%s", s)
	}

	// an edit rewrites the rules and does not redeploy
	*r.scripts = nil
	_, j, err := r.orch.UpdateTile(ctx, r.tiles["a"].ID, func(t *Tile) error {
		t.PublishedAllow = "192.0.2.9"
		return nil
	})
	must(t, err)
	r.orch.vipAsync.Wait()
	if j != nil {
		t.Errorf("a port source change queued a job: %+v", j)
	}
	s = lastScript(r)
	if !strings.Contains(s, "--ctorigdstport 5432 -s 192.0.2.9/32 -j RETURN") || strings.Contains(s, "203.0.113.0/24") {
		t.Errorf("edit not applied:\n%s", s)
	}
}

// A list that does not resolve, or has no IPv4 source, drops every source and
// opens a problem on the tile; "anyone" renders nothing.
func TestPortSourcesClosedAndAnyone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name, allow string
		closed      bool
	}{
		{"unset ref", "${{ params.net.office }}", true},
		{"anyone", "anyone", false},
	} {
		r := portRig(t, c.allow)
		must(t, r.orch.rebuildVIPs(ctx))
		s := lastScript(r)
		if got := strings.Contains(s, "-A STACKR-PUB -p tcp -m conntrack --ctorigdstport 5432 -j DROP"); got != c.closed {
			t.Errorf("%s: closed rule = %v, want %v:\n%s", c.name, got, c.closed, s)
		}
		if strings.Contains(s, "5432 -s ") {
			t.Errorf("%s: a source was let through:\n%s", c.name, s)
		}
		if got := r.orch.hasProblem(ctx, allowProblemKey(r.tiles["a"].ID)); got != c.closed {
			t.Errorf("%s: problem open = %v, want %v", c.name, got, c.closed)
		}
	}
}

// IPv6-only list (a param value can hold one): closed, since nothing IPv4 is left.
func TestPortSourcesIPv6OnlyParamClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := portRig(t, "${{ params.net.office }}")
	_, err := r.orch.SetParams(ctx, ParamScope{Kind: "env", ID: r.env}, []ParamEntry{{Collection: "net", Name: "office", Kind: "param", Value: "2001:db8::/32"}})
	must(t, err)
	must(t, r.orch.rebuildVIPs(ctx))
	s := lastScript(r)
	if !strings.Contains(s, "--ctorigdstport 5432 -j DROP") || strings.Contains(s, "2001:db8") {
		t.Errorf("an IPv6-only list did not close the port:\n%s", s)
	}
	if !r.orch.hasProblem(ctx, allowProblemKey(r.tiles["a"].ID)) {
		t.Error("no problem opened")
	}
}

// A tile with no internet gets a drop for every address its containers hold,
// at the rebuild, at the health gate of a new replica and for a one-off run;
// a tile on open gets none, and the tile's own value beats the server rung.
func TestNoInternetReachesRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	a := r.tiles["a"]
	a.Internet = "none"
	must(t, r.st.Tiles.Update(ctx, a))
	r.tiles["a"] = a
	r.fake.Details["ra"] = docker.Detail{Running: true, Networks: map[string]string{"n": "10.0.0.3", "shared": "10.9.0.3"}}
	r.fake.Containers[1].Nets = map[string]string{"n": "10.0.0.3", "shared": "10.9.0.3"}
	must(t, r.orch.rebuildVIPs(ctx))
	s := lastScript(r)
	for _, want := range []string{"-s 10.0.0.3/32 -j DROP", "-s 10.9.0.3/32 -j DROP"} {
		if !strings.Contains(s, want) {
			t.Fatalf("rebuild lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "-s 10.0.0.5/32 -j DROP") {
		t.Fatalf("an open tile got a drop:\n%s", s)
	}
	// a replica at its health gate, and a one-off run: the same early path
	for id, ips := range map[string]map[string]string{
		"rnew": {"n": "10.0.0.20", "shared": "10.9.0.20"},
		"run1": {"n": "10.0.0.21"},
	} {
		r.fake.Details[id] = docker.Detail{Running: true, Networks: ips}
		_ = r.orch.earlyLan(ctx, a, id, true)
		for _, ip := range ips {
			if !strings.Contains(lastScript(r), "-s "+ip+"/32 -j DROP") {
				t.Fatalf("early %s lacks the drop of %s:\n%s", id, ip, lastScript(r))
			}
		}
	}
	_ = r.orch.earlyLan(ctx, a, "run1", false)
	if strings.Contains(lastScript(r), "10.0.0.21") {
		t.Fatalf("the run's drop outlived it:\n%s", lastScript(r))
	}
	// the cascade: the server says none, tile b inherits it, a's own open wins
	must(t, r.orch.settings.SetDefaults(ctx, map[string]string{"internet": "none"}))
	a.Internet = "open"
	must(t, r.st.Tiles.Update(ctx, a))
	must(t, r.orch.rebuildVIPs(ctx))
	if s = lastScript(r); !strings.Contains(s, "-s 10.0.0.3/32 -j DROP") {
		t.Fatalf("an open over the server's none runs open before approval:\n%s", s)
	}
	_, err := r.orch.hostgrant.Approve(ctx, a.StackID, "adm", hostgrant.Set{Lines: []string{"a internet:open"}})
	must(t, err)
	must(t, r.orch.rebuildVIPs(ctx))
	s = lastScript(r)
	if !strings.Contains(s, "-s 10.0.0.5/32 -j DROP") || strings.Contains(s, "-s 10.0.0.3/32 -j DROP") {
		t.Fatalf("cascade: b must be closed and a open:\n%s", s)
	}
}

// A read that fails while the port rules are gathered keeps the rules in
// place: a partial set would drop restrictions.
func TestPortRulesErrorKeepsRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := portRig(t, "203.0.113.0/24")
	must(t, r.orch.rebuildVIPs(ctx))
	*r.scripts = nil
	r.fake.Err["Inspect"] = errors.New("docker busy")
	if err := r.orch.rebuildVIPs(ctx); err == nil {
		t.Fatal("rebuild went through on a failed port read")
	}
	if len(*r.scripts) != 0 {
		t.Fatalf("rules were rewritten:\n%s", lastScript(r))
	}
	n := ctlNode(t, r.orch)
	if _, err := r.orch.portRules(ctx, n, nil); err == nil {
		t.Fatal("portRules hid the error")
	}
	if err := r.orch.filterBuildNode(docker.WithNode(ctx, n.ID)); err == nil {
		t.Fatal("a start would go on")
	}
}

// A stopped container still configured with an older host port is limited
// too: starting it must not expose that port.
func TestPortRulesCoverStoppedContainer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := portRig(t, "203.0.113.0/24")
	r.fake.Edit(func() {
		for i := range r.fake.Containers {
			if r.fake.Containers[i].ID == "ra" {
				r.fake.Containers[i].State = "exited"
			}
		}
	})
	d := r.fake.Details["ra"]
	d.Running, d.Ports, d.Bound = false, nil, []string{"0.0.0.0:6000 -> 5432/tcp"}
	r.fake.Details["ra"] = d
	must(t, r.orch.rebuildVIPs(ctx))
	if !strings.Contains(lastScript(r), "--ctorigdstport 6000 -j DROP") {
		t.Fatalf("the stopped container's port is open:\n%s", lastScript(r))
	}
}

// A container removed between the list and the inspect (the daemon's own
// not-found) is skipped, not a failed build.
func TestPortRulesSkipVanishedContainer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := portRig(t, "203.0.113.0/24")
	r.fake.Err["Inspect(ra)"] = docker.ErrNotFound
	must(t, r.orch.rebuildVIPs(ctx))
}

// A panel restart loses the early maps: a running run container of a none
// tile that no VIP routes gets its DROP back in the first rebuild, an open
// tile's gets nothing, a routed replica is not left in early, the reconcile
// right after keeps the entry, and it happens once per process.
func TestRebuildAdoptsRunningUnroutedContainers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	a := r.tiles["a"]
	a.Internet = "none"
	must(t, r.st.Tiles.Update(ctx, a))
	b := r.tiles["b"]
	run := func(id, ip string, tl store.Tile) {
		r.fake.Containers = append(r.fake.Containers,
			docker.Container{ID: id, State: "running", Labels: map[string]string{tile.LabelTile: tl.ID, tile.LabelRole: "run"}})
		r.fake.Details[id] = docker.Detail{Name: id, Running: true, Networks: map[string]string{"n": ip}}
	}
	run("runa", "10.0.0.9", a)
	run("runb", "10.0.0.11", b)
	// the restart: new process, empty maps, a table that was never rebuilt
	r.orch.earlyAdopted.Clear()
	r.orch.earlyIPs = map[string]earlyEnt{}
	fresh := vip.New()
	fresh.Restore = r.table.Restore
	fresh.Exec = r.table.Exec
	r.orch.vip.(*nodeVIPs).Attach(ctlNode(t, r.orch).ID, fresh)
	*r.scripts = nil
	// adoption alone applies nothing: a ruleset with no filter table would
	// flush STACKR-FWD until the rebuild lands
	r.orch.adoptEarly(ctx, ctlNode(t, r.orch).ID)
	if len(*r.scripts) != 0 || len(r.orch.earlyIPs) != 2 { // the run container and the unrouted-yet replica
		t.Fatalf("adoption applied rules before the first rebuild: %v %+v", *r.scripts, r.orch.earlyIPs)
	}
	r.orch.earlyAdopted.Clear() // the rebuild below adopts for itself
	r.orch.earlyIPs = map[string]earlyEnt{}
	must(t, r.orch.rebuildVIPs(ctx))
	if len(*r.scripts) != 1 || !strings.Contains((*r.scripts)[0], "*filter\n:STACKR-FWD") {
		t.Fatalf("first restore must carry the filter table: %v", *r.scripts)
	}
	s := lastScript(r)
	if !strings.Contains(s, "-s 10.0.0.9/32 -j DROP") {
		t.Fatalf("the none run container is open after the restart:\n%s", s)
	}
	if strings.Contains(s, "-s 10.0.0.11/32 -j DROP") || strings.Contains(s, "-s 10.0.0.5/32 -j DROP") {
		t.Fatalf("an open tile's container was dropped:\n%s", s)
	}
	node := ctlNode(t, r.orch).ID
	if _, ok := r.orch.earlyIPs[earlyKey(node, "runa")]; !ok || len(r.orch.earlyIPs) != 1 {
		t.Fatalf("early entries (routed replica must not stay): %+v", r.orch.earlyIPs)
	}
	// the next tick's reconcile keeps it
	must(t, r.orch.rebuildVIPs(ctx))
	if !strings.Contains(lastScript(r), "-s 10.0.0.9/32 -j DROP") || len(r.orch.earlyIPs) != 1 {
		t.Fatalf("the reconcile dropped the entry:\n%s", lastScript(r))
	}
	// once per process: a lost entry is not adopted again
	r.orch.earlyIPs = map[string]earlyEnt{}
	must(t, r.orch.rebuildVIPs(ctx))
	if len(r.orch.earlyIPs) != 0 {
		t.Fatalf("adopted twice: %+v", r.orch.earlyIPs)
	}
}

// A hold on a node whose table is not built yet fails: Allow would only
// declare it, and nothing would be on the node when the container starts or
// joins the network. Once the rules are built it works.
func TestHoldFailsOnUnbuiltTable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	a := r.tiles["a"]
	a.Internet = "none"
	must(t, r.st.Tiles.Update(ctx, a))
	r.fake.Addrs = map[string][2]string{"n": {"", "10.0.0.0/24"}, "ing": {"", "10.7.0.0/24"}}
	fresh := vip.New()
	fresh.Restore = r.table.Restore
	fresh.Exec = r.table.Exec
	r.orch.vip.(*nodeVIPs).Attach(ctlNode(t, r.orch).ID, fresh)
	*r.scripts = nil
	if _, err := r.orch.holdNone(ctx, a, "api-1", []docker.NetAttach{{Name: "n"}}); err == nil {
		t.Fatal("create-time hold went through on an unbuilt table")
	}
	if _, err := r.orch.holdIngress(ctx, a, "api-1", []docker.NetAttach{{Name: "ing"}}); err == nil {
		t.Fatal("ingress hold went through on an unbuilt table")
	}
	if len(r.orch.earlyIPs) != 0 || len(*r.scripts) != 0 || len(fresh.EarlyKeys()) != 0 {
		t.Fatalf("a failed hold left state: %+v %v", r.orch.earlyIPs, *r.scripts)
	}
	r.fake.Details["c1"] = docker.Detail{ID: "c1", Name: "api-1", Running: true, Networks: map[string]string{"n": "10.0.0.200"}}
	if err := r.orch.earlyLan(ctx, a, "c1", true); err == nil || len(r.orch.earlyIPs) != 0 {
		t.Fatalf("a start's early rules went through on an unbuilt table: %v", err)
	}
	must(t, r.orch.rebuildVIPs(ctx))
	if _, err := r.orch.holdNone(ctx, a, "api-1", []docker.NetAttach{{Name: "n"}}); err != nil {
		t.Fatal(err)
	}
}

// A tile with no internet gets addresses it picked itself and their drops
// before the container exists: clear of used ones, one per network, taken over
// by the container once it is up, gone with a failed start; an open tile's
// networks come back untouched.
func TestHoldNoneDropsBeforeCreate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	a := r.tiles["a"]
	a.Internet = "none"
	must(t, r.st.Tiles.Update(ctx, a))
	r.fake.Addrs = map[string][2]string{"n": {"", "10.0.0.0/24"}, "shared": {"", "10.9.0.0/24"}}
	// .254 is a running container's, .253 a stopped one's pinned address.
	r.fake.Containers = append(r.fake.Containers,
		docker.Container{ID: "busy", State: "running", Nets: map[string]string{"n": "10.0.0.254"}},
		docker.Container{ID: "idle", State: "exited"})
	r.fake.Details["idle"] = docker.Detail{Pinned: map[string]string{"n": "10.0.0.253"}}
	nets := []docker.NetAttach{{Name: "n"}, {Name: "shared", Aliases: []string{"x"}}}
	got, err := r.orch.holdNone(ctx, a, "api-1", nets)
	must(t, err)
	if got[0].IPv4 != "10.0.0.252" || got[1].IPv4 != "10.9.0.254" || got[1].Aliases[0] != "x" {
		t.Fatalf("picked %+v", got)
	}
	for _, ip := range []string{"10.0.0.252", "10.9.0.254"} {
		if !strings.Contains(lastScript(r), "-s "+ip+"/32 -j DROP") {
			t.Fatalf("no drop for %s before the container exists:\n%s", ip, lastScript(r))
		}
	}
	// a second pick, at once, takes other addresses
	got2, err := r.orch.holdNone(ctx, a, "api-2", nets)
	must(t, err)
	if got2[0].IPv4 == got[0].IPv4 || got2[1].IPv4 == got[1].IPv4 {
		t.Fatalf("two holds picked the same address: %+v %+v", got, got2)
	}
	// the container is up: the entry is its own now, the drops stay
	r.fake.Details["c1"] = docker.Detail{Name: "api-1", Running: true,
		Networks: map[string]string{"n": got[0].IPv4, "shared": got[1].IPv4}}
	must(t, r.orch.earlyLan(ctx, a, "c1", true))
	if _, held := r.orch.earlyIPs[earlyKey("", "api-1")]; held || len(r.orch.earlyIPs) != 2 {
		t.Fatalf("early entries: %+v", r.orch.earlyIPs)
	}
	if !strings.Contains(lastScript(r), "-s "+got[1].IPv4+"/32 -j DROP") {
		t.Fatalf("the drop went at the handover:\n%s", lastScript(r))
	}
	// the other one never started: its drops go, the first one's stay
	r.orch.unholdNone(ctx, a, "api-2")
	if s := lastScript(r); strings.Contains(s, got2[0].IPv4+"/32") || !strings.Contains(s, got[0].IPv4+"/32") {
		t.Fatalf("release:\n%s", s)
	}
	// a failed start of a created container: Early(off) by id finds the hold by name
	got3, err := r.orch.holdNone(ctx, a, "api-3", nets)
	must(t, err)
	r.fake.Details["c3"] = docker.Detail{Name: "api-3"}
	must(t, r.orch.earlyLan(ctx, a, "c3", false))
	if strings.Contains(lastScript(r), got3[0].IPv4+"/32") {
		t.Fatalf("a failed start left its drop:\n%s", lastScript(r))
	}
	// an open tile keeps what Docker gives
	b := r.tiles["b"]
	b.Internet = "open"
	must(t, r.st.Tiles.Update(ctx, b))
	n := len(*r.scripts)
	same, err := r.orch.holdNone(ctx, b, "b-1", nets)
	must(t, err)
	if same[0].IPv4 != "" || same[1].IPv4 != "" || len(*r.scripts) != n {
		t.Fatalf("open tile held: %+v", same)
	}
}

// The hold is the entry's only guard until the container takes it over: a
// sweep inside holdTTL leaves it, one after it clears it.
func TestHoldSurvivesSweepWithinTTL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	a := r.tiles["a"]
	a.Internet = "none"
	must(t, r.st.Tiles.Update(ctx, a))
	r.fake.Addrs = map[string][2]string{"n": {"", "10.0.0.0/24"}}
	got, err := r.orch.holdNone(ctx, a, "api-1", []docker.NetAttach{{Name: "n"}})
	must(t, err)
	node := ctlNode(t, r.orch)
	r.orch.sweepEarly(ctx, node.ID)
	if !strings.Contains(lastScript(r), got[0].IPv4+"/32 -j DROP") {
		t.Fatalf("sweep dropped a fresh hold:\n%s", lastScript(r))
	}
	for k, e := range r.orch.earlyIPs {
		e.pre = e.pre.Add(-2 * holdTTL)
		r.orch.earlyIPs[k] = e
	}
	r.orch.sweepEarly(ctx, node.ID)
	if strings.Contains(lastScript(r), got[0].IPv4+"/32") || len(r.orch.earlyIPs) != 0 {
		t.Fatalf("an expired hold stayed:\n%s", lastScript(r))
	}
}

// The minute rebuild keeps the drop of a none tile's container that is not
// running, so one Docker restarts itself never runs open; removing it clears the drop.
func TestRebuildKeepsDropOfStoppedNoneContainer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	a := r.tiles["a"]
	a.Internet = "none"
	must(t, r.st.Tiles.Update(ctx, a))
	r.fake.Containers[1].State = "exited"
	r.fake.Containers[1].Nets = nil
	r.fake.Details["ra"] = docker.Detail{Pinned: map[string]string{"n": "10.0.0.250"}}
	must(t, r.orch.rebuildVIPs(ctx))
	if !strings.Contains(lastScript(r), "-s 10.0.0.250/32 -j DROP") {
		t.Fatalf("no drop for the stopped container:\n%s", lastScript(r))
	}
	a.Internet = "open"
	must(t, r.st.Tiles.Update(ctx, a))
	must(t, r.orch.rebuildVIPs(ctx))
	if strings.Contains(lastScript(r), "10.0.0.250") {
		t.Fatalf("an open tile's stopped container is closed:\n%s", lastScript(r))
	}
	a.Internet = "none"
	must(t, r.st.Tiles.Update(ctx, a))
	r.fake.Containers = slices.DeleteFunc(r.fake.Containers, func(c docker.Container) bool { return c.ID == "ra" })
	must(t, r.orch.rebuildVIPs(ctx))
	if strings.Contains(lastScript(r), "10.0.0.250") {
		t.Fatalf("the drop outlived the container:\n%s", lastScript(r))
	}
}

// A running replica's hold on its ingress address has its own entry: the
// create-time hold stays tracked beside it, earlyLan hands over only that one,
// the ingress one declares the drop alone (no lan lines), and Early(off) or an
// unhold of the network releases it.
func TestIngressHoldHasItsOwnEntry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	a := r.tiles["a"]
	a.Internet = "none"
	must(t, r.st.Tiles.Update(ctx, a))
	r.fake.Addrs = map[string][2]string{"n": {"", "10.0.0.0/24"}, "ing": {"", "10.7.0.0/24"}}
	own, err := r.orch.holdNone(ctx, a, "api-1", []docker.NetAttach{{Name: "n"}})
	must(t, err)
	ing, err := r.orch.holdIngress(ctx, a, "api-1", []docker.NetAttach{{Name: "ing"}})
	must(t, err)
	ip1, ip2 := own[0].IPv4, ing[0].IPv4
	if ip1 == "" || ip2 == "" || len(r.orch.earlyIPs) != 2 {
		t.Fatalf("own %q ingress %q entries %+v", ip1, ip2, r.orch.earlyIPs)
	}
	script := lastScript(r)
	for _, l := range strings.Split(script, "\n") {
		if strings.Contains(l, "-s "+ip2+"/32") && !strings.HasSuffix(l, "-j DROP") {
			t.Fatalf("a lan line from the ingress address: %q", l)
		}
	}
	// OpenIngress ran before earlyLan(on): the hand-over takes only the create hold
	r.fake.Details["c1"] = docker.Detail{Name: "api-1", Running: true, Networks: map[string]string{"n": ip1, "ing": ip2}}
	must(t, r.orch.earlyLan(ctx, a, "c1", true))
	if _, ok := r.orch.earlyIPs[earlyKey(ctlNode(t, r.orch).ID, "api-1@ing")]; !ok || len(r.orch.earlyIPs) != 2 {
		t.Fatalf("entries after the hand-over: %+v", r.orch.earlyIPs)
	}
	for _, ip := range []string{ip1, ip2} {
		if !strings.Contains(lastScript(r), "-s "+ip+"/32 -j DROP") {
			t.Fatalf("no drop for %s:\n%s", ip, lastScript(r))
		}
	}
	// Early(off) clears both
	must(t, r.orch.earlyLan(ctx, a, "c1", false))
	if len(r.orch.earlyIPs) != 0 || strings.Contains(lastScript(r), ip1+"/32") || strings.Contains(lastScript(r), ip2+"/32") {
		t.Fatalf("off left entries %+v:\n%s", r.orch.earlyIPs, lastScript(r))
	}
	// unhold of the network releases the ingress hold alone
	own, err = r.orch.holdNone(ctx, a, "api-2", []docker.NetAttach{{Name: "n"}})
	must(t, err)
	ing, err = r.orch.holdIngress(ctx, a, "api-2", []docker.NetAttach{{Name: "ing"}})
	must(t, err)
	r.orch.unhold(ctx, a, "api-2", "ing")
	if s := lastScript(r); strings.Contains(s, ing[0].IPv4+"/32") || !strings.Contains(s, own[0].IPv4+"/32") {
		t.Fatalf("unhold:\n%s", s)
	}
	// a sweep clears an ingress hold whose address the running container no longer has
	ing, err = r.orch.holdIngress(ctx, a, "api-2", []docker.NetAttach{{Name: "ing"}})
	must(t, err)
	r.fake.Details["api-2"] = docker.Detail{Name: "api-2", Running: true, Networks: map[string]string{"n": own[0].IPv4}}
	for k, e := range r.orch.earlyIPs {
		e.pre = e.pre.Add(-2 * holdTTL)
		r.orch.earlyIPs[k] = e
	}
	r.orch.sweepEarly(ctx, ctlNode(t, r.orch).ID)
	if s := lastScript(r); strings.Contains(s, ing[0].IPv4+"/32") || !strings.Contains(s, own[0].IPv4+"/32") {
		t.Fatalf("sweep:\n%s", s)
	}
}

// The container is removed before the off path runs (Inspect fails): the
// ingress hold, found by the container id it recorded, still goes.
func TestIngressHoldReleasedWhenContainerAlreadyGone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	a := r.tiles["a"]
	a.Internet = "none"
	must(t, r.st.Tiles.Update(ctx, a))
	r.fake.Addrs = map[string][2]string{"ing": {"", "10.7.0.0/24"}}
	r.fake.Details["api-1"] = docker.Detail{ID: "c1", Name: "api-1", Running: true}
	ing, err := r.orch.holdIngress(ctx, a, "api-1", []docker.NetAttach{{Name: "ing"}})
	must(t, err)
	ip := ing[0].IPv4
	if !strings.Contains(lastScript(r), ip+"/32 -j DROP") {
		t.Fatalf("no drop:\n%s", lastScript(r))
	}
	delete(r.fake.Details, "api-1")
	delete(r.fake.Details, "c1") // removed: Inspect fails
	must(t, r.orch.earlyLan(ctx, a, "c1", false))
	if len(r.orch.earlyIPs) != 0 || strings.Contains(lastScript(r), ip+"/32") {
		t.Fatalf("off left the ingress hold %+v:\n%s", r.orch.earlyIPs, lastScript(r))
	}
}

// An ingress hold is for a container that exists: the sweep releases it at
// once when the container is gone, and gives one that is still there (mid
// connect) ingressGrace; a create-time hold keeps its holdTTL.
func TestSweepIngressHold(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	a := r.tiles["a"]
	a.Internet = "none"
	must(t, r.st.Tiles.Update(ctx, a))
	r.fake.Addrs = map[string][2]string{"n": {"", "10.0.0.0/24"}, "ing": {"", "10.7.0.0/24"}}
	node := ctlNode(t, r.orch).ID
	own, err := r.orch.holdNone(ctx, a, "api-0", []docker.NetAttach{{Name: "n"}})
	must(t, err)
	// existing container, address not on it yet: kept inside the grace
	r.fake.Details["api-1"] = docker.Detail{ID: "c1", Name: "api-1", Running: true, Networks: map[string]string{}}
	mid, err := r.orch.holdIngress(ctx, a, "api-1", []docker.NetAttach{{Name: "ing"}})
	must(t, err)
	// container gone (docker says not found): released now
	r.fake.Err = map[string]error{"Inspect(api-2)": errs.ErrNotFound}
	gone, err := r.orch.holdIngress(ctx, a, "api-2", []docker.NetAttach{{Name: "ing"}})
	must(t, err)
	r.orch.sweepEarly(ctx, node)
	s := lastScript(r)
	if strings.Contains(s, gone[0].IPv4+"/32") {
		t.Fatalf("a gone container's ingress hold waited:\n%s", s)
	}
	if !strings.Contains(s, mid[0].IPv4+"/32 -j DROP") || !strings.Contains(s, own[0].IPv4+"/32 -j DROP") {
		t.Fatalf("a mid-connect or create-time hold was released:\n%s", s)
	}
	// past the grace the missing address releases it; the create-time hold stays
	k := earlyKey(node, "api-1@ing")
	e := r.orch.earlyIPs[k]
	e.pre = e.pre.Add(-2 * ingressGrace)
	r.orch.earlyIPs[k] = e
	r.orch.sweepEarly(ctx, node)
	s = lastScript(r)
	if strings.Contains(s, mid[0].IPv4+"/32") || !strings.Contains(s, own[0].IPv4+"/32 -j DROP") {
		t.Fatalf("after the grace:\n%s", s)
	}
}

// A stop-first redeploy: the new replica reuses the old one's name, so its
// ingress hold has the old hold's key. The old address must not be left in
// the table with nothing tracking it (the DROP stayed 14 minutes on a rig).
func TestIngressHoldReusedKeyClearsOldAddress(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	a := r.tiles["a"]
	a.Internet = "none"
	must(t, r.st.Tiles.Update(ctx, a))
	r.fake.Addrs = map[string][2]string{"n": {"", "10.0.0.0/24"}, "ing": {"", "10.7.0.0/24"}}
	node := ctlNode(t, r.orch).ID
	r.fake.Details["api-1"] = docker.Detail{ID: "c1", Name: "api-1", Running: true}
	old, err := r.orch.holdIngress(ctx, a, "api-1", []docker.NetAttach{{Name: "ing"}})
	must(t, err)
	// the old container goes with no off call that finds its hold; the new one has the same name
	delete(r.fake.Details, "api-1")
	r.fake.Details["api-1"] = docker.Detail{ID: "c2", Name: "api-1", Running: true}
	cur, err := r.orch.holdIngress(ctx, a, "api-1", []docker.NetAttach{{Name: "ing"}})
	must(t, err)
	if old[0].IPv4 == cur[0].IPv4 {
		t.Skip("same address picked")
	}
	for k, e := range r.orch.earlyIPs {
		e.pre = e.pre.Add(-2 * holdTTL)
		r.orch.earlyIPs[k] = e
	}
	must(t, r.orch.rebuildVIPs(ctx))
	r.orch.sweepEarly(ctx, node)
	if s := lastScript(r); strings.Contains(s, old[0].IPv4+"/32") {
		t.Fatalf("the replaced hold's address stayed dropped:\n%s", s)
	}
}

// A container removed outside stackr (no off call, name not reused): the next
// sweep releases its ingress hold.
func TestSweepReleasesIngressHoldOfRemovedContainer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	a := r.tiles["a"]
	a.Internet = "none"
	must(t, r.st.Tiles.Update(ctx, a))
	r.fake.Addrs = map[string][2]string{"ing": {"", "10.7.0.0/24"}}
	r.fake.Details["api-1"] = docker.Detail{ID: "c1", Name: "api-1", Running: true}
	ing, err := r.orch.holdIngress(ctx, a, "api-1", []docker.NetAttach{{Name: "ing"}})
	must(t, err)
	delete(r.fake.Details, "api-1")
	r.fake.Err = map[string]error{"Inspect(api-1)": errs.ErrNotFound}
	r.orch.sweepEarly(ctx, ctlNode(t, r.orch).ID)
	if len(r.orch.earlyIPs) != 0 || strings.Contains(lastScript(r), ing[0].IPv4+"/32") {
		t.Fatalf("hold outlived the container %+v:\n%s", r.orch.earlyIPs, lastScript(r))
	}
}

// A running none tile is deleted: Teardown removes its containers with no off
// call, so the ingress hold stays until the sweep, which asks Docker for the
// container and gets the daemon's own not-found (docker.ErrNotFound, not
// errs.ErrNotFound). That answer must count as gone (the DROP stayed 30+
// minutes on the cluster).
func TestSweepReleasesIngressHoldOfDeletedRunningTile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	a := r.tiles["a"]
	a.Internet = "none"
	must(t, r.st.Tiles.Update(ctx, a))
	r.fake.Addrs = map[string][2]string{"ing": {"", "10.7.0.0/24"}}
	r.fake.Details["api-1"] = docker.Detail{ID: "c1", Name: "api-1", Running: true}
	ing, err := r.orch.holdIngress(ctx, a, "api-1", []docker.NetAttach{{Name: "ing"}})
	must(t, err)
	ip := ing[0].IPv4
	must(t, r.orch.rebuildVIPs(ctx))
	// the delete: containers and row go, no earlyLan(off)
	must(t, r.st.Tiles.Delete(ctx, a.ID))
	delete(r.fake.Details, "api-1")
	r.fake.Containers = slices.DeleteFunc(r.fake.Containers, func(c docker.Container) bool { return c.Labels[tile.LabelTile] == a.ID })
	r.fake.Err["Inspect(api-1)"] = docker.ErrNotFound
	must(t, r.orch.rebuildVIPs(ctx))
	if len(r.orch.earlyIPs) != 0 || strings.Contains(lastScript(r), ip+"/32") {
		t.Fatalf("hold outlived the deleted tile %+v:\n%s", r.orch.earlyIPs, lastScript(r))
	}
}

// The sweep clears a table entry no earlyIPs entry accounts for, and keeps
// every tracked one: a create-time hold (young and old), an ingress hold, a
// by-id entry, and every address of a multi-address entry.
func TestSweepReconcilesUntrackedEarlyEntries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	a := r.tiles["a"]
	a.Internet = "none"
	must(t, r.st.Tiles.Update(ctx, a))
	r.fake.Addrs = map[string][2]string{"n": {"", "10.0.0.0/24"}, "ing": {"", "10.7.0.0/24"}}
	node := ctlNode(t, r.orch).ID
	young, err := r.orch.holdNone(ctx, a, "api-0", []docker.NetAttach{{Name: "n"}, {Name: "ing"}})
	must(t, err)
	old, err := r.orch.holdNone(ctx, a, "api-3", []docker.NetAttach{{Name: "n"}})
	must(t, err)
	k := earlyKey(node, "api-3")
	e := r.orch.earlyIPs[k]
	e.pre = e.pre.Add(-2 * holdTTL)
	r.orch.earlyIPs[k] = e
	r.fake.Details["api-3"] = docker.Detail{ID: "c3", Name: "api-3", Running: true, Networks: map[string]string{"n": old[0].IPv4}}
	r.fake.Details["api-1"] = docker.Detail{ID: "c1", Name: "api-1", Running: true, Networks: map[string]string{}}
	ingH, err := r.orch.holdIngress(ctx, a, "api-1", []docker.NetAttach{{Name: "ing"}})
	must(t, err)
	// a by-id entry of a running container
	r.fake.Details["rid"] = docker.Detail{ID: "rid", Name: "rid-n", Running: true, Networks: map[string]string{"n": "10.0.0.9"}}
	must(t, r.orch.earlyLan(ctx, a, "rid", true))
	// an orphan: a table entry with no map entry
	must(t, r.table.Allow(ctx, "10.0.0.77", nil, []string{"10.0.0.77"}))
	if !strings.Contains(lastScript(r), "10.0.0.77/32 -j DROP") {
		t.Fatalf("setup: no orphan drop:\n%s", lastScript(r))
	}
	r.orch.sweepEarly(ctx, node)
	s := lastScript(r)
	if strings.Contains(s, "10.0.0.77/32") {
		t.Fatalf("orphan kept:\n%s", s)
	}
	for _, ip := range []string{young[0].IPv4, young[1].IPv4, old[0].IPv4, ingH[0].IPv4, "10.0.0.9"} {
		if !strings.Contains(r.table.Full(), ip+"/32 -j DROP") {
			t.Errorf("tracked %s lost its drop:\n%s", ip, r.table.Full())
		}
	}
}

// earlyLan(on) taking over a hold whose address is not the container's
// releases the held one.
func TestEarlyLanReleasesHoldOfAnotherAddress(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	a := r.tiles["a"]
	a.Internet = "none"
	must(t, r.st.Tiles.Update(ctx, a))
	r.fake.Addrs = map[string][2]string{"n": {"", "10.0.0.0/24"}}
	held, err := r.orch.holdNone(ctx, a, "api-0", []docker.NetAttach{{Name: "n"}})
	must(t, err)
	other := "10.0.0.9"
	if held[0].IPv4 == other {
		other = "10.0.0.8"
	}
	r.fake.Details["c0"] = docker.Detail{ID: "c0", Name: "api-0", Running: true, Networks: map[string]string{"n": other}}
	must(t, r.orch.earlyLan(ctx, a, "c0", true))
	s := lastScript(r)
	if strings.Contains(s, held[0].IPv4+"/32") || !strings.Contains(s, other+"/32 -j DROP") {
		t.Fatalf("after the handover:\n%s", s)
	}
}

// Releasing the ingress hold of a replica (domain removed) also takes its
// address off the tile's VIP at once, not at the next tick.
func TestIngressUnholdAppliesAtOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	a := r.tiles["a"]
	a.Internet = "none"
	must(t, r.st.Tiles.Update(ctx, a))
	r.fake.Addrs = map[string][2]string{domain.Ingress(a.ID): {"", "10.7.0.0/24"}}
	r.fake.Details["ra"] = docker.Detail{ID: "ra", Name: "api-1", Running: true, Networks: map[string]string{"n": "10.0.0.3"}}
	ing, err := r.orch.holdIngress(ctx, a, "api-1", []docker.NetAttach{{Name: domain.Ingress(a.ID)}})
	must(t, err)
	ip := ing[0].IPv4
	// the container is on the ingress network: the route closes it
	r.fake.Details["ra"] = docker.Detail{ID: "ra", Name: "api-1", Running: true, Networks: map[string]string{"n": "10.0.0.3", domain.Ingress(a.ID): ip}}
	must(t, r.orch.rebuildVIPs(ctx))
	if !strings.Contains(lastScript(r), ip+"/32 -j DROP") {
		t.Fatalf("setup: no drop:\n%s", lastScript(r))
	}
	// the domain goes: disconnected, then the leaf releases the hold
	r.fake.Details["ra"] = docker.Detail{ID: "ra", Name: "api-1", Running: true, Networks: map[string]string{"n": "10.0.0.3"}}
	r.fake.Members = map[string][]string{domain.Ingress(a.ID): {"ra"}}
	must(t, r.orch.domains.CloseIngress(ctx, a.ID))
	if strings.Contains(lastScript(r), ip+"/32") {
		t.Fatalf("drop stayed after the release:\n%s", lastScript(r))
	}
}

// The off path now runs after the container is removed: Inspect answers the
// daemon's not-found, and both the container's own by-id entry and its
// ingress hold still go, DROPs and all.
func TestEarlyOffAfterRemovalReleasesByIDAndIngress(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	a := r.tiles["a"]
	a.Internet = "none"
	must(t, r.st.Tiles.Update(ctx, a))
	r.fake.Addrs = map[string][2]string{"ing": {"", "10.7.0.0/24"}}
	r.fake.Details["c1"] = docker.Detail{ID: "c1", Name: "api-1", Running: true, Networks: map[string]string{"n": "10.0.0.20"}}
	r.fake.Details["api-1"] = r.fake.Details["c1"]
	must(t, r.orch.earlyLan(ctx, a, "c1", true))
	ing, err := r.orch.holdIngress(ctx, a, "api-1", []docker.NetAttach{{Name: "ing"}})
	must(t, err)
	ip := ing[0].IPv4
	s := lastScript(r)
	if !strings.Contains(s, "10.0.0.20/32 -j DROP") || !strings.Contains(s, ip+"/32 -j DROP") || len(r.orch.earlyIPs) != 2 {
		t.Fatalf("entries %+v:\n%s", r.orch.earlyIPs, s)
	}
	must(t, r.fake.StopRemove(ctx, "c1"))
	delete(r.fake.Details, "c1")
	delete(r.fake.Details, "api-1")
	r.fake.Err["Inspect(c1)"] = docker.ErrNotFound
	must(t, r.orch.earlyLan(ctx, a, "c1", false))
	s = lastScript(r)
	if len(r.orch.earlyIPs) != 0 || strings.Contains(s, "10.0.0.20/32") || strings.Contains(s, ip+"/32") {
		t.Fatalf("off left entries %+v:\n%s", r.orch.earlyIPs, s)
	}
}

// A first rebuild on a fresh table that could not read a tile applies nothing:
// a Merge would overwrite the DROPs the boot unit restored. The adopted
// entries stay declared for the retry, which applies everything.
func TestFirstRebuildWithFailedTileAppliesNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	a := r.tiles["a"]
	a.Internet = "none"
	must(t, r.st.Tiles.Update(ctx, a))
	r.fake.Containers = append(r.fake.Containers,
		docker.Container{ID: "runa", State: "running", Labels: map[string]string{tile.LabelTile: a.ID, tile.LabelRole: "run"}})
	r.fake.Details["runa"] = docker.Detail{Name: "runa", Running: true, Networks: map[string]string{"n": "10.0.0.9"}}
	r.orch.earlyAdopted.Clear()
	r.orch.earlyIPs = map[string]earlyEnt{}
	fresh := vip.New()
	fresh.Restore = r.table.Restore
	fresh.Exec = r.table.Exec
	r.orch.vip.(*nodeVIPs).Attach(ctlNode(t, r.orch).ID, fresh)
	*r.scripts = nil
	good := r.fake.Details["pa"]
	r.fake.Details["pa"] = docker.Detail{Running: true, Networks: map[string]string{}}
	if err := r.orch.rebuildVIPs(ctx); err == nil {
		t.Fatal("a rebuild with an unreadable tile reported success")
	}
	if len(*r.scripts) != 0 || fresh.Built() {
		t.Fatalf("a fresh table applied rules: %v built=%v", *r.scripts, fresh.Built())
	}
	r.fake.Details["pa"] = good
	must(t, r.orch.rebuildVIPs(ctx))
	if !fresh.Built() || !strings.Contains(lastScript(r), "-s 10.0.0.9/32 -j DROP") {
		t.Fatalf("the retry lost the adopted entry:\n%v", *r.scripts)
	}
}

// A failing subnet read keeps the rules: a subnet missing from Own would
// never reach the none DROPs.
func TestOwnNetsReadErrorKeepsRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newBootRig(t)
	r.fake.Err["UsedSubnets"] = errors.New("docker busy")
	if err := r.orch.rebuildVIPs(ctx); err == nil {
		t.Fatal("rebuild went through on a failed subnet read")
	}
	if len(*r.scripts) != 0 {
		t.Fatalf("rules were applied:\n%s", lastScript(r))
	}
}

// failingSetting answers a read error for one key.
type failingSetting struct {
	store.SettingStore
	key string
}

func (f failingSetting) Get(ctx context.Context, key string) (string, bool, error) {
	if key == f.key {
		return "", false, errors.New("db busy")
	}
	return f.SettingStore.Get(ctx, key)
}

// An unreadable sites_through must not read as "direct": no proxy config is
// built, a loosening save is refused.
func TestUnreadableSitesThroughFailsClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newBootRig(t)
	r.orch.settings = settings.New(failingSetting{r.st.Settings, "sites_through"}, nil)
	if _, err := r.orch.proxyConfigs(ctx); err == nil {
		t.Error("proxyConfigs built a config without the proxy guards")
	}
	loose := DomainExtras{Through: domain.ThroughDirect}
	if err := r.orch.checkLoosen(ctx, loose, DomainExtras{}); err == nil {
		t.Error("checkLoosen let a site go direct on an unreadable policy")
	}
}

// A none tile whose row says host_network but holds no network:host grant
// keeps its DROPs through a rebuild and still gets its holds.
func TestHostNetworkRowWithoutGrantStaysCut(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	a := r.tiles["a"]
	a.Internet, a.HostNetwork = "none", true
	must(t, r.st.Tiles.Update(ctx, a))
	r.fake.Addrs = map[string][2]string{"n": {"", "10.0.0.0/24"}}
	must(t, r.orch.rebuildVIPs(ctx))
	if !strings.Contains(lastScript(r), "-s 10.0.0.3/32 -j DROP") {
		t.Fatalf("the row alone lifted the cut:\n%s", lastScript(r))
	}
	if _, err := r.orch.holdNone(ctx, a, "api-1", []docker.NetAttach{{Name: "n"}}); err != nil {
		t.Fatal(err)
	}
	if len(r.orch.earlyIPs) == 0 {
		t.Fatal("no hold taken for a host_network row without a grant")
	}
	_, err := r.orch.hostgrant.Approve(ctx, a.StackID, "adm", hostgrant.Set{Lines: []string{"a network:host"}})
	must(t, err)
	must(t, r.orch.rebuildVIPs(ctx))
	if strings.Contains(lastScript(r), "-s 10.0.0.3/32 -j DROP") {
		t.Fatalf("a granted host network is still cut:\n%s", lastScript(r))
	}
}

// A container with a hold that has no address on its network (it exits at
// once) keeps the hold and the start fails: Docker's restart policy could
// bring it back on the pinned address.
func TestEarlyLanKeepsHoldOfAddresslessContainer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	a := r.tiles["a"]
	a.Internet = "none"
	must(t, r.st.Tiles.Update(ctx, a))
	r.fake.Addrs = map[string][2]string{"n": {"", "10.0.0.0/24"}}
	must(t, r.orch.rebuildVIPs(ctx))
	if _, err := r.orch.holdNone(ctx, a, "api-1", []docker.NetAttach{{Name: "n"}}); err != nil {
		t.Fatal(err)
	}
	r.fake.Details["c1"] = docker.Detail{ID: "c1", Name: "api-1", Networks: map[string]string{}}
	if err := r.orch.earlyLan(ctx, a, "c1", true); err == nil {
		t.Fatal("an addressless container's start went on")
	}
	if len(r.orch.earlyIPs) != 1 || len(r.table.EarlyKeys()) != 1 {
		t.Fatalf("the hold was released: %+v %v", r.orch.earlyIPs, r.table.EarlyKeys())
	}
}

// A non-admin cannot set open under a server none, whatever the org says.
func TestCheckLoosenInternetServerNoneOrgOpen(t *testing.T) {
	t.Parallel()
	r := newBootRig(t)
	none, open := "none", "open"
	lv := []settings.Settings{{Internet: &none}, {Internet: &open}}
	if err := r.orch.checkLoosenInternet(WithActor(context.Background(), "", ""), lv); err == nil {
		t.Fatal("an org open hid the server's none")
	}
}

// A tile with nothing to declare never touches Docker in early(on): its
// container may live on another node (a failover's pooler), where the env
// node's Inspect says "no such container". A lan-only tile that cannot be
// declared is not stopped either: the minute rebuild brings the rule. A none
// tile is still fatal.
func TestEarlyOnNeedsNothingOrOnlyLanIsNotFatal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := lanRig(t)
	a := r.tiles["a"]
	r.fake.Err["Inspect(c1)"] = docker.ErrNotFound
	if err := r.orch.earlyLan(ctx, a, "c1", true); err != nil { // lan line asked, not granted
		t.Fatalf("open tile: %v", err)
	}
	for _, c := range r.fake.Calls() {
		if c.String() == "Inspect(c1)" {
			t.Fatalf("an open tile inspected its container: %v", r.fake.Calls())
		}
	}
	_, err := r.orch.hostgrant.Approve(ctx, a.StackID, "adm", hostgrant.Set{Lines: []string{"a lan:192.168.1.50:445"}})
	must(t, err)
	if err := r.orch.earlyLan(ctx, a, "c1", true); err != nil {
		t.Fatalf("lan-only tile on another node: %v", err)
	}
	a.Internet = "none"
	must(t, r.st.Tiles.Update(ctx, a))
	if err := r.orch.earlyLan(ctx, a, "c1", true); err == nil {
		t.Fatal("a none tile went on without its drop")
	}
}

// Removing the last published port rewrites STACKR-PUB empty: the chain is
// still named in the restore, or its old rules would stay on the node.
func TestRemovingLastPortFlushesPortRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := portRig(t, "203.0.113.0/24")
	must(t, r.orch.rebuildVIPs(ctx))
	if !strings.Contains(lastScript(r), "-A STACKR-PUB ") {
		t.Fatalf("no port rules to remove:\n%s", lastScript(r))
	}
	a := r.tiles["a"]
	a.PublishedPorts, a.PublishedAllow = "", ""
	must(t, r.st.Tiles.Update(ctx, a))
	must(t, r.orch.rebuildVIPs(ctx))
	s := lastScript(r)
	if !strings.Contains(s, ":STACKR-PUB - [0:0]") || strings.Contains(s, "-A STACKR-PUB ") {
		t.Fatalf("the chain is not flushed:\n%s", s)
	}
}

// A port a container binds that the row does not list follows the row's list
// like a listed one while the row still has ports; with no port left in the
// row it is closed until the container is gone. Another container's port is
// untouched, and a row with no ports and no published container costs no
// Inspect.
func TestRemovedPortClosedWhileContainerBindsIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := portRig(t, "203.0.113.0/24")
	d := r.fake.Details["ra"]
	d.Running, d.Ports = true, []string{"0.0.0.0:5432 -> 5432/tcp", "0.0.0.0:6432 -> 6432/tcp"}
	r.fake.Details["ra"] = d
	r.fake.Containers = append(r.fake.Containers, docker.Container{ID: "other", State: "running"})
	r.fake.Details["other"] = docker.Detail{Name: "other", Running: true, Ports: []string{"0.0.0.0:80 -> 80/tcp"}}
	must(t, r.orch.rebuildVIPs(ctx))
	s := lastScript(r)
	for _, want := range []string{
		"--ctorigdstport 5432 -s 203.0.113.0/24 -j RETURN",
		"--ctorigdstport 6432 -s 203.0.113.0/24 -j RETURN",
		"--ctorigdstport 6432 -j DROP",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("rules lack %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "ctorigdstport 80 ") {
		t.Errorf("a non-stackr port was touched:\n%s", s)
	}

	// the row lists no port at all: the container's ports are closed
	a := r.tiles["a"]
	a.PublishedPorts, a.PublishedAllow = "", ""
	must(t, r.st.Tiles.Update(ctx, a))
	must(t, r.orch.rebuildVIPs(ctx))
	s = lastScript(r)
	for _, p := range []string{"5432", "6432"} {
		if !strings.Contains(s, "--ctorigdstport "+p+" -j DROP") || strings.Contains(s, p+" -s ") {
			t.Fatalf("%s not closed:\n%s", p, s)
		}
	}

	// the container is removed: no rule at all
	kept := r.fake.Containers[:0]
	for _, c := range r.fake.Containers {
		if c.ID != "ra" {
			kept = append(kept, c)
		}
	}
	r.fake.Containers = kept
	delete(r.fake.Details, "ra")
	must(t, r.orch.rebuildVIPs(ctx))
	if s := lastScript(r); strings.Contains(s, "ctorigdstport 5432") || strings.Contains(s, "-A STACKR-PUB ") {
		t.Fatalf("rule outlived the container:\n%s", s)
	}
}

// A port change parked for approval: the row says 7000, the old container
// still serves 6000, the tile has no list: 6000 stays reachable.
func TestParkedPortChangeKeepsOldPortOpen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := portRig(t, "")
	a := r.tiles["a"]
	a.PublishedPorts = "7000:5432"
	must(t, r.st.Tiles.Update(ctx, a))
	d := r.fake.Details["ra"]
	d.Running, d.Ports = true, []string{"0.0.0.0:6000 -> 5432/tcp"}
	r.fake.Details["ra"] = d
	must(t, r.orch.rebuildVIPs(ctx))
	if s := lastScript(r); strings.Contains(s, "ctorigdstport 6000") || strings.Contains(s, "ctorigdstport 7000") {
		t.Fatalf("a port was restricted:\n%s", s)
	}
}

// A stopped container still binding a port of a row that lists others keeps
// the row's policy; with the row emptied, a stopped one is not read (the node
// list shows no binding for it) and its rule is gone.
func TestStoppedStrayPortFollowsRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := portRig(t, "203.0.113.0/24")
	d := r.fake.Details["ra"]
	d.Running, d.Ports, d.Bound = false, nil, []string{"0.0.0.0:6432 -> 6432/tcp"}
	r.fake.Details["ra"] = d
	must(t, r.orch.rebuildVIPs(ctx))
	if !strings.Contains(lastScript(r), "--ctorigdstport 6432 -s 203.0.113.0/24 -j RETURN") {
		t.Fatalf("stray stopped port lost the row's list:\n%s", lastScript(r))
	}
}

// A budget that ran out while the flows were read leaves the last table in
// place: the node's Rebuild is not called.
func TestRebuildNodeVIPsWithASpentBudgetKeepsTheLastTable(t *testing.T) {
	t.Parallel()
	r := newBootRig(t)
	must(t, r.orch.rebuildVIPs(context.Background()))
	if len(*r.scripts) == 0 {
		t.Fatal("setup: the first rebuild applied nothing")
	}
	*r.scripts = nil
	r.orch.vipBudget = 50 * time.Millisecond
	r.orch.inUseErr = func() error { time.Sleep(150 * time.Millisecond); return nil } // the budget ends while the base is read
	if err := r.orch.rebuildNodeVIPs(ctlCtx(t, r.orch), ctlNode(t, r.orch)); err == nil {
		t.Error("a rebuild with a spent budget answered nil")
	}
	if len(*r.scripts) != 0 {
		t.Errorf("a spent budget still applied a table:\n%v", *r.scripts)
	}
}
