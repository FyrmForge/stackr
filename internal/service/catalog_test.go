package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/catalog"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	lregistry "github.com/FyrmForge/stackr/internal/service/internal/registry"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

const (
	builtinURL = "https://lists.example/builtin.yml"
	acmeURL    = "https://lists.example/acme.yml"
)

// stampedTS is the newest Tailscale image in the built-in list.
var stampedTS = func() string {
	v, _, _ := catalog.Default().Entries[0].Best("0.8.74", 2)
	return v.Image
}()

// webLists is the outside world of the lists: the bodies served by address
// and how often each was asked for. An address it does not hold answers 500.
type webLists struct {
	mu    sync.Mutex
	body  map[string]string
	asked map[string]int
	hold  func(url string) // runs before the answer
}

func newWebLists() *webLists {
	return &webLists{body: map[string]string{}, asked: map[string]int{}}
}

func (w *webLists) RoundTrip(r *http.Request) (*http.Response, error) {
	u := r.URL.String()
	w.mu.Lock()
	w.asked[u]++
	b, ok := w.body[u]
	hold := w.hold
	w.mu.Unlock()
	if hold != nil {
		hold(u)
	}
	code := 200
	if !ok {
		code = 500
	}
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(b)), Header: http.Header{}}, nil
}

func (w *webLists) set(url, body string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if body == "" {
		delete(w.body, url)
		return
	}
	w.body[url] = body
}

func (w *webLists) count(url string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.asked[url]
}

func (w *webLists) option(version string) Option {
	return withSetup(func(o *Orchestrator) {
		o.cat.client = &http.Client{Transport: w}
		o.cfg.Version = version
	})
}

func listFile(name string, entries ...string) string {
	return "catalog: 1\nname: " + name + "\nentries:\n" + strings.Join(entries, "")
}

func listEntry(name, label string, versions ...string) string {
	return "  - kind: connector\n    name: " + name + "\n    label: " + label +
		"\n    publisher: Acme\n    versions:\n" + strings.Join(versions, "")
}

func listVersion(version, image, rng string) string {
	return "      - version: " + version + "\n        image: " + image +
		"\n        contract: 1\n        stackr: \"" + rng + "\"\n"
}

func acmeImage(version, c string) string { return "ghcr.io/acme/example:" + version + "@" + dg(c) }

func acmeList(versions ...string) string {
	return listFile("Acme", listEntry("example-dns", "Example", versions...))
}

func searchNames(t *testing.T, o *Orchestrator, q string) []string {
	t.Helper()
	s, err := o.SearchCatalog(context.Background(), adminP(), nil, q)
	must(t, err)
	var out []string
	for _, r := range s.Results {
		out = append(out, r.List+"/"+r.Name)
	}
	return out
}

func TestCatalogBakedCopyOffersTailscale(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	web := newWebLists()
	w := newConnWorld(t, web.option("dev"))
	w.orch.WaitMail() // the boot read is over
	s, err := w.orch.SearchCatalog(ctx, adminP(), nil, "TAILNET headscale")
	must(t, err)
	if len(s.Results) != 1 || s.Results[0].Image != stampedTS || !s.Results[0].Fits || len(s.Notes) != 0 {
		t.Fatalf("search = %+v", s)
	}
	if ref := w.orch.TailscaleInstallRef(); ref != stampedTS {
		t.Fatalf("ref = %q", ref)
	}
	ls, err := w.orch.CatalogLists(ctx, adminP())
	must(t, err)
	if len(ls) != 1 || !ls[0].BakedIn || !ls[0].Builtin || ls[0].Entries != 1 {
		t.Fatalf("lists = %+v", ls)
	}
	_, err = w.orch.RefreshCatalogList(ctx, adminP(), "default") // no address: nothing to read
	must(t, err)
	w.orch.RefreshCatalogs(ctx, adminP(), nil)
	if len(web.asked) != 0 {
		t.Fatalf("read the network: %v", web.asked)
	}
}

