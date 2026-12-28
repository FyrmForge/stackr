package deploy_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// nodeGone is a node that was not reached.
type nodeGone struct{}

func (nodeGone) Error() string         { return "w1 does not answer" }
func (nodeGone) NodeUnreachable() bool { return true }

// twoNodes is the fake daemon whose list on node (w1 unless set) fails with err.
type twoNodes struct {
	*dockerfake.Fake
	node  string
	err   error
	asked int // lists on it that failed
}

func (d *twoNodes) List(ctx context.Context, labels map[string]string) ([]docker.Container, error) {
	if n, _ := docker.NodeFrom(ctx); n == d.node && d.err != nil {
		d.asked++
		return nil, d.err
	}
	return d.Fake.List(ctx, labels)
}

// offlineWorld is setup with tile api on worker w1 and tile web on the
// controller, one domain each.
func offlineWorld(t *testing.T) (*world, *twoNodes, store.Tile) {
	w := setup(t)
	d := &twoNodes{Fake: w.fake, node: "w1"}
	env := w.env
	env.ID, env.Name, env.Slug, env.Network = uuid.NewString(), "edge", "edge", "n2"
	must(t, w.st.Environments.Create(ctx, env))
	w.f.Tiles = tile.New(w.st.Tiles, d, vipStub{})
	w.f.Tiles.Node = func(_ context.Context, id string) (string, error) {
		if id == w.env.ID {
			return "w1", nil
		}
		return "ctl", nil
	}
	web, err := w.f.Tiles.Create(ctx, store.Tile{
		StackID: w.tile.StackID, EnvironmentID: env.ID, Name: "web", Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80,
	})
	must(t, err)
	w.fake.Containers[0].State, w.fake.Containers[0].Name = "running", "api-old"
	w.fake.Containers = append(w.fake.Containers, docker.Container{
		ID: "w", Name: "web-1", State: "running",
		Labels: map[string]string{tile.LabelTile: web.ID, tile.LabelRole: "replica"},
	})
	for host, id := range map[string]string{"api.example.com": w.tile.ID, "web.example.com": web.ID} {
		must(t, w.st.Domains.Create(ctx, store.Domain{ID: uuid.NewString(), TileID: id, Host: host, ContainerPort: 80, CreatedAt: time.Now()}))
	}
	return w, d, web
}

// build is every node's config as one string.
func build(t *testing.T, w *world) (string, error) {
	t.Helper()
	cfgs, err := w.f.ProxyConfigs(ctx, domain.Install{AdminListen: "127.0.0.1:2019", TLSOff: true}, nil,
		func(id string) (string, string, string, string) {
			if id == w.tile.ID {
				return "", "w1", "10.9.0.5", "10.9.0.5"
			}
			return "", "ctl", "", ""
		})
	if cfgs == nil {
		return "", err
	}
	b, merr := json.Marshal(cfgs)
	must(t, merr)
	return string(b), nil
}

func TestRouteOfflineWorkerIsBuiltAnyway(t *testing.T) {
	w, d, _ := offlineWorld(t)
	d.err = nodeGone{}
	cfg, err := build(t, w)
	must(t, err)
	// Never listed: the 503 page, and the other tile is routed as ever.
	if !strings.Contains(cfg, "no running replica") || !strings.Contains(cfg, "web-1:80") || strings.Contains(cfg, "10.9.0.5") {
		t.Fatalf("no memory: %s", cfg)
	}
	d.err = nil
	_, err = build(t, w)
	must(t, err)
	d.err = nodeGone{}
	cfg, err = build(t, w)
	must(t, err)
	if !strings.Contains(cfg, "10.9.0.5:80") || strings.Contains(cfg, "api-old") || strings.Contains(cfg, "no running replica") {
		t.Fatalf("remembered: %s", cfg)
	}
}

// A second tile on the dead node does not ask it again.
func TestRouteOfflineWorkerAskedOnce(t *testing.T) {
	w, d, _ := offlineWorld(t)
	two, err := w.f.Tiles.Create(ctx, store.Tile{
		StackID: w.tile.StackID, EnvironmentID: w.env.ID, Name: "two", Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80,
	})
	must(t, err)
	must(t, w.st.Domains.Create(ctx, store.Domain{ID: uuid.NewString(), TileID: two.ID, Host: "two.example.com", ContainerPort: 80, CreatedAt: time.Now()}))
	d.err = nodeGone{}
	_, err = build(t, w)
	must(t, err)
	if d.asked != 1 {
		t.Fatalf("asked the dead node %d times", d.asked)
	}
}

// Only the controller's own tiles, and errors that are the node's answer, fail
// the build as before.
func TestRouteListingErrorStillFails(t *testing.T) {
	w, d, _ := offlineWorld(t)
	d.err = errors.New("500 from the daemon")
	if cfg, err := build(t, w); err == nil {
		t.Fatalf("built: %s", cfg)
	}
}

// The deployed tile is never served from memory: the build goes through, the
// deploy fails and the old replica stays.
func TestRouteOfflineDeployedTileKeepsOld(t *testing.T) {
	w, d, _ := offlineWorld(t)
	_, err := build(t, w) // there is a memory to be tempted by
	must(t, err)
	w.f.Sync = func(context.Context) error {
		d.err = nodeGone{}
		_, err := build(t, w)
		return err
	}
	if _, err := w.f.Run(ctx, w.tile, "nginx@sha256:aa", io.Discard, nil); err == nil {
		t.Fatal("want the deploy to fail")
	}
	if c := w.fake.Calls(); at(c, "StopRemove", "old") >= 0 || at(c, "Stop", "old") >= 0 {
		t.Errorf("old replica touched: %v", c)
	}
}

// A controller tile whose listing fails still fails the build.
func TestRouteControllerListingFails(t *testing.T) {
	w, d, _ := offlineWorld(t)
	d.node, d.err = "ctl", errors.New("500 from the daemon")
	if cfg, err := build(t, w); err == nil {
		t.Fatalf("built: %s", cfg)
	}
}

// A build from memory is no error, and is repeated until every listing is
// fresh.
func TestSyncOfflineWorkerBuildsAgain(t *testing.T) {
	w, d, _ := offlineWorld(t)
	d.err = nodeGone{}
	builds := 0
	s := &domain.Syncer{
		BuildAll: func(ctx context.Context) (map[string]json.RawMessage, error) {
			builds++
			return w.f.ProxyConfigs(ctx, domain.Install{AdminListen: "127.0.0.1:2019", TLSOff: true}, nil, nil)
		},
		PushNode: func(context.Context, string, json.RawMessage) error { return nil },
	}
	must(t, s.Sync(ctx))
	must(t, s.Retry(ctx))
	if builds != 2 {
		t.Fatalf("builds = %d, want a retry while w1 is away", builds)
	}
	d.err = nil
	must(t, s.Retry(ctx))
	must(t, s.Retry(ctx))
	if builds != 3 {
		t.Fatalf("builds = %d, want none once fresh", builds)
	}
}
