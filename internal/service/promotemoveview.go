package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
)

// What the promote review and the Releases list say about a Move and promote,
// decided here and ready to draw: the handlers only map it to links.

// PromoteRun is a Move and promote in words: Lines while it runs, Failed and
// Done when it ended. Held: the env waits on a way out in Runs on, so the
// review keeps its button off. OpenEnvPath ("org/stack/env") is the env whose
// Runs on box has that way out.
type PromoteRun struct {
	Live        bool
	Lines       []PromoteRunLine
	Failed      string
	Done        string
	Held        bool
	OpenEnvPath string
}

// PromoteRunLine is one step in words. The job log is JobID of the env at
// EnvPath ("org/stack/env"; "" = the env the page is about).
type PromoteRunLine struct{ Text, EnvPath, JobID string }

// PromoteLine is the newest Move and promote of an env as the Releases list
// draws it: live while it runs, the failure after it failed. Watch: the line
// can still change by itself, so its page follows the review's stream.
type PromoteLine struct {
	ReleaseID string
	Live      bool
	Watch     bool
	Run       PromoteRun
}

// PromoteRunOf puts the status in words; Done is left to PromoteMoveView.
func PromoteRunOf(st *PromoteMoveStatus) PromoteRun {
	r := PromoteRun{}
	switch st.State {
	case PromoteQueued, PromoteMoving:
		r.Live = true
		for _, en := range st.Envs {
			if en.State == "done" {
				continue
			}
			r.Lines = append(r.Lines, PromoteRunLine{Text: liveText(en), EnvPath: en.EnvPath, JobID: en.JobID})
		}
	case PromotePromoting:
		r.Live = true
		txt := "Promoting release " + strconv.Itoa(st.Number)
		if st.Parked {
			txt += ". It waits for host access to be approved"
		}
		r.Lines = append(r.Lines, PromoteRunLine{Text: txt, JobID: st.JobID})
	case PromoteFailed:
		failedRun(&r, st)
	}
	return r
}

// liveText is one env of a running Move and promote: moving, copying back, or
// not moved (failed, stuck, stopped) while another env still moves.
func liveText(en PromoteMoveEnv) string {
	switch en.State {
	case RunsOnFailed, RunsOnStuck, RunsOnStopped, RunsOnCleaning:
		return didNotMove(en, "")
	case RunsOnBack:
		txt := "Moving " + en.Path + " back to " + en.Back
		if en.Step > 0 {
			txt += ", step " + strconv.Itoa(en.Step) + " of " + strconv.Itoa(en.Steps)
		}
		return txt
	}
	if en.Step > 0 {
		return "Moving " + en.Path + " to " + en.Target + ", step " + strconv.Itoa(en.Step) + " of " + strconv.Itoa(en.Steps)
	}
	return "Waiting to move " + en.Path + " to " + en.Target
}

func trimEnd(s string) string { return strings.TrimRight(s, ". ") }

// didNotMove says why one env is not where the promote wanted it. tail is
// what follows the name of the target ("" or ", so nothing was promoted").
func didNotMove(en PromoteMoveEnv, tail string) string {
	s := en.Path + " did not move to " + en.Target + tail + "."
	reason := ""
	if r := trimEnd(en.Reason); r != "" {
		reason = " " + r + "."
	}
	switch en.State {
	case RunsOnBack:
		return s + " Its data is copying back, so it stays stopped until that is done." + reason
	case RunsOnStopped:
		return s + " The copy back stopped, so it stays stopped." + reason + " Try again in Runs on."
	case RunsOnStuck:
		return s + " The move did not finish."
	case RunsOnCleaning:
		s += " It runs on " + en.Still + "."
		if r := trimEnd(en.Reason); r != "" {
			return s + " Leftovers on " + en.Target + " could not be removed: " + r + "."
		}
		return s + " Leftovers on " + en.Target + " could not be removed."
	}
	s += reason
	if en.Still != "" {
		s += " It still runs on " + en.Still + "."
	}
	return s
}

func failedRun(r *PromoteRun, st *PromoteMoveStatus) {
	var en, live *PromoteMoveEnv
	var moved []string
	for i := range st.Envs {
		x := &st.Envs[i]
		switch {
		case x.State == "done":
			moved = append(moved, x.Path+" already moved and runs on "+x.Target+".")
		case x.Path == st.Failed:
			en = x
		case x.State == RunsOnQueued || x.State == RunsOnMoving || x.State == RunsOnBack:
			live = x
		}
	}
	also := ""
	if len(moved) > 0 {
		also = " " + strings.Join(moved, " ")
	}
	const tail = ", so nothing was promoted"
	switch {
	case en != nil && (en.State == RunsOnStopped || en.State == RunsOnBack || en.State == RunsOnCleaning || en.State == RunsOnStuck):
		r.Held = true
		r.Failed = didNotMove(*en, tail) + also
		r.OpenEnvPath = en.EnvPath
	case en != nil:
		r.Failed = didNotMove(*en, tail) + also
	case live != nil:
		r.Held = true // a resumed move is running: promote again when it is done
		to := "to " + live.Target
		if live.State == RunsOnBack {
			to = "back to " + live.Back
		}
		r.Failed = live.Path + " is still moving " + to + ". Release " + strconv.Itoa(st.Number) + " was not promoted. Promote it again when the move is done." + also
	case st.MovesStopped && len(moved) > 0:
		r.Failed = "Release " + strconv.Itoa(st.Number) + " was not promoted, because a move was cut off." + also + " Promote it again."
	default:
		r.Failed = "Release " + strconv.Itoa(st.Number) + " did not deploy. " + trimEnd(st.Reason) + "." + also
	}
}

