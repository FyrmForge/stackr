package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/catalog"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	lcatalog "github.com/FyrmForge/stackr/internal/service/internal/leaf/catalog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	lregistry "github.com/FyrmForge/stackr/internal/service/internal/registry"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// catalog.go is the connector lists: the admin verbs, the reads of the lists
// that are due, the search, and what the lists say about an install. A list
// only points: nothing installs or updates by itself.

const (
	// how old a good read may be before an opened dialog reads again, how
	// soon a failed one is tried again, and the age of the daily read.
	catalogOpenAge  = time.Hour
	catalogRetryAge = time.Minute
	catalogDailyAge = 24 * time.Hour
)

type (
	// CatalogList is one list as the settings screen shows it. URL is the
	// build's for the built-in one. BakedIn: the built-in list has had no good
	// read, so the copy that came with stackr serves.
	CatalogList struct {
		ID        string     `json:"id"`
		Name      string     `json:"name"`
		URL       string     `json:"url"`
		Builtin   bool       `json:"builtin"`
		Enabled   bool       `json:"enabled"`
		Entries   int        `json:"entries"`
		FetchedAt *time.Time `json:"fetched_at,omitempty"`
		Age       string     `json:"age,omitempty"`
		Error     string     `json:"error,omitempty"`
		BakedIn   bool       `json:"baked_in"`
	}
	// CatalogResult is one connector a list names, with the version on offer.
	CatalogResult struct {
		List      string `json:"list"`
		ListID    string `json:"list_id"`
		ListHost  string `json:"list_host,omitempty"`
		Name      string `json:"name"`
		Label     string `json:"label"`
		Hint      string `json:"hint,omitempty"`
		Publisher string `json:"publisher"`
		Source    string `json:"source,omitempty"`
		Version   string `json:"version,omitempty"`
		Image     string `json:"image"`
		Fits      bool   `json:"fits"`
		// Why: why it does not fit, or which newer version does not.
		Why       string `json:"why,omitempty"`
		Installed bool   `json:"installed"`
		InstallID string `json:"install_id,omitempty"`
	}
	// CatalogSearch is a search's answer. Notes are the lists that could not
	// be refreshed.
	CatalogSearch struct {
		Results []CatalogResult `json:"results"`
		Notes   []string        `json:"notes"`
	}
	// CatalogMatch is what a list says about an install. UpdateImage set means
	// an update is offered; Update is its version, "" for the dev override.
	CatalogMatch struct {
		List        string `json:"list"`
		Update      string `json:"update,omitempty"`
		UpdateImage string `json:"update_image,omitempty"`
		Warning     string `json:"warning,omitempty"`
	}
)

// catalogState is the reading side of the lists.
type catalogState struct {
	client *http.Client // nil = the guarded client; a test's otherwise
	rows   sync.Mutex   // every read and write of a row
	fetch  sync.Map     // list id -> *sync.Mutex: one fetch at a time per list
	parsed sync.Map     // list id -> parsedCatalog
}

type parsedCatalog struct {
	body string
	c    *catalog.Catalog // nil when the body does not parse
}

// catalogCopy is an enabled list and the copy of it that serves. c is shared:
// read only.
type catalogCopy struct {
	row store.CatalogList
	c   *catalog.Catalog
}

// parseList is the copy of row that serves; baked says it is the one built in.
// Parsed once per body, so a live stream does not parse YAML each time.
func (o *Orchestrator) parseList(row store.CatalogList) (c *catalog.Catalog, baked bool) {
	if row.Body != "" {
		p, ok := o.cat.parsed.Load(row.ID)
		if !ok || p.(parsedCatalog).body != row.Body {
			parsed, err := catalog.Parse([]byte(row.Body))
			if err != nil {
				parsed = nil
			}
			p = parsedCatalog{row.Body, parsed}
			o.cat.parsed.Store(row.ID, p)
		}
		if c := p.(parsedCatalog).c; c != nil {
			return c, false
		}
	}
	if row.ID == lcatalog.Builtin {
		return catalog.Default(), true
	}
	return &catalog.Catalog{}, false
}

