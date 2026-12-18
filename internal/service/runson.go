package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// The "Runs on" box of the Placement tab: what it says at rest and during a
// move. One answer for env, stack and org (RunsOn); the retry of a move that
// did not finish is RetryEnvMove.

// RunsOn states.
const (
	RunsOnRest    = "rest"    // nothing moves
	RunsOnQueued  = "queued"  // a move is queued, no step yet
	RunsOnMoving  = "moving"  // Step of Steps
	RunsOnMany    = "many"    // several envs under a stack or org: Done of Total
	RunsOnBack    = "back"    // a failed start is copying the data back
	RunsOnFailed  = "failed"  // the newest move rolled back; the env is where it was
	RunsOnStuck   = "stuck"   // an unfinished move with no job behind it
	RunsOnStopped = "stopped" // a copy back that did not finish: the env is stopped
	// RunsOnCleaning: the old side runs again, removing the new side's
	// containers did not finish and no job runs it. Reason is why, Target the
	// placement that still holds the leftovers, Still the one the env runs on.
	// Try again (RetryEnvMove) runs the cleaning.
	RunsOnCleaning = "cleaning"
)

// RunsOnView is what the box shows. Names are placement names, never nodes.
type RunsOnView struct {
	State string

	// Rest. Name is the placement it runs on (for a stack or org: the one
	// new envs get). Own is the pin set here, "" = inherit. From says where
	// an inherited Name comes from: stack, tier, org or default; "" = own.
	// Inherit is what choosing Inherit resolves to, with its From.
	Name, Own, From      string
	Inherit, InheritFrom string

	// Moving, back, many, failed, stuck, stopped.
	Target      string
	Step, Steps int       // moving, back: the step now running, of Steps
	Done, Total int       // many: envs done, of envs moving
	EnvID       string    // the env a single move is of
	EnvPath     string    // org/stack/env of EnvID
	Newer       []string  // stopped: volumes already back with the newer data
	BackID      string    // stopped: the held copy back row, which Start the old copy must name
	Since       time.Time // stopped: changes made after it are lost on the old copy
	JobID       string
	// Waiting is why the move's job waits (the elevated access it lacks, or
	// "waiting"); "" when it runs. Set with State moving, queued or back.
	Waiting string
	Reason  string // failed, stuck, stopped: why
	Still   string // failed, stuck: the placement it runs on; "" = cannot tell
	// Stopped: stuck, and nothing of the env runs there now.
	Stopped bool

	// Envs (stack and org): every env below that moves or did not move, one
	// line each, apart from the one a single-move line above already says.
	Envs []RunsOnEnv
}

// Mark is the box's state as text: what a stream compares to know the box (or
// a row head that sums it up) changed.
func (v RunsOnView) Mark() string { return fmt.Sprintf("%+v", v) }

// RunsOnEnv is one env under a stack or org in a state worth a line.
type RunsOnEnv struct {
	Path, EnvPath, EnvID  string // shop/prod, org/shop/prod
	State                 string
	Target, Reason, Still string
	Stopped               bool // see RunsOnView.Stopped
	Step, Steps           int
	JobID                 string
	Waiting               string // see RunsOnView.Waiting
	Since                 time.Time
}

// moveWaiting is why a move's job waits, in words a member reads: "" when the
// job is not waiting.
func (o *Orchestrator) moveWaiting(ctx context.Context, j store.Job) string {
	if j.State != job.Waiting {
		return ""
	}
	if j.WaitingParam != nil && *j.WaitingParam != "" {
		return o.PlacementWording(ctx, errs.AskShown(*j.WaitingParam))
	}
	return "waiting"
}

func moveEnded(m EnvMove) bool { return m.Phase == move.Done || m.Phase == move.RolledBack }

// moveWas is the placement the env had before the move's job took it: the
// newest job payload of the move (or its back row) that carries one.
func (o *Orchestrator) moveWas(ctx context.Context, m EnvMove) *string {
	fid := strings.TrimSuffix(m.ID, "-back")
	js, err := o.store.Jobs.ListTouching(ctx, []string{"env:" + m.EnvID}, string(kindMoveEnv), 50)
	if err != nil {
		return nil
	}
	for _, j := range js {
		var p moveJob
		if json.Unmarshal([]byte(j.Payload), &p) == nil && p.Was != nil && strings.TrimSuffix(p.MoveID, "-back") == fid {
			return p.Was
		}
	}
	return nil
}

