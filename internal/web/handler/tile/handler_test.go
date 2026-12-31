package tile_test

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

const drawer = "/acme/shop/dev/-/tiles/api"

// Every tab of an image tile answers a drawer fragment, never a page.
func TestEveryTabServes(t *testing.T) {
	s := webtest.New(t)
	for _, tab := range []string{
		"status",
		"logs",
		"metrics",
		"domains",
		"env",
		"access",
		"settings",
		"jobs",
		"image",
		"runs",
		"backups",
		"nonsense",
	} {
		rec := s.Do(t, "GET", drawer+"?tab="+tab, nil)
		body := rec.Body.String()
		if rec.Code != 200 || !strings.HasPrefix(body, `<div id="drawer-view"`) || strings.Contains(body, "<html") {
			t.Errorf("tab %s = %d\n%s", tab, rec.Code, body)
		}
	}
}

// The Metrics tab writes each chart's window into the page and follows its
// tile's own stream; no chart reads the JSON API.
func TestMetricsTab(t *testing.T) {
	s := webtest.New(t)
	body := s.Do(t, "GET", drawer+"?tab=metrics&range=6h", nil).Body.String()
	for _, want := range []string{`sse-connect="` + drawer + `/metrics/events?after=`, `type="application/json"`, `range="21600"`, `hx-trigger="sse:points"`} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics tab lacks %q", want)
		}
	}
	if strings.Contains(body, "/api/v1/") {
		t.Error("metrics tab points a chart at the API")
	}
}

// An action runs its verb and answers its tab; a refusal shows over the
// tab with 422 so htmx still swaps it.
func TestActions(t *testing.T) {
	s := webtest.New(t)
	rec := s.Do(t, "POST", drawer+"/deploy", url.Values{})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "deploy queued") ||
		!strings.Contains(rec.Body.String(), "/-/jobs/") {
		t.Errorf("deploy = %d\n%s", rec.Code, rec.Body)
	}
	rec = s.Do(t, "POST", drawer+"/pause", url.Values{"paused": {"true"}})
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), "only cron tiles") {
		t.Errorf("pause an image tile = %d\n%s", rec.Code, rec.Body)
	}
	rec = s.Do(t, "POST", drawer+"/env", url.Values{"env": {"GREETING=hi\nNAME=bob"}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `aria-label="Delete GREETING"`) ||
		!strings.Contains(rec.Body.String(), "Saved.") {
		t.Errorf("env = %d\n%s", rec.Code, rec.Body)
	}
	rec = s.Do(t, "POST", drawer+"/env", url.Values{"drop": {"GREETING"}})
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "Delete GREETING") ||
		!strings.Contains(rec.Body.String(), "Delete NAME") {
		t.Errorf("drop = %d\n%s", rec.Code, rec.Body)
	}
	rec = s.Do(t, "POST", drawer+"/env", url.Values{"env": {"NAME=bob\noops"}})
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), "Line 2 is not KEY=VALUE.") {
		t.Errorf("bad env = %d\n%s", rec.Code, rec.Body)
	}
	rec = s.Do(t, "POST", drawer+"/settings?open=resources", url.Values{"fields": {"cpu_limit mem_limit_mb"}, "cpu_limit": {"lots"}, "mem_limit_mb": {"256"}})
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), `id="error-cpu_limit" data-has-error="true" aria-live="polite">Use a number.`) ||
		!strings.Contains(rec.Body.String(), `value="256"`) || !strings.Contains(rec.Body.String(), `value="lots"`) {
		t.Errorf("bad settings = %d\n%s", rec.Code, rec.Body)
	}
	rec = s.Do(t, "POST", drawer+"/settings", url.Values{"cpu_limit": {"0.5"}, "mem_limit_mb": {""}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `value="0.5"`) {
		t.Errorf("settings = %d\n%s", rec.Code, rec.Body)
	}
	rec = s.Do(t, "POST", drawer+"/settings?open=run", url.Values{"fields": {"command replicas restart_policy user"}, "restart_policy": {"sometimes"}})
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), `id="error-restart_policy" data-has-error="true"`) {
		t.Errorf("refused restart policy = %d\n%s", rec.Code, rec.Body)
	}
	// every bad field of a row at once, the service's own check among them
	rec = s.Do(t, "POST", drawer+"/settings?open=run", url.Values{"fields": {"command replicas restart_policy user shm_size_mb depends_on"},
		"replicas": {"-2"}, "shm_size_mb": {"-4"}, "depends_on": {"nosuchtile"}})
	for _, w := range []string{`id="error-replicas" data-has-error="true"`, `id="error-shm_size_mb" data-has-error="true"`, `id="error-depends_on" data-has-error="true"`} {
		if rec.Code != 422 || !strings.Contains(rec.Body.String(), w) {
			t.Errorf("run row = %d, lacks %s\n%s", rec.Code, w, rec.Body)
		}
	}
	// a line that does not parse and a bad name in one save
	rec = s.Do(t, "POST", drawer+"/env?open=variables", url.Values{"env": {"oops\n9X=1"}})
	if body := rec.Body.String(); rec.Code != 422 || !strings.Contains(body, "Line 1 is not KEY=VALUE.") || !strings.Contains(body, "9X is not a variable name.") {
		t.Errorf("env line and name = %d\n%s", rec.Code, body)
	}
}

