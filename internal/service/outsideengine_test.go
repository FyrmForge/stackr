package service_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// An imported engine goes through the panel's own verbs. Not parallel: the
// engine registry is one per process.
func TestImportedEngineServicePath(t *testing.T) {
	ctx := context.Background()
	env := servicetest.New(t)
	o := env.Orch
	rev := servicetest.SeedKV(t, env.Store)
	kv := servicetest.NewKV()
	env.Docker.OnAction = kv.Action
	env.Docker.ListRuns = true
	tl := env.Tile(t, env.Org(t, "acme"))
	env.Healthy(tl.Env)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	name := rev.File.Name

	if _, err := o.CreateOperatedTile(ctx, service.Tile{EnvironmentID: tl.Env, Name: "bad", Command: "sh"}, name, 0); err == nil {
		t.Fatal("an own command was taken at create")
	}
	inst, err := o.CreateOperatedTile(ctx, service.Tile{EnvironmentID: tl.Env, Name: "store"}, name, 0)
	must(err)
	m, err := env.Store.OperatedInstances.GetByTile(ctx, inst.ID)
	must(err)
	if m.OperatorRevisionID == nil || *m.OperatorRevisionID != rev.RevisionID {
		t.Fatalf("instance revision = %v", m.OperatorRevisionID)
	}
	if _, _, err := o.UpdateTile(ctx, inst.ID, func(x *service.Tile) error { x.ImageRef = "evil:1"; return nil }); err == nil {
		t.Error("an own image was taken at save")
	}
	j, err := o.Deploy(ctx, inst.ID)
	must(err)
	deployed(t, o, j)
	if !slices.ContainsFunc(env.Docker.Specs, func(s docker.ContainerSpec) bool {
		return s.Image == servicetest.KVImage && len(s.Entrypoint) == 4 && len(s.Cmd) == 0
	}) {
		t.Errorf("specs %+v", env.Docker.Specs)
	}

	sl, err := o.CreateSliceTile(ctx, tl.Env, "cut", "shop:dev:store", "", nil)
	must(err)
	refs, err := o.RefNames(ctx, tl.Env, tl.ID, false)
	must(err)
	var got []string
	for _, r := range refs {
		if f, ok := strings.CutPrefix(r.Ref, "tile.cut."); ok {
			if r.Secret != (f == "url") {
				t.Errorf("%s secret = %v", r.Ref, r.Secret)
			}
			got = append(got, f)
		}
	}
	if !slices.Equal(got, []string{"host", "slot", "url"}) {
		t.Errorf("slice refs = %v", got)
	}
	_, _, err = o.UpdateTile(ctx, tl.ID, func(x *service.Tile) error { x.EnvJSON = `{"STORE":"${{ tile.cut.url }}"}`; return nil })
	must(err)
	j, err = o.Deploy(ctx, tl.ID)
	must(err)
	deployed(t, o, j)
	if len(kv.Users()) != 1 {
		t.Fatalf("logins %v", kv.Users())
	}
	pw := kv.Logins[kv.Users()[0]].Password
	var logs []byte
	must(filepath.WalkDir(env.Config.DataDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".log") {
			return err
		}
		b, err := os.ReadFile(path)
		logs = append(logs, b...)
		return err
	}))
	if !strings.Contains(string(logs), "slice cut") || strings.Contains(string(logs), pw) {
		t.Errorf("job logs: %s", logs)
	}

	// a new start is "starting" on the tile, the slice and the canvas
	// hold the replay off: the loop runs beside this test
	busy := slices.Repeat([]servicetest.KVAnswer{{Code: 10}}, 100)
	kv.Answer("ready", busy...)
	cs, err := env.Docker.List(ctx, map[string]string{"stackr.tile": inst.ID, "stackr.role": "replica"})
	must(err)
	env.Docker.Details[cs[0].ID] = docker.Detail{Running: true, State: "running", Started: "later"}
	for what, id := range map[string]string{"instance": inst.ID, "slice": sl.ID} {
		st, err := o.TileStatus(ctx, id)
		must(err)
		if st.Word != "starting" {
			t.Errorf("%s word = %q, want starting", what, st.Word)
		}
	}
	v, err := o.Canvas(ctx, service.CanvasScope{Kind: "env", ID: tl.Env}, service.GraphShow{})
	must(err)
	for _, n := range v.Nodes {
		if n.ID == sl.ID && n.Detail != "database 1 on store" {
			t.Errorf("slice card %q", n.Detail)
		}
		if n.ID == inst.ID && n.Status != "starting" {
			t.Errorf("instance card %q, want starting", n.Status)
		}
	}

	// the app stays while its login cannot be removed
	kv.Reset()
	kv.Answer("grant_drop", slices.Repeat([]servicetest.KVAnswer{{Code: 1}}, 100)...)
	j, err = o.DeleteTile(ctx, tl.ID)
	must(err)
	ended(t, o, j)
	if _, err := env.Store.Tiles.Get(ctx, tl.ID); err != nil {
		t.Fatalf("the app went with a live login: %v", err)
	}
	kv.Reset()
	j, err = o.DeleteTile(ctx, tl.ID)
	must(err)
	deployed(t, o, j)
	if len(kv.Users()) != 0 {
		t.Errorf("logins %v", kv.Users())
	}
}

