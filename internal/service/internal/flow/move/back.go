package move

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// The copy back. A move that fails in Starting after a container that holds a
// volume ran on the target cannot just start the source again: the source
// still has the old data and the writes exist only on the target. The
// rollback then becomes a second row, "<id>-back", that moves the env the
// other way with the phases that exist (live order, always an rsync pass):
//
//	stopping  stop the target's containers
//	final     checksum copy target -> source
//	starting  start the source side from the copied data
//	cleaning  remove the target's containers
//	done
//
// The back row is made BEFORE the original is marked rolled_back, so a crash
// between the two leaves the back row as the truth. A back row never rolls
// back: a failure leaves it at its phase with the error, and Run again repeats
// that phase. Until it reaches starting, the source's copy is stale or half
// updated and must not start (Holding).

const backSuffix = "-back"

// BackID is the id of the copy back row of the move id.
func BackID(id string) string { return id + backSuffix }

// IsBack reports whether m is a copy back row.
func IsBack(m store.EnvMove) bool { return strings.HasSuffix(m.ID, backSuffix) }

// Holding reports whether m is a copy back that has not reached starting: the
// env is stopped for data, and nothing may start its copy on m.ToNode.
func Holding(m store.EnvMove) bool {
	return IsBack(m) && !ended(m.Phase) && m.Phase != Starting && m.Phase != Cleaning
}

// copyBack makes the back row, then runs it. m is the original, still in
// Starting, and cause is why Starting failed.
func (f *Flow) copyBack(ctx context.Context, m store.EnvMove, cause error, since time.Time, log io.Writer) (store.EnvMove, error) {
	wc := context.WithoutCancel(ctx)
	logf(log, "move %s: the target ran tiles with data; copying it back before the source starts\n", m.ID)
	if cause != nil { // first: the cause survives a crash from here on
		m.Error = cause.Error()
		if err := f.Moves.Update(wc, m); err != nil {
			return m, errors.Join(cause, err)
		}
	}
	back := store.EnvMove{
		ID: BackID(m.ID), EnvID: m.EnvID, FromNode: m.ToNode, ToNode: m.FromNode,
		Live: true, Phase: Stopping, StartedAt: f.now(),
	}
	if !back.StartedAt.After(m.StartedAt) { // the newest row is the back row
		back.StartedAt = m.StartedAt.Add(time.Millisecond)
	}
	if since.IsZero() {
		since = m.StartedAt
	}
	if f.Remember != nil {
		_ = f.Remember(wc, back.ID, since) // the screen's "since"; the copy does not depend on it
	}
	if err := f.Moves.Create(wc, back); err != nil {
		return m, errors.Join(cause, err)
	}
	return f.runBack(ctx, back, cause, log)
}

// runBack settles the original (rolled_back, its cause kept) and drives the
// back row to done. It returns the original with its cause when the copy back
// is done (the move did not succeed, so the job must not either), or the back
// row with the error when it is not.
func (f *Flow) runBack(ctx context.Context, b store.EnvMove, cause error, log io.Writer) (store.EnvMove, error) {
	orig, err := f.Moves.Get(ctx, strings.TrimSuffix(b.ID, backSuffix))
	if err != nil {
		return b, err
	}
	if !ended(orig.Phase) {
		now := f.now()
		orig.Phase, orig.FinishedAt = RolledBack, &now
		if orig.Error == "" {
			orig.Error = "the move failed while starting on the new node"
		}
		if err := f.Moves.Update(context.WithoutCancel(ctx), orig); err != nil {
			return b, err
		}
	}
	if cause == nil && orig.Error != "" {
		cause = errors.New(orig.Error)
	}
	resumed := true
	for !ended(b.Phase) {
		before := b.Phase
		err := error(nil)
		if resumed {
			err = f.restop(ctx, b)
			resumed = false
		}
		// Past the copy the data is back where it belongs: a cancel has nothing
		// left to cancel and the only right end is the old side running, so
		// the start and the cleaning run on, bounded (see detach).
		sctx, stop, past := ctx, func() {}, b.Phase == Starting || b.Phase == Cleaning
		if past {
			sctx, stop = detach(ctx)
		}
		if err == nil {
			err = f.step(sctx, &b, log)
		}
		stop()
		if err != nil {
			if past || ctx.Err() == nil { // a stopped run is resumed, not failed
				b.Error = err.Error()
				if uerr := f.Moves.Update(context.WithoutCancel(ctx), b); uerr != nil {
					err = errors.Join(err, uerr)
				}
			}
			return b, errors.Join(cause, fmt.Errorf("copy back: %w", err))
		}
		logf(log, "move %s: %s done\n", b.ID, before)
	}
	return orig, cause
}

// StartOldCopy is the way out of a copy back that cannot finish (the target
// does not answer): it skips the copy, so the source starts from the data it
// has. Whatever the target wrote since is lost. Only a copy back that has not
// reached starting qualifies.
func (f *Flow) StartOldCopy(ctx context.Context, backID string) (store.EnvMove, error) {
	b, err := f.Moves.Get(ctx, backID)
	if err != nil {
		return b, err
	}
	if !Holding(b) {
		return b, errs.Conflictf("this env is not waiting for a copy back")
	}
	b.Phase, b.Error = Starting, ""
	return b, f.Moves.Update(ctx, b)
}

// restartBound bounds a step that runs on after its job was cancelled: a
// start of the old side waits on health checks that each have their own
// timeout, and this caps the whole of it, so a start that never gets healthy
// fails (the row keeps its phase, and a Try again or a boot resumes it)
// instead of holding the move for ever.
const restartBound = 30 * time.Minute

// detach is ctx without its cancel (the user's, or a shutdown's: a panel
// restart in the window leaves the row at its phase and boot resumes it) but
// with restartBound.
func detach(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), restartBound)
}
