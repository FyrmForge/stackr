package service

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/startguard"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// A move never loses writes. When Starting fails after a tile that holds data
// ran on the target, flow/move copies the target's data back before the source
// starts (a second row, "<id>-back", see flow/move/back.go). This file is what
// the service adds: the "did anything write" question, the gate that keeps the
// source's stale copy from starting meanwhile, the way out when the target
// cannot answer, and the move's other data-safety facts (kept volumes, host
// mounts, the downtime estimate).

const (
	auditStartOldCopy = "move.start-old-copy"
	sinceKeyPrefix    = "move.since."
	ranKeyPrefix      = "move.ran."
	landedKeyPrefix   = "move.landed."
	// oldCopyKeyPrefix marks a copy back the owner ended with Start the old
	// copy: the env runs where it did, so the box says no more of the failure.
	oldCopyKeyPrefix = "move.oldcopy."
)

// ---- did the target write ----

// rememberSince keeps when changes on the target started, for the screen that
// offers the way out while the target does not answer.
func (o *Orchestrator) rememberSince(ctx context.Context, backID string, at time.Time) error {
	// the row's own partial folder: only a row without this mark is an older build's
	if err := o.store.Settings.Set(ctx, partialKeyPrefix+backID, "1"); err != nil {
		return err
	}
	return o.store.Settings.Set(ctx, sinceKeyPrefix+backID, at.UTC().Format(time.RFC3339Nano))
}

// partialKeyPrefix marks a copy back row made by a build whose passes use their
// own partial folder (see Flow.Legacy).
const partialKeyPrefix = "move.partial."

func (o *Orchestrator) legacyBack(ctx context.Context, backID string) bool {
	_, ok, err := o.store.Settings.Get(ctx, partialKeyPrefix+backID)
	return err == nil && !ok
}

// markDataStart records, durably and before it can happen, that a container
// of a tile that holds data is about to start on the target during move
// ctx names. A deploy removes a container that failed its health check, so the
// containers that exist afterwards say nothing about what ran. An operated
// tile starts through its own flow: it is marked at once. Any other tile is
// marked by the deploy's guard, right before its first container changes, so
// a deploy that fails earlier (an image that does not pull) writes nothing
// down. A mark that cannot be written stops the start.
func (o *Orchestrator) markDataStart(ctx context.Context, t store.Tile) (context.Context, error) {
	id := move.MoveID(ctx)
	if id == "" {
		return ctx, nil
	}
	if hold, err := o.holdsData(ctx, t); err != nil || !hold {
		return ctx, err
	}
	mark := func() error { return o.markRan(ctx, id) }
	if t.Kind == tile.Operated {
		return ctx, mark()
	}
	return startguard.With(ctx, mark), nil
}

// holdsData: t holds a volume, or depends (depends_on, transitively) on a tile
// that does: its start runs that tile inline (an on_deploy function), which
// writes under t's own guard. A tile that cannot be read cannot be ruled out.
func (o *Orchestrator) holdsData(ctx context.Context, t store.Tile) (bool, error) {
	if tileHoldsVolume(t) {
		return true, nil
	}
	ts, err := o.tiles.List(ctx, t.EnvironmentID)
	if err != nil {
		return false, err
	}
	bySlug := map[string]store.Tile{}
	for _, x := range ts {
		bySlug[x.Slug] = x
	}
	seen := map[string]bool{}
	var walk func(x store.Tile) bool
	walk = func(x store.Tile) bool {
		if seen[x.Slug] {
			return false
		}
		seen[x.Slug] = true
		if tileHoldsVolume(x) {
			return true
		}
		for _, l := range tile.Lines(x.DependsOn) {
			if s, _, err := tile.ParseDep(l); err == nil {
				if d, ok := bySlug[s]; ok && walk(d) {
					return true
				}
			}
		}
		return false
	}
	return walk(t), nil
}

