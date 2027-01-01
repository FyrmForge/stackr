package connpanel_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
	"github.com/FyrmForge/stackr/internal/web/connpanel"
)

// acme is a list naming the example connector (fits) and one that needs a
// newer stackr (does not fit). label is the first entry's label.
func acme(label string) string {
	return `catalog: 1
name: Acme
entries:
  - kind: connector
    name: example-dns
    label: ` + label + `
    hint: Keeps your records.
    publisher: Acme
    versions:
      - version: 1.0.0
        image: ghcr.io/acme/dns:1@` + servicetest.Digest("a") + `
        contract: 2
  - kind: connector
    name: old
    label: Old Thing
    hint: Needs a newer stackr.
    publisher: Acme
    versions:
      - version: 9.0.0
        image: ghcr.io/acme/old:9@` + servicetest.Digest("b") + `
        contract: 99
`
}

// addList makes an own list whose copy was read just now, so no dialog reads
// it from the network; why is the error of its last try.
func (r *rig) addList(t *testing.T, name, body, why string) string {
	t.Helper()
	id := r.s.CatalogList(t, name, "https://lists.example/"+name+".yml", body, why)
	ctx := context.Background()
	l, err := r.s.Store.CatalogLists.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	l.FetchedAt, l.TriedAt = &now, &now
	if err := r.s.Store.CatalogLists.Update(ctx, l); err != nil {
		t.Fatal(err)
	}
	return id
}

// The picker reads the cache at once, the load request reads the lists and
// swaps the results only, and a search answers from the cache.
func TestCatalogPickerSearchesAndReads(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		id := r.addList(t, "acme", acme("Acme DNS"), "")
		body := r.do("GET", r.base+"/new?pick=1", nil).Body.String()
		need(t, body, "Pick what to connect.", "Search connectors", `id="catalog-results"`,
			`hx-get="`+r.base+`/catalog/refresh"`, `hx-trigger="load"`, `hx-get="`+r.base+`/catalog/results"`,
			"Checking the lists", "Acme DNS", "Keeps your records.", "Acme, 1.0.0, from acme (lists.example)",
			`name="list" value="`+id+`"`, `name="name" value="example-dns"`,
			"Install from an image", "Type the image of a connector somebody else wrote.")
		// a connector no version of which fits is muted, with its reason, and has no pick
		need(t, body, "Old Thing", "Needs a newer stackr.")
		lack(t, body, `name="name" value="old"`)
		if strings.Index(body, "Install from an image") < strings.Index(body, "Acme DNS") {
			t.Errorf("the install row is not last:\n%s", body)
		}

		// the load request: the lists read, and the field told to ask again
		refresh := r.do("GET", r.base+"/catalog/refresh", nil)
		if refresh.Code != http.StatusNoContent || refresh.Header().Get("HX-Trigger") != "catalogs-read" {
			t.Fatalf("refresh = %d %v", refresh.Code, refresh.Header())
		}
		need(t, body, "catalogs-read from:body")
		some := r.do("GET", r.base+"/catalog/results?q=dns", nil).Body.String()
		need(t, some, `id="catalog-results"`, "Acme DNS")
		lack(t, some, "Old Thing", "Pick what to connect.")

		none := r.do("GET", r.base+"/catalog/results?q=zzz", nil).Body.String()
		need(t, none, "Nothing matches", "zzz")
		lack(t, none, "Acme DNS")
	})
}

// A label is a list's text: it reaches the page escaped.
func TestCatalogLabelIsEscaped(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		r.addList(t, "acme", acme("<script>alert(1)</script>"), "")
		body := r.do("GET", r.base+"/catalog/results", nil).Body.String()
		lack(t, body, "<script>alert(1)</script>")
		need(t, body, "&lt;script&gt;alert(1)&lt;/script&gt;")
	})
}

