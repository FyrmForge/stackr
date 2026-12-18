// Package move moves an env's volumes and containers from one node to
// another as a durable, phased job. Every phase is written to env_moves
// before its work starts, so Run on a half-done move resumes at that phase
// (every phase is safe to repeat).
//
// Cold: stop the env, stream each volume as a tar from the source node's
// Docker to the target's, start on the target.
// Live: rsync each volume while the env runs, stop, a second rsync pass with
// checksums, start on the target.
//
// Before the target starts, any failure rolls back: the env is started on
// the source again and the row ends rolled_back. If a container that holds a
// volume already ran on the target when Starting failed, its writes exist only
// there: the rollback first copies them back (back.go, a second row).
// After the start, the old containers are removed and the old volumes are kept
// (the operator deletes them); a failure there leaves the phase at cleaning
// with the error, and Run retries it.
//
// The flow holds no Docker handle of its own: the per-node handles and the
// env operations are injected (the orchestrator adapts the router and the
// tile leaves).
package move

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/regfront"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Phases, in order. A phase names the work to do (or in progress).
const (
	Queued     = "queued"
	Syncing    = "syncing" // live: rsync while running
	Stopping   = "stopping"
	Copying    = "copying" // cold: tar stream
	Final      = "final"   // live: checksum pass
	Starting   = "starting"
	Cleaning   = "cleaning" // started on the target; old containers go
	Done       = "done"
	RolledBack = "rolled_back"
)

// RsyncPort is the first host port a target helper publishes; volume i uses
// RsyncPort+i.
const RsyncPort = 8873

// Docker is the slice of one node's Docker handle the move uses.
type Docker interface {
	// EnsureVolume makes the volume on the node through the volume leaf, so a
	// disk volume is bound to its folder and never created as a plain one.
	EnsureVolume(ctx context.Context, name string, labels map[string]string) error
	InspectVolume(ctx context.Context, name string) (docker.VolumeInfo, error)
	EnsureTool(ctx context.Context) error
	TarVolume(ctx context.Context, name string, w io.Writer, live bool) error
	UntarVolume(ctx context.Context, name string, src io.Reader) error
	Pull(ctx context.Context, ref, auth string, w io.Writer) error
	LocalDigest(ctx context.Context, ref string) (string, error)
	Run(ctx context.Context, spec docker.ContainerSpec) (string, error)
	Wait(ctx context.Context, id string) (int, error)
	StopRemove(ctx context.Context, id string) error
	// List is the node's containers with the labels (helpers are found by
	// the move they carry, never rebuilt from the current volume list).
	List(ctx context.Context, labels map[string]string) ([]docker.Container, error)
	// Kept reports whether the node has the data of the volume name, asking
	// and making nothing: its Docker object, or the disk folder EnsureVolume
	// would bind it to.
	Kept(ctx context.Context, name string) (bool, error)
}

// Nodes resolves a node id: its Docker handle (lane W1's router) and the
// address other nodes reach it on (its WireGuard address).
type Nodes interface {
	Docker(nodeID string) (Docker, error)
	Addr(ctx context.Context, nodeID string) (string, error)
}

// Env is what the move needs done to the env itself.
type Env interface {
	// Volumes are the env's volumes, orphans excluded.
	Volumes(ctx context.Context, envID string) ([]store.Volume, error)
	// Stop stops every container of the env on the node it runs on now.
	Stop(ctx context.Context, envID string) error
	// Start starts the env on nodeID and makes that node its node. Safe to
	// repeat. On the target it is a full deploy-style start in the target's
	// range; on the source it is the rollback.
	Start(ctx context.Context, envID, nodeID string) error
	// Remove removes the env's containers on nodeID, never its volumes.
	Remove(ctx context.Context, envID, nodeID string) error
	// Wrote reports whether a container that holds a volume of the env ever
	// ran on nodeID, and since when (zero = unknown). An error means it cannot
	// be told; the flow then takes it as yes.
	Wrote(ctx context.Context, envID, nodeID string) (ran bool, since time.Time, err error)
}