func (o *Orchestrator) markRan(ctx context.Context, moveID string) error {
	return o.markRanAt(ctx, moveID, time.Now())
}

func (o *Orchestrator) markRanAt(ctx context.Context, moveID string, at time.Time) error {
	if _, ok, err := o.store.Settings.Get(ctx, ranKeyPrefix+moveID); err != nil || ok {
		return err // the first start is the one that counts
	}
	return o.store.Settings.Set(ctx, ranKeyPrefix+moveID, at.UTC().Format(time.RFC3339Nano))
}

func (o *Orchestrator) forgetRan(ctx context.Context, moveID string) {
	for _, k := range []string{accessKeyPrefix, cancelledKeyPrefix, tilesKeyPrefix, rollingKeyPrefix} {
		_ = o.store.Settings.Delete(ctx, k+strings.TrimSuffix(moveID, "-back"))
	}
	if err := o.store.Settings.Delete(ctx, ranKeyPrefix+moveID); err != nil {
		slog.Warn("move: start mark not removed", "move", moveID, "err", err)
	}
}

// stoppedKeyPrefix marks a copy back its user cancelled: a restart must not
// resume it (it would start the old copy by itself at the end).
const stoppedKeyPrefix = "move-stopped:"

func (o *Orchestrator) moveStopped(ctx context.Context, moveID string) bool {
	_, ok, err := o.store.Settings.Get(ctx, stoppedKeyPrefix+moveID)
	return err == nil && ok
}

// moveRuns notes that a job takes the move up again: a resume, or the user's
// Try again. The stopped mark of its copy back ends.
func (o *Orchestrator) moveRuns(ctx context.Context, moveID string) {
	_ = o.store.Settings.Delete(ctx, stoppedKeyPrefix+move.BackID(strings.TrimSuffix(moveID, "-back")))
}

// cancelMove ends a move whose job its user cancelled, however far Run got
// (see move.Flow.Cancelled). A copy back is left where it is and marked, so
// no restart resumes it.
func (o *Orchestrator) cancelMove(ctx context.Context, f *move.Flow, id string, log io.Writer, m EnvMove, err error) (EnvMove, error) {
	// Nothing to do (a copy back, or a move a copy back holds) comes back with
	// a nil error: the caller's own error (the cancelled context) stays.
	if got, cerr := f.Cancelled(ctx, id, o.cancelWhy(ctx, id), log); got.ID != "" && (cerr != nil || moveEnded(got)) || got.ID == "" && cerr != nil {
		m, err = got, cerr
	}
	o.stopBack(ctx, id)
	return m, err
}

// stopBack marks the copy back of the move (id is the forward row's or the
// back row's own, as a job payload names either) as stopped by its user,
// unless it ended.
func (o *Orchestrator) stopBack(ctx context.Context, id string) {
	if b, berr := o.store.Moves.Get(ctx, move.BackID(strings.TrimSuffix(id, "-back"))); berr == nil && !moveEnded(b) {
		if serr := o.store.Settings.Set(ctx, stoppedKeyPrefix+b.ID, "1"); serr != nil {
			slog.Warn("move: stop mark not written", "move", b.ID, "err", serr)
		}
	}
}

