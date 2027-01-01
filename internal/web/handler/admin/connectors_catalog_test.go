package admin_test

import (
	"context"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// reviewField is one input a review posts back: its name and value.
var reviewField = regexp.MustCompile(`name="(image|source|digest|node|memory|cpu|approved|settings_revision)" value="([^"]*)"`)

// reviewForm is what a review posts: every field it carries, the permissions
// it shows all approved.
func reviewForm(body string) url.Values {
	form := url.Values{}
	for _, m := range reviewField.FindAllStringSubmatch(body, -1) {
		form.Add(m[1], html.UnescapeString(m[2]))
	}
	return form
}

// tsPick picks Tailscale on the add dialog the way the person does: from the
// built-in list, then its review. It answers the install.
func tsPick(t *testing.T, do func(method, path string, form url.Values) (int, string)) (int, string) {
	t.Helper()
	code, body := do("POST", "/-/admin/connectors/catalog/pick", url.Values{"list": {"default"}, "name": {"tailscale"}})
	if code != http.StatusOK {
		return code, body
	}
	return do("POST", "/-/admin/connectors/install/apply", reviewForm(body))
}

// tsPickBody is tsPick for a test whose do keeps only the body.
func tsPickBody(t *testing.T, do func(method, path string, form url.Values) string) string {
	t.Helper()
	_, body := tsPick(t, func(method, path string, form url.Values) (int, string) { return http.StatusOK, do(method, path, form) })
	return body
}

// tsInstall is the bound Tailscale install behind the connection at base.
func tsInstall(t *testing.T, s *webtest.Site, base string) string {
	t.Helper()
	id := s.Orch.TailscaleConnectionInstallID(context.Background(), base[strings.LastIndex(base, "/")+1:])
	if id == "" {
		t.Fatal("no Tailscale install behind the connection")
	}
	return id
}

// tsReviewPath is the review of the list's newer Tailscale version.
func tsReviewPath(t *testing.T, s *webtest.Site, base string) string {
	return "/-/admin/connectors/installs/" + tsInstall(t, s, base) + "/update/review"
}

// tsUpdate applies the update as the person does: its review, then the apply.
func tsUpdate(t *testing.T, s *webtest.Site, do func(method, path string, form url.Values) (int, string), base string) (int, string) {
	t.Helper()
	inst := tsInstall(t, s, base)
	code, body := do("GET", "/-/admin/connectors/installs/"+inst+"/update/review", nil)
	if code != http.StatusOK {
		return code, body
	}
	return do("POST", "/-/admin/connectors/installs/"+inst+"/update/apply", reviewForm(body))
}