type Flow struct {
	Moves store.MoveStore
	Nodes Nodes
	Env   Env
	Now   func() time.Time // nil = time.Now
	// EnsureRsync puts the rsync helper in the cluster registry (on the
	// controller) before a live move pulls it on both nodes; nil = skip.
	EnsureRsync func(ctx context.Context) error
	// Open admits m.FromNode to the rsync ports of m.ToNode for one pass and
	// returns the undo; nil = nothing to open.
	Open func(ctx context.Context, m store.EnvMove) (func(), error)
	// Remember keeps when changes on the target started (a copy back row's
	// "since"), for the screen that offers the way out; nil = skip.
	Remember func(ctx context.Context, backID string, since time.Time) error
	// Landed records that the volume slug is fully back on the source (a copy
	// back row's passes, one volume each); nil = skip.
	Landed func(ctx context.Context, backID, slug string) error
	// Rolling makes a rollback durable before it touches anything: a restart
	// that cuts it off must end the move on the old node, never run it
	// forward (the rollback rewrites the phase); nil = skip.
	Rolling func(ctx context.Context, moveID string) error
	// Legacy says a copy back row was made by a build that did not give its
	// passes their own partial folder (Remember is what marks the others);
	// nil = never.
	Legacy func(ctx context.Context, backID string) bool
	// NodeName words a node for a refusal; nil = its id.
	NodeName func(ctx context.Context, nodeID string) string
}

type moveKey struct{}

// WithMove is ctx carrying the id of the move whose work it is: Env.Start and
// Env.Wrote key what they record on it.
func WithMove(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, moveKey{}, id)
}

// MoveID is the id WithMove put in ctx, "" when none.
func MoveID(ctx context.Context) string {
	id, _ := ctx.Value(moveKey{}).(string)
	return id
}

type restartKey struct{}

// WithRestart marks an Env.Start that puts the old copy back (a rollback, a
// copy back) for the move id (the forward row's id, also for its copy back).
func WithRestart(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, restartKey{}, id)
}

// RestartOf is the move id WithRestart put in ctx.
func RestartOf(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(restartKey{}).(string)
	return id, ok
}

// RsyncImage is the live-move helper (alpine + rsync). Every node has it
// loaded from the cluster registry on the controller, so no node needs the
// internet.
var RsyncImage = "localhost:5000/" + regfront.SystemOrg + "/tools/rsync:1"

// Request is one move to begin.
type Request struct {
	EnvID, From, To string
	Live            bool
}

// beginMu makes Begin's check and insert one step (a Flow is made per call).
var beginMu sync.Mutex

// Begin writes the queued row. One unfinished move per env.
func (f *Flow) Begin(ctx context.Context, r Request) (store.EnvMove, error) {
	if r.From == r.To {
		return store.EnvMove{}, errs.Invalidf("node", "the env is already on that node")
	}
	beginMu.Lock()
	defer beginMu.Unlock()
	have, err := f.Moves.ListByEnv(ctx, r.EnvID)
	if err != nil {
		return store.EnvMove{}, err
	}
	for _, m := range have {
		switch {
		case ended(m.Phase):
		case m.Phase == Cleaning:
			// only leftovers remain on its old node: any other move may go on
			if r.To == m.FromNode {
				name := m.FromNode
				if f.NodeName != nil {
					name = f.NodeName(ctx, name)
				}
				return store.EnvMove{}, errs.Conflictf("Leftovers on %s are not removed yet. Try again in Runs on first.", name)
			}
		default:
			return store.EnvMove{}, errs.Conflictf("A move of this env has not finished. Open Runs on and use Try again.")
		}
	}
	m := store.EnvMove{
		ID: uuid.NewString(), EnvID: r.EnvID, FromNode: r.From, ToNode: r.To,
		Live: r.Live, Phase: Queued, StartedAt: f.now(),
	}
	return m, f.Moves.Create(ctx, m)
}

// Unfinished are the moves to hand to Run after a restart. An original whose
// copy back row exists is left out: running the back row settles it.
func (f *Flow) Unfinished(ctx context.Context) ([]store.EnvMove, error) {
	ms, err := f.Moves.ListUnfinished(ctx)
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for _, m := range ms {
		ids[m.ID] = true
	}
	return slices.DeleteFunc(ms, func(m store.EnvMove) bool { return !IsBack(m) && ids[BackID(m.ID)] }), nil
}