// moveJobResumes is the runner's Resume hook: a move job a restart cut off
// goes back to queued in its old place, unless its move is over, or its user
// cancelled or stopped it (resumeMoves then does what those marks ask).
func (o *Orchestrator) moveJobResumes(j store.Job) bool {
	if j.Kind != string(kindMoveEnv) {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var p moveJob
	if json.Unmarshal([]byte(j.Payload), &p) != nil {
		return false
	}
	m, err := o.store.Moves.Get(ctx, p.MoveID)
	if err != nil || moveEnded(m) {
		return false
	}
	return !o.rollingBack(ctx, m.ID) && !o.moveCancelled(ctx, m.ID) && !o.moveStopped(ctx, m.ID) && !o.moveStopped(ctx, move.BackID(strings.TrimSuffix(m.ID, "-back")))
}

// markMoveCancel makes the cancel of a live move job durable before the job is
// cancelled: a running handler writes its marks 10 s or more after the cancel,
// and a restart in between would run the move on. It writes what runMove
// writes: the stop mark of an unfinished copy back (the payload names either
// row), else the cancelled mark of a forward move. undo removes the mark, but
// only when this call wrote it. Anything else (no move job, an ended move)
// writes nothing.
func (o *Orchestrator) markMoveCancel(ctx context.Context, jobID string) (undo func(), err error) {
	undo = func() {}
	j, jerr := o.jobRows.Get(ctx, jobID)
	if jerr != nil || j.Kind != string(kindMoveEnv) || !job.Live(j.State) {
		return undo, nil // the runner answers for it
	}
	var p moveJob
	if json.Unmarshal([]byte(j.Payload), &p) != nil {
		return undo, nil
	}
	m, merr := o.store.Moves.Get(ctx, p.MoveID)
	if merr != nil {
		return undo, nil
	}
	// the original row ends as soon as its copy back starts: look at the back row first
	var key string
	if b, berr := o.store.Moves.Get(ctx, move.BackID(strings.TrimSuffix(m.ID, "-back"))); berr == nil && !moveEnded(b) {
		if b.Phase == move.Starting || b.Phase == move.Cleaning {
			return undo, nil // the data is back: a cancel no longer stops it, so a restart must finish it
		}
		key = stoppedKeyPrefix + b.ID
	} else if moveEnded(m) || move.IsBack(m) {
		return undo, nil
	} else {
		key = cancelledKeyPrefix + m.ID
	}
	if _, had, gerr := o.store.Settings.Get(ctx, key); gerr != nil || had {
		return undo, gerr
	}
	if err := o.store.Settings.Set(ctx, key, "1"); err != nil {
		return undo, err
	}
	return func() { _ = o.store.Settings.Delete(context.WithoutCancel(ctx), key) }, nil
}

// jobEnded is the job runner's Ended hook (it holds the runner's lock: no call
// back into the Runner, no waiting).
func (o *Orchestrator) jobEnded(j store.Job) {
	seedEnded(j)
	if j.Kind == string(kindMoveEnv) {
		o.moveJobEnded(j)
	}
}

// moveJobEnded settles a move whose job was cancelled before it ran a single
// step (a superseded one is left alone: only a newer job of the same move can
// supersede it, so the move still runs): the row ends rolled back ("the move was cancelled")
// and the env's placement goes back to what it was, so a restart never runs
// a move nobody wants and a promote waiting for it ends with that sentence.
// The runner finishes the job row and calls this under one lock, so the job
// cannot start meanwhile. A move that took a step is left to its handler
// (a user's cancel) or to the resume (a shutdown).
func (o *Orchestrator) moveJobEnded(j store.Job) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cur, err := o.jobRows.Get(ctx, j.ID) // the hook's row is the one before it ended
	if err != nil || cur.State != job.Cancelled {
		return
	}
	var p moveJob
	if json.Unmarshal([]byte(j.Payload), &p) != nil {
		return
	}
	m, err := o.store.Moves.Get(ctx, p.MoveID)
	if err != nil {
		return
	}
	o.stopBack(ctx, m.ID) // a copy back the user cancelled stays stopped, queued or not
	if moveEnded(m) || move.IsBack(m) {
		return
	}
	if m.Phase != move.Queued {
		// A cancel of a job with no handler running (one parked, or one that
		// waited) while its move took steps: end it like a handler would.
		if _, berr := o.store.Moves.Get(ctx, move.BackID(m.ID)); berr == nil {
			return // a copy back holds the env: it stays stopped
		}
		o.markCancelled(ctx, m.ID)               // before the job's end can be seen: a restart resumes the cancel
		o.queueParkedCancel(ctx, p, j.CreatedAt) // in the cancelled job's place; runMove does the cancel under the move's locks
		return
	}
	now := time.Now().UTC()
	m.Phase, m.FinishedAt, m.Error = move.RolledBack, &now, "the move was cancelled"
	if err := o.store.Moves.Update(ctx, m); err != nil {
		slog.Warn("move: cancelled move not settled", "move", m.ID, "err", err)
		return
	}
	o.restorePlacementAfterRollback(ctx, p, m)
	o.forgetRan(ctx, m.ID)
	go func() { // pushes routes: not under the runner's lock
		if m.PlacementMoveID == nil {
			o.healPlacementMoves(context.WithoutCancel(ctx)) // a repoint may wait for this env's placement
		} else if err := o.placementMoveSettle(context.WithoutCancel(ctx), *m.PlacementMoveID, &m); err != nil {
			slog.Warn("move: placement move not settled", "move", m.ID, "err", err)
		}
	}()
}