// catalogRows is every list, the built-in one first. Every reader of the lists
// goes through it, so the order is decided here and nowhere else.
func (o *Orchestrator) catalogRows(ctx context.Context) ([]store.CatalogList, error) {
	rows, err := o.catalogs.List(ctx)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(rows, func(a, b store.CatalogList) int {
		switch {
		case a.ID == lcatalog.Builtin && b.ID != lcatalog.Builtin:
			return -1
		case b.ID == lcatalog.Builtin && a.ID != lcatalog.Builtin:
			return 1
		}
		return 0
	})
	return rows, nil
}

// builtinCopy is the built-in list's enabled copy, found by its id.
func builtinCopy(copies []catalogCopy) (catalogCopy, bool) {
	for _, cp := range copies {
		if cp.row.ID == lcatalog.Builtin {
			return cp, true
		}
	}
	return catalogCopy{}, false
}

// catalogCopies are the enabled lists, the built-in one first. The dev override
// takes the place of the built-in list's Tailscale image.
func (o *Orchestrator) catalogCopies(ctx context.Context) ([]catalogCopy, error) {
	rows, err := o.catalogRows(ctx)
	if err != nil {
		return nil, err
	}
	var out []catalogCopy
	for _, row := range rows {
		if !row.Enabled {
			continue
		}
		c, _ := o.parseList(row)
		if ref := o.cfg.TailscaleImage; ref != "" && row.ID == lcatalog.Builtin {
			over := *c
			over.Entries = slices.Clone(c.Entries)
			for i, e := range over.Entries {
				if isTailscaleEntry(e) {
					over.Entries[i].Versions = []catalog.Version{{Image: ref, Contract: extmanifest.Contract}}
				}
			}
			c = &over
		}
		out = append(out, catalogCopy{row, c})
	}
	return out, nil
}

func isTailscaleEntry(e catalog.Entry) bool {
	return e.Kind == "connector" && e.Name == TailscaleAlias
}

// bestVersion is the version of e this stackr is offered. Why is set when
// none fits, or when a newer one than the offered does not.
func (o *Orchestrator) bestVersion(e catalog.Entry) (catalog.Version, bool, string) {
	v, ok, why := e.Best(o.cfg.Version, extmanifest.LifecycleContract)
	if !ok {
		return v, ok, why
	}
	var newer catalog.Version
	for _, c := range e.Versions {
		if catalog.Newer(c.Version, v.Version) && (newer.Version == "" || catalog.Newer(c.Version, newer.Version)) {
			newer = c
		}
	}
	if newer.Version != "" {
		if _, why = catalog.Fits(newer, o.cfg.Version, extmanifest.LifecycleContract); why != "" {
			why = newer.Version + " n" + why[1:] // "1.2.0 needs stackr >=0.9.0."
		}
	}
	return v, true, why
}

// tailscaleRef is the image "install Tailscale" uses, "" when there is none:
// the dev override, else the built-in list's newest fitting version.
func (o *Orchestrator) tailscaleRef(ctx context.Context) string {
	if o.cfg.TailscaleImage != "" {
		return o.cfg.TailscaleImage
	}
	copies, err := o.catalogCopies(ctx)
	if err != nil {
		return ""
	}
	cp, ok := builtinCopy(copies)
	if !ok {
		return ""
	}
	for _, e := range cp.c.Entries {
		if isTailscaleEntry(e) {
			if v, ok, _ := o.bestVersion(e); ok {
				return v.Image
			}
		}
	}
	return ""
}

