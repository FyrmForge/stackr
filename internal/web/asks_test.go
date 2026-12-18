package web_test

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// Every form that can answer with an ask: the yes posts exactly what was
// typed plus the code, and what stays on screen behind the dialog (Cancel)
// is what was typed too, open and marked still to save. One table, the
// answer read as the browser reads it.
func TestAskedFormsKeepWhatWasTyped(t *testing.T) {
	type form struct {
		name   string
		setup  func(t *testing.T, s *webtest.Site) rig
		draw   func(t *testing.T, s *webtest.Site, r rig) string // the page the form is on
		action func(r rig) string                                // the form's hx-post, query left off
		typed  func(v url.Values)
		code   string // the field the yes carries its code in; "" = confirm
		plain  bool   // a form with no save bar: nothing to mark as still to save
		title  string // the dialog title, when not the default
	}
	get := func(path string) func(*testing.T, *webtest.Site, rig) string {
		return func(t *testing.T, s *webtest.Site, _ rig) string { return s.Do(t, "GET", path, nil).Body.String() }
	}
	const tile = "/acme/shop/dev/-/tiles/api"
	forms := []form{
		{
			name:   "tile ingress of a domain row",
			setup:  func(t *testing.T, s *webtest.Site) rig { return openRow(t, s, "tailscale") },
			draw:   get(tile + "?tab=settings"),
			action: func(r rig) string { return tile + "/domains/" + r.row + "/tile-ingress" },
			typed:  func(v url.Values) { v.Set("ingress", "direct") },
		},
		{
			name:   "tier defaults",
			setup:  privateTier,
			draw:   get("/acme/-/drawer?tab=general&open=tiers"),
			action: func(rig) string { return "/acme/-/drawer/tiers/dev/defaults" },
			typed:  func(v url.Values) { v.Set("ingress", "direct"); v.Set("locked", "1") },
		},
		{
			name:   "tier rename",
			setup:  tierJoin,
			draw:   get("/acme/-/drawer?tab=general&open=tiers"),
			action: func(rig) string { return "/acme/-/drawer/tiers/x/rename" },
			typed:  func(v url.Values) { v.Set("name", "dev") },
		},
		{
			name: "setup guide domains",
			setup: func(t *testing.T, s *webtest.Site) rig {
				// an auto host under the root, inside a zone whose default is private: renaming the root opens it
				ctx := context.Background()
				r := openRowIn(t, s, "", "acme.example.dev")
				if err := s.Orch.SetSettings(ctx, map[string]string{"root_domain": "example.dev"}); err != nil {
					t.Fatal(err)
				}
				if _, err := s.Orch.AttachDomain(ctx, s.Tile.ID, service.DomainSpec{Auto: true}); err != nil {
					t.Fatal(err)
				}
				zone, err := s.Store.DNSDomains.GetByName(ctx, "acme.example.dev")
				if err == nil {
					err = s.Store.DNSDomains.SetTileIngress(ctx, zone.ID, "tailscale")
				}
				if err != nil {
					t.Fatal(err)
				}
				r.session = s.Session(t, s.User(t, "root@acme.test", true))
				return r
			},
			draw: func(t *testing.T, s *webtest.Site, r rig) string {
				return s.As(t, r.session, "GET", "/-/setup/server/ui/domains", nil).Body.String()
			},
			action: func(rig) string { return "/-/setup/server/domains" },
			typed: func(v url.Values) {
				v.Set("root_domain", "elsewhere.org")
				v.Set("confirm_root", "example.dev>elsewhere.org")
			},
			plain: true,
		},
		{
			name:  "setup guide domains move",
			title: "Move the root domain to ",
			setup: func(t *testing.T, s *webtest.Site) rig {
				// hosts move and nothing opens: the settings page asks, so does the guide
				ctx := context.Background()
				r := openRowIn(t, s, "", "acme.example.dev")
				if err := s.Orch.SetSettings(ctx, map[string]string{"root_domain": "example.dev"}); err != nil {
					t.Fatal(err)
				}
				if _, err := s.Orch.AttachDomain(ctx, s.Tile.ID, service.DomainSpec{Auto: true}); err != nil {
					t.Fatal(err)
				}
				r.session = s.Session(t, s.User(t, "root@acme.test", true))
				return r
			},
			draw: func(t *testing.T, s *webtest.Site, r rig) string {
				return s.As(t, r.session, "GET", "/-/setup/server/ui/domains", nil).Body.String()
			},
			action: func(rig) string { return "/-/setup/server/domains" },
			typed:  func(v url.Values) { v.Set("root_domain", "elsewhere.org") },
			code:   "confirm_root",
			plain:  true,
		},
		{
			name:   "env rename",
			setup:  privateTier,
			draw:   get("/acme/shop/dev/-/drawer?tab=settings&open=general"),
			action: func(rig) string { return "/acme/shop/dev/-/drawer/rename" },
			typed:  func(v url.Values) { v.Set("name", "qa") },
		},
	}
	for _, f := range forms {
		t.Run(f.name, func(t *testing.T) {
			s := webtest.New(t)
			r := f.setup(t, s)
			action := f.action(r)
			first := webtest.FormAt(t, f.draw(t, s, r), action)
			f.typed(first.Form)
			var rec *httptest.ResponseRecorder
			if r.session != "" {
				rec = s.As(t, r.session, "POST", first.Path, first.Form)
			} else {
				rec = s.Do(t, "POST", first.Path, first.Form)
			}
			if rec.Code != http.StatusUnprocessableEntity && rec.Code != http.StatusOK {
				t.Fatalf("first post = %d\n%s", rec.Code, rec.Body)
			}
			body := rec.Body.String()
			if f.title != "" && !strings.Contains(body, f.title) {
				t.Errorf("the dialog is not titled %q", f.title)
			}
			yes := webtest.YesOf(t, body)
			field := cmp.Or(f.code, "confirm")
			code := yes.Form.Get(field)
			if code == "" {
				t.Fatalf("the yes carries no code: %v", yes.Form)
			}
			want := maps.Clone(first.Form)
			want.Set(field, code)
			if !strings.HasPrefix(yes.Path, strings.SplitN(first.Path, "?", 2)[0]) || !sameForm(yes.Form, want) {
				t.Errorf("the yes posts %s %v\nwant %s %v", yes.Path, yes.Form, first.Path, want)
			}
			kept := webtest.FormAt(t, body, action)
			typed := maps.Clone(first.Form)
			typed.Del("confirm_root") // the move was answered already: not a field on screen
			if !sameForm(kept.Form, typed) {
				t.Errorf("behind the dialog the form holds %v, was typed %v", kept.Form, first.Form)
			}
			if !kept.Refused && !f.plain {
				t.Errorf("behind the dialog the form is not marked still to save")
			}
			if f.plain { // the yes saves: the code it carries is read from the form
				post := func(session string, y webtest.Post) *httptest.ResponseRecorder {
					return s.As(t, session, "POST", y.Path, y.Form)
				}
				if done := post(r.session, yes); strings.Contains(done.Body.String(), "Review the change") || strings.Contains(done.Body.String(), "Move the root domain") {
					t.Errorf("the yes asked again: %d", done.Code)
				}
			}
		})
	}
}

