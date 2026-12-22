package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/planfile"
)

// guard.go is the one place that stops a change from opening a private
// address, or moving an env, that nobody was shown. Every road that writes an
// ingress default, a row's ingress, an env slug or a pin calls guard right
// before it writes; the plans of the screens and files call it to show.

// ConfirmNeeded refuses a change that flips addresses between public and
// private or moves envs, until the caller sends Code back: a fingerprint of
// exactly this list. A list that changed since is refused again with its own.
type ConfirmNeeded struct {
	Flips []IngressFlip       // private to public first
	Moves []PlacementMovePlan // envs that change node
	Code  string
}

func (e *ConfirmNeeded) Error() string {
	var parts []string
	for _, f := range e.Flips {
		if f.ToPrivate {
			parts = append(parts, f.Host+" becomes private")
		} else {
			parts = append(parts, f.Host+" becomes public")
		}
	}
	for _, m := range e.Moves {
		parts = append(parts, m.Placement+" moves")
	}
	return strings.Join(parts, ", ") + ". Confirm to continue."
}

// confirmCode is the short fingerprint of a set of flips and moves: sorted
// (host, from, to) and (env, from, to) lines, so the order never matters.
func confirmCode(flips []IngressFlip, plans []PlacementMovePlan) string {
	var lines []string
	for _, f := range flips {
		lines = append(lines, fmt.Sprintf("flip|%s|%s|%s", canonHost(f.Host), f.From, f.To))
	}
	for _, p := range plans {
		if p.Review != "" {
			lines = append(lines, p.Review+"|"+p.revision)
		}
		if len(p.Envs) == 0 {
			lines = append(lines, fmt.Sprintf("move|%s|%s|%s", p.Placement, p.From, p.To))
		}
		for _, e := range p.Envs {
			lines = append(lines, fmt.Sprintf("move|%s|%s|%s", e.Path, p.From, p.To))
		}
	}
	slices.Sort(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])[:8]
}

// sortFlips puts the private to public flips first, then by host.
func sortFlips(fs []IngressFlip) {
	slices.SortFunc(fs, func(a, b IngressFlip) int {
		if a.ToPrivate != b.ToPrivate {
			if a.ToPrivate {
				return 1
			}
			return -1
		}
		return strings.Compare(a.Host, b.Host)
	})
}

type trustedKey struct{}

// approval is what the person was shown: the hosts a plan opens and the envs
// it moves, as the plan's changes carry them (Change.Opens, Change.Moves).
// Words in the impact lines count for nothing.
type approval struct {
	opens, moves map[string]bool
}

// trustedApply marks ctx as an apply of a plan the owner approved: the caller
// has compared the plan with the approved one, so guard does not ask again,
// but a step of it may open only a host, and move only an env, that the plan's
// changes carry. A plan with none opens and moves nothing. Never set it from
// a request.
func trustedApply(ctx context.Context, p planfile.Plan) context.Context {
	a := approval{opens: map[string]bool{}, moves: map[string]bool{}}
	for _, c := range p.Changes {
		for _, h := range strings.Fields(c.Opens) {
			a.opens[canonHost(h)] = true
		}
		for _, m := range strings.Fields(c.Moves) {
			a.moves[strings.ToLower(m)] = true
		}
	}
	return context.WithValue(ctx, trustedKey{}, a)
}

// holds says whether a trusted apply may do what c, a refusal's list, names:
// every host it opens and every env it moves was in the approved lines.
func (a approval) holds(e *ConfirmNeeded) error {
	for _, f := range e.Flips {
		if !f.ToPrivate && !a.opens[canonHost(f.Host)] {
			return errs.Conflictf("%s would become public; it changed since the plan. Plan again.", f.Host)
		}
	}
	for _, m := range e.Moves {
		for _, env := range m.Envs {
			if !a.moves[strings.ToLower(env.Path)] {
				return errs.Conflictf("%s would move; it changed since the plan. Plan again.", env.Path)
			}
		}
		if len(m.Envs) == 0 && !a.moves[strings.ToLower(m.Placement)] {
			return errs.Conflictf("%s would move; it changed since the plan. Plan again.", m.Placement)
		}
	}
	return nil
}