// catalogImage turns a bare word (no / : @) into the image a list names
// for it, only of the list (id or name) when one is given. from is that list's
// name when the image came from one. Anything else, and a word no list has,
// comes back as it was.
func (o *Orchestrator) catalogImage(ctx context.Context, image, list string) (img, from string, err error) {
	word := strings.TrimSpace(image)
	if word == "" || strings.ContainsAny(word, "/:@") {
		return image, "", nil
	}
	// "tailscale" alone is stackr's own: another list cannot take it over
	if word == TailscaleAlias && list == "" {
		if ref := o.tailscaleRef(ctx); ref != "" {
			return ref, "", nil
		}
		return "", "", errs.Invalidf("image", "This server has no Tailscale connector image.")
	}
	copies, err := o.catalogCopies(ctx)
	if err != nil {
		return "", "", err
	}
	if list != "" {
		copies = slices.DeleteFunc(copies, func(c catalogCopy) bool { return c.row.ID != list && !strings.EqualFold(c.row.Name, list) })
		if len(copies) == 0 {
			if _, err := uuid.Parse(list); err == nil { // the id of a list removed meanwhile
				return "", "", errs.Invalidf("list", "That list is not there any more. Search again.")
			}
			return "", "", errs.Invalidf("list", "There is no list called %s.", list)
		}
	}
	var found []catalog.Entry
	var names []string
	for _, cp := range copies {
		for _, e := range cp.c.Entries {
			if e.Kind == "connector" && e.Name == word {
				found, names = append(found, e), append(names, cp.row.Name)
			}
		}
	}
	switch {
	case len(found) > 1:
		return "", "", errs.Invalidf("list", "%s is on more than one list: %s. Say which one.", word, strings.Join(names, ", "))
	case len(found) == 1:
		v, ok, why := o.bestVersion(found[0])
		if !ok {
			return "", "", errs.Invalidf("image", "%s", why)
		}
		return v.Image, names[0], nil
	case list != "":
		return "", "", errs.Invalidf("image", "%s is not on that list.", word)
	}
	return image, "", nil
}

// fromList puts the list's name and the image in front of an image error on
// a pick from a list: the reason is the registry's, the name says which entry.
func fromList(err error, from, image string) error {
	inv, ok := errs.IsInvalid(err)
	if from == "" || !ok || inv.Field != "image" {
		return err
	}
	name, _, _ := strings.Cut(image, "@")
	return errs.Invalidf("image", "%s names %s. %s", from, name, inv.Msg)
}

// catalogEntryMatches says entry e of list cp is the one install in came from:
// the same name and the same image repository. An install with no source
// matches a listed digest, and the bound Tailscale install the built-in list.
func (o *Orchestrator) catalogEntryMatches(cp catalogCopy, e catalog.Entry, in store.ConnectorInstall, bound bool) bool {
	if e.Kind != "connector" || e.Name != in.Name {
		return false
	}
	ownTS := ownTailscale(cp, e, bound)
	if ownTS && o.cfg.TailscaleImage != "" {
		return true
	}
	if in.Source != "" {
		return slices.ContainsFunc(e.Versions, func(v catalog.Version) bool { return catalog.Repo(v.Image) == catalog.Repo(in.Source) })
	}
	return ownTS || slices.ContainsFunc(e.Versions, func(v catalog.Version) bool { return catalog.Digest(v.Image) == in.Digest })
}

// ownTailscale says e is the built-in list's Tailscale entry, for the bound install.
func ownTailscale(cp catalogCopy, e catalog.Entry, bound bool) bool {
	return bound && cp.row.ID == lcatalog.Builtin && isTailscaleEntry(e)
}

// installRepo is the repository the install's versions are in: its source, or
// else the repository of the entry's version with the install's digest.
func installRepo(e catalog.Entry, in store.ConnectorInstall) string {
	if in.Source != "" {
		return catalog.Repo(in.Source)
	}
	for _, v := range e.Versions {
		if catalog.Digest(v.Image) == in.Digest {
			return catalog.Repo(v.Image)
		}
	}
	return ""
}

