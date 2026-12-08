package service

import (
	"context"
	"errors"
	"reflect"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// InternetNoneEnabled is whether "internet: none" is on: the panel shows the
// internet controls only then.
func InternetNoneEnabled() bool { return settings.NoneOn() }

// EnableInternetNoneForTests is for the TestMain of packages that test the
// dormant none code; production never calls it.
func EnableInternetNoneForTests() { settings.SetNoneOn(true) }

// SetInternetNoneForTests flips the switch for one sequential test.
func SetInternetNoneForTests(on bool) { settings.SetNoneOn(on) }

// tileNoInternet is whether t's containers are cut off from the internet:
// its own value over the env, stack, org and server rungs, and open over a
// server or org none only once g (the stack's grant) holds internet:open. A
// PR env holds no grants. A tile on the host network is exempt only once g
// holds network:host (until then its bridged containers are still cut off).
func (o *Orchestrator) tileNoInternet(ctx context.Context, t store.Tile, e store.Environment, g hostgrant.Set) (bool, error) {
	lv, err := o.tileLevels(ctx, t, e)
	if err != nil {
		return false, err
	}
	if e.Type == environment.Ephemeral {
		g = hostgrant.Set{}
	}
	return deploy.NoInternet(t, g, lv...), nil
}

// tileClosed is tileNoInternet for the tile with this id, as the Docker
// router's gate asks it. A tile that is gone has no rule to apply.
func (o *Orchestrator) tileClosed(ctx context.Context, tileID string) (bool, error) {
	t, err := o.tiles.Get(ctx, tileID)
	if errors.Is(err, errs.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	e, err := o.envs.Get(ctx, t.EnvironmentID)
	if err != nil {
		return false, err
	}
	g, err := o.hostgrant.Of(ctx, t.StackID)
	if err != nil {
		return false, err
	}
	return o.tileNoInternet(ctx, t, e, g)
}

// tileLevels are the server, org, stack and env rungs over t.
func (o *Orchestrator) tileLevels(ctx context.Context, t store.Tile, e store.Environment) ([]settings.Settings, error) {
	st, err := o.store.Stacks.Get(ctx, t.StackID)
	if err != nil {
		return nil, err
	}
	return o.deploy.Levels(ctx, st, st.Settings, e.Settings)
}

// checkInternetRung is what a rung's settings write (org, stack or env, as a
// raw blob) must pass for the internet knob: only open, none or empty, and
// only a server admin sets open over a none the server or org rung holds.
// above is the cascade over the rung, server first (levelsAbove); stored the
// rung's blob before this save. The stack file is the way to ask.
func (o *Orchestrator) checkInternetRung(ctx context.Context, above []settings.Settings, stored, blob string) error {
	s, err := settings.Parse(blob)
	if err != nil {
		return nil // a corrupt blob is the setter's own error
	}
	if err := s.CheckInternet(); err != nil {
		return err
	}
	if s.Internet == nil || *s.Internet != settings.InternetOpen {
		return nil
	}
	if old, err := settings.Parse(stored); err == nil && old.Internet != nil && *old.Internet == settings.InternetOpen {
		return nil // already open: saved again
	}
	return o.checkLoosenInternet(ctx, above[:min(len(above), 2)]) // the server and org rungs only
}

// checkTileInternet is the same for a tile's own value on the panel or API
// path: now is the value being saved, was the row's.
func (o *Orchestrator) checkTileInternet(ctx context.Context, t store.Tile, now string) error {
	if settings.NoneRefused(now) {
		return errs.Invalidf("internet", "%s", settings.NoneOff)
	}
	if now != settings.InternetOpen || t.Internet == settings.InternetOpen {
		return nil
	}
	st, err := o.store.Stacks.Get(ctx, t.StackID)
	if err != nil {
		return err
	}
	og, err := o.store.Orgs.Get(ctx, st.OrgID)
	if err != nil {
		return err
	}
	above, err := o.levelsAbove(ctx, og.Settings)
	if err != nil {
		return err
	}
	return o.checkLoosenInternet(ctx, above)
}

// InternetOpenLocked is whether the viewer may not set t to open: the server
// or the org says none and only a server admin lifts a tile out of it.
func (o *Orchestrator) InternetOpenLocked(ctx context.Context, t store.Tile) bool {
	return errors.Is(o.checkTileInternet(ctx, t, settings.InternetOpen), errs.ErrRefused)
}

// checkLoosenInternet refuses a non-admin when the levels (server first) say none.
func (o *Orchestrator) checkLoosenInternet(ctx context.Context, levels []settings.Settings) error {
	if !deploy.PolicyNone(levels...) {
		return nil
	}
	if user, key := store.ActorFrom(ctx); o.adminActor(ctx, user, key) {
		return nil
	}
	return errs.Refusedf("The server or the org cuts tiles off from the internet. Only a server admin can set open; ask in the stack file.")
}

// InternetOnly is internetOnly for the panel's note.
func InternetOnly(was, now string) bool { return internetOnly(was, now) }

// internetOnly is whether two rung blobs differ in the internet knob and in
// nothing else: such a save rewrites the firewall rules and restarts nothing.
func internetOnly(was, now string) bool {
	a, err := settings.Parse(was)
	if err != nil {
		return false
	}
	b, err := settings.Parse(now)
	if err != nil {
		return false
	}
	changed := (a.Internet != nil && *a.Internet != "") != (b.Internet != nil && *b.Internet != "") ||
		(a.Internet != nil && b.Internet != nil && *a.Internet != *b.Internet)
	a.Internet, b.Internet = nil, nil
	return changed && reflect.DeepEqual(a, b)
}

// closedMap is whether each of ts is cut off from the internet now, taken
// before a rung's write so afterRungSave can see which tiles it moved.
func (o *Orchestrator) closedMap(ctx context.Context, ts []store.Tile) (map[string]bool, error) {
	m := make(map[string]bool, len(ts))
	for _, t := range ts {
		c, err := o.tileClosed(ctx, t.ID)
		if err != nil {
			return nil, err
		}
		m[t.ID] = c
	}
	return m, nil
}

// afterRungSave is the end of a rung's settings write. A tile's address is
// fixed when its container is created, so an internet-only change redeploys
// exactly the tiles of ts whose effective value moved (before is closedMap
// from before the write); any other change runs redeploy.
func (o *Orchestrator) afterRungSave(ctx context.Context, was, now string, ts []store.Tile, before map[string]bool, redeploy func() error) error {
	if !internetOnly(was, now) {
		return redeploy()
	}
	var moved []store.Tile
	for _, t := range ts {
		c, err := o.tileClosed(ctx, t.ID)
		if err != nil {
			return err
		}
		if c != before[t.ID] {
			moved = append(moved, t)
		}
	}
	o.rerouteVIPsAsync(ctx)
	return o.redeployRunning(ctx, moved)
}

// opensInternet is whether a rung save sets internet to open where it was not:
// a server admin doing it grants the tiles it opens.
func opensInternet(was, now string) bool {
	b, err := settings.Parse(now)
	if err != nil || b.Internet == nil || *b.Internet != settings.InternetOpen {
		return false
	}
	a, err := settings.Parse(was)
	return err != nil || a.Internet == nil || *a.Internet != settings.InternetOpen
}
