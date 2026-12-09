// Package tile owns tiles: the row and its containers (replicas and the
// pause container that holds the tile's VIP). Create, update, rename and
// delete with their refusals (tile-crud, tilelifecycle extracts); one
// whitelist of what each kind may carry (B26, check.go); which keys moved
// and what that earns (diff.go); the containers, the system guard and the
// health gate (world.go). A leaf runs a spec, never builds one.
package tile

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/slug"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type Leaf struct {
	tiles  store.TileStore
	docker Docker
	vip    VIP
	// Gate is the health gate's timing; tests shorten it.
	Gate Gate
	// RunPoll is how often a run's stats are read; 0 = 2 s. Tests shorten it.
	RunPoll time.Duration
	// Early, when set, is told when a replica or run container is up (on) and
	// when it is gone or failed its gate (!on), so the tile's lan rules can
	// exist before the replica is routed.
	Early func(ctx context.Context, t store.Tile, id string, on bool) error
	// Rules, when set, rebuilds the firewall rules of the node in ctx. It runs
	// before every start of a tile with server ports and a port source list,
	// so the list holds from the first packet; a failure aborts the start.
	Rules func(ctx context.Context) error
	// Node, when set, is the node an env runs on ("" = the controller): every
	// Docker call the leaf makes for a tile goes to its env's node.
	Node func(ctx context.Context, envID string) (nodeID string, err error)
	// Reroute, when set, says where tile t's replicas really run when that is
	// not its env's node: an operated instance whose primary was failed over.
	// Replicas, Stream, Mounts and the container verbs follow it; deploys
	// never do.
	Reroute func(ctx context.Context, t store.Tile) (nodeID string, ok bool)
	// Ship, when set, gets each line of a run as RunOnce copies it into the
	// run's log (the raw "O <time> text" line), with the run's id and
	// container name; ctx carries the node the run is on.
	Ship func(ctx context.Context, t store.Tile, runID, container, line string)
	// Pin, when set, is the address a new pause container is pinned to on
	// network ("" = Docker picks): a pinned VIP survives restarts and reboots.
	Pin func(ctx context.Context, t store.Tile, network string) string
	// Ledger, when set, keeps the pauses a backup makes across a restart.
	Ledger Ledger
}

// atOf is at for tile t's replicas: where Reroute says they run (an operated
// instance whose primary was failed over to another node), else t's env's.
func (l *Leaf) atOf(ctx context.Context, t store.Tile) (context.Context, error) {
	if l.Reroute != nil {
		if id, ok := l.Reroute(ctx, t); ok {
			return docker.WithNode(ctx, id), nil
		}
	}
	return l.at(ctx, t.EnvironmentID)
}

// at is ctx for Docker calls on the node of envID.
func (l *Leaf) at(ctx context.Context, envID string) (context.Context, error) {
	if l.Node == nil {
		return ctx, nil
	}
	id, err := l.Node(ctx, envID)
	if err != nil {
		return ctx, err
	}
	return docker.WithNode(ctx, id), nil
}

// atTile is at for the container id of tile tileID: where the tile's replicas
// run (Reroute), but a container that is not there (an operated instance's
// pooler stays on its env's node) is on the env's node. "" (the admin's
// containers screen) leaves ctx as the caller made it.
func (l *Leaf) atTile(ctx context.Context, tileID, id string) (context.Context, error) {
	if tileID == "" || l.Node == nil {
		return ctx, nil
	}
	t, err := l.tiles.Get(ctx, tileID)
	if err != nil {
		return ctx, err
	}
	rctx, err := l.atOf(ctx, t)
	if err != nil || l.Reroute == nil {
		return rctx, err
	}
	if _, ok := l.Reroute(ctx, t); ok {
		if _, ferr := l.find(rctx, tileID, id); ferr != nil {
			return l.at(ctx, t.EnvironmentID)
		}
	}
	return rctx, nil
}

// earlyWarn is early for the callers that go on whatever it says: a failure is
// logged, never silent.
func (l *Leaf) earlyWarn(ctx context.Context, t store.Tile, id string, on bool) {
	if err := l.early(ctx, t, id, on); err != nil {
		slog.Warn("early rules not applied", "tile", t.Slug, "container", id, "on", on, "err", err)
	}
}

func (l *Leaf) early(ctx context.Context, t store.Tile, id string, on bool) error {
	if l.Early != nil {
		return l.Early(ctx, t, id, on)
	}
	return nil
}

func New(tiles store.TileStore, d Docker, v VIP) *Leaf {
	return &Leaf{
		tiles:  tiles,
		docker: d,
		vip:    v,
		Gate:   DefaultGate,
	}
}

func (l *Leaf) Get(ctx context.Context, id string) (store.Tile, error) { return l.tiles.Get(ctx, id) }

