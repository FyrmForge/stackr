package service

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/slug"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type EnvSpec = environment.Spec

// Envs is the stack's environments; Ladder only the promote rungs, in order.
func (o *Orchestrator) Envs(ctx context.Context, stackID string) ([]Environment, error) {
	return o.envs.List(ctx, stackID)
}

func (o *Orchestrator) Ladder(ctx context.Context, stackID string) ([]Environment, error) {
	return o.envs.Ladder(ctx, stackID)
}

// EnvHues is the hue each env of a list (Envs' order) is drawn in, by id:
// its stored colour, else v0's default for its slug or place.
func EnvHues(envs []Environment) map[string]string {
	return environment.Hues(envs)
}

// JoinsLockedTier refuses a name whose slug is a locked tier of the stack's
// org unless the caller holds tier.write. Every surface that creates or
// renames a static env calls it first; cur is the env's slug on a rename
// (staying in its tier is no join), "" on a create.
func (o *Orchestrator) JoinsLockedTier(ctx context.Context, by *Principal, stackID, name, cur string) error {
	sl := slug.Make(strings.TrimSpace(name))
	if sl == "" || sl == cur {
		return nil
	}
	st, err := o.stacks.Get(ctx, stackID)
	if err != nil {
		return err
	}
	t, in, err := o.tiers.Of(ctx, st.OrgID, sl)
	if err != nil || !in || !t.Locked {
		return err
	}
	if by == nil || authz.Can(by.Access, "tier.write", authz.Resource{OrgID: st.OrgID, StackID: stackID}) != nil {
		return errs.Refusedf("%s is a locked tier; an org owner adds envs to it", sl)
	}
	return nil
}

func (o *Orchestrator) CreateEnv(ctx context.Context, stackID, name string, s EnvSpec) (Environment, error) {
	var err error
	if s.DefaultBranch, err = o.EnvDefaultBranch(ctx, stackID); err != nil {
		return Environment{}, err
	}
	// the placement the ladder gives (tier pins included); one named by the
	// caller is the env's own pin
	pin := s.PlacementID != "" && s.Type == environment.Static
	if s.PlacementID == "" && s.NodeID == "" && s.Type == environment.Static {
		p, err := o.resolvePlacement(ctx, envLike{StackID: stackID, Slug: slug.Make(strings.TrimSpace(name)), Type: s.Type})
		if err != nil {
			return Environment{}, err
		}
		s.PlacementID = p.ID
	}
	e, err := o.envs.Create(ctx, stackID, name, s)
	if err != nil {
		return e, err
	}
	if pin {
		err = o.store.Tx(ctx, func(tx store.Tx) error { return o.setEnvPin(ctx, tx, e.ID, &s.PlacementID) })
		e.PinPlacementID = &s.PlacementID
	}
	o.kickMesh()
	return e, err
}

// EnvDefaultBranch is what a new branch env builds when given no branch:
// the stack file's branch, else main.
func (o *Orchestrator) EnvDefaultBranch(ctx context.Context, stackID string) (string, error) {
	st, err := o.stacks.Get(ctx, stackID)
	return cmp.Or(st.ConfigBranch, "main"), err
}

// RenameEnv moves name and slug, the auto domains under the env, and every
// slice target, allow entry and env pair that names it (carrySlug). warn
// names the references a stack file holds, which only the file can change.
// A rename that moves the env to another placement (it joins or leaves a
// pinned tier) or flips addresses between public and private is refused with
// *ConfirmNeeded; RenameEnvMove confirms it with the code.
func (o *Orchestrator) RenameEnv(ctx context.Context, id, name string) (e Environment, warn []string, err error) {
	e, warn, _, err = o.RenameEnvMove(ctx, nil, id, name, "")
	return e, warn, err
}

