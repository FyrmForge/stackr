package service

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
)

// otherOrgTile: a second org with a tile that holds host.
func (w *world) otherOrgTile(t *testing.T, host string) Tile {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	org, st, env := uuid.NewString(), uuid.NewString(), uuid.NewString()
	must(t, w.st.Orgs.Create(ctx, store.Org{ID: org, Name: "other", Slug: "other", EnvColors: "{}", Settings: "{}", CreatedAt: now}))
	must(t, w.st.Stacks.Create(ctx, store.Stack{ID: st, OrgID: org, Name: "web", Slug: "web", Settings: "{}", CreatedAt: now}))
	must(t, w.st.Environments.Create(ctx, store.Environment{NodeID: storetest.Controller(t, w.st).ID, ID: env, StackID: st,
		Name: "dev", Slug: "dev", Type: "static", Settings: "{}", Network: "n2", FromKind: "branch", FromBranch: "main", CreatedAt: now}))
	tl, err := w.orch.CreateTile(ctx, Tile{StackID: st, EnvironmentID: env, Name: "web", Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80})
	must(t, err)
	_, err = w.orch.AttachDomain(ctx, tl.ID, DomainSpec{Host: host})
	must(t, err)
	return tl
}

func (w *world) fileWith(t *testing.T, host string) string {
	t.Helper()
	ctx := context.Background()
	st, err := w.st.Stacks.Get(ctx, w.stack)
	must(t, err)
	st.ConfigRepo, st.ConfigBranch = "https://github.com/acme/shop", "main"
	must(t, w.st.Stacks.Update(ctx, st))
	w.orch.promote.Config = func(_ context.Context, _ store.Stack, sha string, _ io.Writer) ([]byte, promote.Fetcher, error) {
		return []byte("version: 1\nstack: shop\nladder: [dev]\nhead: main\nbase:\n  tiles:\n    mon:\n      image: nginx:1\n      port: 80\n" +
			"      domains:\n        - host: " + sha + "\n          path: /api\n"), nil, nil
	}
	rel, err := w.orch.releases.Create(ctx, w.stack, "test", []release.Pin{{Slug: release.ConfigSlug, Repo: st.ConfigRepo, CommitSHA: host}})
	must(t, err)
	return rel.ID
}

// The stack planner refuses a file host another org holds, in any letter case,
// through the real promote wiring.
func TestStackFileOtherOrgHostIsRefusedInAnyCase(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.fake.RunID = "c1"
	w.fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}}}
	w.fake.Digests = map[string]string{"nginx:1": "sha256:n1"}
	w.otherOrgTile(t, "shop.example.org")
	for _, host := range []string{"shop.example.org", "Shop.Example.org"} {
		pp, err := w.orch.PlanPromote(ctx, nil, w.env, w.fileWith(t, host))
		must(t, err)
		if !strings.Contains(strings.Join(pp.Plan.Blockers, "|"), "shop.example.org is in use by another organization.") {
			t.Errorf("host %q not blocked: %v", host, pp.Plan.Blockers)
		}
	}
}

// Rows that already cross orgs (made by an older build) do not block the
// unchanged stack file of the org that held the host first.
func TestStackFileExistingCrossOrgRowDoesNotBlock(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.fake.RunID = "c1"
	w.fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}}}
	w.fake.Digests = map[string]string{"nginx:1": "sha256:n1"}
	// acme's file is applied first, while nobody else holds the host
	rel := w.fileWith(t, "shop.example.org")
	j, err := w.orch.Promote(ctx, nil, w.env, rel)
	must(t, err)
	if j = w.wait(t, j.ID); j.State != job.Done {
		t.Fatalf("first promote = %s %q", j.State, j.Error)
	}
	// the other org's row on the same host, another path, as an older build's stack file could make it
	now := time.Now()
	org, st, env := uuid.NewString(), uuid.NewString(), uuid.NewString()
	must(t, w.st.Orgs.Create(ctx, store.Org{ID: org, Name: "other", Slug: "other", EnvColors: "{}", Settings: "{}", CreatedAt: now}))
	must(t, w.st.Stacks.Create(ctx, store.Stack{ID: st, OrgID: org, Name: "web", Slug: "web", Settings: "{}", CreatedAt: now}))
	must(t, w.st.Environments.Create(ctx, store.Environment{NodeID: storetest.Controller(t, w.st).ID, ID: env, StackID: st,
		Name: "dev", Slug: "dev", Type: "static", Settings: "{}", Network: "n2", FromKind: "branch", FromBranch: "main", CreatedAt: now}))
	tl, err := w.orch.CreateTile(ctx, Tile{StackID: st, EnvironmentID: env, Name: "web", Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80})
	must(t, err)
	must(t, w.st.Domains.Create(ctx, store.Domain{ID: uuid.NewString(), TileID: tl.ID, Host: "shop.example.org", Path: "/other", ContainerPort: 80, ProxyJSON: "{}", CreatedAt: now}))

	pp, err := w.orch.PlanPromote(ctx, nil, w.env, rel)
	must(t, err)
	if len(pp.Plan.Blockers) > 0 {
		t.Errorf("the unchanged stack file is blocked: %v", pp.Plan.Blockers)
	}
}