// ended waits for the job to finish, however it went.
func ended(t *testing.T, o *service.Orchestrator, j service.Job) {
	t.Helper()
	var err error
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end) && j.FinishedAt == nil; time.Sleep(20 * time.Millisecond) {
		if j, err = o.GetJob(context.Background(), j.ID); err != nil {
			t.Fatal(err)
		}
	}
	if j.State != "failed" {
		t.Fatalf("%s job = %s %q, want failed", j.Kind, j.State, j.Error)
	}
}

// A stack file makes an imported engine's instance on the current revision,
// and may give it nothing of its own. A slice dropped on removal is backed up first, then
// goes with its slot.
func TestImportedEngineStackFile(t *testing.T) {
	ctx := context.Background()
	g := servicetest.NewGit(t)
	env := servicetest.NewWith(t, []service.Option{g.Option()})
	o := env.Orch
	rev := servicetest.SeedKV(t, env.Store)
	kv := servicetest.NewKV()
	env.Docker.OnAction = kv.Action
	env.Docker.ListRuns = true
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
		file = strings.Replace(file, "engine: zfake", "engine: "+rev.File.Name, 1)
		sha := g.Commit(t, "acme/shop", "main", map[string]string{"stackr-compose.yml": file})
		id := env.Release(t, st.ID, n)
		must(env.Store.ReleaseTiles.Create(ctx, store.ReleaseTile{
			ID: uuid.NewString(), ReleaseID: id, Slug: "_config", Repo: bound.ConfigRepo, Branch: "main", CommitSHA: sha,
		}))
		p, err := o.PlanPromote(ctx, nil, dev.ID, id)
		must(err)
		return id, p
	}
	_, p := plan(zfakeFile("      env:\n        A: b\n", ""))
	if p.CanDeploy || p.Plan == nil || !strings.Contains(strings.Join(p.Plan.Blockers, "\n"), "takes no own env") {
		t.Errorf("plan with own env = %+v", p.Plan)
	}
	id, p := plan(zfakeFile("", "      on_remove: drop\n"))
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
	m, err := env.Store.OperatedInstances.GetByTile(ctx, rows["store"])
	must(err)
	if m.OperatorRevisionID == nil || *m.OperatorRevisionID != rev.RevisionID {
		t.Fatalf("instance revision = %v", m.OperatorRevisionID)
	}
	if len(kv.Users()) != 1 || len(kv.Slices) != 1 {
		t.Fatalf("logins %v, slices %v", kv.Users(), kv.Slices)
	}
	out, err := o.ExportStack(ctx, st.ID, "")
	must(err)
	if _, p := plan(string(out)); len(p.Plan.Changes) != 0 || len(p.Plan.Blockers) != 0 {
		t.Errorf("re-plan = %+v %v\n%s", p.Plan.Changes, p.Plan.Blockers, out)
	}

	// consumer and slice leave the file: the login goes, then the data
	id, p = plan(`version: 1
stack: shop
ladder:
  - dev
head: main
base:
  tiles:
    store:
      kind: operated
      engine: zfake
`)
	// the drop's backup of the data volume wants a real archive back
	var archive bytes.Buffer
	zw := gzip.NewWriter(&archive)
	tw := tar.NewWriter(zw)
	must(tw.WriteHeader(&tar.Header{Name: "data", Mode: 0o600, Typeflag: tar.TypeReg}))
	must(tw.Close())
	must(zw.Close())
	env.Docker.Locked(func() { env.Docker.TarOut = archive.Bytes() })
	j, err = o.Promote(ctx, nil, dev.ID, id)
	must(err)
	deployed(t, o, j)
	if len(kv.Users()) != 0 || len(kv.Slices) != 0 {
		t.Errorf("logins %v, slices %v", kv.Users(), kv.Slices)
	}
	if held, err := env.Store.OperatedSlots.ListByInstance(ctx, m.ID); err != nil || len(held) != 0 {
		t.Errorf("slots %v %v", held, err)
	}
}