// empty: c changes nothing a host's ingress reads.
func (c hostChange) empty() bool {
	return len(c.Tiers) == 0 && c.PR == nil && len(c.Envs) == 0 && len(c.Rows) == 0 && len(c.Zones) == 0 && len(c.ZoneEdit) == 0 && len(c.ZoneGone) == 0 && len(c.Cleared) == 0
}

// guard works out everything c (addresses) and pp (envs that move) do, and
// refuses with *ConfirmNeeded unless confirm is the code of exactly that
// set. It returns the flips for enqueueFlips in the tx of the change.
// Nothing is written.
func (o *Orchestrator) guard(ctx context.Context, c hostChange, pp pinChange, confirm string) ([]IngressFlip, error) {
	var flips []IngressFlip
	approved, trusted := ctx.Value(trustedKey{}).(approval)
	if !c.empty() {
		// an approved file was checked as one end state; the steps in between may disagree
		if err := o.checkHostConflicts(ctx, c); err != nil && !trusted {
			return nil, err
		}
		var err error
		if flips, err = o.planFlips(ctx, c); err != nil {
			return nil, err
		}
	}
	sortFlips(flips)
	// the address a person edits by hand going private is what they asked for
	asks := slices.ContainsFunc(flips, func(f IngressFlip) bool { return !f.ToPrivate || c.Quiet == "" || canonHost(f.Host) != c.Quiet })
	if !asks && !pmAsks(pp.plans) {
		o.passed()
		return flips, nil
	}
	code := confirmCode(flips, pp.plans)
	ask := &ConfirmNeeded{Flips: flips, Moves: pp.plans, Code: code}
	if trusted {
		if err := approved.holds(ask); err != nil {
			return nil, err
		}
	} else if confirm != code {
		return nil, ask
	}
	o.passed()
	return flips, nil
}

// touches says whether a host the change could not resolve is one it may
// change: its org is the change's, or it is not known, or the change has no
// org (server wide), or a row edit names it.
func (c hostChange) touches(host, org string) bool {
	if c.OrgID == "" || org == "" || org == c.OrgID {
		return true
	}
	return slices.ContainsFunc(c.Rows, func(r hostRow) bool { return canonHost(r.Host) == host })
}

var errNoCheck = errs.Conflictf("Some addresses could not be checked. Try again once their connections are healthy.")

// Lines is one line per site and env the change touches, private to public
// first: what a person is shown before the one yes.
func (e *ConfirmNeeded) Lines() []string {
	var out []string
	for _, toPrivate := range []bool{false, true} {
		for _, f := range e.Flips {
			if f.ToPrivate != toPrivate {
				continue
			}
			if toPrivate {
				out = append(out, f.Host+" becomes private")
			} else {
				out = append(out, f.Host+" becomes public")
			}
		}
	}
	for _, m := range e.Moves {
		for _, env := range m.Envs {
			out = append(out, env.Path+" moves from "+m.From+" to "+m.To)
		}
		if len(m.Envs) == 0 {
			out = append(out, m.Placement+" moves from "+m.From+" to "+m.To)
		}
	}
	return out
}

// Act names what the one yes does: "Make public", "Move 2 envs", "Make
// public and move".
func (e *ConfirmNeeded) Act() string {
	opens, closes := 0, 0
	for _, f := range e.Flips {
		if f.ToPrivate {
			closes++
		} else {
			opens++
		}
	}
	envs := 0
	for _, m := range e.Moves {
		envs += max(len(m.Envs), 1)
	}
	act := ""
	switch {
	case opens > 0 && closes > 0:
		act = fmt.Sprintf("Make %d public, %d private", opens, closes)
	case opens > 0:
		act = "Make public"
	case closes > 0:
		act = "Make private"
	}
	switch {
	case act == "" && envs > 0:
		return "Move " + plural(envs, "env")
	case envs > 0:
		return act + " and move"
	}
	return act
}

// lockIngress takes the one ingress lock and returns its release, which may
// be called twice. Take it before the guard and release it once the write is
// committed; moves, proxy pushes, DNS and Docker calls stay outside. A verb
// that calls another locking verb must not hold it: lock at the outer one.
func (o *Orchestrator) lockIngress() func() {
	o.ingressMu.Lock()
	var once sync.Once
	return func() { once.Do(o.ingressMu.Unlock) }
}

func (o *Orchestrator) passed() {
	if f := o.afterGuard.Load(); f != nil {
		(*f)()
	}
}
