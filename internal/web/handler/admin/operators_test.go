package admin_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"html"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

const tinyDigest = "sha256:" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// tinyKV is a valid operator file; port and script vary per test.
func tinyKV(port, script string) string {
	return strings.Join([]string{
		"contract: 1", "name: tinykv", "label: TinyKV", "description: A small key value store.", `version: "1.0.0"`,
		"image: docker.io/example/tinykv:1.0.0", "port: " + port, "volumes:", "  - /data", "restart: unless-stopped",
		"slices:", "  noun: database", "  first: 1", "  max: 63",
		"actions:", "  ready:", "    script: |", "      " + script,
		"  slice_ensure:", "    command: [tinykv-op, slice-ensure]",
		"  slice_drop:", "    command: [tinykv-op, slice-drop]",
		"  grant_ensure:", "    command: [tinykv-op, grant-ensure]", "    secrets: stdin",
		"  grant_drop:", "    command: [tinykv-op, grant-drop]",
		"outputs:", "  url:", "    value: tinykv://{user}:{password}@{host}:{port}/{slot}", "",
	}, "\n")
}

func operatorSite(t *testing.T) (*webtest.Site, string) {
	t.Helper()
	s := webtest.NewWith(t, []service.Option{service.WithOutsideRegistry(func(_ context.Context, ref, _, _ string) (string, error) {
		if ref == "docker.io/example/tinykv:1.0.0" {
			return tinyDigest, nil
		}
		return "", errors.New("not found")
	})})
	return s, s.Session(t, s.User(t, "root@x.test", true))
}

