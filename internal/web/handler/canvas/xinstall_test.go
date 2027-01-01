package canvas_test

import (
	"context"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/hamr/pkg/server"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
	"github.com/FyrmForge/stackr/internal/web"
	"github.com/FyrmForge/stackr/internal/web/handler/canvas"
)

// xrig is the drawer of an outside connector's install, seen by an admin, an
// org owner, a member and a stranger.
type xrig struct {
	env                                   *servicetest.Env
	admin, owner, member, outsider, plain browser
	org, other                            string
	orgInst, srvInst, otherInst           string
}

func newXRig(t *testing.T) xrig {
	t.Helper()
	env := servicetest.New(t)
	srv, err := server.New(server.WithDevMode(true))
	if err != nil {
		t.Fatal(err)
	}
	web.RegisterRoutes(srv, &web.Deps{Orch: env.Orch, Access: middleware.NewAccess(env.Orch), DevMode: true})
	org, other := env.Org(t, "acme"), env.Org(t, "other")
	mk := func(email string, admin bool, orgID, role string) browser {
		u := env.User(t, email, admin)
		if orgID != "" {
			env.Member(t, orgID, u, role)
		}
		return browser{env, srv.Echo(), org, env.Session(t, u)}
	}
	if err := env.Orch.FinishServerSetup(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	r := xrig{
		env:      env,
		admin:    mk("admin@x.test", true, "", ""),
		owner:    mk("owner@x.test", false, org, "owner"),
		member:   mk("member@x.test", false, org, "member"),
		outsider: mk("out@x.test", false, other, "owner"),
		plain:    mk("plain@x.test", false, "", ""),
		org:      org,
		other:    other,
	}
	r.orgInst = env.Install(t, servicetest.InstallSpec{Org: &org, Label: "Acme DNS", Version: "1.2.0", Perms: []string{"addresses.read", "warnings.write"}})
	r.srvInst = env.Install(t, servicetest.InstallSpec{Label: "Server DNS", Version: "3.0.0", Perms: []string{"nodes.read"}, Source: "ghcr.io/acme/dns:3"})
	r.otherInst = env.Install(t, servicetest.InstallSpec{Org: &other, Label: "Other DNS"})
	env.RunInstall(r.orgInst, time.Date(2026, 12, 4, 13, 40, 0, 0, time.UTC), "2026-12-04T13:40:02Z listening on :8080")
	return r
}

func (r xrig) orgPath(tab string) string { return "/acme/-/xconnectors/" + r.orgInst + tab }
func (r xrig) srvPath(tab string) string { return "/-/xconnectors/" + r.srvInst + tab }

func has(t *testing.T, body string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("lacks %q:\n%s", w, body)
		}
	}
}

func lacks(t *testing.T, body string, no ...string) {
	t.Helper()
	for _, w := range no {
		if strings.Contains(body, w) {
			t.Errorf("has %q:\n%s", w, body)
		}
	}
}

// The Status tab: running with its start, the node, and no warnings; then an
// open warning shows with its message and when it opened.
func TestXInstallStatusTab(t *testing.T) {
	r := newXRig(t)
	rec := r.owner.do(t, "GET", r.orgPath("?tab=status"), nil, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d\n%s", rec.Code, rec.Body)
	}
	body := rec.Body.String()
	has(t, body, `id="tab-status"`, "Acme DNS", `sse-swap="gone" hx-swap="delete"`, ">running<", "04-12 13:40", "No warnings.", `sse-connect="`+r.orgPath("/live?tab=status&amp;was="),
		`sse-swap="status"`, "tab=logs", "tab=settings")
	lacks(t, body, "tab=limits", "tab=remove")

	r.env.InstallProblem(t, r.orgInst, "quota", "It cannot reach dns.example.com.", time.Date(2026, 12, 4, 13, 52, 0, 0, time.UTC))
	body = r.owner.do(t, "GET", r.orgPath("?tab=status"), nil, true).Body.String()
	has(t, body, "It cannot reach dns.example.com.", "04-12 13:52", "has a warning")
	lacks(t, body, "No warnings.")

	// the restart count rides on the inspect that gives the start
	has(t, body, "Not restarted since it started.")
	r.env.Docker.Edit(func() {
		d := r.env.Docker.Details["xc-"+r.orgInst]
		d.RestartCount = 3
		r.env.Docker.Details["xc-"+r.orgInst] = d
	})
	body = r.owner.do(t, "GET", r.orgPath("?tab=status"), nil, true).Body.String()
	has(t, body, "Restarted 3 times.")
	lacks(t, body, "Not restarted since it started.")

	// a stopped install says so and gives no start time
	body = r.admin.do(t, "GET", r.srvPath("?tab=status"), nil, true).Body.String()
	has(t, body, "stopped", "Not running.")
	lacks(t, body, "Running since</div><div class=\"text-sm")
}