// sameForm: every field alike by the value the server reads (the first),
// a field with no value as one that is not there.
func sameForm(a, b url.Values) bool {
	for _, k := range slices.Concat(slices.Collect(maps.Keys(a)), slices.Collect(maps.Keys(b))) {
		if a.Get(k) != b.Get(k) {
			return false
		}
	}
	return true
}

// rig is what a case's setup made: the row of the tile.
type rig struct{ row, session string }

// openRow is a row on a managed domain with its own tile ingress (Tailscale
// opens nothing, "Direct" opens it); "" = the row takes its tier's.
func openRow(t *testing.T, s *webtest.Site, ingress string) rig {
	return openRowIn(t, s, ingress, "acme.dev")
}

// openRowIn is openRow on the managed domain zone.
func openRowIn(t *testing.T, s *webtest.Site, ingress, zone string) rig {
	t.Helper()
	ctx := context.Background()
	s.Tailscale(t)
	s.DNS.Zones = []service.DNSZone{{Name: zone, OurDNS: true}}
	s.DNS.OfferProxy()
	ns, _ := s.Store.Nodes.List(ctx)
	ns[0].PublicIP = "198.51.100.1"
	if err := s.Store.Nodes.Update(ctx, ns[0]); err != nil {
		t.Fatal(err)
	}
	c, err := s.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: &s.Org, Kind: "namecheap", Values: map[string]string{"user": "jo", "key": "k", "client_ip": "203.0.113.7"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Orch.ManageDNSDomain(ctx, &s.Org, c.Connector.ID, zone, nil); err != nil {
		t.Fatal(err)
	}
	_, _, err = s.Orch.UpdateTile(ctx, s.Tile.ID, func(tl *service.Tile) error { tl.ContainerPort = 80; return nil })
	if err != nil {
		t.Fatal(err)
	}
	d, err := s.Orch.AttachDomain(ctx, s.Tile.ID, service.DomainSpec{Host: "shop." + zone})
	if err != nil {
		t.Fatal(err)
	}
	row, err := s.Store.Domains.Get(ctx, d.ID)
	if err == nil {
		row.TileIngress = ingress
		err = s.Store.Domains.Update(ctx, row)
	}
	if err != nil {
		t.Fatal(err)
	}
	return rig{row: d.ID}
}

// privateTier is the tier dev holding the env shop/dev, with a row on a
// managed domain, set to Tailscale: "Direct" opens the row.
func privateTier(t *testing.T, s *webtest.Site) rig {
	t.Helper()
	ctx := context.Background()
	r := openRow(t, s, "")
	if _, err := s.Orch.CreateTier(ctx, s.Org, "dev"); err != nil {
		t.Fatal(err)
	}
	var cn *service.ConfirmNeeded
	_, err := s.Orch.SetTierIngress(ctx, s.Org, "dev", "tailscale", "")
	if !errors.As(err, &cn) {
		t.Fatalf("closing the row asks: %v", err)
	}
	if _, err := s.Orch.SetTierIngress(ctx, s.Org, "dev", "tailscale", cn.Code); err != nil {
		t.Fatal(err)
	}
	return r
}

// tierJoin is the private tier x with no env, and the env shop/dev: naming
// the tier dev takes the env in, and its row closes.
func tierJoin(t *testing.T, s *webtest.Site) rig {
	t.Helper()
	ctx := context.Background()
	r := openRow(t, s, "")
	if _, err := s.Orch.CreateTier(ctx, s.Org, "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Orch.SetTierIngress(ctx, s.Org, "x", "tailscale", ""); err != nil {
		t.Fatal(err)
	}
	return r
}

// A yes for one root move is no yes for another: after the root moved on, the guide asks again and saves nothing.
func TestSetupRootMoveYesIsBoundToTheMove(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	openRowIn(t, s, "", "acme.example.dev")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.Orch.SetSettings(ctx, map[string]string{"root_domain": "example.dev"}))
	_, err := s.Orch.AttachDomain(ctx, s.Tile.ID, service.DomainSpec{Auto: true})
	must(err)
	admin := s.Env.Session(t, s.Env.User(t, "root@acme.test", true))
	// the yes was shown for example.dev to elsewhere.org; another admin moved the root to third.org meanwhile
	must(s.Orch.SetSettings(ctx, map[string]string{"root_domain": "third.org"}, ""))
	rec := s.As(t, admin, "POST", "/-/setup/server/domains", url.Values{"root_domain": {"elsewhere.org"}, "confirm_root": {"example.dev>elsewhere.org"}})
	if !strings.Contains(rec.Body.String(), "Move the root domain to elsewhere.org?") {
		t.Fatalf("no new ask: %d", rec.Code)
	}
	if got, _ := s.Orch.Setting(ctx, "root_domain"); got != "third.org" {
		t.Fatalf("root = %q", got)
	}
}
