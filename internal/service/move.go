package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/tarball"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/imgcopy"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/image"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/regfront"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Moving an env between nodes: flow/move does the phases, this file gives it
// its hands. Flows may not call flows, so deploy is reached through moveEnv,
// built here from the leaves and the orchestrator's own deploy and proxy sync.

// EnvMove is a row of env_moves.
type EnvMove = store.EnvMove

type moveJob struct {
	MoveID string `json:"move_id"`
	EnvID  string `json:"env_id"`
	By     string `json:"by,omitempty"`
	KeyID  string `json:"key_id,omitempty"`
	// Was is the env's placement before this move took it; a rollback puts it
	// back. nil = the move did not change it (a placement repoint's own).
	Was *string `json:"was,omitempty"`
	// keep: this run ended the row without a rollback of the env's own, so
	// the placement stays as it is (the env runs on the node it is on).
	keep bool
}

// moveFlow is the flow wired to this orchestrator; it holds no state of its
// own (the rows are the state), so it is cheap to build per call.
func (o *Orchestrator) moveFlow() *move.Flow {
	return &move.Flow{Moves: o.store.Moves, Nodes: moveNodes{o}, Env: moveEnv{o}, EnsureRsync: o.helperReady, Open: o.openRsync, Remember: o.rememberSince, Landed: o.keepLanded, Rolling: o.markRolling, Legacy: o.legacyBack, NodeName: func(ctx context.Context, id string) string { return o.nodeNamer(ctx)(id) }}
}

// rsyncDockerfile is the live-move helper. The controller builds it once
// (its own internet only) and pushes it to the cluster registry; nodes pull
// it loaded from there. The label is how uninstall --purge finds it.
const rsyncDockerfile = "FROM alpine:3\nLABEL stackr.image=rsync\nRUN apk add --no-cache rsync\n"

// rsyncSteps puts move.RsyncImage in the registry: there already = done,
// else push the controller's local copy, building it first if missing.
type rsyncSteps struct {
	inRegistry func(context.Context) (bool, error)
	local      func(context.Context) bool
	build      func(context.Context) error
	push       func(context.Context) error
}

func (s rsyncSteps) ensure(ctx context.Context) error {
	if ok, err := s.inRegistry(ctx); err != nil || ok {
		return err
	}
	if !s.local(ctx) {
		if err := s.build(ctx); err != nil {
			return fmt.Errorf("build: %w", err)
		}
	}
	return s.push(ctx)
}

func (o *Orchestrator) rsyncSteps() rsyncSteps {
	ref := move.RsyncImage
	repo, tag, _ := strings.Cut(strings.TrimPrefix(ref, "localhost:"+installspec.RegistryPort+"/"), ":")
	return rsyncSteps{
		inRegistry: func(ctx context.Context) (bool, error) {
			dg, err := o.regs.Resolve(ctx, repo, tag)
			if err != nil {
				return false, fmt.Errorf("registry: %w", err)
			}
			return dg != "", nil
		},
		local: func(ctx context.Context) bool {
			ctx, err := o.withController(ctx)
			if err != nil {
				return false
			}
			_, err = o.docker.LocalDigest(ctx, ref)
			return err == nil
		},
		build: func(ctx context.Context) error {
			dir, err := os.MkdirTemp(o.cfg.DataDir, "rsync-build-")
			if err != nil {
				return err
			}
			defer func() { _ = os.RemoveAll(dir) }()
			df := filepath.Join(dir, "Dockerfile")
			if err := os.WriteFile(df, []byte(rsyncDockerfile), 0o644); err != nil {
				return err
			}
			ctx, err = o.withController(ctx)
			if err != nil {
				return err
			}
			_, err = o.images.Build(ctx, image.System, dir, df, ref, nil, io.Discard)
			return err
		},
		push: func(ctx context.Context) error {
			leave, err := o.regs.Hold(ctx)
			if err != nil {
				return err
			}
			defer leave()
			cctx, err := o.withController(ctx)
			if err != nil {
				return err
			}
			if _, err := o.pushLocal(cctx, ref); err != nil {
				return err
			}
			// the push went past the front, so write the system row here
			o.registryPushed(ctx, regfront.Pushed{Repo: repo, Reference: tag, Kind: regfront.KindNode})
			return nil
		},
	}
}