// Text a manifest or a connector wrote is escaped: a hostile label, warning
// and log line never become markup.
func TestXInstallHostileText(t *testing.T) {
	r := newXRig(t)
	evil := `<img src=x onerror=alert(1)>`
	hid := r.env.Install(t, servicetest.InstallSpec{Org: &r.org, Label: `"` + evil + `"`, Perms: []string{"addresses.read"}})
	r.env.RunInstall(hid, time.Now(), "2026-12-04T13:40:02Z "+evil)
	r.env.InstallProblem(t, hid, "x", evil, time.Now())
	for _, tab := range []string{"status", "logs", "settings"} {
		body := r.owner.do(t, "GET", "/acme/-/xconnectors/"+hid+"?tab="+tab, nil, true).Body.String()
		lacks(t, body, evil)
	}
	body := r.owner.do(t, "GET", "/acme/-/xconnectors/"+hid+"?tab=status", nil, true).Body.String()
	has(t, body, "&lt;img src=x onerror=alert(1)&gt;")
	rec := r.owner.do(t, "GET", "/acme/-/xconnectors/"+hid+"/logs/stream", nil, true)
	lacks(t, rec.Body.String(), evil)
	has(t, rec.Body.String(), "&lt;img")
}

// The Logs tab is the shared log pane on the install's own stream; the stream
// checks access itself, and a line shows as text.
func TestXInstallLogs(t *testing.T) {
	r := newXRig(t)
	body := r.owner.do(t, "GET", r.orgPath("?tab=logs"), nil, true).Body.String()
	has(t, body, `id="tab-logs"`, "<log-pane", `sse-connect="`+r.orgPath("/logs/stream")+`"`)
	rec := r.owner.do(t, "GET", r.orgPath("/logs/stream"), nil, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("stream = %d", rec.Code)
	}
	has(t, rec.Body.String(), "listening on :8080")
	// every viewer who may not manage it is refused before a line is read
	for name, b := range map[string]browser{"member": r.member, "outsider": r.outsider, "plain": r.plain} {
		if rec := b.do(t, "GET", r.orgPath("/logs/stream"), nil, true); rec.Code < 400 || strings.Contains(rec.Body.String(), "listening") {
			t.Errorf("%s got the org install's log: %d", name, rec.Code)
		}
	}
	// the other org's install through my org's path is not found
	if rec := r.owner.do(t, "GET", "/acme/-/xconnectors/"+r.otherInst+"/logs/stream", nil, true); rec.Code != http.StatusNotFound {
		t.Errorf("another org's install = %d, want 404", rec.Code)
	}
	if rec := r.owner.do(t, "GET", "/acme/-/xconnectors/"+r.srvInst+"/logs/stream", nil, true); rec.Code != http.StatusNotFound {
		t.Errorf("a server install through an org path = %d, want 404", rec.Code)
	}
}

// Settings is flat sections in order: limits and node, version, what it may
// do, where it may connect, then the danger zone. Values are text with a
// pencil, the node hint is the one line, Update is a secondary button that
// opens the update dialog at the panel's shared route.
func TestXInstallSettingsTab(t *testing.T) {
	r := newXRig(t)
	body := r.owner.do(t, "GET", r.orgPath("?tab=settings"), nil, true).Body.String()
	has(t, body, `id="tab-settings"`, "Limits and node", "64 MB", "0.25 cores", `aria-label="Edit Node"`, `aria-label="Edit Memory"`, `aria-label="Edit CPU"`,
		"Moving restarts it.", `hx-post="`+r.orgPath("/node")+`"`, `hx-post="`+r.orgPath("/limits")+`"`, "data-bar",
		">Version<", "1.2.0", "sha256:aaaaaaaaaa", "Can see your addresses and which server serves each", `class="font-mono">addresses.read<`, "Because of addresses.read.",
		"Where it may connect", "stackr does not block other hosts yet.", "Danger zone", "Remove connector",
		`hx-get="/acme/-/drawer/connectors/installs/`+r.orgInst+`/update?modal=1"`, `class="btn btn-ghost btn-sm"`, `hx-target="#connector-modal"`)
	order := []string{"Limits and node", ">Version<", "What it may do", "Where it may connect", "Danger zone"}
	at := -1
	for _, s := range order {
		i := strings.Index(body, s)
		if i <= at {
			t.Errorf("%q is out of order", s)
		}
		at = i
	}
	lacks(t, body, "Remove its")

	// at server level the Update link points at the admin panel
	body = r.admin.do(t, "GET", r.srvPath("?tab=settings"), nil, true).Body.String()
	has(t, body, `hx-get="/-/admin/connectors/installs/`+r.srvInst+`/update?modal=1"`, "3.0.0", `data-copy="ghcr.io/`)
	lacks(t, body, "localhost:5000")

	// an open editor shows its label once: the row's own is hidden while it is open
	has(t, body, "group-open/acc:hidden", ">Cancel</button>", `class="label">Image<`)

	// connections left: no button, the count says why
	r.env.SharedConnection(t, r.srvInst, "")
	body = r.admin.do(t, "GET", r.srvPath("?tab=settings"), nil, true).Body.String()
	has(t, body, "Remove its 1 connection first.")
	lacks(t, body, "Remove connector")
}