// Each Settings row saves on its own: a Network save keeps the limits a
// Resources save stored, answers with the Network row open, and the
// General row renames the tile.
func TestSettingsRows(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	// The fixture sets only its image and port 80.
	body := s.Do(t, "GET", drawer+"?tab=settings", nil).Body.String()
	for _, row := range []string{"general", "source", "run", "storage", "health", "resources", "host"} {
		if strings.Contains(body, `data-acc="`+row+`" data-changed`) {
			t.Errorf("an untouched tile marks %s changed", row)
		}
	}
	if !strings.Contains(body, `data-acc="network" data-changed`) {
		t.Error("the port the tile sets is not marked")
	}
	rec := s.Do(t, "POST", drawer+"/settings?open=resources", url.Values{"fields": {"cpu_limit mem_limit_mb"}, "cpu_limit": {"0.5"}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `data-acc="resources" data-changed open`) {
		t.Fatalf("resources save = %d\n%s", rec.Code, rec.Body)
	}
	rec = s.Do(t, "POST", drawer+"/settings?open=network", url.Values{"fields": {"endpoint_protocol port"}, "port": {"8080"}})
	body = rec.Body.String()
	for _, w := range []string{`data-acc="network" data-changed open`, `name="fields" value="endpoint_protocol port"`, `/placement"`, "Variables", "Database access"} {
		if rec.Code != 200 || !strings.Contains(body, w) {
			t.Errorf("network save = %d, lacks %q", rec.Code, w)
		}
	}
	ts, err := s.Orch.Tiles(ctx, s.Tile.Env)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range ts {
		if x.ID == s.Tile.ID && (x.CPULimit != 0.5 || x.ContainerPort != 8080) {
			t.Errorf("after both saves cpu %v port %d", x.CPULimit, x.ContainerPort)
		}
	}
	rec = s.Do(t, "POST", drawer+"/rename?open=general", url.Values{"name": {"web"}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `/acme/shop/dev/-/tiles/web/rename`) {
		t.Errorf("rename = %d\n%s", rec.Code, rec.Body)
	}
}

// A rename onto a taken name answers under the name field, inside the
// rename form, the input marked (aria-invalid).
func TestRenameRefusedByItsForm(t *testing.T) {
	s := webtest.New(t)
	if _, err := s.Orch.CreateTile(context.Background(), service.Tile{
		StackID: s.Tile.Stack, EnvironmentID: s.Tile.Env, Name: "other", Kind: "image", ImageRef: "nginx:1", ContainerPort: 80,
	}); err != nil {
		t.Fatal(err)
	}
	rec := s.Do(t, "POST", drawer+"/rename?open=general", url.Values{"name": {"other"}})
	body := rec.Body.String()
	form := strings.Index(body, `hx-post="`+drawer+`/rename?open=general"`)
	end := form + strings.Index(body[form:], "</form>")
	msg := strings.Index(body, "Another tile in this environment is already called other.")
	if rec.Code != 422 || form < 0 || msg < form || msg > end || strings.Count(body, "already called other") != 1 ||
		!strings.Contains(body[form:end], `aria-invalid="true"`) {
		t.Errorf("refused rename = %d, reason at %d, form ends at %d\n%s", rec.Code, msg, end, body)
	}
}

// A row save refused over a field another row holds (a volume while the
// Run row asks for 2 replicas): the reason in the Storage row, opened, the
// typed volume kept, every summary still the stored values, the Run row
// clean.
func TestSettingsRefusedInItsRow(t *testing.T) {
	s := webtest.New(t)
	if _, err := s.Orch.DeclareVolume(context.Background(), service.VolumeScope{Kind: "env", ID: s.Tile.Env}, "data"); err != nil {
		t.Fatal(err)
	}
	rec := s.Do(t, "POST", drawer+"/settings?open=run", url.Values{"fields": {"command replicas restart_policy user"}, "replicas": {"2"}})
	if rec.Code != 200 {
		t.Fatalf("replicas = %d\n%s", rec.Code, rec.Body)
	}
	rec = s.Do(t, "POST", drawer+"/settings?open=storage", url.Values{"fields": {"files volumes"}, "volumes": {"data:/data"}})
	body := rec.Body.String()
	_, storage, _ := strings.Cut(body, `id="tile-settings-storage"`)
	head, rest, _ := strings.Cut(storage, "</summary>") // the row's own id is in its summary
	rest, _, _ = strings.Cut(rest, `id="tile-settings-`)
	storage = head + rest
	_, run, _ := strings.Cut(body, `id="tile-settings-run"`)
	run, _, _ = strings.Cut(run, "</details>")
	for _, w := range []string{`data-acc="storage" open`, `role="alert">A tile with a volume runs one replica`, `<option value="v:data" selected>data</option>`, `name="mount_path" value="/data"`, "no mounts · no files"} {
		if !strings.Contains(storage, w) {
			t.Errorf("storage row lacks %q\n%s", w, storage)
		}
	}
	if rec.Code != 422 || strings.Contains(run, "two writers") || strings.Contains(run, `data-acc="run" data-changed open`) || !strings.Contains(run, "2 replicas") {
		t.Errorf("run row = %d\n%s", rec.Code, run)
	}
	if strings.Contains(body, `replicas:`) || strings.Count(body, "two writers") != 1 {
		t.Errorf("the reason shows more than once or with its key\n%s", body)
	}
	// a refused domain add opens its form again with the host typed, and
	// never fills the container port beside it
	rec = s.Do(t, "POST", drawer+"/domains?open=network", url.Values{"host": {"app.example.com"}, "port": {"abc"}})
	body = rec.Body.String()
	if rec.Code != 422 || !strings.Contains(body, `<details class="mb-4" open>`) || !strings.Contains(body, `value="app.example.com"`) ||
		!strings.Contains(body, "Use a number for the port.") || strings.Contains(body, `id="set-port" name="port" value="abc"`) {
		t.Errorf("domain add = %d\n%s", rec.Code, body)
	}
}

// Writes need the CSRF token like every form on the site.
func TestActionNeedsCSRF(t *testing.T) {
	s := webtest.New(t)
	if rec := s.DoNoCSRF(t, "POST", drawer+"/deploy"); rec.Code != 403 && rec.Code != 400 {
		t.Errorf("deploy without CSRF = %d", rec.Code)
	}
}

// Add auto domain (step 7a): refused while no domain resource is visible;
// with one, the orchestrator names the host under it and records it.
func TestAutoDomain(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	if body := s.Do(t, "GET", drawer+"?tab=settings", nil).Body.String(); strings.Contains(body, `name="auto"`) {
		t.Errorf("auto domain form with no domain resource:\n%s", body)
	}
	rec := s.Do(t, "POST", drawer+"/domains", url.Values{"auto": {"1"}})
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), "No domain resource to nest under") {
		t.Errorf("auto with no resource = %d\n%s", rec.Code, rec.Body)
	}
	res, err := s.Orch.CreateDomainResource(ctx, "org", s.Org, "acme.io", false, "")
	if err != nil {
		t.Fatal(err)
	}
	// the auto form has no port field: the refusal names the tile, no field
	setPort(t, s, 0)
	rec = s.Do(t, "POST", drawer+"/domains", url.Values{"auto": {"1"}})
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), "Set a container port on the tile first.") ||
		strings.Contains(rec.Body.String(), "the container port must be 1 to 65535") {
		t.Errorf("auto with no port = %d\n%s", rec.Code, rec.Body)
	}
	setPort(t, s, 80)
	rec = s.Do(t, "POST", drawer+"/domains", url.Values{"auto": {"1"}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Attached api.shop.acme.io.") {
		t.Fatalf("auto = %d\n%s", rec.Code, rec.Body)
	}
	ds, err := s.Orch.Domains(ctx, s.Tile.ID)
	if err != nil || len(ds) != 1 || !ds[0].Auto || ds[0].ResourceID == nil || *ds[0].ResourceID != res.ID {
		t.Errorf("domains = %+v %v, want one auto row named by %s", ds, err, res.ID)
	}
}