// queueParkedCancel queues a normal move-env job for a move whose job was
// cancelled while parked or running, in that job's place in the queue (it is
// written under the runner's lock, so nothing is picked in between). runMove
// sees the cancelled mark first and ends the move under its locks, so a Try
// again that comes in at once never runs next to it (it finds the mark too,
// or the ended row). One job already live (a Try again) does the same work.
func (o *Orchestrator) queueParkedCancel(ctx context.Context, p moveJob, at time.Time) {
	m, err := o.store.Moves.Get(ctx, p.MoveID)
	if err != nil || moveEnded(m) {
		return
	}
	if _, live := o.moveJobOf(ctx, m); live {
		return
	}
	lock, err := o.moveLockSet(ctx, m)
	if err != nil {
		slog.Warn("move: parked move not cancelled", "move", p.MoveID, "err", err)
		return
	}
	b, err := json.Marshal(moveJob{MoveID: m.ID, EnvID: m.EnvID, Was: o.moveWas(ctx, m)})
	if err == nil {
		_, err = o.jobs.EnqueueInPlace(ctx, kindMoveEnv, lock, string(o.withOrg(ctx, b)), at)
	}
	if err != nil {
		slog.Warn("move: parked move not cancelled", "move", p.MoveID, "err", err)
	}
}

// forgetBack drops what the copy back of a finished move kept: its "since",
// the volumes already back, and the stopped mark.
func (o *Orchestrator) forgetBack(ctx context.Context, moveID string) {
	id := move.BackID(strings.TrimSuffix(moveID, "-back"))
	for _, k := range []string{sinceKeyPrefix, landedKeyPrefix, stoppedKeyPrefix, partialKeyPrefix, oldCopyKeyPrefix} {
		if err := o.store.Settings.Delete(ctx, k+id); err != nil {
			slog.Warn("move: copy back note not removed", "move", id, "err", err)
		}
	}
}

// keepLanded notes that the volume slug is fully back on the old node.
func (o *Orchestrator) keepLanded(ctx context.Context, backID, slug string) error {
	have, _, err := o.store.Settings.Get(ctx, landedKeyPrefix+backID)
	if err != nil {
		return err
	}
	if slices.Contains(strings.Fields(have), slug) {
		return nil
	}
	return o.store.Settings.Set(ctx, landedKeyPrefix+backID, strings.TrimSpace(have+" "+slug))
}

