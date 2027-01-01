package connpanel_test

import (
	"context"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/servicetest"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

const (
	srvBase = "/-/admin/connectors"
	orgBase = "/acme/-/drawer/connectors"
)

// rig is a site, its fake outside registry, and one level's way in: the
// server's Connectors tab for an admin, or the org's for its owner.
type rig struct {
	s    *webtest.Site
	x    *servicetest.Connectors
	srv  bool
	base string
	org  *string
	do   func(method, path string, form url.Values) *httptest.ResponseRecorder
}

// levels runs f at the server level and at the org level, each on a site of
// its own with one release, ghcr.io/acme/dns:1, asking for two permissions.
func levels(t *testing.T, f func(t *testing.T, r *rig)) {
	for _, srv := range []bool{true, false} {
		name := "org"
		if srv {
			name = "server"
		}
		t.Run(name, func(t *testing.T) {
			s := webtest.New(t)
			r := &rig{s: s, x: s.Connectors(t), srv: srv, base: orgBase, org: &s.Org}
			r.do = func(method, path string, form url.Values) *httptest.ResponseRecorder {
				return s.Do(t, method, path, form)
			}
			if srv {
				root := s.Session(t, s.User(t, "root@x.test", true))
				r.base, r.org = srvBase, nil
				r.do = func(method, path string, form url.Values) *httptest.ResponseRecorder {
					return s.As(t, root, method, path, form)
				}
			}
			r.x.Release("ghcr.io/acme/dns:1", servicetest.Digest("a"), r.mf("1.0.0", "addresses.read", "nodes.read"))
			f(t, r)
		})
	}
}

// mf is the manifest of the example connector: with the dns job at server
// level, without it at org level, where that job is refused.
func (r *rig) mf(version string, perms ...string) []byte {
	if r.srv {
		return servicetest.Manifest(version, perms...)
	}
	return servicetest.OrgManifest(version, perms...)
}

var hiddenRe = regexp.MustCompile(`<input type="hidden" name="(\w+)" value="([^"]*)">`)

// shown is what a review posts besides its numbers and its node: its hidden
// inputs.
func shown(body string) url.Values {
	v := url.Values{}
	for _, m := range hiddenRe.FindAllStringSubmatch(body, -1) {
		v.Add(m[1], html.UnescapeString(m[2]))
	}
	return v
}

func (r *rig) review(t *testing.T) (string, url.Values) {
	t.Helper()
	rec := r.do("POST", r.base+"/install", url.Values{"image": {"ghcr.io/acme/dns:1"}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Step 2 of 3: Review") {
		t.Fatalf("review = %d\n%s", rec.Code, rec.Body)
	}
	return rec.Body.String(), shown(rec.Body.String())
}

func (r *rig) installs(t *testing.T) int {
	t.Helper()
	rows, err := r.s.Store.ConnectorInstalls.ListAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(rows)
}

// installed makes one install through the screens and returns its id.
func (r *rig) installed(t *testing.T) string {
	t.Helper()
	_, form := r.review(t)
	if rec := r.do("POST", r.base+"/install/apply", form); rec.Code != http.StatusOK {
		t.Fatalf("install = %d\n%s", rec.Code, rec.Body)
	}
	rows, _ := r.s.Store.ConnectorInstalls.ListAll(context.Background())
	return rows[0].ID
}

func need(t *testing.T, body string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("missing %q in:\n%s", w, body)
		}
	}
}

func lack(t *testing.T, body string, no ...string) {
	t.Helper()
	for _, w := range no {
		if strings.Contains(body, w) {
			t.Errorf("unexpected %q in:\n%s", w, body)
		}
	}
}

func cloneForm(v url.Values) url.Values {
	out := url.Values{}
	for k, vs := range v {
		out[k] = slices.Clone(vs)
	}
	return out
}