// A pick posts the list and the entry, the server resolves the image and the
// review shows it, with the list it came from and a Back to the picker. The
// install from that review goes through as any install does.
func TestCatalogPickResolvesAndInstalls(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		id := r.addList(t, "acme", acme("Acme DNS"), "")
		before := r.installs(t)
		rec := r.do("POST", r.base+"/catalog/pick", url.Values{"list": {id}, "name": {"example-dns"}})
		if rec.Code != http.StatusOK {
			t.Fatalf("pick = %d\n%s", rec.Code, rec.Body)
		}
		body := rec.Body.String()
		need(t, body, "Step 2 of 3: Review", "From", "acme (lists.example)", `hx-get="`+r.base+`/new?pick=1"`)
		form := shown(body)
		if !strings.HasPrefix(form.Get("image"), "ghcr.io/acme/dns@sha256:") {
			t.Fatalf("image = %q, want the pinned reference", form.Get("image"))
		}
		// a refused install keeps where it came from and the way back to the search
		bad := shown(body)
		bad.Set("digest", "sha256:"+strings.Repeat("9", 64))
		refused := r.do("POST", r.base+"/install/apply", bad)
		if refused.Code != http.StatusUnprocessableEntity {
			t.Fatalf("another digest = %d\n%s", refused.Code, refused.Body)
		}
		need(t, refused.Body.String(), "acme (lists.example)", `hx-get="`+r.base+`/new?pick=1"`)
		if rec := r.do("POST", r.base+"/install/apply", form); rec.Code != http.StatusOK {
			t.Fatalf("install = %d\n%s", rec.Code, rec.Body)
		}
		if got := r.installs(t); got != before+1 {
			t.Fatalf("installs = %d, want %d", got, before+1)
		}
		// reading the picker again: the install shows, and is not a pick any more
		again := r.do("GET", r.base+"/catalog/results?q=dns", nil).Body.String()
		need(t, again, "Acme DNS", "installed")
		lack(t, again, `name="name" value="example-dns"`)
	})
}

// A pick the server refuses is shown in the dialog with Back and Try again.
func TestCatalogPickRefusalShowsRetry(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		id := r.addList(t, "acme", acme("Acme DNS"), "")
		rec := r.do("POST", r.base+"/catalog/pick", url.Values{"list": {id}, "name": {"nope"}})
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("refused pick = %d\n%s", rec.Code, rec.Body)
		}
		need(t, rec.Body.String(), "is not on that list.", "Try again", `hx-post="`+r.base+`/catalog/pick?`, `hx-get="`+r.base+`/new?pick=1"`)
	})
}

// A pick whose list is gone is shown with Back only: the same pick cannot work.
func TestCatalogPickGoneListHasNoRetry(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		const gone = "0b6f3c1e-7a3e-4b8e-9f3a-2c1d5e6f7a8b"
		rec := r.do("POST", r.base+"/catalog/pick", url.Values{"list": {gone}, "name": {"example-dns"}})
		body := rec.Body.String()
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("gone list pick = %d\n%s", rec.Code, body)
		}
		need(t, body, "That list is not there any more. Search again.", `hx-get="`+r.base+`/new?pick=1"`)
		if strings.Contains(body, "Try again") {
			t.Errorf("a pick on a gone list offers Try again:\n%s", body)
		}
	})
}

// Only the server admin reads and retries a list; a writer does not reach
// the picker's search, and an owner gets refused the retry.
func TestCatalogListActionsNeedAdmin(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		id := r.addList(t, "acme", acme("Acme DNS"), "could not reach it")
		if r.srv {
			plain := r.s.Session(t, r.s.User(t, "plain@x.test", false))
			for _, path := range []string{srvBase + "/catalog/results", srvBase + "/catalog/refresh"} {
				if rec := r.s.As(t, plain, "GET", path, nil); rec.Code == http.StatusOK {
					t.Errorf("a stranger reached %s", path)
				}
			}
			return
		}
		if rec := r.do("POST", r.base+"/catalog/retry", url.Values{"list": {id}}); rec.Code == http.StatusOK {
			t.Errorf("an org owner retried a server list: %d", rec.Code)
		}
	})
}

