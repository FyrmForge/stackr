package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Move and promote: a pin in the stack file that moves envs with something on
// them is confirmed with the exact list of moves. The moves run first, then
// the one promote that writes the pins.

// promoteMove is one move a promote waits for, in the job's payload so a
// restart between the move and the promote loses nothing.
type promoteMove struct {
	ID   string `json:"id"`   // the move row
	Path string `json:"path"` // shop/prod
	To   string `json:"to"`   // placement name
}

// MoveRef is what a confirm names for one listed move: the path and the mark
// of the env, its nodes and placements as the plan showed them.
func MoveRef(m promote.PlanMove) string { return m.Path + "@" + m.Mark }

// movingKey is the lock key every move job of the env holds, and the one a
// promote that waits for the move holds too.
func movingKey(envID string) string { return "moving:" + envID }

// PromoteMoving (owner) is Promote that also moves the envs the plan lists.
// moves are the refs the caller agreed to (MoveRef, "shop/prod@mark"); they
// must be exactly the fresh plan's, so a review that is out of date confirms
// nothing. Nothing is queued unless every check passes; then each move is
// queued, then the one promote, which waits for all of them.
func (o *Orchestrator) PromoteMoving(ctx context.Context, by *Principal, envID, releaseID string, ticked, moves []string) (Job, error) {
	ok, err := o.mayPlace(ctx, by, envID)
	if err != nil {
		return Job{}, err
	}
	if !ok {
		return Job{}, errs.Refusedf("An organization owner has to promote this: it moves envs to another placement.")
	}
	pp, err := o.PlanPromote(ctx, by, envID, releaseID)
	if err != nil {
		return Job{}, err
	}
	if slices.ContainsFunc(moves, func(m string) bool { return !strings.Contains(m, "@") }) { // an older stkr sends bare paths
		return Job{}, errs.Conflictf("Update stkr: this panel needs the newer stkr to confirm moves.")
	}
	var want []string
	for _, m := range pp.Plan.Moves {
		want = append(want, MoveRef(m))
	}
	slices.Sort(want)
	got := slices.Compact(slices.Sorted(slices.Values(moves)))
	if !slices.Equal(want, got) {
		return Job{}, errs.Conflictf("What moves has changed. Look at the plan again.")
	}
	if len(want) == 0 {
		return o.PromoteTicked(ctx, by, envID, releaseID, ticked)
	}
	if rest := pp.Plan.OtherBlockers(); len(rest) > 1 || len(rest) == 1 && !strings.HasPrefix(rest[0], hostgrant.Prefix) {
		return Job{}, errs.Conflictf("%s", rest[0])
	}
	pj := promoteJob{EnvID: envID, ReleaseID: releaseID, Ticked: ticked, MayPlace: true, Admin: by.Access.Admin}
	if err := o.promoteGateFor(ctx, pj, true, movesEnv(pp.Plan.Moves, envID)); err != nil { // before anything is queued
		return Job{}, err
	}
	envs := []string{envID}
	var gated []confirmedMove // every gate of every move, before the first is queued
	for _, m := range pp.Plan.Moves {
		c, err := o.gateConfirmedMove(ctx, m)
		if err != nil {
			return Job{}, err
		}
		gated = append(gated, c)
		envs = append(envs, m.EnvID)
	}
	for _, id := range slices.Compact(slices.Sorted(slices.Values(envs))) {
		if err := o.promoteBusy(ctx, id, true, id != envID || movesEnv(pp.Plan.Moves, id)); err != nil {
			return Job{}, err
		}
	}
	var pms []promoteMove
	var keys, queued []string
	for i, c := range gated {
		m := pp.Plan.Moves[i]
		j, err := o.queueConfirmedMove(ctx, by, c)
		if err == nil {
			var mj moveJob
			if err = json.Unmarshal([]byte(j.Payload), &mj); err == nil {
				pms = append(pms, promoteMove{ID: mj.MoveID, Path: m.Path, To: m.To})
				keys = append(keys, movingKey(m.EnvID))
				queued = append(queued, j.ID)
				continue
			}
		}
		for _, id := range queued { // not started: nothing was promoted, so none moves
			if cerr := o.CancelJob(ctx, id); cerr != nil {
				err = errors.Join(err, cerr)
			}
		}
		return Job{}, err
	}
	pj.Moves = pms
	pjob, err := o.enqueuePromoteJob(ctx, pj, keys...)
	if err != nil && len(pms) > 0 {
		return Job{}, errs.Conflictf("%s moves, but the promote could not be queued: %v", pms[0].Path, err)
	}
	return pjob, err
}