// Run drives the move from its recorded phase to done or rolled_back. A
// cancelled ctx stops it where it is (no rollback): the row says where, and
// Run again resumes. The returned error is the cause of a rollback, or of a
// cleaning failure.
func (f *Flow) Run(ctx context.Context, id string, log io.Writer) (store.EnvMove, error) {
	m, err := f.Moves.Get(ctx, id)
	if err != nil {
		return m, err
	}
	if IsBack(m) {
		return f.runBack(ctx, m, nil, log)
	}
	if !ended(m.Phase) { // a crash after the copy back row was made: never run the original again
		b, err := f.Moves.Get(ctx, BackID(m.ID))
		if err == nil {
			return f.runBack(ctx, b, nil, log)
		}
		if !errors.Is(err, errs.ErrNotFound) {
			return m, err
		}
	}
	resumed := true
	for !ended(m.Phase) {
		before := m.Phase
		err := error(nil)
		if resumed {
			err = f.restop(ctx, m)
			resumed = false
		}
		if err == nil {
			err = f.step(ctx, &m, log)
		}
		if err != nil {
			if ctx.Err() != nil {
				return m, errors.Join(context.Cause(ctx), err) // the runner sees why it was cut
			}
			if m.Phase == Cleaning {
				m.Error = err.Error()
				return m, errors.Join(err, f.Moves.Update(ctx, m))
			}
			return f.Rollback(ctx, m, err, log)
		}
		logf(log, "move %s: %s done\n", m.ID, before)
	}
	return m, nil
}

// restop stops the reading side again when a run enters at the copy: a node
// reboot, or someone starting tiles in the stuck env, may have started them
// since the row was written, and a copy of a running volume loses what is
// written after it. Stopping is safe to repeat.
func (f *Flow) restop(ctx context.Context, m store.EnvMove) error {
	if m.Phase != Copying && m.Phase != Final {
		return nil
	}
	return f.Env.Stop(ctx, m.EnvID)
}

// Rollback ends an unfinished move that has not started on the target:
// the env runs on the source again, the row ends rolled_back with cause. A
// move already past the target start cannot be rolled back.
func (f *Flow) Rollback(ctx context.Context, m store.EnvMove, cause error, log io.Writer) (store.EnvMove, error) {
	if m.Phase == Cleaning || ended(m.Phase) || IsBack(m) {
		return m, errs.Conflictf("the move already started on the target")
	}
	run := ctx
	ctx, stop := detach(ctx) // nothing ran on the target, or its writes are copied back below: a cancel does not leave the env stopped
	defer stop()
	logf(log, "move %s: rolling back: %v\n", m.ID, cause)
	var rerr error
	// Never the phase alone: a job queued before the cut may have started the
	// target since. Past the stop the target is asked and cleared; at starting
	// an unreadable target counts as written.
	if m.Phase == Starting || reachedStop(m) {
		// Writes made on the target exist only there. Cannot tell = they were.
		if ran, since, err := f.Env.Wrote(WithMove(ctx, m.ID), m.EnvID, m.ToNode); ran || err != nil && m.Phase == Starting {
			return f.copyBack(run, m, cause, since, log)
		}
	}
	if f.Rolling != nil {
		if err := f.Rolling(ctx, m.ID); err != nil {
			return m, errors.Join(cause, fmt.Errorf("rollback mark: %w", err))
		}
	}
	if reachedStop(m) {
		// ponytail: best effort, a partial target start is cleared by the next move's Start
		_ = f.Env.Remove(ctx, m.EnvID, m.ToNode)
	}
	f.dropHelpers(ctx, m)
	if reachedStop(m) {
		if m.Phase == Starting {
			// The old side may run and take writes before a later tile or the
			// proxy sync fails: a resume at starting would then start the
			// target from the older copy. The target never wrote here, so
			// every later run copies again (and stops the env first).
			m.Phase = Copying
			if m.Live {
				m.Phase = Final
			}
			rerr = f.Moves.Update(ctx, m)
		}
		if rerr == nil {
			rerr = f.Env.Start(WithRestart(ctx, m.ID), m.EnvID, m.FromNode)
		}
	}
	ctx = context.WithoutCancel(ctx) // how it ended is written even when the bound ran out
	if rerr != nil {
		m.Error = fmt.Sprintf("%v; rollback: %v", cause, rerr)
		return m, errors.Join(cause, rerr, f.Moves.Update(ctx, m))
	}
	now := f.now()
	m.Phase, m.FinishedAt = RolledBack, &now
	m.Error = ""
	if cause != nil {
		m.Error = cause.Error()
	}
	return m, errors.Join(cause, f.Moves.Update(ctx, m))
}

