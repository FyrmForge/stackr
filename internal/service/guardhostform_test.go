package service

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// A stack file host is read in one form, lower case and without a final dot: the squat check sees it as the apply stores it.
func TestStackFileHostInUpperCaseGetsTheSquatCheck(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	must(t, w.st.Orgs.Create(ctx, store.Org{ID: "rival", Name: "rival", Slug: "rival", EnvColors: "{}", Settings: "{}", CreatedAt: time.Now()}))
	w.fake.RunID = "c1"
	w.fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}}}
	w.fake.Digests = map[string]string{"nginx:1": "sha256:n1"}
	w.promoteTile(t, "mon", "    mon:\n      image: nginx:1\n      port: 80\n")
	st, err := w.st.Stacks.Get(ctx, w.stack)
	must(t, err)
	w.setPromoteConfig(func(context.Context, store.Stack, string, io.Writer) ([]byte, promote.Fetcher, error) {
		return []byte("version: 1\nstack: shop\nladder: [dev]\nhead: main\nbase:\n  tiles:\n    mon:\n      image: nginx:1\n      port: 80\n      domains:\n        - host: Rival.example.org\n"), nil, nil
	})
	rel, err := w.orch.releases.Create(ctx, w.stack, "test", []release.Pin{{Slug: release.ConfigSlug, Repo: st.ConfigRepo, CommitSHA: "c2"}})
	must(t, err)
	pp, err := w.orch.PlanPromote(ctx, nil, w.env, rel.ID)
	must(t, err)
	if pp.Plan.Blocked() {
		return
	}
	j, err := w.orch.PromoteTicked(ctx, nil, w.env, rel.ID, nil, pp.Plan.OpensCode)
	must(t, err)
	w.wait(t, j.ID)
	tl, err := w.orch.tiles.GetBySlug(ctx, w.env, "mon")
	must(t, err)
	ds, err := w.st.Domains.ListByTile(ctx, tl.ID)
	must(t, err)
	for _, d := range ds {
		t.Errorf("promote stored %q on a tile although org slug rival is another org's", d.Host)
	}
}

// A trailing dot on a stack file host does not make it another host: the plan names what it opens.
func TestStackFileHostWithATrailingDotIsTheHostItNames(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	w.fake.RunID = "c1"
	w.fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}}}
	w.fake.Digests = map[string]string{"nginx:1": "sha256:n1"}
	tl := w.promoteTile(t, "mon", "    mon:\n      image: nginx:1\n      port: 80\n")
	must(t, w.st.Domains.Create(ctx, store.Domain{ID: "a", TileID: tl.ID, Host: "app.example.org", Path: "/app", HTTPS: true, ProxyJSON: "{}", TileIngress: "tailscale", CreatedAt: time.Now()}))
	st, err := w.st.Stacks.Get(ctx, w.stack)
	must(t, err)
	w.setPromoteConfig(func(context.Context, store.Stack, string, io.Writer) ([]byte, promote.Fetcher, error) {
		return []byte("version: 1\nstack: shop\nladder: [dev]\nhead: main\nbase:\n  tiles:\n    mon:\n      image: nginx:1\n      port: 80\n      domains:\n        - host: app.example.org\n          path: /app\n          tile_ingress: tailscale\n        - host: app.example.org.\n          path: /new\n          tile_ingress: direct\n"), nil, nil
	})
	rel, err := w.orch.releases.Create(ctx, w.stack, "test", []release.Pin{{Slug: release.ConfigSlug, Repo: st.ConfigRepo, CommitSHA: "c2"}})
	must(t, err)
	pp, err := w.orch.PlanPromote(ctx, nil, w.env, rel.ID)
	must(t, err)
	t.Logf("blocked=%v opens=%v blockers=%v", pp.Plan.Blocked(), pp.Plan.Opens, pp.Plan.Blockers)
	if pp.Plan.Blocked() || len(pp.Plan.Opens) > 0 {
		return
	}
	j, err := w.orch.enqueuePromote(ctx, w.env, rel.ID, true, false)
	must(t, err)
	j = w.wait(t, j.ID)
	ds, err := w.st.Domains.ListByTile(ctx, tl.ID)
	must(t, err)
	for _, d := range ds {
		t.Logf("row %s%s ingress=%q", d.Host, d.Path, d.TileIngress)
	}
	t.Errorf("job %s %q: private host reached with no named opening", j.State, j.Error)
}
