package canvas

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/service"
	orgui "github.com/FyrmForge/stackr/internal/ui/drawer/org"
)

// A save answered with a plan renders it, asks for the slug, and posts the
// same fields again with the confirm.
func TestTierPlanRender(t *testing.T) {
	e := echo.New()
	c := e.NewContext(nil, nil)
	vals := url.Values{"ingress": {"tailscale"}, "pin": {"eu"}}
	mn := &service.MoveNeeded{Plans: []service.PlacementMovePlan{{Placement: "acme/shop/dev", From: "home", To: "eu"}}}
	if err := stashPlan(c, "dev", "defaults", mn, vals); err != nil {
		t.Fatalf("a move plan is not an error: %v", err)
	}
	p, _ := c.Get(tierPlanKey).(*pendingPlan)
	if p == nil {
		t.Fatal("no plan stashed")
	}
	fl := &service.IngressFlipNeeded{Flips: []service.IngressFlip{{Host: "wiki.example.com", From: "direct", To: "tailscale", ToPrivate: true}}}
	p.fl = fl
	v := orgui.TiersView{Base: "/t", Rows: []orgui.TierRow{{Slug: "dev", Plan: p.view("/t/dev/defaults")}}}
	var buf bytes.Buffer
	if err := orgui.Tiers(v).Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Review the change", "acme/shop/dev: home to eu", "wiki.example.com: direct to tailscale (private)",
		`hx-post="/t/dev/defaults"`, `name="confirm"`, `placeholder="dev"`,
		`name="ingress" value="tailscale"`, `name="pin" value="eu"`,
	} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("plan lacks %q", want)
		}
	}
	other := errors.New("boom")
	if err := stashPlan(c, "dev", "defaults", other, vals); err != other {
		t.Errorf("other error = %v", err)
	}
}

// A stashed plan rides in the page URL so a reload shows it again; a save
// with no plan takes it out.
func TestKeepPlanRidesTheURL(t *testing.T) {
	e := echo.New()
	run := func(plan *pendingPlan) string {
		req := httptest.NewRequest("POST", "/acme/-/drawer/tiers/dev/defaults", nil)
		req.Header.Set("HX-Current-URL", "http://x/acme?drawer=org:1&tab=general&open=tiers&tierplan=dev&tp_ingress=direct")
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		if plan != nil {
			c.Set(tierPlanKey, plan)
		}
		keepPlan(c)
		return rec.Header().Get("HX-Replace-Url")
	}
	got, err := url.Parse(run(&pendingPlan{slug: "dev", verb: "defaults", vals: url.Values{"ingress": {"tailscale"}, "pin": {"eu"}, "locked": {"1"}}}))
	if err != nil {
		t.Fatal(err)
	}
	q := got.Query()
	if q.Get("tierplan") != "dev" || q.Get("tp_ingress") != "tailscale" || q.Get("tp_pin") != "eu" || q.Get("tp_locked") != "1" || q.Get("drawer") != "org:1" {
		t.Errorf("kept url = %s", got)
	}
	cleared := run(nil)
	if cleared == "" || strings.Contains(cleared, "tierplan") || strings.Contains(cleared, "tp_") {
		t.Errorf("cleared url = %q", cleared)
	}
	if h := run(&pendingPlan{slug: "dev", verb: "delete", vals: url.Values{}}); strings.Contains(h, "tierplan") {
		t.Errorf("a delete plan was kept: %q", h)
	}
}