// Cancelled ends a move its user stopped (the job's context was cancelled
// for that, not for a panel shutdown, which leaves the row for a resume).
// Before the target started a data tile it rolls back, so the env runs on the
// old node; once data may have been written there it is a copy back, and in
// cleaning it finishes. A copy back that was stopped stays where it is: the
// old copy is never started by a cancel, and the env stays held until the
// way out (start the old copy, or try again) is taken. ctx is the cancel's
// own: the rollback's steps run detached from it, but a copy back it turns
// into ends with it (a second cancel), and is then resumed or held. why is
// the reason the row ends with, nil = the move was cancelled.
func (f *Flow) Cancelled(ctx context.Context, id string, why error, log io.Writer) (store.EnvMove, error) {
	dctx := context.WithoutCancel(ctx)
	m, err := f.Moves.Get(dctx, id)
	if err != nil || ended(m.Phase) || IsBack(m) {
		return m, err
	}
	if _, err := f.Moves.Get(dctx, BackID(m.ID)); err == nil {
		return m, nil // the copy back row is what is running: stays stopped
	}
	if m.Phase == Cleaning {
		return f.Run(dctx, id, log)
	}
	if why == nil { // a move nobody cancelled ends with its own reason
		why = errCancelled
	}
	return f.Rollback(ctx, m, why, log)
}

var errCancelled = errors.New("the move was cancelled")

func reachedStop(m store.EnvMove) bool {
	switch m.Phase {
	case Stopping, Copying, Final, Starting:
		return true
	}
	return false
}

func ended(phase string) bool { return phase == Done || phase == RolledBack }

// next is the phase after p in this move's variant.
func next(m store.EnvMove) string {
	order := []string{Queued, Stopping, Copying, Starting, Cleaning, Done}
	if m.Live {
		order = []string{Queued, Syncing, Stopping, Final, Starting, Cleaning, Done}
	}
	for i, p := range order {
		if p == m.Phase {
			return order[i+1]
		}
	}
	return Done
}

// step does the work of m.Phase, then records the next phase.
func (f *Flow) step(ctx context.Context, m *store.EnvMove, log io.Writer) error {
	var err error
	switch m.Phase {
	case Queued:
		err = f.prepare(ctx, *m)
	case Syncing:
		err = f.sync(ctx, m, false, log)
	case Stopping:
		err = f.Env.Stop(ctx, m.EnvID)
	case Copying:
		err = f.copyCold(ctx, m, log)
	case Final:
		err = f.sync(ctx, m, true, log)
	case Starting:
		if IsBack(*m) {
			err = f.stopReceivers(ctx, *m) // no receiver of the copy may write while the app opens the volume
			if err == nil {
				err = f.cleanTemp(ctx, *m) // leftovers of an aborted pass must not start with the data
			}
		}
		if err == nil {
			sctx := WithMove(ctx, m.ID)
			if IsBack(*m) {
				sctx = WithRestart(sctx, strings.TrimSuffix(m.ID, backSuffix)) // the old copy again
			}
			err = f.Env.Start(sctx, m.EnvID, m.ToNode)
		}
	case Cleaning:
		err = f.Env.Remove(ctx, m.EnvID, m.FromNode)
	}
	if err != nil {
		return err
	}
	m.Phase = next(*m)
	m.Error = ""
	if ended(m.Phase) {
		now := f.now()
		m.FinishedAt = &now
	}
	return f.Moves.Update(ctx, *m)
}

// prepare gets everything slow or fallible done while the env still runs:
// both nodes reachable, helper image pulled, target volumes created.
func (f *Flow) prepare(ctx context.Context, m store.EnvMove) error {
	src, dst, err := f.docks(m)
	if err != nil {
		return err
	}
	vols, err := f.Env.Volumes(ctx, m.EnvID)
	if err != nil {
		return err
	}
	if m.Live && f.EnsureRsync != nil {
		if err := f.EnsureRsync(ctx); err != nil {
			return fmt.Errorf("rsync helper: %w", err)
		}
	}
	if err := f.helpers(ctx, m, src, dst); err != nil {
		return err
	}
	for _, v := range vols {
		if err := ensureSource(ctx, src, dst, v); err != nil { // never copy an empty stand-in over real data
			return err
		}
		if err := dst.EnsureVolume(ctx, v.Name, volLabels(v)); err != nil {
			return err
		}
	}
	return nil
}

// helpers puts the copy helper's image on both nodes: the tar helpers' for a
// cold move, the rsync image (from the registry) for a live one.
func (f *Flow) helpers(ctx context.Context, m store.EnvMove, src, dst Docker) error {
	for _, d := range []Docker{src, dst} {
		if !m.Live {
			if err := d.EnsureTool(ctx); err != nil {
				return err
			}
			continue
		}
		if _, err := d.LocalDigest(ctx, RsyncImage); err == nil {
			continue
		}
		if err := d.Pull(ctx, RsyncImage, "", io.Discard); err != nil {
			return fmt.Errorf("pull %s: %w", RsyncImage, err)
		}
	}
	return nil
}