func hashOf(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// approve posts the reviewed text back the way the approve form does.
func approve(t *testing.T, s *webtest.Site, root, text, source string, update bool) *httptest.ResponseRecorder {
	t.Helper()
	f := url.Values{"yaml": {text}, "hash": {hashOf(text)}, "digest": {tinyDigest}, "source": {source}}
	if update {
		f.Set("update", "1")
	}
	return s.As(t, root, "POST", "/-/admin/operators", f)
}

// postFile posts a multipart form with one file, as a browser's upload does.
func postFile(t *testing.T, s *webtest.Site, session, path string, data []byte) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "tinykv.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("HX-Request", "true")
	req.Header.Set("X-CSRF-Token", "tok")
	req.AddCookie(&http.Cookie{Name: "__Host-csrf", Value: "tok"})
	req.AddCookie(&http.Cookie{Name: s.Orch.Sessions().CookieName(), Value: session})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

// A pasted file reviews with nothing stored; approving stores it.
func TestOperatorImportPasteThenApprove(t *testing.T) {
	s, root := operatorSite(t)
	text := tinyKV("6390", "exec tinykv-ping")
	rec := s.As(t, root, "POST", "/-/admin/operators/review", url.Values{"yaml": {text}})
	b := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(b, "TinyKV") || !strings.Contains(b, tinyDigest) {
		t.Fatalf("review = %d\n%s", rec.Code, b)
	}
	if list := s.As(t, root, "GET", "/-/admin/operators", nil).Body.String(); !strings.Contains(list, "No operators yet.") {
		t.Fatalf("review stored something:\n%s", list)
	}
	rec = approve(t, s, root, text, "paste", false)
	if rec.Code != http.StatusOK || rec.Header().Get("HX-Redirect") != "/-/admin/operators/tinykv" {
		t.Fatalf("approve = %d, redirect %q\n%s", rec.Code, rec.Header().Get("HX-Redirect"), rec.Body.String())
	}
	if list := s.As(t, root, "GET", "/-/admin/operators", nil).Body.String(); !strings.Contains(list, "TinyKV") {
		t.Fatalf("imported operator not listed:\n%s", list)
	}
}

// A browser sends the pasted text with CRLF line ends and the hidden copy of it
// with plain ones: it is still the reviewed file.
func TestOperatorImportSurvivesBrowserLineEnds(t *testing.T) {
	s, root := operatorSite(t)
	text := tinyKV("6390", "exec tinykv-ping")
	rec := s.As(t, root, "POST", "/-/admin/operators/review", url.Values{"yaml": {strings.ReplaceAll(text, "\n", "\r\n")}})
	m := regexp.MustCompile(`name="hash" value="([0-9a-f]+)"`).FindStringSubmatch(rec.Body.String())
	if m == nil {
		t.Fatalf("review = %d, no hash\n%s", rec.Code, rec.Body)
	}
	f := url.Values{"yaml": {text}, "hash": {m[1]}, "digest": {tinyDigest}, "source": {"paste"}}
	if rec = s.As(t, root, "POST", "/-/admin/operators", f); rec.Header().Get("HX-Redirect") != "/-/admin/operators/tinykv" {
		t.Fatalf("import = %d\n%s", rec.Code, rec.Body)
	}
}

// An uploaded file goes through the same review.
func TestOperatorImportUpload(t *testing.T) {
	s, root := operatorSite(t)
	rec := postFile(t, s, root, "/-/admin/operators/review", []byte(tinyKV("6390", "exec tinykv-ping")))
	if b := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(b, "TinyKV") {
		t.Fatalf("upload review = %d\n%s", rec.Code, b)
	}
	if list := s.As(t, root, "GET", "/-/admin/operators", nil).Body.String(); !strings.Contains(list, "No operators yet.") {
		t.Fatal("upload review stored something")
	}
}

// A link that cannot be read is refused at the form, and the typed link stays.
func TestOperatorImportLinkRefused(t *testing.T) {
	s, root := operatorSite(t)
	rec := s.As(t, root, "POST", "/-/admin/operators/review", url.Values{"link": {"http://127.0.0.1:1/tinykv.yaml"}})
	if b := rec.Body.String(); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(b, `value="http://127.0.0.1:1/tinykv.yaml"`) {
		t.Fatalf("link refusal = %d\n%s", rec.Code, b)
	}
}

// A broken file shows its reason at the form and keeps the text.
func TestOperatorBrokenFileKeepsText(t *testing.T) {
	s, root := operatorSite(t)
	rec := s.As(t, root, "POST", "/-/admin/operators/review", url.Values{"yaml": {"name: ["}})
	b := rec.Body.String()
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(b, "name: [") {
		t.Fatalf("broken file = %d\n%s", rec.Code, b)
	}
	if list := s.As(t, root, "GET", "/-/admin/operators", nil).Body.String(); !strings.Contains(list, "No operators yet.") {
		t.Fatal("broken file stored something")
	}
}

// An update says what changes from the revision that runs now.
func TestOperatorUpdateShowsChanges(t *testing.T) {
	s, root := operatorSite(t)
	if rec := approve(t, s, root, tinyKV("6390", "exec tinykv-ping"), "paste", false); rec.Code != http.StatusOK {
		t.Fatalf("import = %d\n%s", rec.Code, rec.Body.String())
	}
	rec := s.As(t, root, "POST", "/-/admin/operators/review", url.Values{"yaml": {tinyKV("6391", "exec tinykv-ping")}})
	b := rec.Body.String()
	for _, want := range []string{"What changes", "Compared with revision 1", "Existing instances stay on their revision. New ones use this one.", ">Update<"} {
		if rec.Code != http.StatusOK || !strings.Contains(b, want) {
			t.Fatalf("update review = %d, no %q\n%s", rec.Code, want, b)
		}
	}
}

// An update's approve form carries the revision the review compared with, and
// an update that does not carry it is refused.
func TestOperatorUpdateFormCarriesReviewedRevision(t *testing.T) {
	s, root := operatorSite(t)
	if rec := approve(t, s, root, tinyKV("6390", "exec tinykv-ping"), "paste", false); rec.Code != http.StatusOK {
		t.Fatalf("import = %d\n%s", rec.Code, rec.Body.String())
	}
	text := tinyKV("6391", "exec tinykv-ping")
	rec := s.As(t, root, "POST", "/-/admin/operators/review", url.Values{"yaml": {text}})
	if !strings.Contains(rec.Body.String(), `name="current" value="1"`) {
		t.Fatalf("update form has no current revision\n%s", rec.Body.String())
	}
	f := url.Values{"yaml": {text}, "hash": {hashOf(text)}, "digest": {tinyDigest}, "source": {"paste"}, "update": {"1"}}
	if rec := s.As(t, root, "POST", "/-/admin/operators", f); !strings.Contains(rec.Body.String(), "was updated since this review") {
		t.Fatalf("update without current = %d, want a refusal\n%s", rec.Code, rec.Body.String())
	}
	f.Set("current", "1")
	if rec := s.As(t, root, "POST", "/-/admin/operators", f); rec.Code != http.StatusOK && rec.Code != http.StatusSeeOther && rec.Code != http.StatusFound {
		t.Fatalf("update with current = %d\n%s", rec.Code, rec.Body.String())
	}
}

// Script text with HTML in it is shown as text.
func TestOperatorScriptIsEscaped(t *testing.T) {
	s, root := operatorSite(t)
	rec := s.As(t, root, "POST", "/-/admin/operators/review", url.Values{"yaml": {tinyKV("6390", "exec tinykv-ping # <script>alert(1)</script>")}})
	b := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(b, "&lt;script&gt;alert(1)&lt;/script&gt;") || strings.Contains(b, "<script>alert(1)") {
		t.Fatalf("script not escaped = %d\n%s", rec.Code, b)
	}
}

// A non-admin cannot review, import, share or remove.
func TestOperatorWritesRefusedToNonAdmin(t *testing.T) {
	s, root := operatorSite(t)
	if rec := approve(t, s, root, tinyKV("6390", "exec tinykv-ping"), "paste", false); rec.Code != http.StatusOK {
		t.Fatalf("import = %d", rec.Code)
	}
	owner := s.Session(t, s.User(t, "member@acme.test", false))
	for _, p := range []string{"/-/admin/operators/review", "/-/admin/operators", "/-/admin/operators/tinykv/share", "/-/admin/operators/tinykv/delete"} {
		rec := s.As(t, owner, "POST", p, url.Values{"yaml": {tinyKV("6390", "exec x")}, "share": {"all"}})
		if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "imported.") || strings.Contains(rec.Body.String(), "removed") {
			t.Errorf("POST %s by a non-admin = %d", p, rec.Code)
		}
	}
	if list := s.As(t, root, "GET", "/-/admin/operators", nil).Body.String(); !strings.Contains(list, "TinyKV") {
		t.Fatal("a non-admin changed the operators")
	}
}