// pushLocal copies a localhost:5000/<repo>:<tag> image from the Docker of
// ctx's node into the cluster registry over the registry's socket: the
// node's Docker saves it (a worker's over its link), the controller writes
// it. No node ever writes to the registry itself. The caller holds the gate
// (Hold). Returns what the registry now holds.
func (o *Orchestrator) pushLocal(ctx context.Context, ref string) (imgcopy.Result, error) {
	// One at a time: each sizes its cap from the disk free now.
	// ponytail: serial pushes; a shared byte budget if builds queue on it.
	pushMu.Lock()
	defer pushMu.Unlock()
	t, err := name.NewTag(ref, name.Insecure)
	if err != nil {
		return imgcopy.Result{}, err
	}
	f, err := os.CreateTemp(o.cfg.DataDir, "push-*.tar")
	if err != nil {
		return imgcopy.Result{}, err
	}
	path := f.Name()
	defer func() { _ = os.Remove(path) }()
	// Into a file: the tarball reader opens it once per layer. At most half
	// the controller's free disk: the registry's copy needs the rest, and a
	// tenant's build must not fill the disk the cluster runs on.
	var w io.Writer = f
	if free, _ := o.dataDirDisk(); free > 0 {
		w = &capped{w: f, left: int64(free / 2)} //nolint:gosec // a disk size, never near the limit
	}
	err = o.docker.Save(ctx, ref, w)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return imgcopy.Result{}, err
	}
	img, err := tarball.ImageFromPath(path, &t)
	if err != nil {
		return imgcopy.Result{}, fmt.Errorf("read %s: %w", ref, err)
	}
	dg, err := o.regs.Write(ctx, t.RepositoryStr(), t.TagStr(), img)
	if err != nil {
		return imgcopy.Result{}, fmt.Errorf("push %s: %w", ref, err)
	}
	res := imgcopy.Result{Digest: dg}
	if cf, err := img.ConfigFile(); err == nil {
		res.Platforms = []string{cf.Architecture}
	}
	if m, err := img.Manifest(); err == nil {
		res.Size = m.Config.Size
		for _, l := range m.Layers {
			res.Size += l.Size
		}
	}
	return res, nil
}

// enqueueMove locks the env and every tile it has, like a promote.
func (o *Orchestrator) enqueueMove(ctx context.Context, m EnvMove, by, keyID string) (Job, error) {
	return o.enqueueMoveWas(ctx, m, by, keyID, nil)
}

func (o *Orchestrator) enqueueMoveWas(ctx context.Context, m EnvMove, by, keyID string, was *string) (Job, error) {
	lock, err := o.moveLockSet(ctx, m)
	if err != nil {
		return Job{}, err
	}
	return o.enqueue(ctx, kindMoveEnv, moveJob{MoveID: m.ID, EnvID: m.EnvID, By: by, KeyID: keyID, Was: was}, lock...)
}

// moveLockSet is moveLocks of the env's tiles as they are now, plus a lock per
// volume of the env: a backup, restore or wipe of it must not overlap the copy.
func (o *Orchestrator) moveLockSet(ctx context.Context, m EnvMove) ([]string, error) {
	ts, err := o.tiles.List(ctx, m.EnvID)
	if err != nil {
		return nil, err
	}
	vs, err := o.store.Volumes.ListByScope(ctx, "env", m.EnvID)
	if err != nil {
		return nil, err
	}
	lock := moveLocks(m, ts)
	for _, v := range vs {
		lock = append(lock, "volume:"+v.ID)
	}
	return lock, nil
}

// moveLocks is a move's job locks: its env and tiles, and both nodes, whose
// rsync helpers publish fixed host ports (move.RsyncPort up): a live move
// copies onto the target, and a copy back (any move can need one, a cold one
// too) onto the source, so moves that share a node run one at a time.
func moveLocks(m EnvMove, ts []Tile) []string {
	// moving: is what a Move and promote waits on; "env:" would cancel the
	// queued promote of the env (flow/jobs supersedes by contained lock sets)
	lock := []string{"env:" + m.EnvID, movingKey(m.EnvID)}
	for _, t := range ts {
		lock = append(lock, t.ID)
	}
	for _, n := range []string{m.ToNode, m.FromNode} {
		if n != "" {
			lock = append(lock, "rsync-target:"+n)
		}
	}
	return lock
}

// resumeMoves queues a job for every move a restart cut off.
func (o *Orchestrator) resumeMoves(ctx context.Context) error {
	ms, err := o.moveFlow().Unfinished(ctx)
	if err != nil {
		return err
	}
	for _, m := range ms {
		if o.moveStopped(ctx, m.ID) { // its user stopped it: the way out is theirs
			continue
		}
		// Its job had not started and kept its place in the queue, ahead of the
		// promote that waits for it: a second one would land behind that promote.
		// (The runner failed the jobs the restart cut off before this runs.)
		if _, live := o.moveJobOf(ctx, m); live {
			continue
		}
		if o.cancelledByOlder(ctx, m) {
			o.markCancelled(ctx, m.ID)
		} else if why, ok := o.strandedByOlder(ctx, m); ok {
			o.markCancelledWhy(ctx, m.ID, why)
		}
		if _, err := o.enqueueMoveWas(ctx, m, "", "", o.moveWas(ctx, m)); err != nil {
			return fmt.Errorf("resume move %s: %w", m.ID, err)
		}
	}
	return nil
}