func setPort(t *testing.T, s *webtest.Site, port int) {
	t.Helper()
	_, _, err := s.Orch.UpdateTile(context.Background(), s.Tile.ID, func(tl *service.Tile) error {
		tl.ContainerPort = port
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The Access tab: the slice_access entries (each a select that posts),
// the creds the tile holds, and an add form over the env's slice tiles.
func TestAccessTab(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	pg, err := s.Orch.CreateOperatedTile(ctx, service.Tile{EnvironmentID: s.Tile.Env, Name: "pg"}, "postgres", 0)
	if err != nil {
		t.Fatal(err)
	}
	main, err := s.Orch.CreateSliceTile(ctx, s.Tile.Env, "main", "shop:dev:pg", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	cache, err := s.Orch.CreateSliceTile(ctx, s.Tile.Env, "cache", "shop:dev:pg", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	// cache is reached by a ref alone: it shows once bound (DECIDE 204 b).
	s.Bound(t, cache.ID, pg.ID, s.Tile.ID, "write")
	rec := s.Do(t, "POST", drawer+"/access", url.Values{
		"slice":  {"main"},
		"access": {"read"},
	})
	body := rec.Body.String()
	for _, w := range []string{
		"Saved.",
		`href="/acme/shop/dev?drawer=` + main.ID + `&amp;tab=overview"`,
		`name="slice" value="main"`,
		`<option value="read" selected>`,
		`href="/acme/shop/dev?drawer=` + cache.ID + `&amp;tab=overview"`,
		s.Tile.ID + "_user",
		`<option value="cache">cache</option>`,
	} {
		if rec.Code != 200 || !strings.Contains(body, w) {
			t.Errorf("access tab = %d, lacks %q", rec.Code, w)
		}
	}
	// default drops main's entry; the add form still offers it.
	rec = s.Do(t, "POST", drawer+"/access", url.Values{
		"slice":  {"main"},
		"access": {"default"},
	})
	body = rec.Body.String()
	if rec.Code != 200 || strings.Contains(body, `name="slice" value="main"`) || !strings.Contains(body, `<option value="main">main</option>`) {
		t.Errorf("default = %d, want main's entry gone\n%s", rec.Code, body)
	}
	rec = s.Do(t, "POST", drawer+"/access", url.Values{
		"slice":  {"nope"},
		"access": {"read"},
	})
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), "no slice tile nope") {
		t.Errorf("unknown slice = %d\n%s", rec.Code, rec.Body)
	}
}

// The Terminal tab needs tile.write: an owner sees it and its shell
// endpoint; a viewer neither sees the tab nor gets the tab by asking.
func TestTerminalTab(t *testing.T) {
	s := webtest.New(t)
	rec := s.Do(t, "GET", drawer+"?tab=terminal", nil)
	body := rec.Body.String()
	for _, w := range []string{`tab=terminal`, `id="tab-terminal"`} {
		if rec.Code != 200 || !strings.Contains(body, w) {
			t.Errorf("owner terminal = %d, lacks %q\n%s", rec.Code, w, body)
		}
	}
	viewer := s.User(t, "viewer@acme.test", false)
	s.Member(t, s.Org, viewer, "viewer")
	rec = s.As(t, s.Session(t, viewer), "GET", drawer+"?tab=terminal", nil)
	body = rec.Body.String()
	if rec.Code != 200 || strings.Contains(body, "terminal") {
		t.Errorf("viewer terminal = %d, want the tab absent\n%s", rec.Code, body)
	}
}

// A viewer's drawer has no write buttons; its Settings tab is the same
// rows read-only: fields disabled, nothing that posts, no Database access
// or Delete row. An owner has Deploy.
func TestViewerDrawerReadOnly(t *testing.T) {
	s := webtest.New(t)
	if body := s.Do(t, "GET", drawer, nil).Body.String(); !strings.Contains(body, "Deploy") {
		t.Fatalf("owner drawer lacks Deploy\n%s", body)
	}
	if _, err := s.Orch.AttachDomain(context.Background(), s.Tile.ID, service.DomainSpec{Host: "app.acme.dev"}); err != nil {
		t.Fatal(err)
	}
	viewer := s.User(t, "viewer@acme.test", false)
	s.Member(t, s.Org, viewer, "viewer")
	vs := s.Session(t, viewer)
	for _, tab := range []string{"status", "access"} {
		body := s.As(t, vs, "GET", drawer+"?tab="+tab, nil).Body.String()
		for _, w := range []string{`/deploy"`, `/restart"`, `tab=access`} {
			if strings.Contains(body, w) {
				t.Errorf("viewer tab=%s shows %q", tab, w)
			}
		}
	}
	body := s.As(t, vs, "GET", drawer+"?tab=settings", nil).Body.String()
	for _, w := range []string{`id="tab-settings"`, `data-acc="general"`, `data-acc="network"`, `data-acc="variables"`, `data-acc="dbaccess"`, `data-acc="storage"`, "app.acme.dev", "<fieldset disabled", "Only members and owners can change"} {
		if !strings.Contains(body, w) {
			t.Errorf("viewer settings lacks %q\n%s", w, body)
		}
	}
	for _, w := range []string{"hx-post", `method="post"`, `data-acc="delete"`, "Raw Caddy", "/detach", "Declare one in env Settings", `aria-label="Mount path 1"`} {
		if strings.Contains(body, w) {
			t.Errorf("viewer settings shows %q", w)
		}
	}
}

// The status tab's Access block lists the port, then each permission the
// tile holds or waits on.
func TestStatusAccess(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	if _, _, err := s.Orch.UpdateTile(ctx, s.Tile.ID, func(t *service.Tile) error { t.Devices = "/dev/ttyUSB0"; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Orch.Deploy(ctx, s.Tile.ID); err != nil {
		t.Fatal(err)
	}
	for range 500 {
		if g, _ := s.Orch.HostGrant(ctx, s.Tile.Stack); len(g.Pending) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	body := s.Do(t, "GET", drawer+"?tab=status", nil).Body.String()
	for _, w := range []string{">Access<", "container port", "Device", "/dev/ttyUSB0", "waiting"} {
		if !strings.Contains(body, w) {
			t.Errorf("no %q in\n%s", w, body)
		}
	}
}

// Cancel shows on a live job row for a writer, posts, and the job ends
// cancelled; a viewer sees no button and gets a 403.
func TestCancelJob(t *testing.T) {
	s := webtest.New(t)
	id := s.QueuedJob(t, s.Org, s.Tile.ID)
	cancel := drawer + "/jobs/" + id + "/cancel"
	rec := s.Do(t, "GET", drawer+"?tab=jobs", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), cancel) {
		t.Fatalf("owner jobs = %d, lacks %q\n%s", rec.Code, cancel, rec.Body)
	}
	viewer := s.User(t, "viewer@acme.test", false)
	s.Member(t, s.Org, viewer, "viewer")
	vs := s.Session(t, viewer)
	rec = s.As(t, vs, "GET", drawer+"?tab=jobs", nil)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "/cancel") {
		t.Errorf("viewer jobs = %d, want no cancel\n%s", rec.Code, rec.Body)
	}
	if rec = s.As(t, vs, "POST", cancel, url.Values{}); rec.Code != 403 {
		t.Errorf("viewer cancel = %d, want 403", rec.Code)
	}
	if rec = s.Do(t, "POST", drawer+"/jobs/nope/cancel", url.Values{}); rec.Code != 404 {
		t.Errorf("unknown job = %d, want 404", rec.Code)
	}
	rec = s.Do(t, "POST", cancel, url.Values{})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "job cancelled") || strings.Contains(rec.Body.String(), "/cancel") {
		t.Fatalf("cancel = %d\n%s", rec.Code, rec.Body)
	}
	j, err := s.Orch.GetJob(context.Background(), id)
	if err != nil || j.State != "cancelled" {
		t.Errorf("job = %q, %v", j.State, err)
	}
}

// A job past the newest 20 still cancels; one that finished meanwhile shows
// the conflict, not "job cancelled"; another tile's job is a 404.
func TestCancelJobLookup(t *testing.T) {
	s := webtest.New(t)
	old := s.QueuedJob(t, s.Org, s.Tile.ID)
	for range 25 {
		s.QueuedJob(t, s.Org, s.Tile.ID)
	}
	rec := s.Do(t, "POST", drawer+"/jobs/"+old+"/cancel", url.Values{})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "job cancelled") {
		t.Fatalf("old job cancel = %d\n%s", rec.Code, rec.Body)
	}
	rec = s.Do(t, "POST", drawer+"/jobs/"+old+"/cancel", url.Values{})
	if !strings.Contains(rec.Body.String(), "the job already finished") || strings.Contains(rec.Body.String(), "job cancelled") {
		t.Errorf("finished job cancel = %d\n%s", rec.Code, rec.Body)
	}
	other := s.QueuedJob(t, s.Org, "some-other-tile")
	if rec = s.Do(t, "POST", drawer+"/jobs/"+other+"/cancel", url.Values{}); rec.Code != 404 {
		t.Errorf("other tile's job = %d, want 404", rec.Code)
	}
}

// Storage's mount rows fold into the volumes lines; a volume the env does
// not declare is refused on the field, the rows kept as typed. A "new
// volume" row creates the volume first.
func TestStorageMounts(t *testing.T) {
	s := webtest.New(t)
	if _, err := s.Orch.DeclareVolume(context.Background(), service.VolumeScope{Kind: "env", ID: s.Tile.Env}, "uploads"); err != nil {
		t.Fatal(err)
	}
	form := url.Values{
		"fields":     {"files volumes"},
		"mount_src":  {"v:uploads", "v:ghost", ""},
		"mount_path": {"/data", "/ghost", ""},
		"mount_mode": {"ro", "", ""},
	}
	rec := s.Do(t, "POST", drawer+"/settings?open=storage", form)
	b := rec.Body.String()
	for _, w := range []string{
		"does not declare ghost",
		`<option value="v:ghost" selected>ghost</option>`,
		`name="mount_path" value="/ghost"`,
		`aria-invalid="true"`,
	} {
		if !strings.Contains(b, w) {
			t.Errorf("refused mounts lack %q\n%s", w, b)
		}
	}
	if rec.Code != 422 {
		t.Errorf("undeclared = %d", rec.Code)
	}
	if n := strings.Count(b, `<details class="border-b border-rw-border text-sm" open>`); n != 1 {
		t.Errorf("want only the refused row open, got %d", n)
	}
	if n := strings.Count(b, `aria-invalid="true"`); n != 2 || strings.Index(b, `aria-invalid="true"`) < strings.Index(b, `aria-label="Source 2"`) {
		t.Errorf("want only the ghost row marked, got %d marks", n)
	}
	// "/", a doubled path (any spelling), a missing share and a half row:
	// each refused on its own row, kept where it was typed
	for _, c := range []struct {
		srcs, paths, says, marked string
	}{
		{"v:uploads", "/", "not at / itself", `aria-label="Source 1"`},
		{"v:uploads v:uploads", "/data /data/", "Two mounts use /data.", `aria-label="Source 2"`},
		{"v:uploads s:nope", "/data /s", "no share nope", `aria-label="Source 2"`},
		{"-", "/data", "Pick a volume for /data.", `aria-label="Source 1"`},
		{"v:uploads", "data", "Start the path for uploads with /.", `aria-label="Source 1"`},
		{"v:uploads", "-", "Add a path for uploads", `aria-label="Source 1"`},
	} {
		f := url.Values{"fields": {"files volumes"}, "mount_src": strings.Fields(c.srcs), "mount_path": strings.Fields(c.paths)}
		for _, k := range []string{"mount_src", "mount_path"} {
			for i, v := range f[k] {
				if v == "-" {
					f[k][i] = ""
				}
			}
		}
		f["mount_mode"] = make([]string, len(f["mount_path"]))
		f["mount_sub"] = make([]string, len(f["mount_path"]))
		f["mount_sub"][len(f["mount_sub"])-1] = "x"
		rec := s.Do(t, "POST", drawer+"/settings?open=storage", f)
		b := rec.Body.String()
		at := strings.Index(b, c.marked)
		mark := strings.Index(b, `aria-invalid="true"`)
		if rec.Code != 422 || !strings.Contains(b, c.says) || at < 0 || mark < at {
			t.Errorf("%v %v = %d, want %q marked from %s\n%s", c.srcs, c.paths, rec.Code, c.says, c.marked, b)
		}
		if c.marked != `aria-label="Source 1"` && at > 0 && strings.Contains(b[:at], `aria-invalid="true"`) {
			t.Errorf("%v %v: a row before the bad one is marked", c.srcs, c.paths)
		}
	}
	// a new volume is declared, then mounted next to a host path
	form["mount_src"], form["mount_path"], form["mount_mode"] = []string{"v:uploads", "+", "h"}, []string{"/data", "/cache", "/x"}, []string{"ro", "", ""}
	form["mount_new"], form["mount_host"], form["mount_sub"] = []string{"", "cache", ""}, []string{"", "", "/srv/x"}, []string{"", "", ""}
	rec = s.Do(t, "POST", drawer+"/settings?open=storage", form)
	if rec.Code != 200 {
		t.Fatalf("declared = %d\n%s", rec.Code, rec.Body)
	}
	// saved, the new volume row reads as the volume it became, not "+ New volume"
	if b := rec.Body.String(); strings.Contains(b, `value="+" data-k="n" selected`) {
		t.Errorf("a saved new-volume row still shows +")
	}
	// saved rows rest as one line of text
	for _, w := range []string{"uploads → /data", "· read-only", "/srv/x → /x"} {
		if !strings.Contains(rec.Body.String(), w) {
			t.Errorf("saved mounts lack %q", w)
		}
	}
	ts, err := s.Orch.Tiles(context.Background(), s.Tile.Env)
	if err != nil || len(ts) != 1 || ts[0].Volumes != "uploads:/data:ro\ncache:/cache\nhost:/srv/x:/x" {
		t.Errorf("stored = %+v %v", ts, err)
	}
}

// A domain row shows its certificate state and Check again now, which
// probes the host and draws the row again.
func TestDomainRowCertState(t *testing.T) {
	s := webtest.New(t)
	d, err := s.Orch.AttachDomain(context.Background(), s.Tile.ID, service.DomainSpec{Host: "app.acme.dev"})
	if err != nil {
		t.Fatal(err)
	}
	body := s.Do(t, "GET", drawer+"?tab=settings", nil).Body.String()
	if !strings.Contains(body, "ertificate") || !strings.Contains(body, "/domains/"+d.ID+"/recheck") {
		t.Fatalf("settings lacks the cert line\n%s", body)
	}
	rec := s.Do(t, "POST", drawer+"/domains/"+d.ID+"/recheck?open=network", nil)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "not checked yet") {
		t.Errorf("recheck = %d\n%s", rec.Code, rec.Body)
	}
}

// The add form's gate part: the password is picked from the env's names and
// saved as a reference; a typed value is refused. The row then reads "gate: user".
func TestAddDomainGate(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	if _, err := s.Orch.SetParams(ctx, service.ParamScope{Kind: "env", ID: s.Tile.Env}, []service.ParamEntry{{Collection: "gate", Name: "pw", Kind: "secret", Value: "s3cret"}}); err != nil {
		t.Fatal(err)
	}
	body := s.Do(t, "GET", drawer+"?tab=settings", nil).Body.String()
	if !strings.Contains(body, `name="gate_user"`) || !strings.Contains(body, "params.gate.pw") || strings.Contains(body, "s3cret") {
		t.Fatalf("form lacks the gate part\n%s", body)
	}
	rec := s.Do(t, "POST", drawer+"/domains?open=network", url.Values{"host": {"app.acme.dev"}, "port": {"80"}, "gate_user": {"alice"}, "gate_pw": {"hunter2"}})
	if rec.Code != 422 {
		t.Fatalf("a typed password = %d\n%s", rec.Code, rec.Body)
	}
	rec = s.Do(t, "POST", drawer+"/domains?open=network", url.Values{"host": {"app.acme.dev"}, "port": {"80"}, "gate_user": {"alice"}, "gate_pw": {"${{ params.gate.pw }}"}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "gate: alice") || strings.Contains(rec.Body.String(), "s3cret") {
		t.Fatalf("gated add = %d\n%s", rec.Code, rec.Body)
	}
}

// A gate password without a user is refused with what was typed kept, and the
// form offers the org block's names the env inherits, never their values.
func TestAddDomainGateNeedsUserAndInherits(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	if _, err := s.Orch.SetParams(ctx, service.ParamScope{Kind: "org", ID: s.Org}, []service.ParamEntry{{Collection: "gate", Name: "inherited", Kind: "secret", Value: "org-s3cret"}}); err != nil {
		t.Fatal(err)
	}
	body := s.Do(t, "GET", drawer+"?tab=settings", nil).Body.String()
	if !strings.Contains(body, "params.gate.inherited") || strings.Contains(body, "org-s3cret") {
		t.Fatalf("the inherited name is not offered, or a value leaked\n%s", body)
	}
	rec := s.Do(t, "POST", drawer+"/domains?open=network", url.Values{"host": {"app.acme.dev"}, "port": {"80"}, "gate_pw": {"${{ params.gate.inherited }}"}})
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), "Add a gate user") || strings.Contains(rec.Body.String(), "org-s3cret") {
		t.Fatalf("a password with no user = %d\n%s", rec.Code, rec.Body)
	}
}