// RenameEnvMove is RenameEnv that, when confirm is the code of the refusal,
// moves the env to the placement its new slug resolves to instead of refusing.
func (o *Orchestrator) RenameEnvMove(ctx context.Context, by *Principal, id, name, confirm string) (e Environment, warn []string, jobs []Job, err error) {
	unlock := o.lockIngress()
	defer unlock()
	var pp pinChange
	var flips []IngressFlip
	var moves []autoMove         // the generated rows the new slug moves: they go in the rename's transaction
	var approved map[string]bool // what the guard named and got a yes for; a type that cannot ask has none
	if cur, err := o.envs.Get(ctx, id); err != nil {
		return cur, nil, nil, err
	} else if sl := slug.Make(strings.TrimSpace(name)); cur.Type == environment.Static && sl != "" && sl != cur.Slug {
		_, og, err := o.chain(ctx, ScopeEnv, id)
		if err != nil {
			return cur, nil, nil, err
		}
		if pp, err = o.planChange(ctx, og, scopeChange{Kind: ScopeEnv, ID: id, Rename: sl}, nil, true); err != nil {
			return cur, nil, nil, err
		}
		// the env takes the ingress default of its new slug's tier, and its
		// generated hosts move to the names the slug gives them
		c := hostChange{OrgID: og.ID, Envs: map[string]string{id: sl}}
		if moves, err = o.autoMoves(ctx, id, sl); err != nil {
			return cur, nil, nil, err
		}
		for _, m := range moves {
			c.Rows = append(c.Rows, hostRow{ID: m.row.ID, Host: m.host, Explicit: m.row.TileIngress})
		}
		if flips, err = o.guardDefaults(ctx, c, by, pp, confirm); err != nil {
			return cur, nil, nil, err
		}
		approved = map[string]bool{}
		for _, f := range flips {
			approved[canonHost(f.Host)] = true
		}
	} else if sl := slug.Make(strings.TrimSpace(name)); sl != "" && sl != cur.Slug {
		// no ask for this type, but the generated hosts must be free before the slug commits
		if _, err := o.autoHostRows(ctx, id, sl); err != nil {
			return cur, nil, nil, err
		}
	}
	// [old] and [new] refs from other envs, and its own view if it joins or
	// leaves a tier
	sc := ParamScope{Kind: "env", ID: id}
	var was Tier
	var old []Tile
	wild := map[string]bool{} // asked before the transaction
	for _, m := range moves {
		wild[m.host] = o.dns01(ctx, m.host)
	}
	e, err = o.onEnv(ctx, id, func(e Environment) (Environment, error) {
		var err error
		if was, _, err = o.envTier(ctx, e); err != nil {
			return e, err
		}
		if old, err = o.readersOf(ctx, sc, true); err != nil {
			return e, err
		}
		st, err := o.stacks.Get(ctx, e.StackID)
		if err != nil {
			return e, err
		}
		og, err := o.orgs.Get(ctx, st.OrgID)
		if err != nil {
			return e, err
		}
		out := e
		warn, err = o.renameCarrying(ctx, og.ID, 2, []string{og.Slug, st.Slug}, e.Slug, func(tx store.Tx) (string, error) {
			var err error
			if len(pp.first) != 0 {
				e, err = tx.Environments.Get(ctx, e.ID)
				if err != nil {
					return out.Slug, err
				}
			}
			out, err = environment.New(tx.Environments, nil).Rename(ctx, e, name)
			if err != nil {
				return out.Slug, err
			}
			if err := enqueueFlips(ctx, tx, flips); err != nil {
				return out.Slug, err
			}
			// the rename and the generated hosts it moves land together or not at all:
			// the old name is never left under the new tier's default
			doms := o.txDomains(tx)
			for _, m := range moves {
				s, err := specOf(m.row)
				if err != nil {
					return out.Slug, err
				}
				s.Host, s.ResourceID = m.host, &m.resID
				if _, err := doms.Update(ctx, m.row, s, wild[m.host]); err != nil {
					return out.Slug, err
				}
			}
			return out.Slug, nil
		}, pp.first...)
		return out, err
	})
	unlock()
	if err != nil {
		return e, nil, nil, err
	}
	// the rows are in: their redirects and the proxy follow first, so a failed
	// node move below leaves no redirect on the old host
	for _, m := range moves {
		if err := o.repointRedirects(ctx, m.row.Host, m.host); err != nil {
			return e, warn, jobs, err
		}
	}
	if len(moves) > 0 {
		if err := o.sync.Sync(ctx); err != nil {
			return e, warn, jobs, err
		}
	}
	if jobs, err = o.runMoves(ctx, by, pp); err == nil {
		err = o.followPin(ctx, pp)
	}
	if err != nil {
		return e, warn, jobs, err
	}
	ts, err := o.tiles.List(ctx, id)
	if err != nil {
		return e, warn, jobs, err
	}
	held, err := o.refreshAutoHostsGuarded(ctx, ts, approved)
	warn = append(warn, held...)
	if err != nil {
		return e, warn, jobs, err
	}
	now, err := o.readersOf(ctx, sc, true)
	if err != nil {
		return e, warn, jobs, err
	}
	if t, _, err := o.envTier(ctx, e); err != nil {
		return e, warn, jobs, err
	} else if t.ID != was.ID { // joined, left or moved between tiers
		now = append(now, ts...)
	}
	o.resyncAllows(ctx, sc)
	return e, warn, jobs, o.redeployUnion(ctx, old, now)
}