// cancelledByOlder: v0.8.59 left a cancelled move unfinished, its env stopped
// and nothing but the job's own state to say so. This build marks or ends the
// row, so a move whose newest job was cancelled is such a leftover: its cancel
// is finished, the move never runs on. One whose env already is on the new
// node runs on: that is the shorter way to a running env. At starting with the
// env still on the old node it must not: what its owner started there since
// has newer data than the copy.
func (o *Orchestrator) cancelledByOlder(ctx context.Context, m EnvMove) bool {
	if move.IsBack(m) || m.Phase == move.Cleaning {
		return false
	}
	if m.Phase == move.Starting {
		if e, err := o.store.Environments.Get(ctx, m.EnvID); err != nil || e.NodeID != m.FromNode {
			return false
		}
	}
	js, err := o.store.Jobs.ListTouching(ctx, []string{"env:" + m.EnvID}, string(kindMoveEnv), 50)
	if err != nil {
		return false
	}
	var newest time.Time
	for _, j := range js { // newest first
		var p moveJob
		if json.Unmarshal([]byte(j.Payload), &p) != nil || p.MoveID != m.ID {
			continue
		}
		if newest.IsZero() {
			newest = j.CreatedAt
		}
		if !j.CreatedAt.Equal(newest) {
			return false
		}
		if j.State == job.Cancelled { // the job that does a cancel shares the cancelled one's created_at
			return true
		}
	}
	return false
}

// strandedByOlder: an unfinished forward row with no job running it and no
// mark (its user did not stop it, a cancel is not recorded) was left by a
// build that died or lost its job. The old side may have run and taken
// writes since, so no phase goes on from the copy: the row ends on the old
// node with the reason it names (cut before the rollback's own) and waits for
// Try again. Not so at cleaning (the move is done), a copy back, or starting
// with the env already on the target: that runs on.
func (o *Orchestrator) strandedByOlder(ctx context.Context, m EnvMove) (string, bool) {
	if move.IsBack(m) || m.Phase == move.Cleaning || o.moveCancelled(ctx, m.ID) {
		return "", false
	}
	if m.Phase == move.Starting && !o.rollingBack(ctx, m.ID) { // a cut rollback ends on the old node whatever the env says
		if e, err := o.store.Environments.Get(ctx, m.EnvID); err != nil || e.NodeID != m.FromNode {
			return "", false
		}
	}
	why, _, _ := strings.Cut(m.Error, "; rollback: ")
	if why == "" {
		why = "the move was cut off before it finished"
	}
	return why, true
}

// markLostWrites: a forward row at starting with the env on the new node, no
// mark of what ran there and no access note is an older build's failed
// rollback. The target's volume may hold the newest writes: "cannot tell" = it
// wrote, so a failure or a cancel copies back.
func (o *Orchestrator) markLostWrites(ctx context.Context, m EnvMove) error {
	if move.IsBack(m) || m.Phase != move.Starting {
		return nil
	}
	e, err := o.store.Environments.Get(ctx, m.EnvID)
	if err != nil || e.NodeID != m.ToNode {
		return err
	}
	for _, k := range []string{ranKeyPrefix, accessKeyPrefix} {
		if _, ok, err := o.store.Settings.Get(ctx, k+m.ID); err != nil || ok {
			return err
		}
	}
	ts, err := o.tiles.List(ctx, m.EnvID)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(ts, tileHoldsVolume) {
		return o.markRanAt(ctx, m.ID, m.StartedAt) // when the target may have started: no later than the move
	}
	return nil
}

// restopStartingRow: a forward row at starting with the env still on the old
// node may have been started there since, so the target must not start from
// the copy. The row goes back to the copy, which stops the env and copies
// again first.
func (o *Orchestrator) restopStartingRow(ctx context.Context, m EnvMove) error {
	if move.IsBack(m) || m.Phase != move.Starting {
		return nil
	}
	e, err := o.store.Environments.Get(ctx, m.EnvID)
	if err != nil || e.NodeID != m.FromNode {
		return err
	}
	m.Phase = move.Copying
	if m.Live {
		m.Phase = move.Final
	}
	return o.store.Moves.Update(ctx, m)
}

