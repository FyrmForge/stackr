package canvas_test

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// offerList names the example connector: 1.2.0 with another digest than the
// installs run (a warning), and 1.3.0 to offer.
func offerList() string {
	return `catalog: 1
name: Acme
entries:
  - kind: connector
    name: example-dns
    label: Example DNS
    hint: Answers DNS.
    publisher: Acme
    versions:
      - version: 1.2.0
        image: ghcr.io/acme/dns:1.2@` + servicetest.Digest("d") + `
        contract: 1
      - version: 1.3.0
        image: ghcr.io/acme/dns:1.3@` + servicetest.Digest("c") + `
        contract: 1
`
}

var reviewInput = regexp.MustCompile(`name="(image|source|digest|settings_revision|approved)" value="([^"]*)"`)

// An update on offer is reviewed at once from the drawer, the list's warning
// shows, and the typed step stays for another image; the same at both levels.
func TestXInstallUpdateOfferAtBothLevels(t *testing.T) {
	r := newXRig(t)
	r.env.CatalogList(t, "Acme", "https://lists.example/acme.yml", offerList(), "")
	r.env.Connectors(t).Release("ghcr.io/acme/dns:1.3", servicetest.Digest("c"), servicetest.OrgManifest("1.3.0", "addresses.read", "warnings.write"))
	// the rig's two installs, brought to the list's repository at 1.2.0 (one install per connector a level)
	ctx := context.Background()
	orgID, srvID := r.orgInst, r.srvInst
	for _, id := range []string{orgID, srvID} {
		in, err := r.env.Store.ConnectorInstalls.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		in.Source, in.Manifest = "ghcr.io/acme/dns:1", strings.Replace(in.Manifest, "version: 3.0.0", "version: 1.2.0", 1)
		if err := r.env.Store.ConnectorInstalls.Update(ctx, in); err != nil {
			t.Fatal(err)
		}
	}

	for _, c := range []struct {
		name, label, settings, base string
		as                          browser
	}{
		{"org", "Acme DNS", "/acme/-/xconnectors/" + orgID + "?tab=settings", "/acme/-/drawer/connectors/installs/" + orgID, r.owner},
		{"server", "Server DNS", "/-/xconnectors/" + srvID + "?tab=settings", "/-/admin/connectors/installs/" + srvID, r.admin},
	} {
		body := c.as.do(t, "GET", c.settings, nil, true).Body.String()
		has(t, body, "Update available", "1.3.0", `hx-get="`+c.base+`/update/review"`, "The list names another image for this version.")
		lacks(t, body, `/update?modal=1"`)
		status := c.as.do(t, "GET", strings.Replace(c.settings, "tab=settings", "tab=status", 1), nil, true).Body.String()
		has(t, status, "The list names another image for this version. The installed one stays.")
		lacks(t, status, "No warnings.")

		rec := c.as.do(t, "GET", c.base+"/update/review", nil, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s review = %d\n%s", c.name, rec.Code, rec.Body)
		}
		review := rec.Body.String()
		has(t, review, "Update "+c.label, "1.3.0", ">Update</button>", "Back")
		form := url.Values{}
		for _, m := range reviewInput.FindAllStringSubmatch(review, -1) {
			form.Add(m[1], m[2])
		}
		if !strings.HasPrefix(form.Get("image"), "ghcr.io/acme/dns@sha256:") {
			t.Fatalf("%s review image = %q", c.name, form.Get("image"))
		}
		done := c.as.do(t, "POST", c.base+"/update/apply", form, true)
		if done.Code != http.StatusOK || !strings.Contains(done.Body.String(), "Updated to 1.3.0.") {
			t.Fatalf("%s apply = %d\n%s", c.name, done.Code, done.Body)
		}
		body = c.as.do(t, "GET", c.settings, nil, true).Body.String()
		lacks(t, body, "Update available", "The list names another image")

		// a stranger and a member do not reach the review
		if c.name == "org" {
			if rec := r.member.do(t, "GET", c.base+"/update/review", nil, true); rec.Code == http.StatusOK {
				t.Errorf("member reached the update review: %d", rec.Code)
			}
			if rec := r.outsider.do(t, "GET", c.base+"/update/review", nil, true); rec.Code == http.StatusOK {
				t.Errorf("another org reached the update review: %d", rec.Code)
			}
		}
	}
}

// Without an offer the Update button still opens the typed step.
func TestXInstallUpdateWithoutOfferTypesAnImage(t *testing.T) {
	r := newXRig(t)
	body := r.owner.do(t, "GET", r.orgPath("?tab=settings"), nil, true).Body.String()
	has(t, body, `hx-get="/acme/-/drawer/connectors/installs/`+r.orgInst+`/update?modal=1"`)
	lacks(t, body, "Update available", "/update/review")
	rec := r.owner.do(t, "GET", "/acme/-/drawer/connectors/installs/"+r.orgInst+"/update/review", nil, true)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Step 1 of 3: Image") {
		t.Fatalf("no offer: review = %d\n%s", rec.Code, rec.Body)
	}
}