func TestLifecycleInstallReviewAndStatusDrawer(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		m := strings.Replace(string(r.mf("1.0.0", "addresses.read")), "contract: 1", "contract: 2", 1)
		i, j := strings.Index(m, "network:\n"), strings.Index(m, "run:\n")
		r.x.Release("ghcr.io/acme/dns:1", servicetest.Digest("a"), []byte(m[:i]+m[j:]+`
lifecycle:
  install:
    permissions: []
    warnings: [This prepares connector state.]
    steps:
      - id: prepare
        name: Prepare state
        command: [connector, command-must-stay-private]
        retry_safe: true
  active:
    command: [connector, serve]
    permissions: [private_listener]
`))
		body, form := r.review(t)
		need(t, body, "Prepare state", "This prepares connector state.", "Approve and start install", `type="checkbox" name="approved" value="addresses.read"`)
		lack(t, body, "command-must-stay-private", "stackr does not block other hosts yet.")
		if rec := r.do("POST", r.base+"/install/apply", form); rec.Code != http.StatusUnprocessableEntity || r.installs(t) != 0 {
			t.Fatalf("unapproved install = %d\n%s", rec.Code, rec.Body)
		}
		form.Add("approved", "addresses.read")
		r.s.Docker.Edit(func() { r.s.Docker.ExitCode = 2 })
		rec := r.do("POST", r.base+"/install/apply", form)
		if rec.Code != http.StatusOK || r.installs(t) != 1 {
			t.Fatalf("approved install = %d\n%s", rec.Code, rec.Body)
		}
		target, err := url.Parse(rec.Header().Get("HX-Redirect"))
		if err != nil || !strings.HasPrefix(target.Query().Get("drawer"), "xinstall:") {
			t.Fatalf("install must open its status drawer, got %q", rec.Header().Get("HX-Redirect"))
		}
		id := strings.TrimPrefix(target.Query().Get("drawer"), "xinstall:")
		status := r.do("GET", strings.TrimSuffix(target.Path, "/")+"/-/xconnectors/"+id, nil)
		if status.Code != http.StatusOK {
			t.Fatalf("reload status drawer = %d\n%s", status.Code, status.Body)
		}
		need(t, status.Body.String(), "Prepare state", `sse-swap="status"`)
		lack(t, status.Body.String(), "Installed. Add a connection to use it.")
	})
}

func TestLifecycleUpgradeReviewBindsSettings(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		manifest := func(version, upgrade string) []byte {
			m := strings.Replace(string(r.mf(version)), "contract: 1", "contract: 2", 1)
			i, j := strings.Index(m, "network:\n"), strings.Index(m, "run:\n")
			return []byte(m[:i] + m[j:] + `
lifecycle:
  active:
    command: [connector, serve]
    permissions: [private_listener]
` + upgrade)
		}
		r.x.Release("ghcr.io/acme/dns:1", servicetest.Digest("a"), manifest("1.0.0", ""))
		r.x.Release("ghcr.io/acme/dns:2", servicetest.Digest("b"), manifest("2.0.0", `  upgrade:
    permissions: []
    warnings: [Updates local state.]
    steps:
      - id: migrate
        name: Migrate local state
        command: [connector, migrate]
`))
		id := r.installed(t)
		up := r.base + "/installs/" + id + "/update"
		var rec *httptest.ResponseRecorder
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			rec = r.do("POST", up, url.Values{"image": {"ghcr.io/acme/dns:2"}})
			if rec.Code == http.StatusOK {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("upgrade review = %d\n%s", rec.Code, rec.Body)
			}
		}
		review := rec.Body.String()
		need(t, review, "Approve and start upgrade", "Migrate local state", "Updates local state.")
		form := shown(review)
		if form.Get("settings_revision") == "" {
			t.Fatal("missing reviewed settings revision")
		}
		stale := cloneForm(form)
		stale.Set("settings_revision", "stale")
		if denied := r.do("POST", up+"/apply", stale); denied.Code != http.StatusUnprocessableEntity {
			t.Fatalf("stale upgrade = %d\n%s", denied.Code, denied.Body)
		}
		rec = r.do("POST", up+"/apply", form)
		target, err := url.Parse(rec.Header().Get("HX-Redirect"))
		if err != nil || rec.Code != http.StatusOK || target.Query().Get("drawer") != "xinstall:"+id {
			t.Fatalf("queued upgrade = %d, redirect %q\n%s", rec.Code, rec.Header().Get("HX-Redirect"), rec.Body)
		}
		lack(t, rec.Body.String(), "Updated to 2.0.0.")
	})
}