// An engine that never becomes ready still goes with its whole environment in
// one go, while an app removed alone is held back by its login. A removal that
// dies at the instance can be run again.
func TestImportedEngineBrokenRemoval(t *testing.T) {
	ctx := context.Background()
	for _, halfway := range []bool{false, true} {
		env := servicetest.New(t)
		o := env.Orch
		rev := servicetest.SeedKV(t, env.Store)
		kv := servicetest.NewKV()
		env.Docker.OnAction = kv.Action
		env.Docker.ListRuns = true
		tl := env.Tile(t, env.Org(t, "acme"))
		env.Healthy(tl.Env)
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		inst, err := o.CreateOperatedTile(ctx, service.Tile{EnvironmentID: tl.Env, Name: "store"}, rev.File.Name, 0)
		must(err)
		j, err := o.Deploy(ctx, inst.ID)
		must(err)
		deployed(t, o, j)
		_, err = o.CreateSliceTile(ctx, tl.Env, "cut", "shop:dev:store", "", nil)
		must(err)
		_, _, err = o.UpdateTile(ctx, tl.ID, func(x *service.Tile) error { x.EnvJSON = `{"STORE":"${{ tile.cut.url }}"}`; return nil })
		must(err)
		j, err = o.Deploy(ctx, tl.ID)
		must(err)
		deployed(t, o, j)
		m, err := env.Store.OperatedInstances.GetByTile(ctx, inst.ID)
		must(err)

		// from here on the engine answers nothing
		broken := slices.Repeat([]servicetest.KVAnswer{{Code: 1}}, 200)
		for _, a := range []string{"ready", "grant_drop", "slice_drop", "grant_ensure", "slice_ensure"} {
			kv.Answer(a, broken...)
		}
		j, err = o.DeleteTile(ctx, tl.ID)
		must(err)
		ended(t, o, j)
		if _, err := env.Store.Tiles.Get(ctx, tl.ID); err != nil {
			t.Fatalf("the app removed alone went with a live login: %v", err)
		}

		cs, err := env.Docker.List(ctx, map[string]string{"stackr.tile": inst.ID})
		must(err)
		if halfway {
			env.Docker.Err = map[string]error{}
			for _, c := range cs {
				env.Docker.Err["StopRemove("+c.ID+")"] = errors.New("daemon down")
			}
		}
		n := len(kv.Calls)
		j, err = o.TeardownStack(ctx, tl.Stack, "shop")
		must(err)
		if halfway {
			ended(t, o, j)
			if _, err := env.Store.Tiles.Get(ctx, tl.ID); err == nil {
				t.Fatal("the app should be gone before the instance fails")
			}
			env.Docker.Locked(func() { env.Docker.Err = nil })
			j, err = o.TeardownStack(ctx, tl.Stack, "shop")
			must(err)
		}
		deployed(t, o, j)
		tries := map[string]int{}
		for _, c := range kv.Calls[n:] {
			tries[c.Action]++
		}
		// the loop may add its own; the removal does not wait out retries
		if tries["grant_drop"] < 1 || tries["grant_drop"] > 3 {
			t.Errorf("actions of the removal: %v", tries)
		}
		for what, id := range map[string]string{"app": tl.ID, "instance": inst.ID} {
			if _, err := env.Store.Tiles.Get(ctx, id); err == nil {
				t.Errorf("the %s is still there", what)
			}
		}
		ps, err := env.Store.Provisions.ListByInstance(ctx, m.ID)
		must(err)
		held, err := env.Store.OperatedSlots.ListByInstance(ctx, m.ID)
		must(err)
		if len(ps) != 0 || len(held) != 0 {
			t.Errorf("rows left: %v %v", ps, held)
		}
	}
}

// kvStack is a config-managed stack shop with env dev, planning whatever file
// it is given. tiles is the file's tiles block.
func kvStack(t *testing.T, env *servicetest.Env, g *servicetest.Git, engine string) (string, func(tiles string) (string, service.PromotePlan)) {
	t.Helper()
	ctx := context.Background()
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
	return dev.ID, func(tiles string) (string, service.PromotePlan) {
		t.Helper()
		n++
		file := "version: 1\nstack: shop\nladder:\n  - dev\nhead: main\nbase:\n  tiles:\n" + strings.ReplaceAll(tiles, "ENGINE", engine)
		sha := g.Commit(t, "acme/shop", "main", map[string]string{"stackr-compose.yml": file})
		id := env.Release(t, st.ID, n)
		must(env.Store.ReleaseTiles.Create(ctx, store.ReleaseTile{
			ID: uuid.NewString(), ReleaseID: id, Slug: "_config", Repo: bound.ConfigRepo, Branch: "main", CommitSHA: sha,
		}))
		p, err := o.PlanPromote(ctx, nil, dev.ID, id)
		must(err)
		return id, p
	}
}