// runMove is the "move-env" job. Every rsync pass admits its source node to
// its target's rsync ports while it runs (the flow's Open).
func (o *Orchestrator) runMove(ctx context.Context, r *jobs.Run, p moveJob) error {
	ctx, err := o.withController(ctx)
	if err != nil {
		return err
	}
	f := o.moveFlow()
	m, err := o.store.Moves.Get(ctx, p.MoveID)
	if err != nil {
		return err
	}
	// Tiles and volumes made since the enqueue are locked now; a job already
	// running on one of them is waited for, then the row is read again.
	lock, err := o.moveLockSet(ctx, m)
	if err != nil {
		return err
	}
	if err := r.LockWait(ctx, lock...); err != nil {
		return err
	}
	if m, err = o.store.Moves.Get(ctx, p.MoveID); err != nil {
		return err
	}
	if err := o.markLostWrites(ctx, m); err != nil { // before a cancel can roll back
		return err
	}
	// First, under the move's locks: a cancel a restart or a parked job left
	// unfinished is done here, never run on (resumeMoves and a Try again both
	// queue this job).
	if !move.IsBack(m) && o.moveCancelled(ctx, m.ID) {
		return o.finishCancel(ctx, f, r, p)
	}
	if err := o.restopStartingRow(ctx, m); err != nil {
		return err
	}
	o.dropRolling(ctx, m.ID) // a run that goes on is no cut rollback any more
	if verr := o.moveVersionGate(ctx, m); verr != nil {
		if move.IsBack(m) {
			return verr // the copy back stays where it is: Try again once both run one build
		}
		m, err = f.Rollback(ctx, m, verr, r.Log)
		return o.moveTail(ctx, p, m, err)
	}
	if !move.IsBack(m) && m.Phase == move.Queued {
		// a second press queued behind one that moved the env: nothing is on this node to copy
		if e, err := o.store.Environments.Get(ctx, m.EnvID); err == nil && e.NodeID != m.FromNode {
			m, err = f.Rollback(ctx, m, errors.New("The env is no longer on the node this move started from. Try again."), r.Log) //nolint:staticcheck // shown as is
			p.keep = true
			return o.moveTail(ctx, p, m, err)
		}
	}
	if m.Phase == move.Queued {
		o.auditMove(ctx, securitylog.MoveStart, p, m, "")
	}
	o.moveRuns(ctx, p.MoveID)
	if m.Phase == move.Queued || m.Phase == move.Syncing {
		// Nothing has stopped yet: a grant revoked since the move was asked
		// for ends it here, rolled back with the reason, never mid way.
		gerr := o.moveAccessGate(ctx, m.EnvID)
		if gerr == nil {
			// The env still runs: this is what it may be started with again if
			// the move has to put it back. Never written once it stopped.
			gerr = o.recordAccess(ctx, strings.TrimSuffix(m.ID, "-back"), m.EnvID)
		}
		if gerr != nil {
			m, err = f.Rollback(ctx, m, gerr, r.Log)
			return o.moveTail(ctx, p, m, o.plainApproval(ctx, p.EnvID, err))
		}
	}
	m, err = f.Run(context.WithValue(ctx, moveLogKey{}, r.Log), p.MoveID, r.Log)
	if errors.Is(context.Cause(ctx), jobs.ErrCancelled) && !moveEnded(m) {
		// The cancel itself is a normal job (the Ended hook queues it, runMove
		// does it first under the move's locks, on a context a second cancel
		// ends). The mark makes a restart or a Try again in between do it too;
		// a copy back stays where it is, and its stop mark is written here, as
		// before, so no restart in between resumes it.
		if move.IsBack(m) {
			o.stopBack(context.WithoutCancel(ctx), p.MoveID)
		} else {
			o.markCancelled(context.WithoutCancel(ctx), p.MoveID)
		}
		if err == nil {
			err = jobs.ErrCancelled
		}
		return err
	}
	return o.moveTail(ctx, p, m, o.plainApproval(ctx, p.EnvID, err))
}

// finishCancel ends a move its user cancelled (see runMove). The mark goes
// once the attempt ended, also a failed one, so a later Try again runs the
// move; a restart before that finds the mark and does the cancel again.
func (o *Orchestrator) finishCancel(ctx context.Context, f *move.Flow, r *jobs.Run, p moveJob) error {
	dctx := context.WithoutCancel(ctx)
	m, err := o.cancelMove(ctx, f, p.MoveID, r.Log, EnvMove{}, nil)
	if m.ID == "" {
		return err
	}
	jobErr := err
	err = o.moveTail(dctx, p, m, o.plainApproval(dctx, p.EnvID, err))
	if cause := context.Cause(ctx); cause == nil || errors.Is(cause, jobs.ErrCancelled) {
		o.dropCancelled(dctx, p.MoveID) // a shutdown keeps it: the restart does the cancel again
	}
	if jobErr != nil && ctx.Err() != nil {
		return jobErr // a second cancel (or a shutdown): the job ends as such
	}
	if m.Phase == move.RolledBack && jobErr != nil {
		return nil // the cancel did what it was asked: the job is not a failure
	}
	return err
}