// The picker ends with the install row, and step 1 asks for the image with
// the registry login closed.
func TestInstallPickerAndStepOne(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		body := r.do("GET", r.base+"/new?pick=1", nil).Body.String()
		need(t, body, "Install from an image", "Type the image of a connector somebody else wrote.", `hx-get="`+r.base+`/install"`)
		if strings.LastIndex(body, "Install from an image") < strings.LastIndex(body, "Search connectors") {
			t.Errorf("the install row is not last:\n%s", body)
		}
		b := r.do("GET", r.base+"/install", nil).Body.String()
		need(t, b, "Step 1 of 3: Image", `name="image"`, "Add registry login", ">Read it</button>", `hx-get="`+r.base+`/new?pick=1"`, `type="password"`)
		lack(t, b, `<details class="mb-1" open`)
		need(t, r.do("GET", r.base+"/install?image=ghcr.io/x:1&reg_user=me", nil).Body.String(), `value="ghcr.io/x:1"`, `value="me"`, `<details class="mb-1" open`)
	})
}

// The review shows every part of the plan and posts only what it shows.
func TestInstallReview(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		body, form := r.review(t)
		need(t, body, "Who it is", ">Example DNS<", ">1.0.0<", "What it does", "Draws its own setup steps in the panel",
			"What it may do", "Can see your addresses and which server serves each", `<span class="font-mono">addresses.read</span>`, "Because of addresses.read.",
			"Where it may connect", "api.example.com", "To call the provider API.", "stackr does not stop it reaching other hosts yet.",
			"What will run", `title="ghcr.io/acme/dns:1"`, `data-copy="ghcr.io/acme/dns:1"`, "sha256:aaaaaaaaaaaa…", `title="`+servicetest.Digest("a")+`"`,
			"data-undo", `aria-label="Undo Node"`, "64 MB", ">0.25<",
			`aria-label="Edit Node"`, `aria-label="Edit Memory"`, `aria-label="Edit CPU"`,
			`type="radio" name="node"`, `name="memory"`, `name="cpu"`,
			">Back</button>", ">Cancel</button>", ">Install</button>", "Installing. This can take a minute.", "group-[.htmx-request]:hidden")
		if r.srv {
			need(t, body, "Manages DNS records")
			need(t, body, "It can see the provider logins of every org it is shared with.")
		} else {
			lack(t, body, "provider logins")
		}
		lack(t, body, "Enter the registry password again", "reg_pass")
		// every row with a pencil is a whole read-first row, as <settings-read> expects
		for _, part := range []string{"data-read", "data-val", "data-undo", "data-editor"} {
			if n, rows := strings.Count(body, part), strings.Count(body, "data-row"); n != rows || rows != 3 {
				t.Errorf("%s appears %d times for %d rows", part, n, rows)
			}
		}
		if got := form["approved"]; !slices.Equal(got, []string{"addresses.read", "nodes.read"}) {
			t.Errorf("approved = %v", got)
		}
		if form.Get("digest") != servicetest.Digest("a") || form.Get("image") != "ghcr.io/acme/dns@"+servicetest.Digest("a") {
			t.Errorf("hidden = %v", form)
		}
		if form.Get("source") != "ghcr.io/acme/dns:1" || len(form) != 4 {
			t.Errorf("the review holds more than image, digest, source and approved: %v", form)
		}
	})
}