func kvInstance(name string) string {
	return "    " + name + ":\n      kind: operated\n      engine: ENGINE\n"
}

func kvSlice(name, on, onRemove string) string {
	return "    " + name + ":\n      kind: slice\n      provision_from: shop:dev:" + on + "\n      on_remove: " + onRemove + "\n"
}

func blockers(p service.PromotePlan) string {
	if p.Plan == nil {
		return ""
	}
	return strings.Join(p.Plan.Blockers, "\n")
}

// A new instance needs the operator shared with the org, at create, plan and
// apply; one that exists goes on.
func TestImportedEngineSharing(t *testing.T) {
	ctx := context.Background()
	g := servicetest.NewGit(t)
	env := servicetest.NewWith(t, []service.Option{g.Option()})
	o := env.Orch
	rev := servicetest.SeedKV(t, env.Store)
	env.Docker.OnAction = servicetest.NewKV().Action
	env.Docker.ListRuns = true
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	name := rev.File.Name
	op, err := env.Store.Operators.GetByName(ctx, name)
	must(err)
	share := func(on bool) {
		t.Helper()
		must(env.Store.Operators.SetAllOrgs(ctx, op.ID, on, time.Now()))
	}

	other := env.Org(t, "other")
	ui, err := o.CreateStack(ctx, other, "ui", "")
	must(err)
	uiDev, err := o.CreateEnv(ctx, ui.ID, "dev", service.EnvSpec{Type: "static", FromKind: "branch", FromBranch: "main"})
	must(err)
	env.Healthy(uiDev.ID)
	devID, plan := kvStack(t, env, g, name) // last: its env is the healthy one
	create := func(engine, tileName string) error {
		_, err := o.CreateOperatedTile(ctx, service.Tile{EnvironmentID: uiDev.ID, Name: tileName}, engine, 0)
		return err
	}

	share(false)
	// not shared and unknown read the same
	a, b := create(name, "store"), create("nosuch", "store")
	if a == nil || b == nil || a.Error() != strings.Replace(b.Error(), "nosuch", name, 1) {
		t.Errorf("create: not shared %v, unknown %v", a, b)
	}
	files := func(engine string) string {
		return strings.ReplaceAll(kvInstance("store")+kvSlice("cut", "store", "keep"), "ENGINE", engine)
	}
	_, pa := plan(files(name))
	_, pb := plan(files("nosuch"))
	if pa.CanDeploy || !strings.Contains(blockers(pa), "is not supported (postgres or s3") ||
		blockers(pa) != strings.ReplaceAll(blockers(pb), "nosuch", name) {
		t.Errorf("plan: not shared %q, unknown %q", blockers(pa), blockers(pb))
	}

	// the share stops between the plan and the apply
	share(true)
	id, p := plan(files(name))
	if !p.CanDeploy {
		t.Fatalf("plan = %q", blockers(p))
	}
	share(false)
	if j, err := o.Promote(ctx, nil, devID, id); err == nil {
		ended(t, o, j)
	}
	if ts, err := o.Tiles(ctx, devID); err != nil || len(ts) != 0 {
		t.Fatalf("a refused apply stored %v %v", ts, err)
	}

	share(true)
	must(create(name, "store"))
	id, _ = plan(files(name))
	j, err := o.Promote(ctx, nil, devID, id)
	must(err)
	deployed(t, o, j)
	share(false)
	healthyContainers(env, uiDev.ID, devID)
	// an instance that exists deploys and takes new slices
	if _, p := plan(files(name) + kvSlice("more", "store", "keep")); !p.CanDeploy {
		t.Errorf("after the share stopped: %q", blockers(p))
	}
	_, err = o.CreateSliceTile(ctx, uiDev.ID, "cut", "ui:dev:store", "", nil)
	must(err)
	ts, err := o.Tiles(ctx, uiDev.ID)
	must(err)
	for _, x := range ts {
		if x.Name == "store" {
			j, err = o.Deploy(ctx, x.ID)
			must(err)
			deployed(t, o, j)
		}
	}
}