// moveJobOf is the queued, waiting or running move-env job of the move.
func (o *Orchestrator) moveJobOf(ctx context.Context, m EnvMove) (store.Job, bool) {
	js, err := o.store.Jobs.ListTouching(ctx, []string{"env:" + m.EnvID}, string(kindMoveEnv), 50)
	if err != nil {
		return store.Job{}, false
	}
	for _, j := range js {
		var p moveJob
		if (j.State == job.Queued || j.State == job.Running || j.State == job.Waiting) && json.Unmarshal([]byte(j.Payload), &p) == nil && strings.TrimSuffix(p.MoveID, "-back") == strings.TrimSuffix(m.ID, "-back") {
			return j, true
		}
	}
	return store.Job{}, false
}

// restorePlacementAfterRollback puts the env's placement back to what it was
// when its move rolled back (or its copy back finished), so the pin, which
// stays, can be moved on again. A placement repoint's own moves are settled
// by the repoint.
func (o *Orchestrator) restorePlacementAfterRollback(ctx context.Context, p moveJob, m EnvMove) {
	rows, err := o.store.Moves.ListByEnv(ctx, m.EnvID)
	if err != nil {
		return
	}
	fid := strings.TrimSuffix(m.ID, "-back")
	var fwd *EnvMove
	for i, r := range rows {
		switch r.ID {
		case fid:
			fwd = &rows[i]
		case fid + "-back":
			if !moveEnded(r) && r.Phase != move.Cleaning {
				return // the copy back is still to run
			}
		}
	}
	if fwd == nil || fwd.Phase != move.RolledBack || fwd.PlacementMoveID != nil {
		return
	}
	was := p.Was
	if was == nil {
		was = o.moveWas(ctx, m)
	}
	// A move an older build (v0.8.59) began recorded none, or left the target
	// there when it failed: the env is back on the old node, so say that.
	e, err := o.store.Environments.Get(ctx, m.EnvID)
	if err != nil {
		return
	}
	st, err := o.store.Stacks.Get(ctx, e.StackID)
	if err != nil {
		return
	}
	cur := was
	if cur == nil {
		cur = &e.PlacementID
	}
	if p, perr := o.store.Placements.Get(ctx, *cur); perr == nil && p.NodeID == fwd.ToNode {
		if old, ok := o.nodePlacement(ctx, fwd.FromNode); ok {
			if open, oerr := o.placementOpenTo(ctx, old.ID, st.OrgID); oerr == nil && open {
				was = &old.ID
			}
		}
	}
	if was == nil {
		return
	}
	if err := o.store.Environments.SetPlacement(ctx, m.EnvID, *was); err != nil {
		slog.Warn("move: placement not put back", "move", m.ID, "err", err)
	}
}

// inheritFrom is the placement an env, stack or org takes when it sets no
// pin of its own, and which level it comes from ("default" = none sets one).
func (o *Orchestrator) inheritFrom(ctx context.Context, kind, id string) (name, from string, err error) {
	_, og, err := o.chain(ctx, kind, id)
	if err != nil {
		return "", "", err
	}
	pin := func(p *string) string {
		if p == nil {
			return ""
		}
		return o.placementName(ctx, *p)
	}
	if kind == ScopeEnv {
		e, err := o.store.Environments.Get(ctx, id)
		if err != nil {
			return "", "", err
		}
		st, err := o.store.Stacks.Get(ctx, e.StackID)
		if err != nil {
			return "", "", err
		}
		if n := pin(st.PlacementID); n != "" {
			return n, ScopeStack, nil
		}
		ts, err := o.tiers.List(ctx, og.ID)
		if err != nil {
			return "", "", err
		}
		for _, t := range ts {
			if n := pin(t.PlacementID); n != "" && t.Slug == e.Slug {
				return n, "tier", nil
			}
		}
	}
	if kind != ScopeOrg {
		if n := pin(og.PlacementID); n != "" {
			return n, ScopeOrg, nil
		}
	}
	return DefaultPlacement, "default", nil
}

