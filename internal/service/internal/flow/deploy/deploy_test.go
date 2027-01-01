package deploy_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/credential"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/image"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/org"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/params"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/stack"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tier"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

var ctx = context.Background()

type vipStub struct{}

func (vipStub) Set(context.Context, string, []string, []string) error {
	return nil
}

func (vipStub) Remove(context.Context, string) error {
	return nil
}

type world struct {
	f    *deploy.Flow
	st   *store.Store
	fake *dockerfake.Fake
	env  store.Environment
	tile store.Tile
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// setup: one org, stack, env ("n" network) and an image tile "api" with an
// old replica "old" and its pause container "p" already running.
func setup(t *testing.T) *world {
	st := servicetest.Store(t)
	fake := dockerfake.New()
	tiles := tile.New(st.Tiles, fake, vipStub{})
	tiles.Gate = tile.Gate{Poll: time.Millisecond, Grace: 5 * time.Millisecond, Deadline: 30 * time.Millisecond}
	f := &deploy.Flow{
		Tiles:    tiles,
		Envs:     environment.New(st.Environments, fake),
		Stacks:   stack.New(st.Stacks),
		Orgs:     org.New(st.Orgs, st.OrgMembers, st.Invites),
		Volumes:  volume.New(st.Volumes, fake),
		Images:   image.New(st.Images, fake),
		Releases: release.New(st.Releases, st.ReleaseTiles),
		Params:   params.New(st.Params),
		Tiers:    tier.New(st.Tiers),
		Operated: operated.New(st.OperatedInstances, st.Provisions, st.Bindings, st.KeptSlices, st.OperatedSlots),
		Domains:  domain.New(st.Domains, fake, "proxy"),
		Cred:     credential.New(st.Credentials).For,
		Settings: settings.New(st.Settings, nil),
		Jobs:     job.New(st.Jobs),
	}
	o, s, e := uuid.NewString(), uuid.NewString(), uuid.NewString()
	now := time.Now()
	must(t, st.Orgs.Create(ctx, store.Org{
		ID:        o,
		Name:      "acme",
		Slug:      "acme",
		EnvColors: "{}",
		Settings:  "{}",
		CreatedAt: now,
	}))
	must(t, st.Stacks.Create(ctx, store.Stack{
		ID:        s,
		OrgID:     o,
		Name:      "shop",
		Slug:      "shop",
		Settings:  "{}",
		CreatedAt: now,
	}))
	env := store.Environment{
		ID:         e,
		StackID:    s,
		Name:       "dev",
		Slug:       "dev",
		Type:       "static",
		Settings:   "{}",
		Network:    "n",
		FromKind:   "branch",
		FromBranch: "main",
		CreatedAt:  now,
	}
	must(t, st.Environments.Create(ctx, env))
	api, err := tiles.Create(ctx, store.Tile{
		StackID:       s,
		EnvironmentID: e,
		Name:          "api",
		Kind:          tile.Image,
		ImageRef:      "nginx:1",
		ContainerPort: 80,
	})
	must(t, err)
	lbl := func(role string) map[string]string {
		return map[string]string{tile.LabelTile: api.ID, tile.LabelRole: role}
	}
	fake.Containers = []docker.Container{
		{ID: "old", Labels: lbl("replica")},
		{ID: "p", Labels: lbl("pause")},
	}
	fake.RunIDs = []string{"new"}
	fake.Details = map[string]docker.Detail{
		"new": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}},
		"old": {Running: true, Networks: map[string]string{"n": "10.0.0.4"}},
		"p":   {Running: true, Networks: map[string]string{"n": "10.0.0.2"}},
	}
	return &world{
		f:    f,
		st:   st,
		fake: fake,
		env:  env,
		tile: api,
	}
}

// at is the index of the first call matching method and first arg, or -1.
func at(calls []dockerfake.Call, method, arg string) int {
	return slices.IndexFunc(calls, func(c dockerfake.Call) bool {
		return c.Method == method && (arg == "" || (len(c.Args) > 0 && c.Args[0] == arg))
	})
}