// "Who can reach it": the row reads as text, a save writes through and allow,
// an address is staged without saving, an empty list is refused, and a
// non-admin cannot pick Direct while the server sends sites through the proxy.
func TestDomainAccess(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	d, err := s.Orch.AttachDomain(ctx, s.Tile.ID, service.DomainSpec{Host: "app.acme.dev"})
	if err != nil {
		t.Fatal(err)
	}
	at := drawer + "/domains/" + d.ID + "/access?open=network"
	if body := s.Do(t, "GET", drawer+"?tab=settings", nil).Body.String(); !strings.Contains(body, "Server default, anyone") || !strings.Contains(body, `hx-post="`+at+`"`) {
		t.Fatalf("read state\n%s", body)
	}
	stored := func() service.DomainExtras {
		ds, err := s.Orch.Domains(ctx, s.Tile.ID)
		if err != nil || len(ds) != 1 {
			t.Fatalf("domains = %v %v", ds, err)
		}
		var x service.DomainExtras
		if err := json.Unmarshal([]byte(ds[0].ProxyJSON), &x); err != nil {
			t.Fatal(err)
		}
		return x
	}
	// staging an address changes nothing stored and keeps the editor open
	rec := s.Do(t, "POST", at, url.Values{"op": {"add"}, "visitors_mode": {"only"}, "new_address": {"198.51.100.0/24"}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `name="address" value="198.51.100.0/24"`) || !strings.Contains(rec.Body.String(), "<details class=\"group/acc\" open") {
		t.Fatalf("stage = %d\n%s", rec.Code, rec.Body)
	}
	if x := stored(); x.Allow != nil {
		t.Fatalf("staging wrote %v", x.Allow)
	}
	// save
	rec = s.Do(t, "POST", at, url.Values{"through": {"proxy"}, "visitors_mode": {"only"}, "address": {"198.51.100.0/24", "${{ org.params.net.office }}"}})
	if rec.Code != 200 {
		t.Fatalf("save = %d\n%s", rec.Code, rec.Body)
	}
	if x := stored(); x.Through != "proxy" || len(x.Allow) != 2 {
		t.Fatalf("stored = %+v", x)
	}
	if body := s.Do(t, "GET", drawer+"?tab=settings", nil).Body.String(); !strings.Contains(body, "Trusted proxies, 2 addresses") {
		t.Errorf("read after save\n%s", body)
	}
	// a ref that names nothing shows on the row: the site answers nobody
	if rec = s.Do(t, "POST", at, url.Values{"through": {"proxy"}, "visitors_mode": {"only"}, "address": {"${{ org.params.net.nope }}"}}); rec.Code != 200 || !strings.Contains(rec.Body.String(), "Nobody can reach it:") {
		t.Fatalf("unresolved ref = %d\n%s", rec.Code, rec.Body)
	}
	if rec = s.Do(t, "POST", at, url.Values{"through": {"proxy"}, "visitors_mode": {"only"}, "address": {"198.51.100.0/24", "${{ org.params.net.office }}"}}); rec.Code != 200 {
		t.Fatalf("save = %d\n%s", rec.Code, rec.Body)
	}
	// an empty list is refused, in the editor, and stores nothing
	rec = s.Do(t, "POST", at, url.Values{"through": {"proxy"}, "visitors_mode": {"only"}})
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), "Add an address, or pick Anyone.") || stored().Allow == nil {
		t.Fatalf("empty list = %d\n%s", rec.Code, rec.Body)
	}
	// anyone clears the list
	if rec = s.Do(t, "POST", at, url.Values{"through": {""}, "visitors_mode": {"anyone"}, "address": {"1.2.3.4"}}); rec.Code != 200 {
		t.Fatalf("anyone = %d\n%s", rec.Code, rec.Body)
	}
	if x := stored(); x.Through != "" || x.Allow != nil {
		t.Fatalf("stored = %+v", x)
	}
	// the owner is no server admin: Direct is still theirs to pick under a proxy default
	if err := s.Orch.SetSettings(ctx, map[string]string{"sites_through": "proxy", "trusted_proxies": "10.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
	body := s.Do(t, "GET", drawer+"?tab=settings", nil).Body.String()
	if strings.Contains(body, "A server admin sets Direct.") || !strings.Contains(body, "Server default (trusted proxies)") {
		t.Errorf("direct hint\n%s", body)
	}
	rec = s.Do(t, "POST", at, url.Values{"through": {"direct"}, "visitors_mode": {"anyone"}})
	if rec.Code != 200 || stored().Through != "direct" {
		t.Fatalf("direct by a non-admin = %d\n%s", rec.Code, rec.Body)
	}
}

// "Allowed sources": the editor shows only where a tile has server ports,
// saves the stored list with no job, refuses an empty list or an IPv6 entry,
// and never clears a list by way of the host row's own form.
func TestPortAccess(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	at := drawer + "/ports/access?open=host"
	stored := func() string {
		ts, err := s.Orch.Tiles(ctx, s.Tile.Env)
		if err != nil {
			t.Fatal(err)
		}
		for _, tl := range ts {
			if tl.ID == s.Tile.ID {
				return tl.PublishedAllow
			}
		}
		t.Fatal("tile gone")
		return ""
	}
	// no server ports: nothing to limit, no editor
	if body := s.Do(t, "GET", drawer+"?tab=settings", nil).Body.String(); strings.Contains(body, "Allowed sources") {
		t.Fatalf("editor without ports\n%s", body)
	}
	if _, _, err := s.Orch.UpdateTile(ctx, s.Tile.ID, func(x *service.Tile) error { x.PublishedPorts = "5432:5432"; return nil }); err != nil {
		t.Fatal(err)
	}
	body := s.Do(t, "GET", drawer+"?tab=settings", nil).Body.String()
	if !strings.Contains(body, "Allowed sources") || !strings.Contains(body, `hx-post="`+at+`"`) || !strings.Contains(body, ">Anyone<") {
		t.Fatalf("read state\n%s", body)
	}
	// the host row's form never posts the list
	if strings.Contains(body, `name="fields" value="host_network lan`) && strings.Contains(body, "published_allow published_ports") {
		t.Errorf("host form carries published_allow")
	}
	// staging stores nothing
	rec := s.Do(t, "POST", at, url.Values{"op": {"add"}, "visitors_mode": {"only"}, "new_address": {"198.51.100.0/24"}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `name="address" value="198.51.100.0/24"`) || stored() != "" {
		t.Fatalf("stage = %d stored %q\n%s", rec.Code, stored(), rec.Body)
	}
	// save
	rec = s.Do(t, "POST", at, url.Values{"visitors_mode": {"only"}, "address": {"198.51.100.0/24", "${{ org.params.net.office }}"}})
	if rec.Code != 200 || stored() != "198.51.100.0/24\n${{ org.params.net.office }}" || strings.Contains(rec.Body.String(), "redeploy") {
		t.Fatalf("save = %d stored %q\n%s", rec.Code, stored(), rec.Body)
	}
	if body := s.Do(t, "GET", drawer+"?tab=settings", nil).Body.String(); !strings.Contains(body, "2 addresses") || !strings.Contains(body, "2 allowed sources") {
		t.Errorf("read after save\n%s", body)
	}
	// an empty list and an IPv6 entry are refused, in the editor
	rec = s.Do(t, "POST", at, url.Values{"visitors_mode": {"only"}})
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), "Add an address or pick Anyone.") || stored() == "" {
		t.Fatalf("empty = %d\n%s", rec.Code, rec.Body)
	}
	rec = s.Do(t, "POST", at, url.Values{"visitors_mode": {"only"}, "address": {"2001:db8::1"}})
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), "IPv6") || !strings.Contains(rec.Body.String(), "2001:db8::1") || stored() != "198.51.100.0/24\n${{ org.params.net.office }}" {
		t.Fatalf("ipv6 = %d\n%s", rec.Code, rec.Body)
	}
	// anyone is the word
	if rec = s.Do(t, "POST", at, url.Values{"visitors_mode": {"anyone"}}); rec.Code != 200 || stored() != "anyone" {
		t.Fatalf("anyone = %d stored %q", rec.Code, stored())
	}
	// a list that names nothing closes the ports, and the row says so
	if rec = s.Do(t, "POST", at, url.Values{"visitors_mode": {"only"}, "address": {"${{ org.params.net.nope }}"}}); rec.Code != 200 || !strings.Contains(rec.Body.String(), "Nobody can reach the ports:") {
		t.Fatalf("closed = %d\n%s", rec.Code, rec.Body)
	}
}

