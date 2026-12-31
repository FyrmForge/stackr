package service_test

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// world is the fixture tree every level test reads:
//
//	acme (owner) ── connector gh ──config/source──> shop
//	shop: dev (release 2), prod (release 1)
//	dev: api ─ref→ worker, api ─ref→ slice tile main ─shared→ pg,
//	     api ─shared→ ghost stack.cache, env vars ─shared→ api,
//	     web ─startup→ api, api mounts uploads, domain on api,
//	     volume old detached, api's last job failed
//	beta: a second org, empty
type world struct {
	e                           *servicetest.Env
	user, acme, beta, conn      string
	shop, dev, prod             string
	api, worker, web, pg, slice string
	vols                        map[string]string // slug -> id
}

func tileRow(stackID, envID, slug, kind string, edit func(*store.Tile)) store.Tile {
	t := store.Tile{
		ID:            uuid.NewString(),
		StackID:       stackID,
		EnvironmentID: envID,
		Name:          slug,
		Slug:          slug,
		Kind:          kind,
		ImageRef:      "nginx:1",
		EnvJSON:       "{}",
		BuildArgs:     "{}",
		Replicas:      1,
		UpdatePolicy:  "manual",
		CreatedAt:     time.Now(),
		UpdatedAt:     time.Now(),
	}
	if edit != nil {
		edit(&t)
	}
	return t
}

func seedWorld(t *testing.T) world {
	t.Helper()
	ctx := context.Background()
	e := servicetest.New(t)
	w := world{e: e}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	w.user = e.User(t, "o@x.io", false)
	w.acme, w.beta = e.Org(t, "acme"), e.Org(t, "beta")
	e.Member(t, w.acme, w.user, "owner")
	e.Member(t, w.beta, w.user, "owner")
	w.conn = e.Connector(t, w.acme, "s")

	st, err := e.Orch.CreateStack(ctx, w.acme, "shop", "")
	must(err)
	w.shop = st.ID
	st.ConfigConnectorID, st.ConfigRepo = w.conn, "https://github.com/acme/config.git"
	must(e.Store.Stacks.Update(ctx, st))
	dev, err := e.Orch.CreateEnv(ctx, w.shop, "dev", service.EnvSpec{
		Type:       "static",
		FromKind:   "branch",
		FromBranch: "main",
		Color:      "#0a0",
	})
	must(err)
	prod, err := e.Orch.CreateEnv(
		ctx,
		w.shop,
		"prod",
		service.EnvSpec{Type: "static", FromKind: "branch", FromBranch: "main"},
	)
	must(err)
	w.dev, w.prod = dev.ID, prod.ID
	for n, env := range map[int]string{2: w.dev, 1: w.prod} {
		rid := uuid.NewString()
		must(e.Store.Releases.Create(ctx, store.Release{
			ID:        rid,
			StackID:   w.shop,
			Number:    n,
			CreatedAt: time.Now(),
		}))
		row, err := e.Store.Environments.Get(ctx, env)
		must(err)
		row.ReleaseID = &rid
		must(e.Store.Environments.Update(ctx, row))
	}
	_, err = e.Orch.SetParams(ctx, service.ParamScope{Kind: "env", ID: w.dev}, []service.ParamEntry{
		{
			Collection: "app",
			Name:       "key",
			Kind:       "param",
			Value:      "v",
		},
		{
			Collection: "app",
			Name:       "pw",
			Kind:       "secret",
			Value:      "s",
		},
	})
	must(err)

	api := tileRow(w.shop, w.dev, "api", "service", func(t *store.Tile) {
		t.GitURL = "https://github.com/acme/api.git"
		t.EnvJSON = `{"W":"${{ tile.worker.url }}","K":"${{ params.app.key }}"}`
		t.Volumes = "uploads:/data"
		t.DependsOn = "worker"
	})
	worker := tileRow(w.shop, w.dev, "worker", "image", nil)
	web := tileRow(w.shop, w.dev, "web", "image", func(t *store.Tile) {
		t.DependsOn = "api:healthy"
		t.PublishedPorts = "8443:8080"
		t.Volumes = "share:media/movies:/m"
	})
	pg := tileRow(w.shop, w.dev, "pg", "operated", nil)
	for _, tl := range []store.Tile{api, worker, web, pg} {
		must(e.Store.Tiles.Create(ctx, tl))
	}
	w.api = api.ID
	w.worker = worker.ID
	w.web = web.ID
	w.pg = pg.ID
	inst := store.OperatedInstance{
		ID:            uuid.NewString(),
		TileID:        pg.ID,
		Engine:        "postgres",
		AdminUser:     "a",
		AdminPassword: "p",
		CreatedAt:     time.Now(),
	}
	must(e.Store.OperatedInstances.Create(ctx, inst))
	sl := tileRow(w.shop, w.dev, "main", "slice", func(t *store.Tile) {
		from := "shop:dev:pg"
		t.ImageRef = ""
		t.ProvisionFrom = &from
	})
	must(e.Store.Tiles.Create(ctx, sl))
	w.slice = sl.ID
	provision := uuid.NewString()
	must(e.Store.Provisions.Create(ctx, store.Provision{
		ID:         provision,
		TileID:     sl.ID,
		InstanceID: inst.ID,
		DBName:     "main",
		CreatedAt:  time.Now(),
	}))
	must(e.Store.Bindings.Create(ctx, store.Binding{
		ID:             uuid.NewString(),
		ProvisionID:    provision,
		ConsumerTileID: w.api,
		Access:         "write",
		DBUser:         "main_api",
		Outputs:        "{}",
		CreatedAt:      time.Now(),
	}))
	w.vols = map[string]string{}
	for _, sl := range []string{"uploads", "old"} {
		w.vols[sl] = uuid.NewString()
		must(e.Store.Volumes.Create(ctx, store.Volume{
			ID:        w.vols[sl],
			ScopeKind: "env",
			ScopeID:   w.dev,
			Slug:      sl,
			Name:      sl,
			CreatedAt: time.Now(),
		}))
	}
	must(e.Store.Domains.Create(ctx, store.Domain{
		ID:        uuid.NewString(),
		TileID:    w.api,
		Host:      "api.acme.io",
		HTTPS:     true,
		ProxyJSON: "{}",
		CreatedAt: time.Now(),
	}))
	fin := time.Now()
	must(e.Store.Jobs.Create(ctx, store.Job{
		ID:         uuid.NewString(),
		Kind:       "deploy",
		State:      "failed",
		LockSet:    store.StringList{w.api},
		Payload:    "{}",
		CreatedAt:  time.Now(),
		FinishedAt: &fin,
	}))
	return w
}