// Wrote is move.Env: a container that holds data ran on nodeID. The durable
// mark markDataStart wrote answers first, and survives a panel restart. Else
// only an env that Start already named nodeID the node of can have run there.
// A tile holds data when it is operated or mounts a volume (a line that does
// not parse counts); a container that exists in any state but "created" has
// run. An error is "cannot tell", which the flow takes as yes.
func (e moveEnv) Wrote(ctx context.Context, envID, nodeID string) (bool, time.Time, error) {
	o := e.o
	if id := move.MoveID(ctx); id != "" {
		v, ok, err := o.store.Settings.Get(ctx, ranKeyPrefix+id)
		if err != nil {
			return false, time.Time{}, err
		}
		if ok {
			at, _ := time.Parse(time.RFC3339Nano, v)
			return true, at, nil
		}
	}
	env, err := o.store.Environments.Get(ctx, envID)
	if err != nil {
		return false, time.Time{}, err
	}
	if env.NodeID != nodeID {
		return false, time.Time{}, nil
	}
	ts, err := o.tiles.List(ctx, envID)
	if err != nil {
		return false, time.Time{}, err
	}
	nctx := docker.WithNode(ctx, nodeID)
	var ran bool
	var since time.Time
	for _, t := range ts {
		if !tileHoldsVolume(t) {
			continue
		}
		cs, err := o.tiles.Replicas(nctx, t)
		if err != nil {
			return false, time.Time{}, err
		}
		runs, err := o.tiles.Role(nctx, t, "run") // a function's run writes too
		if err != nil {
			return false, time.Time{}, err
		}
		for _, c := range append(cs, runs...) {
			if c.State == "created" {
				continue
			}
			ran = true
			d, err := o.tiles.Inspect(nctx, c.ID)
			if err != nil {
				continue // the time stays unknown; it ran
			}
			if at, err := time.Parse(time.RFC3339Nano, d.Started); err == nil && !at.IsZero() && at.Year() > 1 && (since.IsZero() || at.Before(since)) {
				since = at
			}
		}
	}
	return ran, since, nil
}

func tileHoldsVolume(t store.Tile) bool {
	if t.Kind == tile.Operated {
		return true
	}
	for _, l := range tile.Lines(t.Volumes) {
		if m, err := tile.ParseMount(strings.TrimSpace(l)); err != nil || m.Kind == tile.MountVolume {
			return true
		}
	}
	return false
}

// ---- the held state ----

// heldCopyBack is the env's copy back that has not reached starting: the env
// is stopped for data, and the old node's copy must not start. It also holds
// in starting while the env is still recorded on the new node (Start failed
// before it set the node): a deploy there would run on the new node and the
// next start would run the older copy.
func (o *Orchestrator) heldCopyBack(ctx context.Context, envID string) (store.EnvMove, bool, error) {
	ms, err := o.store.Moves.ListByEnv(ctx, envID)
	if err != nil {
		return store.EnvMove{}, false, err
	}
	var env store.Environment
	haveEnv := false
	i := slices.IndexFunc(ms, func(m store.EnvMove) bool {
		if move.Holding(m) {
			return true
		}
		if !move.IsBack(m) || m.Phase != move.Starting {
			return false
		}
		if !haveEnv {
			env, err = o.store.Environments.Get(ctx, envID)
			haveEnv = true
		}
		return err != nil || env.NodeID == m.FromNode
	})
	if err != nil {
		return store.EnvMove{}, false, err
	}
	if i < 0 {
		return store.EnvMove{}, false, nil
	}
	return ms[i], true, nil
}

// copyBackGate is the one check every start path asks (deploy, promote, sync,
// start, restart, a manual or cron run, an image-watch deploy and the member
// healer, through runGateEnv, runGateTile, gateEnv and startMember). While it
// holds, a start would run the old node's stale copy, or deploy on the new
// node, which is where the env is still recorded.
// A read that fails refuses too.
func (o *Orchestrator) copyBackGate(ctx context.Context, envID string) error {
	_, held, err := o.heldCopyBack(ctx, envID)
	if err != nil {
		return err
	}
	if held {
		return errs.Refusedf("A move failed and is copying this env's data back. The env stays stopped until it is done.")
	}
	return nil
}