// installCanTake says an install can move to version v. A lifecycle install
// only to a lifecycle one (updateConnectorInstall refuses the rest); a legacy
// one to a contract 1 one. The bound Tailscale install may also migrate to a
// lifecycle one.
func installCanTake(v catalog.Version, lifecycle, bound bool) bool {
	switch {
	case lifecycle:
		return v.Contract == extmanifest.LifecycleContract
	case bound:
		return true
	}
	return v.Contract == extmanifest.Contract
}

// catalogMatch is what the lists say about install in running version: the
// matches of every enabled list merged, nil when none does. The newest update
// that fits wins, with the list it came from; a warning from any list is kept;
// List is the first matching list when there is no update. Only versions in
// the install's own repository count. bound: it is the bound Tailscale install.
// It reads the cached copies only.
func (o *Orchestrator) catalogMatch(ctx context.Context, in store.ConnectorInstall, version string, bound bool) *CatalogMatch {
	copies, err := o.catalogCopies(ctx)
	if err != nil {
		slog.Warn("catalogs: not read", "err", err)
		return nil
	}
	// the dev override wins, whatever the versions: any other digest
	if ref := o.cfg.TailscaleImage; bound && ref != "" {
		d := catalog.Digest(ref)
		if d == "" || d == in.Digest {
			return nil
		}
		m := &CatalogMatch{UpdateImage: ref}
		if cp, ok := builtinCopy(copies); ok {
			m.List = cp.row.Name
		}
		return m
	}
	var m *CatalogMatch
	lifecycle := extmanifest.DeclaresLifecycle([]byte(in.Manifest))
	for _, cp := range copies {
		for _, e := range cp.c.Entries {
			if !o.catalogEntryMatches(cp, e, in, bound) {
				continue
			}
			if m == nil {
				m = &CatalogMatch{List: cp.row.Name}
			}
			repo := installRepo(e, in)
			if ownTailscale(cp, e, bound) && in.Source == "" {
				repo = "" // the bound Tailscale install with no source keeps every version
			}
			for _, v := range e.Versions {
				if repo != "" && catalog.Repo(v.Image) != repo {
					continue
				}
				other := catalog.Digest(v.Image) != in.Digest
				if other && strings.TrimPrefix(v.Version, "v") == strings.TrimPrefix(version, "v") {
					m.Warning = "The list names another image for this version. The installed one stays."
				}
				fits, _ := catalog.Fits(v, o.cfg.Version, extmanifest.LifecycleContract)
				if other && fits && installCanTake(v, lifecycle, bound) && catalog.Newer(v.Version, version) && (m.Update == "" || catalog.Newer(v.Version, m.Update)) {
					m.Update, m.UpdateImage, m.List = v.Version, v.Image, cp.row.Name
				}
			}
		}
	}
	return m
}

// catalogFetchLock takes the fetch lock of one list and returns its unlock.
func (o *Orchestrator) catalogFetchLock(id string) func() {
	l, _ := o.cat.fetch.LoadOrStore(id, &sync.Mutex{})
	l.(*sync.Mutex).Lock()
	return l.(*sync.Mutex).Unlock
}

// fetchList reads one list. It runs past a client that hangs up; the reader
// bounds it in time.
func (o *Orchestrator) fetchList(ctx context.Context, addr string) ([]byte, *catalog.Catalog, error) {
	client := o.cat.client
	if client == nil {
		client = lregistry.HTTP
	}
	return catalog.Fetch(context.WithoutCancel(ctx), client, addr)
}

// listAddress is where a list is read from: the build's for the built-in one.
func (o *Orchestrator) listAddress(row store.CatalogList) string {
	if row.ID == lcatalog.Builtin {
		return o.cfg.CatalogURL
	}
	return row.URL
}

