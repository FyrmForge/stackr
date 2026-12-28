package placement_test

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/hamr/pkg/server"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
	"github.com/FyrmForge/stackr/internal/web"
	"github.com/FyrmForge/stackr/internal/web/render"
)

type browser struct {
	env     *servicetest.Env
	h       http.Handler
	session string
}

func newBrowser(t *testing.T, role string) browser {
	t.Helper()
	return browserFor(t, servicetest.New(t), role)
}

func browserFor(t *testing.T, env *servicetest.Env, role string) browser {
	t.Helper()
	srv, err := server.New(server.WithDevMode(true))
	if err != nil {
		t.Fatal(err)
	}
	web.RegisterRoutes(srv, &web.Deps{Orch: env.Orch, Access: middleware.NewAccess(env.Orch), DevMode: true})
	org := env.Org(t, "acme")
	u := env.User(t, role+"@acme.test", role == "admin")
	if role != "admin" {
		env.Member(t, org, u, role)
	}
	return browser{env, srv.Echo(), env.Session(t, u)}
}

func (b browser) do(t *testing.T, method, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("HX-Request", "true")
	req.Header.Set("X-CSRF-Token", "tok")
	req.AddCookie(&http.Cookie{Name: "__Host-csrf", Value: "tok"})
	req.AddCookie(&http.Cookie{Name: b.env.Orch.Sessions().CookieName(), Value: b.session})
	rec := httptest.NewRecorder()
	b.h.ServeHTTP(rec, req)
	return rec
}

// An owner sees and saves the org's placement; a viewer sees it read-only.
func TestOrgPlacement(t *testing.T) {
	b := newBrowser(t, "owner")
	rec := b.do(t, "GET", "/acme/-/placement", nil)
	body := rec.Body.String()
	for _, want := range []string{`id="placement"`, "Runs on", "Ingress", "Exits", `hx-post="/acme/-/placement/pin"`, "Inherit: out through the placement the app runs on."} {
		if rec.Code != http.StatusOK || !strings.Contains(body, want) {
			t.Fatalf("missing %q in %d\n%s", want, rec.Code, body)
		}
	}
	// a node nobody opened to the org is refused, with the reason shown
	rec = b.do(t, "POST", "/acme/-/placement/pin", url.Values{"placement": {"nope"}})
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "not open to this organization") {
		t.Errorf("pin on a closed node = %d\n%s", rec.Code, rec.Body.String())
	}
	if rec = b.do(t, "POST", "/acme/-/placement/exits/add", url.Values{"placement": {"own"}}); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `name="placement" value="own"`) {
		t.Errorf("add own rung = %d\n%s", rec.Code, rec.Body.String())
	}

	v := newBrowser(t, "viewer")
	body = v.do(t, "GET", "/acme/-/placement", nil).Body.String()
	if !strings.Contains(body, "Runs on") || strings.Contains(body, "/placement/pin") {
		t.Errorf("viewer got a write form\n%s", body)
	}
	if rec = v.do(t, "POST", "/acme/-/placement/pin", url.Values{"placement": {""}}); rec.Code == http.StatusOK {
		t.Error("a viewer saved a pin")
	}
}

// A node nobody opened to the org never shows in its tab, at any level, and
// the old move routes are gone (a pin change goes through the pin).
func TestNoNodeNames(t *testing.T) {
	b := newBrowser(t, "owner")
	b.env.Worker(t, "hidden-h4", "iss")
	for _, p := range []string{"/acme/-/placement"} {
		rec := b.do(t, "GET", p, nil)
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "hidden-h4") {
			t.Errorf("GET %s = %d, names a node the org may not use\n%s", p, rec.Code, rec.Body)
		}
	}
	if rec := b.do(t, "POST", "/acme/-/placement/move-all", url.Values{}); rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("move-all = %d, want it gone", rec.Code)
	}
}

