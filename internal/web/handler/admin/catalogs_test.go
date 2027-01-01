package admin_test

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// catBody is a list file with no entries: it reads, it shows nothing.
const catBody = "catalog: 1\nname: Acme\nentries: []\n"

// catalogCount is how many lists the store holds.
func catalogCount(t *testing.T, s *webtest.Site) int {
	t.Helper()
	rows, err := s.Store.CatalogLists.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(rows)
}

// The Catalogs section shows the connector lists, the built-in one first, and
// the add form closed at rest. The section's stream sends when the lists move.
func TestCatalogsSectionShowsLists(t *testing.T) {
	s := webtest.New(t)
	root := s.Session(t, s.User(t, "root@x.test", true))
	id := s.CatalogList(t, "Acme", "https://lists.example/acme.yml", catBody, "")

	rec := s.As(t, root, "GET", "/-/admin/catalogs", nil)
	body := rec.Body.String()
	for _, want := range []string{
		`id="admin-view"`, `id="tab-catalogs"`, ">FyrmForge<", ">Built in<",
		">Acme<", `value="https://lists.example/acme.yml"`, "0 entries, read 1 h ago",
		"+ Add list", `name="url"`, `hx-post="/-/admin/catalogs"`,
		`hx-post="/-/admin/catalogs/` + id + `/url"`, `hx-post="/-/admin/catalogs/` + id + `/refresh"`,
		`hx-post="/-/admin/catalogs/` + id + `/off"`, `hx-post="/-/admin/catalogs/` + id + `/remove"`,
		">Refresh<", ">Switch off<", ">Remove<",
		`sse-connect="/-/admin/catalogs/live?was=`, `hx-trigger="sse:catalogs"`, `data-poll-guard="rows fields dirty"`,
	} {
		if rec.Code != http.StatusOK || !strings.Contains(body, want) {
			t.Fatalf("catalogs = %d, no %q in\n%s", rec.Code, want, body)
		}
	}
	if strings.Contains(body, "every 3s") {
		t.Errorf("the section polls")
	}
	if !regexp.MustCompile(`<details data-form>\s*<summary[^>]*>\+ Add list`).MatchString(body) {
		t.Errorf("the add form is not closed at rest:\n%s", body)
	}
	// the built-in list has no address input, no Edit and no Remove
	if strings.Count(body, `name="url"`) != 2 {
		t.Errorf("want one address input for the add form and one for Acme, got:\n%s", body)
	}
	if strings.Contains(body, `hx-post="/-/admin/catalogs/default/remove"`) {
		t.Errorf("the built-in list offers Remove")
	}
}

// A list's name, its error and its address are text: a script tag stays text.
func TestCatalogsEscapesListText(t *testing.T) {
	s := webtest.New(t)
	root := s.Session(t, s.User(t, "root@x.test", true))
	s.CatalogList(t, "<script>alert(1)</script>", "https://lists.example/x.yml", catBody, "Could not reach <b>that</b> address.")

	body := s.As(t, root, "GET", "/-/admin/catalogs", nil).Body.String()
	if strings.Contains(body, "<script>alert(1)") || strings.Contains(body, "<b>that</b>") {
		t.Errorf("list text reached the page unescaped:\n%s", body)
	}
	for _, want := range []string{"&lt;script&gt;alert(1)&lt;/script&gt;", "Could not reach &lt;b&gt;that&lt;/b&gt; address."} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q in\n%s", want, body)
		}
	}
}

// Every refused add keeps the address as typed in the add form, shows the
// reason under it, and saves nothing.
func TestCatalogsAddRefusalsKeepAddressAndSaveNothing(t *testing.T) {
	cases := []struct{ address, reason string }{
		{"", "Give the address of the catalog."},
		{"http://lists.example/x.yml", "The catalog address must start with https://."},
		{"https://lists.example/x.yml#top", "The catalog address must not hold a fragment."},
		{"https://user:pw@lists.example/x.yml", "The catalog address must not hold a login."},
		{"https://lists.example/nothere.yml", "Could not reach that address."},
	}
	for _, c := range cases {
		t.Run(c.address, func(t *testing.T) {
			s := webtest.New(t)
			root := s.Session(t, s.User(t, "root@x.test", true))
			before := catalogCount(t, s)
			rec := s.As(t, root, "POST", "/-/admin/catalogs", url.Values{"url": {c.address}})
			body := rec.Body.String()
			if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(body, c.reason) {
				t.Fatalf("add = %d, no %q in\n%s", rec.Code, c.reason, body)
			}
			if n := strings.Count(body, c.reason); n != 1 {
				t.Errorf("the reason shows %d times, want once", n)
			}
			if !strings.Contains(body, `value="`+c.address+`"`) {
				t.Errorf("the typed address is not kept")
			}
			if !strings.Contains(body, `<details data-form open`) {
				t.Errorf("the refused add form is not open")
			}
			if after := catalogCount(t, s); after != before {
				t.Errorf("a refused add saved a list: %d to %d", before, after)
			}
		})
	}
}

