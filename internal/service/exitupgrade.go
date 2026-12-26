package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/exits"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// An older version used the own line when an exit pointed at nothing. A dead
// exit is now no internet, so the first boot clears what was already dead.

const (
	settingExitsUpgraded = "upgrade.dead_exits"
	alertExitStale       = "alert.exitstale"
	auditExitsCleared    = "node.exits_cleared"
)

// envExit is one env's exit ladder as routing reads it now.
type envExit struct {
	path, node string
	ladder     []string
	own        bool
}

// ladderScope is one place an exit ladder is stored.
type ladderScope struct{ kind, id string }

// walkExits reads every ladder scope and every env on a node that exists.
func walkExits(ctx context.Context, st *store.Store) (scopes []ladderScope, envs []envExit, err error) {
	orgs, err := st.Orgs.List(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, og := range orgs {
		scopes = append(scopes, ladderScope{"org", og.ID})
		stacks, err := st.Stacks.ListByOrg(ctx, og.ID)
		if err != nil {
			return nil, nil, err
		}
		for _, s := range stacks {
			scopes = append(scopes, ladderScope{"stack", s.ID})
			es, err := st.Environments.ListByStack(ctx, s.ID)
			if err != nil {
				return nil, nil, err
			}
			for _, e := range es {
				scopes = append(scopes, ladderScope{"env", e.ID})
				ts, err := st.Tiles.ListByEnv(ctx, e.ID)
				if err != nil {
					return nil, nil, err
				}
				for _, t := range ts {
					scopes = append(scopes, ladderScope{"tile", t.ID})
				}
				n, err := st.Nodes.Get(ctx, e.NodeID)
				if errors.Is(err, errs.ErrNotFound) {
					continue // lost with its node: nothing runs
				}
				if err != nil {
					return nil, nil, err
				}
				ladder, own, err := envExits(ctx, st, e, og.ID, n)
				if err != nil {
					return nil, nil, err
				}
				envs = append(envs, envExit{path: og.Slug + "/" + s.Slug + "/" + e.Slug, node: n.ID, ladder: ladder, own: own})
			}
		}
	}
	return scopes, envs, nil
}

func nodeEnvExits(ctx context.Context, st *store.Store) ([]envExit, error) {
	_, envs, err := walkExits(ctx, st)
	return envs, err
}

// upgradeExits runs clearDeadExits once. One transaction holds the changes, the
// notice and the flag, so a cut boot repeats all of it.
func upgradeExits(ctx context.Context, st *store.Store) error {
	if _, done, err := st.Settings.Get(ctx, settingExitsUpgraded); err != nil || done {
		return err
	}
	return st.Tx(ctx, func(tx store.Tx) error {
		if err := clearDeadExits(ctx, &store.Store{Tables: tx.Tables}); err != nil {
			return err
		}
		return tx.Settings.Set(ctx, settingExitsUpgraded, "1")
	})
}

// clearDeadExits drops a default exit no node answers to, and the rungs that
// name a placement with no node, and says what it cleared.
func clearDeadExits(ctx context.Context, st *store.Store) error {
	scopes, before, err := walkExits(ctx, st)
	if err != nil {
		return err
	}
	var cleared []string
	def, gone, err := defaultExit(ctx, st)
	if err != nil {
		return err
	}
	if gone {
		// A rejoining default is out of reach, not gone: it keeps its exit.
		n, err := st.Nodes.Get(ctx, def)
		if err != nil && !errors.Is(err, errs.ErrNotFound) {
			return err
		}
		gone = !rejoin(n)
	}
	if gone {
		cleared = append(cleared, exitName(ctx, st, def))
		if err := st.Settings.Delete(ctx, settingDefaultExit); err != nil {
			return err
		}
	}
	ns, err := st.Nodes.List(ctx)
	if err != nil {
		return err
	}
	for _, sc := range scopes {
		rs, err := st.ExitLadders.List(ctx, sc.kind, sc.id)
		if err != nil {
			return err
		}
		var keep []string
		for _, r := range rs {
			at, err := placementNode(ctx, st.Placements, r.TargetID)
			if err != nil {
				return err
			}
			// Exits were not enforced on a lone server, so there a rung to a
			// forgotten one goes too. Beside others it already was no internet.
			if at != OwnRung && len(ns) == 1 && at != ns[0].ID {
				at = ""
			}
			if at != "" {
				keep = append(keep, r.TargetID)
				continue
			}
			name := "of a deleted placement"
			if p, err := st.Placements.Get(ctx, r.TargetID); err == nil {
				name = p.Name
			}
			if !slices.Contains(cleared, name) {
				cleared = append(cleared, name)
			}
		}
		if len(keep) < len(rs) {
			if err := st.ExitLadders.Set(ctx, sc.kind, sc.id, keep); err != nil {
				return err
			}
		}
	}
	if len(cleared) == 0 {
		return nil
	}
	_, after, err := walkExits(ctx, st)
	if err != nil {
		return err
	}
	var own []string
	for i, e := range after {
		if e.own && !before[i].own && len(before[i].ladder) == 0 {
			own = append(own, e.path)
		}
	}
	// The notice shows counts; the names go to the security log, which is not cut.
	msg := fmt.Sprintf("Exits set to a gone server: %d.", len(cleared))
	detail := "exits: " + strings.Join(cleared, ", ")
	if len(own) > 0 {
		msg += fmt.Sprintf(" Apps on their own line: %d.", len(own))
		detail += "; own line: " + strings.Join(own, ", ")
	}
	msg += " The security log names them."
	if err := securitylog.New(st.SecurityEvents).Append(ctx, securitylog.Event{
		Action: auditExitsCleared, Detail: detail,
	}); err != nil {
		return err
	}
	b, _ := json.Marshal(problemRow{Severity: SevWarning, Message: msg, Since: time.Now().UTC()})
	return st.Settings.Set(ctx, problemKey(alertExitStale), string(b))
}

// exitProblems keeps exitgone.<env id> for each env with no exit left, and one
// exitgone.default instead of one per env for those on the default exit.
func (o *Orchestrator) exitProblems(ctx context.Context, dead []meshEnvIn) {
	def, gone, err := defaultExit(ctx, o.store)
	if err != nil {
		return
	}
	// The default can also be out of reach without being gone (a node waiting
	// to rejoin): its envs still make the one problem.
	open := map[string]bool{"default": gone}
	for _, e := range dead {
		if e.Source == exits.SourceDefault {
			open["default"] = true
			continue
		}
		open[e.ID] = true
		o.openProblem(ctx, "alert.exitgone."+e.ID, SevWarning,
			o.scopePath(ctx, ScopeEnv, e.ID)+" has no exit left, so it has no internet.")
	}
	if open["default"] {
		o.openProblem(ctx, "alert.exitgone.default", SevWarning,
			fmt.Sprintf("The default exit %s cannot be used, so apps on it have no internet.", exitName(ctx, o.store, def)))
	}
	o.sweep(ctx, "exitgone.", func(rest string) bool { return open[rest] })
}