// SetEnvFrom sets where the env's releases come from: a branch (auto or
// not) or promotion from the rung below.
func (o *Orchestrator) SetEnvFrom(ctx context.Context, id, kind, branch string, auto bool) (Environment, error) {
	return o.onEnv(ctx, id, func(e Environment) (Environment, error) {
		was := e.FromBranch
		e, err := o.envs.SetFrom(ctx, e, kind, branch, auto)
		if err != nil || e.FromKind != environment.FromBranch || e.FromBranch == was {
			return e, err
		}
		// its building tiles follow, or no push would build them again
		ts, err := o.tiles.List(ctx, e.ID)
		if err != nil {
			return e, err
		}
		for _, t := range ts {
			if !tile.Builds(t) || t.GitBranch == e.FromBranch {
				continue
			}
			cur := t
			cur.GitBranch = e.FromBranch
			if _, _, err := o.tiles.Update(ctx, t, cur); err != nil {
				return e, err
			}
		}
		return e, nil
	})
}

func (o *Orchestrator) SetEnvColor(ctx context.Context, id, color string) (Environment, error) {
	return o.onEnv(ctx, id, func(e Environment) (Environment, error) { return o.envs.SetColor(ctx, e, color) })
}

// SetEnvSettings writes the env's settings blob and redeploys its running
// tiles (B34).
func (o *Orchestrator) SetEnvSettings(ctx context.Context, id, blob string) (Environment, error) {
	var was string
	var before map[string]bool
	ts, err := o.tiles.List(ctx, id)
	if err != nil {
		return Environment{}, err
	}
	if before, err = o.closedMap(ctx, ts); err != nil {
		return Environment{}, err
	}
	e, err := o.onEnv(ctx, id, func(e Environment) (Environment, error) {
		was = e.Settings
		st, err := o.stacks.Get(ctx, e.StackID)
		if err != nil {
			return e, err
		}
		og, err := o.orgs.Get(ctx, st.OrgID)
		if err != nil {
			return e, err
		}
		above, err := o.levelsAbove(ctx, og.Settings, st.Settings)
		if err != nil {
			return e, err
		}
		if err := errors.Join(o.checkBlobLimits(ctx, blob), checkProtect(above, e.Settings, blob),
			o.checkInternetRung(ctx, above, e.Settings, blob)); err != nil {
			return e, err
		}
		if setsNone(e.Settings, blob) {
			if err := o.checkClosable(ctx, ts); err != nil {
				return e, err
			}
		}
		return o.envs.SetSettings(ctx, e, blob)
	})
	if err != nil {
		return e, err
	}
	if opensInternet(was, blob) {
		if err := o.grantWidened(ctx, hostgrant.InternetOpen, ts...); err != nil {
			return e, err
		}
	}
	return e, o.afterRungSave(ctx, was, blob, ts, before, func() error { return o.redeployRunning(ctx, ts) })
}

// CanBeBottom: e may be the ladder's bottom rung, which builds from a
// branch; a promote env has nothing below it to promote from.
func CanBeBottom(e Environment) bool { return e.FromKind != environment.FromPromote }

// ReorderEnvs sets the ladder order, bottom rung first.
func (o *Orchestrator) ReorderEnvs(ctx context.Context, stackID string, ids []string) error {
	return o.envs.Reorder(ctx, stackID, ids)
}

// DeleteEnv refuses while the env has tiles.
func (o *Orchestrator) DeleteEnv(ctx context.Context, id string) error {
	e, err := o.envs.Get(ctx, id)
	if err != nil {
		return err
	}
	stack, err := o.store.Stacks.Get(ctx, e.StackID)
	if err != nil {
		return err
	}
	if err := o.jobs.WithUnpaused(ctx, job.ClaimSet(job.Environment(stack.OrgID, stack.ID, id)), func() error {
		ts, err := o.tiles.List(ctx, id)
		if err != nil {
			return err
		}
		return o.envs.Delete(ctx, e, len(ts))
	}); err != nil {
		return err
	}
	if err := o.expediteMoveArchiveExpiry(ctx, id); err != nil {
		slog.Warn("could not queue temporary move archive cleanup", "environment", id, "error", err)
	}
	o.cancelWaitingFor(ctx, "env:"+id)
	o.kickMesh()
	return o.noted(ctx, nil, securitylog.EnvDelete, "environment", id, "slug="+e.Slug)
}

func (o *Orchestrator) onEnv(
	ctx context.Context,
	id string,
	f func(Environment) (Environment, error),
) (Environment, error) {
	e, err := o.envs.Get(ctx, id)
	if err != nil {
		return e, err
	}
	return f(e)
}
