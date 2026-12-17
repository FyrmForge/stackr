package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
)

// A move stops the env before it starts it on the new node, so everything the
// start will ask for is checked first: a missing host grant must refuse the
// move while the env still runs, never park it halfway with the env down.

// accessAskJob is a job that does nothing but wait for a server admin's
// approval of what a refused move lacked, so the admin has a real ask to
// approve on the stack. It ends once the grant covers it.
type accessAskJob struct {
	EnvID string `json:"env_id"`
}

// moveMissing is the stack and the elevated access lines the env's tiles ask
// for that the stack's grant does not cover.
func (o *Orchestrator) moveMissing(ctx context.Context, envID string) (string, []string, error) {
	e, err := o.envs.Get(ctx, envID)
	if err != nil {
		return "", nil, err
	}
	st, err := o.stacks.Get(ctx, e.StackID)
	if err != nil {
		return "", nil, err
	}
	ts, err := o.tiles.List(ctx, envID)
	if err != nil {
		return "", nil, err
	}
	var miss []string
	for _, t := range ts {
		err := o.deploy.CheckAccess(ctx, st, e, t)
		if n, ok := errs.IsNeedsApproval(err); ok {
			if s, ok := hostgrant.Parse(n.What); ok {
				miss = append(miss, s.Lines...)
			}
			continue
		}
		if err != nil {
			return "", nil, err
		}
	}
	slices.Sort(miss)
	return st.ID, slices.Compact(miss), nil
}

// moveAccessGate refuses a move of an env whose tiles ask for access the
// stack was not granted, with a plain sentence, before anything stops. It also
// leaves an ask for a server admin to approve (the same promote or move works
// afterwards).
func (o *Orchestrator) moveAccessGate(ctx context.Context, envID string) error {
	stackID, miss, err := o.moveMissing(ctx, envID)
	if err != nil || len(miss) == 0 {
		return err
	}
	o.askAccess(ctx, stackID, envID, miss)
	path := "The env"
	if e, err := o.envs.Get(ctx, envID); err == nil {
		if p, err := o.pmEnvPath(ctx, e); err == nil && p != "" {
			path = p
		}
	}
	return errs.Conflictf("%s cannot move yet: it needs %s, and no server admin has approved that. A server admin approves it under Host access on the stack, then try again.",
		path, strings.TrimPrefix(errs.AskShown(hostgrant.Text(miss)), hostgrant.Prefix))
}

// askAccess leaves one ask for the lines miss on the stack, for a server admin.
func (o *Orchestrator) askAccess(ctx context.Context, stackID, envID string, miss []string) {
	if _, asked, err := o.asks(ctx, stackID); err != nil || slices.Contains(asked, hostgrant.Text(miss)) {
		return
	}
	if _, err := o.enqueue(ctx, kindAccessAsk, accessAskJob{EnvID: envID}, "access:"+envID); err != nil {
		slog.Warn("move: access ask not queued", "env", envID, "err", err)
	}
}

// runAccessAsk parks on what the env's tiles lack until it is granted.
func (o *Orchestrator) runAccessAsk(ctx context.Context, r *jobs.Run, p accessAskJob) error {
	stackID, miss, err := o.moveMissing(ctx, p.EnvID)
	if err != nil || len(miss) == 0 {
		return err
	}
	return o.parkOnApproval(ctx, r, errs.NeedsApproval{Stack: stackID, What: hostgrant.Text(miss)})
}

// plainApproval turns an approval park inside a move's error into plain
// words. A move never parks on approval: it would hold the env for ever. What
// it lacks is left as an ask, so it can be approved and the move tried again.
func (o *Orchestrator) plainApproval(ctx context.Context, envID string, err error) error {
	if _, ok := errs.IsNeedsApproval(err); !ok {
		return err
	}
	if stackID, miss, merr := o.moveMissing(ctx, envID); merr == nil && len(miss) > 0 {
		o.askAccess(ctx, stackID, envID, miss)
	}
	return errors.New(strings.ReplaceAll(err.Error(), "waiting: ", "needs "))
}

const (
	accessKeyPrefix    = "move.access."
	cancelledKeyPrefix = "move.cancelled."
)