// Saving limits calls the service; a refusal shows over the drawer in plain
// words and keeps what was typed.
func TestXInstallSaveLimits(t *testing.T) {
	r := newXRig(t)
	r.env.Docker.Networks = append(r.env.Docker.Networks, "stackr-xconn-"+r.orgInst) // the install's own network, as a started one has
	rec := r.owner.do(t, "POST", r.orgPath("/limits"), url.Values{"memory": {"128"}, "cpu": {"0.5"}}, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("save = %d\n%s", rec.Code, rec.Body)
	}
	has(t, rec.Body.String(), "128 MB", "0.5 cores")
	lacks(t, rec.Body.String(), "Saved.")
	in, err := r.env.Store.ConnectorInstalls.Get(context.Background(), r.orgInst)
	if err != nil || in.MemoryMB != 128 || in.CPULimit != 0.5 {
		t.Fatalf("row = %+v, %v", in, err)
	}

	for name, form := range map[string]url.Values{
		"not a number":  {"memory": {"lots"}, "cpu": {"0.5"}},
		"cpu not a num": {"memory": {"64"}, "cpu": {"fast"}},
		"too big":       {"memory": {"99999999"}, "cpu": {"0.5"}},
	} {
		rec := r.owner.do(t, "POST", r.orgPath("/limits"), form, true)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s = %d, want 422\n%s", name, rec.Code, rec.Body)
		}
		has(t, rec.Body.String(), `role="alert"`, `id="tab-settings"`)
	}
	rec = r.owner.do(t, "POST", r.orgPath("/limits"), url.Values{"memory": {"lots"}, "cpu": {"0.5"}}, true)
	has(t, rec.Body.String(), `value="lots"`, "whole number")
	in, _ = r.env.Store.ConnectorInstalls.Get(context.Background(), r.orgInst)
	if in.MemoryMB != 128 {
		t.Errorf("a refused save changed the row: %+v", in)
	}
}

// Moving to the node it already runs on is refused in words; a node that
// does not exist is refused too.
func TestXInstallMove(t *testing.T) {
	r := newXRig(t)
	in, _ := r.env.Store.ConnectorInstalls.Get(context.Background(), r.orgInst)
	rec := r.owner.do(t, "POST", r.orgPath("/node"), url.Values{"node": {in.NodeID}}, true)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("same node = %d, want 422\n%s", rec.Code, rec.Body)
	}
	has(t, rec.Body.String(), "It already runs on that server.", `role="alert"`)
	rec = r.owner.do(t, "POST", r.orgPath("/node"), url.Values{"node": {"nope"}}, true)
	if rec.Code < 400 || rec.Code == http.StatusInternalServerError {
		t.Errorf("unknown node = %d", rec.Code)
	}
}

// Remove: with connections the service refuses and the drawer says how many;
// without, the install is gone and the browser goes back to the map.
func TestXInstallRemove(t *testing.T) {
	r := newXRig(t)
	c := r.env.SharedConnection(t, r.srvInst, "")
	rec := r.admin.do(t, "POST", r.srvPath("/remove"), nil, true)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("raced remove = %d, want 422\n%s", rec.Code, rec.Body)
	}
	has(t, rec.Body.String(), "Remove its 1 connection first.", `role="alert"`)
	if _, err := r.env.Store.ConnectorInstalls.Get(context.Background(), r.srvInst); err != nil {
		t.Fatalf("the install went: %v", err)
	}
	if err := r.env.Store.Connectors.Delete(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	rec = r.admin.do(t, "POST", r.srvPath("/remove"), nil, true)
	if rec.Code != http.StatusOK || rec.Header().Get("HX-Redirect") != "/" {
		t.Fatalf("remove = %d %q\n%s", rec.Code, rec.Header().Get("HX-Redirect"), rec.Body)
	}
	if _, err := r.env.Store.ConnectorInstalls.Get(context.Background(), r.srvInst); err == nil {
		t.Error("the install is still there")
	}
	rec = r.owner.do(t, "POST", r.orgPath("/remove"), nil, true)
	if rec.Header().Get("HX-Redirect") != "/acme" {
		t.Errorf("org remove redirect = %q", rec.Header().Get("HX-Redirect"))
	}
}