// A refused address change keeps what was typed in that list's editor and
// changes nothing; the built-in list has no address to change.
func TestCatalogsEditRefusal(t *testing.T) {
	s := webtest.New(t)
	root := s.Session(t, s.User(t, "root@x.test", true))
	id := s.CatalogList(t, "Acme", "https://lists.example/acme.yml", catBody, "")

	rec := s.As(t, root, "POST", "/-/admin/catalogs/"+id+"/url", url.Values{"url": {"http://lists.example/new.yml"}})
	body := rec.Body.String()
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(body, "The catalog address must start with https://.") ||
		!strings.Contains(body, `value="http://lists.example/new.yml"`) || !strings.Contains(body, `<details data-form open`) {
		t.Fatalf("edit = %d\n%s", rec.Code, body)
	}
	rows, _ := s.Store.CatalogLists.List(context.Background())
	for _, r := range rows {
		if r.ID == id && r.URL != "https://lists.example/acme.yml" {
			t.Errorf("a refused edit changed the address to %s", r.URL)
		}
	}

	rec = s.As(t, root, "POST", "/-/admin/catalogs/default/url", url.Values{"url": {"https://lists.example/other.yml"}})
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "The built-in list has its own address.") {
		t.Errorf("built-in edit = %d\n%s", rec.Code, rec.Body.String())
	}
}

// Switch off and on draw the list's new state, and the answer says what it did.
func TestCatalogsSwitchOffAndOn(t *testing.T) {
	s := webtest.New(t)
	root := s.Session(t, s.User(t, "root@x.test", true))
	id := s.CatalogList(t, "Acme", "https://lists.example/acme.yml", catBody, "")

	rec := s.As(t, root, "POST", "/-/admin/catalogs/"+id+"/off", nil)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "List switched off.") || !strings.Contains(body, ">Switch on<") ||
		!strings.Contains(body, ">off<") {
		t.Fatalf("switch off = %d\n%s", rec.Code, body)
	}
	rec = s.As(t, root, "POST", "/-/admin/catalogs/"+id+"/on", nil)
	body = rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "List switched on.") || !strings.Contains(body, ">Switch off<") ||
		!strings.Contains(body, ">on<") {
		t.Fatalf("switch on = %d\n%s", rec.Code, body)
	}
}

// A refresh that fails keeps the last good copy and the section shows why.
// Offline the read cannot reach the address, so the error is the real one.
func TestCatalogsRefreshShowsFailingRead(t *testing.T) {
	s := webtest.New(t)
	root := s.Session(t, s.User(t, "root@x.test", true))
	id := s.CatalogList(t, "Acme", "https://lists.example/acme.yml", catBody, "")

	rec := s.As(t, root, "POST", "/-/admin/catalogs/"+id+"/refresh", nil)
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh = %d\n%s", rec.Code, body)
	}
	rows, _ := s.Store.CatalogLists.List(context.Background())
	var why string
	for _, r := range rows {
		if r.ID == id {
			why = r.Error
		}
	}
	if why == "" {
		t.Fatalf("the failed read left no error on the list")
	}
	if !strings.Contains(body, "0 entries, read 1 h ago") {
		t.Errorf("the last good copy is not kept:\n%s", body)
	}
	if !strings.Contains(body, why) {
		t.Errorf("the section does not show the error %q:\n%s", why, body)
	}
}

// Remove drops an added list. The built-in list is never removed.
func TestCatalogsRemove(t *testing.T) {
	s := webtest.New(t)
	root := s.Session(t, s.User(t, "root@x.test", true))
	id := s.CatalogList(t, "Acme", "https://lists.example/acme.yml", catBody, "")

	rec := s.As(t, root, "POST", "/-/admin/catalogs/"+id+"/remove", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "List removed.") || strings.Contains(rec.Body.String(), ">Acme<") {
		t.Fatalf("remove = %d\n%s", rec.Code, rec.Body.String())
	}
	if n := catalogCount(t, s); n != 1 {
		t.Errorf("lists after remove = %d, want the built-in one only", n)
	}

	rec = s.As(t, root, "POST", "/-/admin/catalogs/default/remove", nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("remove of the built-in list = %d, want a refusal", rec.Code)
	}
	if n := catalogCount(t, s); n != 1 {
		t.Errorf("the built-in list was removed")
	}
}

