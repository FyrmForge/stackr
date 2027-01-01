package env_test

import (
	"context"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/ui/dialog"
	"github.com/FyrmForge/stackr/internal/web/handler/env"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// The create dialog round-trips: the form, a refusal marking its field
// (422, the form again), then a tile the env lists and a redirect to its
// drawer.
func TestCreateTileRoundTrip(t *testing.T) {
	s := webtest.New(t)
	rec := s.Do(t, "GET", "/acme/shop/dev/-/new-tile?source=cron&name=nightly", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `name="schedule"`) ||
		!strings.Contains(rec.Body.String(), `value="nightly"`) {
		t.Fatalf("form = %d\n%s", rec.Code, rec.Body)
	}
	rec = s.Do(t, "POST", "/acme/shop/dev/-/new-tile", url.Values{
		"source":    {"cron"},
		"name":      {"nightly"},
		"image_ref": {"busybox:1"},
		"schedule":  {"not cron"},
	})
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), `id="create-tile"`) ||
		!strings.Contains(rec.Body.String(), `id="error-schedule"`) {
		t.Fatalf("bad schedule = %d\n%s", rec.Code, rec.Body)
	}
	// a bad image is the Image field's, without the service's key
	rec = s.Do(t, "POST", "/acme/shop/dev/-/new-tile", url.Values{"source": {"image"}, "name": {"web2"}, "image_ref": {"Bad Image!!"}})
	if body := rec.Body.String(); rec.Code != 422 || !strings.Contains(body, `aria-describedby="error-image_ref"`) || strings.Contains(body, "image: ") {
		t.Errorf("bad image = %d\n%s", rec.Code, body)
	}
	rec = s.Do(t, "POST", "/acme/shop/dev/-/new-tile", url.Values{
		"source":    {"cron"},
		"name":      {"nightly"},
		"image_ref": {"busybox:1"},
		"schedule":  {"0 3 * * *"},
		"command":   {"echo hi"},
	})
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("HX-Redirect"), "/acme/shop/dev?drawer=") {
		t.Fatalf("create = %d %q\n%s", rec.Code, rec.Header().Get("HX-Redirect"), rec.Body)
	}
	ts, err := s.Orch.Tiles(context.Background(), s.Tile.Env)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, x := range ts {
		got = append(got, x.Name+":"+x.Kind+":"+x.Schedule+":"+x.Command)
	}
	if !strings.Contains(strings.Join(got, " "), "nightly:cron:0 3 * * *:echo hi") {
		t.Errorf("tiles after create = %v", got)
	}
}

// The volume drawer lists what backs it up; the proxy drawer the env's
// routes.
func TestVolumeAndProxyDrawers(t *testing.T) {
	s := webtest.New(t)
	v, err := s.Orch.DeclareVolume(context.Background(), service.VolumeScope{Kind: "env", ID: s.Tile.Env}, "uploads")
	if err != nil {
		t.Fatal(err)
	}
	rec := s.Do(t, "GET", "/acme/shop/dev/-/volumes/"+v.ID+"?tab=backups", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "local disk") ||
		!strings.Contains(rec.Body.String(), "/-/volumes/"+v.ID+"/backup") {
		t.Errorf("volume drawer = %d\n%s", rec.Code, rec.Body)
	}
	rec = s.Do(t, "POST", "/acme/shop/dev/-/volumes/"+v.ID+"/backup", url.Values{"method": {"volume"}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "backup queued") ||
		!strings.Contains(rec.Body.String(), "?tab=backups&amp;poll=4") {
		t.Errorf("backup now = %d\n%s", rec.Code, rec.Body)
	}
	for tab, want := range map[string]string{
		"overview": "stackr-vol-" + v.ID,
		"settings": "Delete volume",
	} {
		rec = s.Do(t, "GET", "/acme/shop/dev/-/volumes/"+v.ID+"?tab="+tab, nil)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("volume %s = %d, want %q\n%s", tab, rec.Code, want, rec.Body)
		}
	}
	rec = s.Do(t, "GET", "/acme/shop/dev/-/proxy?tab=routes", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "No tile in this env has a domain.") {
		t.Errorf("proxy drawer = %d\n%s", rec.Code, rec.Body)
	}
}

// A route shows its certificate state, and Check again now probes that host.
func TestProxyCertState(t *testing.T) {
	s := webtest.New(t)
	if _, err := s.Orch.AttachDomain(context.Background(), s.Tile.ID, service.DomainSpec{Host: "shop.acme.dev"}); err != nil {
		t.Fatal(err)
	}
	rec := s.Do(t, "GET", "/acme/shop/dev/-/proxy", nil)
	if !strings.Contains(rec.Body.String(), "ertificate") || !strings.Contains(rec.Body.String(), "/-/proxy/recheck?tile=") {
		t.Fatalf("proxy drawer = %d\n%s", rec.Code, rec.Body)
	}
	rec = s.Do(t, "POST", "/acme/shop/dev/-/proxy/recheck?tile="+s.Tile.ID+"&host=shop.acme.dev", nil)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "not checked yet") {
		t.Errorf("recheck = %d\n%s", rec.Code, rec.Body)
	}
	if rec = s.Do(t, "POST", "/acme/shop/dev/-/proxy/recheck?tile="+s.Tile.ID+"&host=other.dev", nil); rec.Code != 404 {
		t.Errorf("recheck of a foreign host = %d", rec.Code)
	}
}