// RunsOn is the box of one scope: an env, a stack or an org.
func (o *Orchestrator) RunsOn(ctx context.Context, kind, id string) (RunsOnView, error) {
	v := RunsOnView{State: RunsOnRest}
	if kind != ScopeEnv && kind != ScopeStack && kind != ScopeOrg {
		return v, errs.Invalidf("scope", "only an org, a stack or an env has a Runs on")
	}
	inh, from, err := o.inheritFrom(ctx, kind, id)
	if err != nil {
		return v, err
	}
	v.Inherit, v.InheritFrom = inh, from
	var pin *string
	switch kind {
	case ScopeEnv:
		e, err := o.store.Environments.Get(ctx, id)
		if err != nil {
			return v, err
		}
		pin = e.PinPlacementID
		if pin == nil {
			v.From = from
		}
		v.Name = inh
		if e.PlacementID != "" {
			v.Name = o.placementName(ctx, e.PlacementID)
		}
		// an env that sits on another placement than its pins give (a move of
		// a group that did not all finish) is not "inherited from" anything
		want := inh
		if pin != nil {
			want = o.placementName(ctx, *pin)
		}
		if v.Name != want {
			v.From = ""
		}
		s, err := o.envMoveState(ctx, e)
		if err != nil {
			return v, err
		}
		if s.State != "" {
			v.State, v.Target, v.Step, v.Steps, v.JobID, v.Reason, v.Still, v.Since = s.State, s.Target, s.Step, s.Steps, s.JobID, o.PlacementWording(ctx, s.Reason), s.Still, s.Since
			v.Newer, v.Waiting, v.Stopped, v.BackID = s.Newer, s.Waiting, s.Stopped, s.BackID
			v.EnvID = e.ID
			v.EnvPath, _ = o.pmEnvPath(ctx, e)
		}
	case ScopeStack:
		st, err := o.store.Stacks.Get(ctx, id)
		if err != nil {
			return v, err
		}
		pin = st.PlacementID
	case ScopeOrg:
		og, err := o.store.Orgs.Get(ctx, id)
		if err != nil {
			return v, err
		}
		pin = og.PlacementID
	}
	if pin != nil {
		v.Own = o.placementName(ctx, *pin)
		if kind != ScopeEnv {
			v.Name = v.Own
		}
	} else if kind != ScopeEnv {
		v.Name, v.From = inh, from
	}
	if kind == ScopeEnv {
		return v, nil
	}
	es, err := o.envsUnder(ctx, kind, id)
	if err != nil {
		return v, err
	}
	return v, o.manyMoving(ctx, &v, es)
}

// PlacementTab is what the Placement tab of a scope draws, read once: the
// settings, the Runs on box (not for a tile) and the org's placements.
type PlacementTab struct {
	Placement PlacementView
	RunsOn    RunsOnView
	Offers    []PlacementOffer
}

// PlacementTab reads the tab of an org, stack, env or tile of org orgID.
func (o *Orchestrator) PlacementTab(ctx context.Context, kind, id, orgID string) (PlacementTab, error) {
	var t PlacementTab
	var err error
	if t.Placement, err = o.Placement(ctx, kind, id); err != nil {
		return t, err
	}
	if t.Offers, err = o.OrgPlacements(ctx, orgID); err != nil {
		return t, err
	}
	if kind != ScopeTile {
		t.RunsOn, err = o.RunsOn(ctx, kind, id)
	}
	return t, err
}