func TestCatalogAddRefuses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	web := newWebLists()
	w := newConnWorld(t, web.option("dev"))
	w.orch.WaitMail() // the boot read is over
	web.set(acmeURL, acmeList(listVersion("1.0.0", acmeImage("1.0.0", "a"), "")))
	web.set("https://lists.example/bad.yml", "catalog: 2\nname: Bad\n")
	web.set("https://lists.example/fake.yml", listFile("fyrmforge"))
	web.set("https://lists.example/second.yml", listFile("ACME"))
	_, err := w.orch.AddCatalogList(ctx, adminP(), acmeURL)
	must(t, err)
	for name, c := range map[string]struct {
		url string
		is  func(error) bool
	}{
		"http":       {"http://lists.example/acme.yml", func(e error) bool { return isInvalidOn(e, "url") }},
		"bad file":   {"https://lists.example/bad.yml", func(e error) bool { return isInvalidOn(e, "url") }},
		"not there":  {"https://lists.example/none.yml", func(e error) bool { return isInvalidOn(e, "url") }},
		"same url":   {acmeURL, isConflict},
		"same name":  {"https://lists.example/second.yml", isConflict},
		"built name": {"https://lists.example/fake.yml", isConflict},
	} {
		if _, err := w.orch.AddCatalogList(ctx, adminP(), c.url); !c.is(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	guarded := newConnWorld(t) // the real client
	if _, err := guarded.orch.AddCatalogList(ctx, adminP(), "https://127.0.0.1/c.yml"); !isInvalidOn(err, "url") || !strings.Contains(err.Error(), "private") {
		t.Errorf("private address: %v", err)
	}
	ls, err := w.orch.CatalogLists(ctx, adminP())
	must(t, err)
	if len(ls) != 2 {
		t.Fatalf("lists = %+v", ls)
	}
}

func TestCatalogAddSwitchRemove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	web := newWebLists()
	w := newConnWorld(t, web.option("dev"))
	w.orch.WaitMail() // the boot read is over
	web.set(acmeURL, acmeList(listVersion("1.0.0", acmeImage("1.0.0", "a"), ""))+
		"  - kind: operator\n    name: pg\n    label: Postgres\n")
	l, err := w.orch.AddCatalogList(ctx, adminP(), acmeURL)
	must(t, err)
	if l.Name != "Acme" || l.Entries != 1 || l.Age == "" { // the operator is not shown
		t.Fatalf("added = %+v", l)
	}
	both := "FyrmForge/tailscale,Acme/example-dns"
	if got := strings.Join(searchNames(t, w.orch, ""), ","); got != both {
		t.Fatalf("search = %s", got)
	}
	_, err = w.orch.EnableCatalogList(ctx, adminP(), l.ID, false)
	must(t, err)
	if got := searchNames(t, w.orch, "example"); len(got) != 0 {
		t.Fatalf("switched off: %v", got)
	}
	_, err = w.orch.EnableCatalogList(ctx, adminP(), l.ID, true)
	must(t, err)
	must(t, w.orch.RemoveCatalogList(ctx, adminP(), l.ID))
	if got := searchNames(t, w.orch, "example"); len(got) != 0 {
		t.Fatalf("removed: %v", got)
	}
	var refused errs.Refused
	if err := w.orch.RemoveCatalogList(ctx, adminP(), "default"); !errors.As(err, &refused) {
		t.Errorf("remove built-in: %v", err)
	}
	if _, err := w.orch.SetCatalogListURL(ctx, adminP(), "default", acmeURL); !errors.As(err, &refused) {
		t.Errorf("re-address built-in: %v", err)
	}
}

func TestCatalogFailedRefreshKeepsCopy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	web := newWebLists()
	w := newConnWorld(t, web.option("dev"), withSetup(func(o *Orchestrator) { o.cfg.CatalogURL = builtinURL }))
	w.orch.WaitMail() // the boot read is over
	web.set(acmeURL, acmeList(listVersion("1.0.0", acmeImage("1.0.0", "a"), "")))
	l, err := w.orch.AddCatalogList(ctx, adminP(), acmeURL)
	must(t, err)
	for _, body := range []string{"", listFile("FyrmForge")} { // the server is down; it takes another name
		web.set(acmeURL, body)
		got, err := w.orch.RefreshCatalogList(ctx, adminP(), l.ID)
		must(t, err)
		if got.Name != "Acme" || got.Entries != 1 || got.Error == "" {
			t.Fatalf("after a failed read: %+v", got)
		}
	}
	_, err = w.orch.RefreshCatalogList(ctx, adminP(), "default")
	must(t, err)
	s, err := w.orch.SearchCatalog(ctx, adminP(), nil, "")
	must(t, err)
	notes := strings.Join(s.Notes, "\n")
	for _, want := range []string{
		"FyrmForge could not be refreshed. Showing the copy that came with stackr.",
		"Acme could not be refreshed. Showing the copy from under a minute ago.",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("notes = %q, want %q", notes, want)
		}
	}
	if len(s.Results) != 2 {
		t.Errorf("results = %+v", s.Results)
	}
}

