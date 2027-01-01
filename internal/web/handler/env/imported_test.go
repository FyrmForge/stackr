package env_test

import (
	"context"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
	"github.com/FyrmForge/stackr/internal/web/handler/env"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// The drawers of an imported engine say its own words and nothing postgres or
// bucket shaped.
func TestImportedEngineDrawers(t *testing.T) {
	ctx := context.Background()
	s, kv, inst, sl := importedSite(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	rev := struct{ Label string }{"TinyKV"}
	get := func(path string) string {
		t.Helper()
		w := s.Do(t, "GET", "/acme/shop/dev/-/"+path, nil)
		if w.Code != 200 {
			t.Fatalf("GET %s = %d", path, w.Code)
		}
		return w.Body.String()
	}
	has := func(what, body string, markers ...string) {
		t.Helper()
		for _, m := range markers {
			if !strings.Contains(body, m) {
				t.Errorf("%s lacks %q", what, m)
			}
		}
	}
	lacks := func(what, body string, markers ...string) {
		t.Helper()
		for _, m := range markers {
			if strings.Contains(body, m) {
				t.Errorf("%s draws %q", what, m)
			}
		}
	}
	foreign := []string{">Pooler<", ">Protection<", ">Image<", ">Admin user<", "tab=database", "Extensions", "Postgres", "postgres", "bucket", "Point-in-time", "Branch"}

	body := get("instances/store")
	has("instance", body, rev.Label, "database 1", `hx-get="/acme/shop/dev/-/instances/store/observe"`, `hx-trigger="toggle once"`)
	lacks("instance", body, foreign...)
	// no facts, no empty block above the first heading
	if !regexp.MustCompile(`<div sse-swap="overview">\s*</div>`).MatchString(body) {
		t.Error("an empty facts block is drawn above the first heading")
	}
	// outside every live region: a swap must not draw or ask it again
	if i := strings.Index(body, "/observe\""); i < 0 || i < strings.Index(body, `sse-swap="slices"`) {
		t.Errorf("stats part is not after the live regions")
	}
	before := len(kv.Actions())
	get("instances/store")
	if len(kv.Actions()) != before {
		t.Error("drawing the drawer asked the engine")
	}
	has("stats", get("instances/store/observe"), "keys", "12", "used_mb", "1.5")
	kv.Stats = "keys=lots\n"
	has("bad stats", get("instances/store/observe"), "not available")
	has("instance delete", get("instances/store?tab=settings"), "Delete instance")

	body = get("slices/cut")
	has("slice", body, "database 1", servicetest.KVNote)
	lacks("slice", body, "slice-creds", "Reveal", ">Pooler<", "Extensions")
	lacks("slice settings", get("slices/cut?tab=settings"), `data-acc="url"`, `data-acc="bucket"`, `data-acc="branch"`, `data-acc="extensions"`, "stackr backs up")

	if _, _, err := s.Orch.DialSlice(ctx, sl.ID); err == nil || !strings.Contains(err.Error(), "Connect an app to it instead.") {
		t.Errorf("slice forward = %v", err)
	}

	// kept data is the file's noun, never a bucket
	keep := get("slices/cut?tab=settings&open=delete")
	has("keep", keep, "the database, orphaned for its instance to keep", "does to its database.")
	lacks("keep", keep, "bucket")

	// a row the engine has not finished says so, and that stackr keeps trying
	page := get("slices/cut")
	has("live head", page, `sse:word`)
	was := regexp.MustCompile(`live\?tab=overview&amp;was=([0-9a-z]+)`).FindStringSubmatch(page)
	if was == nil {
		t.Fatal("the slice drawer names no stream")
	}
	p, err := s.Store.Provisions.GetByTile(ctx, sl.ID)
	must(err)
	bs, err := s.Store.Bindings.ListByProvision(ctx, p.ID)
	must(err)
	must(s.Store.Provisions.SetState(ctx, p.ID, "pending", "no room."))
	must(s.Store.Bindings.SetState(ctx, bs[0].ID, "deleting", "still in use", ""))
	has("pending slice", get("slices/cut"), ">starting<", ">removing<", "no room. stackr keeps trying.", "still in use. stackr keeps trying.")
	has("pending row", get("instances/store"), ">starting<", "no room. stackr keeps trying.")
	webtest.RestorePace(t, &stream.PollEvery, &env.LiveEvery)
	stream.PollEvery, env.LiveEvery = 10*time.Millisecond, 0
	// a stream held for a second, with change run halfway
	watch := func(path string, change func()) string {
		t.Helper()
		cctx, cancel := context.WithCancel(ctx) // a stream ends on a cancel, not on a deadline
		defer cancel()
		time.AfterFunc(time.Second, cancel)
		if change != nil {
			defer time.AfterFunc(500*time.Millisecond, change).Stop()
		}
		return s.DoCtx(cctx, t, "GET", "/acme/shop/dev/-/"+path, nil).Body.String()
	}
	login := func(state, reason string) {
		if err := s.Store.Bindings.SetState(ctx, bs[0].ID, state, reason, ""); err != nil {
			t.Error(err)
		}
	}
	slice := func(state, reason string) {
		if err := s.Store.Provisions.SetState(ctx, p.ID, state, reason); err != nil {
			t.Error(err)
		}
	}
	has("live from the first draw", watch("slices/cut/live?tab=overview&was="+was[1], nil), "event: word\n")
	slice("", "")
	login("", "")
	was = regexp.MustCompile(`live\?tab=overview&amp;was=([0-9a-z]+)`).FindStringSubmatch(get("slices/cut"))
	lacks("live unchanged", watch("slices/cut/live?tab=overview&was="+was[1], nil), "event: word\n")
	// the header word stays "provisioned" in both
	has("live login", watch("slices/cut/live?tab=overview&was="+was[1], func() { login("pending", "") }), "event: word\n")
	login("", "")
	has("live reason", watch("slices/cut/live?tab=overview&was="+was[1], func() { slice("", "disk full.") }), "event: word\n")
	slice("", "")
	set := regexp.MustCompile(`live\?tab=settings&amp;was=([0-9a-z]+)`).FindStringSubmatch(get("slices/cut?tab=settings"))
	lacks("settings stays", watch("slices/cut/live?tab=settings&was="+set[1], func() { login("pending", "") }), "event: word\n")
	login("", "")
	m0, err := s.Store.OperatedInstances.GetByTile(ctx, inst.ID)
	must(err)
	must(s.Store.OperatedInstances.SetReplayed(ctx, m0.ID, "an earlier start"))
	page = get("instances/store")
	has("starting", page, ">starting<", "instances/store/stop")
	lacks("starting", page, ">Deploy<")
	starting := watch("instances/store/live?tab=overview&was=running", nil)
	has("starting live", starting, "event: word\n", "instances/store/stop")
	lacks("starting live", starting, ">Deploy<")
	must(s.Store.OperatedInstances.SetReplayed(ctx, m0.ID, m0.ReplayedStart))
	list := watch("instances/store/live?tab=overview&was=running", func() { slice("pending", "no room.") })
	has("live slice list", list, ">starting<", "no room. stackr keeps trying.")
	slice("", "")

	_, err = s.Orch.SetSliceOnRemove(ctx, sl.ID, "drop")
	must(err)
	has("delete confirm", get("slices/cut?tab=settings"), "stackr backs up store first, which stops it briefly for every app on it.")
	lacks("delete confirm", get("slices/cut?tab=settings"), "backups already in a destination")

	vs, err := s.Store.Volumes.ListLive(ctx)
	must(err)
	m, err := s.Store.OperatedInstances.GetByTile(ctx, inst.ID)
	must(err)
	for _, v := range vs {
		if v.InstanceID == nil || *v.InstanceID != m.ID {
			continue
		}
		base := "volumes/" + v.ID
		w := s.Do(t, "POST", "/acme/shop/dev/-/"+base+"/schedules", url.Values{"method": {"volume"}, "repeat": {"day"}})
		if w.Code >= 300 {
			t.Fatalf("add schedule without a mode = %d %s", w.Code, w.Body)
		}
		body = get("instances/store?tab=backups")
		has("backups", body, "Stops store while it copies")
		lacks("backups", body, `name="mode"`, "Empty pauses tiles.", "Leave running")
		// a row saved before the rule reads as stop
		ss, err := s.Store.BackupSchedules.ListByVolume(ctx, v.ID)
		must(err)
		ss[0].Mode = "pause"
		must(s.Store.BackupSchedules.Update(ctx, ss[0]))
		got, err := s.Orch.BackupSchedules(ctx, v.ID)
		must(err)
		if got[0].Mode != "stop" {
			t.Errorf("schedule mode = %q", got[0].Mode)
		}
		return
	}
	t.Fatal("the instance has no volume")
}

// importedSite is a site with the tiny fake engine deployed as "store", a
// slice "cut" of it and an app using the slice.
func importedSite(t *testing.T) (*webtest.Site, *servicetest.KV, service.Tile, service.Tile) {
	t.Helper()
	ctx := context.Background()
	s := webtest.New(t)
	rev := servicetest.SeedKVStats(t, s.Store)
	kv := servicetest.NewKV()
	kv.Stats = "keys=12\nused_mb=1.5\n"
	s.Docker.OnAction = kv.Action
	s.Docker.ListRuns = true
	s.Healthy(s.Tile.Env)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	deploy := func(id string) {
		t.Helper()
		j, err := s.Orch.Deploy(ctx, id)
		must(err)
		for end := time.Now().Add(30 * time.Second); time.Now().Before(end) && j.FinishedAt == nil; time.Sleep(20 * time.Millisecond) {
			j, err = s.Orch.GetJob(ctx, j.ID)
			must(err)
		}
		if j.State != "done" {
			t.Fatalf("deploy = %s %q", j.State, j.Error)
		}
	}
	inst, err := s.Orch.CreateOperatedTile(ctx, service.Tile{EnvironmentID: s.Tile.Env, Name: "store"}, rev.File.Name, 0)
	must(err)
	deploy(inst.ID)
	sl, err := s.Orch.CreateSliceTile(ctx, s.Tile.Env, "cut", "shop:dev:store", "", nil)
	must(err)
	_, _, err = s.Orch.UpdateTile(ctx, s.Tile.ID, func(x *service.Tile) error { x.EnvJSON = `{"STORE":"${{ tile.cut.url }}"}`; return nil })
	must(err)
	deploy(s.Tile.ID)

	return s, kv, inst, sl
}

// Another tab switched On remove to drop after this drawer opened on keep.
// The open drawer redraws, and Delete sent with the mode it showed is refused.
func TestImportedSliceDrawerFollowsOnRemove(t *testing.T) {
	ctx := context.Background()
	s, _, _, sl := importedSite(t)
	was := regexp.MustCompile(`live\?tab=overview&amp;was=([0-9a-z]+)`).FindStringSubmatch(s.Do(t, "GET", "/acme/shop/dev/-/slices/cut", nil).Body.String())
	if was == nil {
		t.Fatal("the slice drawer names no stream")
	}
	if _, err := s.Orch.SetSliceOnRemove(ctx, sl.ID, "drop"); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(s.Do(t, "GET", "/acme/shop/dev/-/slices/cut?tab=settings&open=delete", nil).Body.String(), "on_remove") {
		t.Error("the delete confirm posts no on_remove")
	}
	w := s.Do(t, "POST", "/acme/shop/dev/-/slices/cut/delete", url.Values{"on_remove": {"keep"}})
	if w.Code != 422 || !strings.Contains(w.Body.String(), "On remove is drop now. Look again before you delete it.") {
		t.Errorf("delete = %d %s", w.Code, w.Body.String())
	}
	if js, err := s.Orch.TileJobs(ctx, []string{sl.ID}, 50); err != nil || len(js) != 0 {
		t.Errorf("a refused delete queued a job: %v %v", js, err)
	}

	webtest.RestorePace(t, &stream.PollEvery, &env.LiveEvery)
	stream.PollEvery, env.LiveEvery = 10*time.Millisecond, 0
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	time.AfterFunc(time.Second, cancel)
	live := s.DoCtx(cctx, t, "GET", "/acme/shop/dev/-/slices/cut/live?tab=overview&was="+was[1], nil).Body.String()
	if !strings.Contains(live, "event: word") {
		t.Errorf("the open drawer was not told On remove moved: %q", live)
	}
}
