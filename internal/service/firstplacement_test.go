package service

import (
	"errors"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func stopPlacementTile(f *dockerfake.Fake, tileID string) {
	f.Locked(func() {
		f.Containers = append(f.Containers, docker.Container{
			ID: "stopped-" + tileID, State: "exited", Labels: map[string]string{tile.LabelTile: tileID, tile.LabelRole: "replica"},
		})
	})
}

func TestFirstPlacementRefusesRetainedOrUnreadableData(t *testing.T) {
	for _, tc := range []struct {
		name string
		seed func(*testing.T, *pmFix)
	}{
		{"retained volume", func(t *testing.T, n *pmFix) {
			now := time.Now().UTC()
			must(t, n.st.Volumes.Create(t.Context(), store.Volume{
				ID: "retained", Name: "retained", Slug: "retained", ScopeKind: "env", ScopeID: n.dev.ID,
				OrphanedAt: &now, CreatedAt: now,
			}))
		}},
		{"unreadable inventory", func(t *testing.T, n *pmFix) {
			n.ctlFake.Locked(func() { n.ctlFake.Err = map[string]error{"List": errors.New("inventory unreadable")} })
		}},
		{"stopped container attached to the environment", func(t *testing.T, n *pmFix) {
			n.ctlFake.Locked(func() {
				n.ctlFake.Containers = append(n.ctlFake.Containers, docker.Container{
					ID: "stopped-unlabeled", State: "exited", NetworkNames: []string{n.dev.Network},
				})
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			n := newPMFix(t)
			p := n.placement(t, "first-worker", "w1")
			tc.seed(t, n)
			jobs, err := n.orch.PinScope(ctx, n.admin, ScopeEnv, n.dev.ID, p.Name, "dev")
			if len(jobs) != 0 || !errors.As(err, new(*BackupEnvMoveNeeded)) {
				t.Fatalf("pin = %v, %v; want a backup move review", jobs, err)
			}
			current, err := n.st.Environments.Get(ctx, n.dev.ID)
			must(t, err)
			if current.NodeID != n.ctl.ID || current.PlacementID != n.eu.ID {
				t.Fatalf("blocked pin changed node or placement: %+v", current)
			}
		})
	}
}

func TestFirstPlacementFromStackFileDeploysOnTarget(t *testing.T) {
	for _, pin := range []struct{ name, file string }{
		{"environment", "environments:\n  dev: {pin: first-worker}\n  edge: {from: promote}\n"},
		{"stack", "pin: first-worker\n"},
	} {
		t.Run(pin.name, func(t *testing.T) {
			ctx := t.Context()
			root, gitOpt := testGit(t)
			n := newTwoNodes(t, gitOpt)
			target := addPlacement(t, n, "first-worker", "w1", true)
			sha := gitCommit(t, root, "acme/shop", map[string]string{
				"stackr-compose.yml": "version: 1\nstack: shop\nladder: [dev, edge]\nhead: main\n" + pin.file +
					"base:\n  tiles:\n    web: {image: nginx:1, port: 80}\n",
			})
			st, err := n.orch.SetConfigRepo(ctx, n.stack, "", "acme/shop", "main", "")
			must(t, err)
			n.wFake.RunID = "first-web"
			n.wFake.Details = map[string]docker.Detail{"first-web": {Running: true, Networks: map[string]string{n.dev.Network: "10.209.0.2"}}}
			rel, err := n.orch.releases.Create(ctx, n.stack, "test", []release.Pin{{Slug: release.ConfigSlug, Repo: st.ConfigRepo, CommitSHA: sha}})
			must(t, err)
			j, err := n.orch.Promote(ctx, adminP(), n.dev.ID, rel.ID)
			must(t, err)
			if j = n.wait(t, j); j.State != job.Done {
				t.Fatalf("first deploy = %s %q", j.State, j.Error)
			}
			e, err := n.st.Environments.Get(ctx, n.dev.ID)
			must(t, err)
			if e.NodeID != "w1" || e.PlacementID != target.ID {
				t.Fatalf("first deploy landed on node %q, placement %q", e.NodeID, e.PlacementID)
			}
			web, err := n.orch.tiles.GetBySlug(ctx, e.ID, "web")
			must(t, err)
			onNode := func(f *dockerfake.Fake) bool {
				for _, spec := range f.Specs {
					if spec.Labels[tile.LabelTile] == web.ID && spec.Labels[tile.LabelRole] == "replica" {
						return true
					}
				}
				return false
			}
			if onNode(n.ctlFake) || !onNode(n.wFake) {
				t.Fatal("first replica was not created exclusively on the target")
			}
			moves, err := n.st.Moves.ListByEnv(ctx, e.ID)
			must(t, err)
			if len(moves) != 0 {
				t.Fatalf("first deployment recorded %d moves", len(moves))
			}
		})
	}
}