// PromoteMoveView is the Move and promote of an env and release in words, nil
// when there is none. It reads rows only.
func (o *Orchestrator) PromoteMoveView(ctx context.Context, envID, releaseID string) (*PromoteRun, error) {
	st, err := o.PromoteMoveStatus(ctx, envID, releaseID)
	if err != nil || st == nil {
		return nil, err
	}
	r := PromoteRunOf(st)
	if st.State == PromoteDone {
		if e, err := o.store.Environments.Get(ctx, envID); err == nil {
			if v, err := o.RunsOn(ctx, ScopeEnv, envID); err == nil && v.Name != "" {
				r.Done = e.Name + " runs release " + strconv.Itoa(st.Number) + " on " + v.Name + "."
			}
		}
	}
	return &r, nil
}

// PromoteMoveLine is the line the Releases list draws for the newest promote
// of the env, nil when there is nothing to say: no Move and promote, one that
// ended well, or a release the env runs.
func (o *Orchestrator) PromoteMoveLine(ctx context.Context, envID string) (*PromoteLine, error) {
	e, err := o.store.Environments.Get(ctx, envID)
	if err != nil {
		return nil, err
	}
	js, err := o.store.Jobs.ListTouching(ctx, []string{"env:" + envID}, string(kindPromote), 50)
	if err != nil {
		return nil, err
	}
	for _, j := range js { // newest first
		var p promoteJob
		if json.Unmarshal([]byte(j.Payload), &p) != nil || p.ReleaseID == "" {
			continue
		}
		live := j.State == job.Queued || j.State == job.Waiting || j.State == job.Running
		if !live && e.ReleaseID != nil && *e.ReleaseID == p.ReleaseID {
			return nil, nil // the env runs it: nothing to say
		}
		st, err := o.PromoteMoveStatus(ctx, envID, p.ReleaseID)
		if err != nil || st == nil || (!live && st.State != PromoteFailed) {
			return nil, err
		}
		run := PromoteRunOf(st)
		return &PromoteLine{ReleaseID: p.ReleaseID, Live: live, Run: run, Watch: (live && len(run.Lines) > 0) || (!live && run.Held)}, nil
	}
	return nil, nil
}

// PromotingNow is the env|release pairs a promote of the stack is queued or
// running for. One parked on an approval or a value keeps its review: that
// page says what it waits for.
func (o *Orchestrator) PromotingNow(ctx context.Context, orgID, stackID string) (map[string]bool, error) {
	out := map[string]bool{}
	js, err := o.ScopeJobs(ctx, orgID, stackID, "", 0, job.Queued, job.Running)
	if err != nil {
		return out, err
	}
	for _, j := range js {
		var p promoteJob
		if j.Kind == string(kindPromote) && json.Unmarshal([]byte(j.Payload), &p) == nil && p.EnvID != "" && p.ReleaseID != "" {
			out[p.EnvID+"|"+p.ReleaseID] = true
		}
	}
	return out, nil
}

// PromoteReviewMark is what a promote review of the env and release can
// change on by itself, as text: the Move and promote, the newest promote or
// deploy of the env, the release the env runs and where the stack's envs run
// and are pinned (which decides the moves the plan lists).
// A change of any makes an open review draw again.
func (o *Orchestrator) PromoteReviewMark(ctx context.Context, envID, releaseID string) (string, error) {
	st, err := o.PromoteMoveStatus(ctx, envID, releaseID)
	if err != nil {
		return "", err
	}
	s := "none"
	if st != nil {
		s = fmt.Sprintf("%+v", *st)
	}
	e, err := o.store.Environments.Get(ctx, envID)
	if err != nil {
		return "", err
	}
	// a promote without moves flips it too: the newest promote or deploy of
	// the env, which holds the env's or one of its tiles' lock
	keys := []string{"env:" + envID}
	ts, err := o.store.Tiles.ListByEnv(ctx, envID)
	if err != nil {
		return "", err
	}
	for _, t := range ts {
		keys = append(keys, t.ID)
	}
	js, err := o.store.Jobs.ListTouching(ctx, keys, "", 10)
	if err != nil {
		return "", err
	}
	for _, j := range js { // newest first
		if j.Kind == string(kindPromote) || j.Kind == string(kindDeploy) {
			s += "|" + j.ID + ":" + j.State
			break
		}
	}
	if e.ReleaseID != nil {
		s += "|runs:" + *e.ReleaseID
	}
	// the moves the plan lists depend on the release (fixed here) and on where
	// the stack's envs run and how they are pinned: read those rows, never plan
	st2, err := o.store.Stacks.Get(ctx, e.StackID)
	if err != nil {
		return "", err
	}
	s += "|stackpin:" + deref(st2.PlacementID)
	if og, err := o.store.Orgs.Get(ctx, st2.OrgID); err == nil {
		s += "|orgpin:" + deref(og.PlacementID)
	}
	es, err := o.envs.List(ctx, e.StackID)
	if err != nil {
		return "", err
	}
	for _, x := range es {
		s += "|env:" + x.ID + ":" + x.NodeID + ":" + x.PlacementID + ":" + deref(x.PinPlacementID)
	}
	return s, nil
}