// Removing an operator an instance runs is refused, and the refusal lists the instance.
func TestOperatorRemoveRefusedListsInstances(t *testing.T) {
	s, root := operatorSite(t)
	if rec := approve(t, s, root, tinyKV("6390", "exec tinykv-ping"), "paste", false); rec.Code != http.StatusOK {
		t.Fatalf("import = %d", rec.Code)
	}
	ctx := context.Background()
	if _, err := s.Orch.ShareOperator(ctx, nil, "tinykv", true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Orch.CreateOperatedTile(ctx, service.Tile{StackID: s.Tile.Stack, EnvironmentID: s.Tile.Env, Name: "kv", Kind: "operated"}, "tinykv", 0); err != nil {
		t.Fatal(err)
	}
	rec := s.As(t, root, "POST", "/-/admin/operators/tinykv/delete", nil)
	if b := rec.Body.String(); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(b, "still run by") || !strings.Contains(b, "kv") {
		t.Fatalf("remove refusal = %d\n%s", rec.Code, b)
	}
}

// Sharing decides which orgs see the engine in the add tile dialog.
func TestOperatorEngineInTileDialogOnlyForSharedOrg(t *testing.T) {
	s, root := operatorSite(t)
	if rec := approve(t, s, root, tinyKV("6390", "exec tinykv-ping"), "paste", false); rec.Code != http.StatusOK {
		t.Fatalf("import = %d", rec.Code)
	}
	other := s.Env.Org(t, "globex")
	if rec := s.As(t, root, "POST", "/-/admin/operators/tinykv/share", url.Values{"share": {"only"}, "org": {other}}); rec.Code != http.StatusOK {
		t.Fatalf("share = %d\n%s", rec.Code, rec.Body.String())
	}
	dialog := s.Do(t, "GET", "/acme/shop/dev/-/new-tile?what=database", nil).Body.String()
	if strings.Contains(dialog, `value="tinykv"`) {
		t.Fatal("an org the engine is not shared with sees it in the dialog")
	}
	if rec := s.As(t, root, "POST", "/-/admin/operators/tinykv/share", url.Values{"share": {"all"}}); rec.Code != http.StatusOK {
		t.Fatalf("share all = %d", rec.Code)
	}
	dialog = s.Do(t, "GET", "/acme/shop/dev/-/new-tile?what=database&step=2&engine=tinykv", nil).Body.String()
	if !strings.Contains(dialog, `value="tinykv"`) || !strings.Contains(dialog, ">TinyKV</option>") || strings.Contains(dialog, "Postgres version") {
		t.Fatalf("shared engine missing or shows postgres fields:\n%s", dialog)
	}
}

// after an import the operator's page says it needs sharing, the flash carried over.
func TestOperatorImportLandsOnPageAskingToShare(t *testing.T) {
	s, root := operatorSite(t)
	text := tinyKV("6390", "exec tinykv-ping")
	rec := approve(t, s, root, text, "paste", false)
	if rec.Header().Get("HX-Redirect") != "/-/admin/operators/tinykv" {
		t.Fatalf("no redirect to the operator: %q", rec.Header().Get("HX-Redirect"))
	}
	req := httptest.NewRequest("GET", "/-/admin/operators/tinykv", nil)
	for _, c := range rec.Result().Cookies() {
		req.AddCookie(c)
	}
	req.AddCookie(&http.Cookie{Name: s.Orch.Sessions().CookieName(), Value: root})
	page := httptest.NewRecorder()
	s.Handler().ServeHTTP(page, req)
	if b := page.Body.String(); page.Code != http.StatusOK || !strings.Contains(b, "TinyKV imported. Share it so orgs can use it.") {
		t.Fatalf("page after import = %d\n%s", page.Code, b)
	}
}

// A link that is fetched well is reviewed like pasted text.
func TestOperatorImportLinkFetched(t *testing.T) {
	s, root := operatorSite(t)
	text := tinyKV("6390", "exec tinykv-ping")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(text))
	}))
	t.Cleanup(srv.Close)
	rec := s.As(t, root, "POST", "/-/admin/operators/review", url.Values{"link": {srv.URL + "/tinykv.yaml"}})
	if b := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(b, "TinyKV") || !strings.Contains(b, "Pasted") && !strings.Contains(b, "127.0.0.1") {
		t.Fatalf("link review = %d\n%s", rec.Code, b)
	}
	if b := rec.Body.String(); !strings.Contains(b, `name="source" value="http://127.0.0.1`) {
		t.Errorf("the link is not the source:\n%s", b)
	}
}

