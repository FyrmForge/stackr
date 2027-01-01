package admin_test

import (
	"context"
	"html"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

const tsRef = "ghcr.io/fyrmforge/stackr-tailscale:1"

func bundledTSManifest(t *testing.T) []byte {
	t.Helper()
	mf, err := os.ReadFile("../../../service/internal/extmanifest/testdata/tailscale.yml")
	if err != nil {
		t.Fatal(err)
	}
	return mf
}

func legacyTSManifest(t *testing.T) []byte {
	t.Helper()
	raw, _, _ := strings.Cut(string(bundledTSManifest(t)), "\nlifecycle:")
	raw = strings.Replace(raw, "contract: 2", "contract: 1", 1)
	return []byte(strings.Replace(raw, "\nrun:", "\nnetwork:\n  - stackr_proxy: true\n    reason: Private ingress.\nrun:", 1))
}

// tsSite is a site that still ships a legacy Tailscale image.
func tsSite(t *testing.T) (s *webtest.Site, do func(method, path string, form url.Values) string) {
	t.Helper()
	mf := legacyTSManifest(t)
	s = webtest.NewWith(t, nil, func(c *service.Config) { c.TailscaleImage = tsRef })
	s.Connectors(t).Release(tsRef, servicetest.Digest("a"), mf)
	root := s.Session(t, s.User(t, "root@x.test", true))
	return s, func(method, path string, form url.Values) string {
		rec := s.As(t, root, method, path, form)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s = %d\n%s", method, path, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
}

func tsHas(t *testing.T, body string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("missing %q in:\n%s", w, body)
		}
	}
}

func tsLacks(t *testing.T, body string, no ...string) {
	t.Helper()
	for _, w := range no {
		if strings.Contains(body, w) {
			t.Errorf("unexpected %q in:\n%s", w, body)
		}
	}
}

// There is one way in: the "+ Add connector" picker. Tailscale is in it while
// an image is set and nothing is installed; the list has no Install button.
func TestAdminTailscaleIsPickedNotInstalledByButton(t *testing.T) {
	s, do := tsSite(t)
	list := do("GET", "/-/admin/connectors", nil)
	tsLacks(t, list, "Install Tailscale")
	picker := do("GET", "/-/admin/connectors/new", nil)
	tsHas(t, picker, `name="name" value="tailscale"`, "Serves private sites over your tailnet or Headscale.")

	if rec := s.Do(t, "GET", "/-/admin/connectors/new", nil); rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), "/connectors/tailscale") {
		t.Error("picker shown to a non-admin")
	}

	// the built-in list off: Tailscale is not listed, and the dialog says no list is on
	s2 := webtest.New(t)
	l, err := s2.Store.CatalogLists.Get(context.Background(), "default")
	if err != nil {
		t.Fatal(err)
	}
	l.Enabled = false
	if err := s2.Store.CatalogLists.Update(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	root := s2.Session(t, s2.User(t, "root@y.test", true))
	body := s2.As(t, root, "GET", "/-/admin/connectors/new", nil).Body.String()
	tsLacks(t, body, `name="name" value="tailscale"`, "Not available in this build.")
	tsHas(t, body, "No list is switched on.")
}

// A legacy bundled image opens setup in the same dialog.
func TestAdminLegacyTailscalePickOpensSetup(t *testing.T) {
	_, do := tsSite(t)

	setup := tsPickBody(t, do)
	tsHas(t, setup, `name="mode"`, "/-/admin/connectors/new/x-", "Joining your tailnet. This can take a minute.",
		"<details><summary", ">Details</summary>", "Can see your addresses", "your Headscale address if you use Headscale", `name="memory"`, `name="cpu"`, "Runs on controller.", `name="pick"`)
	tsLacks(t, setup, "/tailscale/cancel", `name="node"`, "Step 2 of", "Review what it may do", "Install</button>", "warnings.write", "addresses.read",
		"does not stop it reaching", "Fingerprint", "Digest", "Offers ways to put")
	if n := strings.Count(setup, ">Details</summary>"); n != 1 {
		t.Errorf("%d Details sections, want one", n)
	}
	// closed at rest
	tsLacks(t, setup, "<details open><summary class=\"cursor-pointer text-sm font-medium text-rw-text\">Details")

	// installed, not connected: no entry to install again, a row in the list
	picker := do("GET", "/-/admin/connectors/new", nil)
	tsLacks(t, picker, `name="name" value="tailscale"`)
	tsHas(t, picker, "installed")
	list := do("GET", "/-/admin/connectors", nil)
	tsHas(t, list, "Tailscale", "Setup not finished", ">Finish setup</button>", "/connectors/new/x-", "?modal=1")

	// the route of an installed one is the form, without the pick's cancel
	again := do("GET", "/-/admin/connectors/tailscale", nil)
	tsHas(t, again, `name="mode"`)
	tsLacks(t, again, "/tailscale/cancel")

}