// ensureSource makes the source volume mountable by name, deciding BEFORE it
// makes anything: when the node has neither the volume nor a disk folder to
// rebind it to, and dst holds data (a size Docker cannot tell counts as
// data), the copy is refused and nothing is created, so a retry, or a crash
// at any point, finds the same refusal instead of an empty source that --delete
// would mirror over the only real copy. With nothing to lose on dst (a volume
// declared and never run) the empty one is made and the copy goes on.
func ensureSource(ctx context.Context, src, dst Docker, v store.Volume) error {
	kept, err := src.Kept(ctx, v.Name)
	if err != nil {
		return err
	}
	if !kept {
		// data on dst: a Docker object with a size, one whose size Docker
		// cannot tell, or a disk folder with no object (Kept)
		dkept, err := dst.Kept(ctx, v.Name)
		if err != nil {
			return err
		}
		info, err := dst.InspectVolume(ctx, v.Name)
		if dkept || !errors.Is(err, docker.ErrNotFound) && (err != nil || info.SizeBytes != 0) {
			return fmt.Errorf("the data of %s is missing on the node it is copied from", v.Slug)
		}
	}
	return src.EnsureVolume(ctx, v.Name, volLabels(v))
}

func volLabels(v store.Volume) map[string]string { return map[string]string{"stackr.volume": v.ID} }

func (f *Flow) docks(m store.EnvMove) (src, dst Docker, err error) {
	if src, err = f.Nodes.Docker(m.FromNode); err != nil {
		return nil, nil, err
	}
	dst, err = f.Nodes.Docker(m.ToNode)
	return src, dst, err
}

// copyCold streams each volume's tar from the source to the target.
func (f *Flow) copyCold(ctx context.Context, m *store.EnvMove, log io.Writer) error {
	src, dst, err := f.docks(*m)
	if err != nil {
		return err
	}
	vols, err := f.Env.Volumes(ctx, m.EnvID)
	if err != nil {
		return err
	}
	m.Bytes = 0
	for _, v := range vols {
		logf(log, "copying %s\n", v.Slug)
		// the source helper mounts it by name: a missing object is rebound, never auto-created empty
		if err := ensureSource(ctx, src, dst, v); err != nil {
			return err
		}
		n, err := stream(ctx, src, dst, v.Name)
		if err != nil {
			return err
		}
		m.Bytes += n
	}
	return nil
}

// stream pipes TarVolume on src into UntarVolume on dst. The untar wipes the
// target volume first, so a repeat after a crash starts clean.
func stream(ctx context.Context, src, dst Docker, name string) (int64, error) {
	pr, pw := io.Pipe()
	cw := &counter{w: pw}
	tarErr := make(chan error, 1)
	go func() {
		err := src.TarVolume(ctx, name, cw, false)
		_ = pw.CloseWithError(err) // nil = EOF
		tarErr <- err
	}()
	uerr := dst.UntarVolume(ctx, name, pr)
	_ = pr.CloseWithError(io.ErrClosedPipe) // unblock the tar side if untar stopped early
	terr := <-tarErr
	if terr != nil {
		return 0, terr // the cause; an untar error after it is its echo
	}
	return cw.n, uerr
}

type counter struct {
	w io.Writer
	n int64
}

