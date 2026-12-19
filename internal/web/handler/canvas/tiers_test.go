package canvas_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/web/webtest"
)

func memberSession(t *testing.T, s *webtest.Site) string {
	t.Helper()
	u := s.User(t, "member@acme.test", false)
	s.Member(t, s.Org, u, "member")
	return s.Session(t, u)
}

// An owner edits the ladder; a member sees chips and no verbs, and a verb
// posted by a member is refused.
func TestOrgTiersSection(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	for _, n := range []string{"dev", "prod"} {
		if _, err := s.Orch.CreateTier(ctx, s.Org, n); err != nil {
			t.Fatal(err)
		}
	}
	owner := s.Do(t, "GET", "/acme/-/drawer?tab=general", nil).Body.String()
	for _, want := range []string{
		`hx-post="/acme/-/drawer/tiers/dev/defaults"`, `name="locked"`, `name="slugs"`, "A new tier starts locked.",
		`hx-post="/acme/-/drawer/tiers"`, "in 1 stack", "Delete tier dev?",
	} {
		if !strings.Contains(owner, want) {
			t.Errorf("owner view lacks %q", want)
		}
	}
	if strings.Contains(owner, "Set in the org file") {
		t.Error("banner without a bound org file")
	}
	if strings.Contains(owner, "/tiers/dev/lock") || strings.Contains(owner, "Save the lock") {
		t.Error("the lock still has a save of its own")
	}
	m := memberSession(t, s)
	body := s.As(t, m, "GET", "/acme/-/drawer?tab=general", nil).Body.String()
	if !strings.Contains(body, "Only an owner can change tiers.") || strings.Contains(body, "/tiers") || !strings.Contains(body, ">locked<") {
		t.Errorf("member view:\n%s", body)
	}
	if rec := s.As(t, m, "POST", "/acme/-/drawer/tiers", url.Values{"slug": {"qa"}}); rec.Code != http.StatusForbidden {
		t.Errorf("member add tier = %d", rec.Code)
	}
}