// A refusal shows under the image field and keeps the image name, never the
// password.
func TestInstallRefusals(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		r.x.Release("ghcr.io/acme/bad:1", servicetest.Digest("b"), r.mf("1.0.0", "secrets.read"))
		r.x.Private("ghcr.io/acme/private:1")
		for _, c := range []struct{ image, want string }{
			{"no spaces allowed", "Give the image name"},
			{"ghcr.io/acme/missing:1", "The registry has no such image."},
			{"ghcr.io/acme/private:1", "The registry refused the login, or the image is private."},
			{"ghcr.io/acme/bad:1", "secrets.read"},
		} {
			rec := r.do("POST", r.base+"/install", url.Values{"image": {c.image}, "reg_user": {"me"}, "reg_pass": {"hunter2-secret"}})
			b := rec.Body.String()
			if rec.Code != http.StatusUnprocessableEntity {
				t.Errorf("%q = %d", c.image, rec.Code)
			}
			need(t, b, "Step 1 of 3: Image", c.want, `value="`+html.EscapeString(c.image)+`"`, `id="error-image" data-has-error="true"`, `value="me"`, `<details class="mb-1" open`)
			lack(t, b, "hunter2-secret", "Step 2 of 3")
		}
		if r.installs(t) != 0 || r.x.Copies() != 0 {
			t.Error("a refusal stored or copied something")
		}
	})
}

// The registry password reaches the registry and never a page: not step 1,
// not the review (which asks for it again), not the done screen, not a
// refusal.
func TestInstallPasswordNeverShown(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		const secret = "hunter2-secret"
		rec := r.do("POST", r.base+"/install", url.Values{"image": {"ghcr.io/acme/dns:1"}, "reg_user": {"me"}, "reg_pass": {secret}})
		b := rec.Body.String()
		need(t, b, "Enter the registry password again to install.", `name="reg_user"`, `value="me"`, `name="reg_pass"`, `type="password"`)
		lack(t, b, secret)
		if !slices.Contains(r.x.Logins(), "me:"+secret) {
			t.Errorf("the login did not reach the registry: %v", r.x.Logins())
		}
		form := shown(b)
		form.Set("reg_user", "me")
		form.Set("reg_pass", secret)
		bad := cloneForm(form)
		bad.Set("digest", servicetest.Digest("c"))
		refused := r.do("POST", r.base+"/install/apply", bad)
		need(t, refused.Body.String(), "That is not the version that was reviewed.", "Enter the registry password again to install.")
		lack(t, refused.Body.String(), secret)
		done := r.do("POST", r.base+"/install/apply", form)
		need(t, done.Body.String(), "Installed. Add a connection to use it.")
		lack(t, done.Body.String(), secret)
		if !slices.Contains(r.x.Logins(), "me:"+secret) {
			t.Error("the login did not reach the copy")
		}
	})
}

// A manifest's text is untrusted: it is escaped wherever it shows.
func TestInstallHostileManifestEscaped(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		m := string(r.mf("1.0.0", "addresses.read"))
		m = strings.Replace(m, "label: Example DNS", `label: "<script>alert(1)</script>"`, 1)
		m = strings.Replace(m, "hint: Manages zones held in a small in memory provider.", `hint: "<img src=x onerror=alert(2)>"`, 1)
		m = strings.Replace(m, "Because of addresses.read.", `'"><svg onload=alert(3)>'`, 1)
		m = strings.Replace(m, "To call the provider API.", `'<b onclick=alert(4)>'`, 1)
		r.x.Release("ghcr.io/acme/evil:1", servicetest.Digest("e"), []byte(m))
		rec := r.do("POST", r.base+"/install", url.Values{"image": {"ghcr.io/acme/evil:1"}})
		b := rec.Body.String()
		need(t, b, "Step 2 of 3: Review", "&lt;script&gt;alert(1)&lt;/script&gt;", "&lt;img src=x onerror=alert(2)&gt;", "&lt;svg onload=alert(3)&gt;", "&lt;b onclick=alert(4)&gt;")
		lack(t, b, "<script>alert", "<img src=x", "<svg onload", "<b onclick")
	})
}