// "Internet access": read as text naming where an inherited value comes
// from, saved by the settings route, and Open is out for a non-admin under a
// server none (disabled, and refused if posted anyway).
func TestInternetAccess(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	at := drawer + "/settings?open=host"
	stored := func() string {
		ts, err := s.Orch.Tiles(ctx, s.Tile.Env)
		if err != nil {
			t.Fatal(err)
		}
		for _, tl := range ts {
			if tl.ID == s.Tile.ID {
				return tl.Internet
			}
		}
		t.Fatal("tile gone")
		return ""
	}
	body := s.Do(t, "GET", drawer+"?tab=settings", nil).Body.String()
	if !strings.Contains(body, "Internet access") || !strings.Contains(body, "Inherit (Open)") {
		t.Fatalf("read state\n%s", body)
	}
	if err := s.Orch.SetSettingDefaults(ctx, map[string]string{"internet": "none"}); err != nil {
		t.Fatal(err)
	}
	body = s.Do(t, "GET", drawer+"?tab=settings", nil).Body.String()
	if !strings.Contains(body, "Inherit (None)") || !strings.Contains(body, "from server") || !strings.Contains(body, "A server admin sets Open.") || !strings.Contains(body, "no internet") {
		t.Errorf("inherited none\n%s", body)
	}
	if rec := s.Do(t, "POST", at, url.Values{"fields": {"internet"}, "internet": {"open"}}); rec.Code != 422 || stored() != "" {
		t.Fatalf("open by a non-admin = %d, stored %q\n%s", rec.Code, stored(), rec.Body)
	}
	if rec := s.Do(t, "POST", at, url.Values{"fields": {"internet"}, "internet": {"none"}}); rec.Code != 200 || stored() != "none" {
		t.Fatalf("none = %d, stored %q\n%s", rec.Code, stored(), rec.Body)
	}
	adm := s.User(t, "root@acme.test", true)
	if rec := s.As(t, s.Session(t, adm), "POST", at, url.Values{"fields": {"internet"}, "internet": {"open"}}); rec.Code != 200 || stored() != "open" {
		t.Fatalf("open by an admin = %d, stored %q\n%s", rec.Code, stored(), rec.Body)
	}
}