// An older revision replaces the current file on the page, with a way back.
func TestOperatorOlderRevisionReplacesCurrentFile(t *testing.T) {
	s, root := operatorSite(t)
	if rec := approve(t, s, root, tinyKV("6390", "exec tinykv-ping"), "paste", false); rec.Code != http.StatusOK {
		t.Fatalf("import = %d", rec.Code)
	}
	text := tinyKV("6391", "exec tinykv-ping")
	f := url.Values{"yaml": {text}, "hash": {hashOf(text)}, "digest": {tinyDigest}, "source": {"paste"}, "update": {"1"}, "current": {"1"}}
	if rec := s.As(t, root, "POST", "/-/admin/operators", f); rec.Code != http.StatusOK && rec.Code != http.StatusSeeOther && rec.Code != http.StatusFound {
		t.Fatalf("update = %d\n%s", rec.Code, rec.Body.String())
	}
	b := s.As(t, root, "GET", "/-/admin/operators/tinykv?revision=1", nil).Body.String()
	for _, want := range []string{"Revision 1", "Back to the current revision", "6390"} {
		if !strings.Contains(b, want) {
			t.Errorf("older revision: no %q", want)
		}
	}
	if strings.Contains(b, "Current file") || strings.Contains(b, "6391") {
		t.Errorf("two files on the page:\n%s", b)
	}
}

// Settings search finds the section.
func TestOperatorsFoundBySearch(t *testing.T) {
	s, root := operatorSite(t)
	if b := s.As(t, root, "GET", "/-/admin/find?q=operators", nil).Body.String(); !strings.Contains(b, `href="/-/admin/operators"`) {
		t.Fatalf("search misses the section:\n%s", b)
	}
}

// The live stream sends "operators" when another change moves the list, and ends
// when the operator it watches is removed.
func TestOperatorsLiveSendsAndEnds(t *testing.T) {
	old := stream.PollEvery
	stream.PollEvery = 10 * time.Millisecond
	t.Cleanup(func() { stream.PollEvery = old })
	synctest.Test(t, func(t *testing.T) {
		s, root := operatorSite(t)
		if rec := approve(t, s, root, tinyKV("6390", "exec tinykv-ping"), "paste", false); rec.Code != http.StatusOK {
			t.Fatalf("import = %d", rec.Code)
		}
		page := s.As(t, root, "GET", "/-/admin/operators", nil).Body.String()
		drawn := html.UnescapeString(streamURL(t, page, "/-/admin/operators/-/live?")) // the page escapes its & in the attribute
		if body := s.StreamAs(t, root, drawn, nil); strings.Contains(body, "event: operators") {
			t.Fatalf("sent with nothing changed:\n%s", body)
		}
		if rec := approve(t, s, root, strings.Replace(tinyKV("6390", "exec x"), "name: tinykv", "name: kvtwo", 1), "paste", false); rec.Code != http.StatusOK {
			t.Fatalf("second import = %d\n%s", rec.Code, rec.Body.String())
		}
		if body := s.StreamAs(t, root, drawn, nil); !strings.Contains(body, "event: operators") {
			t.Fatalf("a change after the draw was not sent:\n%s", body)
		}
		// the watched operator goes: its stream ends by itself
		if rec := s.As(t, root, "POST", "/-/admin/operators/tinykv/delete", nil); rec.Code != http.StatusOK && rec.Code != http.StatusSeeOther {
			t.Fatalf("remove = %d\n%s", rec.Code, rec.Body.String())
		}
		done := s.Do(t, "GET", "/-/admin/operators/-/live?name=tinykv", nil)
		if strings.Contains(done.Body.String(), "event: operators") {
			t.Errorf("a stream of a removed operator sent:\n%s", done.Body.String())
		}
	})
}