// The instance drawer draws v0's four tabs; Settings is the allow list
// and the env pairs, the add input pre-filled with the org.
func TestInstanceDrawer(t *testing.T) {
	s := webtest.New(t)
	pg := operated(t, s)
	d := "/acme/shop/dev/-/instances/" + pg.Slug
	for tab, want := range map[string]string{
		"slices":   "No slice tile has been provisioned here yet.",
		"logs":     "No container is running yet.",
		"backups":  "has no volume yet",
		"settings": `name="add" value="acme:"`,
	} {
		rec := s.Do(t, "GET", d+"?tab="+tab, nil)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s = %d, want %q\n%s", tab, rec.Code, want, rec.Body)
		}
	}
}

// The point-in-time panel, its poll and the Database tab go by what the
// engine offers: postgres has them, s3 has neither.
func TestInstanceDrawerByEngine(t *testing.T) {
	s := webtest.New(t)
	operated(t, s)
	if _, err := s.Orch.CreateOperatedTile(context.Background(), service.Tile{EnvironmentID: s.Tile.Env, Name: "files"}, "s3", 0); err != nil {
		t.Fatal(err)
	}
	get := func(path string) string {
		return s.Do(t, "GET", "/acme/shop/dev/-/instances/"+path, nil).Body.String()
	}
	for tile, has := range map[string]bool{"pg": true, "files": false} {
		body := get(tile + "?tab=backups")
		if !strings.Contains(body, `id="tab-backups"`) {
			t.Fatalf("%s: no backups tab\n%s", tile, body)
		}
		for _, w := range []string{`id="pitr"`, `hx-select="#pitr"`} {
			if strings.Contains(body, w) != has {
				t.Errorf("%s: %s drawn = %v, want %v", tile, w, !has, has)
			}
		}
		if got := strings.Contains(get(tile+"?tab=database"), "tab=database"); got != has {
			t.Errorf("%s: database tab = %v, want %v", tile, got, has)
		}
	}
}

// The new-tile dialog lists the engines, the version pick and the dump only
// for an engine that takes them.
func TestNewTileEngines(t *testing.T) {
	s := webtest.New(t)
	get := func(q string) string {
		return s.Do(t, "GET", "/acme/shop/dev/-/new-tile?what=database&"+q, nil).Body.String()
	}
	body := get("step=2")
	for _, w := range []string{`value="postgres" selected`, `value="s3"`, `name="major"`} {
		if !strings.Contains(body, w) {
			t.Errorf("default dialog lacks %q\n%s", w, body)
		}
	}
	if body = get("step=2&engine=s3"); !strings.Contains(body, `value="s3" selected`) || strings.Contains(body, `<select id="major"`) {
		t.Errorf("s3 source step\n%s", body)
	}
	if body = get("step=2&engine=bogus"); !strings.Contains(body, `value="postgres" selected`) || !strings.Contains(body, `<select id="major"`) {
		t.Errorf("an unknown engine draws as the default\n%s", body)
	}
	post := func(f url.Values) (int, string) {
		f.Set("what", "database")
		f.Set("engine", "bogus")
		rec := s.Do(t, "POST", "/acme/shop/dev/-/new-tile", f)
		return rec.Code, rec.Body.String()
	}
	if _, body = post(url.Values{"to": {"2"}}); !strings.Contains(body, `value="postgres" selected`) || !strings.Contains(body, `<select id="major"`) {
		t.Errorf("an unknown engine redraws as the default\n%s", body)
	}
	if !strings.Contains(get("step=3&engine=bogus"), `value="bogus"`) {
		t.Error("the review must still send the submitted engine")
	}
	if code, _ := post(url.Values{"name": {"db"}}); code != 422 {
		t.Errorf("create of an unknown engine = %d, want 422", code)
	}
	if !strings.Contains(get("step=3"), `name="dump"`) || strings.Contains(get("step=3&engine=s3"), `name="dump"`) {
		t.Error("the dump field goes with postgres only")
	}
}