// A full instance refuses one more slice before anything is stored: live
// slices, kept data and slices not provisioned yet, of any env, all count.
func TestImportedEngineSlotsPanel(t *testing.T) {
	ctx := context.Background()
	for _, limit := range []int{2, 63} {
		env := servicetest.New(t)
		o := env.Orch
		rev := servicetest.SeedKVMax(t, env.Store, limit)
		kv := servicetest.NewKV()
		env.Docker.OnAction = kv.Action
		env.Docker.ListRuns = true
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		org := env.Org(t, "acme")
		tl := env.Tile(t, org)
		env.Healthy(tl.Env)
		web, err := o.CreateStack(ctx, org, "web", "")
		must(err)
		webDev, err := o.CreateEnv(ctx, web.ID, "dev", service.EnvSpec{Type: "static", FromKind: "branch", FromBranch: "main"})
		must(err)
		inst, err := o.CreateOperatedTile(ctx, service.Tile{EnvironmentID: tl.Env, Name: "store"}, rev.File.Name, 0)
		must(err)
		_, err = o.SetOperatedAllow(ctx, inst.ID, []string{"acme:web:*"})
		must(err)
		j, err := o.Deploy(ctx, inst.ID)
		must(err)
		deployed(t, o, j)
		m, err := env.Store.OperatedInstances.GetByTile(ctx, inst.ID)
		must(err)
		keptData(t, env, m.ID, limit)
		cut := func(envID, name string) (service.Tile, error) {
			return o.CreateSliceTile(ctx, envID, name, "shop:dev:store", "", nil)
		}
		a, err := cut(tl.Env, "a")
		must(err)
		j, err = o.Deploy(ctx, a.ID) // one provisioned, one not
		must(err)
		deployed(t, o, j)
		_, err = cut(webDev.ID, "b")
		must(err)

		full := fullText("store", limit, limit-2)
		before, err := o.Tiles(ctx, tl.Env)
		must(err)
		if _, err := cut(tl.Env, "c"); err == nil || err.Error() != full {
			t.Errorf("max %d: third slice = %v", limit, err)
		}
		if _, err := o.CreateTile(ctx, service.Tile{EnvironmentID: tl.Env, Name: "c", Kind: "slice", ProvisionFrom: new("shop:dev:store")}); err == nil {
			t.Errorf("max %d: the plain create took a third slice", limit)
		}
		if after, err := o.Tiles(ctx, tl.Env); err != nil || len(after) != len(before) {
			t.Errorf("max %d: stored %d tiles, had %d", limit, len(after), len(before))
		}

		// removed with its data kept: the slot stays taken, and only the same
		// slice gets it back
		j, err = o.DeleteTile(ctx, a.ID)
		must(err)
		deployed(t, o, j)
		want := fullText("store", limit, limit-1)
		if _, err := cut(tl.Env, "c"); err == nil || err.Error() != want {
			t.Errorf("max %d: after a kept removal = %v", limit, err)
		}
		if _, err := cut(tl.Env, "a"); err != nil {
			t.Errorf("max %d: the returning slice = %v", limit, err)
		}
	}
}

// The same limit is a blocker of a stack file plan, for an instance made in
// that very file too, and a removed slice makes room only when its data goes.
func TestImportedEngineSlotsPlan(t *testing.T) {
	ctx := context.Background()
	for _, limit := range []int{2, 63} {
		g := servicetest.NewGit(t)
		env := servicetest.NewWith(t, []service.Option{g.Option()})
		o := env.Orch
		rev := servicetest.SeedKVMax(t, env.Store, limit)
		env.Docker.OnAction = servicetest.NewKV().Action
		env.Docker.ListRuns = true
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		devID, plan := kvStack(t, env, g, rev.File.Name)
		apply := func(file string) {
			t.Helper()
			id, p := plan(file)
			if !p.CanDeploy {
				t.Fatalf("max %d: blocked %q", limit, blockers(p))
			}
			j, err := o.Promote(ctx, nil, devID, id)
			must(err)
			deployed(t, o, j)
		}
		refused := func(file, want string) {
			t.Helper()
			if _, p := plan(file); p.CanDeploy || !strings.Contains(blockers(p), want) {
				t.Errorf("max %d: blockers %q, want %q", limit, blockers(p), want)
			}
		}

		if limit == 2 { // made in the same file
			refused(kvInstance("store")+kvSlice("a", "store", "drop")+kvSlice("b", "store", "keep")+kvSlice("c", "store", "keep"),
				"store holds 2 slices at most, and this would make 3.")
		}
		healthyContainers(env, devID) // two instances, so two container ids
		two := kvInstance("store") + kvInstance("spare")
		apply(two)
		rows, err := o.Tiles(ctx, devID)
		must(err)
		i := slices.IndexFunc(rows, func(x service.Tile) bool { return x.Name == "store" })
		m, err := env.Store.OperatedInstances.GetByTile(ctx, rows[i].ID)
		must(err)
		keptData(t, env, m.ID, limit)
		a, b := kvSlice("a", "store", "drop"), kvSlice("b", "store", "keep")
		apply(two + a + b + kvSlice("c", "spare", "drop"))
		full := fmt.Sprintf("store is full: it has %d slices", limit)
		refused(two+a+b+kvSlice("c", "spare", "drop")+kvSlice("d", "store", "keep"), full)
		refused(two+a+b+kvSlice("c", "store", "drop"), full) // provision_from changed
		// b is kept: it makes no room
		refused(two+a+kvSlice("d", "store", "keep"), full)

		// a's data is dropped before d is provisioned
		var archive bytes.Buffer
		zw := gzip.NewWriter(&archive)
		must(tar.NewWriter(zw).Close())
		must(zw.Close())
		env.Docker.Locked(func() { env.Docker.TarOut = archive.Bytes() })
		apply(two + b + kvSlice("d", "store", "keep"))
		// d goes and stays as kept data, which only d takes back
		apply(two + b)
		refused(two+b+kvSlice("e", "store", "keep"), fullText("store", limit, limit-1))
		apply(two + b + kvSlice("d", "store", "keep"))
	}
}