// moveTail is what a move leaves behind once its flow stopped: the audit row,
// the notes, the placement and the pins, unless a copy back still holds the env.
func (o *Orchestrator) moveTail(ctx context.Context, p moveJob, m EnvMove, err error) error {
	// A cancel (or a shutdown) that lands while the move ended by itself must
	// not skip the audit, the settle or the placement restore.
	ctx = context.WithoutCancel(ctx)
	// A copy back that is not done holds the env: the move has not finished.
	// (one at cleaning has put the old side back: only leftovers remain)
	if b, berr := o.store.Moves.Get(ctx, move.BackID(strings.TrimSuffix(p.MoveID, "-back"))); berr == nil && !moveEnded(b) && b.Phase != move.Cleaning {
		return err
	}
	// A copy back at cleaning has put the old side back: the original's tail
	// runs now (placement put back, repoint settled); the back row stays for
	// its leftovers, and its notes with it.
	keepNotes := false
	if move.IsBack(m) && m.Phase == move.Cleaning {
		if orig, oerr := o.store.Moves.Get(ctx, strings.TrimSuffix(m.ID, "-back")); oerr == nil && orig.Phase == move.RolledBack {
			m, keepNotes = orig, true
		}
	}
	if m.Phase == move.Done || m.Phase == move.RolledBack {
		cause := ""
		if err != nil {
			cause = err.Error()
		}
		if !keepNotes {
			o.auditMove(ctx, securitylog.MoveFinish, p, m, cause)
			o.forgetRan(ctx, m.ID)
			o.forgetBack(ctx, m.ID)
		}
	}
	if err == nil && m.Phase == move.Done {
		err = o.relinkMoved(ctx, m.EnvID, m.FromNode, m.ToNode)
	}
	if moveEnded(m) {
		o.closeDoors(ctx, m)
		if !p.keep {
			o.restorePlacementAfterRollback(ctx, p, m)
		}
	}
	if m.PlacementMoveID != nil && (m.Phase == move.Done || m.Phase == move.RolledBack) {
		if serr := o.placementMoveSettle(ctx, *m.PlacementMoveID, &m); serr != nil {
			slog.Warn("move: placement move not settled", "move", m.ID, "err", serr)
		}
	} else if m.PlacementMoveID == nil && moveEnded(m) {
		o.healPlacementMoves(ctx) // a repoint may wait for this env's placement
	}
	return err
}

func (o *Orchestrator) auditMove(ctx context.Context, action string, p moveJob, m EnvMove, cause string) {
	detail := fmt.Sprintf("%s -> %s live=%t phase=%s", m.FromNode, m.ToNode, m.Live, m.Phase)
	if cause != "" {
		detail += " error=" + cause
	}
	err := o.store.Tx(ctx, func(tx store.Tx) error {
		return audit(tx).Append(ctx, securitylog.Event{
			Action: action, ActorID: p.By, KeyID: p.KeyID,
			TargetKind: "env", TargetID: m.EnvID, Detail: detail,
		})
	})
	if err != nil {
		slog.Warn("move: audit row not written", "move", m.ID, "err", err)
	}
}

// portAllower is a node's firewall table (vip.Table; a worker's remote one).
type portAllower interface {
	AllowTCP(ctx context.Context, src string, lo, hi int, on bool) error
}

// openRsync admits the source node's address to the target's rsync ports and
// returns the undo. A table without a firewall (a test stub) admits nothing.
func (o *Orchestrator) openRsync(ctx context.Context, m EnvMove) (func(), error) {
	set, err := o.rsyncDoor(ctx, m)
	if err != nil {
		return nil, err
	}
	if err := set(true); err != nil {
		return nil, fmt.Errorf("open rsync ports on the target: %w", err)
	}
	return func() {
		if err := set(false); err != nil {
			slog.Warn("move: rsync ports left open on the target", "node", m.ToNode, "err", err)
		}
	}, nil
}

// rsyncDoor opens or closes m's rsync ports on its target; a repeat changes
// nothing, and the close works on a cancelled ctx.
func (o *Orchestrator) rsyncDoor(ctx context.Context, m EnvMove) (func(on bool) error, error) {
	vols, err := moveEnv{o}.Volumes(ctx, m.EnvID)
	if err != nil {
		return nil, err
	}
	src, err := moveNodes{o}.Addr(ctx, m.FromNode)
	if err != nil {
		return nil, err
	}
	tctx := docker.WithNode(ctx, m.ToNode)
	t, err := o.vipFor(tctx)
	if err != nil {
		return nil, err
	}
	fw, ok := t.(portAllower)
	if !ok || len(vols) == 0 {
		return func(bool) error { return nil }, nil
	}
	return func(on bool) error {
		if !on {
			tctx = context.WithoutCancel(tctx)
		}
		return fw.AllowTCP(tctx, src, move.RsyncPort, move.RsyncPort+len(vols)-1, on)
	}, nil
}