// The Variables rows edit a value in place and add one; a credential-like
// name is plain; Raw shows the text; refs lists names for the popup.
func TestEnvRows(t *testing.T) {
	s := webtest.New(t)
	s.Do(t, "POST", drawer+"/env", url.Values{"env": {"GREETING=hi\nAPI_TOKEN=abc123"}})
	rec := s.Do(t, "POST", drawer+"/env?open=variables", url.Values{"var.GREETING": {"hello"}, "var.API_TOKEN": {"abc123"}, "new_name": {"URL"}, "new_value": {"${{ tile.api.url }}"}})
	b := rec.Body.String()
	for _, w := range []string{`value="hello"`, `name="var.API_TOKEN" value="abc123"`, "Not secret.", `aria-label="Delete URL"`, "reference"} {
		if rec.Code != 200 || !strings.Contains(b, w) {
			t.Fatalf("rows save lacks %q (%d)\n%s", w, rec.Code, b)
		}
	}
	if strings.Contains(b, `name="env"`) {
		t.Error("the rows form drew the raw text too")
	}
	rec = s.Do(t, "GET", drawer+"?tab=settings&open=variables&raw=1", nil)
	if b = rec.Body.String(); !strings.Contains(b, `name="env"`) || !strings.Contains(b, "GREETING=hello") {
		t.Errorf("raw = %d\n%s", rec.Code, b)
	}
	rec = s.Do(t, "POST", drawer+"/env?open=variables", url.Values{"new_name": {"9bad"}, "new_value": {"x"}})
	if rec.Code != 422 {
		t.Errorf("bad name = %d", rec.Code)
	}
	rec = s.Do(t, "GET", drawer+"/refs", nil)
	if b = rec.Body.String(); rec.Code != 200 || !strings.Contains(b, `data-ref="stackr.PROXY_IP"`) || !strings.Contains(b, `data-ref="self.url"`) {
		t.Errorf("refs = %d\n%s", rec.Code, b)
	}
}