// movingGate is the run-time check of every job that would start or deploy
// containers of the env: a job queued before a move (or before a boot's
// rollback) must not start them on the node the move is leaving or reaching.
// Only the move's own job starts containers while its row is unfinished, and
// it never asks this gate. Leftovers (cleaning) are no reason to wait.
func (o *Orchestrator) movingGate(ctx context.Context, envID string) error {
	ms, err := o.store.Moves.ListByEnv(ctx, envID)
	if err != nil {
		return err
	}
	// a copy back is copyBackGate's, and once it starts the old side it may run
	// before the stop (queued, syncing) the env still runs whole on its node
	stopped := []string{move.Stopping, move.Copying, move.Final, move.Starting}
	if slices.ContainsFunc(ms, func(m EnvMove) bool { return !move.IsBack(m) && slices.Contains(stopped, m.Phase) }) {
		return errs.Conflictf("This environment is moving. Try again when the move is done.")
	}
	return nil
}

// volumeCopyBackGate is copyBackGate for a write into a volume: an env volume
// of a held env is refused (a restore or a wipe would destroy the newer data
// the copy back is about to carry home). Reading backups goes on.
func (o *Orchestrator) volumeCopyBackGate(ctx context.Context, v store.Volume) error {
	if v.ScopeKind != "env" {
		return nil
	}
	return o.copyBackGate(ctx, v.ScopeID)
}

// moveJobLive: a move-env job of the env is queued, running or parked.
func (o *Orchestrator) moveJobLive(ctx context.Context, envID string) bool {
	js, err := o.store.Jobs.ListTouching(ctx, []string{"env:" + envID}, string(kindMoveEnv), 50)
	if err != nil {
		return true // cannot tell: do not start a second one
	}
	return slices.ContainsFunc(js, func(j store.Job) bool { return job.Live(j.State) })
}

// refuseWhileMoving refuses a tile or volume made from outside a job while a move of the
// env is live: the move's locks were taken without it. A job (a promote, a
// push) holds the env lock, so it is let through.
func (o *Orchestrator) refuseWhileMoving(ctx context.Context, envID string) error {
	if jobs.IDOf(ctx) == "" && o.moveJobLive(ctx, envID) {
		return errs.Conflictf("This environment is moving. Add it when the move is done.")
	}
	return nil
}

// CopyBackStatus is what the screen needs of an env stopped by a failed copy
// back.
type CopyBackStatus struct {
	MoveID string
	// Phase is where the copy back stands: stopping, final (the copy itself).
	Phase string
	// Reason is why the move failed; Problem is why the copy back stopped, ""
	// while it runs or waits to run.
	Reason, Problem string
	// Since is when changes on the new node began: StartOldCopy loses what
	// they wrote after it. The time Starting began when that is not known.
	Since time.Time
	// Partial: the copy had begun, so the old copy may be part updated.
	Partial bool
	// Newer are the volumes already fully back on the old node: they hold
	// the newer data while the others still hold the old. StartOldCopy would
	// start a mix of the two.
	Newer []string
	// Running: a move job is queued or running for it.
	Running bool
	// NewNode and OldNode are node names: where the data is, and where it
	// would go back.
	NewNode, OldNode string
}

// EnvCopyBack is the env's held copy back, nil when there is none.
func (o *Orchestrator) EnvCopyBack(ctx context.Context, envID string) (*CopyBackStatus, error) {
	b, held, err := o.heldCopyBack(ctx, envID)
	if err != nil || !held {
		return nil, err
	}
	got, _, _ := o.store.Settings.Get(ctx, landedKeyPrefix+b.ID)
	s := &CopyBackStatus{MoveID: b.ID, Newer: strings.Fields(got), Phase: b.Phase, Problem: b.Error, Partial: b.Phase != move.Stopping, Running: o.moveJobLive(ctx, envID)}
	name := o.nodeNamer(ctx)
	s.NewNode, s.OldNode = name(b.FromNode), name(b.ToNode)
	orig, err := o.store.Moves.Get(ctx, strings.TrimSuffix(b.ID, "-back"))
	if err == nil {
		s.Reason, s.Since = orig.Error, orig.StartedAt
	}
	if v, ok, err := o.store.Settings.Get(ctx, sinceKeyPrefix+b.ID); err == nil && ok {
		if at, err := time.Parse(time.RFC3339Nano, v); err == nil {
			s.Since = at
		}
	}
	if s.Running {
		s.Problem = ""
	}
	return s, nil
}