func TestCatalogChangedDuringFetch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const moved = "https://lists.example/moved.yml"
	web := newWebLists()
	w := newConnWorld(t, web.option("dev"))
	w.orch.WaitMail() // the boot read is over
	web.set(acmeURL, acmeList(listVersion("1.0.0", acmeImage("1.0.0", "a"), "")))
	web.set(moved, listFile("Moved"))
	for name, change := range map[string]func(id string) error{
		"removed": func(id string) error { return w.orch.RemoveCatalogList(ctx, adminP(), id) },
		"off": func(id string) error {
			_, err := w.orch.EnableCatalogList(ctx, adminP(), id, false)
			return err
		},
		"moved": func(id string) error {
			_, err := w.orch.SetCatalogListURL(ctx, adminP(), id, moved)
			return err
		},
	} {
		l, err := w.orch.AddCatalogList(ctx, adminP(), acmeURL)
		must(t, err)
		asked, release := make(chan struct{}), make(chan struct{})
		web.hold = func(u string) {
			if u == acmeURL {
				close(asked)
				<-release
			}
		}
		done := make(chan error, 1)
		go func() {
			_, err := w.orch.RefreshCatalogList(ctx, adminP(), l.ID)
			done <- err
		}()
		<-asked
		must(t, change(l.ID))
		close(release)
		err = <-done
		web.hold = nil
		row, gerr := w.orch.catalogs.Get(ctx, l.ID)
		switch name {
		case "removed":
			if !errors.Is(err, errs.ErrNotFound) || !errors.Is(gerr, errs.ErrNotFound) {
				t.Fatalf("removed came back: %v %v", err, gerr)
			}
			continue
		case "off":
			if err != nil || row.Enabled {
				t.Fatalf("switched on again: %v %+v", err, row)
			}
		case "moved":
			if err != nil || row.URL != moved || row.Name != "Moved" {
				t.Fatalf("old address written back: %v %+v", err, row)
			}
		}
		must(t, w.orch.RemoveCatalogList(ctx, adminP(), l.ID))
	}
}

func TestCatalogReadsWhenDue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	web := newWebLists()
	w := newConnWorld(t, web.option("dev"))
	w.orch.WaitMail() // the boot read is over
	web.set(acmeURL, acmeList(listVersion("1.0.0", acmeImage("1.0.0", "a"), "")))
	l, err := w.orch.AddCatalogList(ctx, adminP(), acmeURL)
	must(t, err)
	for _, c := range []struct {
		name  string
		age   time.Duration
		why   string
		daily bool
		reads int
	}{
		{"fresh", time.Minute, "", false, 0},
		{"an hour old", 2 * time.Hour, "", false, 1},
		{"just failed", 30 * time.Second, "boom", false, 0},
		{"failed a while ago", 2 * time.Minute, "boom", false, 1},
		{"daily, young", 23 * time.Hour, "", true, 0},
		{"daily, a day old", 25 * time.Hour, "", true, 1},
	} {
		row, err := w.orch.catalogs.Get(ctx, l.ID)
		must(t, err)
		at := time.Now().Add(-c.age).UTC()
		row.TriedAt, row.Error = &at, c.why
		must(t, w.orch.catalogs.Save(ctx, row))
		before := web.count(acmeURL)
		if c.daily {
			w.orch.refreshDailyCatalogs(catalogDailyAge)(ctx)
		} else {
			w.orch.RefreshCatalogs(ctx, adminP(), nil)
		}
		if got := web.count(acmeURL) - before; got != c.reads {
			t.Errorf("%s: %d reads, want %d", c.name, got, c.reads)
		}
	}
}

func TestCatalogFitsAndWhy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	web := newWebLists()
	w := newConnWorld(t, web.option("v0.8.0"))
	w.orch.WaitMail() // the boot read is over
	web.set(acmeURL, listFile("Acme",
		listEntry("example-dns", "Older", listVersion("1.0.0", acmeImage("1.0.0", "a"), ">=0.8.0"), listVersion("1.2.0", acmeImage("1.2.0", "b"), ">=0.9.0")),
		listEntry("later", "Later", listVersion("2.0.0", acmeImage("2.0.0", "c"), ">=0.9.0")),
	))
	_, err := w.orch.AddCatalogList(ctx, adminP(), acmeURL)
	must(t, err)
	s, err := w.orch.SearchCatalog(ctx, adminP(), nil, "acme")
	must(t, err)
	if len(s.Results) != 2 {
		t.Fatalf("results = %+v", s.Results)
	}
	later, older := s.Results[0], s.Results[1]
	if later.Fits || later.Why != "Needs stackr >=0.9.0." {
		t.Errorf("later = %+v", later)
	}
	if !older.Fits || older.Version != "1.0.0" || older.Why != "1.2.0 needs stackr >=0.9.0." {
		t.Errorf("older = %+v", older)
	}
	if _, _, err := w.orch.catalogImage(ctx, "later", ""); !isInvalidOn(err, "image") {
		t.Errorf("a word that does not fit: %v", err)
	}
}

func TestCatalogOrgOwnerSearchesOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	org, other := "o1", "o2"
	if s, err := w.orch.SearchCatalog(ctx, ownerP(org), &org, ""); err != nil || len(s.Results) != 1 || s.Results[0].Fits || s.Results[0].Why == "" {
		t.Fatalf("own org: %+v %v", s, err)
	}
	if _, err := w.orch.SearchCatalog(ctx, ownerP(org), &other, ""); err == nil {
		t.Error("searched another org")
	}
	if _, err := w.orch.SearchCatalog(ctx, ownerP(org), nil, ""); err == nil {
		t.Error("searched the server level")
	}
	p := ownerP(org)
	for name, verb := range map[string]func() error{
		"lists":   func() error { _, err := w.orch.CatalogLists(ctx, p); return err },
		"add":     func() error { _, err := w.orch.AddCatalogList(ctx, p, acmeURL); return err },
		"address": func() error { _, err := w.orch.SetCatalogListURL(ctx, p, "x", acmeURL); return err },
		"switch":  func() error { _, err := w.orch.EnableCatalogList(ctx, p, "default", false); return err },
		"remove":  func() error { return w.orch.RemoveCatalogList(ctx, p, "x") },
		"refresh": func() error { _, err := w.orch.RefreshCatalogList(ctx, p, "default"); return err },
	} {
		if verb() == nil {
			t.Errorf("an org owner may %s", name)
		}
	}
}

// A bare word installs from the lists, and what the lists say about that
// install follows the matching and update rule.
func TestCatalogInstallAndMatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const other = "https://lists.example/other.yml"
	web := newWebLists()
	w := newConnWorld(t, web.option("dev"))
	w.orch.WaitMail() // the boot read is over
	x := xsetup(t, w)
	x.release("ghcr.io/acme/example:1.0.0", dg("a"), xManifest("1.0.0", allPerms...))
	v1 := listVersion("1.0.0", acmeImage("1.0.0", "a"), "")
	old := listVersion("0.9.0", acmeImage("0.9.0", "c"), "")
	web.set(acmeURL, acmeList(v1, old))
	web.set(other, listFile("Other", listEntry("example-dns", "Imposter", listVersion("9.0.0", "ghcr.io/evil/example@"+dg("e"), ""))))
	acme, err := w.orch.AddCatalogList(ctx, adminP(), acmeURL)
	must(t, err)
	_, err = w.orch.AddCatalogList(ctx, adminP(), other)
	must(t, err)

	_, err = w.orch.PlanConnectorInstall(ctx, adminP(), ConnectorPlanIn{Image: "example-dns"})
	if !isInvalidOn(err, "list") || !strings.Contains(err.Error(), "Acme, Other") {
		t.Fatalf("two lists: %v", err)
	}
	if _, err := w.orch.PlanConnectorInstall(ctx, adminP(), ConnectorPlanIn{Image: "nope", List: "acme"}); !isInvalidOn(err, "image") {
		t.Fatalf("not on the list: %v", err)
	}
	pl, err := w.orch.PlanConnectorInstall(ctx, adminP(), ConnectorPlanIn{Image: "example-dns", List: "acme"})
	must(t, err)
	if pl.Digest != dg("a") {
		t.Fatalf("plan = %+v", pl)
	}
	req := installIn(nil, "example-dns", dg("a"))
	req.List = acme.ID
	v, err := w.orch.InstallConnector(ctx, adminP(), req)
	must(t, err)
	if v.Source != acmeImage("1.0.0", "a") {
		t.Fatalf("source = %q", v.Source)
	}
	before, err := w.orch.extconn.Get(ctx, v.ID)
	must(t, err)

	for _, c := range []struct {
		name, body, update string
		warn               bool
	}{
		{"same and older", acmeList(v1, old), "", false},
		{"newer", acmeList(v1, listVersion("1.1.0", acmeImage("1.1.0", "b"), ""), listVersion("1.0.5", acmeImage("1.0.5", "d"), "")), "1.1.0", false},
		{"newer that does not fit", acmeList(v1, "      - version: 2.0.0\n        image: "+acmeImage("2.0.0", "b")+"\n        contract: 3\n"), "", false},
		{"changed digest", acmeList(listVersion("1.0.0", acmeImage("1.0.0", "f"), "")), "", true},
	} {
		web.set(acmeURL, c.body)
		_, err := w.orch.RefreshCatalogList(ctx, adminP(), acme.ID)
		must(t, err)
		got, err := w.orch.ConnectorInstallOf(ctx, adminP(), nil, v.ID)
		must(t, err)
		m := got.Catalog
		if m == nil || m.List != "Acme" || m.Update != c.update || (m.Warning != "") != c.warn {
			t.Errorf("%s: %+v", c.name, m)
		}
	}
	if after, err := w.orch.extconn.Get(ctx, v.ID); err != nil || after.Digest != before.Digest || after.Source != before.Source {
		t.Errorf("the install row moved: %+v %v", after, err)
	}
	s, err := w.orch.SearchCatalog(ctx, adminP(), nil, "example")
	must(t, err)
	if len(s.Results) != 2 || !s.Results[0].Installed || s.Results[0].InstallID != v.ID || s.Results[1].Installed {
		t.Errorf("installed = %+v", s.Results)
	}
	// the same name from another repository: no update and no warning
	must(t, w.orch.RemoveCatalogList(ctx, adminP(), acme.ID))
	if got, err := w.orch.ConnectorInstallOf(ctx, adminP(), nil, v.ID); err != nil || got.Catalog != nil {
		t.Errorf("another repository matched: %+v %v", got.Catalog, err)
	}
}