// refreshList reads list id again and keeps the result: the new copy, or why
// the read failed beside the last good one. due, when set, is asked under the
// list's fetch lock, so callers that waited do not read it a second time.
func (o *Orchestrator) refreshList(ctx context.Context, id string, due func(store.CatalogList) bool) error {
	defer o.catalogFetchLock(id)()
	row, err := o.catalogs.Get(ctx, id)
	if err != nil {
		return err
	}
	addr := o.listAddress(row)
	if addr == "" || due != nil && !due(row) {
		return nil
	}
	body, c, ferr := o.fetchList(ctx, addr)
	ctx = context.WithoutCancel(ctx)
	o.cat.rows.Lock()
	defer o.cat.rows.Unlock()
	// the fresh row, so a switch made meanwhile stays; a removed or
	// re-addressed list takes nothing
	// a save made during the fetch, even one of the same address, is newer
	cur, err := o.catalogs.Get(ctx, id)
	if err != nil || cur.URL != row.URL || !sameTry(cur.TriedAt, row.TriedAt) {
		return err
	}
	now := time.Now().UTC()
	cur.TriedAt = &now
	if ferr != nil {
		cur.Error = ferr.Error()
		return o.catalogs.Save(ctx, cur)
	}
	kept := cur
	if id != lcatalog.Builtin && reservedName(c.Name) {
		kept.Error = reservedNameMsg
		return o.catalogs.Save(ctx, kept)
	}
	if id != lcatalog.Builtin {
		cur.Name = c.Name
	}
	cur.Body, cur.FetchedAt, cur.Error = string(body), &now, ""
	err = o.catalogs.Save(ctx, cur)
	if no, ok := errs.IsConflict(err); ok { // it took another list's name
		kept.Error = no.Msg
		return o.catalogs.Save(ctx, kept)
	}
	return err
}

// refreshLists reads every enabled list that is due, in parallel.
func (o *Orchestrator) refreshLists(ctx context.Context, due func(store.CatalogList) bool) {
	rows, err := o.catalogRows(ctx)
	if err != nil {
		slog.Warn("catalogs: not read", "err", err)
		return
	}
	var wg sync.WaitGroup
	for _, row := range rows {
		if !row.Enabled || !due(row) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := o.refreshList(ctx, row.ID, due); err != nil && !errors.Is(err, errs.ErrNotFound) && ctx.Err() == nil {
				slog.Warn("catalogs: not refreshed", "list", row.Name, "err", err)
			}
		}()
	}
	wg.Wait()
}

// sameTry says two tries are the same moment; nil-safe.
func sameTry(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// triedBefore says row is enabled and was last tried d ago or more.
func triedBefore(row store.CatalogList, d time.Duration) bool {
	return row.Enabled && (row.TriedAt == nil || time.Since(*row.TriedAt) >= d)
}

// refreshDailyCatalogs is the hourly tick's read; boot reads every list.
func (o *Orchestrator) refreshDailyCatalogs(age time.Duration) func(context.Context) {
	return func(ctx context.Context) {
		o.refreshLists(ctx, func(r store.CatalogList) bool { return triedBefore(r, age) })
	}
}

// RefreshCatalogs is the install dialog opening: the lists whose copy is an
// hour old are read again, a failed one after a minute. It returns when all
// are done.
func (o *Orchestrator) RefreshCatalogs(ctx context.Context, by *Principal, org *string) {
	if o.connAuth(by, org) != nil {
		return
	}
	o.refreshLists(ctx, func(r store.CatalogList) bool {
		return triedBefore(r, catalogOpenAge) || r.Error != "" && triedBefore(r, catalogRetryAge)
	})
}

func (o *Orchestrator) catalogListView(row store.CatalogList) CatalogList {
	c, baked := o.parseList(row)
	v := CatalogList{
		ID: row.ID, Name: row.Name, URL: o.listAddress(row), Builtin: row.ID == lcatalog.Builtin,
		Enabled: row.Enabled, FetchedAt: row.FetchedAt, Error: row.Error, BakedIn: baked,
	}
	for _, e := range c.Entries {
		if e.Kind == "connector" {
			v.Entries++
		}
	}
	if row.FetchedAt != nil {
		v.Age = ago(time.Since(*row.FetchedAt))
	}
	return v
}

func (o *Orchestrator) catalogListOf(ctx context.Context, id string) (CatalogList, error) {
	row, err := o.catalogs.Get(ctx, id)
	if err != nil {
		return CatalogList{}, err
	}
	return o.catalogListView(row), nil
}

// CatalogLists are the connector lists, the built-in one first. Server admins.
func (o *Orchestrator) CatalogLists(ctx context.Context, by *Principal) ([]CatalogList, error) {
	if err := o.connAuth(by, nil); err != nil {
		return nil, err
	}
	rows, err := o.catalogRows(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]CatalogList, 0, len(rows))
	for _, row := range rows {
		out = append(out, o.catalogListView(row))
	}
	return out, nil
}