// Closing the dialog after a pick keeps the install as "Setup not finished":
// nothing is wired to the dialog's close.
func TestAdminTailscaleCloseKeepsPickInstall(t *testing.T) {
	s, do := tsSite(t)
	tsPickBody(t, do)
	rows, err := s.Store.ConnectorInstalls.ListAll(context.Background())
	if err != nil || len(rows) != 1 {
		t.Fatalf("installs: %v %v", rows, err)
	}
	tsHas(t, do("GET", "/-/admin/connectors", nil), "Setup not finished", ">Finish setup</button>")
}

// A pick whose image cannot be read shows one line and a retry in the dialog,
// and leaves nothing installed.
func TestAdminTailscalePickFailureOffersRetry(t *testing.T) {
	s := webtest.NewWith(t, nil, func(c *service.Config) { c.TailscaleImage = tsRef })
	root := s.Session(t, s.User(t, "root@z.test", true))
	rec := s.As(t, root, "POST", "/-/admin/connectors/catalog/pick", url.Values{"list": {"default"}, "name": {"tailscale"}})
	body := rec.Body.String()
	if rec.Code == http.StatusOK {
		t.Fatalf("unreadable image reviewed: %s", body)
	}
	tsHas(t, body, "Try again", `hx-post="/-/admin/connectors/catalog/pick?`)
	if rows, err := s.Store.ConnectorInstalls.ListAll(context.Background()); err != nil || len(rows) != 0 {
		t.Fatalf("installs: %v %v", rows, err)
	}
}

// The note left by a Tailscale removal shows on the Connectors page (also after a
// reload) and goes on Dismiss.
func TestAdminTailscaleLeftoverNote(t *testing.T) {
	s, do := tsSite(t)
	const note = "Logged out. Delete stackr-test-1 in Tailscale Machines."
	tsLacks(t, do("GET", "/-/admin/connectors", nil), "Delete stackr-test-1", "Dismiss")

	if err := s.Store.Settings.Set(context.Background(), "tailscale.leftover", note); err != nil {
		t.Fatal(err)
	}
	for range 2 { // and again on a reload
		tsHas(t, do("GET", "/-/admin/connectors", nil), note, "Dismiss", `hx-post="/-/admin/connectors/tailscale/leftover/dismiss"`)
	}
	do("POST", "/-/admin/connectors/tailscale/leftover/dismiss", url.Values{"note": {note}})
	tsLacks(t, do("GET", "/-/admin/connectors", nil), "Delete stackr-test-1", "Dismiss")
}

// The dialog that says "Joining your tailnet" watches the list from the state it
// was drawn in (?was=), so a join that ends before the stream's first read still
// sends.
func TestAdminTailscaleJoiningDialogStreamHasAMark(t *testing.T) {
	mf := legacyTSManifest(t)
	// the test's connector runs the example kind, which needs a token
	mf = []byte(strings.Replace(string(mf), "    fields:\n", "    fields:\n      - name: token\n        label: Token\n        type: secret\n        required: true\n", 1))
	s := webtest.NewWith(t, nil, func(c *service.Config) { c.TailscaleImage = tsRef + "@" + servicetest.Digest("b") })
	x := s.Connectors(t)
	x.Release(tsRef, servicetest.Digest("a"), mf)
	x.Release(tsRef, servicetest.Digest("b"), mf)
	root := s.Session(t, s.User(t, "root@x.test", true))
	do := func(method, path string, form url.Values) string {
		return s.As(t, root, method, path, form).Body.String()
	}
	tsPickBody(t, do)
	ctx := context.Background()
	rows, err := s.Store.ConnectorInstalls.ListAll(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("installs: %v %v", rows, err)
	}
	in := rows[0]
	in.Digest = servicetest.Digest("a")
	if err := s.Store.ConnectorInstalls.Update(ctx, in); err != nil {
		t.Fatal(err)
	}
	// connected, the connector has not reported: the device is still joining
	if _, err := s.Orch.AddConnector(ctx, service.ConnectorAdd{Kind: service.ConnectorKindName(in.ID), Values: map[string]string{"mode": "tailscale", "oauth_client_id": "id", "oauth_secret": "secret", "token": "t"}}); err != nil {
		t.Fatal(err)
	}
	tsHas(t, do("GET", "/-/admin/connectors/tailscale", nil), "Joining your tailnet", `sse-connect="/-/admin/connectors/live?was=`, `hx-trigger="sse:connectors"`)
}