// RollbackMoving is PromoteMoving for an older release: one path.
func (o *Orchestrator) RollbackMoving(ctx context.Context, by *Principal, envID, releaseID string, moves []string) (Job, error) {
	return o.PromoteMoving(ctx, by, envID, releaseID, nil, moves)
}

// promoteBusy refuses an env a promote or a move of it is live on, or one with
// a move or copy back that did not finish.
func (o *Orchestrator) promoteBusy(ctx context.Context, envID string, live, cleaning bool) error {
	if err := o.copyBackGate(ctx, envID); err != nil {
		return err
	}
	e, err := o.store.Environments.Get(ctx, envID)
	if err != nil {
		return err
	}
	path, _ := o.pmEnvPath(ctx, e)
	ms, err := o.store.Moves.ListByEnv(ctx, envID)
	if err != nil {
		return err
	}
	// cleaning is only leftovers for an env that does not move again; a new
	// move of it is refused by move.Begin while any row is unfinished
	if slices.ContainsFunc(ms, func(m EnvMove) bool { return !moveEnded(m) && (cleaning || m.Phase != move.Cleaning) }) {
		return errs.Conflictf("The move of %s has not finished. Finish it or try it again in Runs on first.", path)
	}
	if !live {
		return nil
	}
	js, err := o.store.Jobs.ListTouching(ctx, []string{"env:" + envID}, "", 50)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(js, func(j store.Job) bool {
		return (j.Kind == string(kindPromote) || j.Kind == string(kindMoveEnv)) && job.Live(j.State)
	}) {
		return errs.Conflictf("A promote or a move of %s is still running. Wait for it.", path)
	}
	return nil
}

// plainPromoteBusy is promoteBusy for a plain promote, at the queue and again
// when its job runs: an unfinished move that has a job is waited for (or ran
// behind this promote and goes on after it), one with no job is stuck or
// stopped and refuses.
func (o *Orchestrator) plainPromoteBusy(ctx context.Context, envID string) error {
	if o.moveJobLive(ctx, envID) {
		return nil
	}
	return o.promoteBusy(ctx, envID, false, false)
}

func movesEnv(ms []promote.PlanMove, envID string) bool {
	return slices.ContainsFunc(ms, func(m promote.PlanMove) bool { return m.EnvID == envID })
}

// promoteGate is what a promote asks before its job is queued. An env the plan
// re-homes onto another node is not held by its old node being down: the
// re-home runs the target's own gates.
func (o *Orchestrator) promoteGate(ctx context.Context, pj promoteJob) error {
	moved := false
	for _, pm := range pj.Moves {
		if m, err := o.store.Moves.Get(ctx, pm.ID); err == nil && m.EnvID == pj.EnvID {
			moved = true
		}
	}
	return o.promoteGateFor(ctx, pj, len(pj.Moves) > 0, moved)
}