// manyMoving fills v with the envs under a stack or org: the top line says
// the moves under way (one env reads like an env's own box), and Envs gives
// every env that moves or did not move a line of its own.
func (o *Orchestrator) manyMoving(ctx context.Context, v *RunsOnView, es []store.Environment) error {
	type item struct {
		e store.Environment
		s envMoveState
	}
	var items, active []item
	var since time.Time
	for _, e := range es {
		s, err := o.envMoveState(ctx, e)
		if err != nil {
			return err
		}
		if s.State == "" {
			continue
		}
		items = append(items, item{e, s})
		switch s.State {
		case RunsOnQueued, RunsOnMoving, RunsOnBack:
			active = append(active, item{e, s})
			if since.IsZero() || s.started.Before(since) {
				since = s.started
			}
		}
	}
	single := ""
	if len(active) > 0 {
		done := 0
		for _, e := range es {
			if slices.ContainsFunc(active, func(a item) bool { return a.e.ID == e.ID }) {
				continue
			}
			if f, ok := o.newestForward(ctx, e.ID); ok && f.Phase == move.Done && f.FinishedAt != nil && !f.FinishedAt.Before(since) {
				done++
			}
		}
		if len(active)+done == 1 {
			a := active[0]
			v.State, v.Target, v.Step, v.Steps, v.JobID, v.EnvID = a.s.State, a.s.Target, a.s.Step, a.s.Steps, a.s.JobID, a.e.ID
			v.Waiting, v.Still, v.Stopped = a.s.Waiting, a.s.Still, a.s.Stopped
			v.EnvPath, _ = o.pmEnvPath(ctx, a.e)
			single = a.e.ID
		} else {
			v.State, v.Target = RunsOnMany, active[0].s.Target
			for _, a := range active {
				if a.s.Target != v.Target {
					v.Target = "" // not one placement for all
				}
			}
			v.Total, v.Done = len(active)+done, done
		}
	}
	stacks := map[string]string{}
	for _, it := range items {
		if it.e.ID == single {
			continue
		}
		slug, ok := stacks[it.e.StackID]
		if !ok {
			if st, err := o.store.Stacks.Get(ctx, it.e.StackID); err == nil {
				slug = st.Slug
			}
			stacks[it.e.StackID] = slug
		}
		path, _ := o.pmEnvPath(ctx, it.e)
		v.Envs = append(v.Envs, RunsOnEnv{
			Path: slug + "/" + it.e.Slug, EnvPath: path, EnvID: it.e.ID, State: it.s.State,
			Target: it.s.Target, Reason: o.PlacementWording(ctx, it.s.Reason), Still: it.s.Still, Stopped: it.s.Stopped,
			Step: it.s.Step, Steps: it.s.Steps, JobID: it.s.JobID, Waiting: it.s.Waiting, Since: it.s.Since,
		})
	}
	return nil
}

// envMoveState is what an env's moves say about its box; State "" = nothing.
type envMoveState struct {
	State, Target, JobID, Reason, Still string
	Waiting                             string
	Stopped                             bool
	Step, Steps                         int
	Since                               time.Time
	Newer                               []string
	BackID                              string // stopped: the held copy back row
	started                             time.Time
}

// newestForward is the env's newest move that is not a copy back.
func (o *Orchestrator) newestForward(ctx context.Context, envID string) (EnvMove, bool) {
	ms, err := o.store.Moves.ListByEnv(ctx, envID)
	if err != nil {
		return EnvMove{}, false
	}
	ms = slices.DeleteFunc(ms, move.IsBack)
	if len(ms) == 0 {
		return EnvMove{}, false
	}
	return slices.MaxFunc(ms, func(a, b EnvMove) int { return a.StartedAt.Compare(b.StartedAt) }), true
}