func TestXInstallLifecycleRemovalReviewAndRecovery(t *testing.T) {
	r := newXRig(t)
	ctx := context.Background()
	in, err := r.env.Store.ConnectorInstalls.Get(ctx, r.srvInst)
	if err != nil {
		t.Fatal(err)
	}
	m := strings.Replace(in.Manifest, "contract: 1", "contract: 2", 1)
	i, j := strings.Index(m, "network:\n"), strings.Index(m, "run:\n")
	in.Manifest = m[:i] + m[j:] + `
lifecycle:
  active:
    command: [connector, serve]
    permissions: []
  remove:
    permissions: []
    warnings: [This clears provider data.]
    steps:
      - id: cleanup
        name: Clear provider data
        command: [connector, command-must-stay-private]
`
	if err := r.env.Store.ConnectorInstalls.Update(ctx, in); err != nil {
		t.Fatal(err)
	}
	rec := r.owner.do(t, "GET", r.srvPath("/remove-plan"), nil, true)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("owner's server removal review = %d", rec.Code)
	}
	body := r.admin.do(t, "GET", r.srvPath("?tab=settings"), nil, true).Body.String()
	has(t, body, "Review removal", r.srvPath("/remove-plan"))
	body = r.admin.do(t, "GET", r.srvPath("/remove-plan"), nil, true).Body.String()
	has(t, body, "This clears provider data.", "Clear provider data", "Stop serving", "Remove local runtime", "Start removal")
	lacks(t, body, "command-must-stay-private")
	hidden := func(body, field string) string {
		t.Helper()
		match := regexp.MustCompile(`name="` + field + `" value="([^"]+)"`).FindStringSubmatch(body)
		if len(match) < 2 {
			t.Fatalf("missing %q field in %s", field, body)
		}
		return html.UnescapeString(match[1])
	}
	r.env.Docker.Edit(func() {
		r.env.Docker.ExitCode = 2
		r.env.Docker.WaitFor = 2 * time.Second
	})
	rec = r.admin.do(t, "POST", r.srvPath("/lifecycle/remove"), url.Values{"revision": {"stale"}}, true)
	if rec.Code != http.StatusUnprocessableEntity || rec.Header().Get("HX-Retarget") != "#connector-modal" {
		t.Fatalf("stale removal review = %d\n%s", rec.Code, rec.Body)
	}
	rec = r.admin.do(t, "POST", r.srvPath("/lifecycle/remove"), url.Values{"revision": {hidden(body, "revision")}}, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("start removal = %d\n%s", rec.Code, rec.Body)
	}
	has(t, rec.Body.String(), `id="tab-status"`, `sse-swap="status"`,
		`sse-swap="gone" hx-target="#drawer-view" hx-swap="outerHTML"`)
	progress := r.admin.do(t, "GET", r.srvPath("?tab=settings"), nil, true).Body.String()
	if got := strings.Count(progress, `</span>removing</span>`); got != 2 {
		t.Fatalf("removal drawer status chips = %d, want 2", got)
	}
	has(t, progress, "Removing.")
	has(t, r.admin.do(t, "GET", "/", nil, false).Body.String(), ">Removing<")
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		body = r.admin.do(t, "GET", r.srvPath("?tab=settings"), nil, true).Body.String()
		if strings.Contains(body, "Force removal") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("removal did not pause\n%s", body)
		}
	}
	has(t, body, `id="tab-status"`, "Needs attention", "Clear provider data", "Confirm step completed", "Force removal")
	lacks(t, body, "Retry step", "command-must-stay-private")
	reload := r.admin.do(t, "GET", "/?drawer=xinstall:"+r.srvInst+"&tab=settings", nil, false)
	has(t, reload.Body.String(), `hx-get="`+r.srvPath("?tab=settings")+`" hx-trigger="load"`)
	body = r.admin.do(t, "GET", r.srvPath("?tab=settings"), nil, true).Body.String()
	has(t, body, `id="tab-status"`, "Clear provider data", "Force removal")
	recovery := url.Values{"run_id": {hidden(body, "run_id")}, "job_id": {hidden(body, "job_id")}, "generation": {hidden(body, "generation")}}
	rec = r.admin.do(t, "POST", r.srvPath("/lifecycle/force-remove"), recovery, true)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("force without evidence = %d\n%s", rec.Code, rec.Body)
	}
	defer canvas.XLiveEvery(20 * time.Millisecond)()
	was := stream.PollEvery
	stream.PollEvery = 20 * time.Millisecond
	defer func() { stream.PollEvery = was }()
	events, done, cancel := r.admin.open(r.srvPath("/live?tab=status"))
	defer cancel()
	time.Sleep(100 * time.Millisecond)
	recovery.Set("evidence", "Accepted unfinished provider cleanup.")
	rec = r.admin.do(t, "POST", r.srvPath("/lifecycle/force-remove"), recovery, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("force removal = %d\n%s", rec.Code, rec.Body)
	}
	lacks(t, rec.Body.String(), recovery.Get("evidence"))
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("removal did not end the open status stream")
	}
	has(t, events.Body.String(), "event: status", "Clear provider data", "Force removal", "event: end")
	_, terminal, found := strings.Cut(events.Body.String(), "event: gone\n")
	if !found {
		t.Fatal("missing terminal drawer event")
	}
	has(t, terminal, `id="drawer-view"`, "This connector was removed.", "Go to Connectors")
	lacks(t, terminal, ">removing<", "Force removal", "Review removal", "tab-strip", "<select", "sse-connect=", "hx-post=")
	lacks(t, events.Body.String(), recovery.Get("evidence"))
}

