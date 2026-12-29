package service_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// deployed waits for the queued job and wants it done.
func deployed(t *testing.T, o *service.Orchestrator, j service.Job) {
	t.Helper()
	var err error
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end) && j.FinishedAt == nil; time.Sleep(20 * time.Millisecond) {
		if j, err = o.GetJob(context.Background(), j.ID); err != nil {
			t.Fatal(err)
		}
	}
	if j.State != "done" {
		t.Fatalf("%s job = %s %q", j.Kind, j.State, j.Error)
	}
}

// zfakeBound wants consumer on slice tile slice with write access, the
// engine's outputs and nothing postgres shaped on the instance.
func zfakeBound(t *testing.T, env *servicetest.Env, instance, slice, consumer string) {
	t.Helper()
	ctx := context.Background()
	m, err := env.Store.OperatedInstances.GetByTile(ctx, instance)
	if err != nil {
		t.Fatal(err)
	}
	ms, err := env.Store.OperatedMembers.ListByInstance(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if m.Engine != "zfake" || m.Major != 0 || len(ms) != 0 {
		t.Errorf("instance = %s major %d, %d members; want zfake, 0, none", m.Engine, m.Major, len(ms))
	}
	p, err := env.Store.Provisions.GetByTile(ctx, slice)
	if err != nil {
		t.Fatal(err)
	}
	bs, err := env.Store.Bindings.ListByProvision(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(bs) != 1 || bs[0].ConsumerTileID != consumer || bs[0].Access != "write" {
		t.Fatalf("bindings = %+v, want the consumer at write", bs)
	}
	for _, w := range []string{`"url":"zfake://`, `"user":"`, `"password":"`} {
		if !strings.Contains(bs[0].Outputs, w) {
			t.Errorf("outputs lack %s: %s", w, bs[0].Outputs)
		}
	}
}

// A third engine goes through the panel's own verbs: instance, deploy, slice,
// consumer, canvas card.
func TestZfakeServicePath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := servicetest.New(t)
	o := env.Orch
	tl := env.Tile(t, env.Org(t, "acme"))
	env.Healthy(tl.Env)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	inst, err := o.CreateOperatedTile(ctx, service.Tile{EnvironmentID: tl.Env, Name: "store"}, "zfake", 0)
	must(err)
	j, err := o.Deploy(ctx, inst.ID)
	must(err)
	deployed(t, o, j)
	sl, err := o.CreateSliceTile(ctx, tl.Env, "cut", "shop:dev:store", "", nil)
	must(err)
	_, _, err = o.UpdateTile(ctx, tl.ID, func(x *service.Tile) error { x.EnvJSON = `{"STORE":"${{ tile.cut.url }}"}`; return nil })
	must(err)
	j, err = o.Deploy(ctx, tl.ID)
	must(err)
	deployed(t, o, j)
	zfakeBound(t, env, inst.ID, sl.ID, tl.ID)
	if !slices.ContainsFunc(env.Docker.Specs, func(s docker.ContainerSpec) bool {
		return slices.ContainsFunc(s.Env, func(e string) bool { return strings.HasPrefix(e, "STORE=zfake://") })
	}) {
		t.Errorf("no container got STORE: %+v", env.Docker.Specs)
	}

	v, err := o.Canvas(ctx, service.CanvasScope{Kind: "env", ID: tl.Env}, service.GraphShow{})
	must(err)
	i := slices.IndexFunc(v.Nodes, func(n service.GraphNode) bool { return n.ID == sl.ID })
	if i < 0 || v.Nodes[i].Detail != "thing on store" {
		t.Errorf("canvas = %+v, want the slice card saying thing on store", v.Nodes)
	}
}

// zfakeFile is a stack file with a zfake instance, a slice of it and a
// consumer; store and cut are extra keys for those two tiles.
func zfakeFile(store, cut string) string {
	return `version: 1
stack: shop
ladder:
  - dev
head: main
base:
  tiles:
    store:
      kind: operated
      engine: zfake
` + store + `    cut:
      kind: slice
      provision_from: shop:dev:store
` + cut + `    web:
      image: nginx:1
      port: 80
      slice_access:
        - from: cut
          access: write
      env:
        STORE: ${{ tile.cut.url }}
`
}

// A third engine comes from a stack file too: it plans clean, applies, and
// its export plans with no diff. The keys it does not offer are refused.
func TestZfakeStackFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := servicetest.NewGit(t)
	env := servicetest.NewWith(t, []service.Option{g.Option()})
	o := env.Orch
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	org := env.Org(t, "acme")
	st, err := o.CreateStack(ctx, org, "shop", "")
	must(err)
	dev, err := o.CreateEnv(ctx, st.ID, "dev", service.EnvSpec{Type: "static", FromKind: "branch", FromBranch: "main"})
	must(err)
	env.Healthy(dev.ID)
	bound, err := o.SetConfigRepo(ctx, st.ID, env.Connector(t, org, "whsec"), "acme/shop", "", "")
	must(err)
	n := 0
	plan := func(file string) (string, service.PromotePlan) {
		t.Helper()
		n++
		sha := g.Commit(t, "acme/shop", "main", map[string]string{"stackr-compose.yml": file})
		id := env.Release(t, st.ID, n)
		must(env.Store.ReleaseTiles.Create(ctx, store.ReleaseTile{
			ID: uuid.NewString(), ReleaseID: id, Slug: "_config", Repo: bound.ConfigRepo, Branch: "main", CommitSHA: sha,
		}))
		p, err := o.PlanPromote(ctx, nil, dev.ID, id)
		must(err)
		return id, p
	}

	for _, c := range []struct{ store, cut, want string }{
		{"      major: 17\n", "", "tile store: major: only postgres takes it"},
		{"      standbys:\n        - w1\n", "", "tile store: standbys: only postgres has standbys"},
		{"      sync: true\n", "", "tile store: sync: only postgres has synchronous replication"},
		{"      pitr_days: 7\n", "", "tile store: pitr_days: zfake has no point-in-time recovery"},
		{"      extensions:\n        - vector\n", "", "tile store: zfake has no extensions; only postgres does"},
		{"      preload:\n        - pg_cron\n", "", "tile store: zfake has no extensions; only postgres does"},
		{"", "      extensions:\n        - vector\n", "slice cut: extensions apply to postgres slices only"},
		{"", "      url: pooled\n", "slice cut: url pooled applies to postgres slices only"},
	} {
		_, p := plan(zfakeFile(c.store, c.cut))
		if p.CanDeploy || p.Plan == nil || !strings.Contains(strings.Join(p.Plan.Blockers, "\n"), c.want) {
			t.Errorf("%s%s: plan = %+v, want the blocker %q", c.store, c.cut, p.Plan, c.want)
		}
	}

	id, p := plan(zfakeFile("", ""))
	if !p.CanDeploy || len(p.Plan.Blockers) != 0 {
		t.Fatalf("plan = %+v", p.Plan)
	}
	j, err := o.Promote(ctx, nil, dev.ID, id)
	must(err)
	deployed(t, o, j)
	rows := map[string]string{}
	ts, err := o.Tiles(ctx, dev.ID)
	must(err)
	for _, x := range ts {
		rows[x.Name] = x.ID
	}
	zfakeBound(t, env, rows["store"], rows["cut"], rows["web"])

	out, err := o.ExportStack(ctx, st.ID, "")
	must(err)
	if !strings.Contains(string(out), "engine: zfake") {
		t.Fatalf("export = %s", out)
	}
	if _, p := plan(string(out)); len(p.Plan.Changes) != 0 || len(p.Plan.Blockers) != 0 {
		t.Errorf("re-plan = %+v %v\n%s", p.Plan.Changes, p.Plan.Blockers, out)
	}
}