func nodes(v service.GraphView) map[string]service.GraphNode {
	m := map[string]service.GraphNode{}
	for _, n := range v.Nodes {
		m[n.ID] = n
	}
	return m
}

func edges(v service.GraphView) []string {
	var out []string
	for _, e := range v.Edges {
		out = append(out, e.Kind+" "+e.From+" "+e.To)
	}
	sort.Strings(out)
	return out
}

func ids(v service.GraphView) string {
	var out []string
	for _, n := range v.Nodes {
		out = append(out, n.ID)
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

func TestCanvasHome(t *testing.T) {
	t.Parallel()
	w := seedWorld(t)
	v, err := w.e.Orch.Canvas(
		context.Background(),
		service.CanvasScope{Kind: service.CanvasHome, ID: w.user},
		service.ShowAll,
	)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := ids(v), "org:"+min(w.acme, w.beta)+" org:"+max(w.acme, w.beta); got != want {
		t.Fatalf("home cards = %s, want %s", got, want)
	}
	ns := nodes(v)
	if a := ns["org:"+w.acme]; a.Status != "failed" || a.Slug != "acme" || a.Detail != "1 stack · 1 member" {
		t.Errorf("acme = %+v, want worst-of error, slug acme, 1 stack · 1 member", a)
	}
	if b := ns["org:"+w.beta]; b.Status != "" || b.X == ns["org:"+w.acme].X && b.Y == ns["org:"+w.acme].Y {
		t.Errorf("beta = %+v: no tiles, no status, and its own grid cell", b)
	}
	if len(v.Edges) != 0 {
		t.Errorf("home edges = %v, want none", edges(v))
	}
}

func TestCanvasOrg(t *testing.T) {
	t.Parallel()
	w := seedWorld(t)
	v, err := w.e.Orch.Canvas(
		context.Background(),
		service.CanvasScope{Kind: service.CanvasOrg, ID: w.acme},
		service.ShowAll,
	)
	if err != nil {
		t.Fatal(err)
	}
	ns := nodes(v)
	st := ns["stack:"+w.shop]
	if st.Status != "failed" || st.Detail != "2 environments" || st.Deck != 2 {
		t.Errorf("shop = %+v, want error, 2 environments, deck 2", st)
	}
	// The shop has a domain: the proxy stands behind the wall in front of
	// it (v0), and the connector lays out with the workloads.
	if p := ns["proxy"]; !p.System || p.Status != "running" || !v.Walled || p.X+p.W > v.Divider {
		t.Errorf("proxy = %+v divider %d, want a running system card behind the wall", p, v.Divider)
	}
	if c := ns["connector:"+w.conn]; c.Kind != "connector" || c.X <= v.Divider || st.X <= v.Divider {
		t.Errorf("connector = %+v, shop x %d, divider %d: want both right of the wall", c, st.X, v.Divider)
	}
	if len(st.Domains) != 1 {
		t.Errorf("shop domains = %v, want its one tile domain", st.Domains)
	}
	if _, ok := ns["vars"]; ok {
		t.Error("org has no params, yet a vars card is drawn (v0 drew none)")
	}
	want := []string{
		"ingress proxy stack:" + w.shop,
		"source connector:" + w.conn + " stack:" + w.shop,
	}
	if got := edges(v); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("org edges = %v, want %v", got, want)
	}
}

func TestCanvasVarCards(t *testing.T) {
	t.Parallel()
	w := seedWorld(t)
	ctx := context.Background()
	set := func(s service.ParamScope, coll, name, kind string) {
		t.Helper()
		if _, err := w.e.Orch.SetParams(ctx, s, []service.ParamEntry{{Collection: coll, Name: name, Kind: kind, Value: "v"}}); err != nil {
			t.Fatal(err)
		}
	}
	org := service.ParamScope{Kind: "org", ID: w.acme}
	set(org, "beta", "k", "param")
	set(org, "beta", "pw", "secret")
	set(org, "alpha", "k", "param")
	set(service.ParamScope{Kind: "env", ID: w.dev}, "zeta", "x", "param")
	set(service.ParamScope{Kind: "env", ID: w.dev}, "worker", "n", "param")
	rd := tileRow(w.shop, w.dev, "reader", "image", func(t *store.Tile) {
		t.EnvJSON = `{"K":"${{ org.params.beta.k }}"}`
	})
	if err := w.e.Store.Tiles.Create(ctx, rd); err != nil {
		t.Fatal(err)
	}
	check := func(s service.CanvasScope, cards []string, shared string, from ...string) {
		t.Helper()
		v, err := w.e.Orch.Canvas(ctx, s, service.ShowAll)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, n := range v.Nodes {
			if n.Kind == "vars" {
				got = append(got, n.ID+"|"+n.Name+"|"+n.Detail)
			}
		}
		if g, want := strings.Join(got, ";"), strings.Join(cards, ";"); g != want {
			t.Errorf("%v var cards = %s, want %s", s.Kind, g, want)
		}
		var sh []string
		for _, e := range edges(v) {
			if strings.HasPrefix(e, "shared vars:") {
				sh = append(sh, e)
			}
		}
		if g, want := strings.Join(sh, ";"), shared; g != want {
			t.Errorf("%v shared edges = %s, want %s", s.Kind, g, want)
		}
	}
	check(
		service.CanvasScope{Kind: service.CanvasOrg, ID: w.acme},
		[]string{"vars:alpha|alpha|1 variable", "vars:beta|beta|2 variables · 1 secret"},
		"shared vars:beta stack:"+w.shop,
	)
	check(
		service.CanvasScope{Kind: service.CanvasEnv, ID: w.dev},
		[]string{"vars:app|app|2 variables · 1 secret", "vars:worker|worker|1 variable", "vars:zeta|zeta|1 variable"},
		"shared vars:app "+w.api+";shared vars:worker "+w.worker,
	)
}

func TestCanvasStack(t *testing.T) {
	t.Parallel()
	w := seedWorld(t)
	v, err := w.e.Orch.Canvas(
		context.Background(),
		service.CanvasScope{Kind: service.CanvasStack, ID: w.shop},
		service.ShowAll,
	)
	if err != nil {
		t.Fatal(err)
	}
	ns := nodes(v)
	if d := ns["env:"+w.dev]; d.Color != "#0a0" || d.Status != "failed" || d.Slug != "dev" {
		t.Errorf("dev = %+v", d)
	}
	if p := ns["env:"+w.prod]; p.Status != "" || p.Detail != "0 tiles" {
		t.Errorf("prod has no tiles, status = %q, detail = %q", p.Status, p.Detail)
	}
	if _, ok := ns["vars"]; ok {
		t.Error("stack canvas draws a vars card; stack has no params scope")
	}
	if got, want := strings.Join(edges(v), "|"), "ingress proxy env:"+w.dev; got != want {
		t.Errorf("stack edges = %v, want the proxy -> dev only (prod has no domain)", got)
	}
	if len(v.Compare) != 2 || v.Compare[0].Release != 2 || v.Compare[1].Release != 1 || !v.Compare[1].Behind ||
		v.Compare[0].Behind {
		t.Errorf("compare = %+v, want dev #2 then prod #1, prod behind dev", v.Compare)
	}
}

func TestCanvasEnv(t *testing.T) {
	t.Parallel()
	w := seedWorld(t)
	ctx := context.Background()
	s := service.CanvasScope{Kind: service.CanvasEnv, ID: w.dev}
	v, err := w.e.Orch.Canvas(ctx, s, service.ShowAll)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Compare) != 2 || v.Compare[0].Slug != "dev" || v.Compare[1].Slug != "prod" {
		t.Errorf("compare = %+v, want the pill here too: dev then prod", v.Compare)
	}
	// Env node ids are row ids (the Traffic verb's lane ends); name them back.
	name := strings.NewReplacer(w.api, "api", w.worker, "worker", w.web, "web", w.pg, "pg", w.slice, "main",
		w.vols["uploads"], "uploads", w.vols["old"], "old")
	named := strings.Fields(name.Replace(ids(v)))
	sort.Strings(named)
	if got, want := strings.Join(named, " "), "api main old pg proxy server vars:app web worker"; got != want {
		t.Fatalf("env cards = %s\nwant       %s (a slice tile is its own card)", got, want)
	}
	want := []string{
		"ingress proxy api",
		"port server web",
		"ref api main",
		"ref api worker",
		"shared main pg",
		"shared vars:app api",
		"startup web api",
	}
	got := edges(v)
	for i := range got {
		got[i] = name.Replace(got[i])
	}
	sort.Strings(got)
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("env edges =\n%v\nwant\n%v (api->worker startup is covered by the ref)", got, want)
	}
	ns := nodes(v)
	api := ns[w.api]
	if api.Status != "failed" || len(api.Domains) != 1 || len(api.Subs) != 1 || api.Subs[0].ID != w.vols["uploads"] ||
		api.H != 124 || api.Detail != "api" {
		t.Errorf("api = %+v", api)
	}
	if sl := ns[w.slice]; len(sl.Subs) != 0 || sl.Detail != "database on pg" || sl.Consumers != 1 {
		t.Errorf("slice = %+v, want its noun and target, one consumer, no sub-tile", sl)
	}
	if p := ns["proxy"]; !p.System || !v.Walled || p.X+p.W > v.Divider || p.Status != "running" {
		t.Errorf("proxy = %+v divider %d, want a system card behind the wall", p, v.Divider)
	}
	for _, n := range v.Nodes {
		if !n.System && n.X < v.Divider {
			t.Errorf("%s at x %d, inside the system column (divider %d)", n.ID, n.X, v.Divider)
		}
		// v0's layout snaps Y only: its columns stand at -280, 80, 380 ...
		if n.Y%22 != 0 {
			t.Errorf("%s at %d,%d, Y off the 22 px grid", n.ID, n.X, n.Y)
		}
	}
	// worker is api's satellite: which side of api it lands on depends on
	// id order (v0 cycles satellites around their host), but it is wired,
	// so it sits above the row of loners (the detached volume old)
	wk := ns[w.worker]
	old := ns[w.vols["old"]]
	if wk.Y >= old.Y {
		t.Errorf("worker (y %d) parked with the loners (old at y %d), though api uses it", wk.Y, old.Y)
	}
	// no schedule yet: the detached card and the mounted sub-tile both say so
	if !old.NoBackup || old.Orphan {
		t.Errorf("old: NoBackup %v Orphan %v, want a live volume with no backup", old.NoBackup, old.Orphan)
	}
	var rows []string // a share row names its folder
	for _, sub := range ns[w.web].Subs {
		rows = append(rows, sub.Kind+" "+sub.Name+" "+sub.Detail)
	}
	if got := strings.Join(rows, "|"); got != "share media/movies /m" {
		t.Errorf("web sub rows = %q, want the share only: ports are text on the card", got)
	}
	// a published port is text on the tile and an edge from the server card
	if p := ns[w.web].Ports; len(p) != 1 || p[0].Name != "8443/tcp" || p[0].To != 8080 {
		t.Errorf("web ports = %+v", p)
	}
	if sv := ns["server"]; !sv.System || sv.Name == "" || sv.Detail == "" {
		t.Errorf("server = %+v, want a system card named for the node", sv)
	}
	for _, sub := range ns[w.api].Subs {
		if sub.Kind == "volume" && !sub.NoBackup {
			t.Errorf("api's volume %s lacks NoBackup", sub.Name)
		}
	}

	// The query params: no system column, no startup edges.
	v2, err := w.e.Orch.Canvas(ctx, s, service.GraphShow{Refs: true, Traffic: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := nodes(v2)["proxy"]; ok || v2.Walled {
		t.Errorf("system off: proxy still drawn, walled %v", v2.Walled)
	}
	for _, e := range edges(v2) {
		if strings.HasPrefix(e, "startup") || strings.HasPrefix(e, "ingress") {
			t.Errorf("edge %s survived the filter", e)
		}
	}
}

// A slice cut from another env's instance draws a ghost of it; one that
// resolves nowhere draws no shared edge.
func TestCanvasSliceGhost(t *testing.T) {
	t.Parallel()
	w := seedWorld(t)
	ctx := context.Background()
	if _, err := w.e.Orch.SetOperatedAllow(ctx, w.pg, []string{"acme:shop:*", "acme:other:*"}); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range []struct{ slug, from string }{
		{"s0", "shop:dev:pg"},
		{"s1", "shop:dev:nope"},
	} {
		sl := tileRow(w.shop, w.prod, c.slug, "slice", func(t *store.Tile) {
			t.ImageRef = ""
			t.ProvisionFrom = &c.from
		})
		if err := w.e.Store.Tiles.Create(ctx, sl); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, sl.ID)
	}
	v, err := w.e.Orch.Canvas(ctx, service.CanvasScope{Kind: service.CanvasEnv, ID: w.prod}, service.ShowAll)
	if err != nil {
		t.Fatal(err)
	}
	ns := nodes(v)
	if g := ns[w.pg]; g.Kind != "ref" || g.Name != "dev:pg" {
		t.Errorf("ghost = %+v, want the ref card dev:pg", g)
	}
	if ns[ids[0]].Detail != "database on dev:pg" || ns[ids[1]].Detail != "unresolved" {
		t.Errorf("slices = %q, %q", ns[ids[0]].Detail, ns[ids[1]].Detail)
	}
	got := strings.Join(edges(v), "|")
	if !strings.Contains(got, "shared "+ids[0]+" "+w.pg) || strings.Contains(got, "shared "+ids[1]) {
		t.Errorf("edges = %s, want one shared edge, s0 to the ghost", got)
	}

	// from another stack the path is whole
	other, err := w.e.Orch.CreateStack(ctx, w.acme, "other", "")
	if err != nil {
		t.Fatal(err)
	}
	en, err := w.e.Orch.CreateEnv(ctx, other.ID, "dev", service.EnvSpec{Type: "static", FromKind: "branch", FromBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	from := "shop:dev:pg"
	sl := tileRow(other.ID, en.ID, "s2", "slice", func(t *store.Tile) {
		t.ImageRef = ""
		t.ProvisionFrom = &from
	})
	if err := w.e.Store.Tiles.Create(ctx, sl); err != nil {
		t.Fatal(err)
	}
	v, err = w.e.Orch.Canvas(ctx, service.CanvasScope{Kind: service.CanvasEnv, ID: en.ID}, service.ShowAll)
	if err != nil {
		t.Fatal(err)
	}
	ns = nodes(v)
	if ns[sl.ID].Detail != "database on shop:dev:pg" || ns[w.pg].Name != "shop:dev:pg" {
		t.Errorf("other stack = %q, ghost %q", ns[sl.ID].Detail, ns[w.pg].Name)
	}
}

func TestCanvasPositions(t *testing.T) {
	t.Parallel()
	w := seedWorld(t)
	ctx := context.Background()
	orch := w.e.Orch
	s := service.CanvasScope{Kind: service.CanvasEnv, ID: w.dev}
	before, err := orch.Canvas(ctx, s, service.ShowAll)
	if err != nil {
		t.Fatal(err)
	}
	if err := orch.SetPosition(ctx, s, w.web, service.Point{X: 1100, Y: 880}); err != nil {
		t.Fatal(err)
	}
	after, err := orch.Canvas(ctx, s, service.ShowAll)
	if err != nil {
		t.Fatal(err)
	}
	b, a := nodes(before), nodes(after)
	for id, n := range a {
		switch {
		case id == w.web && (n.X != 1100 || n.Y != 880 || !n.Saved):
			t.Errorf("web = %d,%d saved %v, want the drop", n.X, n.Y, n.Saved)
		case id != w.web && (n.X != b[id].X || n.Y != b[id].Y):
			t.Errorf("%s jumped from %d,%d to %d,%d: the first drop saves every card", id, b[id].X, b[id].Y, n.X, n.Y)
		case id != w.web && !n.Saved:
			t.Errorf("%s not saved by the first drop", id)
		}
	}
	if err := orch.SetPosition(ctx, s, "nope", service.Point{X: 1, Y: 1}); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("nope: %v, want not found", err)
	}
	// the Variables card moves like a tile card
	if err := orch.SetPosition(ctx, s, "vars:app", service.Point{X: 1, Y: 1}); err != nil {
		t.Errorf("vars:app: %v", err)
	}
	// Another canvas keeps its own rows; reset forgets only this one.
	if err := orch.SetPosition(
		ctx,
		service.CanvasScope{Kind: service.CanvasStack, ID: w.shop},
		"env:"+w.dev,
		service.Point{X: 0, Y: 0},
	); err != nil {
		t.Fatal(err)
	}
	if err := orch.ResetPositions(ctx, s); err != nil {
		t.Fatal(err)
	}
	again, _ := orch.Canvas(ctx, s, service.ShowAll)
	if n := nodes(again)[w.web]; n.Saved || n.X != b[w.web].X {
		t.Errorf("after reset web = %+v, want arranged again", n)
	}
	st, _ := orch.Canvas(ctx, service.CanvasScope{Kind: service.CanvasStack, ID: w.shop}, service.ShowAll)
	if !nodes(st)["env:"+w.dev].Saved {
		t.Error("reset of dev forgot the stack canvas's rows")
	}
}

func TestCanvasAnnotations(t *testing.T) {
	t.Parallel()
	w := seedWorld(t)
	ctx := context.Background()
	orch := w.e.Orch
	s := service.CanvasScope{Kind: service.CanvasOrg, ID: w.acme}
	other := service.CanvasScope{Kind: service.CanvasOrg, ID: w.beta}
	n, _, err := orch.SetAnnotation(ctx, s, service.Annotation{
		Kind: "note",
		Text: "hello",
		X:    10,
		Y:    20,
		W:    160,
		H:    60,
	})
	if err != nil || n.ID == "" {
		t.Fatalf("create note: %+v %v", n, err)
	}
	if _, _, err := orch.SetAnnotation(ctx, s, service.Annotation{Kind: "box", W: 10, H: 10}); err == nil {
		t.Error("a 10x10 box was accepted")
	}
	if err := orch.SetPosition(ctx, s, "note:"+n.ID, service.Point{X: 300, Y: 400}); err != nil {
		t.Fatal(err)
	}
	if err := orch.SetPosition(ctx, other, "note:"+n.ID, service.Point{X: 1, Y: 1}); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("moving acme's note from beta's canvas: %v, want not found", err)
	}
	v, _ := orch.Canvas(ctx, s, service.ShowAll)
	if len(v.Notes) != 1 || v.Notes[0].X != 300 || v.Notes[0].Text != "hello" {
		t.Errorf("notes = %+v", v.Notes)
	}
	n.Text = "  "
	if _, deleted, err := orch.SetAnnotation(ctx, s, n); err != nil || !deleted {
		t.Errorf("emptied note: deleted %v, %v", deleted, err)
	}
	if as, _ := orch.Annotations(ctx, s); len(as) != 0 {
		t.Errorf("annotations left = %+v", as)
	}
	if err := orch.DeleteAnnotation(ctx, s, n.ID); err != nil {
		t.Errorf("deleting a gone note: %v", err)
	}
}