func TestXInstallLifecycleOutcomeFollowsLatestRun(t *testing.T) {
	r := newXRig(t)
	ctx := context.Background()
	in, err := r.env.Store.ConnectorInstalls.Get(ctx, r.srvInst)
	if err != nil {
		t.Fatal(err)
	}
	m := strings.Replace(in.Manifest, "contract: 1", "contract: 2", 1)
	i, j := strings.Index(m, "network:\n"), strings.Index(m, "run:\n")
	in.Manifest = m[:i] + m[j:] + `
lifecycle:
  active:
    command: [connector, serve]
    permissions: []
`
	if err := r.env.Store.ConnectorInstalls.Update(ctx, in); err != nil {
		t.Fatal(err)
	}
	finished := time.Now().UTC()
	const private = "raw migration diagnostic must stay private"
	r.env.SeedUpgradeRun(t, in.ID, "old-run", "abandoned", "3.0.0", "4.0.0", private, &finished)
	// A browser reload opens the drawer URL through the shell's load fragment.
	reload := r.admin.do(t, "GET", "/?drawer=xinstall:"+r.srvInst, nil, false)
	has(t, reload.Body.String(), `hx-get="`+r.srvPath("")+`"`)
	body := r.admin.do(t, "GET", r.srvPath(""), nil, true).Body.String()
	has(t, body, "Upgrade rolled back", "The previous connector version and local state were restored.", "3.0.0 → 4.0.0")
	lacks(t, body, private, "Retry step")
	if rec := r.owner.do(t, "GET", r.srvPath(""), nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("owner can read server outcome: status %d", rec.Code)
	}

	defer canvas.XLiveEvery(20 * time.Millisecond)()
	was := stream.PollEvery
	stream.PollEvery = 20 * time.Millisecond
	defer func() { stream.PollEvery = was }()
	events, done, cancel := r.admin.open(r.srvPath("/live?tab=status"))
	defer cancel()
	time.Sleep(100 * time.Millisecond)
	r.env.SeedUpgradeRun(t, in.ID, "new-run", "running", "3.0.0", "4.1.0", "", nil)
	body = r.admin.do(t, "GET", r.srvPath(""), nil, true).Body.String()
	has(t, body, "Updating.")
	if got := strings.Count(body, `</span>updating</span>`); got != 2 {
		t.Fatalf("update drawer status chips = %d, want 2", got)
	}
	lacks(t, body, "Upgrade rolled back")
	time.Sleep(100 * time.Millisecond)
	run, err := r.env.Store.ConnectorLifecycleRuns.Get(ctx, "new-run")
	if err != nil {
		t.Fatal(err)
	}
	run.Status = "done"
	finished = time.Now().UTC()
	run.FinishedAt, run.UpdatedAt = &finished, finished
	if changed, err := r.env.Store.ConnectorLifecycleRuns.UpdateProgress(ctx, run, run.Generation); !changed || err != nil {
		t.Fatalf("mark the upgrade done: changed=%v err=%v", changed, err)
	}
	body = r.admin.do(t, "GET", r.srvPath(""), nil, true).Body.String()
	has(t, body, "The upgrade completed.", "3.0.0 → 4.1.0")
	lacks(t, body, "Upgrade rolled back", "Updating.")
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done
	has(t, events.Body.String(), "Upgrade rolled back", "Updating.", "The upgrade completed.")
	lacks(t, events.Body.String(), private)
}

// Every route answers only the right viewer: the org owner (or an admin) for
// an org install, an admin for a server one; anyone else, 404 for a server
// install and no drawer for an org one; a state change by none of them
// changes nothing.
func TestXInstallAccess(t *testing.T) {
	r := newXRig(t)
	r.env.SharedConnection(t, r.srvInst, r.org) // shared with acme: the card is theirs to see, not to open
	for name, b := range map[string]browser{"owner": r.owner, "member": r.member, "outsider": r.outsider, "plain": r.plain} {
		for _, tab := range []string{"", "?tab=settings", "/live", "/logs/stream"} {
			if rec := b.do(t, "GET", r.srvPath(tab), nil, true); rec.Code != http.StatusNotFound {
				t.Errorf("%s GET server install %q = %d, want 404", name, tab, rec.Code)
			}
		}
		for _, p := range []string{"/limits", "/node", "/remove"} {
			if rec := b.do(t, "POST", r.srvPath(p), url.Values{"memory": {"1"}, "cpu": {"1"}, "node": {"x"}}, true); rec.Code != http.StatusNotFound {
				t.Errorf("%s POST server install %s = %d, want 404", name, p, rec.Code)
			}
		}
	}
	for name, b := range map[string]browser{"member": r.member, "outsider": r.outsider, "plain": r.plain} {
		for _, tab := range []string{"", "?tab=settings", "/live"} {
			if rec := b.do(t, "GET", r.orgPath(tab), nil, true); rec.Code < 400 || strings.Contains(rec.Body.String(), "Acme DNS") {
				t.Errorf("%s GET org install %q = %d", name, tab, rec.Code)
			}
		}
		for _, p := range []string{"/limits", "/node", "/remove"} {
			if rec := b.do(t, "POST", r.orgPath(p), url.Values{"memory": {"1"}, "cpu": {"1"}, "node": {"x"}}, true); rec.Code < 400 {
				t.Errorf("%s POST org install %s = %d", name, p, rec.Code)
			}
		}
	}
	in, err := r.env.Store.ConnectorInstalls.Get(context.Background(), r.orgInst)
	if err != nil || in.MemoryMB != 64 {
		t.Fatalf("a refused viewer changed the org install: %+v, %v", in, err)
	}
	// an admin opens both levels; an owner opens only theirs, and not through another org's path
	if rec := r.admin.do(t, "GET", r.orgPath(""), nil, true); rec.Code != http.StatusOK {
		t.Errorf("admin on the org install = %d", rec.Code)
	}
	if rec := r.admin.do(t, "GET", r.srvPath(""), nil, true); rec.Code != http.StatusOK {
		t.Errorf("admin on the server install = %d", rec.Code)
	}
	if rec := r.outsider.do(t, "GET", "/other/-/xconnectors/"+r.orgInst, nil, true); rec.Code != http.StatusNotFound {
		t.Errorf("another org's owner on my install = %d, want 404", rec.Code)
	}
}

