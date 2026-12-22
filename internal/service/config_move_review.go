package service

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/planfile"
)

type configMovesKey struct{}

type configMoves struct {
	repoints map[string]string
	pins     map[string]string
	by       *Principal
}

func withConfigMoves(ctx context.Context, by *Principal, c planfile.Change, repointID string) context.Context {
	moves := configMoves{by: by}
	if c.Kind == "placement-move" {
		moves.repoints = map[string]string{repointID: c.MoveReview}
	} else {
		_ = json.Unmarshal([]byte(c.MoveReview), &moves.pins)
	}
	return context.WithValue(ctx, configMovesKey{}, moves)
}

type pinMoveReviewKey struct{}

// WithPinMoveReview passes back the review shown for a bulk pin operation.
func WithPinMoveReview(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, pinMoveReviewKey{}, token)
}

func (o *Orchestrator) markPinReview(plans []PlacementMovePlan, by *Principal, kind, id, name string) string {
	if by == nil {
		return ""
	}
	facts, _ := pinMoveReview(plans)
	if facts == "" {
		return ""
	}
	token := o.moveReviewDigest("scope-pin-1", []string{kind, id, name, facts}, by.User.ID, by.KeyID)
	for i := range plans {
		plans[i].Review = token
	}
	return token
}

func acceptPinReview(ctx context.Context, plans []PlacementMovePlan, by *Principal, token string) (context.Context, error) {
	if _, approved := ctx.Value(configMovesKey{}).(configMoves); approved {
		return ctx, nil
	}
	got, _ := ctx.Value(pinMoveReviewKey{}).(string)
	if token == "" {
		if got != "" {
			return nil, errs.Conflictf("The reviewed moves are no longer required. Review the pin again.")
		}
		return ctx, nil
	}
	if !hmac.Equal([]byte(got), []byte(token)) {
		return ctx, &MoveNeeded{Plans: plans}
	}
	return bindPinReview(ctx, by, plans), nil
}

func bindPinReview(ctx context.Context, by *Principal, plans []PlacementMovePlan) context.Context {
	if _, ok := ctx.Value(configMovesKey{}).(configMoves); ok {
		return ctx
	}
	facts, _ := pinMoveReview(plans)
	if facts == "" {
		return ctx
	}
	return withConfigMoves(ctx, by, planfile.Change{Kind: "pin", MoveReview: facts}, "")
}

func pinMoveReview(plans []PlacementMovePlan) (string, string) {
	facts := map[string]string{}
	var details []string
	for _, pl := range plans {
		if pl.backup == nil {
			continue
		}
		facts[pl.backup.EnvID] = pl.revision
		details = append(details, describeMove(pl.Envs[0], pl.From, pl.To))
	}
	if len(facts) == 0 {
		return "", ""
	}
	data, _ := json.Marshal(facts)
	slices.Sort(details)
	return string(data), strings.Join(details, "\n")
}

func describeMove(e MoveEnvLine, from, to string) string {
	line := fmt.Sprintf("%s: %s → %s. %s. Downtime %s.", e.Path, from, to, e.Storage, e.Downtime)
	if len(e.DNS.Managed) > 0 {
		line += " Managed DNS follows the target."
	}
	if hs := e.DNS.HandHosts(); len(hs) > 0 {
		line += " Update DNS for " + strings.Join(hs, ", ") + "."
	}
	return line
}

func (o *Orchestrator) configMoveApprover(ctx context.Context, actor, key string, p planfile.Plan) (*Principal, error) {
	if !slices.ContainsFunc(p.Changes, func(c planfile.Change) bool { return c.MoveReview != "" && c.Impact != "" }) {
		return nil, nil
	}
	if actor == "" {
		return nil, errs.ErrRefused
	}
	return o.movePromotePrincipal(ctx, backupMoveOperation{ActorID: actor, KeyID: key})
}

func checkConfigPinMoves(approved configMoves, plans []PlacementMovePlan) error {
	count := 0
	for _, p := range plans {
		if p.backup == nil {
			continue
		}
		count++
		if approved.by == nil || approved.pins[p.backup.EnvID] != p.revision {
			return errs.Conflictf("The approved environment moves changed. Review a fresh plan.")
		}
	}
	if len(approved.pins) != count {
		return errs.Conflictf("The approved environments changed. Review a fresh plan.")
	}
	return nil
}

// A plan cannot move the same live environment through two different pin
// writes or create the tier whose live placement change it is reviewing.
func blockConflictingOrgMoves(p *planfile.Plan) {
	movers := map[string]bool{}
	createdTiers := map[string]bool{}
	for _, c := range p.Changes {
		if c.Kind == "tier" {
			createdTiers[c.Tile] = true
		}
	}
	for _, c := range p.Changes {
		if c.MoveReview == "" {
			continue
		}
		var reviews map[string]string
		if json.Unmarshal([]byte(c.MoveReview), &reviews) != nil || len(reviews) == 0 {
			continue
		}
		if c.Kind == "tier-pin" && createdTiers[c.Tile] {
			p.Block("Create tier %s before reviewing its live environment moves.", c.Tile)
		}
		for id := range reviews {
			if movers[id] {
				p.Block("Two pin changes would move the same environment. Review and apply the pins separately.")
				return
			}
			movers[id] = true
		}
	}
}