// A tile card carries its cron's next tick and image watch's newer digest.
func TestCanvasEnvFooterFacts(t *testing.T) {
	t.Parallel()
	e := servicetest.New(t)
	ctx := context.Background()
	tl := e.Tile(t, e.Org(t, "acme"))
	cron := tileRow(tl.Stack, tl.Env, "nightly", "cron", func(t *store.Tile) { t.Schedule = "0 3 * * *" })
	if err := e.Store.Tiles.Create(ctx, cron); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := e.Store.Images.Create(ctx, store.Image{
		ID:         uuid.NewString(),
		Ref:        "nginx:1",
		LastDigest: "sha256:b",
		CheckedAt:  &now,
		CreatedAt:  now,
	}); err != nil {
		t.Fatal(err)
	}
	// What runs is the env's release pin, not the images row (DECIDE 140).
	rid := uuid.NewString()
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(e.Store.Releases.Create(ctx, store.Release{
		ID:        rid,
		StackID:   tl.Stack,
		Number:    1,
		CreatedAt: now,
	}))
	must(e.Store.ReleaseTiles.Create(ctx, store.ReleaseTile{
		ID:        uuid.NewString(),
		ReleaseID: rid,
		Slug:      "api",
		Repo:      "nginx:1",
		Digest:    "sha256:a",
	}))
	env, err := e.Store.Environments.Get(ctx, tl.Env)
	must(err)
	env.ReleaseID = &rid
	must(e.Store.Environments.Update(ctx, env))
	v, err := e.Orch.Canvas(ctx, service.CanvasScope{Kind: service.CanvasEnv, ID: tl.Env}, service.ShowAll)
	must(err)
	ns := nodes(v)
	if api := ns[tl.ID]; !api.NewVersion || api.NextRun != nil {
		t.Errorf("api = %+v, want a new version and no next run", api)
	}
	if c := ns[cron.ID]; c.NextRun == nil || !c.NextRun.After(now) || c.NextRun.Hour() != 3 {
		t.Errorf("cron next run = %v", c.NextRun)
	}
}