// closeDoors closes both directions of an ended move: a crash between a pass's
// open and close leaves one, and a resume that fails before its next pass
// would never close it.
func (o *Orchestrator) closeDoors(ctx context.Context, m EnvMove) {
	back := m
	back.FromNode, back.ToNode = m.ToNode, m.FromNode
	for _, d := range []EnvMove{m, back} {
		if set, err := o.rsyncDoor(ctx, d); err == nil {
			err = set(false)
			if err != nil {
				slog.Warn("move: rsync ports left open", "node", d.ToNode, "err", err)
			}
		}
	}
}

// moveNodes is move.Nodes over the router.
type moveNodes struct{ o *Orchestrator }

func (n moveNodes) Docker(nodeID string) (move.Docker, error) {
	return nodeDocker{n.o.docker, nodeID, n.o.volumes.EnsureNamed, n.o.volumes.HasFolder}, nil
}

// Addr is the node's WireGuard address, without a mask.
func (n moveNodes) Addr(ctx context.Context, nodeID string) (string, error) {
	nd, err := n.o.store.Nodes.Get(ctx, nodeID)
	if err != nil {
		return "", err
	}
	if t := transitOf(nd); t.IsValid() {
		return t.String(), nil
	}
	return "", errs.Conflictf("node %s has no WireGuard address", nd.Name)
}

// nodeDocker is one node's slice of the router: every call carries the node.
type nodeDocker struct {
	d      Docker
	id     string
	ensure func(ctx context.Context, nodeID, name string, labels map[string]string) error // the volume leaf's EnsureNamed
	folder func(ctx context.Context, nodeID, name string) (bool, error)                   // the volume leaf's HasFolder
}

// Kept says the node has the data of the volume: its Docker object, or the
// disk folder EnsureVolume would bind a new object to. Nothing is made.
func (n nodeDocker) Kept(ctx context.Context, name string) (bool, error) {
	found, _, err := n.d.VolumeDevice(n.c(ctx), name)
	if err != nil || found {
		return found, err
	}
	return n.folder(ctx, n.id, name)
}

func (n nodeDocker) c(ctx context.Context) context.Context { return docker.WithNode(ctx, n.id) }

func (n nodeDocker) EnsureVolume(ctx context.Context, name string, labels map[string]string) error {
	return n.ensure(ctx, n.id, name, labels)
}
func (n nodeDocker) InspectVolume(ctx context.Context, name string) (docker.VolumeInfo, error) {
	return n.d.InspectVolume(n.c(ctx), name)
}
func (n nodeDocker) VolumeDevice(ctx context.Context, name string) (bool, string, error) {
	return n.d.VolumeDevice(n.c(ctx), name)
}
func (n nodeDocker) EnsureTool(ctx context.Context) error { return n.d.EnsureTool(n.c(ctx)) }
func (n nodeDocker) TarVolume(ctx context.Context, name string, w io.Writer, live bool) error {
	return n.d.TarVolume(n.c(ctx), name, w, live)
}
func (n nodeDocker) UntarVolume(ctx context.Context, name string, src io.Reader) error {
	return n.d.UntarVolume(n.c(ctx), name, src)
}
func (n nodeDocker) Pull(ctx context.Context, ref, auth string, w io.Writer) error {
	return n.d.Pull(n.c(ctx), ref, auth, w)
}
func (n nodeDocker) LocalDigest(ctx context.Context, ref string) (string, error) {
	return n.d.LocalDigest(n.c(ctx), ref)
}
func (n nodeDocker) Run(ctx context.Context, spec docker.ContainerSpec) (string, error) {
	return n.d.Run(n.c(ctx), spec)
}
func (n nodeDocker) Wait(ctx context.Context, id string) (int, error) { return n.d.Wait(n.c(ctx), id) }
func (n nodeDocker) List(ctx context.Context, labels map[string]string) ([]docker.Container, error) {
	return n.d.List(n.c(ctx), labels)
}
func (n nodeDocker) StopRemove(ctx context.Context, id string) error {
	return n.d.StopRemove(n.c(ctx), id)
}

// moveLogKey carries the job's log to the env adapter (move.Env has no log).
type moveLogKey struct{}

func moveLog(ctx context.Context) io.Writer {
	if w, ok := ctx.Value(moveLogKey{}).(io.Writer); ok {
		return w
	}
	return io.Discard
}

// moveEnv is move.Env over the tile and environment leaves and flow/deploy.
type moveEnv struct{ o *Orchestrator }