// The whole install, from the review as shown: done, with the picker one
// click away listing the new kind, and the grants exactly what was listed.
func TestInstallRun(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		_, form := r.review(t)
		form.Set("memory", "96")
		rec := r.do("POST", r.base+"/install/apply", form)
		b := rec.Body.String()
		if rec.Code != http.StatusOK {
			t.Fatalf("install = %d\n%s", rec.Code, b)
		}
		need(t, b, "Step 3 of 3: Install", "Installed. Add a connection to use it.", ">Close</button>", `hx-get="`+r.base+`/new?pick=1"`, ">Add connector</button>")
		rows, _ := r.s.Store.ConnectorInstalls.ListAll(context.Background())
		if len(rows) != 1 || rows[0].MemoryMB != 96 || (rows[0].OrgID == nil) != r.srv {
			t.Fatalf("rows = %+v", rows)
		}
		gs, _ := r.s.Store.ConnectorGrants.List(context.Background(), rows[0].ID)
		var got []string
		for _, g := range gs {
			got = append(got, g.Permission)
		}
		slices.Sort(got)
		if !slices.Equal(got, form["approved"]) {
			t.Errorf("grants %v, shown %v", got, form["approved"])
		}
		if r.srv { // an org's connector has no dns job, so the picker has no connection to offer for it
			need(t, r.do("GET", r.base+"/new?pick=1", nil).Body.String(), "/new/x-"+rows[0].ID)
		}
	})
}

// A closed dialog or a cut request does not stop the install: the browser
// goes away at the first health check, and the install is there after.
func TestInstallSurvivesACutRequest(t *testing.T) {
	s := webtest.New(t)
	x := s.Connectors(t)
	x.Release("ghcr.io/acme/dns:1", servicetest.Digest("a"), servicetest.OrgManifest("1.0.0", "addresses.read"))
	rec := s.Do(t, "POST", orgBase+"/install", url.Values{"image": {"ghcr.io/acme/dns:1"}})
	form := shown(rec.Body.String())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	x.OnDial(cancel)
	s.DoCtx(ctx, t, "POST", orgBase+"/install/apply", form)
	if ctx.Err() == nil {
		t.Fatal("the request was never cut")
	}
	rows, _ := s.Store.ConnectorInstalls.ListAll(context.Background())
	if len(rows) != 1 {
		t.Errorf("installs after a cut request = %d", len(rows))
	}
}

// A tampered post is the service's to refuse, and the person sees it as a
// refusal on the review: a permission left out, an extra one, another digest.
func TestInstallTamperedPost(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		r.x.Release("ghcr.io/acme/dns:2", servicetest.Digest("b"), r.mf("2.0.0", "addresses.read", "nodes.read"))
		_, form := r.review(t)

		less := cloneForm(form)
		less["approved"] = []string{"addresses.read"}
		rec := r.do("POST", r.base+"/install/apply", less)
		need(t, rec.Body.String(), "Step 2 of 3: Review", "which was not approved.", ">Install</button>")
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("left out = %d", rec.Code)
		}

		other := cloneForm(form)
		other.Set("digest", servicetest.Digest("b"))
		rec = r.do("POST", r.base+"/install/apply", other)
		need(t, rec.Body.String(), "That is not the version that was reviewed.", "Step 2 of 3: Review")
		if rec.Code != http.StatusUnprocessableEntity || r.installs(t) != 0 {
			t.Errorf("another digest = %d, installs %d", rec.Code, r.installs(t))
		}

		extra := cloneForm(form)
		extra.Add("approved", "secrets.read")
		rec = r.do("POST", r.base+"/install/apply", extra)
		need(t, rec.Body.String(), "does not ask for", "secrets.read", "Step 2 of 3: Review")
		if rec.Code != http.StatusUnprocessableEntity || r.installs(t) != 0 {
			t.Errorf("an extra permission = %d, installs %d", rec.Code, r.installs(t))
		}
	})
}

// A number that is not a number is a refusal on the review, not a default.
func TestInstallBadLimits(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		_, form := r.review(t)
		form.Set("memory", "lots")
		rec := r.do("POST", r.base+"/install/apply", form)
		need(t, rec.Body.String(), "Give the memory in MB, at least 16.", "Step 2 of 3: Review", `value="lots"`, `name="source" value="ghcr.io/acme/dns:1"`)
		if rec.Code != http.StatusUnprocessableEntity || r.installs(t) != 0 {
			t.Errorf("bad memory = %d, installs %d", rec.Code, r.installs(t))
		}
		form.Set("memory", "4")
		need(t, r.do("POST", r.base+"/install/apply", form).Body.String(), "Give the memory in MB, at least 16.")
		if r.installs(t) != 0 {
			t.Error("a memory below the least installed")
		}
	})
}