// The first drop saves every card where the canvas drew it, although the
// canvas read status (replica sub-tiles) and the drop builds without it.
func TestCanvasFirstDropKeepsStatusLayout(t *testing.T) {
	t.Parallel()
	w := seedWorld(t)
	ctx := context.Background()
	orch := w.e.Orch
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	qa, err := orch.CreateEnv(
		ctx,
		w.shop,
		"qa",
		service.EnvSpec{Type: "static", FromKind: "branch", FromBranch: "main"},
	)
	must(err)
	// Fixed ids: app's satellites attach in id order, and the third sits
	// under app at app's height, the one place replicas could count.
	id := func(n int) string { return fmt.Sprintf("00000000-0000-0000-0000-%012d", n) }
	app := tileRow(w.shop, qa.ID, "app", "image", func(t *store.Tile) {
		t.ID = id(1)
		t.EnvJSON = `{"A":"${{ tile.a.url }}","B":"${{ tile.b.url }}","C":"${{ tile.c.url }}"}`
	})
	must(w.e.Store.Tiles.Create(ctx, app))
	for n, slug := range []string{"a", "b", "c"} {
		must(w.e.Store.Tiles.Create(ctx, tileRow(w.shop, qa.ID, slug, "image", func(t *store.Tile) {
			t.ID = id(n + 2)
		})))
	}
	for i := range 3 {
		w.e.Docker.Containers = append(w.e.Docker.Containers, docker.Container{
			ID:    fmt.Sprintf("c%d", i),
			Name:  fmt.Sprintf("app-%d", i),
			State: "running",
			Labels: map[string]string{
				"stackr.tile": app.ID,
				"stackr.role": "replica",
			},
		})
	}
	s := service.CanvasScope{Kind: service.CanvasEnv, ID: qa.ID}
	before, err := orch.Canvas(ctx, s, service.ShowAll)
	must(err)
	replicas := 0
	for _, sub := range nodes(before)[app.ID].Subs {
		if sub.Kind == "replica" {
			replicas++
		}
	}
	if replicas == 0 {
		t.Fatalf("app subs = %+v, want replica strips from the status read", nodes(before)[app.ID].Subs)
	}
	must(orch.SetPosition(ctx, s, id(2), service.Point{X: 1100, Y: 880}))
	after, err := orch.Canvas(ctx, s, service.ShowAll)
	must(err)
	b := nodes(before)
	for nid, n := range nodes(after) {
		if nid != id(2) && (n.X != b[nid].X || n.Y != b[nid].Y) {
			t.Errorf(
				"%s jumped from %d,%d to %d,%d: the drop saved a different layout",
				nid, b[nid].X, b[nid].Y, n.X, n.Y,
			)
		}
	}
}