// A state change is never a GET.
func TestXInstallStateChangesArePost(t *testing.T) {
	r := newXRig(t)
	for _, p := range []string{"/limits", "/node", "/remove"} {
		if rec := r.owner.do(t, "GET", r.orgPath(p), nil, true); rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("GET %s = %d", p, rec.Code)
		}
	}
	if _, err := r.env.Store.ConnectorInstalls.Get(context.Background(), r.orgInst); err != nil {
		t.Error("a GET removed the install")
	}
}

// The org map draws the card for the org owner only, with its drawer path;
// the top map draws a server card with its drawer for an admin. A fresh load
// of ?drawer= opens the drawer, and a member, or a viewer of a shared card
// who is no admin, gets none.
func TestXInstallCardsOnTheMaps(t *testing.T) {
	r := newXRig(t)
	body := r.owner.do(t, "GET", "/acme", nil, false).Body.String()
	has(t, body, `node-id="xinstall:`+r.orgInst+`"`, "Acme DNS", "1.2.0 · ", ">connector<", `hx-get="/acme/-/xconnectors/`+r.orgInst+`"`, `hx-push-url="?drawer=xinstall:`+r.orgInst+`"`)
	lacks(t, body, "Other DNS", "Server DNS")
	if b := r.member.do(t, "GET", "/acme", nil, false).Body.String(); strings.Contains(b, "xinstall:") {
		t.Errorf("a member sees the install card:\n%s", b)
	}

	body = r.admin.do(t, "GET", "/", nil, false).Body.String()
	has(t, body, `node-id="xinstall:`+r.srvInst+`"`, "Server DNS", `hx-get="/-/xconnectors/`+r.srvInst+`"`)

	r.env.SharedConnection(t, r.srvInst, r.org)
	body = r.member.do(t, "GET", "/", nil, false).Body.String()
	has(t, body, `node-id="xinstall:`+r.srvInst+`"`, "Server DNS", "3.0.0")
	lacks(t, body, "/-/xconnectors/", `node-id="xinstall:`+r.otherInst)
	// the node a server level install runs on is the admin's to see
	in, err := r.env.Store.ConnectorInstalls.Get(context.Background(), r.srvInst)
	if err != nil {
		t.Fatal(err)
	}
	nd, err := r.env.Store.Nodes.Get(context.Background(), in.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	has(t, r.admin.do(t, "GET", "/", nil, false).Body.String(), "3.0.0 · "+nd.Name)
	lacks(t, body, "3.0.0 · "+nd.Name)

	// a fresh load opens the drawer (it fetches its own route); the shell redirect names the node
	body = r.admin.do(t, "GET", "/?drawer=xinstall:"+r.srvInst+"&tab=logs", nil, false).Body.String()
	has(t, body, `<side-drawer open tab="logs">`, `hx-get="/-/xconnectors/`+r.srvInst+`?tab=logs"`)
	rec := r.admin.do(t, "GET", r.srvPath("?tab=logs"), nil, false)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/?drawer=xinstall%3A"+r.srvInst+"&tab=logs" {
		t.Errorf("shell redirect = %d %q", rec.Code, rec.Header().Get("Location"))
	}
	body = r.member.do(t, "GET", "/?drawer=xinstall:"+r.srvInst+"&tab=logs", nil, false).Body.String()
	lacks(t, body, `<side-drawer open`)
}

// The open drawer's stream sends the Status region at connect and a "word"
// event once the install changes, without a reload.
func TestXInstallLiveStream(t *testing.T) {
	r := newXRig(t)
	prev := canvas.XLiveEvery(20 * time.Millisecond)
	defer prev()
	was := stream.PollEvery
	stream.PollEvery = 20 * time.Millisecond
	defer func() { stream.PollEvery = was }()
	req := httptest.NewRequest("GET", r.orgPath("/live?tab=status"), nil)
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	req = req.WithContext(ctx)
	req.Header.Set("HX-Request", "true")
	req.AddCookie(&http.Cookie{Name: r.owner.env.Orch.Sessions().CookieName(), Value: r.owner.session})
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { r.owner.h.ServeHTTP(rec, req); close(done) }()
	time.Sleep(150 * time.Millisecond)
	r.env.InstallProblem(t, r.orgInst, "quota", "Quota is low.", time.Now())
	time.Sleep(150 * time.Millisecond)
	cancel()
	<-done
	out := rec.Body.String()
	has(t, out, "event: status", "No warnings.", "event: word", "Quota is low.")
}