// Every route of the section is connector.admin: the owner of an org gets 403
// on each, and nothing changes.
func TestCatalogsNonAdminRefusedOnEveryRoute(t *testing.T) {
	s := webtest.New(t)
	id := s.CatalogList(t, "Acme", "https://lists.example/acme.yml", catBody, "")
	before := catalogCount(t, s)
	for _, c := range []struct{ method, path string }{
		{"GET", "/-/admin/catalogs"},
		{"GET", "/-/admin/catalogs/live"},
		{"POST", "/-/admin/catalogs"},
		{"POST", "/-/admin/catalogs/" + id + "/url"},
		{"POST", "/-/admin/catalogs/" + id + "/off"},
		{"POST", "/-/admin/catalogs/" + id + "/on"},
		{"POST", "/-/admin/catalogs/" + id + "/refresh"},
		{"POST", "/-/admin/catalogs/" + id + "/remove"},
	} {
		if rec := s.Do(t, c.method, c.path, url.Values{"url": {"https://lists.example/evil.yml"}}); rec.Code != http.StatusForbidden {
			t.Errorf("owner %s %s = %d, want 403", c.method, c.path, rec.Code)
		}
	}
	rows, _ := s.Store.CatalogLists.List(context.Background())
	for _, r := range rows {
		if r.ID == id && (r.URL != "https://lists.example/acme.yml" || !r.Enabled) {
			t.Errorf("the owner changed a list: %+v", r)
		}
	}
	if n := catalogCount(t, s); n != before {
		t.Errorf("the owner changed the lists: %d to %d", before, n)
	}
}

// A change to the lists reaches a section drawn before it: the page's mark is
// checked on connect, and a list switched after the draw sends the event.
func TestCatalogsStreamSendsWhatChangedAfterTheDraw(t *testing.T) {
	old := stream.PollEvery
	stream.PollEvery = 10 * time.Millisecond
	t.Cleanup(func() { stream.PollEvery = old })
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		root := s.Session(t, s.User(t, "root@x.test", true))
		id := s.CatalogList(t, "Acme", "https://lists.example/acme.yml", catBody, "")

		page := s.As(t, root, "GET", "/-/admin/catalogs", nil).Body.String()
		drawn := streamURL(t, page, "/-/admin/catalogs/live?was=")
		if body := s.StreamAs(t, root, drawn, nil); strings.Contains(body, "event: catalogs") {
			t.Errorf("sent with nothing changed:\n%s", body)
		}
		s.As(t, root, "POST", "/-/admin/catalogs/"+id+"/off", nil)
		if body := s.StreamAs(t, root, drawn, nil); !strings.Contains(body, "event: catalogs\n") {
			t.Errorf("a change between draw and connect was lost:\n%s", body)
		}
		page = s.As(t, root, "GET", "/-/admin/catalogs", nil).Body.String()
		if body := s.StreamAs(t, root, streamURL(t, page, "/-/admin/catalogs/live?was="), nil); strings.Contains(body, "event: catalogs") {
			t.Errorf("sent for a section drawn after the change:\n%s", body)
		}
	})
}

// Find a setting finds the section by its name.
func TestCatalogsFindsTheSection(t *testing.T) {
	s := webtest.New(t)
	root := s.Session(t, s.User(t, "root@x.test", true))
	body := s.As(t, root, "GET", "/-/admin/find?q=catalog", nil).Body.String()
	if !strings.Contains(body, `href="/-/admin/catalogs"`) {
		t.Errorf("Find does not list Catalogs:\n%s", body)
	}
}

// An action on a list removed in another tab draws the section again without
// it, with the reason: not a 404.
func TestCatalogActionsOnARemovedList(t *testing.T) {
	s := webtest.New(t)
	root := s.Session(t, s.User(t, "root@x.test", true))
	id := s.CatalogList(t, "Acme", "https://lists.example/acme.yml", catBody, "")
	if err := s.Store.CatalogLists.Delete(context.Background(), id); err != nil {
		t.Fatal(err)
	}

	for _, a := range []struct {
		name string
		form url.Values
		path string
	}{
		{"url", url.Values{"url": {"https://lists.example/new.yml"}}, "/url"},
		{"on", nil, "/on"},
		{"off", nil, "/off"},
		{"refresh", nil, "/refresh"},
		{"remove", nil, "/remove"},
	} {
		rec := s.As(t, root, "POST", "/-/admin/catalogs/"+id+a.path, a.form)
		body := rec.Body.String()
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(body, "That list is not there any more.") || strings.Contains(body, ">Acme<") {
			t.Errorf("%s on a removed list = %d\n%s", a.name, rec.Code, body)
		}
	}
}
