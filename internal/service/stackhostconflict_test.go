package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
)

// A stack file whose new host is already held by a tier with another ingress
// default, and names no tile_ingress, is blocked at plan time.
func TestStackFileHostConflictIsBlocked(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.fake.RunID = "c1"
	w.fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}}}
	w.fake.Digests = map[string]string{"nginx:1": "sha256:n1"}
	for slug, ing := range map[string]string{"dev": "proxy", "prod": "direct"} {
		tr, err := w.orch.CreateTier(ctx, w.org, slug)
		must(t, err)
		tr.TileIngress = ing
		must(t, w.st.Tiers.Update(ctx, tr))
	}
	prod := uuid.NewString()
	must(t, w.st.Environments.Create(ctx, store.Environment{NodeID: storetest.Controller(t, w.st).ID, ID: prod, StackID: w.stack,
		Name: "prod", Slug: "prod", Type: "static", Settings: "{}", Network: "n3", FromKind: "branch", FromBranch: "main", CreatedAt: time.Now()}))
	tl, err := w.orch.CreateTile(ctx, Tile{StackID: w.stack, EnvironmentID: prod, Name: "web", Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80})
	must(t, err)
	_, err = w.orch.AttachDomain(ctx, tl.ID, DomainSpec{Host: "shop.example.org"})
	must(t, err)
	pp, err := w.orch.PlanPromote(ctx, nil, w.env, w.fileWith(t, "shop.example.org"))
	must(t, err)
	if !strings.Contains(strings.Join(pp.Plan.Blockers, "|"), "shop.example.org") {
		t.Errorf("host conflict not blocked: %v", pp.Plan.Blockers)
	}
}