// The drawer's stream starts from the word the drawer drew: an unchanged
// install sends no word, and a change between the draw and the connect is
// sent once.
func TestXInstallLiveWordFromDraw(t *testing.T) {
	r := newXRig(t)
	defer canvas.XLiveEvery(20 * time.Millisecond)()
	was := stream.PollEvery
	stream.PollEvery = 20 * time.Millisecond
	defer func() { stream.PollEvery = was }()
	draw := func() string {
		page := r.owner.do(t, "GET", r.orgPath("?tab=status"), nil, true).Body.String()
		const attr = `sse-connect="`
		i := strings.Index(page, attr)
		if i < 0 {
			t.Fatalf("the drawer has no stream:\n%s", page)
		}
		addr, _, _ := strings.Cut(page[i+len(attr):], `"`)
		return html.UnescapeString(addr)
	}
	connect := func(addr string) string {
		rec, done, cancel := r.owner.open(addr)
		time.Sleep(150 * time.Millisecond)
		cancel()
		<-done
		return rec.Body.String()
	}
	addr := draw()
	if out := connect(addr); strings.Contains(out, "event: word") {
		t.Errorf("unchanged install sent word:\n%s", out)
	}
	r.env.InstallProblem(t, r.orgInst, "quota", "Quota is low.", time.Now())
	if out := connect(addr); strings.Count(out, "event: word\n") != 1 {
		t.Errorf("word sent %d times, want once:\n%s", strings.Count(out, "event: word\n"), out)
	}
}

var _ = service.CanvasHome

// An update or a warning from the lists changes the word, so the open drawer
// draws it again; with no match the word is what it was.
func TestXInstallWordMovesWithTheLists(t *testing.T) {
	v := service.ConnectorInstallView{NodeID: "n1", Version: "1.0.0", Digest: "sha256:a"}
	base := canvas.XWord(v)
	if got := canvas.XWord(service.ConnectorInstallView{NodeID: "n1", Version: "1.0.0", Digest: "sha256:a", Catalog: &service.CatalogMatch{List: "Acme"}}); got != base {
		t.Errorf("a match with no update moved the word")
	}
	for name, m := range map[string]*service.CatalogMatch{
		"update":  {Update: "1.1.0", UpdateImage: "ghcr.io/acme/x:1.1.0@sha256:b"},
		"warning": {Warning: "The list names another image for this version."},
	} {
		w := v
		w.Catalog = m
		if canvas.XWord(w) == base {
			t.Errorf("%s: the word did not move", name)
		}
	}
}