// keptData fills all but two of an instance's limit slots with kept data.
func keptData(t *testing.T, env *servicetest.Env, instanceID string, limit int) {
	t.Helper()
	ctx := context.Background()
	for i := range limit - 2 {
		name := fmt.Sprintf("old--%d", i)
		err := env.Store.OperatedSlots.Create(ctx, store.OperatedSlot{
			ID: uuid.NewString(), InstanceID: instanceID, Slot: limit - i, DBName: name, CreatedAt: time.Now(),
		})
		if err == nil {
			err = env.Store.KeptSlices.Put(ctx, store.KeptSlice{
				ID: uuid.NewString(), InstanceID: instanceID, OrgID: "gone", StackSlug: "gone", EnvSlug: "gone",
				SliceSlug: name, DBName: name, CreatedAt: time.Now(),
			})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// fullText is the refusal of a full instance.
func fullText(name string, held, kept int) string {
	if kept == 0 {
		return fmt.Sprintf("%s is full: it has %d slices. Remove one first.", name, held)
	}
	return fmt.Sprintf("%s is full: it has %d slices, %d of them kept data that still holds its place. Remove one first.", name, held, kept)
}

// healthyContainers gives every new container its own id, healthy and on the
// envs' networks: Healthy alone hands all of them one.
func healthyContainers(env *servicetest.Env, envIDs ...string) {
	d := docker.Detail{Running: true, Health: "healthy", Networks: map[string]string{}}
	for _, id := range envIDs {
		d.Networks["stackr-env-"+id] = "10.0.0.5"
	}
	env.Docker.Locked(func() {
		env.Docker.Details = map[string]docker.Detail{"c-healthy": d}
		for i := range 500 {
			id := fmt.Sprintf("c%d", i)
			env.Docker.RunIDs = append(env.Docker.RunIDs, id)
			env.Docker.Details[id] = d
		}
	})
}

// A downgrade is on the row, and on screen, even when it cannot be applied yet:
// the engine is stopped, or something else holds the instance.
func TestImportedEngineDowngradeWaits(t *testing.T) {
	ctx := context.Background()
	env := servicetest.New(t)
	o := env.Orch
	rev := servicetest.SeedKV(t, env.Store)
	kv := servicetest.NewKV()
	env.Docker.OnAction = kv.Action
	env.Docker.ListRuns = true
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	tl := env.Tile(t, env.Org(t, "acme"))
	healthyContainers(env, tl.Env)
	inst, err := o.CreateOperatedTile(ctx, service.Tile{EnvironmentID: tl.Env, Name: "store"}, rev.File.Name, 0)
	must(err)
	j, err := o.Deploy(ctx, inst.ID)
	must(err)
	deployed(t, o, j)
	sl, err := o.CreateSliceTile(ctx, tl.Env, "cut", "shop:dev:store", "", nil)
	must(err)
	other, err := o.CreateTile(ctx, service.Tile{
		StackID: tl.Stack, EnvironmentID: tl.Env, Name: "worker", Kind: "image", ImageRef: "nginx:1", ContainerPort: 80,
	})
	must(err)
	for _, id := range []string{tl.ID, other.ID} {
		_, _, err = o.UpdateTile(ctx, id, func(x *service.Tile) error { x.EnvJSON = `{"STORE":"${{ tile.cut.url }}"}`; return nil })
		must(err)
		j, err = o.Deploy(ctx, id)
		must(err)
		deployed(t, o, j)
	}
	login := func(consumer string) (servicetest.KVLogin, string) {
		t.Helper()
		bs, err := o.Bindings(ctx, sl.ID)
		must(err)
		words, err := o.SliceWords(ctx, sl.ID)
		must(err)
		i := slices.IndexFunc(bs, func(b service.SliceBinding) bool { return b.ConsumerID == consumer })
		var l servicetest.KVLogin
		kv.Locked(func() {
			if have, ok := kv.Logins[bs[i].User]; ok {
				l = have
			}
		})
		return l, words.Logins[consumer].State
	}
	until := func(consumer, access string) {
		t.Helper()
		for end := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			l, state := login(consumer)
			if l.Access == access && state == "" {
				return
			}
			if time.Now().After(end) {
				t.Fatalf("login is %q, %q on screen; want %s", l.Access, state, access)
			}
		}
	}

	// something else holds the instance, and the request gives up waiting
	held, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	kv.On = func(c servicetest.KVCall) {
		if c.Action == "grant_ensure" && strings.Contains(c.Env["STACKR_USER"], "worker") {
			once.Do(func() { close(held) })
			<-release
		}
	}
	slow := make(chan error, 1)
	go func() {
		_, err := o.SetSliceAccess(ctx, other.ID, "cut", "read")
		slow <- err
	}()
	<-held
	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	_, err = o.SetSliceAccess(short, tl.ID, "cut", "read")
	if err == nil {
		t.Error("the request outlived its context")
	}
	if _, state := login(tl.ID); state != "pending" {
		t.Errorf("a waiting downgrade reads %q, want pending", state)
	}
	close(release)
	must(<-slow)
	until(tl.ID, "read")
	_, err = o.SetSliceAccess(ctx, tl.ID, "cut", "write")
	must(err)
	until(tl.ID, "write")

	// stopped engine: the call fails, the change is still owed at the next start
	env.Docker.Locked(func() { // a stop leaves the container exited
		env.Docker.StopExits = map[string]bool{}
		for id := range env.Docker.Details {
			env.Docker.StopExits[id] = true
		}
	})
	j, err = o.StopTile(ctx, inst.ID)
	must(err)
	deployed(t, o, j)
	if _, err := o.SetSliceAccess(ctx, tl.ID, "cut", "read"); err == nil || !strings.Contains(err.Error(), "The change is saved") {
		t.Errorf("a downgrade on a stopped engine = %v", err)
	}
	m, err := env.Store.OperatedInstances.GetByTile(ctx, inst.ID)
	must(err)
	ps, err := env.Store.Provisions.ListByInstance(ctx, m.ID)
	must(err)
	bs, err := env.Store.Bindings.ListByProvision(ctx, ps[0].ID)
	must(err)
	for _, b := range bs {
		if b.ConsumerTileID == tl.ID && (b.State != "pending" || b.WantAccess != "read") {
			t.Errorf("row %s, access %s, wants %q; want pending with read wanted", b.State, b.Access, b.WantAccess)
		}
	}
	shown, err := o.Bindings(ctx, sl.ID)
	must(err)
	if !slices.ContainsFunc(shown, func(b service.SliceBinding) bool { return b.ConsumerID == tl.ID && b.State == "pending" }) {
		t.Errorf("logins %+v, want the app's pending", shown)
	}
	kv.Restart()
	env.Docker.Locked(func() { // whichever container starts, it is a new start
		for id, d := range env.Docker.Details {
			d.Started = "again"
			env.Docker.Details[id] = d
		}
	})
	j, err = o.StartTile(ctx, inst.ID)
	must(err)
	deployed(t, o, j)
	until(tl.ID, "read")
}

// A slice ref with a wrong name does not list engines the org cannot use.
func TestImportedEngineNotNamedByABadRef(t *testing.T) {
	ctx := context.Background()
	g := servicetest.NewGit(t)
	env := servicetest.NewWith(t, []service.Option{g.Option()})
	rev := servicetest.SeedKV(t, env.Store)
	op, err := env.Store.Operators.GetByName(ctx, rev.File.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.Store.Operators.SetAllOrgs(ctx, op.ID, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	_, plan := kvStack(t, env, g, "postgres")
	_, p := plan(kvInstance("pg") + kvSlice("cut", "pg", "keep") +
		"    web:\n      image: nginx:1\n      port: 80\n      env:\n        A: ${{ tile.cut.nosuch }}\n")
	got := blockers(p)
	if !strings.Contains(got, "nosuch") || strings.Contains(got, rev.File.Name) {
		t.Errorf("blockers %q", got)
	}
}

// A slice that failed to be made or dropped says so wherever it is read.
func TestImportedSliceSaysItIsNotDone(t *testing.T) {
	ctx := context.Background()
	env := servicetest.New(t)
	o := env.Orch
	rev := servicetest.SeedKV(t, env.Store)
	kv := servicetest.NewKV()
	env.Docker.OnAction = kv.Action
	env.Docker.ListRuns = true
	tl := env.Tile(t, env.Org(t, "acme"))
	env.Healthy(tl.Env)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	inst, err := o.CreateOperatedTile(ctx, service.Tile{EnvironmentID: tl.Env, Name: "store"}, rev.File.Name, 0)
	must(err)
	j, err := o.Deploy(ctx, inst.ID)
	must(err)
	deployed(t, o, j)
	sl, err := o.CreateSliceTile(ctx, tl.Env, "cut", "shop:dev:store", "", nil)
	must(err)
	_, _, err = o.UpdateTile(ctx, tl.ID, func(x *service.Tile) error { x.EnvJSON = `{"STORE":"${{ tile.cut.url }}"}`; return nil })
	must(err)

	fail := slices.Repeat([]servicetest.KVAnswer{{Code: 1}}, 100)
	kv.Answer("slice_ensure", fail...)
	j, err = o.Deploy(ctx, tl.ID)
	must(err)
	if done := waitJob(t, o, j.ID); done.State != "failed" {
		t.Fatalf("deploy %s", done.State)
	}
	v, err := o.SliceOf(ctx, sl.ID)
	must(err)
	if v.Provisioned || v.State != "pending" || v.Reason == "" {
		t.Errorf("slice never made: provisioned %v, state %q, reason %q", v.Provisioned, v.State, v.Reason)
	}

	kv.Reset()
	kv.Answer("grant_ensure", fail...)
	j, err = o.Deploy(ctx, tl.ID)
	must(err)
	if done := waitJob(t, o, j.ID); done.State != "failed" {
		t.Fatalf("deploy %s", done.State)
	}
	// a refused login is removed again; a failed one stays and says why
	bs, err := o.Bindings(ctx, sl.ID)
	must(err)
	if len(bs) != 1 || bs[0].State != "pending" || bs[0].Reason == "" {
		t.Errorf("logins %+v, want one pending with a reason", bs)
	}

	kv.Reset()
	j, err = o.Deploy(ctx, tl.ID)
	must(err)
	deployed(t, o, j)
	kv.Answer("slice_drop", fail...)
	// the drop's backup of the data volume wants a real archive back
	var archive bytes.Buffer
	zw := gzip.NewWriter(&archive)
	tw := tar.NewWriter(zw)
	must(tw.WriteHeader(&tar.Header{Name: "data", Mode: 0o600, Typeflag: tar.TypeReg}))
	must(tw.Close())
	must(zw.Close())
	env.Docker.Locked(func() { env.Docker.TarOut = archive.Bytes() })
	_, _, err = o.UpdateTile(ctx, tl.ID, func(x *service.Tile) error { x.EnvJSON = "{}"; return nil })
	must(err)
	_, err = o.SetSliceOnRemove(ctx, sl.ID, "drop")
	must(err)
	j, err = o.DeleteTile(ctx, sl.ID)
	must(err)
	if done := waitJob(t, o, j.ID); done.State != "failed" || !strings.Contains(done.Error, "On remove: keep") {
		t.Fatalf("delete %s: %s", done.State, done.Error)
	}
	c, err := o.Canvas(ctx, service.CanvasScope{Kind: "env", ID: tl.Env}, service.GraphShow{})
	must(err)
	card := ""
	for _, n := range c.Nodes {
		if n.ID == sl.ID {
			card = n.Status
		}
	}
	if card != "removing" {
		t.Errorf("slice card %q, want removing", card)
	}

	// the way out the error names
	_, err = o.SetSliceOnRemove(ctx, sl.ID, "keep")
	must(err)
	j, err = o.DeleteTile(ctx, sl.ID)
	must(err)
	if done := waitJob(t, o, j.ID); done.State != "done" {
		t.Fatalf("keep %s: %s", done.State, done.Error)
	}
}

func waitJob(t *testing.T, o *service.Orchestrator, id string) service.Job {
	t.Helper()
	var j service.Job
	var err error
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end) && j.FinishedAt == nil; time.Sleep(20 * time.Millisecond) {
		if j, err = o.GetJob(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	return j
}