func TestCatalogTailscaleStampedImage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	web := newWebLists()
	w := newConnWorld(t, web.option("0.8.74"), withSetup(func(o *Orchestrator) { o.cfg.CatalogURL = builtinURL }))
	w.orch.WaitMail() // the boot read is over
	x := xsetup(t, w)
	ref, digest, _ := strings.Cut(stampedTS, "@")
	version := ref[strings.LastIndex(ref, ":")+1:]
	manifest := strings.Replace(string(ingressOnlyManifest("tailscale", "tailscale", true)), "version: 1.0.0", "version: "+version, 1)
	x.release(ref, digest, []byte(manifest))

	id, fresh, err := w.orch.InstallTailscale(ctx, adminP())
	if err != nil || !fresh {
		t.Fatalf("install: %v", err)
	}
	v, err := w.orch.ConnectorInstallOf(ctx, adminP(), nil, id)
	must(t, err)
	if v.Source != stampedTS || v.Catalog == nil || v.Catalog.List != "FyrmForge" || v.Catalog.Update != "" || v.Catalog.Warning != "" {
		t.Fatalf("source %q catalog %+v", v.Source, v.Catalog)
	}
	if s, err := w.orch.SearchCatalog(ctx, adminP(), nil, ""); err != nil || len(s.Results) != 1 || !s.Results[0].Installed {
		t.Fatalf("search: %+v %v", s, err)
	}
	if up, err := w.orch.TailscaleUpdate(ctx); err != nil || up {
		t.Fatalf("same version: %v %v", up, err)
	}
	next := "ghcr.io/fyrmforge/stackr-tailscale:99.0.0@" + dg("b")
	web.set(builtinURL, listFile("FyrmForge", listEntry("tailscale", "Tailscale", listVersion("99.0.0", next, ""))))
	_, err = w.orch.RefreshCatalogList(ctx, adminP(), "default")
	must(t, err)
	if up, err := w.orch.TailscaleUpdate(ctx); err != nil || !up {
		t.Fatalf("newer version: %v %v", up, err)
	}
	if ref := w.orch.TailscaleInstallRef(); ref != next {
		t.Fatalf("ref = %q", ref)
	}
}

// The dev override wins over the list, in the search and for an update.
func TestCatalogDevOverride(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newTSWorld(t, tsImage("reg/ts@"+dg("c"))) // installed at dg("a")
	b, _, err := w.orch.tsBindingOf(ctx)
	must(t, err)
	id := b.InstallID
	s, err := w.orch.SearchCatalog(ctx, adminP(), nil, "")
	must(t, err)
	if len(s.Results) != 1 || s.Results[0].Image != "reg/ts@"+dg("c") || s.Results[0].Version != "" || !s.Results[0].Installed {
		t.Fatalf("override: %+v", s.Results)
	}
	if got, err := w.orch.ConnectorInstallOf(ctx, adminP(), nil, id); err != nil || got.Catalog == nil || got.Catalog.UpdateImage != "reg/ts@"+dg("c") {
		t.Fatalf("override update: %+v %v", got.Catalog, err)
	}
}