func (o *Orchestrator) envMoveState(ctx context.Context, e store.Environment) (envMoveState, error) {
	var s envMoveState
	f, ok := o.newestForward(ctx, e.ID)
	if !ok {
		return s, nil
	}
	back, err := o.store.Moves.Get(ctx, move.BackID(f.ID))
	if err != nil && !errors.Is(err, errs.ErrNotFound) {
		return s, err
	}
	hasBack := err == nil
	// where the move in hand goes: the env's placement is set when it begins
	pins := func() string {
		if w, err := o.resolvePlacement(ctx, envLikeOf(e)); err == nil {
			return w.Name
		}
		return o.placementName(ctx, e.PlacementID)
	}
	s.Target = pins()
	if e.PlacementID != "" {
		s.Target = o.placementName(ctx, e.PlacementID)
	}
	s.started = f.StartedAt
	active := f
	if hasBack {
		active = back
	}
	if !moveEnded(active) {
		j, live := o.moveJobOf(ctx, active)
		s.Reason = f.Error
		if s.Reason == "" {
			s.Reason = active.Error
		}
		switch {
		case live && hasBack:
			ms, err := o.moveStatusOf(ctx, active)
			s.State, s.JobID, s.Waiting = RunsOnBack, j.ID, o.moveWaiting(ctx, j)
			// the env's placement is still the new one until the copy back ends
			if was := o.moveWas(ctx, active); was != nil {
				s.Target = o.placementName(ctx, *was)
			}
			s.Step, s.Steps = runsOnStep(ms)
			return s, err
		case live:
			ms, err := o.moveStatusOf(ctx, active)
			s.State, s.JobID, s.Waiting = RunsOnMoving, j.ID, o.moveWaiting(ctx, j)
			if s.Step, s.Steps = runsOnStep(ms); s.Step == 0 {
				s.State = RunsOnQueued
			}
			return s, err
		case hasBack && active.Phase == move.Cleaning:
			s.State, s.Reason = RunsOnCleaning, active.Error // runs on the old side, only leftovers remain
			s.Target, s.Still = o.nodePlacementName(ctx, active.FromNode), o.nodePlacementName(ctx, e.NodeID)
		case hasBack && o.heldBack(ctx, e.ID, &s):
			s.State = RunsOnStopped
		default:
			s.State = RunsOnStuck
			// the placement field names the target; where the env is recorded to run is its node
			if runs, ok := o.envRuns(ctx, e); ok {
				s.Still, s.Stopped = o.nodePlacementName(ctx, e.NodeID), !runs
			}
		}
		return s, nil
	}
	if f.Phase != move.RolledBack {
		return envMoveState{}, nil
	}
	if hasBack { // the owner chose the old copy: it runs, the failure is behind it
		if _, chose, _ := o.store.Settings.Get(ctx, oldCopyKeyPrefix+back.ID); chose {
			return envMoveState{}, nil
		}
	}
	w, err := o.resolvePlacement(ctx, envLikeOf(e))
	if err != nil || w.NodeID == "" || w.NodeID == e.NodeID {
		return envMoveState{}, nil
	}
	s.State, s.Target, s.Reason, s.Still = RunsOnFailed, w.Name, f.Error, o.placementName(ctx, e.PlacementID)
	if p, err := o.store.Placements.Get(ctx, e.PlacementID); err == nil && p.NodeID != e.NodeID {
		s.Still = o.nodePlacementName(ctx, e.NodeID) // an older build left the target's name behind
	}
	return s, nil
}

// heldBack fills s from the env's held copy back and says whether there is one.
func (o *Orchestrator) heldBack(ctx context.Context, envID string, s *envMoveState) bool {
	cb, err := o.EnvCopyBack(ctx, envID)
	if err != nil || cb == nil {
		return false
	}
	s.Since, s.Newer, s.BackID = cb.Since, cb.Newer, cb.MoveID
	if cb.Problem != "" {
		s.Reason = cb.Problem
	}
	return true
}

// runsOnStep is the step running now (1 based, 0 = none yet) and the count.
func runsOnStep(ms *MoveStatus) (int, int) {
	if ms == nil {
		return 0, 0
	}
	for i, st := range ms.Steps {
		if st.State == "running" {
			return i + 1, len(ms.Steps)
		}
	}
	return 0, len(ms.Steps)
}

// rsyncExit is the exit code a copy that broke off names; the job log keeps it.
var rsyncExit = regexp.MustCompile(` \(rsync exit \d+\)`)

// PlacementWording is text a move wrote, with every node's name, id and
// address swapped for the name of the placement on it: what a member may read.
func (o *Orchestrator) PlacementWording(ctx context.Context, text string) string {
	if text == "" {
		return ""
	}
	// said once when the rollback failed the same way; the job log keeps the raw text
	if a, b, ok := strings.Cut(text, "; rollback: "); ok && strings.TrimSpace(a) == strings.TrimSpace(b) {
		text = a
	}
	text = strings.ReplaceAll(text, "Error response from daemon: ", "")
	text = rsyncExit.ReplaceAllString(text, "")
	ns, err := o.store.Nodes.List(ctx)
	if err != nil {
		return "The move did not finish."
	}
	ps, _ := o.store.Placements.List(ctx)
	type swap struct{ from, to string }
	var swaps []swap
	for _, n := range ns {
		to := "another placement"
		for _, p := range ps {
			if p.NodeID == n.ID {
				to = p.Name
				break
			}
		}
		for _, w := range []string{n.ID, n.Name, n.Slug} {
			if w != "" {
				swaps = append(swaps, swap{`\b` + regexp.QuoteMeta(w) + `\b`, to})
			}
		}
		for _, w := range []string{n.WGAddress, n.PublicIP, n.Address} {
			if w, _, _ = strings.Cut(w, "/"); w != "" {
				swaps = append(swaps, swap{regexp.QuoteMeta(w), to})
			}
		}
	}
	slices.SortStableFunc(swaps, func(a, b swap) int { return len(b.from) - len(a.from) })
	for _, w := range swaps {
		text = regexp.MustCompile(w.from).ReplaceAllLiteralString(text, w.to)
	}
	return text
}

