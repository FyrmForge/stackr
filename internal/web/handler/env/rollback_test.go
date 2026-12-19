package env_test

import (
	"context"
	"net/url"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// The rollback route is a promote: a release whose stack file opens a private
// site is asked for its code, nothing changes without it, and with it the
// route runs.
func TestRollbackRouteAsksBeforeOpeningAPrivateSite(t *testing.T) {
	ctx := context.Background()
	g := servicetest.NewGit(t)
	s := webtest.NewWith(t, []service.Option{g.Option()})
	sha := g.Commit(t, "acme/shop", "main", map[string]string{
		"stackr-compose.yml": "version: 1\nstack: shop\nladder: [dev]\nhead: main\nbase:\n  tiles:\n    api:\n      image: nginx:1\n      port: 80\n" +
			"      domains:\n        - host: app.example.org\n          path: /app\n          tile_ingress: direct\n",
	})
	conn := s.Connector(t, s.Org, "whsec")
	st, err := s.Orch.SetConfigRepo(ctx, s.Tile.Stack, conn, "acme/shop", "", "")
	if err != nil {
		t.Fatal(err)
	}
	rel := s.ConfigRelease(t, s.Tile.Stack, st.ConfigRepo, st.ConfigBranch, sha)
	row := s.IngressDomain(t, s.Tile.ID, "app.example.org", "/app", "tailscale")
	private := func() bool { return s.DomainIngress(t, row) == "tailscale" }
	path := "/acme/shop/dev/-/rollback/" + rel
	rec := s.Do(t, "POST", path, nil)
	if rec.Code < 400 || !private() {
		t.Fatalf("without the code = %d, private %v\n%s", rec.Code, private(), rec.Body)
	}
	pp, err := s.Orch.PlanPromote(ctx, nil, s.Tile.Env, rel)
	if err != nil || pp.Plan.OpensCode == "" {
		t.Fatalf("plan = %+v, %v", pp.Plan, err)
	}
	if rec = s.Do(t, "POST", path, url.Values{"confirm": {"00000000"}}); rec.Code < 400 || !private() {
		t.Fatalf("with a wrong code = %d, private %v", rec.Code, private())
	}
	rec = s.Do(t, "POST", path, url.Values{"confirm": {pp.Plan.OpensCode}})
	if rec.Code != 200 {
		t.Fatalf("with the code = %d\n%s", rec.Code, rec.Body)
	}
	for i := 0; i < 100 && private(); i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if private() {
		t.Error("the confirmed rollback did not open the site")
	}
}