// A failed push does not hide a worse roll-up word on the stack card.
func TestCanvasStackPushFailKeepsWorse(t *testing.T) {
	t.Parallel()
	w := seedWorld(t)
	fin := time.Now()
	if err := w.e.Store.Jobs.Create(context.Background(), store.Job{
		ID: uuid.NewString(), Kind: "push", State: "failed", Error: "denied", Payload: "{}",
		LockSet: store.StringList{"push:" + w.shop, "push:" + w.shop + ":acme/shop@main"}, CreatedAt: fin, FinishedAt: &fin,
	}); err != nil {
		t.Fatal(err)
	}
	v, err := w.e.Orch.Canvas(context.Background(), service.CanvasScope{Kind: service.CanvasOrg, ID: w.acme}, service.ShowAll)
	if err != nil {
		t.Fatal(err)
	}
	if st := nodes(v)["stack:"+w.shop]; st.Status != "failed" {
		t.Errorf("stack status = %q, want failed kept over pushfailed", st.Status)
	}
}

// An env off the ladder (a PR env) is promoted to by nothing: it is never
// behind, so nothing waits for it.
func TestCanvasPREnvNeverBehind(t *testing.T) {
	t.Parallel()
	w := seedWorld(t)
	ctx := context.Background()
	pr := uuid.NewString()
	if err := w.e.Store.Environments.Create(ctx, store.Environment{
		ID: pr, StackID: w.shop, Name: "pr-7", Slug: "pr-7", Type: "ephemeral", FromKind: "branch", Settings: "{}", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := w.e.Orch.WaitingRelease(ctx, w.shop, pr); ok {
		t.Error("a PR env has a release waiting for it")
	}
	if _, ok := w.e.Orch.WaitingRelease(ctx, w.shop, w.prod); !ok {
		t.Error("the ladder's prod rung lost its waiting release")
	}
}

// A slice in one stack cut from an operated tile of another gives the org
// chart one reference arrow between the two stacks, however many slices; a
// stack with no slice across has none.
func TestCanvasOrgStackRef(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := servicetest.New(t)
	org := env.Org(t, "acme")
	infra := env.Tile(t, org) // stack "shop", env dev
	media := env.Stack(t, org, "media")
	env.Stack(t, org, "auth")
	o := env.Orch
	if _, err := o.CreateOperatedTile(ctx, service.Tile{EnvironmentID: infra.Env, Name: "pg"}, "postgres", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := o.SetOperatedAllow(ctx, mustOperated(t, o, infra.Env), []string{"acme:*"}); err != nil {
		t.Fatal(err)
	}
	refs := func() []string {
		v, err := o.Canvas(ctx, service.CanvasScope{Kind: service.CanvasOrg, ID: org}, service.ShowAll)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range v.Edges {
			if e.Kind == "ref" {
				out = append(out, e.From+">"+e.To)
			}
		}
		return out
	}
	if got := refs(); len(got) != 0 {
		t.Fatalf("no slice yet, refs = %v", got)
	}
	for _, n := range []string{"db", "db2"} {
		if _, err := o.CreateSliceTile(ctx, media.Env, n, "shop:dev:pg", "", nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := refs(); len(got) != 1 || got[0] != "stack:"+media.Stack+">stack:"+infra.Stack {
		t.Errorf("refs = %v, want one media to shop", got)
	}
}

func mustOperated(t *testing.T, o *service.Orchestrator, envID string) string {
	t.Helper()
	ms, err := o.OperatedInstances(context.Background(), envID)
	if err != nil || len(ms) != 1 {
		t.Fatalf("operated = %v, %v", ms, err)
	}
	return ms[0].TileID
}

// A one-replica tile whose deploy runs holds two containers: the oldest is
// "old" (never red), the newest "new", neither is "replica 2". Once the
// deploy is over the extra is a replica again.
func TestCanvasDeployOverlapGenerations(t *testing.T) {
	t.Parallel()
	w := seedWorld(t)
	ctx := context.Background()
	tl := tileRow(w.shop, w.dev, "blue", "image", nil)
	if err := w.e.Store.Tiles.Create(ctx, tl); err != nil {
		t.Fatal(err)
	}
	for i, created := range []int64{20, 10} { // newest listed first: order must not matter
		w.e.Docker.Containers = append(w.e.Docker.Containers, docker.Container{
			ID: fmt.Sprintf("g%d", i), Name: fmt.Sprintf("blue-%d", i), State: "running", Created: created,
			Labels: map[string]string{"stackr.tile": tl.ID, "stackr.role": "replica"},
		})
	}
	jb := store.Job{ID: uuid.NewString(), Kind: "deploy", State: "running", LockSet: store.StringList{tl.ID}, Payload: "{}", CreatedAt: time.Now()}
	if err := w.e.Store.Jobs.Create(ctx, jb); err != nil {
		t.Fatal(err)
	}
	names := func() map[string]string {
		v, err := w.e.Orch.Canvas(ctx, service.CanvasScope{Kind: service.CanvasEnv, ID: w.dev}, service.ShowAll)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, s := range nodes(v)[tl.ID].Subs {
			out[s.Name] = s.Status
		}
		return out
	}
	got := names()
	if len(got) != 2 || got["old"] != "old" || got["new"] != "running" {
		t.Errorf("mid-deploy subs = %v, want old (neutral) and new", got)
	}
	st, err := w.e.Orch.TileStatus(ctx, tl.ID)
	if err != nil || st.Generation["g1"] != "old" || st.Generation["g0"] != "new" || st.Replicas[0].ID != "g1" {
		t.Errorf("drawer status = %+v, %v, want g1 old and g0 new, oldest first", st.Generation, err)
	}
	now := time.Now()
	jb.State, jb.FinishedAt = "done", &now
	if err := w.e.Store.Jobs.Update(ctx, jb); err != nil {
		t.Fatal(err)
	}
	if got := names(); len(got) != 1 || got["replica 2"] == "" {
		t.Errorf("after the deploy subs = %v, want replica 2 only", got)
	}
}