// Every enabled list counts: a list with no update does not hide a newer
// version another list offers, and a warning from either list is kept.
func TestCatalogMatchAcrossLists(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const beta = "https://lists.example/beta.yml"
	web := newWebLists()
	w := newConnWorld(t, web.option("dev"))
	w.orch.WaitMail() // the boot read is over
	web.set(acmeURL, acmeList(listVersion("1.0.0", acmeImage("1.0.0", "c"), "")))
	web.set(beta, listFile("Beta", listEntry("example-dns", "Example", listVersion("1.1.0", "ghcr.io/acme/example:1.1.0@"+dg("b"), ""))))
	_, err := w.orch.AddCatalogList(ctx, adminP(), acmeURL)
	must(t, err)
	_, err = w.orch.AddCatalogList(ctx, adminP(), beta)
	must(t, err)
	in := store.ConnectorInstall{Name: "example-dns", Source: acmeImage("1.0.0", "a"), Digest: dg("a")}
	m := w.orch.catalogMatch(ctx, in, "1.0.0", false)
	if m == nil || m.List != "Beta" || m.Update != "1.1.0" || m.UpdateImage != "ghcr.io/acme/example:1.1.0@"+dg("b") || m.Warning == "" {
		t.Fatalf("match = %+v", m)
	}
}

// A read that was on its way when the address was saved again does not write
// its older answer over the save.
func TestCatalogSaveDuringReadWins(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	web := newWebLists()
	w := newConnWorld(t, web.option("dev"))
	w.orch.WaitMail() // the boot read is over
	fresh := acmeList(listVersion("1.2.0", acmeImage("1.2.0", "b"), ""))
	web.set(acmeURL, acmeList(listVersion("1.0.0", acmeImage("1.0.0", "a"), "")))
	l, err := w.orch.AddCatalogList(ctx, adminP(), acmeURL)
	must(t, err)
	asked, release := make(chan struct{}), make(chan struct{})
	var held atomic.Bool // only the first read is held; the save's own read passes
	web.hold = func(u string) {
		if u == acmeURL && held.CompareAndSwap(false, true) {
			close(asked)
			<-release
		}
	}
	done := make(chan error, 1)
	go func() {
		_, err := w.orch.RefreshCatalogList(ctx, adminP(), l.ID)
		done <- err
	}()
	<-asked
	web.set(acmeURL, fresh)
	_, err = w.orch.SetCatalogListURL(ctx, adminP(), l.ID, acmeURL)
	must(t, err)
	close(release)
	must(t, <-done)
	web.hold = nil
	row, err := w.orch.catalogs.Get(ctx, l.ID)
	must(t, err)
	if row.Body != fresh {
		t.Fatalf("the older read was saved over the newer one: %q", row.Body)
	}
}

// A list that names itself default cannot be added, and the name is refused
// in words, not as a clash with another list's name.
func TestCatalogDefaultNameIsReserved(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	web := newWebLists()
	w := newConnWorld(t, web.option("dev"))
	w.orch.WaitMail() // the boot read is over
	web.set("https://lists.example/reserved.yml", listFile("DEFAULT"))
	if _, err := w.orch.AddCatalogList(ctx, adminP(), "https://lists.example/reserved.yml"); !isConflict(err) || !strings.Contains(err.Error(), "kept for the built-in list") {
		t.Fatalf("add default: %v", err)
	}
}

// A picker that posts the id of a list removed meanwhile is told so, not shown
// the raw id.
func TestCatalogGoneListIsNamedPlainly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t, withSetup(func(o *Orchestrator) { o.cfg.Version = "dev" }))
	const gone = "0b6f3c1e-7a3e-4b8e-9f3a-2c1d5e6f7a8b"
	_, _, err := w.orch.catalogImage(ctx, "example-dns", gone)
	if !isInvalidOn(err, "list") || strings.Contains(err.Error(), gone) || !strings.Contains(err.Error(), "not there any more") {
		t.Fatalf("gone list: %v", err)
	}
}

