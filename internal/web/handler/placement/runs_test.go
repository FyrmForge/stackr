package placement_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/service"
)

// seedStuck leaves an unfinished move of dev with no job behind it.
func seedStuck(t *testing.T, b browser, envID string) {
	t.Helper()
	err := b.env.Store.Moves.Create(context.Background(), service.EnvMove{
		ID: "m1", EnvID: envID, FromNode: "a", ToNode: "b", Live: true, Phase: "syncing",
		StartedAt: time.Now(), Error: "the target did not answer",
	})
	if err != nil {
		t.Fatal(err)
	}
}

func seedEnv(t *testing.T, b browser) string {
	t.Helper()
	og, err := b.env.Store.Orgs.GetBySlug(t.Context(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	return b.env.Tile(t, og.ID).Env
}

// At rest the box is one line and Change; the picker, Save and the hint
// come only with Change, and Cancel goes back. Nothing polls, nothing says Saved.
func TestRunsOnRestAndPicker(t *testing.T) {
	b := newBrowser(t, "owner")
	seedEnv(t, b)
	body := b.do(t, "GET", "/acme/shop/dev/-/placement", nil).Body.String()
	for _, want := range []string{"Runs on <span", ">Change<", `sse-connect="/acme/shop/dev/-/placement/live?was=`, `hx-trigger="sse:placement"`} {
		if !strings.Contains(body, want) {
			t.Errorf("rest lacks %q\n%s", want, body)
		}
	}
	for _, bad := range []string{"Changing it moves this env", `id="runs-on"`, "Saved.", "every ", "Moving"} {
		if strings.Contains(body, bad) {
			t.Errorf("rest has %q", bad)
		}
	}
	body = b.do(t, "GET", "/acme/shop/dev/-/placement?edit=1", nil).Body.String()
	for _, want := range []string{`id="runs-on"`, "Inherit (", "Changing it moves this env", ">Save<", ">Cancel<", "data-hold", "autofocus"} {
		if !strings.Contains(body, want) {
			t.Errorf("picker lacks %q", want)
		}
	}
	body = b.do(t, "GET", "/acme/shop/dev/-/placement?back=1", nil).Body.String()
	if !strings.Contains(body, `id="runs-on-change"`) || !strings.Contains(body, "autofocus") || strings.Contains(body, `id="runs-on"`) {
		t.Errorf("back from the picker:\n%s", body)
	}
	// a save that changes nothing says nothing
	rec := b.do(t, "POST", "/acme/shop/dev/-/placement/pin", url.Values{"placement": {""}})
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "Saved.") {
		t.Errorf("pin save = %d\n%s", rec.Code, rec.Body)
	}
}

// A move that is unfinished with no job behind it says so and offers Try
// again to an owner only; a member has no button and gets 403 on the route.
func TestRunsOnStuck(t *testing.T) {
	b := newBrowser(t, "owner")
	seedStuck(t, b, seedEnv(t, b))
	body := b.do(t, "GET", "/acme/shop/dev/-/placement", nil).Body.String()
	for _, want := range []string{"did not finish", "the target did not answer", "Try again", `hx-post="/acme/shop/dev/-/placement/move/retry"`} {
		if !strings.Contains(body, want) {
			t.Errorf("stuck lacks %q\n%s", want, body)
		}
	}
	box, _, _ := strings.Cut(body, ">Ingress<") // the Ingress section has its own Save
	for _, bad := range []string{">Save<", "Saved.", "every ", `id="runs-on"`} {
		if strings.Contains(box, bad) {
			t.Errorf("stuck has %q", bad)
		}
	}

	m := newBrowser(t, "member")
	seedStuck(t, m, seedEnv(t, m))
	body = m.do(t, "GET", "/acme/shop/dev/-/placement", nil).Body.String()
	if !strings.Contains(body, "did not finish") || strings.Contains(body, "Try again") || strings.Contains(body, ">Change<") {
		t.Errorf("member sees buttons\n%s", body)
	}
	if rec := m.do(t, "POST", "/acme/shop/dev/-/placement/move/retry", nil); rec.Code != http.StatusForbidden {
		t.Errorf("member retry = %d, want 403", rec.Code)
	}
}

// The stream sends "placement" when the state moves from the page's mark, and
// nothing while it stays.
func TestRunsOnStreamFlips(t *testing.T) {
	b := newBrowser(t, "owner")
	envID := seedEnv(t, b)
	page := b.do(t, "GET", "/acme/shop/dev/-/placement", nil).Body.String()
	m := regexp.MustCompile(`live\?was=([0-9a-z]+)`).FindStringSubmatch(page)
	if m == nil {
		t.Fatal("no stream mark in the page")
	}
	read := func(was string) string {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(1500*time.Millisecond, cancel) // the viewer leaves
		req := httptest.NewRequest("GET", "/acme/shop/dev/-/placement/live?was="+was, nil).WithContext(ctx)
		req.AddCookie(&http.Cookie{Name: b.env.Orch.Sessions().CookieName(), Value: b.session})
		rec := httptest.NewRecorder()
		b.h.ServeHTTP(rec, req)
		return rec.Body.String()
	}
	if got := read(m[1]); strings.Contains(got, "event: placement") {
		t.Errorf("flip with nothing changed:\n%s", got)
	}
	seedStuck(t, b, envID) // a phase the page did not draw
	if got := read(m[1]); !strings.Contains(got, "event: placement") {
		t.Errorf("no flip after a move row appeared:\n%s", got)
	}
}

// A stack's box lists the env that did not move, with Try again that posts to
// the stack and redraws the stack's box; a member sees no button and is refused.
func TestRunsOnStackLines(t *testing.T) {
	b := newBrowser(t, "owner")
	envID := seedEnv(t, b)
	seedStuck(t, b, envID)
	body := b.do(t, "GET", "/acme/shop/-/placement", nil).Body.String()
	for _, want := range []string{"shop/dev: the move to", "the target did not answer", `hx-post="/acme/shop/-/placement/move/retry"`, "&#34;env&#34;:&#34;" + envID} {
		if !strings.Contains(body, want) {
			t.Errorf("stack box lacks %q\n%s", want, body)
		}
	}
	rec := b.do(t, "POST", "/acme/shop/-/placement/move/retry", url.Values{"env": {envID}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "New envs below this start here") && !strings.Contains(rec.Body.String(), "Runs on") {
		t.Errorf("retry = %d\n%s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "Changing it moves this env") {
		t.Error("the retry swapped in the env's box")
	}
	if rec = b.do(t, "POST", "/acme/shop/-/placement/move/retry", url.Values{"env": {"nope"}}); rec.Code == http.StatusOK {
		t.Error("retried an env that is not here")
	}
	m := newBrowser(t, "member")
	seedStuck(t, m, seedEnv(t, m))
	body = m.do(t, "GET", "/acme/shop/-/placement", nil).Body.String()
	if !strings.Contains(body, "shop/dev: the move to") || strings.Contains(body, "Try again") {
		t.Errorf("member's stack box\n%s", body)
	}
	if rec = m.do(t, "POST", "/acme/shop/-/placement/move/retry", url.Values{"env": {"x"}}); rec.Code != http.StatusForbidden {
		t.Errorf("member retry = %d, want 403", rec.Code)
	}
}

// A copy back that waits has the env stopped: the owner may start the old
// copy (typed slug, since when), a member sees neither the button nor can post.
func TestRunsOnStoppedOldCopy(t *testing.T) {
	b := newBrowser(t, "owner")
	envID := seedEnv(t, b)
	now := time.Now()
	for _, m := range []service.EnvMove{
		{ID: "m1", EnvID: envID, FromNode: "a", ToNode: "b", Live: true, Phase: "starting", StartedAt: now, Error: "start failed"},
		{ID: "m1-back", EnvID: envID, FromNode: "b", ToNode: "a", Live: true, Phase: "final", StartedAt: now.Add(time.Second)},
	} {
		if err := b.env.Store.Moves.Create(t.Context(), m); err != nil {
			t.Fatal(err)
		}
	}
	body := b.do(t, "GET", "/acme/shop/dev/-/placement", nil).Body.String()
	for _, want := range []string{"Stopped.", "start failed", "Start the old copy", `word="dev"`, "Changes made since", `hx-post="/acme/shop/dev/-/placement/move/old-copy"`, "Try again",
		"&#34;back_id&#34;:&#34;m1-back&#34;", "If default cannot be reached, its copy may still run there until it answers."} {
		if !strings.Contains(body, want) {
			t.Errorf("stopped box lacks %q\n%s", want, body)
		}
	}
	m := newBrowser(t, "member")
	seedEnv(t, m)
	if rec := m.do(t, "POST", "/acme/shop/dev/-/placement/move/old-copy", url.Values{"confirm": {"dev"}}); rec.Code != http.StatusForbidden {
		t.Errorf("member old copy = %d, want 403", rec.Code)
	}
}

// A copy back that ended with leftovers still on the new side says where the
// env runs and why they stay, with Try again for an owner only.
func TestRunsOnCleaning(t *testing.T) {
	b := newBrowser(t, "owner")
	envID := seedEnv(t, b)
	now := time.Now()
	for _, m := range []service.EnvMove{
		{ID: "m1", EnvID: envID, FromNode: "a", ToNode: "b", Live: true, Phase: "rolled_back", StartedAt: now, FinishedAt: &now, Error: "start failed"},
		{ID: "m1-back", EnvID: envID, FromNode: "b", ToNode: "a", Live: true, Phase: "cleaning", StartedAt: now.Add(time.Second), Error: "the disk is busy"},
	} {
		if err := b.env.Store.Moves.Create(t.Context(), m); err != nil {
			t.Fatal(err)
		}
	}
	body := b.do(t, "GET", "/acme/shop/dev/-/placement", nil).Body.String()
	for _, want := range []string{"Runs on ", "Leftovers on ", "could not be removed: the disk is busy.", "Try again", `hx-post="/acme/shop/dev/-/placement/move/retry"`} {
		if !strings.Contains(body, want) {
			t.Errorf("cleaning box lacks %q\n%s", want, body)
		}
	}
}

// A member who sees the box can open the job log it links to.
func TestMemberOpensJobLog(t *testing.T) {
	m := newBrowser(t, "member")
	og, err := m.env.Store.Orgs.GetBySlug(t.Context(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	id := m.env.QueuedJob(t, og.ID, m.env.Tile(t, og.ID).ID)
	if rec := m.do(t, "GET", "/acme/shop/dev/-/jobs/"+id, nil); rec.Code != http.StatusOK {
		t.Errorf("member job log = %d", rec.Code)
	}
}

// seedMoving leaves a move of dev under a waiting job; param is why it waits.
func seedMoving(t *testing.T, b browser, envID, param string) service.Job {
	t.Helper()
	ctx := t.Context()
	b.env.Worker(t, "w9", "iss")
	adm := &service.Principal{Access: authz.User{ID: "a", Active: true, Admin: true}}
	pl, err := b.env.Orch.CreatePlacement(ctx, adm, service.PlacementSpec{Name: "far", Node: "w9", OpenToAll: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.env.Store.Environments.SetPlacement(ctx, envID, pl.ID); err != nil {
		t.Fatal(err)
	}
	if err := b.env.Store.Moves.Create(ctx, service.EnvMove{ID: "mv", EnvID: envID, FromNode: "a", ToNode: "w9", Live: true, Phase: "copying", StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	j := service.Job{ID: "jmv", Kind: "move-env", State: "waiting", LockSet: []string{"env:" + envID}, Payload: `{"move_id":"mv","env_id":"` + envID + `"}`, CreatedAt: time.Now()}
	if param != "" {
		j.WaitingParam = &param
	}
	if err := b.env.Store.Jobs.Create(ctx, j); err != nil {
		t.Fatal(err)
	}
	return j
}

// A move that waits says why on the same line, at env and stack, and the
// stream flips when it stops waiting.
func TestRunsOnWaitingLine(t *testing.T) {
	b := newBrowser(t, "owner")
	envID := seedEnv(t, b)
	j := seedMoving(t, b, envID, "elevated access for web")
	env := b.do(t, "GET", "/acme/shop/dev/-/placement", nil).Body.String()
	for _, path := range []string{"/acme/shop/dev/-/placement", "/acme/shop/-/placement"} {
		body := b.do(t, "GET", path, nil).Body.String()
		if !strings.Contains(body, "Waiting for elevated access for web.") {
			t.Errorf("%s lacks the reason\n%s", path, body)
		}
	}
	mark := regexp.MustCompile(`live\?was=([0-9a-z]+)`).FindStringSubmatch(env)
	if mark == nil {
		t.Fatal("no stream mark")
	}
	flips := func() bool {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(1500*time.Millisecond, cancel)
		req := httptest.NewRequest("GET", "/acme/shop/dev/-/placement/live?was="+mark[1], nil).WithContext(ctx)
		req.AddCookie(&http.Cookie{Name: b.env.Orch.Sessions().CookieName(), Value: b.session})
		rec := httptest.NewRecorder()
		b.h.ServeHTTP(rec, req)
		return strings.Contains(rec.Body.String(), "event: placement")
	}
	if flips() {
		t.Error("flip with nothing changed")
	}
	j.State, j.WaitingParam = "running", nil // the access came: it runs
	if err := b.env.Store.Jobs.Update(t.Context(), j); err != nil {
		t.Fatal(err)
	}
	if !flips() {
		t.Error("no flip when the move stopped waiting")
	}
}