// StartOldCopy (owner) is the way out of a copy back that cannot finish, the
// new node being dead: it skips the copy and starts the env on the old node
// from the data that node has. Whatever the new node wrote since is lost;
// confirm is the env slug and backID the copy back row the screen showed
// (CopyBackStatus.MoveID). Only an env held by a copy back that is not running
// qualifies. The new node's containers are removed by the same row once it
// answers again (see resumeCleaning).
func (o *Orchestrator) StartOldCopy(ctx context.Context, by *Principal, envID, confirm, backID string) (Job, error) {
	if by == nil {
		return Job{}, errs.ErrRefused
	}
	e, err := o.store.Environments.Get(ctx, envID)
	if err != nil {
		return Job{}, err
	}
	b, held, err := o.heldCopyBack(ctx, envID)
	if err != nil {
		return Job{}, err
	}
	if !held {
		return Job{}, errs.Conflictf("This env is not waiting for a copy back.")
	}
	if confirm != e.Slug {
		return Job{}, errs.Invalidf("confirm", "Type %s to confirm.", e.Slug)
	}
	if backID == "" { // an older stkr sends none
		return Job{}, errs.Conflictf("Update stkr: this panel needs the newer stkr to start the old copy.")
	}
	if backID != b.ID { // the data the screen showed is not the data this would discard
		return Job{}, errs.Conflictf("This is not the copy back you saw. Look again.")
	}
	if o.moveJobLive(ctx, envID) {
		return Job{}, errs.Conflictf("The copy back is still running. Wait for it to stop, then try again.")
	}
	row, err := o.moveFlow().StartOldCopy(ctx, b.ID)
	if err != nil {
		return Job{}, err
	}
	if err := o.store.Settings.Set(ctx, oldCopyKeyPrefix+b.ID, "1"); err != nil {
		return Job{}, err
	}
	detail := fmt.Sprintf("%s -> %s phase=%s", b.FromNode, b.ToNode, b.Phase)
	if s, err := o.EnvCopyBack(ctx, envID); err == nil && s != nil && len(s.Newer) > 0 {
		detail += " newer=" + strings.Join(s.Newer, ",") // the old side starts with a mix of the two
	}
	o.pmAudit(ctx, by, auditStartOldCopy, "env", envID, detail)
	return o.enqueueMoveWas(ctx, row, by.User.ID, by.KeyID, o.moveWas(ctx, row))
}

// resumeCleaning queues the moves that wait to remove containers from a node
// that did not answer (a copy back sent the env home, or a move finished
// while its old node was down) the moment that node is back, so what it
// restarted at boot does not run next to the env's real copy.
func (o *Orchestrator) resumeCleaning(ctx context.Context, nodeID string) {
	o.runPendingCleanups(ctx, nodeID)
	ms, err := o.store.Moves.ListUnfinished(ctx)
	if err != nil {
		slog.Warn("moves: cleaning not resumed", "node", nodeID, "err", err)
		return
	}
	for _, m := range ms {
		if m.Phase != move.Cleaning || m.FromNode != nodeID || o.moveJobLive(ctx, m.EnvID) {
			continue
		}
		if _, err := o.enqueueMoveWas(ctx, m, "", "", o.moveWas(ctx, m)); err != nil {
			slog.Warn("moves: cleaning not resumed", "move", m.ID, "err", err)
		}
	}
}

// ---- kept volumes ----

// nodeWhere names a node in a refusal the way a member sees it: the
// placement that stands on it, else the node.
func (o *Orchestrator) nodeWhere(ctx context.Context, nodeID string) string {
	if ps, err := o.store.Placements.ListByNode(ctx, nodeID); err == nil && len(ps) > 0 {
		return ps[0].Name
	}
	return o.nodeNamer(ctx)(nodeID)
}