// What an imported engine wants known shows where a slice is added: under the
// picked engine, and named in the slice form, where the instance is only typed.
func TestNewTileEngineNote(t *testing.T) {
	render := func(v dialog.CreateTileView) string {
		v.Step, v.Engines = 2, []string{"postgres", "kv"}
		v.EngineLabels, v.EngineNotes = map[string]string{"kv": "KV"}, map[string]string{"kv": "Channels are shared."}
		var b strings.Builder
		if err := dialog.CreateTile(v).Render(context.Background(), &b); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	if got := render(dialog.CreateTileView{What: "slice"}); !strings.Contains(got, "KV: Channels are shared.") {
		t.Errorf("slice form\n%s", got)
	}
	if got := render(dialog.CreateTileView{What: "database", Picked: "kv"}); !strings.Contains(got, "Channels are shared.") {
		t.Errorf("kv picked\n%s", got)
	}
	if got := render(dialog.CreateTileView{What: "database", Picked: "postgres"}); strings.Contains(got, "Channels are shared.") {
		t.Errorf("postgres picked\n%s", got)
	}
}

// A bucket slice's drawer: the versions and limits row posts as one group,
// a bad value comes back in the row (422), a restore needs a past time.
func TestSliceBucketDrawer(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	if _, err := s.Orch.CreateOperatedTile(ctx, service.Tile{EnvironmentID: s.Tile.Env, Name: "files"}, "s3", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Orch.CreateSliceTile(ctx, s.Tile.Env, "media", "shop:dev:files", "", nil); err != nil {
		t.Fatal(err)
	}
	d := "/acme/shop/dev/-/slices/media"
	body := s.Do(t, "GET", d+"?tab=settings", nil).Body.String()
	for _, w := range []string{`data-acc="bucket"`, `name="version_days"`, `name="quota_gb"`, `name="cors"`} {
		if !strings.Contains(body, w) {
			t.Errorf("bucket settings lack %q", w)
		}
	}
	rec := s.Do(t, "POST", d+"/bucket", url.Values{"version_days": {"-3"}, "open": {"bucket"}})
	if rec.Code != 422 {
		t.Errorf("negative days = %d, want 422", rec.Code)
	}
	rec = s.Do(t, "POST", d+"/bucket", url.Values{"version_days": {"30"}, "quota_gb": {"5"}, "cors": {"https://a.example.com, https://b.example.com"}, "open": {"bucket"}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `value="30"`) || !strings.Contains(rec.Body.String(), `value="https://a.example.com, https://b.example.com"`) {
		t.Errorf("save = %d\n%s", rec.Code, rec.Body)
	}
	rec = s.Do(t, "POST", d+"/restore", url.Values{"at": {"2999-01-01T00:00"}})
	if rec.Code != 422 {
		t.Errorf("restore to the future = %d, want 422", rec.Code)
	}
}

func operated(t *testing.T, s *webtest.Site) service.Tile {
	t.Helper()
	pg, err := s.Orch.CreateOperatedTile(context.Background(), service.Tile{EnvironmentID: s.Tile.Env, Name: "pg"}, "postgres", 0)
	if err != nil {
		t.Fatal(err)
	}
	return pg
}

// The allow form posts the whole list; a bad pattern comes back under the
// form with what was typed (422); a member is refused the route (403).
func TestOperatedAllow(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	pg := operated(t, s)
	d := "/acme/shop/dev/-/instances/pg/allow"
	allow := func() []string {
		m, _, err := s.Orch.InstanceSlices(ctx, pg.ID)
		if err != nil {
			t.Fatal(err)
		}
		return m.Allow
	}
	rec := s.Do(t, "POST", d, url.Values{
		"allow": {"acme:web:*"},
		"add":   {"acme:shop:*"},
	})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `name="allow" value="acme:shop:*"`) ||
		strings.Join(allow(), " ") != "acme:web:* acme:shop:*" {
		t.Fatalf("add = %d %v\n%s", rec.Code, allow(), rec.Body)
	}
	rec = s.Do(t, "POST", d, url.Values{
		"allow": {"acme:web:*", "acme:shop:*"},
		"add":   {"acme:x:y"},
	})
	body := rec.Body.String()
	if rec.Code != 422 || !strings.Contains(body, "Use four parts, org:stack:env:tile, or end with *.") ||
		!strings.Contains(body, `name="add" value="acme:x:y"`) || len(allow()) != 2 {
		t.Errorf("bad pattern = %d %v\n%s", rec.Code, allow(), body)
	}
	rec = s.Do(t, "POST", d, url.Values{"allow": {"acme:shop:*"}})
	if rec.Code != 200 || strings.Join(allow(), " ") != "acme:shop:*" {
		t.Errorf("remove = %d %v", rec.Code, allow())
	}
	// the answer sits after the Add form, not inside a list entry
	if body := rec.Body.String(); strings.Index(body, "Saved.") < strings.Index(body, `id="allow-add"`) {
		t.Errorf("remove answer is above the Add form\n%s", body)
	}

	member := s.User(t, "dev@acme.test", false)
	s.Member(t, s.Org, member, "member")
	session := s.Session(t, member)
	rec = s.As(t, session, "POST", d, url.Values{"allow": {"acme:*"}})
	if rec.Code != 403 || strings.Join(allow(), " ") != "acme:shop:*" {
		t.Errorf("member = %d %v, want 403 and the list untouched", rec.Code, allow())
	}
	rec = s.As(t, session, "GET", "/acme/shop/dev/-/instances/pg?tab=settings", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Only an owner") ||
		strings.Contains(rec.Body.String(), `hx-post="/acme/shop/dev/-/instances/pg/allow"`) {
		t.Errorf("member settings = %d\n%s", rec.Code, rec.Body)
	}
}

// The env pairs form posts the whole map; a pair to an env the stack
// lacks comes back under the form.
func TestOperatedEnvPairs(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	pg := operated(t, s)
	d := "/acme/shop/dev/-/instances/pg/env-pairs"
	rec := s.Do(t, "POST", d, url.Values{
		"add_from": {"staging"},
		"add_to":   {"dev"},
	})
	m, _, err := s.Orch.InstanceSlices(ctx, pg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != 200 || m.EnvPairs["staging"] != "dev" || !strings.Contains(rec.Body.String(), `name="from" value="staging"`) {
		t.Errorf("add = %d %v\n%s", rec.Code, m.EnvPairs, rec.Body)
	}
	if body := rec.Body.String(); strings.Index(body, "Saved.") < strings.Index(body, `id="pair-from"`) {
		t.Errorf("pair answer is above the Add form\n%s", body)
	}
	rec = s.Do(t, "POST", d, url.Values{
		"from":     {"staging"},
		"to":       {"dev"},
		"add_from": {"qa"},
		"add_to":   {"prod"},
	})
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), "prod is not an environment of this stack.") {
		t.Errorf("bad pair = %d\n%s", rec.Code, rec.Body)
	}
	rec = s.Do(t, "POST", d, url.Values{"from": {"staging"}})
	if rec.Code != 400 {
		t.Errorf("unpaired from = %d, want 400", rec.Code)
	}
	rec = s.Do(t, "POST", d, url.Values{"adding": {"1"}, "from": {"staging"}, "to": {"dev"}, "add_from": {""}, "add_to": {"dev"}})
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), "Name the consumer env to pair.") {
		t.Errorf("add with no consumer env = %d, want the field refused\n%s", rec.Code, rec.Body)
	}
}