func (e moveEnv) Volumes(ctx context.Context, envID string) ([]store.Volume, error) {
	vs, err := e.o.volumes.List(ctx, volume.Scope{Kind: "env", ID: envID})
	return slices.DeleteFunc(vs, func(v store.Volume) bool { return v.OrphanedAt != nil }), err
}

// Stop stops every replica of the env on the node it is on now, a paused one
// (a backup's) unpaused first.
func (e moveEnv) Stop(ctx context.Context, envID string) error {
	ts, err := e.o.tiles.List(ctx, envID)
	if err != nil {
		return err
	}
	for _, t := range ts {
		cs, err := e.o.tiles.Replicas(ctx, t)
		if err != nil {
			return err
		}
		// a function an on_deploy run left behind writes the volume too
		runs, err := e.o.tiles.Role(ctx, t, "run")
		if err != nil {
			return err
		}
		for _, c := range append(cs, runs...) {
			switch c.State {
			case "exited", "created", "dead": // anything else may write
				continue
			case "paused": // a backup's: Docker cannot end a paused process cleanly
				nctx, err := e.o.withTileNode(ctx, t.ID)
				if err == nil {
					err = e.o.tiles.Release(nctx, c.ID)
				}
				if err != nil {
					return fmt.Errorf("unpause %s: %w", t.Slug, err)
				}
			}
			if err := e.o.tiles.Stop(ctx, t.ID, c.ID); err != nil {
				return fmt.Errorf("stop %s: %w", t.Slug, err)
			}
		}
	}
	return nil
}

// Start makes nodeID the env's node (a fresh /24 from its range) and deploys
// every tile there, dependencies first, then re-publishes the proxy config
// and rebuilds every node's VIP table, which rewires links, ingress routes
// and exits; only nodeID's own table can fail it. A repeat redeploys.
func (e moveEnv) Start(ctx context.Context, envID, nodeID string) error {
	o := e.o
	plain := ctx // asks the grant alone
	id, restart := move.RestartOf(ctx)
	if restart { // the old copy again: only what it was checked for
		ctx = deploy.WithRestart(ctx, o.recordedAccess(ctx, id))
	}
	if cur, err := o.envNode(ctx, envID); err != nil {
		return err
	} else if cur != nodeID {
		if err := o.noStandbyOn(ctx, envID, nodeID); err != nil {
			return err
		}
		// the env's kept volumes stay where their data is
		if err := o.volumes.StampKept(ctx, envID, cur); err != nil {
			return err
		}
		if err := o.store.Environments.SetNode(ctx, envID, nodeID); err != nil {
			return err
		}
	}
	ts, err := o.tiles.List(ctx, envID)
	if err != nil {
		return err
	}
	log := moveLog(ctx)
	// the job's ctx names the node it started on; the deploy (image pulls
	// included) runs on the target
	ctx = docker.WithNode(ctx, nodeID)
	var done []string
	noteID := move.MoveID(ctx)
	if restart {
		noteID = id // a rollback skips the same tiles the move did
	}
	ran, noted := o.movedTiles(ctx, noteID)
	for _, t := range deployOrder(ts) {
		if noted && !ran[t.ID] { // never ran before the move: not started by it
			continue
		}
		_, _ = fmt.Fprintf(log, "deploying %s on the new node\n", t.Slug)
		tctx, err := o.markDataStart(ctx, t)
		if err != nil {
			return fmt.Errorf("deploy %s: %w", t.Slug, err)
		}
		if err := o.deploy.Redeploy(tctx, t.ID, log, nil); err != nil {
			return fmt.Errorf("deploy %s: %w", t.Slug, err)
		}
		done = append(done, t.ID)
	}
	if restart {
		o.restartedWithoutGrant(plain, envID)
	}
	if err := o.afterDeploy(ctx, done, true); err != nil {
		return err
	}
	if err := o.sync.Sync(ctx); err != nil {
		return fmt.Errorf("proxy sync: %w", err)
	}
	// The old copy is removed next: an ingress worker must route to the new
	// one first.
	o.waitProxyLanded(ctx, 15*time.Second)
	return o.rebuildVIPsOf(ctx, nodeID) // a node outside the move never fails it
}

// Remove drops the env's containers (and VIP rules) on nodeID, never its
// volumes; a node the env no longer lives on loses its network too.
func (e moveEnv) Remove(ctx context.Context, envID, nodeID string) error {
	o := e.o
	env, err := o.store.Environments.Get(ctx, envID)
	if err != nil {
		return err
	}
	ts, err := o.tiles.List(ctx, envID)
	if err != nil {
		return err
	}
	return o.teardownOn(ctx, env, ts, nodeID)
}