// checkList reads the list at address for an add or a change of address.
func (o *Orchestrator) checkList(ctx context.Context, address string) (addr string, body []byte, c *catalog.Catalog, err error) {
	if addr, err = catalog.CheckURL(address); err == nil {
		body, c, err = o.fetchList(ctx, addr)
	}
	var no *catalog.Refusal
	if errors.As(err, &no) {
		err = errs.Invalidf("url", "%s", no.Msg)
	}
	if err == nil && reservedName(c.Name) {
		err = errs.Conflictf("%s", reservedNameMsg)
	}
	return addr, body, c, err
}

// reservedNameMsg is why a list may not take the built-in list's id as its name.
const reservedNameMsg = "The name default is kept for the built-in list. Name the list another way."

// reservedName says a list may not take name: the server verbs read default
// as the built-in list.
func reservedName(name string) bool { return strings.EqualFold(name, lcatalog.Builtin) }

// AddCatalogList reads and checks the list at url and then adds it; nothing is
// saved when that fails.
func (o *Orchestrator) AddCatalogList(ctx context.Context, by *Principal, url string) (CatalogList, error) {
	return o.addCatalogList(ctx, by, url, true)
}

// addCatalogList is AddCatalogList with the list's state given, so a plan that
// adds a list switched off writes it off in its one save.
func (o *Orchestrator) addCatalogList(ctx context.Context, by *Principal, url string, on bool) (CatalogList, error) {
	if err := o.connAuth(by, nil); err != nil {
		return CatalogList{}, err
	}
	addr, body, c, err := o.checkList(ctx, url)
	if err != nil {
		return CatalogList{}, err
	}
	ctx = context.WithoutCancel(ctx)
	now := time.Now().UTC()
	row := store.CatalogList{
		ID: uuid.NewString(), URL: addr, Name: c.Name, Enabled: on,
		Body: string(body), FetchedAt: &now, TriedAt: &now, CreatedAt: now,
	}
	o.cat.rows.Lock()
	defer o.cat.rows.Unlock()
	if err := o.catalogs.Create(ctx, row); err != nil {
		return CatalogList{}, err
	}
	more := ""
	if !on {
		more = " on=false"
	}
	o.auditCatalog(ctx, by, securitylog.CatalogAdd, row, more)
	return o.catalogListView(row), nil
}

// catalogMovedErr refuses a plan that named a list by an address the list no
// longer has. Only the host is shown: an address may hold a token.
func catalogMovedErr(at string) error {
	if host := hostOfURL(at); host != "" {
		return errs.Conflictf("The list at %s changed since this plan was made. Make a new plan.", host)
	}
	return errs.Conflictf("The list changed since this plan was made. Make a new plan.")
}

// SetCatalogListURL moves an added list to another address, after the same
// check as an add.
func (o *Orchestrator) SetCatalogListURL(ctx context.Context, by *Principal, id, url string) (CatalogList, error) {
	return o.UpdateCatalogList(ctx, by, id, &url, nil)
}