// A stale drawer writes back only the rows it changed, a new name that
// exists is refused, and × keeps the other typed edits.
func TestEnvRowsStaleDupAndDrop(t *testing.T) {
	s := webtest.New(t)
	s.Do(t, "POST", drawer+"/env", url.Values{"env": {"A=1\nB=2\nC=3"}})
	// the drawer drew A=1 B=2; another save has since made A=9
	s.Do(t, "POST", drawer+"/env", url.Values{"env": {"A=9\nB=2\nC=3"}})
	rec := s.Do(t, "POST", drawer+"/env?open=variables", url.Values{
		"var.A": {"1"}, "orig.A": {"1"}, "var.B": {"20"}, "orig.B": {"2"}})
	if b := rec.Body.String(); rec.Code != 200 || !strings.Contains(b, `name="var.A" value="9"`) || !strings.Contains(b, `name="var.B" value="20"`) {
		t.Fatalf("stale save = %d\n%s", rec.Code, b)
	}
	rec = s.Do(t, "POST", drawer+"/env?open=variables", url.Values{"new_name": {"A"}, "new_value": {"x"}})
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), "already exists") {
		t.Fatalf("duplicate new_name = %d", rec.Code)
	}
	rec = s.Do(t, "POST", drawer+"/env?open=variables", url.Values{"drop": {"C"}, "var.B": {"21"}, "orig.B": {"20"}})
	if b := rec.Body.String(); rec.Code != 200 || !strings.Contains(b, `name="var.B" value="21"`) || strings.Contains(b, `name="var.C"`) {
		t.Fatalf("drop = %d\n%s", rec.Code, b)
	}
}