func (c *counter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// sync runs one rsync pass per volume: a daemon helper on the target node
// publishing the volume, a client helper on the source reading it read-only.
// check = compare by checksum (the final pass, env stopped).
func (f *Flow) sync(ctx context.Context, m *store.EnvMove, check bool, log io.Writer) error {
	src, dst, err := f.docks(*m)
	if err != nil {
		return err
	}
	srcAddr, err := f.Nodes.Addr(ctx, m.FromNode)
	if err != nil {
		return err
	}
	dstAddr, err := f.Nodes.Addr(ctx, m.ToNode)
	if err != nil {
		return err
	}
	if !safeAddr(srcAddr) || !safeAddr(dstAddr) {
		return fmt.Errorf("node address %q / %q is not a plain address", srcAddr, dstAddr)
	}
	vols, err := f.Env.Volumes(ctx, m.EnvID)
	if err != nil {
		return err
	}
	if IsBack(*m) { // the forward move prepared its nodes; this one starts cold
		if f.EnsureRsync != nil {
			if err := f.EnsureRsync(ctx); err != nil {
				return fmt.Errorf("rsync helper: %w", err)
			}
		}
		if err := f.helpers(ctx, *m, src, dst); err != nil {
			return err
		}
	}
	if f.Open != nil {
		closeFW, err := f.Open(ctx, *m)
		if err != nil {
			return err
		}
		defer closeFW()
	}
	m.Bytes = 0
	for i, v := range vols {
		logf(log, "rsync %s (checksum=%t)\n", v.Slug, check)
		back := IsBack(*m)
		if back {
			if err := f.cleanVolume(ctx, dst, m.ID, i, v); err != nil {
				return err
			}
		}
		if err := pass(ctx, src, dst, m.ID, i, v, srcAddr, dstAddr, check, back); err != nil {
			return err
		}
		if back && f.Landed != nil {
			_ = f.Landed(ctx, m.ID, v.Slug) // the screen's "already back"; the copy does not depend on it
		}
		// progress bytes only, never a decision: Docker's number is fine for it, even for a disk volume
		if info, err := src.InspectVolume(ctx, v.Name); err == nil && info.SizeBytes > 0 {
			m.Bytes += info.SizeBytes
		}
	}
	return nil
}

// LabelMove is the label a helper carries with its move (or copy back) id.
const LabelMove = "stackr.move"

func helperLabels(moveID string) map[string]string {
	return map[string]string{docker.LabelManaged: "true", docker.LabelSystem: "move", LabelMove: moveID}
}

// helpersOf are the node's rsync helpers of the move: by the label they carry,
// and for those an older build made, by the name stkr-rsync-<id>-<n>-<role>.
func helpersOf(ctx context.Context, d Docker, moveID string) ([]docker.Container, error) {
	cs, err := d.List(ctx, map[string]string{docker.LabelSystem: "move"})
	if err != nil {
		return nil, err
	}
	old := regexp.MustCompile("^stkr-rsync-" + regexp.QuoteMeta(moveID) + `-\d+-[dcx]$`)
	return slices.DeleteFunc(cs, func(c docker.Container) bool {
		return c.Labels[LabelMove] != moveID && !old.MatchString(strings.TrimPrefix(c.Name, "/"))
	}), nil
}

func helperName(moveID string, i int, role string) string {
	return fmt.Sprintf("stkr-rsync-%s-%d-%s", moveID, i, role)
}

// daemonScript serves /data to RSYNC_ALLOW alone.
const daemonScript = `printf 'use chroot = no\nnumeric ids = yes\nsocket options = SO_KEEPALIVE\n[data]\n path = /data\n read only = no\n uid = 0\n gid = 0\n hosts allow = %s\n hosts deny = *\n' "$RSYNC_ALLOW" > /tmp/rsyncd.conf && exec rsync --daemon --no-detach --config=/tmp/rsyncd.conf`

// connectWait is how long the client keeps trying to connect: the daemon may
// still be starting (rsync exits 10, refused at once), and a blocked path
// answers nothing until --contimeout (exit 35). Each try is bounded, and the retries
// stop at a deadline, so a copy that cannot connect fails in about 100 s.
//
// A link that dies mid copy (packets dropped, the far node gone) is not ended
// by --timeout in time. Measured with packets dropped on an established copy:
// while bytes were flowing --timeout fired after 602 s (exit 30); while the far
// side was silent (a --checksum pass) rsync's keepalives into the socket keep it
// busy, --timeout never fired and only the kernel ended it, after tcp_retries2=15,
// 968 s (exit 10). The two containers therefore carry helperSysctls and the
// client sets SO_KEEPALIVE: both cases end in about 110 s, and a --checksum pass
// silent for 5.6 minutes on a healthy link was not cut. rsync exits 10 for such a
// link as for a refused connect, but an attempt that lasted 30 s or more cannot
// have been a refused connect, so the script exits 250 (rsyncBroke) and does not
// retry. --timeout=600 stays for a far side that hangs while its link is fine:
// rsync counts silence per side, and a --checksum pass is silent on the side
// hashing one file, so it is set past the hashing of any single file on a slow disk.
const clientScript = `end=$(( $(date +%%s) + 90 )); while :; do t=$(date +%%s); rsync --contimeout=10 --timeout=600 --sockopts=SO_KEEPALIVE %s /data/ rsync://%s:%d/data/; rc=$?; if { [ $rc -eq 10 ] || [ $rc -eq 35 ]; } && [ $(( $(date +%%s) - t )) -ge 30 ]; then exit 250; fi; if { [ $rc -ne 10 ] && [ $rc -ne 35 ]; } || [ $(date +%%s) -ge $end ]; then exit $rc; fi; sleep 1; done`

// helperSysctls make the kernel end a dead link in about 110 s (retransmits
// after 8 tries) or, with nothing to send, after 30 s of silence plus six
// probes ten seconds apart. Set on both helpers.
var helperSysctls = map[string]string{
	"net.ipv4.tcp_retries2":         "8",
	"net.ipv4.tcp_keepalive_time":   "30",
	"net.ipv4.tcp_keepalive_intvl":  "10",
	"net.ipv4.tcp_keepalive_probes": "6",
}

// rsync's exit codes for no connection: refused (or a socket that broke) and
// no answer. The client script returns them once its deadline passed.
// rsyncBroke is the script's own code for a link that broke after it connected.
const (
	rsyncRefused  = 10
	rsyncNoAnswer = 35
	rsyncBroke    = 250
)

// atomicFlags make a pass replace nothing until every file has arrived: the
// receiver writes into a temp folder per directory (partialDir) and renames
// them all at the end, and deletes at the end too. An aborted pass leaves the
// old files as they were (and temp folders, which cleanTemp removes).
const atomicFlags = " --delay-updates --delete-delay"

// partialDir is the temp folder name of the copy back move id: relative, so
// it stays in the volume (same filesystem as the final names), and its own, so
// an app folder named .~tmp~ is never taken for rsync's.
func partialDir(moveID string) string { return ".stkr-" + moveID + "~" }

func pass(ctx context.Context, src, dst Docker, moveID string, i int, v store.Volume, srcAddr, dstAddr string, check, atomic bool) error {
	port := RsyncPort + i
	daemon, client := helperName(moveID, i, "d"), helperName(moveID, i, "c")
	// A crash can leave last run's helpers behind under the same names.
	_ = dst.StopRemove(ctx, daemon)
	_ = src.StopRemove(ctx, client)
	if err := ensureSource(ctx, src, dst, v); err != nil {
		return err
	}
	if err := dst.EnsureVolume(ctx, v.Name, volLabels(v)); err != nil { // the daemon mounts it by name
		return err
	}
	did, err := dst.Run(ctx, docker.ContainerSpec{
		Name:    daemon,
		Image:   RsyncImage,
		Cmd:     []string{"sh", "-c", daemonScript},
		Env:     []string{"RSYNC_ALLOW=" + srcAddr},
		Sysctls: helperSysctls,
		Labels:  helperLabels(moveID),
		Volumes: []string{v.Name + ":/data"},
		Ports:   map[string]string{fmt.Sprint(port): "873"},
	})
	if err != nil {
		return fmt.Errorf("rsync daemon for %s: %w", v.Slug, err)
	}
	defer func() { _ = dst.StopRemove(context.WithoutCancel(ctx), did) }()

	flags := "-aH --numeric-ids --delete"
	if check {
		flags += " --checksum"
	}
	if atomic {
		flags += atomicFlags + " --partial-dir=" + partialDir(moveID)
	}
	cid, err := src.Run(ctx, docker.ContainerSpec{
		Name:    client,
		Image:   RsyncImage,
		Cmd:     []string{"sh", "-c", fmt.Sprintf(clientScript, flags, dstAddr, port)},
		Labels:  helperLabels(moveID),
		Volumes: []string{v.Name + ":/data:ro"},
		Sysctls: helperSysctls,
	})
	if err != nil {
		return fmt.Errorf("rsync client for %s: %w", v.Slug, err)
	}
	defer func() { _ = src.StopRemove(context.WithoutCancel(ctx), cid) }()
	code, err := src.Wait(ctx, cid)
	if err != nil {
		return err
	}
	if code == rsyncRefused || code == rsyncNoAnswer {
		return fmt.Errorf("the %s node could not be reached for the copy of %s", nodeWord(atomic), v.Slug)
	}
	if code == rsyncBroke {
		return fmt.Errorf("the link to the %s node broke during the copy of %s", nodeWord(atomic), v.Slug)
	}
	if code != 0 {
		return fmt.Errorf("the copy of %s broke off (rsync exit %d)", v.Slug, code)
	}
	return nil
}

// nodeWord names the node a pass copies to: only a copy back is atomic, and it goes to the old node.
func nodeWord(atomic bool) string {
	if atomic {
		return "old"
	}
	return "new"
}

// dropHelpers removes the rsync helpers of a move, best effort.
func (f *Flow) dropHelpers(ctx context.Context, m store.EnvMove) {
	if !m.Live {
		return
	}
	src, dst, err := f.docks(m)
	if err != nil {
		return
	}
	for _, d := range []Docker{dst, src} {
		if cs, err := helpersOf(ctx, d, m.ID); err == nil {
			for _, c := range cs {
				_ = d.StopRemove(ctx, c.ID)
			}
		}
	}
}

// stopReceivers removes the rsync helpers of a copy back before the old side
// starts: those on the node it starts on (a failure stops the start: a
// receiver may still be renaming files into the volume; so does a node that
// cannot list them), those on the far node best effort. A helper that is gone
// is fine.
func (f *Flow) stopReceivers(ctx context.Context, m store.EnvMove) error {
	src, dst, err := f.docks(m)
	if err != nil {
		return err
	}
	cs, err := helpersOf(ctx, dst, m.ID)
	if err != nil {
		return fmt.Errorf("the copy's receivers could not be listed: %w", err)
	}
	for _, c := range cs {
		if err := dst.StopRemove(ctx, c.ID); err != nil && !errors.Is(err, docker.ErrNotFound) {
			return fmt.Errorf("the copy's receiver %s could not be removed: %w", strings.TrimPrefix(c.Name, "/"), err)
		}
	}
	if cs, err := helpersOf(ctx, src, m.ID); err == nil {
		for _, c := range cs {
			_ = src.StopRemove(ctx, c.ID)
		}
	}
	return nil
}

// safeAddr: the address goes into a shell line.
func safeAddr(a string) bool {
	return a != "" && strings.Trim(a, "0123456789abcdefABCDEF.:") == ""
}

func (f *Flow) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now().UTC()
}