// The update dialog: step 1 prefilled, the review with what changes on top,
// the approval, and the done line.
func TestUpdateThroughTheDialog(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		id := r.installed(t)
		r.x.Release("ghcr.io/acme/dns:2", servicetest.Digest("b"), r.mf("1.1.0", "addresses.read", "nodes.read", "warnings.write"))
		up := r.base + "/installs/" + id + "/update"

		b := r.do("GET", up, nil).Body.String()
		need(t, b, "<confirm-dialog", "Update Example DNS", "Step 1 of 3: Image", `value="ghcr.io/acme/dns:1"`, " autofocus", `hx-post="`+up+`"`, ">Cancel</button>")
		lack(t, b, "Add a connector")
		lack(t, r.do("GET", up+"?body=1", nil).Body.String(), "<confirm-dialog")

		rec := r.do("POST", up, url.Values{"image": {"ghcr.io/acme/dns:2"}})
		b = rec.Body.String()
		if rec.Code != http.StatusOK {
			t.Fatalf("update plan = %d\n%s", rec.Code, b)
		}
		need(t, b, "Update to 1.1.0", "1.0.0 to 1.1.0", "It asks for more. The current version keeps running until you approve.",
			"warnings.write", "Because of warnings.write.", ">Approve and update</button>", `hx-post="`+up+`/apply"`, ">Cancel</button>", "Updating. This can take a minute.")
		lack(t, b, `aria-label="Edit`, `type="radio"`, `name="memory"`, ">Install</button>")
		form := shown(b)
		if want := []string{"addresses.read", "nodes.read", "warnings.write"}; !slices.Equal(form["approved"], want) {
			t.Fatalf("approved = %v", form["approved"])
		}

		less := cloneForm(form)
		less["approved"] = []string{"addresses.read", "nodes.read"}
		bad := r.do("POST", up+"/apply", less)
		need(t, bad.Body.String(), "which was not approved.", "Update to 1.1.0", ">Approve and update</button>")
		if bad.Code != http.StatusUnprocessableEntity {
			t.Errorf("tampered update = %d", bad.Code)
		}

		more := cloneForm(form)
		more.Add("approved", "secrets.read")
		if rec := r.do("POST", up+"/apply", more); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "does not ask for") {
			t.Errorf("an extra permission on an update = %d\n%s", rec.Code, rec.Body)
		}

		rec = r.do("POST", up+"/apply", form)
		if rec.Code != http.StatusOK {
			t.Fatalf("update = %d\n%s", rec.Code, rec.Body)
		}
		need(t, rec.Body.String(), "Step 3 of 3: Update", "Updated to 1.1.0.")
		row, err := r.s.Store.ConnectorInstalls.Get(context.Background(), id)
		if err != nil || row.Digest != servicetest.Digest("b") {
			t.Errorf("row = %+v, %v", row, err)
		}
		if gs, _ := r.s.Store.ConnectorGrants.List(context.Background(), id); len(gs) != 3 {
			t.Errorf("grants = %+v", gs)
		}
	})
}

// An update that asks for nothing new says Update and lists what was
// dropped; a version that never gets healthy is rolled back, with the
// service's sentence on the review.
func TestUpdateNothingNewAndRollback(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		id := r.installed(t)
		up := r.base + "/installs/" + id + "/update"
		r.x.Release("ghcr.io/acme/dns:2", servicetest.Digest("b"), r.mf("1.0.1", "addresses.read"))
		b := r.do("POST", up, url.Values{"image": {"ghcr.io/acme/dns:2"}}).Body.String()
		need(t, b, "Update to 1.0.1", "No longer asked:", "nodes.read", ">Update</button>")
		lack(t, b, "It asks for more", "Approve and update")

		r.x.Sick(func(image string) bool { return strings.Contains(image, servicetest.Digest("b")) })
		rec := r.do("POST", up+"/apply", shown(b))
		need(t, rec.Body.String(), "The old version is running again.", ">Update</button>")
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("rolled back = %d", rec.Code)
		}
		if row, _ := r.s.Store.ConnectorInstalls.Get(context.Background(), id); row.Digest != servicetest.Digest("a") {
			t.Errorf("digest after rollback = %s", row.Digest)
		}
	})
}