// ---- plans ----

// moveRate is how fast the final pass reads and writes: it checksums every
// byte of every volume with the env stopped.
// ponytail: one rate for every disk and link; measure it if the estimate misleads.
const moveRate = 100 << 20

// pmDowntimeBytes is the downtime shown in plans: 5 s plus 5 s per tile, plus
// the volume bytes at moveRate. bytes < 0 is unknown size: "at least".
func pmDowntimeBytes(tiles int, bytes int64) string {
	secs := 5 + 5*tiles
	if bytes > 0 {
		secs += int((bytes + moveRate - 1) / moveRate)
	}
	lead := "about"
	if bytes < 0 {
		lead = "at least"
	}
	if secs >= 120 {
		return fmt.Sprintf("%s %d min", lead, (secs+30)/60)
	}
	return fmt.Sprintf("%s %d s", lead, secs)
}

// pmHostWarnings is one line per host path the envs mount: a host mount is
// never copied, so the target must already have it.
func (o *Orchestrator) pmHostWarnings(ctx context.Context, envIDs []string, to string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, id := range envIDs {
		ts, err := o.store.Tiles.ListByEnv(ctx, id)
		if err != nil {
			return nil, err
		}
		for _, t := range ts {
			for _, l := range tile.Lines(t.Volumes) {
				m, err := tile.ParseMount(strings.TrimSpace(l))
				if err != nil || m.Kind != tile.MountHost || seen[m.Host] {
					continue
				}
				seen[m.Host] = true
				out = append(out, fmt.Sprintf("%s is not copied. %s must already have it.", m.Host, to))
			}
		}
	}
	return out, nil
}

// versionMismatch says which of the nodes runs another stackr than the panel
// (a worker's firewall rules may be ordered the other way), "" when none. The
// plan asks leniently (nothing known is nothing wrong); a job that is about
// to copy asks strictly: a worker with no version facts counts as a mismatch.
func (o *Orchestrator) versionMismatch(ctx context.Context, ids []string, nm pmNames, strict bool) string {
	var out []string
	for _, id := range ids {
		n, err := o.store.Nodes.Get(ctx, id)
		if err != nil || n.Role != node.Worker {
			continue
		}
		f := o.reportedFacts(ctx, n)
		switch {
		case f == nil && strict:
			out = append(out, fmt.Sprintf("%s runs stackr (version unknown), the panel runs %s. Put both on the same version first.", nm.label(id), o.cfg.Version))
		case f != nil && o.workerBehind(n, f):
			v := cmp.Or(f.Version, "(version unknown)")
			out = append(out, fmt.Sprintf("%s runs stackr %s, the panel runs %s. Put both on the same version first.", nm.label(id), v, o.cfg.Version))
		}
	}
	return strings.Join(out, " ")
}

// moveVersionGate is the plan's version check again where the copy runs (a
// resume, a Try again, a copy back's Try again): the build may have changed
// since the plan. nil when the move copies nothing now.
func (o *Orchestrator) moveVersionGate(ctx context.Context, m EnvMove) error {
	copies := !move.IsBack(m) && slices.Contains([]string{move.Queued, move.Syncing, move.Stopping, move.Copying, move.Final}, m.Phase) ||
		move.IsBack(m) && slices.Contains([]string{move.Stopping, move.Copying, move.Final}, m.Phase)
	if !copies {
		return nil
	}
	vols, err := o.pmVolumes(ctx, m.EnvID)
	if err != nil || len(vols) == 0 {
		return err
	}
	if msg := o.versionMismatch(ctx, []string{m.ToNode, m.FromNode}, o.pmNodeNames(ctx), true); msg != "" {
		return errs.Conflictf("%s", msg)
	}
	return nil
}
