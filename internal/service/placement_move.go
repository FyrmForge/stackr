package service

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// The move progress view reads these; moves start in placementmove.go.

// MoveStep is one line of the progress view. State is done, running or
// waiting.
type MoveStep struct {
	Label  string
	State  string
	Detail string
}

// MoveStatus is the newest move of an env, as the progress view shows it.
type MoveStatus struct {
	Move     EnvMove
	Path     string // org/stack/env
	From, To string // node names
	Active   bool
	Back     bool // a copy back row: the env stays stopped until its data is back
	Steps    []MoveStep
}

// EnvMoveStatus is the env's newest move, nil when it never moved.
func (o *Orchestrator) EnvMoveStatus(ctx context.Context, envID string) (*MoveStatus, error) {
	ms, err := o.store.Moves.ListByEnv(ctx, envID)
	if err != nil || len(ms) == 0 {
		return nil, err
	}
	return o.moveStatusOf(ctx, slices.MaxFunc(ms, func(a, b store.EnvMove) int { return a.StartedAt.Compare(b.StartedAt) }))
}

// moveStatusOf is the status of one move row, a copy back row included.
func (o *Orchestrator) moveStatusOf(ctx context.Context, m store.EnvMove) (*MoveStatus, error) {
	name := o.nodeNamer(ctx)
	s := &MoveStatus{Move: m, From: name(m.FromNode), To: name(m.ToNode), Back: move.IsBack(m)}
	// step labels name placements, never nodes: a member reads them too
	from, to := o.nodePlacementName(ctx, m.FromNode), o.nodePlacementName(ctx, m.ToNode)
	if e, err := o.store.Environments.Get(ctx, m.EnvID); err == nil {
		s.Path, _ = o.pmEnvPath(ctx, e)
	}
	s.Active = m.Phase != move.Done && m.Phase != move.RolledBack
	type stepDef struct{ phase, label string }
	defs := []stepDef{{move.Stopping, "Stop"}, {move.Copying, "Copy"}, {move.Starting, "Start on " + to}, {move.Cleaning, "Remove old containers"}}
	if move.IsBack(m) { // phases of the copy back, as the forward ones read
		defs = []stepDef{{move.Stopping, "Stop on " + from}, {move.Copying, "Copy data back to " + to}, {move.Starting, "Start on " + to}, {move.Cleaning, "Remove containers on " + from}}
	} else if m.Live {
		defs = []stepDef{{move.Syncing, "Copy while running"}, {move.Stopping, "Stop"}, {move.Final, "Final copy"}, {move.Starting, "Start on " + to}, {move.Cleaning, "Remove old containers"}}
	}
	phase := m.Phase
	if move.IsBack(m) && (phase == move.Syncing || phase == move.Final) {
		phase = move.Copying
	}
	cur := slices.IndexFunc(defs, func(d stepDef) bool { return d.phase == phase })
	for i, d := range defs {
		st := MoveStep{Label: d.label, State: "waiting"}
		switch {
		case m.Phase == move.Done || cur >= 0 && i < cur:
			st.State = "done"
		case i == cur:
			st.State = "running"
			if m.Bytes > 0 && (d.phase == move.Syncing || d.phase == move.Copying || d.phase == move.Final) {
				st.Detail = HumanBytes(m.Bytes) + " copied"
			}
		}
		s.Steps = append(s.Steps, st)
	}
	return s, nil
}

// HumanDuration reads like the panel's other spans: "0.4 s", "42 s",
// "1 min 1 s", "3 h 20 min".
func HumanDuration(d time.Duration) string {
	switch {
	case d < 10*time.Second:
		return fmt.Sprintf("%.1f s", d.Seconds())
	case d < time.Minute:
		return fmt.Sprintf("%.0f s", d.Seconds())
	case d < time.Hour:
		d = d.Round(time.Second)
		return fmt.Sprintf("%d min %d s", int(d/time.Minute), int(d%time.Minute/time.Second))
	}
	d = d.Round(time.Minute)
	return fmt.Sprintf("%d h %d min", int(d/time.Hour), int(d%time.Hour/time.Minute))
}

// HumanBytes is n in the largest decimal unit that keeps it above 1.
func HumanBytes(n int64) string {
	const k = 1000
	if n < k {
		return fmt.Sprintf("%d B", n)
	}
	f, u := float64(n), "kMGTP"
	for i := 0; ; i++ {
		f /= k
		if f < k || i == len(u)-1 {
			return fmt.Sprintf("%.1f %cB", f, u[i])
		}
	}
}