// promoteGateFor is promoteGate for a promote that does or does not carry
// moves; an env that is itself moved is not held by its old node (a full or
// down node is why it moves), the move's own gates ask the nodes.
func (o *Orchestrator) promoteGateFor(ctx context.Context, pj promoteJob, hasMoves, moved bool) error {
	// A plain promote queues behind a move that has a job (the locks order
	// them, and the promote job asks again when it runs); a move with no job
	// is stuck or stopped, and nothing would ever end the wait.
	if !hasMoves {
		if err := o.plainPromoteBusy(ctx, pj.EnvID); err != nil {
			return err
		}
	}
	var err error
	if moved {
		err = o.copyBackGate(ctx, pj.EnvID)
	} else {
		err = o.gateEnv(ctx, pj.EnvID, true)
	}
	if err == nil || hasMoves || !pj.MayPlace || o.copyBackGate(ctx, pj.EnvID) != nil {
		return err
	}
	p, perr := o.promote.Plan(context.WithValue(withMayPlace(ctx, true), placeAdminKey{}, pj.Admin), pj.EnvID, pj.ReleaseID, io.Discard)
	if perr == nil && p.Rehoming {
		return nil
	}
	return err
}

// promoteMovesDone runs first in a promote job that carries moves: every one
// must be done, or nothing is applied.
func (o *Orchestrator) promoteMovesDone(ctx context.Context, p promoteJob) error {
	var failed error
	var moved []string
	for _, pm := range p.Moves {
		m, err := o.store.Moves.Get(ctx, pm.ID)
		if errors.Is(err, errs.ErrNotFound) { // the row went with a deleted sibling env
			continue
		}
		if err == nil && movedPhase(m) {
			moved = append(moved, pm.Path+" already moved and runs on "+pm.To+".")
			continue
		}
		if failed != nil {
			continue
		}
		cause := "the move had not finished"
		if err == nil && m.Error != "" {
			cause = o.PlacementWording(ctx, m.Error)
		}
		path := pm.Path
		if path == "" { // never "(none)": say the env
			path = "the env"
			if e, eerr := o.store.Environments.Get(ctx, m.EnvID); eerr == nil {
				if p, perr := o.pmEnvPath(ctx, e); perr == nil && p != "" {
					path = p
				}
			}
		}
		failed = errs.Conflictf("%s did not move to %s, so nothing was promoted: %s.", path, pm.To, strings.TrimRight(cause, ". "))
	}
	if failed == nil {
		return nil
	}
	if len(moved) > 0 {
		return errs.Conflictf("%s %s", failed.Error(), strings.Join(moved, " "))
	}
	return failed
}

// movedPhase: the env runs on the target from cleaning on; only the leftovers
// of the old node are still to go.
func movedPhase(m EnvMove) bool { return m.Phase == move.Done || m.Phase == move.Cleaning }

// withMovesFailed marks the payload of a promote that ended on its moves.
func withMovesFailed(payload string) string {
	var m map[string]any
	if json.Unmarshal([]byte(payload), &m) != nil || m == nil {
		m = map[string]any{}
	}
	m["moves_failed"] = true
	b, _ := json.Marshal(m)
	return string(b)
}

// ---- status ----

// PromoteMove states.
const (
	PromoteQueued    = "queued"    // nothing has started
	PromoteMoving    = "moving"    // a move is under way
	PromotePromoting = "promoting" // the moves are done, the promote runs
	PromoteFailed    = "failed"
	PromoteDone      = "done"
)

// PromoteMoveStatus is the newest Move and promote of an env and release.
type PromoteMoveStatus struct {
	State     string `json:"state"`
	JobID     string `json:"job_id"` // the promote job
	ReleaseID string `json:"release_id"`
	Number    int    `json:"number"`
	Parked    bool   `json:"parked,omitempty"` // the promote waits on an approval
	// Reason is why a failed one ended, in placement words; Failed is the path
	// of the env whose move did not finish, "" when the promote itself failed.
	Reason string `json:"reason,omitempty"`
	Failed string `json:"failed,omitempty"`
	// MovesStopped: the promote ended because a move was not done, and applied
	// nothing; the moves may have finished since.
	MovesStopped bool             `json:"moves_stopped,omitempty"`
	Envs         []PromoteMoveEnv `json:"envs"`
}