// A list that could not be read says so, with a retry for the server admin,
// and the picker reads the lists again on load without losing the text typed.
func TestCatalogServerNoteAndRetry(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		if !r.srv {
			return
		}
		id := r.addList(t, "acme", acme("Acme DNS"), "the list is not valid yaml")
		body := r.do("GET", r.base+"/new?pick=1", nil).Body.String()
		need(t, body, "acme could not be refreshed.", "the list is not valid yaml", `hx-post="`+r.base+`/catalog/retry?list=`+id+`"`, "Try again")
		retry := r.do("POST", r.base+"/catalog/retry", url.Values{"list": {id}, "q": {"example"}})
		if retry.Code != http.StatusOK {
			t.Fatalf("retry = %d\n%s", retry.Code, retry.Body)
		}
		need(t, retry.Body.String(), `id="catalog-results"`, "acme could not be refreshed.")
	})
}

// With every list off the server admin is told so and sent to Catalogs.
func TestCatalogAllListsOff(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		if !r.srv {
			return
		}
		ctx := context.Background()
		rows, err := r.s.Store.CatalogLists.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range rows {
			l.Enabled = false
			if err := r.s.Store.CatalogLists.Update(ctx, l); err != nil {
				t.Fatal(err)
			}
		}
		body := r.do("GET", r.base+"/new?pick=1", nil).Body.String()
		need(t, body, "No list is switched on.", `href="/-/admin/catalogs"`)
	})
}

// The server's picker follows the lists: its search field asks again when the
// Catalogs stream says they moved. An org's picker has no stream.
func TestCatalogPickerFollowsLists(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		r.addList(t, "acme", acme("Acme DNS"), "")
		body := r.do("GET", r.base+"/new?pick=1", nil).Body.String()
		if !r.srv {
			need(t, body, `sse-connect="`+r.base+`/catalog/live?was=`, `hx-trigger="sse:catalogs" hx-include="#catalog-q"`)
			return
		}
		need(t, body, `sse-connect="/-/admin/catalogs/live?was=`, `hx-trigger="sse:catalogs" hx-include="#catalog-q"`)
	})
}

// An org's picker follows its catalog search: its stream sends "catalogs" when
// the mark it was drawn with is not what the search holds now, and a viewer who
// may not manage gets no stream.
func TestOrgCatalogLiveSendsOnChange(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		if r.srv {
			return
		}
		r.addList(t, "acme", acme("Acme DNS"), "")
		synctest.Test(t, func(t *testing.T) {
			u := r.base + "/catalog/live?was=" + stream.Mark("old")
			got := sseEvents(r.s.Stream(t, u, nil))
			if len(got) != 1 || !strings.HasPrefix(got[0], "catalogs\n") {
				t.Fatalf("stream = %q, want one catalogs event", got)
			}
		})
		m := r.s.Session(t, r.s.User(t, "nobody@x.test", false))
		if rec := r.s.As(t, m, "GET", r.base+"/catalog/live?was=x", nil); rec.Code == http.StatusOK {
			t.Errorf("a non-member reads the org's catalog stream: %d", rec.Code)
		}
	})
}

// Two reads a second apart with different content in a list's last fetch give
// different marks, even when both ages read "just now".
func TestCatalogMarkMovesWithFetchedAt(t *testing.T) {
	at := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	later := at.Add(time.Second)
	a := []service.CatalogList{{ID: "acme", Entries: 1, Age: "just now", FetchedAt: &at}}
	b := []service.CatalogList{{ID: "acme", Entries: 1, Age: "just now", FetchedAt: &later}}
	if connpanel.CatalogMark(a) == connpanel.CatalogMark(b) {
		t.Fatalf("mark is the same for fetches a second apart: %q", connpanel.CatalogMark(a))
	}
}

// sseEvents is the event blocks of a stream's body as "name\ndata".
func sseEvents(body string) []string {
	var out []string
	for _, block := range strings.Split(body, "\n\n") {
		var name string
		var data []string
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, "event: "):
				name = line[len("event: "):]
			case strings.HasPrefix(line, "data: "):
				data = append(data, line[len("data: "):])
			}
		}
		if name != "" {
			out = append(out, name+"\n"+strings.Join(data, "\n"))
		}
	}
	return out
}