// An update to another connector is refused under the image field.
func TestUpdateWrongImage(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		id := r.installed(t)
		m := strings.Replace(string(r.mf("1.0.0", "addresses.read")), "name: example-dns", "name: other-dns", 1)
		r.x.Release("ghcr.io/acme/other:1", servicetest.Digest("d"), []byte(m))
		rec := r.do("POST", r.base+"/installs/"+id+"/update", url.Values{"image": {"ghcr.io/acme/other:1"}})
		need(t, rec.Body.String(), "That image is", "Step 1 of 3: Image")
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("wrong image = %d", rec.Code)
		}
	})
}

// Someone who may not install gets no row and no route: a member of the org
// is turned back, so is a user outside it and a plain user at server level.
func TestInstallAccess(t *testing.T) {
	s := webtest.New(t)
	s.Connectors(t)
	m := s.User(t, "member@acme.test", false)
	s.Member(t, s.Org, m, "member")
	member := s.Session(t, m)
	stranger := s.Session(t, s.User(t, "nobody@x.test", false))
	routes := []struct{ method, path string }{
		{"GET", "/install"}, {"POST", "/install"}, {"POST", "/install/apply"},
		{"GET", "/installs/abc/update"}, {"POST", "/installs/abc/update"}, {"POST", "/installs/abc/update/apply"},
	}
	for _, c := range []struct{ name, base, sess string }{
		{"member", orgBase, member}, {"stranger", orgBase, stranger}, {"plain user at server level", srvBase, stranger},
		{"org owner at server level", srvBase, ""},
	} {
		for _, rt := range routes {
			var rec *httptest.ResponseRecorder
			if c.sess == "" {
				rec = s.Do(t, rt.method, c.base+rt.path, url.Values{"image": {"ghcr.io/acme/dns:1"}})
			} else {
				rec = s.As(t, c.sess, rt.method, c.base+rt.path, url.Values{"image": {"ghcr.io/acme/dns:1"}})
			}
			if rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
				t.Errorf("%s %s %s%s = %d", c.name, rt.method, c.base, rt.path, rec.Code)
			}
		}
	}
	// a writer who is no owner sees the picker without the row
	if rec := s.As(t, member, "GET", orgBase+"/new", nil); rec.Code == http.StatusOK {
		lack(t, rec.Body.String(), "Install from an image")
	}
	need(t, s.Do(t, "GET", orgBase+"/new", nil).Body.String(), "Install from an image")
	// state changing routes answer only POST, behind the cross site guard
	if rec := s.Do(t, "GET", orgBase+"/install/apply", nil); rec.Code == http.StatusOK {
		t.Errorf("GET apply = %d", rec.Code)
	}
	if rec := s.DoNoCSRF(t, "POST", orgBase+"/install/apply"); rec.Code != http.StatusForbidden && rec.Code != http.StatusBadRequest {
		t.Errorf("a post with no cross site token = %d", rec.Code)
	}
}