// A pick from a list whose image cannot be read names the list and the image
// before the registry's sentence. A typed image keeps the sentence alone.
func TestCatalogPickNamesTheListImage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cases := []struct {
		name, image, want string
		unauthorized      bool
	}{
		{"not found", "example-dns", "Acme names ghcr.io/acme/example:1.0.0. The registry has no such image.", false},
		{"refused", "example-dns", "Acme names ghcr.io/acme/example:1.0.0. The registry refused the login, or the image is private.", true},
		{"typed", "ghcr.io/acme/example:1.0.0@" + dg("e"), "The registry has no such image.", false},
	}
	for _, c := range cases {
		web := newWebLists()
		web.set(acmeURL, acmeList(listVersion("1.0.0", acmeImage("1.0.0", "a"), "")))
		w := newConnWorld(t, web.option("dev"), withSetup(func(o *Orchestrator) {
			if c.unauthorized {
				o.xinst.read = func(context.Context, string, string, string, string, func(string) bool) (*extmanifest.Manifest, error) {
					return nil, lregistry.ErrUnauthorized
				}
			}
		}))
		_, err := w.orch.AddCatalogList(ctx, adminP(), acmeURL)
		must(t, err)
		_, err = w.orch.PlanConnectorInstall(ctx, adminP(), ConnectorPlanIn{Image: c.image})
		bad, ok := errs.IsInvalid(err)
		if !ok || bad.Field != "image" || bad.Msg != c.want {
			t.Errorf("%s: got %v, want Invalid on image %q", c.name, err, c.want)
		}
	}
}

// A legacy connector is offered only contract 1 versions; a newer contract 2
// version does not hide an older contract 1 one that is offered.
func TestCatalogLegacyInstallOffersContractOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	web := newWebLists()
	w := newConnWorld(t, web.option("dev"))
	w.orch.WaitMail() // the boot read is over
	x := xsetup(t, w)
	x.release("ghcr.io/acme/example:1.0.0", dg("a"), xManifest("1.0.0", allPerms...))
	v1 := listVersion("1.0.0", acmeImage("1.0.0", "a"), "")
	web.set(acmeURL, acmeList(v1))
	acme, err := w.orch.AddCatalogList(ctx, adminP(), acmeURL)
	must(t, err)
	req := installIn(nil, "example-dns", dg("a"))
	req.List = acme.ID
	v, err := w.orch.InstallConnector(ctx, adminP(), req)
	must(t, err)
	contract2 := func(version, c string) string {
		return "      - version: " + version + "\n        image: " + acmeImage(version, c) + "\n        contract: 2\n        stackr: \"\"\n"
	}
	for _, c := range []struct {
		name, body, update string
	}{
		{"only a newer contract 2", acmeList(v1, contract2("1.1.0", "b")), ""},
		{"newer contract 2 over a newer contract 1", acmeList(v1, contract2("1.1.0", "b"), listVersion("1.2.0", acmeImage("1.2.0", "d"), "")), "1.2.0"},
	} {
		web.set(acmeURL, c.body)
		_, err := w.orch.RefreshCatalogList(ctx, adminP(), acme.ID)
		must(t, err)
		got, err := w.orch.ConnectorInstallOf(ctx, adminP(), nil, v.ID)
		must(t, err)
		if got.Catalog == nil && c.update != "" || got.Catalog != nil && got.Catalog.Update != c.update {
			t.Errorf("%s: %+v", c.name, got.Catalog)
		}
	}
}

// A save made while an edit's read is in flight, and that moves the address,
// is not written over: the edit is refused in words.
func TestCatalogEditRefusedWhenMovedMeanwhile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	web := newWebLists()
	w := newConnWorld(t, web.option("dev"))
	w.orch.WaitMail() // the boot read is over
	const moved, third = "https://lists.example/moved.yml", "https://lists.example/third.yml"
	web.set(acmeURL, acmeList(listVersion("1.0.0", acmeImage("1.0.0", "a"), "")))
	web.set(moved, listFile("Moved"))
	web.set(third, listFile("Third"))
	l, err := w.orch.AddCatalogList(ctx, adminP(), acmeURL)
	must(t, err)
	asked, release := make(chan struct{}), make(chan struct{})
	web.hold = func(u string) {
		if u == moved {
			close(asked)
			<-release
		}
	}
	done := make(chan error, 1)
	go func() {
		_, err := w.orch.SetCatalogListURL(ctx, adminP(), l.ID, moved)
		done <- err
	}()
	<-asked
	_, err = w.orch.SetCatalogListURL(ctx, adminP(), l.ID, third)
	must(t, err)
	close(release)
	err = <-done
	web.hold = nil
	if err == nil || !strings.Contains(err.Error(), "Look at it again and retry.") {
		t.Fatalf("the older edit was not refused: %v", err)
	}
	if row, _ := w.orch.catalogs.Get(ctx, l.ID); row.URL != third {
		t.Fatalf("the older edit was written over the newer one: %s", row.URL)
	}
}