// The slice drawer: its target as a link to the instance's drawer, its
// consumers with their access, the access and on-remove posts; a slice
// that resolves nowhere shows why.
func TestSliceDrawer(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	pg := operated(t, s)
	main, err := s.Orch.CreateSliceTile(ctx, s.Tile.Env, "main", "shop:dev:pg", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Bound(t, main.ID, pg.ID, s.Tile.ID, "read")
	rec := s.Do(t, "GET", "/acme/shop/dev/-/slices/main", nil)
	body := rec.Body.String()
	for _, w := range []string{
		`<div id="drawer-view"`,
		`href="/acme/shop/dev?drawer=` + pg.ID + `&amp;tab=slices"`,
		"shop/dev/pg",
		s.Tile.ID + "_user",
		"slice_db",
		`bg-rw-success"></span>provisioned`,
	} {
		if rec.Code != 200 || !strings.Contains(body, w) {
			t.Errorf("slice drawer = %d, lacks %q", rec.Code, w)
		}
	}
	if strings.Contains(body, "stackr-operated") || strings.Contains(body, "provision_from") {
		t.Errorf("the overview shows a docker network or a config key:\n%s", body)
	}
	// Settings: one row each with its own Save, nothing posts on change
	body = s.Do(t, "GET", "/acme/shop/dev/-/slices/main?tab=settings", nil).Body.String()
	for _, w := range []string{`data-acc="access"`, `data-acc="consumers"`, `data-acc="remove"`, `name="consumer" value="api"`, `<option value="read" selected>`} {
		if !strings.Contains(body, w) {
			t.Errorf("slice settings lack %q", w)
		}
	}
	if _, tab, _ := strings.Cut(body, `id="tab-settings"`); strings.Contains(tab, `hx-trigger="change"`) || strings.Contains(body, "slice_access") {
		t.Errorf("slice settings autosave or name a config key:\n%s", body)
	}

	worker, err := s.Orch.CreateTile(ctx, service.Tile{
		StackID:       s.Tile.Stack,
		EnvironmentID: s.Tile.Env,
		Name:          "worker",
		Kind:          "image",
		ImageRef:      "busybox:1",
	})
	if err != nil {
		t.Fatal(err)
	}
	rec = s.Do(t, "POST", "/acme/shop/dev/-/slices/main/access", url.Values{
		"consumer": {"worker"},
		"access":   {"read"},
	})
	ts, err := s.Orch.Tiles(ctx, s.Tile.Env)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range ts {
		if x.ID == worker.ID && (len(x.SliceAccess) != 1 || x.SliceAccess[0].Access != "read") {
			t.Errorf("worker slice_access = %v (%d)", x.SliceAccess, rec.Code)
		}
	}
	rec = s.Do(t, "POST", "/acme/shop/dev/-/slices/main/access", url.Values{"consumer": {"nope"}})
	if rec.Code != 400 {
		t.Errorf("unknown consumer = %d, want 400", rec.Code)
	}
	rec = s.Do(t, "POST", "/acme/shop/dev/-/slices/main/on-remove", url.Values{"on_remove": {"drop"}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `<option value="drop" selected>`) {
		t.Errorf("on remove = %d\n%s", rec.Code, rec.Body)
	}
	rec = s.Do(t, "POST", "/acme/shop/dev/-/slices/main/default-access", url.Values{"access": {"read"}, "open": {"access"}})
	body = rec.Body.String()
	_, row, _ := strings.Cut(body, `data-acc="access"`)
	row, _, _ = strings.Cut(row, "</details>")
	if rec.Code != 200 || !strings.Contains(row, "Saved.") || !strings.Contains(body, `data-acc="access" data-changed`) {
		t.Errorf("default access = %d, the note is not in its row or the row is not changed\n%s", rec.Code, body)
	}

	if _, err := s.Orch.CreateSliceTile(ctx, s.Tile.Env, "far", "shop:nope:pg", "", nil); err != nil {
		t.Fatal(err)
	}
	rec = s.Do(t, "GET", "/acme/shop/dev/-/slices/far", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `text-rw-danger" role="alert"`) ||
		!strings.Contains(rec.Body.String(), "nope") {
		t.Errorf("blocked slice = %d\n%s", rec.Code, rec.Body)
	}
	// a delete leaves the drawer for the env, as a tile's does
	rec = s.Do(t, "POST", "/acme/shop/dev/-/slices/far/delete", nil)
	if rec.Code != 200 || rec.Header().Get("HX-Redirect") != "/acme/shop/dev" {
		t.Errorf("slice delete = %d, HX-Redirect %q", rec.Code, rec.Header().Get("HX-Redirect"))
	}
}

// The Branch row copies a provisioned postgres slice into a new slice tile;
// a bad expiry is refused in its row and makes nothing.
func TestSliceBranchRow(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	pg := operated(t, s)
	main, err := s.Orch.CreateSliceTile(ctx, s.Tile.Env, "main", "shop:dev:pg", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if body := s.Do(t, "GET", "/acme/shop/dev/-/slices/main?tab=settings", nil).Body.String(); strings.Contains(body, `data-acc="branch"`) {
		t.Error("an undeployed slice offers Branch")
	}
	s.Bound(t, main.ID, pg.ID, s.Tile.ID, "read")
	body := s.Do(t, "GET", "/acme/shop/dev/-/slices/main?tab=settings", nil).Body.String()
	for _, w := range []string{`data-acc="branch"`, `hx-post="/acme/shop/dev/-/slices/main/branch"`, `name="expires"`, `type="datetime-local"`, "As of (UTC)"} {
		if !strings.Contains(body, w) {
			t.Errorf("slice settings lack %q", w)
		}
	}
	branches := func() int {
		ts, err := s.Orch.Tiles(ctx, s.Tile.Env)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, x := range ts {
			if strings.HasPrefix(x.Slug, "main-br-") {
				n++
			}
		}
		return n
	}
	rec := s.Do(t, "POST", "/acme/shop/dev/-/slices/main/branch", url.Values{"expires": {"soon"}, "open": {"branch"}})
	if rec.Code != 422 || branches() != 0 {
		t.Errorf("bad expiry = %d with %d branches, want 422 and none", rec.Code, branches())
	}
	rec = s.Do(t, "POST", "/acme/shop/dev/-/slices/main/branch", url.Values{"expires": {"3d"}, "open": {"branch"}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "is filling in") || branches() != 1 {
		t.Errorf("branch = %d with %d branches\n%s", rec.Code, branches(), rec.Body)
	}
}

// The create dialog makes a slice tile and opens its drawer.
func TestCreateSlice(t *testing.T) {
	s := webtest.New(t)
	rec := s.Do(t, "GET", "/acme/shop/dev/-/new-tile?source=slice", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `name="provision_from"`) ||
		strings.Contains(rec.Body.String(), `id="command"`) {
		t.Fatalf("form = %d\n%s", rec.Code, rec.Body)
	}
	rec = s.Do(t, "POST", "/acme/shop/dev/-/new-tile", url.Values{
		"source":         {"slice"},
		"name":           {"main"},
		"provision_from": {"shop:dev"},
	})
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), `id="error-provision_from" data-has-error="true"`) {
		t.Errorf("bad provision_from = %d\n%s", rec.Code, rec.Body)
	}
	rec = s.Do(t, "POST", "/acme/shop/dev/-/new-tile", url.Values{
		"source":         {"slice"},
		"name":           {"main"},
		"provision_from": {"infra:${{ env.name }}:pg-db"},
		"default_access": {"read"},
	})
	loc := rec.Header().Get("HX-Redirect")
	if rec.Code != 200 || !strings.HasPrefix(loc, "/acme/shop/dev?drawer=") || !strings.HasSuffix(loc, "&tab=overview") {
		t.Fatalf("create = %d %q\n%s", rec.Code, loc, rec.Body)
	}
	ts, err := s.Orch.Tiles(context.Background(), s.Tile.Env)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range ts {
		if x.Slug == "main" && (x.Kind != "slice" || *x.DefaultAccess != "read") {
			t.Errorf("slice tile = %+v", x)
		}
	}
	// A config-managed stack declares its slices in the stack file.
	conn := s.Connector(t, s.Org, "whsec")
	if _, err := s.Orch.SetConfigRepo(context.Background(), s.Tile.Stack, conn, "acme/shop", "", ""); err != nil {
		t.Fatal(err)
	}
	rec = s.Do(t, "POST", "/acme/shop/dev/-/new-tile", url.Values{
		"source":         {"slice"},
		"name":           {"late"},
		"provision_from": {"shop:dev:pg"},
	})
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), "is config-managed") ||
		!strings.Contains(rec.Body.String(), `name="provision_from"`) {
		t.Errorf("config-managed = %d\n%s", rec.Code, rec.Body)
	}
}