// A stack pin that puts an env on another node answers with the move dialog:
// the env's line, its checks, and a confirm typed with the stack's slug that
// posts back to the pin route.
func TestFirstPlacementPinDoesNotOpenMoveDialog(t *testing.T) {
	b := newBrowser(t, "owner")
	org, err := b.env.Store.Orgs.GetBySlug(t.Context(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	env := b.env.Tile(t, org.ID).Env
	worker := b.env.Worker(t, "first-worker", "issuer")
	admin := &service.Principal{Access: authz.User{ID: "a", Active: true, Admin: true}}
	if _, err := b.env.Orch.CreatePlacement(t.Context(), admin, service.PlacementSpec{Name: "first", Node: "first-worker", OpenToAll: true}); err != nil {
		t.Fatal(err)
	}
	rec := b.do(t, "POST", "/acme/shop/dev/-/placement/pin", url.Values{"placement": {"first"}})
	body := rec.Body.String()
	if rec.Code != http.StatusOK || strings.Contains(body, "Start move") || !strings.Contains(body, "first") {
		t.Fatalf("first placement = %d %s", rec.Code, body)
	}
	e, err := b.env.Store.Environments.Get(t.Context(), env)
	if err != nil || e.NodeID != worker {
		t.Fatalf("first placement node = %q, %v", e.NodeID, err)
	}
}

func TestStackPinMoveDialog(t *testing.T) {
	b, router := moveBrowser(t)
	og, err := b.env.Store.Orgs.GetBySlug(t.Context(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	controller, err := b.env.Store.Nodes.GetByRole(t.Context(), "controller")
	if err != nil {
		t.Fatal(err)
	}
	router.Set(controller.ID, b.env.InterruptedMoveSource(t, b.env.Tile(t, og.ID), nil))
	router.Set(b.env.Worker(t, "w9", "iss"), servicetest.New(t).Docker)
	adm := &service.Principal{Access: authz.User{ID: "a", Active: true, Admin: true}}
	if _, err := b.env.Orch.CreatePlacement(t.Context(), adm, service.PlacementSpec{Name: "far", Node: "w9", OpenToAll: true}); err != nil {
		t.Fatal(err)
	}
	rec := b.do(t, "POST", "/acme/shop/-/placement/pin", url.Values{"placement": {"far"}})
	body := rec.Body.String()
	body = html.UnescapeString(body)
	for _, want := range []string{`"review":"`, "acme/shop/dev", "Moves from default to far", "/acme/shop/-/placement/pin", `word="shop"`, "Move shop to far?"} {
		if !strings.Contains(body, want) {
			t.Errorf("dialog lacks %q (%d)\n%s", want, rec.Code, body)
		}
	}
	if st, _ := b.env.Store.Stacks.GetBySlug(t.Context(), og.ID, "shop"); st.PlacementID != nil {
		t.Error("the pin was written before the move was confirmed")
	}
}

// A member deploys but never moves an env: the tab is read-only and every
// placement write is refused, at each scope, as on the API.
func TestMemberCannotPin(t *testing.T) {
	m := newBrowser(t, "member")
	og, err := m.env.Store.Orgs.GetBySlug(t.Context(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	m.env.Tile(t, og.ID)
	body := m.do(t, "GET", "/acme/shop/-/placement", nil).Body.String()
	if !strings.Contains(body, "Runs on") || strings.Contains(body, "/placement/pin") {
		t.Errorf("member got a write form\n%s", body)
	}
	for _, p := range []string{
		"/acme/-/placement/pin", "/acme/shop/-/placement/pin", "/acme/shop/dev/-/placement/pin", "/acme/shop/dev/-/placement/move",
		"/acme/shop/dev/-/placement/move/review", "/acme/shop/dev/-/placement/move/start", "/acme/shop/dev/-/placement/move/cancel",
		"/acme/shop/dev/-/placement/ingress",
	} {
		if rec := m.do(t, "POST", p, url.Values{"placement": {"default"}}); rec.Code != http.StatusForbidden {
			t.Errorf("member POST %s = %d, want 403", p, rec.Code)
		}
	}
}

func moveBrowser(t *testing.T) (browser, *service.DockerRouter) {
	seed := servicetest.New(t)
	router := service.NewRouter(nil)
	ctx := t.Context()
	nodes, err := seed.Store.Nodes.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range nodes {
		router.Set(node.ID, seed.Docker)
	}
	if err := seed.Orch.Close(); err != nil {
		t.Fatal(err)
	}
	env := servicetest.NewWith(t, []service.Option{service.WithDocker(router)}, func(cfg *service.Config) {
		cfg.DBPath, cfg.DataDir = seed.Config.DBPath, seed.Config.DataDir
	})
	return browserFor(t, env, "owner"), router
}

func occupiedMoveBrowser(t *testing.T) (browser, string) {
	t.Helper()
	b, router := moveBrowser(t)
	ctx := t.Context()
	og, err := b.env.Store.Orgs.GetBySlug(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	tile := b.env.Tile(t, og.ID)
	if err := b.env.Orch.FinishServerSetup(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := b.env.Store.Tiles.Delete(ctx, tile.ID); err != nil {
		t.Fatal(err)
	}
	// A deployed release makes the env occupied, so the pin must review a move.
	deployed, err := b.env.Store.Environments.Get(ctx, tile.Env)
	if err != nil {
		t.Fatal(err)
	}
	release := b.env.Release(t, tile.Stack, 1)
	deployed.ReleaseID = &release
	if err := b.env.Store.Environments.Update(ctx, deployed); err != nil {
		t.Fatal(err)
	}
	router.Set(b.env.Worker(t, "internal-worker-id", "issuer"), b.env.Docker)
	adm := &service.Principal{Access: authz.User{ID: "a", Active: true, Admin: true}}
	if _, err := b.env.Orch.CreatePlacement(ctx, adm, service.PlacementSpec{Name: "far", Node: "internal-worker-id", OpenToAll: true}); err != nil {
		t.Fatal(err)
	}
	return b, tile.Env
}

func moveReviewForm(t *testing.T, rec *httptest.ResponseRecorder) url.Values {
	t.Helper()
	match := regexp.MustCompile(`hx-vals="([^"]*review[^"]*)"`).FindStringSubmatch(rec.Body.String())
	var vals map[string]string
	if rec.Code != http.StatusOK || len(match) != 2 || json.Unmarshal([]byte(html.UnescapeString(match[1])), &vals) != nil || vals["review"] == "" {
		t.Fatalf("missing move review: %d %s", rec.Code, rec.Body)
	}
	form := url.Values{}
	for k, v := range vals {
		form.Set(k, v)
	}
	return form
}

func TestBackupEnvironmentMoveReview(t *testing.T) {
	b, _ := occupiedMoveBrowser(t)
	const route = "/acme/shop/dev/-/placement"
	rec := b.do(t, "POST", route+"/move/review", url.Values{"placement": {"far"}})
	body := rec.Body.String()
	for _, want := range []string{"Move dev to far?", "The environment is unavailable during the move.", "Start move", route + "/move/start"} {
		if rec.Code != http.StatusOK || !strings.Contains(body, want) {
			t.Fatalf("review lacks %q (%d)\n%s", want, rec.Code, body)
		}
	}
	if strings.Contains(body, "internal-worker-id") {
		t.Fatal("review disclosed the destination node")
	}
	form := moveReviewForm(t, rec)
	if form.Get("pin") != "" {
		t.Fatal("a plain move review carried pin intent")
	}
	form.Set("keep_dns", "true")
	rec = b.do(t, "POST", route+"/move/start", form)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "Review it again") {
		t.Fatalf("changed choice after review = %d\n%s", rec.Code, rec.Body)
	}
	form.Set("keep_dns", "false")
	rec = b.do(t, "POST", route+"/move/start", form)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("HX-Redirect"), "tab=moving") {
		t.Fatalf("start = %d %s\n%s", rec.Code, rec.Header().Get("HX-Redirect"), rec.Body)
	}
	rec = b.do(t, "GET", route+"/move/status", nil)
	body = rec.Body.String()
	for _, want := range []string{"Move to far", "Start and verify the destination", `sse-swap="move"`, "Job log"} {
		if rec.Code != http.StatusOK || !strings.Contains(body, want) {
			t.Fatalf("progress lacks %q (%d)\n%s", want, rec.Code, body)
		}
	}
	if strings.Contains(body, "Back up source volumes") || strings.Contains(body, "Restore on the destination") {
		t.Fatal("a move without volumes displayed backup or restore steps")
	}
	if strings.Contains(body, "internal-worker-id") || strings.Contains(body, "every 2s") {
		t.Fatal("progress used a node name or browser polling")
	}
	log := regexp.MustCompile(`href="([^"]+/jobs/[^"]+)"`).FindStringSubmatch(body)
	if len(log) != 2 {
		t.Fatal("progress did not link to its job log")
	}
	if res := b.do(t, "GET", html.UnescapeString(log[1]), nil); res.Code != http.StatusOK {
		t.Fatalf("move job log = %d", res.Code)
	}
	// The same view is streamed from durable state for other open panels.
	sctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	timer := time.AfterFunc(200*time.Millisecond, cancel)
	defer timer.Stop()
	req := httptest.NewRequestWithContext(sctx, "GET", route+"/move/events?view=progress", nil)
	req.AddCookie(&http.Cookie{Name: b.env.Orch.Sessions().CookieName(), Value: b.session})
	stream := httptest.NewRecorder()
	b.h.ServeHTTP(stream, req)
	if !strings.Contains(stream.Body.String(), "event: move") || !strings.Contains(stream.Body.String(), "Move to far") {
		t.Fatalf("move stream = %d\n%s", stream.Code, stream.Body)
	}
}

// A kept volume that the move leaves on the source is named in the review.
func TestBackupEnvironmentMoveReviewNamesKeptVolumes(t *testing.T) {
	b, envID := occupiedMoveBrowser(t)
	const route = "/acme/shop/dev/-/placement"
	review := func() string {
		rec := b.do(t, "POST", route+"/move/review", url.Values{"placement": {"far"}})
		if rec.Code != http.StatusOK {
			t.Fatalf("review = %d\n%s", rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	if body := review(); strings.Contains(body, "Kept volumes stay on") {
		t.Fatalf("a review without kept volumes names some\n%s", body)
	}
	ctx := t.Context()
	// A kept volume needs a storage node to stay on.
	nodes, err := b.env.Store.Nodes.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range nodes {
		if n.Name == "internal-worker-id" {
			n.Tags = `["storage"]`
			if err := b.env.Store.Nodes.Update(ctx, n); err != nil {
				t.Fatal(err)
			}
		}
	}
	v, err := b.env.Store.Volumes.Get(ctx, b.env.Volume(t, "env", envID, "old"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	v.OrphanedAt = &now
	if err := b.env.Store.Volumes.Update(ctx, v); err != nil {
		t.Fatal(err)
	}
	if body := review(); !regexp.MustCompile(`Kept volumes stay on [^<]*: old\.`).MatchString(body) {
		t.Fatalf("review lacks the kept volume\n%s", body)
	}
}

// Pinning an env that holds data opens the backup move review. Its start
// keeps the pin intent, so the move saves the pin; without it the review fails.
func TestBackupEnvironmentPinMoveSavesPin(t *testing.T) {
	b, envID := occupiedMoveBrowser(t)
	const route = "/acme/shop/dev/-/placement"
	review := func(rec *httptest.ResponseRecorder) url.Values {
		t.Helper()
		form := moveReviewForm(t, rec)
		if form.Get("pin") != "true" || !strings.Contains(rec.Body.String(), route+"/move/start") {
			t.Fatalf("missing pin confirmation: %s", rec.Body)
		}
		return form
	}
	// Both pin routes open the same pin review.
	first := review(b.do(t, "POST", route+"/move", url.Values{"placement": {"far"}, "confirm": {"dev"}}))
	review(b.do(t, "POST", route+"/pin", url.Values{"placement": {"far"}}))
	// Changing an option reviews again and keeps the pin intent.
	form := review(b.do(t, "POST", route+"/move/review", url.Values{"placement": {"far"}, "pin": {"true"}, "keep_dns": {"true"}}))
	if form.Get("keep_dns") != "true" || form.Get("review") == first.Get("review") {
		t.Fatalf("option change kept the old review: %v", form)
	}
	form.Del("pin")
	if rec := b.do(t, "POST", route+"/move/start", form); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a pin review started a plain move = %d\n%s", rec.Code, rec.Body)
	}
	form.Set("pin", "true")
	if rec := b.do(t, "POST", route+"/move/start", form); rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("HX-Redirect"), "tab=moving") {
		t.Fatalf("start = %d %s\n%s", rec.Code, rec.Header().Get("HX-Redirect"), rec.Body)
	}
	b.env.WaitForEnvPin(t, envID, "far")
}

func TestBackupEnvironmentMoveRecoveryReloadAndSSE(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	seed := servicetest.New(t)
	dest := servicetest.New(t)
	controller, err := seed.Store.Nodes.GetByRole(ctx, "controller")
	if err != nil {
		t.Fatal(err)
	}
	router := service.NewRouter(nil)
	router.Set(controller.ID, seed.Docker)
	if err := seed.Orch.Close(); err != nil {
		t.Fatal(err)
	}
	env := servicetest.NewWith(t, []service.Option{service.WithDocker(router)}, func(cfg *service.Config) {
		cfg.DBPath, cfg.DataDir = seed.Config.DBPath, seed.Config.DataDir
	})
	admin := browserFor(t, env, "admin")
	org, err := env.Store.Orgs.GetBySlug(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	seeded := env.Tile(t, org.ID)
	if err := env.Orch.FinishServerSetup(ctx, nil); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}, 1), make(chan struct{})
	releaseJob := sync.OnceFunc(func() { close(release) })
	defer releaseJob()
	router.Set(controller.ID, env.InterruptedMoveSource(t, seeded, func(jobCtx context.Context) error {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return errors.New("source inspection failed")
		case <-ctx.Done():
			return ctx.Err()
		case <-jobCtx.Done():
			return jobCtx.Err()
		}
	}))
	router.Set(env.Worker(t, "move-worker", "issuer"), dest.Docker)
	adm := &service.Principal{Access: authz.User{ID: "a", Active: true, Admin: true}}
	if _, err := env.Orch.CreatePlacement(ctx, adm, service.PlacementSpec{Name: "far", Node: "move-worker", OpenToAll: true}); err != nil {
		t.Fatal(err)
	}
	const route = "/acme/shop/dev/-/placement"
	plan := admin.do(t, "POST", route+"/move/review", url.Values{"placement": {"far"}})
	form := moveReviewForm(t, plan)
	start := admin.do(t, "POST", route+"/move/start", form)
	if start.Code != http.StatusOK || !strings.Contains(start.Header().Get("HX-Redirect"), "tab=moving") {
		t.Fatalf("start = %d %s", start.Code, start.Body)
	}
	var status *service.MoveStatus
	for {
		status, err = env.Orch.BackupEnvMoveStatus(ctx, seeded.Env, "")
		if err != nil {
			t.Fatal(err)
		}
		if status != nil && status.RecoveryAction == service.BackupMoveResume {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("move did not enter recovery: %+v", status)
		case <-time.After(10 * time.Millisecond):
		}
	}
	failed := admin.do(t, "GET", route+"/move/status", nil)
	if failed.Code != http.StatusOK || !strings.Contains(failed.Body.String(), "Verify and continue the move") {
		t.Fatalf("admin recovery controls = %d %s", failed.Code, failed.Body)
	}
	ownerID := env.User(t, "move-owner@acme.test", false)
	env.Member(t, org.ID, ownerID, "owner")
	owner := browser{env, admin.h, env.Session(t, ownerID)}
	if noControl := owner.do(t, "GET", route+"/move/status", nil); strings.Contains(noControl.Body.String(), "Verify and continue the move") {
		t.Fatal("owner saw server admin recovery")
	}
	recoverForm := url.Values{
		"move_id": {status.Move.ID}, "job_id": {status.JobID}, "step": {status.MoveStep},
		"action": {string(status.RecoveryAction)}, "confirmed": {"true"},
	}
	if got := owner.do(t, "POST", route+"/move/recover", recoverForm); got.Code != http.StatusForbidden {
		t.Fatalf("owner recovery = %d %s", got.Code, got.Body)
	}
	startRecovery := admin.do(t, "POST", route+"/move/recover", recoverForm)
	if startRecovery.Code != http.StatusOK || !strings.Contains(startRecovery.Body.String(), "Checking recovery on both nodes") {
		t.Fatalf("recovery = %d %s", startRecovery.Code, startRecovery.Body)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("recovery did not inspect the source")
	}
	reload := admin.do(t, "GET", route+"/move/status", nil)
	if reload.Code != http.StatusOK || !strings.Contains(reload.Body.String(), "Checking recovery on both nodes") ||
		strings.Contains(reload.Body.String(), "Verify and continue the move") {
		t.Fatalf("reloaded pending recovery = %d %s", reload.Code, reload.Body)
	}
	streamCtx, stopStream := context.WithCancel(ctx)
	defer stopStream()
	req := httptest.NewRequestWithContext(streamCtx, "GET", route+"/move/events?view=progress", nil)
	req.AddCookie(&http.Cookie{Name: env.Orch.Sessions().CookieName(), Value: admin.session})
	events := &moveStreamRecorder{ResponseRecorder: httptest.NewRecorder(), frames: make(chan string, 8)}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		admin.h.ServeHTTP(events, req)
	}()
	for _, expected := range []string{
		"Checking recovery on both nodes", "Move needs attention.",
	} {
		for received := false; !received; {
			select {
			case body := <-events.frames:
				received = strings.Contains(body, "event: move") && strings.Contains(body, expected)
			case <-ctx.Done():
				latest, _ := env.Orch.BackupEnvMoveStatus(context.WithoutCancel(ctx), seeded.Env, status.Move.ID)
				if latest != nil {
					current, _ := env.Orch.GetJob(context.WithoutCancel(ctx), latest.JobID)
					t.Fatalf("recovery SSE did not show %q: step %s phase %s job %s %s", expected, latest.MoveStep, latest.Move.Phase, current.State, current.Error)
				}
				t.Fatalf("recovery SSE did not show %q", expected)
			}
		}
		releaseJob()
	}
	stopStream()
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("recovery SSE did not close")
	}
}

func TestMovePromotionProgressReloadAndSSE(t *testing.T) {
	b := newBrowser(t, "owner")
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	org, err := b.env.Store.Orgs.GetBySlug(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	env := b.env.Tile(t, org.ID)
	if err := b.env.Orch.FinishServerSetup(ctx, nil); err != nil {
		t.Fatal(err)
	}
	release := b.env.Release(t, env.Stack, 17)
	target := b.env.Worker(t, "move-worker", "issuer")
	const page = "/acme/shop/dev"
	const base = page + "/-/placement"
	openStream := func(path string) <-chan string {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, "GET", path, nil)
		req.AddCookie(&http.Cookie{Name: b.env.Orch.Sessions().CookieName(), Value: b.session})
		rec := &moveStreamRecorder{ResponseRecorder: httptest.NewRecorder(), frames: make(chan string, 8)}
		done := make(chan struct{})
		go func() {
			defer close(done)
			b.h.ServeHTTP(rec, req)
		}()
		t.Cleanup(func() {
			cancel()
			<-done
		})
		return rec.frames
	}
	waitFor := func(frames <-chan string, expected string) {
		t.Helper()
		for {
			select {
			case frame := <-frames:
				if strings.Contains(frame, expected) {
					return
				}
			case <-ctx.Done():
				t.Fatalf("SSE never showed %q", expected)
			}
		}
	}
	secondTab := openStream(render.ReleaseMoveEvents(base, release, ""))
	move, finish := b.env.RunningMovePromotion(t, env.Env, release, target, 17)
	if rec := b.do(t, http.MethodGet, base+"/move/repair-review?"+url.Values{"move_id": {move}}.Encode(), nil); rec.Code != http.StatusForbidden {
		t.Fatalf("owner could review release repair: %d %s", rec.Code, rec.Body)
	}
	waitFor(secondTab, "event: promotion")
	review := b.do(t, "GET", page+"/-/drawer?tab=releases&plan="+release, nil)
	fragment := render.MoveStatusURL(base, move)
	if review.Code != http.StatusOK || !strings.Contains(review.Body.String(), fragment) || strings.Contains(review.Body.String(), "Starting move and promote") {
		t.Fatalf("opened release review = %d %s", review.Code, review.Body)
	}
	req := httptest.NewRequestWithContext(ctx, "GET", render.MoveProgressURL(page, env.Env, move), nil)
	req.AddCookie(&http.Cookie{Name: b.env.Orch.Sessions().CookieName(), Value: b.session})
	reload := httptest.NewRecorder()
	b.h.ServeHTTP(reload, req)
	if reload.Code != http.StatusOK || !strings.Contains(reload.Body.String(), fragment) {
		t.Fatalf("reloaded move = %d %s", reload.Code, reload.Body)
	}
	stream := openStream(base + "/move/events?view=progress&move_id=" + move)
	waitFor(stream, "Promoting release 17.")
	finish()
	waitFor(stream, "Release 17 was promoted.")
	final := b.do(t, "GET", fragment, nil)
	if final.Code != http.StatusOK || !strings.Contains(final.Body.String(), "Release 17 was promoted.") {
		t.Fatalf("reloaded result = %d %s", final.Code, final.Body)
	}
}

type moveStreamRecorder struct {
	*httptest.ResponseRecorder
	frames chan string
}

func (r *moveStreamRecorder) Flush() {
	r.ResponseRecorder.Flush()
	select {
	case r.frames <- r.Body.String():
	default:
	}
}

func TestMoveBackupRetentionHistoryAndSSE(t *testing.T) {
	b := newBrowser(t, "admin")
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	org, err := b.env.Store.Orgs.GetBySlug(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	seeded := b.env.Tile(t, org.ID)
	if err := b.env.Orch.FinishServerSetup(ctx, nil); err != nil {
		t.Fatal(err)
	}
	_, runID := b.env.CompletedMoveArchive(t, org.ID, seeded.Env)
	b.env.CompletedMoveArchive(t, org.ID, seeded.Env)
	const base = "/acme/shop/dev/-/placement"
	const completed = "Backup uploads completed"
	const scheduled = "Move backups eligible for deletion after"
	const expiring = "Backup deletion in progress"
	const deleted = "Move backups deleted"
	const statusURL = base + "/move/status"

	sse := httptest.NewRequestWithContext(ctx, http.MethodGet, base+"/move/events?view=progress", nil)
	sse.AddCookie(&http.Cookie{Name: b.env.Orch.Sessions().CookieName(), Value: b.session})
	live := &moveStreamRecorder{ResponseRecorder: httptest.NewRecorder(), frames: make(chan string, 8)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.h.ServeHTTP(live, sse)
	}()
	defer func() {
		cancel()
		<-done
	}()
	waitFrame := func(contains string) string {
		t.Helper()
		for {
			select {
			case frame := <-live.frames:
				if strings.Contains(frame, contains) {
					return frame
				}
			case <-ctx.Done():
				t.Fatalf("backup retention %q did not reach the other tab", contains)
			}
		}
	}
	if got := strings.Count(waitFrame(completed), completed); got != 2 {
		t.Fatalf("initial stream shows %d moves with completed uploads, want 2", got)
	}

	run, err := b.env.Store.BackupRuns.Get(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	prefix := run.ObjectKey[:strings.LastIndex(run.ObjectKey, "/")]
	due := time.Now().UTC().Truncate(time.Second).Add(7 * 24 * time.Hour)
	if err := b.env.Store.BackupRuns.ScheduleMoveExpiry(ctx, runID, seeded.Env, org.ID+"/"+seeded.Stack, prefix, "synthetic-location", due); err != nil {
		t.Fatal(err)
	}
	if frame := waitFrame(scheduled); !strings.Contains(frame, scheduled+" <local-time") ||
		!strings.Contains(frame, due.Format(time.RFC3339)) {
		t.Fatalf("scheduled status did not separate the label and due date: %s", frame)
	}

	if err := b.env.Store.BackupRuns.SetMoveArchiveExpiring(ctx, runID); err != nil {
		t.Fatal(err)
	}
	waitFrame(expiring)
	removedAt := due.Add(time.Hour)
	if err := b.env.Store.BackupRuns.SetMoveArchiveDeleted(ctx, runID, removedAt); err != nil {
		t.Fatal(err)
	}
	if frame := waitFrame(deleted); !strings.Contains(frame, deleted+" <local-time") ||
		!strings.Contains(frame, removedAt.Format(time.RFC3339)) {
		t.Fatalf("deleted status did not separate the label and deletion time: %s", frame)
	}
	if rec := b.do(t, http.MethodGet, statusURL, nil); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), deleted) || !strings.Contains(rec.Body.String(), completed) ||
		strings.Contains(rec.Body.String(), "/archive-release") || strings.Contains(rec.Body.String(), scheduled) {
		t.Fatalf("reloaded status lost retention history or exposed the old action: %d %s", rec.Code, rec.Body)
	}
}