func TestOverlapRollout(t *testing.T) {
	w := setup(t)
	if _, err := w.f.Run(ctx, w.tile, "nginx@sha256:aa", io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	c := w.fake.Calls()
	run, gone := at(c, "Run", ""), at(c, "StopRemove", "old")
	if run < 0 || gone < 0 || gone < run {
		t.Fatalf("want the new replica up before the old one goes: %v", c)
	}
	s := w.fake.Specs[0]
	if s.Image != "nginx@sha256:aa" || s.Restart != "unless-stopped" || s.Networks[0].Name != "n" ||
		len(s.Networks[0].Aliases) != 0 {
		t.Errorf("spec = %+v", s)
	}
}

// mountWorld is setup with a volume mount, so the tile stops before it
// starts, and its old replica reported running.
func mountWorld(t *testing.T) *world {
	w := setup(t)
	_, _, err := w.f.Volumes.Declare(ctx, volume.Scope{Kind: "env", ID: w.env.ID}, "data", nil)
	must(t, err)
	w.tile.Volumes = "data:/var/lib/data"
	w.fake.Containers[0].State = "running"
	return w
}

func TestStopThenStartWithAMount(t *testing.T) {
	w := mountWorld(t)
	if _, err := w.f.Run(ctx, w.tile, "nginx@sha256:aa", io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	c := w.fake.Calls()
	create, stop, start, gone := at(c, "Create", ""), at(c, "Stop", "old"), at(c, "Start", "new"), at(c, "StopRemove", "old")
	if create < 0 || stop < create || start < stop || gone < start {
		t.Fatalf("want create, then the old one stopped, then the new one started, then the old one removed: %v", c)
	}
	if b := w.fake.Specs[0].Volumes; len(b) != 1 || b[0][len(b[0])-len(":/var/lib/data"):] != ":/var/lib/data" {
		t.Errorf("binds = %v", b)
	}
}

// A create the daemon refuses (a limit above the host's) must find the old
// replica still running: nothing stopped, nothing removed.
func TestCreateErrorKeepsOldRunning(t *testing.T) {
	w := mountWorld(t)
	w.fake.Err = map[string]error{"Create": errors.New("range of CPUs is from 0.01 to 1.00")}
	if _, err := w.f.Run(ctx, w.tile, "nginx@sha256:aa", io.Discard, nil); err == nil {
		t.Fatal("want the create error")
	}
	c := w.fake.Calls()
	if at(c, "Stop", "") >= 0 || at(c, "StopRemove", "") >= 0 {
		t.Errorf("want the old replica untouched: %v", c)
	}
}

// A start that fails after the old replica stopped brings it back and drops
// the new one.
func TestStartErrorBringsOldBack(t *testing.T) {
	w := mountWorld(t)
	w.fake.Err = map[string]error{"Start(new)": errors.New("port is already allocated")}
	if _, err := w.f.Run(ctx, w.tile, "nginx@sha256:aa", io.Discard, nil); err == nil {
		t.Fatal("want the start error")
	}
	c := w.fake.Calls()
	if at(c, "Stop", "old") < 0 || at(c, "Start", "old") < 0 {
		t.Errorf("want old stopped, then started again: %v", c)
	}
	if at(c, "StopRemove", "new") < 0 || at(c, "StopRemove", "old") >= 0 {
		t.Errorf("want new removed and old kept: %v", c)
	}
}

// A gate failure of the new replica does the same.
func TestStopFirstGateFailureBringsOldBack(t *testing.T) {
	w := mountWorld(t)
	w.fake.Details["new"] = docker.Detail{Running: true, Health: "unhealthy"}
	if _, err := w.f.Run(ctx, w.tile, "nginx@sha256:aa", io.Discard, nil); err == nil {
		t.Fatal("want the gate to fail")
	}
	c := w.fake.Calls()
	if at(c, "Start", "old") < 0 || at(c, "StopRemove", "old") >= 0 {
		t.Errorf("want old running again: %v", c)
	}
}

// An old replica that vanishes between the lookup and the daemon call is
// already gone: the stop does not fail the rollout nor revive anything.
func TestStopFirstOldReplicaVanishes(t *testing.T) {
	w := mountWorld(t)
	w.fake.Err = map[string]error{"Stop(old)": docker.ErrNotFound}
	if _, err := w.f.Run(ctx, w.tile, "nginx@sha256:aa", io.Discard, nil); err != nil {
		t.Fatalf("want the rollout to carry on: %v", err)
	}
	if at(w.fake.Calls(), "Start", "new") < 0 {
		t.Errorf("want the new replica started: %v", w.fake.Calls())
	}
}

// The same for the removal of an old replica after an overlap rollout.
func TestOverlapOldReplicaVanishes(t *testing.T) {
	w := setup(t)
	w.fake.Err = map[string]error{"StopRemove(old)": docker.ErrNotFound}
	if _, err := w.f.Run(ctx, w.tile, "nginx@sha256:aa", io.Discard, nil); err != nil {
		t.Fatalf("want the rollout to carry on: %v", err)
	}
	cs, _ := w.fake.List(ctx, nil)
	for _, c := range cs {
		if c.ID == "old" || c.Name == "old" {
			t.Errorf("old replica still listed: %v", cs)
		}
	}
}

func TestGateFailureKeepsOld(t *testing.T) {
	w := setup(t)
	w.fake.Details["new"] = docker.Detail{Running: true, Health: "unhealthy"}
	if _, err := w.f.Run(ctx, w.tile, "nginx@sha256:aa", io.Discard, nil); err == nil {
		t.Fatal("want the gate to fail")
	}
	c := w.fake.Calls()
	if at(c, "StopRemove", "old") >= 0 || at(c, "StopRemove", "new") < 0 {
		t.Errorf("want new removed and old kept: %v", c)
	}
}

func TestParkOnUnset(t *testing.T) {
	w := setup(t)
	w.tile.EnvJSON = `{"DB_URL":"${{ params.db.url }}"}`
	_, err := w.f.Run(ctx, w.tile, "nginx@sha256:aa", io.Discard, nil)
	if u, ok := errs.IsUnset(err); !ok || u.Param != "db.url" {
		t.Fatalf("err = %v, want parked on db.url", err)
	}
	if at(w.fake.Calls(), "Run", "") >= 0 {
		t.Error("a parked tile must not start")
	}

	// A dependency parked on a param parks this tile on the same name.
	w2 := setup(t)
	db, err := w2.f.Tiles.Create(ctx, store.Tile{
		StackID:       w2.tile.StackID,
		EnvironmentID: w2.env.ID,
		Name:          "db",
		Kind:          tile.Image,
		ImageRef:      "postgres:16",
	})
	must(t, err)
	j, err := w2.f.Jobs.Create(ctx, "deploy", job.LockSet(db.ID), "{}", nil, t.TempDir())
	must(t, err)
	j, err = w2.f.Jobs.Start(ctx, j)
	must(t, err)
	must(t, w2.f.Jobs.Park(ctx, j, "db.password"))
	w2.tile.DependsOn = "db"
	_, err = w2.f.Run(ctx, w2.tile, "nginx@sha256:aa", io.Discard, nil)
	if u, ok := errs.IsUnset(err); !ok || u.Param != "db.password" {
		t.Fatalf("err = %v, want parked on the dependency's db.password", err)
	}
}

// A slice ref resolves to the consumer's own binding: none, and nothing
// runs; one, and its outputs land in the env.
func TestSliceRef(t *testing.T) {
	w := setup(t)
	from := "infra:dev:pg-db"
	sl, err := w.f.Tiles.Create(ctx, store.Tile{
		StackID:       w.tile.StackID,
		EnvironmentID: w.env.ID,
		Name:          "api-db",
		Kind:          tile.Slice,
		ProvisionFrom: &from,
	})
	must(t, err)
	w.tile.EnvJSON = `{"DATABASE_URL":"${{ tile.api-db.url }}"}`
	_, err = w.f.Run(ctx, w.tile, "nginx@sha256:aa", io.Discard, nil)
	if err == nil || !strings.Contains(err.Error(), "slice api-db is not bound to this tile") {
		t.Fatalf("err = %v, want the unbound slice", err)
	}
	if at(w.fake.Calls(), "Run", "") >= 0 {
		t.Fatal("an unbound slice ref started a container")
	}

	pg, err := w.f.Tiles.Create(ctx, store.Tile{
		StackID:       w.tile.StackID,
		EnvironmentID: w.env.ID,
		Name:          "pg-db",
		Kind:          tile.Operated,
	})
	must(t, err)
	m, err := w.f.Operated.Create(ctx, pg.ID, "postgres", "stackr", "")
	must(t, err)
	now := time.Now()
	p := store.Provision{
		ID:         uuid.NewString(),
		TileID:     sl.ID,
		InstanceID: m.ID,
		DBName:     "api_db",
		DBUser:     "api_db",
		DBPassword: "owner",
		CreatedAt:  now,
	}
	must(t, w.st.Provisions.Create(ctx, p))
	must(t, w.st.Bindings.Create(ctx, store.Binding{
		ID:             uuid.NewString(),
		ProvisionID:    p.ID,
		ConsumerTileID: w.tile.ID,
		Access:         tile.Write,
		DBUser:         "api",
		DBPassword:     "pw",
		Outputs: `{"url":"postgres://api:pw@pg-db-pooler:6432/api_db","url_direct":"postgres://api:pw@pg-db:5432/api_db",` +
			`"url_pooled":"postgres://api:pw@pg-db-pooler:6432/api_db","host":"pg-db-pooler","host_direct":"pg-db","host_pooled":"pg-db-pooler"}`,
		CreatedAt: now,
	}))
	if _, err := w.f.Run(ctx, w.tile, "nginx@sha256:aa", io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	if env := w.fake.Specs[0].Env; !slices.Contains(env, "DATABASE_URL=postgres://api:pw@pg-db-pooler:6432/api_db") {
		t.Errorf("env = %v, want the binding's url", env)
	}
	// The consumer joins the instance's network, wherever the instance sits.
	if !slices.ContainsFunc(w.fake.Specs[0].Networks, func(n docker.NetAttach) bool {
		return n.Name == operated.Network(m.ID)
	}) {
		t.Errorf("networks = %+v, want %s", w.fake.Specs[0].Networks, operated.Network(m.ID))
	}

	// On another node: an ExtraHosts line to the instance's VIP, no network.
	w.f.LinkHost = func(_ context.Context, _ store.Environment, id string) (string, error) {
		return operated.Alias("pg-db", id) + ":10.209.0.5", nil
	}
	last, err := w.f.Spec(ctx, w.tile, "nginx@sha256:aa", io.Discard)
	must(t, err)
	if want := operated.Alias("pg-db", m.ID) + ":10.209.0.5"; !slices.Equal(last.ExtraHosts, []string{want}) {
		t.Errorf("extra hosts = %v, want %s", last.ExtraHosts, want)
	}
	if slices.ContainsFunc(last.Networks, func(n docker.NetAttach) bool { return n.Name == operated.Network(m.ID) }) {
		t.Errorf("a consumer on another node joined the instance network: %+v", last.Networks)
	}
	// The pooler has no address on another node: pooled values fall back to direct.
	w.tile.EnvJSON = `{"DATABASE_URL":"${{ tile.api-db.url }}","POOLED":"${{ tile.api-db.url_pooled }}","H":"${{ tile.api-db.host }}"}`
	last, err = w.f.Spec(ctx, w.tile, "nginx@sha256:aa", io.Discard)
	must(t, err)
	for _, want := range []string{
		"DATABASE_URL=postgres://api:pw@pg-db:5432/api_db", "POOLED=postgres://api:pw@pg-db:5432/api_db", "H=pg-db",
	} {
		if !slices.Contains(last.Env, want) {
			t.Errorf("cross-node env = %v, want %s", last.Env, want)
		}
	}
	w.f.LinkHost = nil

	// A slice has no containers: its deploy is a provision, and a spec of
	// it is refused.
	if _, err := w.f.Spec(ctx, sl, "", io.Discard); !isInvalid(err) {
		t.Errorf("spec of a slice = %v, want invalid", err)
	}
	if ref, pinned, err := w.f.Current(ctx, sl, w.env); ref != "" || pinned || err != nil {
		t.Errorf("current of a slice = %q %v %v", ref, pinned, err)
	}
}

func isInvalid(err error) bool {
	_, ok := errs.IsInvalid(err)
	return ok
}

// B34: a redeploy runs the image the env's release pins, never the tile's
// tag or a branch head. B29: it goes through the same gate as a deploy.
func TestRedeployRunsTheReleaseImage(t *testing.T) {
	w := setup(t)
	r, err := w.f.Releases.Create(
		ctx,
		w.tile.StackID,
		"test",
		[]release.Pin{{Slug: "api", Repo: "nginx:1", Digest: "sha256:pinned"}},
	)
	must(t, err)
	_, err = w.f.Envs.SetRelease(ctx, w.env, r.ID)
	must(t, err)
	must(t, w.f.Redeploy(ctx, w.tile.ID, io.Discard, nil))
	if got := w.fake.Specs[0].Image; got != "nginx@sha256:pinned" {
		t.Errorf("redeploy ran %q, want the pinned digest", got)
	}

	w.fake.RunIDs = []string{"new"}
	w.fake.Details["new"] = docker.Detail{Running: true, RestartCount: 1}
	if err := w.f.Redeploy(ctx, w.tile.ID, io.Discard, nil); err == nil {
		t.Error("B29: a crash-looping redeploy passed the gate")
	}
}

// An image tile's first run pins the tag's digest as a release.
func TestFirstImageRunPinsARelease(t *testing.T) {
	w := setup(t)
	w.fake.Digests = map[string]string{"nginx:1": "sha256:now"}
	must(t, w.f.Redeploy(ctx, w.tile.ID, io.Discard, nil))
	e, err := w.f.Envs.Get(ctx, w.env.ID)
	must(t, err)
	if e.ReleaseID == nil {
		t.Fatal("no release recorded")
	}
	pins, err := w.f.Releases.Pins(ctx, *e.ReleaseID)
	must(t, err)
	if p := pins["api"]; p.Digest != "sha256:now" || p.Repo != "nginx:1" {
		t.Errorf("pin = %+v", p)
	}
}

// The first pin carries the version the image watch read for that digest, so
// the next watch release says "from to", not "now".
func TestFirstImageRunPinsTheWatchedVersion(t *testing.T) {
	w := setup(t)
	w.fake.Digests = map[string]string{"nginx:1": "sha256:now"}
	_, err := w.f.Images.Checked(ctx, "nginx:1", "sha256:now", "1", "3.4.1", nil)
	must(t, err)
	must(t, w.f.Redeploy(ctx, w.tile.ID, io.Discard, nil))
	e, err := w.f.Envs.Get(ctx, w.env.ID)
	must(t, err)
	pins, err := w.f.Releases.Pins(ctx, *e.ReleaseID)
	must(t, err)
	if v := pins["api"].Version; v != "3.4.1" {
		t.Errorf("pin version = %q, want 3.4.1", v)
	}
}

// DECIDE 140: editing an image tile's tag makes the next redeploy run the
// new tag and pin it, one release.
func TestEditedTagRedeploysAndRepins(t *testing.T) {
	w := setup(t)
	w.fake.Digests = map[string]string{"nginx:1": "sha256:one", "nginx:2": "sha256:two"}
	must(t, w.f.Redeploy(ctx, w.tile.ID, io.Discard, nil))
	cur := w.tile
	cur.ImageRef = "nginx:2"
	_, _, err := w.f.Tiles.Update(ctx, w.tile, cur)
	must(t, err)
	w.fake.RunIDs = []string{"new2"}
	w.fake.Details["new2"] = w.fake.Details["new"]
	must(t, w.f.Redeploy(ctx, w.tile.ID, io.Discard, nil))
	if got := w.fake.Specs[len(w.fake.Specs)-1].Image; got != "nginx:2" {
		t.Errorf("redeploy ran %q, want the edited tag", got)
	}
	e, err := w.f.Envs.Get(ctx, w.env.ID)
	must(t, err)
	pins, err := w.f.Releases.Pins(ctx, *e.ReleaseID)
	must(t, err)
	if p := pins["api"]; p.Digest != "sha256:two" || p.Repo != "nginx:2" {
		t.Errorf("pin = %+v, want nginx:2 at sha256:two", p)
	}
}

// A tag-started image tile's replica carries the digest pin in its stackr.ref
// label, the same ref Current answers once the env is pinned, so a parked
// promote can tell it apart from a moved pin (G5).
func TestTagStartedReplicaLabelledWithPin(t *testing.T) {
	w := setup(t)
	w.fake.Digests = map[string]string{"nginx:1": "sha256:now"}
	must(t, w.f.Redeploy(ctx, w.tile.ID, io.Discard, nil))
	e, err := w.f.Envs.Get(ctx, w.env.ID)
	must(t, err)
	cur, pinned, err := w.f.Current(ctx, w.tile, e)
	must(t, err)
	if !pinned || cur != "nginx@sha256:now" {
		t.Fatalf("current = %q pinned=%v", cur, pinned)
	}
	if got := w.fake.Specs[0].Labels[deploy.LabelRef]; got != cur {
		t.Errorf("replica label %s = %q, want the pin %q", deploy.LabelRef, got, cur)
	}
}

// A built pin whose Docker image was cleaned up fails naming the tile, not
// the ref, and not as a pull (G1).
func TestCleanedUpBuildNamesTheTile(t *testing.T) {
	w := setup(t)
	im, err := w.f.Images.Built(ctx, "stkr/shop-api:abc1234", "sha256:built")
	must(t, err)
	r, err := w.f.Releases.Create(ctx, w.tile.StackID, "test", []release.Pin{{Slug: "api", ImageID: &im.ID}})
	must(t, err)
	_, err = w.f.Envs.SetRelease(ctx, w.env, r.ID)
	must(t, err)
	w.fake.Gone = []string{im.Ref}
	err = w.f.Redeploy(ctx, w.tile.ID, io.Discard, nil)
	if err == nil || err.Error() != "the image for api was cleaned up; rebuild it" {
		t.Errorf("err = %v, want the tile named", err)
	}
}

// A git tile whose pinned build is gone from the cluster registry (a panel
// restore keeps no builds) builds the pinned commit again into the same
// image, then deploys it.
func TestMissingBuildIsBuiltAgain(t *testing.T) {
	w := setup(t)
	ref := image.ClusterRegistry + "acme/shop/api:abc1234"
	im, err := w.f.Images.Built(ctx, ref, "sha256:built")
	must(t, err)
	const sha = "abc1234def5678abc1234def5678abc1234def5"
	r, err := w.f.Releases.Create(ctx, w.tile.StackID, "test", []release.Pin{{Slug: "api", ImageID: &im.ID, CommitSHA: sha}})
	must(t, err)
	_, err = w.f.Envs.SetRelease(ctx, w.env, r.ID)
	must(t, err)
	w.fake.Gone = []string{ref}
	w.fake.Err = map[string]error{"Pull": fmt.Errorf("pull %s: %w", ref, docker.ErrNoClusterImage)}
	var built []string
	w.f.Build = func(_ context.Context, _ store.Tile, commit, into string, _ io.Writer) (string, error) {
		built = append(built, commit, into)
		delete(w.fake.Err, "Pull")
		return im.ID, nil
	}
	git := w.tile
	git.Kind, git.GitURL, git.ImageRef = tile.Service, "https://github.com/acme/shop", ""
	var log strings.Builder
	if _, err := w.f.Run(ctx, git, ref, &log, nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(built, []string{sha, ref}) {
		t.Errorf("built %v, want the pinned commit into the pinned ref", built)
	}
	if !strings.Contains(log.String(), "Image for commit abc1234 is missing; building it again.") {
		t.Errorf("log = %q", log.String())
	}
	if got := w.fake.Specs[0].Image; got != ref {
		t.Errorf("ran %q, want %q", got, ref)
	}
}

// env on a release, a push release waits on it: a rebuild moves the env and
// the waiting release is cut again on top, with the rebuilt image.
func TestRebuildKeepsAWaitingReleaseInFront(t *testing.T) {
	w := setup(t)
	const sha = "abc1234def5678abc1234def5678abc1234def5"
	web, err := w.f.Tiles.Create(ctx, store.Tile{
		StackID: w.tile.StackID, EnvironmentID: w.env.ID, Name: "web", Kind: tile.Service,
		GitURL: "https://github.com/acme/shop", ContainerPort: 80,
	})
	must(t, err)
	old, err := w.f.Images.Built(ctx, "r/web:old", "sha256:old")
	must(t, err)
	fresh, err := w.f.Images.Built(ctx, "r/web:new", "sha256:new")
	must(t, err)
	cfg := func(c string) release.Pin { return release.Pin{Slug: release.ConfigSlug, CommitSHA: c} }
	pin := release.Pin{Slug: "web", CommitSHA: sha, ImageID: &old.ID}
	r5, err := w.f.Releases.Create(ctx, w.tile.StackID, "apply", []release.Pin{cfg("c1"), pin})
	must(t, err)
	_, err = w.f.Envs.SetRelease(ctx, w.env, r5.ID)
	must(t, err)
	lines := release.Lines(w.env)
	r6, err := w.f.Releases.Derive(ctx, w.tile.StackID, r5.ID, "push", release.BranchLine("main"), cfg("c2"))
	must(t, err)
	w.f.Build = func(context.Context, store.Tile, string, string, io.Writer) (string, error) { return fresh.ID, nil }
	must(t, w.f.Rebuild(ctx, web.ID, io.Discard))
	e, err := w.f.Envs.Get(ctx, w.env.ID)
	must(t, err)
	runs, err := w.f.Releases.Get(ctx, *e.ReleaseID)
	must(t, err)
	if runs.Number != r6.Number+1 {
		t.Fatalf("env runs #%d, want #%d", runs.Number, r6.Number+1)
	}
	newest, err := w.f.Releases.Newest(ctx, w.tile.StackID, runs.ID, lines...)
	must(t, err)
	top, err := w.f.Releases.Get(ctx, newest)
	must(t, err)
	if top.Number != runs.Number+1 || top.BuiltOn == nil || *top.BuiltOn != runs.ID {
		t.Fatalf("newest = #%d built on %v, want one on #%d", top.Number, top.BuiltOn, runs.Number)
	}
	pins, err := w.f.Releases.Pins(ctx, top.ID)
	must(t, err)
	if pins[release.ConfigSlug].CommitSHA != "c2" || *pins["web"].ImageID != fresh.ID {
		t.Errorf("pins = %+v, want the waiting config and the rebuilt image", pins)
	}
}

// An image tile's first run pin leaves a waiting release in front as well.
func TestFirstImageRunKeepsAWaitingReleaseInFront(t *testing.T) {
	w := setup(t)
	w.fake.Digests = map[string]string{"nginx:1": "sha256:now"}
	cfg := func(c string) release.Pin { return release.Pin{Slug: release.ConfigSlug, CommitSHA: c} }
	r1, err := w.f.Releases.Create(ctx, w.tile.StackID, "apply", []release.Pin{cfg("c1")})
	must(t, err)
	_, err = w.f.Envs.SetRelease(ctx, w.env, r1.ID)
	must(t, err)
	r2, err := w.f.Releases.Derive(ctx, w.tile.StackID, r1.ID, "push", release.BranchLine("main"), cfg("c2"))
	must(t, err)
	must(t, w.f.Redeploy(ctx, w.tile.ID, io.Discard, nil))
	e, err := w.f.Envs.Get(ctx, w.env.ID)
	must(t, err)
	top, err := w.f.Releases.Newest(ctx, w.tile.StackID, *e.ReleaseID, release.Lines(w.env)...)
	must(t, err)
	if top == *e.ReleaseID {
		t.Fatal("the waiting release was dropped")
	}
	pins, err := w.f.Releases.Pins(ctx, top)
	must(t, err)
	if pins[release.ConfigSlug].CommitSHA != "c2" || pins["api"].Digest != "sha256:now" || r2.ID == top {
		t.Errorf("pins = %+v", pins)
	}
}

// Replicas (start and create), and a one-off run, all take their spec from the
// same builder: a tile off the host network always joins the env network, so
// the firewall hold (which pins addresses per network) always has one to pin.
func TestSpecAlwaysJoinsEnvNetwork(t *testing.T) {
	w := setup(t)
	s, err := w.f.Spec(ctx, w.tile, "nginx@sha256:aa", io.Discard)
	must(t, err)
	if len(s.Networks) == 0 || s.Networks[0].Name != "n" || s.HostNetwork {
		t.Fatalf("run spec networks = %+v", s.Networks)
	}
	if _, err := w.f.Run(ctx, w.tile, "nginx@sha256:aa", io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	for _, sp := range w.fake.Specs {
		if len(sp.Networks) == 0 {
			t.Fatalf("a replica spec has no network: %+v", sp)
		}
	}
}

// An open tile that turns none is replaced stop-first: the old replica is gone
// before the new one is made, and a create that fails leaves the tile down.
func TestOpenToNoneStopsTheOldReplicaFirst(t *testing.T) {
	for _, create := range []error{nil, errors.New("network needs an upgrade")} {
		w := setup(t)
		w.fake.Containers[0].State = "running"
		w.fake.Containers[0].Nets = map[string]string{"n": "10.208.3.5"} // open range
		w.f.Closed = func(context.Context, store.Tile) (bool, error) { return true, nil }
		if create != nil {
			w.fake.Err = map[string]error{"Run": create}
		}
		_, err := w.f.Run(ctx, w.tile, "nginx@sha256:aa", io.Discard, nil)
		c := w.fake.Calls()
		gone, made := at(c, "StopRemove", "old"), at(c, "Run", "")
		if gone < 0 || (made >= 0 && gone > made) {
			t.Fatalf("create err %v: want the old replica removed before any create: %v", create, c)
		}
		if (err != nil) != (create != nil) || (create != nil && at(c, "Start", "old") >= 0) {
			t.Fatalf("create err %v: run = %v, calls %v; want a failed run to leave the old one down", create, err, c)
		}
	}
}

// A tile that was already closed rolls as before: a failed create keeps the old.
func TestClosedToClosedStillRolls(t *testing.T) {
	w := mountWorld(t)
	w.fake.Containers[0].Nets = map[string]string{"n": "10.208.3.200"} // closed range
	w.f.Closed = func(context.Context, store.Tile) (bool, error) { return true, nil }
	w.fake.Err = map[string]error{"Create": errors.New("refused")}
	_, _ = w.f.Run(ctx, w.tile, "nginx@sha256:aa", io.Discard, nil)
	if c := w.fake.Calls(); at(c, "StopRemove", "old") >= 0 || at(c, "Stop", "old") >= 0 {
		t.Fatalf("want the old replica untouched: %v", c)
	}
}

func TestStopThenStartWithAPublishedPort(t *testing.T) {
	w := setup(t)
	w.tile.PublishedPorts = "8080:80"
	must(t, w.st.Tiles.Update(ctx, w.tile))
	w.fake.Containers[0].State = "running"
	if _, err := w.f.Run(ctx, w.tile, "nginx:1", io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	c := w.fake.Calls()
	if stop, start := at(c, "Stop", "old"), at(c, "Start", "new"); stop < 0 || start < stop {
		t.Errorf("want the old replica stopped before the new one starts: %v", c)
	}
}

// A paused or restarting old replica can still hold the port or data, so a
// stop-first rollout stops it too.
func TestStopFirstStopsPausedAndRestarting(t *testing.T) {
	for _, state := range []string{"paused", "restarting"} {
		w := mountWorld(t)
		w.fake.Containers[0].State = state
		if _, err := w.f.Run(ctx, w.tile, "nginx@sha256:aa", io.Discard, nil); err != nil {
			t.Fatal(err)
		}
		c := w.fake.Calls()
		if at(c, "Stop", "old") < 0 {
			t.Errorf("%s replica was not stopped before the new one started: %v", state, c)
		}
	}
}

// An imported engine may name url and url_direct as two outputs of its own;
// a consumer on another node must keep both, not take url_direct for url.
func TestSliceImportedOutputsKeepDirect(t *testing.T) {
	w := setup(t)
	from := "infra:dev:eng-db"
	sl, err := w.f.Tiles.Create(ctx, store.Tile{
		StackID:       w.tile.StackID,
		EnvironmentID: w.env.ID,
		Name:          "api-db",
		Kind:          tile.Slice,
		ProvisionFrom: &from,
	})
	must(t, err)
	eng, err := w.f.Tiles.Create(ctx, store.Tile{
		StackID:       w.tile.StackID,
		EnvironmentID: w.env.ID,
		Name:          "eng-db",
		Kind:          tile.Operated,
	})
	must(t, err)
	m, err := w.f.Operated.Create(ctx, eng.ID, "postgres", "stackr", "")
	must(t, err)
	op := store.Operator{ID: uuid.NewString(), Name: "eng", Label: "Eng", CreatedAt: time.Now()}
	must(t, w.st.Operators.Create(ctx, op))
	rev := store.OperatorRevision{ID: uuid.NewString(), OperatorID: op.ID, Number: 1, CreatedAt: time.Now()}
	must(t, w.st.OperatorRevisions.Create(ctx, rev))
	m.OperatorRevisionID = &rev.ID
	must(t, w.st.OperatedInstances.Update(ctx, m))
	now := time.Now()
	p := store.Provision{
		ID:         uuid.NewString(),
		TileID:     sl.ID,
		InstanceID: m.ID,
		DBName:     "api_db",
		DBUser:     "api_db",
		DBPassword: "owner",
		CreatedAt:  now,
	}
	must(t, w.st.Provisions.Create(ctx, p))
	must(t, w.st.Bindings.Create(ctx, store.Binding{
		ID:             uuid.NewString(),
		ProvisionID:    p.ID,
		ConsumerTileID: w.tile.ID,
		Access:         tile.Write,
		DBUser:         "api",
		DBPassword:     "pw",
		Outputs:        `{"url":"https://near.example/api","url_direct":"https://far.example/api"}`,
		CreatedAt:      now,
	}))
	w.f.LinkHost = func(_ context.Context, _ store.Environment, id string) (string, error) {
		return operated.Alias("eng-db", id) + ":10.209.0.5", nil
	}
	w.tile.EnvJSON = `{"U":"${{ tile.api-db.url }}","D":"${{ tile.api-db.url_direct }}"}`
	last, err := w.f.Spec(ctx, w.tile, "nginx@sha256:aa", io.Discard)
	must(t, err)
	for _, want := range []string{"U=https://near.example/api", "D=https://far.example/api"} {
		if !slices.Contains(last.Env, want) {
			t.Errorf("cross-node env = %v, want %s", last.Env, want)
		}
	}
	w.f.LinkHost = nil
}