// RetryEnvMove (owner) takes a move that did not finish up again. A move row
// left unfinished with no job is queued again as it is, a copy back
// included, never a new move; one that rolled back moves again to where the
// pins say, its checks run once more.
func (o *Orchestrator) RetryEnvMove(ctx context.Context, by *Principal, envID string) (Job, error) {
	if by == nil {
		return Job{}, errs.ErrRefused
	}
	e, err := o.store.Environments.Get(ctx, envID)
	if err != nil {
		return Job{}, err
	}
	rows, err := o.store.Moves.ListByEnv(ctx, envID)
	if err != nil {
		return Job{}, err
	}
	for _, m := range rows {
		if moveEnded(m) {
			continue
		}
		if _, live := o.moveJobOf(ctx, m); live {
			return Job{}, errs.Conflictf("the move is running")
		}
		return o.enqueueMoveWas(ctx, m, by.User.ID, by.KeyID, o.moveWas(ctx, m))
	}
	s, err := o.envMoveState(ctx, e)
	if err != nil {
		return Job{}, err
	}
	if s.State != RunsOnFailed {
		return Job{}, errs.Conflictf("there is no move to try again")
	}
	return o.MoveEnvToPlacement(ctx, by, envID, s.Target, e.Slug)
}

// RetryEnvMoveBelow is RetryEnvMove for an env listed under a stack or org's
// box; an env that is not under that scope is not found.
func (o *Orchestrator) RetryEnvMoveBelow(ctx context.Context, by *Principal, kind, id, envID string) (Job, error) {
	es, err := o.envsUnder(ctx, kind, id)
	if err != nil {
		return Job{}, err
	}
	if !slices.ContainsFunc(es, func(e store.Environment) bool { return e.ID == envID }) {
		return Job{}, errs.ErrNotFound
	}
	return o.RetryEnvMove(ctx, by, envID)
}

// nodePlacementName is the name of the placement on a node, for text a member
// reads; none = "another placement".
func (o *Orchestrator) nodePlacementName(ctx context.Context, nodeID string) string {
	if p, ok := o.nodePlacement(ctx, nodeID); ok {
		return p.Name
	}
	return "another placement"
}

// nodePlacement is a placement on the node, the default one first.
func (o *Orchestrator) nodePlacement(ctx context.Context, nodeID string) (store.Placement, bool) {
	ps, _ := o.store.Placements.ListByNode(ctx, nodeID)
	if len(ps) == 0 {
		return store.Placement{}, false
	}
	if i := slices.IndexFunc(ps, func(p store.Placement) bool { return p.Name == DefaultPlacement }); i >= 0 {
		return ps[i], true
	}
	return ps[0], true
}

// envRuns says whether the env runs on its node now (every tile has a running
// container; cron and function tiles have none between runs and do not count)
// or not at all (none has). ok is false when nobody can tell: a
// node that does not answer may still run it, and a half started env is
// neither. The box that shows it is not redrawn when containers come or go,
// so it says nothing rather than a guess.
func (o *Orchestrator) envRuns(ctx context.Context, e store.Environment) (runs, ok bool) {
	if e.NodeID == "" {
		return false, true
	}
	if n, err := o.store.Nodes.Get(ctx, e.NodeID); err != nil || n.Role != node.Controller && n.Status != node.StatusOnline {
		return false, false
	}
	ts, err := o.store.Tiles.ListByEnv(ctx, e.ID)
	if err != nil {
		return false, false
	}
	nctx := docker.WithNode(ctx, e.NodeID)
	up, want := 0, 0
	for _, t := range ts {
		if tile.RunToCompletion(t.Kind) {
			continue
		}
		want++
		cs, err := o.docker.List(nctx, map[string]string{tile.LabelTile: t.ID})
		if err != nil {
			return false, false
		}
		if slices.ContainsFunc(cs, func(c docker.Container) bool { return c.State == "running" }) {
			up++
		}
	}
	if want == 0 || up > 0 && up < want {
		return false, false // nothing to go by, or half started: neither "runs" nor "stopped" is true
	}
	return up > 0, true
}