// The tile drawer has an Internet access section.
func TestInternetAccessSection(t *testing.T) {
	s := webtest.New(t)
	marker := "Inherit (Open)"
	if b := s.Do(t, "GET", drawer+"?tab=settings", nil).Body.String(); !strings.Contains(b, marker) {
		t.Fatalf("no internet section\n%s", b)
	}
}

// The name field says a rename takes the site offline only while the tile's
// approval covers a forward auth host one of its domains uses.
func TestRenameHintOnlyWhenItCutsTheSite(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	const hint = "Renaming takes this site offline until an admin approves it again."
	form := func() string { return s.Do(t, "GET", drawer+"?tab=settings", nil).Body.String() }
	if body := form(); strings.Contains(body, hint) || !strings.Contains(body, `<div id="live-rename-cuts">`) {
		t.Fatal("a tile with no forward auth shows the hint, or the always present element is missing")
	}
	if _, err := s.Orch.AttachDomain(ctx, s.Tile.ID, service.DomainSpec{Host: "app.acme.dev", Extras: service.DomainExtras{ForwardAuth: &service.ForwardAuth{URL: "http://10.1.2.3:9091/verify"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Orch.Deploy(ctx, s.Tile.ID); err != nil {
		t.Fatal(err)
	}
	var g service.HostGrant
	for range 500 {
		if g, _ = s.Orch.HostGrant(ctx, s.Tile.Stack); len(g.Pending) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(g.Pending) == 0 || strings.Contains(form(), hint) {
		t.Fatalf("asked but not approved: pending %v, hint shown", g.Pending)
	}
	root := s.User(t, "root@x.test", true)
	if _, err := s.Orch.ApproveHostGrant(ctx, s.Tile.Stack, root, g.Pending, nil); err != nil {
		t.Fatal(err)
	}
	body := form()
	at := strings.Index(body, hint)
	name, form2 := strings.Index(body, `name="name"`), strings.Index(body, `hx-post="`+drawer+`/rename?open=general"`)
	if !strings.Contains(body, `hx-select-oob="#live-rename-cuts"`) {
		t.Fatal("the domains span does not pick the hint up")
	}
	if at < 0 || at < name || name < form2 || strings.Count(body, hint) != 1 {
		t.Fatalf("hint at %d, name field at %d, form at %d\n%s", at, name, form2, body)
	}
}

// A refused value in the Add domain form shows its reason under its own
// field, not at the bottom of the form.
func TestAddDomainRefusalUnderItsField(t *testing.T) {
	s := webtest.New(t)
	setPort(t, s, 80)
	for _, c := range []struct {
		form  url.Values
		field string
		text  string
	}{
		{url.Values{"host": {"a.example.com"}, "port": {"80"}, "path": {"/a*"}}, "path", "a path starts with /"},
		{url.Values{"host": {"bad host"}, "port": {"80"}}, "host", "is not a host name"},
		{url.Values{"host": {"a.example.com"}, "port": {"70000"}}, "port", "must be 1 to 65535"},
		{url.Values{"host": {"a.example.com"}, "port": {"80"}, "gate_user": {"a:b"}}, "gate_pw", "Pick the gate password"},
	} {
		rec := s.Do(t, "POST", drawer+"/domains?open=network", c.form)
		m := regexp.MustCompile(`id="error-` + c.field + `" data-has-error="true"[^>]*>([^<]*)`).FindStringSubmatch(rec.Body.String())
		if rec.Code != 422 || m == nil || !strings.Contains(m[1], c.text) {
			t.Errorf("%s: %d, the field says %q, want %q", c.field, rec.Code, m, c.text)
		}
	}
}

// An error under a field of the collapsed More part opens that part.
func TestAddDomainMoreOpensOnItsError(t *testing.T) {
	s := webtest.New(t)
	setPort(t, s, 80)
	rec := s.Do(t, "POST", drawer+"/domains?open=network", url.Values{"host": {"a.example.com"}, "port": {"80"}, "gate_pw": {"x"}})
	body := rec.Body.String()
	if rec.Code != 422 || !strings.Contains(body, `id="error-gate_user" data-has-error="true"`) {
		t.Fatalf("no gate user error: %d", rec.Code)
	}
	if !regexp.MustCompile(`<details class="text-sm"[^>]* open`).MatchString(body) {
		t.Error("the More part is closed over an error inside it")
	}
}