// moveWanted is every access line the env's tiles ask for now, source lines
// included (what a start of them is checked against).
func (o *Orchestrator) moveWanted(ctx context.Context, envID string) (hostgrant.Set, error) {
	e, err := o.envs.Get(ctx, envID)
	if err != nil {
		return hostgrant.Set{}, err
	}
	st, err := o.stacks.Get(ctx, e.StackID)
	if err != nil {
		return hostgrant.Set{}, err
	}
	ts, err := o.tiles.List(ctx, envID)
	if err != nil {
		return hostgrant.Set{}, err
	}
	var all hostgrant.Set
	for _, t := range ts {
		w, err := o.deploy.WantAccess(ctx, st, e, t)
		if err != nil {
			return hostgrant.Set{}, err
		}
		all = all.Union(w)
	}
	return all, nil
}

// recordAccess notes, for the move, the exact access its env's tiles asked
// for when the gate passed and the env still ran. A rollback or copy back
// restart may use these lines without a grant, and nothing else: whatever was
// added to the tiles since is new access.
func (o *Orchestrator) recordAccess(ctx context.Context, moveID, envID string) error {
	w, err := o.moveWanted(ctx, envID)
	if err != nil {
		return err
	}
	e, err := o.envs.Get(ctx, envID)
	if err != nil {
		return err
	}
	have, err := o.hostgrant.Of(ctx, e.StackID)
	if err != nil {
		return err
	}
	// The tiles are read again after the gate: a line added in between is not
	// granted, and must not enter the note.
	if m := w.Missing(have); len(m) > 0 {
		return errs.Conflictf("the access of its tiles changed: %s is not approved", strings.Join(m, ", "))
	}
	return o.store.Settings.Set(ctx, accessKeyPrefix+moveID, strings.Join(w.Lines, "\n"))
}

// recordedAccess is what recordAccess noted; nothing for a move with no note
// (an older build's): no bypass.
func (o *Orchestrator) recordedAccess(ctx context.Context, moveID string) hostgrant.Set {
	v, ok, err := o.store.Settings.Get(ctx, accessKeyPrefix+strings.TrimSuffix(moveID, "-back"))
	if err != nil || !ok || v == "" {
		return hostgrant.Set{}
	}
	return hostgrant.Set{Lines: strings.Split(v, "\n")}.Norm()
}

// markCancelled notes that the user cancelled the move: a restart finishes the
// cancel, it never runs the move on.
func (o *Orchestrator) markCancelled(ctx context.Context, moveID string) {
	o.markCancelledWhy(ctx, moveID, "")
}

// markCancelledWhy is markCancelled for a move nobody cancelled: its row ends
// with why (an older build's leftover), not "the move was cancelled".
func (o *Orchestrator) markCancelledWhy(ctx context.Context, moveID, why string) {
	if why == "" {
		why = "1"
	}
	if err := o.store.Settings.Set(ctx, cancelledKeyPrefix+moveID, why); err != nil {
		slog.Warn("move: cancel mark not written", "move", moveID, "err", err)
	}
}

func (o *Orchestrator) dropCancelled(ctx context.Context, moveID string) {
	if err := o.store.Settings.Delete(ctx, cancelledKeyPrefix+moveID); err != nil {
		slog.Warn("move: cancel mark not removed", "move", moveID, "err", err)
	}
}

// cancelWhy is the reason the mark of the move carries, nil for a real cancel.
func (o *Orchestrator) cancelWhy(ctx context.Context, moveID string) error {
	if v, ok, err := o.store.Settings.Get(ctx, cancelledKeyPrefix+moveID); err == nil && ok && v != "1" {
		return errors.New(v)
	}
	return nil
}

func (o *Orchestrator) moveCancelled(ctx context.Context, moveID string) bool {
	_, ok, err := o.store.Settings.Get(ctx, cancelledKeyPrefix+moveID)
	return err == nil && ok
}

// restartedWithoutGrant says, in the job log and the security log, that the
// old copy was started again with access the stack no longer grants.
func (o *Orchestrator) restartedWithoutGrant(ctx context.Context, envID string) {
	_, miss, err := o.moveMissing(ctx, envID)
	if err != nil || len(miss) == 0 {
		return
	}
	_, _ = fmt.Fprintf(moveLog(ctx), "the old copy started again with access that is no longer granted (%s); the next deploy asks for it\n", strings.Join(miss, ", "))
	o.pmAudit(ctx, nil, "move.restart-without-grant", "env", envID, strings.Join(miss, ", "))
}