// teardownOn drops ts's containers (and VIP rules) on nodeID; a node the env
// does not live on loses its network too. A node with no row is already clean.
func (o *Orchestrator) teardownOn(ctx context.Context, env store.Environment, ts []store.Tile, nodeID string) error {
	if _, err := o.store.Nodes.Get(ctx, nodeID); errors.Is(err, errs.ErrNotFound) {
		return nil // a forgotten node holds nothing to clean
	}
	nctx := docker.WithNode(ctx, nodeID)
	// No Node on this leaf: it must act on nodeID, not on the env's node.
	leaf := tile.New(o.store.Tiles, o.docker, o.vip)
	for _, t := range ts {
		if err := leaf.Teardown(nctx, t, env.Network); err != nil {
			return fmt.Errorf("remove %s: %w", t.Slug, err)
		}
	}
	if cur, _ := o.envNode(ctx, env.ID); cur != nodeID {
		if err := o.docker.RemoveNetwork(nctx, env.Network); err != nil {
			slog.Warn("move: old network kept", "env", env.Slug, "node", nodeID, "err", err)
		}
	}
	return nil
}

// removeMoveLeftovers clears, before the env's tiles go, every other node an
// unfinished move row of the env names: the delete drops the row that would
// have cleaned them later. A node that does not answer keeps a note instead
// (keepCleanup), which its online hook works off.
func (o *Orchestrator) removeMoveLeftovers(ctx context.Context, env store.Environment, ts []store.Tile) error {
	ms, err := o.store.Moves.ListByEnv(ctx, env.ID)
	if err != nil {
		return err
	}
	done := map[string]bool{env.NodeID: true}
	for _, m := range ms {
		if moveEnded(m) {
			continue
		}
		for _, n := range []string{m.FromNode, m.ToNode} {
			if n == "" || done[n] {
				continue
			}
			done[n] = true
			if err := o.teardownOn(ctx, env, ts, n); err != nil {
				// a node that does not answer must not hold the delete: its
				// leftover is noted and removed when the node is back
				if kerr := o.keepCleanup(ctx, env, ts, n); kerr != nil {
					return errors.Join(err, kerr)
				}
				slog.Warn("move: leftover kept for the node's return", "env", env.Slug, "node", n, "err", err)
			}
		}
	}
	return nil
}

// deployOrder is the env's tiles operated first, then slices, then the rest,
// each group with depends_on first (a cycle keeps the stored order).
func deployOrder(ts []store.Tile) []store.Tile {
	pass := func(t store.Tile) int {
		switch t.Kind {
		case tile.Operated:
			return 0
		case tile.Slice:
			return 1
		}
		return 2
	}
	bySlug := map[string]store.Tile{}
	for _, t := range ts {
		bySlug[t.Slug] = t
	}
	var out []store.Tile
	seen := map[string]bool{}
	var visit func(t store.Tile)
	visit = func(t store.Tile) {
		if seen[t.Slug] {
			return
		}
		seen[t.Slug] = true
		for _, l := range tile.Lines(t.DependsOn) {
			if s, _, err := tile.ParseDep(l); err == nil {
				if d, ok := bySlug[s]; ok {
					visit(d)
				}
			}
		}
		out = append(out, t)
	}
	for p := range 3 {
		for _, t := range ts {
			if pass(t) == p {
				visit(t)
			}
		}
	}
	return out
}

// pushMu serialises pushLocal.
var pushMu sync.Mutex

// capped is a writer that refuses past left bytes.
type capped struct {
	w    io.Writer
	left int64
}

func (c *capped) Write(p []byte) (int, error) {
	if int64(len(p)) > c.left {
		return 0, errors.New("the image is larger than the controller's free disk allows")
	}
	c.left -= int64(len(p))
	return c.w.Write(p)
}

// relockMoveJobs gives every live move-env job the lock set of its move as it
// is now, before the runner starts: an older build queued them with fewer
// locks (no volumes, no node, no moving key), and the runner's own requeue of
// a running row keeps the row's set. Two moves of one env never wait on each
// other: they share env: and moving:, so the second queues behind the first.
func (o *Orchestrator) relockMoveJobs(ctx context.Context) {
	js, err := o.jobRows.List(ctx, job.Queued, job.Running, job.Waiting)
	if err != nil {
		slog.Warn("moves: job locks not rewritten", "err", err)
		return
	}
	for _, j := range js {
		var p moveJob
		if j.Kind != string(kindMoveEnv) || json.Unmarshal([]byte(j.Payload), &p) != nil {
			continue
		}
		m, err := o.store.Moves.Get(ctx, p.MoveID)
		if err != nil {
			continue
		}
		lock, err := o.moveLockSet(ctx, m)
		if err != nil {
			continue
		}
		j.LockSet = job.LockSet(lock...)
		if err := o.jobRows.SetLock(ctx, j); err != nil {
			slog.Warn("moves: job locks not rewritten", "job", j.ID, "err", err)
		}
	}
}