// dropOwners takes the owner role of the org away from everyone, while
// streams are open.
func (r xrig) dropOwners(t *testing.T) {
	t.Helper()
	ms, err := r.env.Store.OrgMembers.ListByOrg(context.Background(), r.org)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		if m.Role == "owner" {
			if err := r.env.Store.OrgMembers.Delete(context.Background(), m.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func (b browser) open(path string) (*httptest.ResponseRecorder, chan struct{}, func()) {
	req := httptest.NewRequest("GET", path, nil)
	ctx, cancel := context.WithCancel(req.Context())
	req = req.WithContext(ctx)
	req.Header.Set("HX-Request", "true")
	req.AddCookie(&http.Cookie{Name: b.env.Orch.Sessions().CookieName(), Value: b.session})
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { b.h.ServeHTTP(rec, req); close(done) }()
	return rec, done, cancel
}

// checkOften makes streams opened after it look at their access again quickly.
func checkOften() (restore func()) {
	was := stream.CheckEvery
	stream.CheckEvery = 200 * time.Millisecond
	return func() { stream.CheckEvery = was }
}

// An owner who loses the role while the drawer's stream is open stops getting
// it: the stream says so and ends, with no reconnect of the viewer needed.
func TestXInstallLiveStreamEndsWhenAccessGoes(t *testing.T) {
	r := newXRig(t)
	defer canvas.XLiveEvery(20 * time.Millisecond)()
	was := stream.PollEvery
	stream.PollEvery = 20 * time.Millisecond
	defer func() { stream.PollEvery = was }()
	defer checkOften()()
	rec, done, cancel := r.owner.open(r.orgPath("/live?tab=status"))
	defer cancel()
	time.Sleep(150 * time.Millisecond)
	r.dropOwners(t)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream stayed open after the role went")
	}
	has(t, rec.Body.String(), "event: status", "event: gone", "event: end")
}

// A right taken with no signal ends the log stream at the guard's next check.
func TestXInstallLogStreamEndsWhenAccessGoes(t *testing.T) {
	r := newXRig(t)
	r.env.Docker.Edit(func() { r.env.Docker.StreamHold = true })
	defer checkOften()()
	rec, done, cancel := r.owner.open(r.orgPath("/logs/stream"))
	defer cancel()
	time.Sleep(200 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("the stream ended while the role held")
	default:
	}
	r.dropOwners(t)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the log stream stayed open after the role went")
	}
	has(t, rec.Body.String(), "listening on :8080")
}

// A logout in another tab ends the open drawer streams: the session is asked
// about on each look, not only the user's role.
func TestXInstallStreamsEndWhenTheSessionEnds(t *testing.T) {
	r := newXRig(t)
	defer canvas.XLiveEvery(20 * time.Millisecond)()
	was, wasHB := stream.PollEvery, stream.Heartbeat
	stream.PollEvery, stream.Heartbeat = 20*time.Millisecond, 50*time.Millisecond
	defer func() { stream.PollEvery, stream.Heartbeat = was, wasHB }()
	r.env.Docker.Edit(func() { r.env.Docker.StreamHold = true })
	_, live, cancelLive := r.owner.open(r.orgPath("/live?tab=status"))
	defer cancelLive()
	_, logs, cancelLogs := r.owner.open(r.orgPath("/logs/stream"))
	defer cancelLogs()
	time.Sleep(200 * time.Millisecond)
	for _, d := range []chan struct{}{live, logs} {
		select {
		case <-d:
			t.Fatal("a stream ended while the session held")
		default:
		}
	}
	if err := r.env.Orch.Logout(context.Background(), r.owner.session); err != nil {
		t.Fatal(err)
	}
	for name, d := range map[string]chan struct{}{"live": live, "logs": logs} {
		select {
		case <-d:
		case <-time.After(3 * time.Second):
			t.Fatalf("the %s stream stayed open after the logout", name)
		}
	}
}

func (r xrig) bind(t *testing.T, id, extra string) {
	t.Helper()
	b := `{"install_id":"` + id + `","connector_id":"","state":"active"` + extra + `}`
	if err := r.env.Store.Settings.Set(context.Background(), "tailscale.binding", b); err != nil {
		t.Fatal(err)
	}
}

// Only the bound install shows the Tailscale panel and the uninstall note;
// force appears only after a failed cleanup.
func TestXInstallTailscale(t *testing.T) {
	r := newXRig(t)
	status := func() string { return r.admin.do(t, "GET", r.srvPath("?tab=status"), nil, true).Body.String() }
	settings := func() string { return r.admin.do(t, "GET", r.srvPath("?tab=settings"), nil, true).Body.String() }
	lacks(t, status(), "Access rules", "Key expiry")
	lacks(t, settings(), "Uninstall Tailscale")

	r.bind(t, r.srvInst, "")
	has(t, status(), "Waiting for the connector", "Key expiry is off by default for tagged devices.", "DNS write covers the whole tailnet.")
	lacks(t, status(), "Records file")
	body := settings()
	has(t, body, "Upgrade Tailscale to review and remove it with lifecycle cleanup.")
	lacks(t, body, "Force uninstall")

	r.bind(t, r.srvInst, `,"cleanup_error":"the API said no"`)
	lacks(t, settings(), "Force uninstall")

	// the ack of a list the connector has no address for is refused in words
	rec := r.admin.do(t, "POST", r.srvPath("/headscale-applied"), url.Values{"hash": {"x"}}, true)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("applied without a connection = %d\n%s", rec.Code, rec.Body)
	}
	// a signed-in non-admin is stopped by the route's gate, before any handler or service runs
	for name, b := range map[string]browser{"owner": r.owner, "member": r.member, "plain": r.plain} {
		if rec := b.do(t, "POST", r.srvPath("/headscale-applied"), url.Values{"hash": {"x"}}, true); rec.Code != http.StatusForbidden {
			t.Errorf("%s applied on the server install = %d, want 403 from the gate", name, rec.Code)
		}
	}
	// an install that is not the bound one has no such route; neither has an org's
	if rec := r.owner.do(t, "POST", r.orgPath("/headscale-applied"), url.Values{"hash": {"x"}}, true); rec.Code != http.StatusNotFound {
		t.Errorf("org install applied = %d", rec.Code)
	}
	other := r.env.Install(t, servicetest.InstallSpec{Label: "Another"})
	if rec := r.admin.do(t, "POST", "/-/xconnectors/"+other+"/headscale-applied", url.Values{"hash": {"x"}}, true); rec.Code != http.StatusNotFound {
		t.Errorf("unbound install applied = %d", rec.Code)
	}

	// A cached legacy form cannot bypass lifecycle review.
	rec = r.admin.do(t, "POST", r.srvPath("/remove"), url.Values{"force": {"1"}}, true)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("legacy uninstall = %d %s", rec.Code, rec.Body)
	}
	has(t, rec.Body.String(), "lifecycle removal review")
	if _, err := r.env.Store.ConnectorInstalls.Get(context.Background(), r.srvInst); err != nil {
		t.Fatalf("the install was removed: %v", err)
	}
}

func TestXInstallTailscaleLifecycleRemovalWarnsOfPanelLoss(t *testing.T) {
	r := newXRig(t)
	r.srvInst = r.env.Install(t, servicetest.InstallSpec{
		Label: "Tailscale", Perms: []string{"lifecycle.remove.storage", "lifecycle.remove.public_internet", "lifecycle.remove.account_settings"},
	})
	ctx := t.Context()
	raw, err := os.ReadFile("../../../service/internal/extmanifest/testdata/tailscale.yml")
	if err != nil {
		t.Fatal(err)
	}
	in, err := r.env.Store.ConnectorInstalls.Get(ctx, r.srvInst)
	if err != nil {
		t.Fatal(err)
	}
	in.Manifest = string(raw)
	if err := r.env.Store.ConnectorInstalls.Update(ctx, in); err != nil {
		t.Fatal(err)
	}
	r.bind(t, r.srvInst, "")
	review := func() string {
		t.Helper()
		rec := r.admin.do(t, "GET", r.srvPath("/remove-plan"), nil, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("removal review = %d %s", rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	lacks(t, review(), service.PanelRemovalWarning, "Remove anyway")
	if err := r.env.Store.Settings.Set(ctx, "panel_tailscale", "true"); err != nil {
		t.Fatal(err)
	}
	has(t, review(), service.PanelRemovalWarning, "Remove anyway", "Cancel")
}