// Each tier verb goes through the drawer and the tab answers with the result.
func TestOrgTiersVerbs(t *testing.T) {
	s := webtest.New(t)
	post := func(path string, f url.Values) string {
		t.Helper()
		rec := s.Do(t, "POST", "/acme/-/drawer/tiers"+path, f)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST %s = %d %s", path, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	post("", url.Values{"slug": {"dev"}})
	post("", url.Values{"slug": {"prod"}})
	// the lock is part of the defaults form, and the answer keeps the Tiers row open
	if body := post("/dev/defaults", nil); !strings.Contains(body, `data-acc="tiers" open`) { // unchecked: open
		t.Errorf("defaults answer:\n%s", body)
	}
	ts, _ := s.Orch.Tiers(context.Background(), s.Org)
	if len(ts) != 2 || ts[0].Locked || !ts[1].Locked {
		t.Fatalf("tiers = %+v", ts)
	}
	post("/order", url.Values{"slugs": {"prod", "dev"}})
	post("/prod/rename", url.Values{"name": {"live"}})
	// shop/dev is in the tier: it leaves, the tier goes
	body := post("/dev/delete", nil)
	ts, _ = s.Orch.Tiers(context.Background(), s.Org)
	if len(ts) != 1 || ts[0].Slug != "live" || strings.Contains(body, ">dev<") {
		t.Errorf("tiers = %+v", ts)
	}
	body = post("/live/delete", nil)
	if ts, _ = s.Orch.Tiers(context.Background(), s.Org); len(ts) != 0 || strings.Contains(body, ">live<") {
		t.Errorf("tiers = %+v", ts)
	}
}

// A bound org file shows the drift banner, and edits still go through.
func TestOrgTiersManaged(t *testing.T) {
	r := newConfigRig(t)
	if _, err := r.owner.env.Orch.CreateTier(context.Background(), r.owner.org, "dev"); err != nil {
		t.Fatal(err)
	}
	r.file(t, regionFile)
	r.owner.do(t, "POST", "/acme/-/drawer/config", url.Values{"connector": {r.conn}, "repo": {"acme/org"}}, true)
	body := r.owner.do(t, "GET", "/acme/-/drawer?tab=general", nil, true).Body.String()
	if !strings.Contains(body, "Set in the org file. Edits here show as drift on the next plan.") || !strings.Contains(body, "/tiers/dev/defaults") {
		t.Errorf("managed view:\n%s", body)
	}
}

// The env drawer's lock, in the General row: a toggle off-tier, fixed on a tiered env,
// and the lock route re-renders the tab it came from.
func TestEnvLockSection(t *testing.T) {
	s := webtest.New(t)
	d := "/acme/shop/dev/-/drawer"
	body := s.Do(t, "GET", d+"?tab=settings", nil).Body.String()
	for _, want := range []string{"Other envs can't read this env's values while it is locked.", `hx-post="` + d + `/lock"`, `checked`} {
		if !strings.Contains(body, want) {
			t.Errorf("off-tier lock lacks %q", want)
		}
	}
	rec := s.Do(t, "POST", d+"/lock", url.Values{"tab": {"releases"}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `id="tab-releases"`) {
		t.Fatalf("lock = %d\n%s", rec.Code, rec.Body)
	}
	if e, _ := s.Orch.Envs(context.Background(), s.Tile.Stack); e[0].Locked {
		t.Error("lock not cleared")
	}
	if _, err := s.Orch.CreateTier(context.Background(), s.Org, "dev"); err != nil {
		t.Fatal(err)
	}
	body = s.Do(t, "GET", d+"?tab=settings", nil).Body.String()
	if !strings.Contains(body, "dev is a locked tier. <a href=\"/acme?drawer=org:"+s.Org+"\" class=\"link\">Change in org tiers</a>") || strings.Contains(body, "/lock\"") {
		t.Errorf("tiered lock:\n%s", body)
	}
	if rec := s.Do(t, "POST", d+"/lock", nil); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("lock on a tiered env = %d", rec.Code)
	}
}

// The Tiers row shows each tier's ingress and pin as text, an owner edits them
// under Defaults, and a save answers with the new values.
func TestOrgTiersDefaults(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	if _, err := s.Orch.CreateTier(ctx, s.Org, "dev"); err != nil {
		t.Fatal(err)
	}
	owner := s.Do(t, "GET", "/acme/-/drawer?tab=general", nil).Body.String()
	for _, want := range []string{
		"Placement: default", `hx-post="/acme/-/drawer/tiers/dev/defaults"`, `name="ingress"`, `name="pin"`,
		`hx-post="/acme/-/drawer/tiers/pr/ingress"`, "PR envs",
	} {
		if !strings.Contains(owner, want) {
			t.Errorf("owner view lacks %q", want)
		}
	}
	if strings.Contains(owner, "stay public while every tier is private") {
		t.Error("banner without a private tier")
	}
	rec := s.Do(t, "POST", "/acme/-/drawer/tiers/dev/defaults", url.Values{"ingress": {"direct"}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Tile ingress Direct") {
		t.Fatalf("save = %d\n%s", rec.Code, rec.Body)
	}
	if ts, _ := s.Orch.Tiers(ctx, s.Org); ts[0].TileIngress != "direct" {
		t.Errorf("ingress = %q", ts[0].TileIngress)
	}
	if rec := s.Do(t, "POST", "/acme/-/drawer/tiers/dev/defaults", url.Values{"ingress": {"direct"}, "confirm": {"dev"}}); rec.Code != http.StatusOK {
		t.Errorf("resubmit with confirm = %d", rec.Code)
	}
	// a pin to a placement that does not exist is refused in place
	if rec := s.Do(t, "POST", "/acme/-/drawer/tiers/dev/defaults", url.Values{"pin": {"nowhere"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("unknown placement = %d", rec.Code)
	}
	if rec := s.Do(t, "POST", "/acme/-/drawer/tiers/pr/ingress", url.Values{"ingress": {"direct"}}); rec.Code != http.StatusOK {
		t.Errorf("pr save = %d", rec.Code)
	}
	m := memberSession(t, s)
	body := s.As(t, m, "GET", "/acme/-/drawer?tab=general", nil).Body.String()
	if strings.Contains(body, `name="ingress"`) || !strings.Contains(body, "Tile ingress Direct") {
		t.Errorf("member view:\n%s", body)
	}
	if rec := s.As(t, m, "POST", "/acme/-/drawer/tiers/dev/defaults", url.Values{"ingress": {"direct"}}); rec.Code != http.StatusForbidden {
		t.Errorf("member save = %d", rec.Code)
	}
}

// With every tier private and PR envs public, the Tiers row says so.
func TestOrgTiersPRBanner(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	if _, err := s.Orch.CreateTier(ctx, s.Org, "dev"); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.Settings.Set(ctx, "tailscale.binding", `{"install_id":"i1","connector_id":"c1","state":"active"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Orch.SetTierIngress(ctx, s.Org, "dev", "tailscale", ""); err != nil {
		t.Fatal(err)
	}
	body := s.Do(t, "GET", "/acme/-/drawer?tab=general", nil).Body.String()
	if !strings.Contains(body, "PR envs stay public while every tier is private.") {
		t.Errorf("no banner:\n%s", body)
	}
}

// The delete dialog names the envs that leave the tier, and Add tier says
// which envs join the new one and that it starts locked.
func TestOrgTiersDeleteAndAddNameEnvs(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	add := s.Do(t, "POST", "/acme/-/drawer/tiers", url.Values{"slug": {"dev"}}) // shop/dev joins
	if want := "Tier dev added, locked. Env shop/dev joins it."; add.Code != http.StatusOK || !strings.Contains(add.Body.String(), want) {
		t.Fatalf("add = %d, want %q\n%s", add.Code, want, add.Body)
	}
	if body := s.Do(t, "GET", "/acme/-/drawer?tab=general", nil).Body.String(); !strings.Contains(body, "Env shop/dev leaves the tier.") {
		t.Errorf("delete dialog does not name the env:\n%s", body)
	}
	if note := s.Do(t, "POST", "/acme/-/drawer/tiers", url.Values{"slug": {"qa"}}).Body.String(); strings.Contains(note, "joins it") || !strings.Contains(note, "Tier qa added, locked.") {
		t.Errorf("a tier no env is named like says who joins:\n%s", note)
	}
	if ts, _ := s.Orch.Tiers(ctx, s.Org); len(ts) != 2 {
		t.Errorf("tiers = %+v", ts)
	}
}

// The lock is saved with the tier's other defaults.
func TestOrgTiersDefaultsCarryTheLock(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	if _, err := s.Orch.CreateTier(ctx, s.Org, "dev"); err != nil {
		t.Fatal(err)
	}
	locked := func() bool {
		ts, _ := s.Orch.Tiers(ctx, s.Org)
		return ts[0].Locked
	}
	if !locked() {
		t.Fatal("a new tier is not locked")
	}
	if rec := s.Do(t, "POST", "/acme/-/drawer/tiers/dev/defaults", url.Values{"ingress": {"direct"}}); rec.Code != http.StatusOK || locked() {
		t.Errorf("unchecked save = %d, locked %v", rec.Code, locked())
	}
	if rec := s.Do(t, "POST", "/acme/-/drawer/tiers/dev/defaults", url.Values{"locked": {"1"}}); rec.Code != http.StatusOK || !locked() {
		t.Errorf("checked save = %d, locked %v", rec.Code, locked())
	}
}