// A job's stream sends its rendered status, the finished state included,
// then ends.
func TestJobEvents(t *testing.T) {
	webtest.RestorePace(t, &stream.PollEvery)
	stream.PollEvery = 10 * time.Millisecond
	s := webtest.New(t)
	s.Healthy(s.Tile.Env)
	j, err := s.Orch.Deploy(context.Background(), s.Tile.ID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	body := s.DoCtx(ctx, t, "GET", "/acme/shop/dev/-/jobs/"+j.ID+"/events", nil).Body.String()
	end := strings.Index(body, "event: end")
	if end < 0 || !strings.Contains(body[:end], "event: update\ndata: <div") ||
		!strings.Contains(body[:end], ">done<") {
		t.Errorf("job events:\n%s", body)
	}
}

// A volume's schedules round-trip in the drawer: add, list, delete; a
// viewer sees no buttons and gets a 403 on post.
func TestVolumeSchedules(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	v, err := s.Orch.DeclareVolume(ctx, service.VolumeScope{Kind: "env", ID: s.Tile.Env}, "uploads")
	if err != nil {
		t.Fatal(err)
	}
	base := "/acme/shop/dev/-/volumes/" + v.ID
	rec := s.Do(t, "POST", base+"/schedules", url.Values{
		"repeat": {"day"}, "at": {"03:00"}, "tz": {"UTC"}, "method": {"volume"}, "keep": {"5"}, "mode": {"pause"},
	})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "schedule added") ||
		!strings.Contains(rec.Body.String(), "Every day at 03:00") {
		t.Fatalf("add = %d\n%s", rec.Code, rec.Body)
	}
	rec = s.Do(t, "POST", base+"/schedules", url.Values{"repeat": {"month"}, "method": {"volume"}})
	if rec.Code != 422 {
		t.Errorf("bad repeat = %d, want 422", rec.Code)
	}
	ss, err := s.Orch.BackupSchedules(ctx, v.ID)
	if err != nil || len(ss) != 1 || ss[0].Keep != 5 || ss[0].Cron != "0 3 * * *" {
		t.Fatalf("schedules = %v, %v", ss, err)
	}

	// Apply on a schedule changes its keep and mode, not its time
	rec = s.Do(t, "POST", base+"/schedules/"+ss[0].ID, url.Values{"keep": {"9"}, "mode": {"live"}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "schedule saved") {
		t.Fatalf("save = %d\n%s", rec.Code, rec.Body)
	}
	if ss, _ = s.Orch.BackupSchedules(ctx, v.ID); len(ss) != 1 || ss[0].Keep != 9 || ss[0].Mode != "live" || ss[0].Cron != "0 3 * * *" {
		t.Fatalf("after save = %+v", ss)
	}

	viewer := s.User(t, "viewer@acme.test", false)
	s.Member(t, s.Org, viewer, "viewer")
	vs := s.Session(t, viewer)
	rec = s.As(t, vs, "GET", base+"?tab=backups", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Every day at 03:00") ||
		strings.Contains(rec.Body.String(), "/schedules") {
		t.Errorf("viewer drawer = %d\n%s", rec.Code, rec.Body)
	}
	if rec = s.As(t, vs, "POST", base+"/schedules/"+ss[0].ID+"/delete", url.Values{}); rec.Code != 403 {
		t.Errorf("viewer delete = %d, want 403", rec.Code)
	}
	if rec = s.As(t, vs, "POST", base+"/schedules", url.Values{"repeat": {"day"}}); rec.Code != 403 {
		t.Errorf("viewer add = %d, want 403", rec.Code)
	}

	rec = s.Do(t, "POST", base+"/schedules/"+ss[0].ID+"/delete", url.Values{})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "schedule deleted") {
		t.Fatalf("delete = %d\n%s", rec.Code, rec.Body)
	}
	if ss, _ = s.Orch.BackupSchedules(ctx, v.ID); len(ss) != 0 {
		t.Errorf("after delete = %v", ss)
	}
}

// An env-level drawer route loaded without htmx (its link opened in a new
// tab) sends the browser to the page that opens it, never a bare fragment.
func TestEnvDrawersLoadInShell(t *testing.T) {
	s := webtest.New(t)
	v, err := s.Orch.DeclareVolume(context.Background(), service.VolumeScope{Kind: "env", ID: s.Tile.Env}, "uploads")
	if err != nil {
		t.Fatal(err)
	}
	env := "/acme/shop/dev"
	for path, want := range map[string]string{
		env + "/-/new-tile":                           env,
		env + "/-/proxy":                              env + "?drawer=proxy",
		env + "/-/internet":                           env + "?drawer=internet",
		env + "/-/volumes/" + v.ID:                    env + "?drawer=" + v.ID,
		env + "/-/instances/api?tab=logs":             env + "?drawer=" + s.Tile.ID + "&tab=logs",
		env + "/-/slices/api":                         env + "?drawer=" + s.Tile.ID,
		env + "/-/placement":                          env + "?drawer=env%3A" + s.Tile.Env + "&open=placement&tab=settings",
		env + "/-/tiles/api/placement":                env + "?drawer=" + s.Tile.ID + "&open=network&tab=settings",
		"/acme/shop/-/placement":                      "/acme/shop?drawer=stack%3A" + s.Tile.Stack + "&open=placement&tab=settings",
		env + "/-/drawer?tab=settings&open=placement": env + "?drawer=env%3A" + s.Tile.Env + "&open=placement&tab=settings",
		"/acme/-/placement":                           "/acme?drawer=org%3A" + s.Org + "&tab=placement",
	} {
		rec := s.DoNoCSRF(t, "GET", path)
		if rec.Code != 303 || rec.Header().Get("Location") != want {
			t.Errorf("%s = %d %q, want %q", path, rec.Code, rec.Header().Get("Location"), want)
		}
	}
	if rec := s.Do(t, "GET", env+"/-/proxy", nil); rec.Code != 200 {
		t.Errorf("htmx proxy drawer = %d", rec.Code)
	}
	if rec := s.Do(t, "GET", env+"/-/internet", nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), "No tile has reached out yet.") {
		t.Errorf("htmx internet drawer = %d", rec.Code)
	}
}