// A refused file sits under the field it came from, inside the import form.
func TestOperatorRefusalSitsUnderField(t *testing.T) {
	s, root := operatorSite(t)
	msg := regexp.MustCompile(`id="error-operator-(yaml|file)" data-has-error="true"[^>]*>([^<]+)<`)
	rec := s.As(t, root, "POST", "/-/admin/operators/review", url.Values{"yaml": {"name: ["}})
	b := rec.Body.String()
	m := msg.FindStringSubmatch(b)
	if rec.Code != http.StatusUnprocessableEntity || m == nil || m[1] != "yaml" || m[2] == "" {
		t.Fatalf("text refusal = %d, no reason under the text field\n%s", rec.Code, b)
	}
	_, form, _ := strings.Cut(b, `action="/-/admin/operators/review"`)
	if at := strings.Index(form, `id="error-operator-yaml"`); at < 0 || at > strings.Index(form, "</form>") {
		t.Fatal("text reason is not inside the import form")
	}

	rec = postFile(t, s, root, "/-/admin/operators/review", []byte("name: ["))
	m = msg.FindStringSubmatch(rec.Body.String())
	if rec.Code != http.StatusUnprocessableEntity || m == nil || m[1] != "file" {
		t.Fatalf("file refusal = %d, no reason under the upload\n%s", rec.Code, rec.Body.String())
	}
}

// The start script has neither a name nor a time limit.
func TestOperatorStartShowsNoLimit(t *testing.T) {
	s, root := operatorSite(t)
	text := tinyKV("6390", "exec tinykv-ping") + "start:\n  script: |\n    exec tinykv-server\n"
	b := s.As(t, root, "POST", "/-/admin/operators/review", url.Values{"yaml": {text}}).Body.String()
	at := strings.Index(b, "exec tinykv-server")
	if at < 0 {
		t.Fatalf("start script not shown\n%s", b)
	}
	if strings.Contains(b[max(0, at-300):at], "up to") || strings.Contains(b, ">start<") {
		t.Fatal("start shows a time limit or its name")
	}
}

// A review of a new file hides the list and the import form; an update
// starts with what changes.
func TestOperatorReviewShowsOnlyTheReview(t *testing.T) {
	s, root := operatorSite(t)
	if rec := approve(t, s, root, tinyKV("6390", "exec tinykv-ping"), "paste", false); rec.Code != http.StatusOK {
		t.Fatalf("import = %d\n%s", rec.Code, rec.Body.String())
	}
	b := s.As(t, root, "POST", "/-/admin/operators/review", url.Values{"yaml": {tinyKV("6391", "exec tinykv-ping")}}).Body.String()
	if strings.Contains(b, `id="operators-read"`) || strings.Contains(b, "+ Import") {
		t.Fatal("review still shows the list or the import form")
	}
	if at := strings.Index(b, "What changes"); at < 0 || at > strings.Index(b, "Review") {
		t.Fatal("an update does not start with what changes")
	}
	if !strings.Contains(b, `href="/-/admin/operators"`) || !strings.Contains(b, "Start over") {
		t.Fatal("review has no way back")
	}
}

// An operator page has a way back to the list, and the sharing sits in its
// first card.
func TestOperatorPageHasBackAndSharing(t *testing.T) {
	s, root := operatorSite(t)
	if rec := approve(t, s, root, tinyKV("6390", "exec tinykv-ping"), "paste", false); rec.Code != http.StatusOK {
		t.Fatalf("import = %d\n%s", rec.Code, rec.Body.String())
	}
	b := s.As(t, root, "GET", "/-/admin/operators/tinykv", nil).Body.String()
	if !strings.Contains(b, `href="/-/admin/operators" class="btn btn-ghost btn-sm">Back</a>`) {
		t.Fatal("operator page has no back link")
	}
	if strings.Contains(b, "Sharing") {
		t.Fatal("sharing still has its own card")
	}
	if !strings.Contains(b, "No org yet, only admins see it") {
		t.Fatal("shared with does not say who sees it")
	}
}