func TestAdminTailscalePickRequiresLifecycleApproval(t *testing.T) {
	s := webtest.NewWith(t, nil, func(c *service.Config) { c.TailscaleImage = tsRef })
	s.Connectors(t).Release(tsRef, servicetest.Digest("a"), bundledTSManifest(t))
	root := s.Session(t, s.User(t, "root@x.test", true))
	rec := s.As(t, root, "POST", "/-/admin/connectors/catalog/pick", url.Values{"list": {"default"}, "name": {"tailscale"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("pick: %d %s", rec.Code, rec.Body)
	}
	tsHas(t, rec.Body.String(), "Approve and start install", "Remove owned split DNS entries", "Retire the recorded devices", "/-/admin/connectors/install/apply")
	if rows, err := s.Store.ConnectorInstalls.ListAll(t.Context()); err != nil || len(rows) != 0 {
		t.Fatalf("pick started install without approval: %v %v", rows, err)
	}
	form := url.Values{}
	for _, match := range regexp.MustCompile(`name="(image|source|digest|node|memory|cpu|approved)" value="([^"]+)"`).FindAllStringSubmatch(rec.Body.String(), -1) {
		form.Add(match[1], html.UnescapeString(match[2]))
	}
	permissions := form["approved"]
	if len(permissions) == 0 {
		t.Fatal("install review has no permissions to approve")
	}
	form.Del("approved")
	if refused := s.As(t, root, "POST", "/-/admin/connectors/install/apply", form); refused.Code != http.StatusUnprocessableEntity {
		t.Fatalf("install without permissions = %d %s", refused.Code, refused.Body)
	}
	form["approved"] = permissions
	started := s.As(t, root, "POST", "/-/admin/connectors/install/apply", form)
	if started.Code != http.StatusSeeOther && !strings.Contains(started.Header().Get("HX-Redirect"), "drawer=") {
		t.Fatalf("reviewed install = %d %s", started.Code, started.Body)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		rec := s.As(t, root, "GET", "/-/admin/connectors", nil)
		if strings.Contains(rec.Body.String(), "Finish setup") {
			tsLacks(t, rec.Body.String(), "/connectors/tailscale/uninstall")
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("installation did not open setup: %d %s", rec.Code, rec.Body)
		}
	}
}

// An installed Tailscale with no connection yet shows the update a list offers,
// as a connected one does. No dev override: the built-in list's pinned image is
// installed, and an added list offers a newer one.
func TestAdminTailscaleSetupRowOffersUpdate(t *testing.T) {
	s := webtest.New(t)
	ref, digest, _ := strings.Cut(s.Orch.TailscaleInstallRef(), "@")
	s.Connectors(t).Release(ref, digest, legacyTSManifest(t))
	root := s.Session(t, s.User(t, "root@x.test", true))
	do := func(method, path string, form url.Values) string {
		rec := s.As(t, root, method, path, form)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s = %d\n%s", method, path, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	tsPickBody(t, do)
	s.CatalogList(t, "Acme", "https://lists.example/acme.yml", `catalog: 1
name: Acme
entries:
  - kind: connector
    name: tailscale
    label: Tailscale
    publisher: Acme
    versions:
      - version: 2.0.0
        image: ghcr.io/fyrmforge/stackr-tailscale:2@`+servicetest.Digest("c")+`
        contract: 2
`, "")
	tsHas(t, do("GET", "/-/admin/connectors", nil), "Setup not finished", "Update available", "/update/review")
}

// The join dialog of an installed Tailscale still opens with the built-in list
// switched off (no Tailscale image to install now): the connector was installed
// before, so its form answers.
func TestAdminTailscaleFormOpensWithNoInstallImage(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	l, err := s.Store.CatalogLists.Get(ctx, "default")
	if err != nil {
		t.Fatal(err)
	}
	l.Enabled = false
	if err := s.Store.CatalogLists.Update(ctx, l); err != nil {
		t.Fatal(err)
	}
	s.Connectors(t).Release(tsRef, servicetest.Digest("a"), legacyTSManifest(t))
	root := s.Session(t, s.User(t, "root@x.test", true))
	plan := s.As(t, root, "POST", "/-/admin/connectors/install", url.Values{"image": {tsRef}})
	if plan.Code != http.StatusOK {
		t.Fatalf("plan = %d\n%s", plan.Code, plan.Body)
	}
	if rec := s.As(t, root, "POST", "/-/admin/connectors/install/apply", reviewForm(plan.Body.String())); rec.Code != http.StatusOK {
		t.Fatalf("install = %d\n%s", rec.Code, rec.Body)
	}
	if s.Orch.TailscaleInstallRef() != "" {
		t.Fatal("the install image is still offered; the list is not off")
	}
	rec := s.As(t, root, "GET", "/-/admin/connectors/tailscale", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("tailscale form = %d\n%s", rec.Code, rec.Body)
	}
	tsHas(t, rec.Body.String(), `name="mode"`)
}