func (l *Leaf) GetBySlug(ctx context.Context, envID, slug string) (store.Tile, error) {
	return l.tiles.GetBySlug(ctx, envID, slug)
}

func (l *Leaf) List(ctx context.Context, envID string) ([]store.Tile, error) {
	return l.tiles.ListByEnv(ctx, envID)
}

func (l *Leaf) ListByStack(ctx context.Context, stackID string) ([]store.Tile, error) {
	return l.tiles.ListByStack(ctx, stackID)
}

func (l *Leaf) ListByKind(ctx context.Context, kind string) ([]store.Tile, error) {
	return l.tiles.ListByKind(ctx, kind)
}

// Create is name → defaults → validate → write. A caller may supply the slug
// (the stack file's key); otherwise it comes from the name.
func (l *Leaf) Create(ctx context.Context, t store.Tile) (store.Tile, error) {
	t.Name = strings.TrimSpace(t.Name)
	if t.Name == "" {
		return t, errs.Invalidf("name", "a tile needs a name")
	}
	if t.Slug == "" {
		t.Slug = slug.Make(t.Name)
	}
	if err := l.checkSlug(ctx, t); err != nil {
		return t, err
	}
	now := time.Now().UTC()
	t.ID, t.CreatedAt, t.UpdatedAt = uuid.NewString(), now, now
	if err := Validate(&t); err != nil {
		return t, err
	}
	return t, l.tiles.Create(ctx, t)
}

// checkSlug: derivable, not reserved, free in this environment (not the
// stack, not the org: the slug is the tile's DNS alias on the env network).
func (l *Leaf) checkSlug(ctx context.Context, t store.Tile) error {
	switch {
	case t.Slug == "":
		return errs.Invalidf("name", "Give it a name with at least one letter or digit.")
	case !slug.Valid(t.Slug):
		return errs.Invalidf("name", "Use lower-case letters, digits and single hyphens in the name.")
	case slug.Reserved(t.Slug):
		return errs.Invalidf("name", "%s is reserved for variable references. Pick another name.", t.Slug)
	}
	holder, err := l.tiles.GetBySlug(ctx, t.EnvironmentID, t.Slug)
	if err == nil && holder.ID != t.ID {
		return errs.Invalidf("name", "Another tile in this environment is already called %s.", holder.Name)
	}
	if err != nil && !errors.Is(err, errs.ErrNotFound) {
		return err
	}
	return nil
}

// Update takes the whole edited row, not a patch, and returns what the write
// earns. Identity (id, stack, env, slug, created_at) is taken from old: only
// Rename moves a slug. extra names changes that are not columns on this row
// ("domain +api.example.com"), so a caller that moved them earns their
// effects too.
func (l *Leaf) Update(ctx context.Context, old, cur store.Tile, extra ...string) (store.Tile, []Effect, error) {
	cur.ID = old.ID
	cur.StackID = old.StackID
	cur.EnvironmentID = old.EnvironmentID
	cur.Slug = old.Slug
	cur.CreatedAt = old.CreatedAt
	cur.Name = strings.TrimSpace(cur.Name)
	if cur.Name == "" {
		return old, nil, errs.Invalidf("name", "a tile needs a name")
	}
	if err := Validate(&cur); err != nil {
		return old, nil, err
	}
	c := Diff(old, cur)
	for _, k := range extra {
		c[k] = true
	}
	if !c.Any() && cur.Name == old.Name {
		return old, nil, nil
	}
	cur.UpdatedAt = time.Now().UTC()
	return cur, Effects(cur.Kind, c), l.tiles.Update(ctx, cur)
}

// Rename moves name and slug together. Unlike Create it has no "needs a
// name" refusal; an empty name fails on the empty slug (pinned divergence).
// The flow tears the containers down first (their alias is the slug) and
// rewrites the route after; Rename itself does not redeploy.
func (l *Leaf) Rename(ctx context.Context, t store.Tile, name string) (store.Tile, error) {
	t.Name = strings.TrimSpace(name)
	t.Slug = slug.Make(t.Name)
	if err := l.checkSlug(ctx, t); err != nil {
		return t, err
	}
	t.UpdatedAt = time.Now().UTC()
	return t, l.tiles.Update(ctx, t)
}

// Delete removes the row. Containers go first (Teardown), routes and
// provisions are the flow's.
// ponytail: the "detach the volume first" refusal needs the volumes table,
// so it lives in leaf/volume (task 8), not here.
func (l *Leaf) Delete(ctx context.Context, id string) error { return l.tiles.Delete(ctx, id) }

// SetImageRef writes the tile's image_ref and no other column, so a job that
// owns the image (the extensions change and its put-back) never writes a
// whole row from an earlier read. It raises no effects: the caller redeploys.
func (l *Leaf) SetImageRef(ctx context.Context, id, ref string) error {
	return l.tiles.SetImageRef(ctx, id, ref)
}