func logf(log io.Writer, format string, a ...any) {
	if log != nil {
		_, _ = fmt.Fprintf(log, format, a...)
	}
}

// cleanScript removes what an aborted --delay-updates pass of the move leaves
// in a volume: its own temp folders, nothing else.
// A copy back an older build started used rsync's own ".~tmp~" folders (legacy):
// the one directly at the volume root goes too, never one deeper (an app's).
func cleanScript(moveID string, legacy bool) string {
	s := fmt.Sprintf("find /data -type d -name '%s' -prune -exec rm -rf {} +", partialDir(moveID))
	if legacy {
		s += "; rm -rf '/data/.~tmp~'"
	}
	return s
}

// cleanTemp clears the old side's volumes of an aborted pass's leftovers
// before it starts. Only the target of the copy back is touched.
func (f *Flow) cleanTemp(ctx context.Context, m store.EnvMove) error {
	dst, err := f.Nodes.Docker(m.ToNode)
	if err != nil {
		return err
	}
	vols, err := f.Env.Volumes(ctx, m.EnvID)
	if err != nil {
		return err
	}
	for i, v := range vols {
		if err := f.cleanVolume(ctx, dst, m.ID, i, v); err != nil {
			return err
		}
	}
	return nil
}

func (f *Flow) cleanVolume(ctx context.Context, d Docker, moveID string, i int, v store.Volume) error {
	if _, err := d.LocalDigest(ctx, RsyncImage); err != nil {
		if err := d.Pull(ctx, RsyncImage, "", io.Discard); err != nil {
			return fmt.Errorf("pull %s: %w", RsyncImage, err)
		}
	}
	if err := d.EnsureVolume(ctx, v.Name, volLabels(v)); err != nil { // a disk volume is bound, never auto-made plain
		return err
	}
	name := helperName(moveID, i, "x")
	_ = d.StopRemove(ctx, name)
	id, err := d.Run(ctx, docker.ContainerSpec{
		Name:    name,
		Image:   RsyncImage,
		Cmd:     []string{"sh", "-c", cleanScript(moveID, f.Legacy != nil && f.Legacy(ctx, moveID))},
		Labels:  helperLabels(moveID),
		Volumes: []string{v.Name + ":/data"},
	})
	if err != nil {
		return fmt.Errorf("clean %s: %w", v.Slug, err)
	}
	defer func() { _ = d.StopRemove(context.WithoutCancel(ctx), id) }()
	code, err := d.Wait(ctx, id)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("clean %s exited %d", v.Slug, code)
	}
	return nil
}