// EnableCatalogList switches a list on or off; off, it stops counting at once.
func (o *Orchestrator) EnableCatalogList(ctx context.Context, by *Principal, id string, on bool) (CatalogList, error) {
	return o.UpdateCatalogList(ctx, by, id, nil, &on)
}

// UpdateCatalogList changes a list's address, whether it is on, or both, in one
// save. The address is read and checked before the lock; a refused one saves
// nothing.
func (o *Orchestrator) UpdateCatalogList(ctx context.Context, by *Principal, id string, url *string, on *bool) (CatalogList, error) {
	return o.updateCatalogList(ctx, by, id, url, on, nil)
}

// updateCatalogList is UpdateCatalogList for a plan too: at, when set, is the
// address the plan was made with, and the row must still have it under the lock.
func (o *Orchestrator) updateCatalogList(ctx context.Context, by *Principal, id string, url *string, on *bool, at *string) (CatalogList, error) {
	if err := o.connAuth(by, nil); err != nil {
		return CatalogList{}, err
	}
	if url != nil && id == lcatalog.Builtin {
		return CatalogList{}, errs.Refusedf("The built-in list has its own address.")
	}
	var first store.CatalogList
	var addr string
	var body []byte
	var c *catalog.Catalog
	var err error
	if url != nil {
		if first, err = o.catalogs.Get(ctx, id); err != nil {
			return CatalogList{}, err
		}
		if addr, body, c, err = o.checkList(ctx, *url); err != nil {
			return CatalogList{}, err
		}
	}
	ctx = context.WithoutCancel(ctx)
	o.cat.rows.Lock()
	defer o.cat.rows.Unlock()
	row, err := o.catalogs.Get(ctx, id)
	if err != nil {
		return CatalogList{}, err
	}
	if at != nil && row.URL != *at {
		return CatalogList{}, catalogMovedErr(*at)
	}
	if url != nil {
		// an address changed while this one was read is not written over; a
		// background read in the meantime only moves the try time, which is fine
		if row.URL != first.URL {
			return CatalogList{}, errs.Conflictf("Somebody else changed this list meanwhile. Look at it again and retry.")
		}
		now := time.Now().UTC()
		row.URL, row.Name, row.Body, row.FetchedAt, row.TriedAt, row.Error = addr, c.Name, string(body), &now, &now, ""
	}
	if on != nil {
		row.Enabled = *on
	}
	if err := o.catalogs.Save(ctx, row); err != nil {
		return CatalogList{}, err
	}
	if url != nil {
		o.auditCatalog(ctx, by, securitylog.CatalogAddress, row, "")
	}
	if on != nil {
		o.auditCatalog(ctx, by, securitylog.CatalogSwitch, row, fmt.Sprintf(" on=%t", *on))
	}
	return o.catalogListView(row), nil
}

// RemoveCatalogList drops an added list. Installs made from it stay.
func (o *Orchestrator) RemoveCatalogList(ctx context.Context, by *Principal, id string) error {
	return o.removeCatalogList(ctx, by, id, nil)
}

// removeCatalogList is RemoveCatalogList for a plan too: at, when set, is the
// address the plan was made with, and the row must still have it.
func (o *Orchestrator) removeCatalogList(ctx context.Context, by *Principal, id string, at *string) error {
	if err := o.connAuth(by, nil); err != nil {
		return err
	}
	o.cat.rows.Lock()
	defer o.cat.rows.Unlock()
	row, err := o.catalogs.Get(ctx, id)
	if err != nil {
		return err
	}
	if at != nil && row.URL != *at {
		return catalogMovedErr(*at)
	}
	if err := o.catalogs.Delete(ctx, id); err != nil {
		return err
	}
	o.cat.parsed.Delete(id)
	o.auditCatalog(ctx, by, securitylog.CatalogRemove, row, "")
	return nil
}

