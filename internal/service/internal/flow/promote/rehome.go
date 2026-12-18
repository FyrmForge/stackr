package promote

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/FyrmForge/stackr/internal/service/internal/planfile"
)

// PlanMove is one filled env a pin would move: what the review shows before
// "Move and promote". Bytes is -1 when the size is unknown.
type PlanMove struct {
	Path     string `json:"path"` // "shop/prod"
	Mark     string `json:"mark"` // what the confirm names with the path ("shop/prod@mark")
	ToID     string `json:"-"`    // the target placement row the confirmed move goes to
	EnvID    string `json:"env_id"`
	From     string `json:"from"`
	To       string `json:"to"`
	Downtime string `json:"downtime,omitempty"`
	Volumes  int    `json:"volumes"`
	Bytes    int64  `json:"bytes"`
	Tiles    int    `json:"tiles"`
	// Warnings are host folders the move does not copy, one line each.
	Warnings []string `json:"warnings,omitempty"`
}

// planMoves adds the filled envs of in.Moves to the plan as typed moves, each
// with the blocker a promote without a confirm stops on. An empty env is no
// move: it takes the pin by itself.
func (p *Plan) planMoves(moves map[string]planfile.MoveFact) {
	for _, path := range slices.Sorted(maps.Keys(moves)) {
		m := moves[path]
		if m.Empty || m.Busy != "" { // a busy env is a blocker of its own, not a move to confirm
			continue
		}
		p.Moves = append(p.Moves, PlanMove{
			Path: path, Mark: m.Mark, ToID: m.ToID, EnvID: m.Env, From: m.From, To: m.To, Downtime: m.Downtime,
			Volumes: m.Volumes, Bytes: m.Bytes, Tiles: m.Tiles, Warnings: m.Warnings,
		})
		s := fmt.Sprintf("%s moves to %s", path, m.To)
		if m.Downtime != "" {
			s += " and stops for " + m.Downtime
		}
		s += ". Confirm the move to promote."
		p.block("%s", s)
		p.MoveBlockers = append(p.MoveBlockers, s)
	}
}

// rehomeEnv runs the re-home the plan decided on, before anything else in
// apply: the env being promoted takes the pinned node, and every later call
// (params, volumes, tiles, pulls) goes to it. w.e is read again, so a write
// of the whole row cannot put the old pin back.
func (f *Flow) rehomeEnv(ctx context.Context, w *work) (context.Context, error) {
	if w.rehome == nil || w.place == nil || w.place.Rehome == nil {
		return ctx, nil
	}
	nctx, err := w.place.Rehome(ctx, w.e.ID, *w.rehome)
	if err != nil {
		return ctx, fmt.Errorf("pin: %w", err)
	}
	e, err := f.D.Envs.Get(ctx, w.e.ID)
	if err != nil {
		return ctx, err
	}
	w.e, w.rehomed = e, true
	return nctx, nil
}