// Deleting a database that still holds a slice is refused in its drawer,
// under the Delete row, and nothing is queued.
func TestInstanceDeleteWithSlicesRefused(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	pg := operated(t, s)
	main, err := s.Orch.CreateSliceTile(ctx, s.Tile.Env, "main", "shop:dev:pg", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Bound(t, main.ID, pg.ID, s.Tile.ID, "read")
	rec := s.Do(t, "POST", "/acme/shop/dev/-/instances/pg/delete", nil)
	body := rec.Body.String()
	_, row, _ := strings.Cut(body, `data-acc="delete"`)
	if rec.Code != 422 || rec.Header().Get("HX-Redirect") != "" || !strings.Contains(row, "still lives on this database") {
		t.Errorf("delete with a slice = %d, HX-Redirect %q\n%s", rec.Code, rec.Header().Get("HX-Redirect"), body)
	}
	if ts, _ := s.Orch.Tiles(ctx, s.Tile.Env); !slices.ContainsFunc(ts, func(x service.Tile) bool { return x.ID == pg.ID }) {
		t.Error("the database went")
	}
}

// A slice tile not cut yet still points at the database: deleting it is
// refused the same way, or the slice would aim at nothing.
func TestInstanceDeleteWithUncutSliceRefused(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	operated(t, s)
	if _, err := s.Orch.CreateSliceTile(ctx, s.Tile.Env, "main", "shop:dev:pg", "", nil); err != nil {
		t.Fatal(err)
	}
	rec := s.Do(t, "POST", "/acme/shop/dev/-/instances/pg/delete", nil)
	if rec.Code != 422 || rec.Header().Get("HX-Redirect") != "" || !strings.Contains(rec.Body.String(), "still lives on this database") {
		t.Errorf("delete with an uncut slice = %d, HX-Redirect %q\n%s", rec.Code, rec.Header().Get("HX-Redirect"), rec.Body)
	}
}

// A database and a slice are renamed from their own drawers; the drawer
// answers at the new name, a clash on the Name field.
func TestInstanceAndSliceRename(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	operated(t, s)
	if _, err := s.Orch.CreateSliceTile(ctx, s.Tile.Env, "main", "shop:dev:pg", "", nil); err != nil {
		t.Fatal(err)
	}
	// a refused rename keeps what was typed in the field
	rec := s.Do(t, "POST", "/acme/shop/dev/-/instances/pg/rename", url.Values{"name": {"api"}})
	if body := rec.Body.String(); rec.Code != 422 || !strings.Contains(body, `name="name" type="text" value="api"`) || !strings.Contains(body, `aria-describedby="error-name"`) {
		t.Errorf("database rename onto a taken name = %d\n%s", rec.Code, body)
	}
	rec = s.Do(t, "POST", "/acme/shop/dev/-/instances/pg/rename", url.Values{"name": {"pg main"}})
	if body := rec.Body.String(); rec.Code != 200 || !strings.Contains(body, "/-/instances/pg-main/rename") || !strings.Contains(body, "Saved.") {
		t.Errorf("database rename = %d\n%s", rec.Code, body)
	}
	rec = s.Do(t, "POST", "/acme/shop/dev/-/slices/main/rename", url.Values{"name": {"pg main"}, "open": {"general"}})
	if body := rec.Body.String(); rec.Code != 422 || !strings.Contains(body, `aria-describedby="error-name"`) {
		t.Errorf("slice rename onto a taken name = %d\n%s", rec.Code, body)
	}
	rec = s.Do(t, "POST", "/acme/shop/dev/-/slices/main/rename", url.Values{"name": {"app db"}, "open": {"general"}})
	if body := rec.Body.String(); rec.Code != 200 || !strings.Contains(body, "/-/slices/app-db/rename") {
		t.Errorf("slice rename = %d\n%s", rec.Code, body)
	}
}

// An open postgres overview connects to its live stream, which sends every
// region once at connect and again only when a region's markup changes: a
// switchover with no standby is refused, not queued.
func TestInstanceLiveStream(t *testing.T) {
	webtest.RestorePace(t, &stream.PollEvery, &env.LiveEvery)
	stream.PollEvery, env.LiveEvery = 10*time.Millisecond, 0
	s := webtest.New(t)
	pg := operated(t, s)
	d := "/acme/shop/dev/-/instances/" + pg.Slug
	page := s.Do(t, "GET", d, nil).Body.String()
	if !strings.Contains(page, `sse-connect="`+d+`/live?tab=slices&amp;was=none"`) {
		t.Fatalf("the overview does not open the live stream:\n%s", page)
	}
	for _, region := range []string{"pooler", "members", "failover", "sync", "overview", "slices"} {
		if !strings.Contains(page, `sse-swap="`+region+`"`) {
			t.Errorf("no %s region", region)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(3*time.Second, cancel)
	body := s.DoCtx(ctx, t, "GET", d+"/live?tab=slices", nil).Body.String()
	for _, region := range []string{"pooler", "members", "failover", "sync", "overview", "slices", "actions", "job"} {
		if n := strings.Count(body, "event: "+region+"\n"); n != 1 {
			t.Errorf("%s sent %d times, want once (it did not change):\n%s", region, n, body)
		}
	}
	// off Overview the stream carries the header only
	ctx2, cancel2 := context.WithCancel(context.Background())
	time.AfterFunc(3*time.Second, cancel2)
	body = s.DoCtx(ctx2, t, "GET", d+"/live?tab=settings", nil).Body.String()
	if strings.Count(body, "event: actions\n") != 1 || strings.Contains(body, "event: pooler") || strings.Contains(body, "event: slices") {
		t.Errorf("settings stream is not header only:\n%s", body)
	}
	rec := s.Do(t, "POST", d+"/switchover", url.Values{"to": {"w1"}})
	if rec.Code >= 500 || strings.Contains(rec.Body.String(), "Switching over") {
		t.Errorf("a switchover with no standby = %d:\n%s", rec.Code, rec.Body)
	}
}

// A drawer opened before any job exists gets the job region on a later poll,
// once a deploy is queued, without a reload.
func TestInstanceLiveJobAppears(t *testing.T) {
	webtest.RestorePace(t, &stream.PollEvery, &env.LiveEvery)
	stream.PollEvery, env.LiveEvery = 10*time.Millisecond, 0
	s := webtest.New(t)
	pg := operated(t, s)
	d := "/acme/shop/dev/-/instances/" + pg.Slug
	if page := s.Do(t, "GET", d, nil).Body.String(); strings.Contains(page, "Last job") || !strings.Contains(page, `sse-swap="job"`) {
		t.Fatalf("a fresh instance shows a job, or lacks the job region:\n%s", page)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(4*time.Second, cancel)
	time.AfterFunc(time.Second, func() { s.Do(t, "POST", d+"/deploy", nil) })
	body := s.DoCtx(ctx, t, "GET", d+"/live", nil).Body.String()
	if !strings.Contains(body, "Last job") {
		t.Errorf("the job region never arrived:\n%s", body)
	}
}

// The guided dialog's answers make the tile: a cron from a repo (a run kind
// may build from git), the basics on its row, and Deploy now queues the job.
func TestCreateTileGuided(t *testing.T) {
	s := webtest.New(t)
	rec := s.Do(t, "GET", "/acme/shop/dev/-/new-tile?what=app&runs=cron&from=repo&step=2", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `id="git_url"`) || !strings.Contains(rec.Body.String(), `id="schedule"`) {
		t.Fatalf("step 2 = %d\n%s", rec.Code, rec.Body)
	}
	// a repo reaches a cron as a git build: the service asks for its connector
	rec = s.Do(t, "POST", "/acme/shop/dev/-/new-tile", url.Values{
		"what": {"app"}, "from": {"repo"}, "runs": {"cron"}, "name": {"sweep"},
		"git_url": {"https://git.example.com/acme/sweep"}, "schedule": {"0 3 * * *"},
	})
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), `id="error-git_url"`) {
		t.Fatalf("repo cron = %d\n%s", rec.Code, rec.Body)
	}
	rec = s.Do(t, "POST", "/acme/shop/dev/-/new-tile", url.Values{
		"what": {"app"}, "from": {"image"}, "runs": {"cron"}, "name": {"sweep"},
		"image_ref": {"busybox:1"}, "schedule": {"0 3 * * *"}, "env": {"A=1\nB=2"},
	})
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("HX-Redirect"), "/acme/shop/dev?drawer=") {
		t.Fatalf("create = %d %q\n%s", rec.Code, rec.Header().Get("HX-Redirect"), rec.Body)
	}
	ts, _ := s.Orch.Tiles(context.Background(), s.Tile.Env)
	var found bool
	for _, x := range ts {
		if x.Name == "sweep" {
			found = true
			if x.Kind != "cron" || x.ImageRef != "busybox:1" || !strings.Contains(x.EnvJSON, `"B":"2"`) {
				t.Errorf("tile = %+v", x)
			}
		}
	}
	if !found {
		t.Fatal("no sweep tile")
	}
	// a refusal on a step the viewer left comes back on that step
	rec = s.Do(t, "POST", "/acme/shop/dev/-/new-tile", url.Values{"what": {"app"}, "name": {"web9"}, "image_ref": {"nginx:1"}, "port": {"abc"}})
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), `id="error-port"`) {
		t.Errorf("bad port = %d\n%s", rec.Code, rec.Body)
	}
}