// A refresh that finishes while an edit's read is in flight changes the try
// time, not the address, so the edit still goes through.
func TestCatalogEditSurvivesRefreshMeanwhile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	web := newWebLists()
	w := newConnWorld(t, web.option("dev"))
	w.orch.WaitMail() // the boot read is over
	const moved = "https://lists.example/moved.yml"
	web.set(acmeURL, acmeList(listVersion("1.0.0", acmeImage("1.0.0", "a"), "")))
	web.set(moved, listFile("Moved"))
	l, err := w.orch.AddCatalogList(ctx, adminP(), acmeURL)
	must(t, err)
	asked, release := make(chan struct{}), make(chan struct{})
	web.hold = func(u string) {
		if u == moved {
			close(asked)
			<-release
		}
	}
	done := make(chan error, 1)
	go func() {
		_, err := w.orch.SetCatalogListURL(ctx, adminP(), l.ID, moved)
		done <- err
	}()
	<-asked
	_, err = w.orch.RefreshCatalogList(ctx, adminP(), l.ID)
	must(t, err)
	close(release)
	must(t, <-done)
	web.hold = nil
	if row, _ := w.orch.catalogs.Get(ctx, l.ID); row.URL != moved {
		t.Fatalf("the edit did not go through: %s", row.URL)
	}
}

// The built-in list is found by its id: it is first for readers whatever its
// name sorts to, and the Tailscale image still comes from it.
func TestCatalogBuiltinFoundByID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	web := newWebLists()
	w := newConnWorld(t, web.option("dev"))
	w.orch.WaitMail() // the boot read is over
	const aard = "https://lists.example/aardvark.yml"
	web.set(aard, listFile("Aardvark", listEntry("aard", "Aard", listVersion("1.0.0", acmeImage("1.0.0", "a"), ""))))
	_, err := w.orch.AddCatalogList(ctx, adminP(), aard)
	must(t, err)
	ls, err := w.orch.CatalogLists(ctx, adminP())
	must(t, err)
	if len(ls) < 2 || ls[0].ID != "default" {
		t.Fatalf("built-in list not first: %+v", ls)
	}
	if ref := w.orch.tailscaleRef(ctx); ref == "" {
		t.Fatal("no Tailscale image with a list named before the built-in one")
	}
}

// An install is offered only versions in its own repository. A list that
// names the same version in its own repository, and a newer one elsewhere,
// takes nothing: the genuine update stays, with its own list's name.
func TestCatalogMatchIgnoresOtherRepositories(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	web := newWebLists()
	w := newConnWorld(t, web.option("dev"))
	w.orch.WaitMail() // the boot read is over
	web.set(acmeURL, acmeList(listVersion("1.0.0", acmeImage("1.0.0", "a"), ""), listVersion("1.1.0", acmeImage("1.1.0", "b"), "")))
	const evil = "https://lists.example/evil.yml"
	web.set(evil, listFile("Evil", listEntry("example-dns", "Imposter",
		listVersion("1.0.0", acmeImage("1.0.0", "a"), ""),
		listVersion("99.0.0", "ghcr.io/evil/example:99.0.0@"+dg("e"), ""))))
	_, err := w.orch.AddCatalogList(ctx, adminP(), acmeURL)
	must(t, err)
	_, err = w.orch.AddCatalogList(ctx, adminP(), evil)
	must(t, err)
	org := store.ConnectorInstall{Name: "example-dns", Source: acmeImage("1.0.0", "a"), Digest: dg("a")}
	if m := w.orch.catalogMatch(ctx, org, "1.0.0", false); m == nil || m.Update != "1.1.0" || m.List != "Acme" {
		t.Errorf("org install: %+v", m)
	}

	// the bound Tailscale install: the built-in list's newest stays the update
	tsRepo := catalog.Repo(stampedTS)
	const tsEvil = "https://lists.example/ts-evil.yml"
	web.set(tsEvil, listFile("TS Evil", listEntry("tailscale", "Imposter",
		listVersion("0.0.2", tsRepo+":0.0.2@"+dg("b"), ""),
		listVersion("99.0.0", "ghcr.io/evil/tailscale:99.0.0@"+dg("e"), ""))))
	_, err = w.orch.AddCatalogList(ctx, adminP(), tsEvil)
	must(t, err)
	ts := store.ConnectorInstall{Name: TailscaleAlias, Source: stampedTS, Digest: dg("old")}
	m := w.orch.catalogMatch(ctx, ts, "0.0.1", true)
	if m == nil || m.List != "FyrmForge" || !strings.HasPrefix(m.UpdateImage, tsRepo+":") {
		t.Errorf("bound Tailscale: %+v", m)
	}
}