// An install does not leak across levels or orgs: its update dialog is a 404
// from another org's owner, from the org route for a server install and from
// the server route for an org install.
func TestUpdateOfAnotherLevelIsNotFound(t *testing.T) {
	s := webtest.New(t)
	x := s.Connectors(t)
	x.Release("ghcr.io/acme/dns:1", servicetest.Digest("a"), servicetest.OrgManifest("1.0.0", "addresses.read"))
	root := s.Session(t, s.User(t, "root@x.test", true))
	as := func(sess string) func(method, path string, f url.Values) *httptest.ResponseRecorder {
		return func(method, path string, f url.Values) *httptest.ResponseRecorder {
			if sess == "" {
				return s.Do(t, method, path, f)
			}
			return s.As(t, sess, method, path, f)
		}
	}
	install := func(do func(string, string, url.Values) *httptest.ResponseRecorder, base string) {
		rec := do("POST", base+"/install", url.Values{"image": {"ghcr.io/acme/dns:1"}})
		if rec.Code != http.StatusOK {
			t.Fatalf("plan = %d\n%s", rec.Code, rec.Body)
		}
		if rec := do("POST", base+"/install/apply", shown(rec.Body.String())); rec.Code != http.StatusOK {
			t.Fatalf("install = %d\n%s", rec.Code, rec.Body)
		}
	}
	install(as(""), orgBase)
	install(as(root), srvBase)
	rows, _ := s.Store.ConnectorInstalls.ListAll(context.Background())
	if len(rows) != 2 {
		t.Fatalf("installs = %d", len(rows))
	}
	var orgID, srvID string
	for _, r := range rows {
		if r.OrgID == nil {
			srvID = r.ID
		} else {
			orgID = r.ID
		}
	}
	o2 := s.Env.Org(t, "other")
	u2 := s.User(t, "owner@other.test", false)
	s.Member(t, o2, u2, "owner")
	other := s.Session(t, u2)
	for _, c := range []struct {
		name string
		do   func(string, string, url.Values) *httptest.ResponseRecorder
		path string
	}{
		{"org install from the server route", as(root), srvBase + "/installs/" + orgID + "/update"},
		{"server install from the org route", as(""), orgBase + "/installs/" + srvID + "/update"},
		{"org install from another org", as(other), "/other/-/drawer/connectors/installs/" + orgID + "/update"},
	} {
		for _, method := range []string{"GET", "POST"} {
			if rec := c.do(method, c.path, url.Values{"image": {"ghcr.io/acme/dns:1"}}); rec.Code != http.StatusNotFound {
				t.Errorf("%s %s = %d, want 404", c.name, method, rec.Code)
			}
		}
		if rec := c.do("POST", c.path+"/apply", url.Values{"image": {"x"}}); rec.Code != http.StatusNotFound {
			t.Errorf("%s apply = %d, want 404", c.name, rec.Code)
		}
	}
}

// An org level install of an image with the dns job is allowed, and its review
// says each domain is checked before it is managed.
func TestInstallOrgMayHaveDNSJob(t *testing.T) {
	s := webtest.New(t)
	x := s.Connectors(t)
	x.Release("ghcr.io/acme/dns:1", servicetest.Digest("a"), servicetest.Manifest("1.0.0", "addresses.read"))
	rec := s.Do(t, "POST", orgBase+"/install", url.Values{"image": {"ghcr.io/acme/dns:1"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("plan = %d\n%s", rec.Code, rec.Body)
	}
	need(t, rec.Body.String(), "Manages DNS records", "stackr checks each domain is yours before it manages it.")
	lack(t, s.As(t, s.Session(t, s.User(t, "root@x.test", true)), "POST", srvBase+"/install", url.Values{"image": {"ghcr.io/acme/dns:1"}}).Body.String(), "checks each domain is yours")
}

// The request's own clock is shorter than the install's wait for the health
// check. A request cut by it, or by the client, before the install is
// refused still gets the service's sentence, never a bare failure.
func TestInstallRefusalReachesACutRequest(t *testing.T) {
	s := webtest.New(t)
	x := s.Connectors(t)
	x.Release("ghcr.io/acme/dns:1", servicetest.Digest("a"), servicetest.OrgManifest("1.0.0", "addresses.read"))
	form := shown(s.Do(t, "POST", orgBase+"/install", url.Values{"image": {"ghcr.io/acme/dns:1"}}).Body.String())
	x.Sick(func(string) bool { return true })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	x.OnDial(cancel)
	rec := s.DoCtx(ctx, t, "POST", orgBase+"/install/apply", form)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "did not answer its health check") {
		t.Fatalf("a refusal on a cut request = %d\n%s", rec.Code, rec.Body.String())
	}
}