// RefreshCatalogList reads a list now, whatever its age. A failed read is in
// the answer's Error.
func (o *Orchestrator) RefreshCatalogList(ctx context.Context, by *Principal, id string) (CatalogList, error) {
	if err := o.connAuth(by, nil); err != nil {
		return CatalogList{}, err
	}
	if err := o.refreshList(ctx, id, nil); err != nil {
		return CatalogList{}, err
	}
	return o.catalogListOf(ctx, id)
}

// auditCatalog logs the list's name and host: an address may hold a token.
func (o *Orchestrator) auditCatalog(ctx context.Context, by *Principal, action string, row store.CatalogList, more string) {
	ev := securitylog.Event{
		Action: action, TargetKind: "catalog_list", TargetID: row.ID,
		Detail: oneLine("name=" + row.Name + " host=" + hostOfURL(o.listAddress(row)) + more),
	}
	if by != nil {
		ev.ActorID, ev.KeyID = by.User.ID, by.KeyID
	}
	if err := securitylog.New(o.store.SecurityEvents).Append(context.WithoutCancel(ctx), ev); err != nil {
		slog.Error("audit", "action", action, "error", err.Error())
	}
}

func hostOfURL(s string) string {
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	return u.Host
}

// SearchCatalog finds the connectors the enabled lists name: every word of q
// must be in the name, label, hint or publisher. It reads the copies only,
// never the network.
func (o *Orchestrator) SearchCatalog(ctx context.Context, by *Principal, org *string, q string) (CatalogSearch, error) {
	out := CatalogSearch{Results: []CatalogResult{}, Notes: []string{}}
	if err := o.connAuth(by, org); err != nil {
		return out, err
	}
	copies, err := o.catalogCopies(ctx)
	if err != nil {
		return out, err
	}
	var installs []store.ConnectorInstall
	if org != nil {
		installs, err = o.extconn.ListByOrg(ctx, *org)
	} else {
		installs, err = o.extconn.ListServer(ctx)
	}
	if err != nil {
		return out, err
	}
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil {
		return out, err
	}
	words := strings.Fields(strings.ToLower(q))
	for _, cp := range copies {
		from := len(out.Results)
		for _, e := range cp.c.Entries {
			text := strings.ToLower(e.Name + " " + e.Label + " " + e.Hint + " " + e.Publisher)
			if e.Kind != "connector" || slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(text, w) }) {
				continue
			}
			v, ok, why := o.bestVersion(e)
			r := CatalogResult{
				List: cp.row.Name, ListID: cp.row.ID, ListHost: hostOfURL(o.listAddress(cp.row)),
				Name: e.Name, Label: e.Label, Hint: e.Hint, Publisher: e.Publisher, Source: e.Source,
				Version: v.Version, Image: v.Image, Fits: ok, Why: why,
			}
			if org != nil && cp.row.ID == lcatalog.Builtin && isTailscaleEntry(e) {
				r.Fits, r.Why = false, "A server admin installs this one, for the whole server."
			}
			for _, in := range installs {
				if o.catalogEntryMatches(cp, e, in, bound && b.InstallID == in.ID) {
					r.Installed, r.InstallID = true, in.ID
					break
				}
			}
			out.Results = append(out.Results, r)
		}
		slices.SortStableFunc(out.Results[from:], func(a, b CatalogResult) int {
			return strings.Compare(strings.ToLower(a.Label), strings.ToLower(b.Label))
		})
		if cp.row.Error != "" {
			used := "that came with stackr"
			if _, baked := o.parseList(cp.row); !baked && cp.row.FetchedAt != nil {
				used = "from " + ago(time.Since(*cp.row.FetchedAt))
			}
			out.Notes = append(out.Notes, fmt.Sprintf("%s could not be refreshed. Showing the copy %s. %s", cp.row.Name, used, cp.row.Error))
		}
	}
	return out, nil
}