// Enter on a step before the review, and Next, redraw the dialog: nothing
// is created and nothing typed rides in a URL.
func TestCreateTileStepsDoNotCreate(t *testing.T) {
	s := webtest.New(t)
	for _, f := range []url.Values{
		{"what": {"database"}, "name": {"pg1"}, "step": {"1"}},
		{"what": {"database"}, "name": {"pg1"}, "step": {"2"}, "to": {"3"}},
	} {
		rec := s.Do(t, "POST", "/acme/shop/dev/-/new-tile", f)
		if rec.Code != 200 || rec.Header().Get("HX-Redirect") != "" || !strings.Contains(rec.Body.String(), `id="create-tile"`) {
			t.Fatalf("step %v = %d %q", f, rec.Code, rec.Header().Get("HX-Redirect"))
		}
	}
	rec := s.Do(t, "POST", "/acme/shop/dev/-/new-tile", url.Values{"what": {"database"}, "name": {"pg1"}, "step": {"3"}})
	if rec.Header().Get("HX-Redirect") == "" {
		t.Fatalf("the review's post did not create: %d", rec.Code)
	}
}

// An instance drawer whose database is deleted while it is open ends its
// stream instead of staying silent.
func TestInstanceLiveEndsWhenDeleted(t *testing.T) {
	webtest.RestorePace(t, &stream.PollEvery, &env.LiveEvery)
	stream.PollEvery, env.LiveEvery = 10*time.Millisecond, 0
	for _, tab := range []string{"overview", "settings"} {
		t.Run(tab, func(t *testing.T) {
			s := webtest.New(t)
			pg := operated(t, s)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				s.DoCtx(ctx, t, "GET", "/acme/shop/dev/-/instances/"+pg.Slug+"/live?tab="+tab, nil)
			}()
			time.Sleep(100 * time.Millisecond)
			if err := s.Store.Tiles.Delete(context.Background(), pg.ID); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Error("the stream of a deleted instance is still open")
			}
		})
	}
}

// A slice drawer whose slice is deleted while it is open ends its stream
// instead of showing a stale read for ever.
func TestSliceLiveEndsWhenDeleted(t *testing.T) {
	webtest.RestorePace(t, &stream.PollEvery, &env.LiveEvery)
	stream.PollEvery, env.LiveEvery = 10*time.Millisecond, 0
	s := webtest.New(t)
	ctx := context.Background()
	operated(t, s)
	main, err := s.Orch.CreateSliceTile(ctx, s.Tile.Env, "main", "shop:dev:pg", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.DoCtx(cctx, t, "GET", "/acme/shop/dev/-/slices/main/live?tab=slices", nil)
	}()
	time.Sleep(100 * time.Millisecond)
	if err := s.Store.Tiles.Delete(ctx, main.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Error("the stream of a deleted slice is still open")
	}
}