// PromoteMoveEnv is one env of it. State is a RunsOn state, or "done".
type PromoteMoveEnv struct {
	Path    string `json:"path"`
	EnvPath string `json:"-"`
	EnvID   string `json:"env_id"`
	Target  string `json:"target"`
	State   string `json:"state"`
	Step    int    `json:"step,omitempty"`
	Steps   int    `json:"steps,omitempty"`
	JobID   string `json:"job_id,omitempty"` // the move job
	Reason  string `json:"reason,omitempty"`
	Still   string `json:"still,omitempty"`
	// Back is the placement a copy back (State "back") sends the data to: the
	// one the env ran on before the move began.
	Back string `json:"back,omitempty"`
}

// PromoteMoveStatus is nil when the newest promote of the env is not a Move
// and promote of this release. It reads rows only, so a reload and a second
// tab see what the first does.
func (o *Orchestrator) PromoteMoveStatus(ctx context.Context, envID, releaseID string) (*PromoteMoveStatus, error) {
	js, err := o.store.Jobs.ListTouching(ctx, []string{"env:" + envID}, string(kindPromote), 20)
	if err != nil || len(js) == 0 {
		return nil, err
	}
	j := js[0]
	var p promoteJob
	if json.Unmarshal([]byte(j.Payload), &p) != nil || len(p.Moves) == 0 || p.ReleaseID != releaseID || p.EnvID != envID {
		return nil, nil
	}
	s := &PromoteMoveStatus{JobID: j.ID, ReleaseID: releaseID, Parked: j.State == job.Waiting, MovesStopped: p.MovesFailed}
	if r, err := o.store.Releases.Get(ctx, releaseID); err == nil {
		s.Number = r.Number
	}
	allDone, anyStep, bad := true, false, false
	for _, pm := range p.Moves {
		pe := PromoteMoveEnv{Path: pm.Path, Target: pm.To, State: "done"}
		m, err := o.store.Moves.Get(ctx, pm.ID)
		if errors.Is(err, errs.ErrNotFound) {
			continue // the row went with a deleted sibling env
		}
		if err != nil {
			return nil, err
		}
		e, err := o.store.Environments.Get(ctx, m.EnvID)
		if errors.Is(err, errs.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		pe.EnvID = e.ID
		pe.EnvPath, _ = o.pmEnvPath(ctx, e)
		if !movedPhase(m) {
			allDone = false
			// The env's state is its newest move's: another, later move of the
			// env says nothing about this one, whose own row speaks instead.
			if f, ok := o.newestForward(ctx, e.ID); ok && f.ID == strings.TrimSuffix(m.ID, "-back") {
				st, err := o.envMoveState(ctx, e)
				if err != nil {
					return nil, err
				}
				pe.State, pe.Step, pe.Steps, pe.JobID = st.State, st.Step, st.Steps, st.JobID
				pe.Reason, pe.Still = o.PlacementWording(ctx, st.Reason), st.Still
				if st.State == RunsOnBack {
					pe.Back = st.Target
				}
				anyStep = anyStep || st.Step > 0 || st.State == RunsOnBack
			}
			if pe.State == "done" || pe.State == "" { // not the newest move, or ended without finishing, and nothing else says why
				pe.State, pe.Reason = RunsOnFailed, o.PlacementWording(ctx, m.Error)
			}
			switch pe.State {
			case RunsOnFailed, RunsOnStuck, RunsOnStopped, RunsOnCleaning:
				bad = true
				if s.Failed == "" {
					s.Failed, s.Reason = pm.Path, pe.Reason
				}
			}
		}
		s.Envs = append(s.Envs, pe)
	}
	switch {
	case j.State == job.Failed || j.State == job.Cancelled || j.State == job.Superseded || j.State == job.Skipped:
		s.State = PromoteFailed
		if s.Reason == "" {
			s.Reason = o.PlacementWording(ctx, j.Error)
		}
		if s.Reason == "" {
			s.Reason = "The promote was replaced or stopped before it ran."
		}
	case j.State == job.Done:
		s.State = PromoteDone
	case bad:
		s.State = PromoteMoving // the promote ends the next moment and fails
	case allDone:
		s.State = PromotePromoting
	case anyStep:
		s.State = PromoteMoving
	default:
		s.State = PromoteQueued
	}
	return s, nil
}
