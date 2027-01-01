package operated

// The life of an imported engine's slices and logins. The row is written
// first ('pending' or 'deleting'), then the action runs, then the row is
// settled or goes. So a panel that dies anywhere leaves a row that says what
// is still owed, and every action is safe to run twice. All of it holds the
// instance lock (poolerLock), which is not reentrant.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/opfile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

const exitRetry, exitRefused, exitKilled = 10, 20, 128

var retryWaits = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 15 * time.Second}

// answered is an action that ran and said no. Any other error leaves it open
// whether the action ran. busy is an engine that only asked to be tried again.
type answered struct {
	error
	refused, busy bool
}

func (a answered) Unwrap() error { return a.error }

func isAnswer(err error) bool { return errors.As(err, new(answered)) }

func refused(err error) bool {
	var a answered
	return errors.As(err, &a) && a.refused
}

// reason is the first stderr line as a user may see it.
func reason(stderr, password string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(stderr), "\n")
	if password != "" {
		line = strings.ReplaceAll(line, password, "****") // before the cut: half a password still tells
	}
	line = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, line))
	if r := []rune(line); len(r) > 200 {
		line = string(r[:200])
	}
	return line
}

// Lock is instance instanceID's lock, the one every change of its slices and
// logins holds. It is not reentrant.
func (f *Flow) Lock(instanceID string) sync.Locker { return f.poolerLock(instanceID) }

// outsideTools reach instance it through its actions. once = do not wait out
// an engine that asks to be retried.
func (f *Flow) outsideTools(it store.Tile, m store.OperatedInstance, o outside, once bool) Tools {
	return Tools{Act: func(ctx context.Context, action string, vars []string, password string) error {
		waits := f.RetryWaits
		if waits == nil {
			waits = retryWaits
		}
		for try := 0; ; try++ {
			r, err := f.run(ctx, it, m, o, action, vars, password)
			if err != nil {
				return err
			}
			code := r.Code
			why := reason(r.Stderr, password)
			switch {
			case code == 0:
				return nil
			case code == exitRefused:
				return answered{errs.Refusedf("%s", cmp.Or(why, it.Slug+" refused this.")), true, false}
			case code != exitRetry:
				return answered{errs.Conflictf("%s: %s failed: %s", it.Slug, action, cmp.Or(why, fmt.Sprintf("exit code %d", code))), false, false}
			case once || try >= len(waits):
				return answered{errs.Conflictf("%s is not ready for this yet, try again.", it.Slug), false, true}
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(waits[try]):
			}
		}
	}}
}

// run is one exec of an action. The exec id of one that changes something is
// stored before it starts and cleared once its outcome is known. A slice_drop
// that ended well stays on record until forgetSlice has removed the rows.
func (f *Flow) run(ctx context.Context, it store.Tile, m store.OperatedInstance, o outside, action string, vars []string, password string) (docker.ActionResult, error) {
	a, ok := o.r.File.Actions[action]
	if !ok {
		return docker.ActionResult{}, errs.Conflictf("%s has no %s action.", it.Slug, action)
	}
	mutates := action != "ready" && action != "observe"
	slice := "" // whose drop it was, should nobody hear how it ended: see dropDone
	for _, v := range vars {
		if id, ok := strings.CutPrefix(v, "STACKR_SLICE_ID="); ok {
			slice = id
		}
	}
	if mutates {
		cur, err := f.Instances.Get(ctx, m.ID)
		if err != nil {
			return docker.ActionResult{}, err
		}
		if cur.ActionExec != "" {
			mark := strings.Fields(cur.ActionExec)
			running, err := f.Tiles.ActionRunning(ctx, it, mark[0])
			if err != nil {
				return docker.ActionResult{}, err
			}
			if running {
				return docker.ActionResult{}, stillRunning(it)
			}
			// another slice's finished drop is the only proof its data is gone
			if len(mark) == 3 && mark[1] == "slice_drop" && mark[2] != slice {
				code, ended, err := f.Tiles.ActionExit(ctx, it, mark[0])
				if err != nil {
					return docker.ActionResult{}, err
				}
				if ended && code == 0 {
					return docker.ActionResult{}, errs.Conflictf("%s has a finished drop to record first, try again.", it.Slug)
				}
			}
			if err := f.Instances.SetActionExec(ctx, m.ID, ""); err != nil {
				return docker.ActionResult{}, err
			}
		}
	}
	s := docker.ActionSpec{
		Cmd: a.Argv(),
		Env: append([]string{
			fmt.Sprintf("STACKR_CONTRACT=%d", opfile.Contract),
			"STACKR_ACTION=" + action,
			"STACKR_INSTANCE_ID=" + m.ID,
		}, vars...),
	}
	if password != "" {
		if a.SecretsOnStdin {
			s.Stdin, s.HasStdin = "PASSWORD="+password+"\n", true
		} else {
			s.Env = append(s.Env, "PASSWORD="+password)
		}
	}
	if mutates {
		s.Started = func(execID string) error {
			return f.Instances.SetActionExec(ctx, m.ID, execID+" "+action+" "+slice)
		}
	}
	actx, stop := context.WithTimeout(ctx, a.Timeout)
	defer stop()
	_, r, err := f.Tiles.Action(actx, it, s)
	switch {
	case errors.Is(err, docker.ErrOutcomeUnknown), err == nil && r.Code >= exitKilled:
		return docker.ActionResult{}, errs.Conflictf("%s: %s did not finish, it is tried again.", it.Slug, action)
	case err != nil:
		return docker.ActionResult{}, err
	}
	if mutates && (action != "slice_drop" || r.Code != 0) {
		if err := f.Instances.SetActionExec(context.WithoutCancel(ctx), m.ID, ""); err != nil {
			return docker.ActionResult{}, err
		}
	}
	return r, nil
}

func stillRunning(it store.Tile) error {
	return errs.Conflictf("%s is still finishing its last action. Wait, or restart it.", it.Slug)
}

// startMarker names the running container and when it started: what the
// logins were replayed for. The ctx is already on the instance's node.
func (f *Flow) startMarker(ctx context.Context, it store.Tile, cs []docker.Container) (string, error) {
	for _, c := range cs {
		if c.State != "running" {
			continue
		}
		d, err := f.Tiles.Inspect(ctx, c.ID)
		if err != nil {
			return "", err
		}
		return c.ID + " " + d.Started, nil
	}
	return "", errs.Conflictf("%s is not running", it.Slug)
}

func (f *Flow) marker(ctx context.Context, it store.Tile) (string, error) {
	cs, err := f.Tiles.Replicas(ctx, it)
	if err != nil {
		return "", err
	}
	return f.startMarker(ctx, it, cs)
}

// Word is instance tile it's status word: "starting" for an imported engine
// whose logins are not replayed into the container that runs. A built-in one
// costs a row read and no Docker call.
func (f *Flow) Word(ctx context.Context, it store.Tile, st tile.State) (string, error) {
	if st.Word != "running" {
		return st.Word, nil
	}
	m, err := f.Instances.GetByTile(ctx, it.ID)
	if errors.Is(err, errs.ErrNotFound) || err == nil && m.OperatorRevisionID == nil {
		return st.Word, nil
	}
	if err != nil {
		return "", err
	}
	ctx, err = f.Tiles.OnNode(ctx, it)
	if err != nil {
		return "", err
	}
	if now, err := f.startMarker(ctx, it, st.Replicas); err != nil || now != m.ReplayedStart {
		return "starting", nil
	}
	return st.Word, nil
}

// outsideReconcile brings the engine to what the rows say: removals first (a revoked
// login waits for nothing), then what is pending, and after a new start every
// slice and login again. A pending or deleting row the engine says no to keeps
// its reason and does not hold the rest up; a settled one that fails leaves
// the instance "starting". own is the row the caller is about to run itself,
// left alone so it runs once ("" = none); it must be pending or deleting. The
// caller holds the instance lock; ctx is on the instance's node.
func (f *Flow) outsideReconcile(ctx context.Context, it store.Tile, m store.OperatedInstance, o outside, once bool, own string) error {
	now, stale, err := f.outsideHead(ctx, it, m, o, once)
	if err != nil {
		return err
	}
	return f.outsideRest(ctx, it, m, o, once, own, now, stale)
}

// outsideHead is what every change waits for, and what must have passed before
// anything is destroyed: a finished drop recorded, the engine ready after a new
// start, a restore finished. It returns the start marker and whether that start
// still has to be replayed. The caller holds the lock and reads its rows again.
func (f *Flow) outsideHead(ctx context.Context, it store.Tile, m store.OperatedInstance, o outside, once bool) (string, bool, error) {
	if err := f.settleDrop(ctx, it, m.ID); err != nil {
		return "", false, err
	}
	now, err := f.marker(ctx, it)
	if err != nil {
		return "", false, err
	}
	if m, err = f.Instances.Get(ctx, m.ID); err != nil {
		return "", false, err
	}
	restored := restoreOwed(m)
	stale := now != m.ReplayedStart || restored
	if stale {
		if err := o.Ready(ctx, Instance{}, f.outsideTools(it, m, o, once)); err != nil {
			return "", false, err
		}
	}
	if restored { // before any login, and before anything is dropped
		// a restore may have put data under a slice not made yet: record it
		// as kept before the mark that says so goes
		ps, err := f.Instances.ByInstance(ctx, m.ID)
		if err != nil {
			return "", false, err
		}
		for _, p := range ps {
			if p.State == "pending" {
				if err := f.keepRecord(ctx, m.ID, p); err != nil {
					return "", false, err
				}
			}
		}
		if _, ok := o.r.File.Actions["restored"]; ok {
			if err := f.outsideTools(it, m, o, once).Act(ctx, "restored", nil, ""); err != nil {
				return "", false, err
			}
		}
		if err := f.Instances.SetRestoreOwed(context.WithoutCancel(ctx), m.ID, store.RestoreNone); err != nil {
			return "", false, err
		}
	}
	return now, stale, nil
}

// outsideRest is outsideReconcile after outsideHead.
func (f *Flow) outsideRest(ctx context.Context, it store.Tile, m store.OperatedInstance, o outside, once bool, own, now string, stale bool) error {
	ps, err := f.Instances.ByInstance(ctx, m.ID)
	if err != nil {
		return err
	}
	live := ps[:0]
	for _, p := range ps {
		if p.ID == own {
			continue
		}
		if p.State == "deleting" {
			drop, err := f.dropWanted(ctx, p)
			if err != nil {
				return err
			}
			if drop {
				if _, err := f.dropSlice(ctx, it, m, o, p, true, true); err != nil && !isAnswer(err) {
					return err
				}
				continue
			}
			// set to keep since: the data waits for the next removal, only the
			// logins on their way out still go
		} else {
			live = append(live, p)
		}
		bs, err := f.Instances.Bindings(ctx, p.ID)
		if err != nil {
			return err
		}
		for _, b := range bs {
			if b.State != "deleting" || b.ID == own {
				continue
			}
			if err := f.dropGrant(ctx, it, m, o, p, b, true); err != nil && !isAnswer(err) {
				return err
			}
		}
	}
	var held error // settled rows the engine said no to: no marker, the rest go on
	for _, p := range live {
		if stale || p.State == "pending" {
			if err := f.ensureSlice(ctx, it, m, o, p, once || p.State != ""); err != nil {
				if !isAnswer(err) {
					return err
				}
				if p.State == "" {
					held = errors.Join(held, err)
				}
				continue // its logins need the slice
			}
		}
		bs, err := f.Instances.Bindings(ctx, p.ID)
		if err != nil {
			return err
		}
		for _, b := range bs {
			if b.State == "deleting" || b.ID == own {
				continue
			}
			owed, err := f.OwedRead(ctx, p, b)
			if err != nil {
				return err
			}
			if owed { // a downgrade still waiting is never replayed as write
				if b, err = f.Instances.SetBindingState(ctx, b, "pending", b.StateReason, tile.Read); err != nil {
					return err
				}
			}
			if !stale && b.State == "" {
				continue
			}
			err = f.ensureGrant(ctx, it, m, o, p, b, once || b.State != "")
			// a refused access change went back to the old access, which still
			// has to be replayed
			if err != nil && !isAnswer(err) {
				return err // the engine does not answer, or may have done it
			}
			if err != nil && (b.State == "" || b.WantAccess != "" && refused(err) && !owed) {
				held = errors.Join(held, err)
			}
		}
	}
	if err := f.sweepSlots(ctx, m.ID); err != nil {
		return err
	}
	if held != nil {
		return held
	}
	if !stale {
		return nil
	}
	after, err := f.marker(ctx, it)
	if err != nil {
		return err
	}
	if after != now {
		return errs.Conflictf("%s restarted meanwhile, try again.", it.Slug)
	}
	return f.Instances.SetReplayed(ctx, m.ID, now)
}

func restoreOwed(m store.OperatedInstance) bool {
	return m.RestoreOwed == store.RestoreOwed || m.RestoreOwed == store.RestoreOwedStart
}

// settleDrop forgets the slice whose slice_drop ended well while its rows stayed
// behind. A restore since may have put the data back, so then only the mark goes.
func (f *Flow) settleDrop(ctx context.Context, it store.Tile, instanceID string) error {
	m, err := f.Instances.Get(ctx, instanceID)
	if err != nil {
		return err
	}
	mark := strings.Fields(m.ActionExec) // exec id, action, slot id
	if len(mark) != 3 || mark[1] != "slice_drop" {
		return nil
	}
	code, ended, err := f.Tiles.ActionExit(ctx, it, mark[0])
	if err != nil || !ended || code != 0 {
		return err
	}
	held, err := f.Instances.Slots(ctx, instanceID)
	if err != nil {
		return err
	}
	ps, err := f.Instances.ByInstance(ctx, instanceID)
	if err != nil {
		return err
	}
	for _, s := range held {
		for _, p := range ps {
			if s.ID == mark[2] && p.DBName == s.DBName && !restoreOwed(m) {
				return f.forgetSlice(ctx, instanceID, p)
			}
		}
	}
	return f.Instances.SetActionExec(ctx, instanceID, "")
}

// sweepSlots frees a slot no slice and no kept data answers to: what a panel
// that died between the two writes leaves behind.
func (f *Flow) sweepSlots(ctx context.Context, instanceID string) error {
	held, err := f.Instances.Slots(ctx, instanceID)
	if err != nil {
		return err
	}
	if len(held) == 0 {
		return nil
	}
	names, err := f.Instances.Names(ctx, instanceID) // slices, logins and kept data
	if err != nil {
		return err
	}
	for _, s := range held {
		if !slices.Contains(names, s.DBName) {
			if err := f.Instances.ReleaseSlot(ctx, instanceID, s.DBName); err != nil {
				return err
			}
		}
	}
	return nil
}

// outsideSlice is provision p as an imported engine sees it: with its slot.
func (f *Flow) outsideSlice(ctx context.Context, p store.Provision) (Slice, error) {
	m, err := f.Instances.Get(ctx, p.InstanceID)
	if err != nil {
		return Slice{}, err
	}
	o, _, err := outsideOf(m)
	if err != nil {
		return Slice{}, err
	}
	held, err := f.Instances.Slots(ctx, p.InstanceID)
	if err != nil {
		return Slice{}, err
	}
	for _, s := range held {
		if s.DBName == p.DBName {
			_, _, numbered := o.r.File.Slots()
			return Slice{ID: s.ID, Name: p.DBName, Slot: s.Slot, HasSlot: numbered}, nil
		}
	}
	return Slice{}, errs.Conflictf("%s holds no slot.", p.DBName)
}

func (f *Flow) ensureSlice(ctx context.Context, it store.Tile, m store.OperatedInstance, o outside, p store.Provision, once bool) error {
	s, err := f.outsideSlice(ctx, p)
	if err != nil {
		return err
	}
	err = o.Provision(ctx, Instance{}, s, f.outsideTools(it, m, o, once))
	ctx = context.WithoutCancel(ctx) // a cancelled job still records what happened
	if err != nil {
		_, serr := f.Instances.SetProvisionState(ctx, p, p.State, err.Error())
		return errors.Join(err, serr)
	}
	_, err = f.Instances.SetProvisionState(ctx, p, "", "")
	return err
}

// ensureGrant runs grant_ensure for b at the access it is to have and settles
// the row. A refused access change is forgotten and the row stays pending, so
// a later pass makes sure of the access it had: it may never have had a login.
func (f *Flow) ensureGrant(ctx context.Context, it store.Tile, m store.OperatedInstance, o outside, p store.Provision, b store.Binding, once bool) error {
	s, err := f.outsideSlice(ctx, p)
	if err != nil {
		return err
	}
	g := grant(b)
	g.ID, g.Access = b.ID, cmp.Or(b.WantAccess, b.Access)
	prev := ""
	if b.WantAccess != "" {
		prev = b.Access
	}
	err = o.Bind(ctx, Instance{}, s, g, prev, nil, f.outsideTools(it, m, o, once))
	ctx = context.WithoutCancel(ctx)
	if err != nil {
		want := b.WantAccess
		if refused(err) {
			want = ""
		}
		_, serr := f.Instances.SetBindingState(ctx, b, b.State, err.Error(), want)
		return errors.Join(err, serr)
	}
	if g.Access != b.Access {
		if b, err = f.Instances.SetAccess(ctx, b, g.Access); err != nil {
			return err
		}
	}
	_, err = f.Instances.SetBindingState(ctx, b, "", "", "")
	return err
}

// dropGrant removes b from the engine, then its row.
func (f *Flow) dropGrant(ctx context.Context, it store.Tile, m store.OperatedInstance, o outside, p store.Provision, b store.Binding, once bool) error {
	b, err := f.Instances.SetBindingState(ctx, b, "deleting", b.StateReason, "")
	if err != nil {
		return err
	}
	s, err := f.outsideSlice(ctx, p)
	if err != nil {
		return err
	}
	g := grant(b)
	g.ID = b.ID
	err = o.Unbind(ctx, Instance{}, s, g, f.outsideTools(it, m, o, once))
	ctx = context.WithoutCancel(ctx)
	if err != nil {
		_, serr := f.Instances.SetBindingState(ctx, b, "deleting", err.Error(), "")
		return errors.Join(fmt.Errorf("unbind %s from %s: %w", b.DBUser, p.DBName, err), serr)
	}
	return f.Instances.Unbind(ctx, b.ID)
}

// dropSlice removes every login, the data, the row, and last the slot. wanted
// is dropWanted as the caller saw it: when On remove has been set to keep by
// the time the logins are gone, the data is recorded as kept instead and kept
// is true.
func (f *Flow) dropSlice(ctx context.Context, it store.Tile, m store.OperatedInstance, o outside, p store.Provision, once, wanted bool) (kept bool, _ error) {
	p, err := f.Instances.SetProvisionState(ctx, p, "deleting", p.StateReason)
	if err != nil {
		return false, err
	}
	fail := func(err error) error {
		_, serr := f.Instances.SetProvisionState(context.WithoutCancel(ctx), p, "deleting", err.Error())
		return errors.Join(err, serr)
	}
	bs, err := f.Instances.Bindings(ctx, p.ID)
	if err != nil {
		return false, err
	}
	for _, b := range bs {
		if err := f.dropGrant(ctx, it, m, o, p, b, once); err != nil {
			return false, fail(err)
		}
	}
	if wanted {
		still, err := f.dropWanted(ctx, p)
		if err != nil {
			return false, fail(err)
		}
		if !still {
			c := context.WithoutCancel(ctx)
			if err := f.keepRecord(c, m.ID, p); err != nil {
				return false, fail(err)
			}
			return true, f.Instances.DeleteProvision(c, p.ID)
		}
	}
	s, err := f.outsideSlice(ctx, p)
	if err != nil {
		return false, err
	}
	if err := o.Drop(ctx, Instance{}, s, f.outsideTools(it, m, o, once)); err != nil {
		return false, fail(f.dropFailed(context.WithoutCancel(ctx), p, err))
	}
	return false, f.forgetSlice(context.WithoutCancel(ctx), m.ID, p)
}

// loginsHeld is headErr while it also holds back grant_drop: only a restore
// still owed does. A ready that fails for good must not keep logins alive.
func (f *Flow) loginsHeld(ctx context.Context, instanceID string, headErr error) error {
	if headErr == nil {
		return nil
	}
	m, err := f.Instances.Get(ctx, instanceID)
	if err != nil || restoreOwed(m) {
		return errors.Join(headErr, err)
	}
	return nil
}

// forgetSlice clears what is left of a slice whose data is gone: the rows, the
// slot, and last the mark that said its drop ended well.
func (f *Flow) forgetSlice(ctx context.Context, instanceID string, p store.Provision) error {
	if err := f.Instances.Forget(ctx, instanceID, p.DBName); err != nil {
		return err
	}
	if err := f.Instances.DeleteProvision(ctx, p.ID); err != nil {
		return err
	}
	if err := f.Instances.ReleaseSlot(ctx, instanceID, p.DBName); err != nil {
		return err
	}
	return f.Instances.SetActionExec(ctx, instanceID, "")
}

// dropWanted says p's removal still means to drop its data: On remove can be
// set to keep after a drop failed, and an ephemeral env drops whatever it says.
func (f *Flow) dropWanted(ctx context.Context, p store.Provision) (bool, error) {
	t, err := f.Tiles.Get(ctx, p.TileID)
	if errors.Is(err, errs.ErrNotFound) {
		return true, nil
	}
	if err != nil || t.OnRemove != nil && *t.OnRemove == tile.Drop {
		return err == nil, err
	}
	e, err := f.Envs.Get(ctx, t.EnvironmentID)
	return err == nil && e.Type == environment.Ephemeral, err
}

// dropFailed is a failed slice_drop with the way out: a removal with on_remove
// keep calls the drop off. An ephemeral env drops whatever the tile says, and
// an unheard outcome is not a failure yet.
func (f *Flow) dropFailed(ctx context.Context, p store.Provision, err error) error {
	var a answered
	if !errors.As(err, &a) {
		return fmt.Errorf("drop %s: %w", p.DBName, err)
	}
	t, terr := f.Tiles.Get(ctx, p.TileID)
	if terr != nil {
		return errors.Join(err, terr)
	}
	e, eerr := f.Envs.Get(ctx, t.EnvironmentID)
	if eerr != nil || e.Type == environment.Ephemeral {
		return errors.Join(fmt.Errorf("drop %s: %w", p.DBName, err), eerr)
	}
	way := "On remove: keep removes it without dropping the data."
	if t.OnRemove == nil || *t.OnRemove != tile.Drop { // set already: a slice never made
		way = "Remove it again to keep what is there."
	}
	return answered{errs.Conflictf("drop %s: %s. %s", p.DBName, strings.TrimSuffix(a.Error(), "."), way), a.refused, a.busy}
}

// dropDone says p's own slice_drop ran and ended well though nobody heard it.
// It refuses while an action still runs. Anything unproven is false: a record
// of nothing is harmless, a freed slot with data in it is not.
func (f *Flow) dropDone(ctx context.Context, it store.Tile, instanceID string, p store.Provision) (bool, error) {
	m, err := f.Instances.Get(ctx, instanceID)
	if err != nil || m.ActionExec == "" {
		return false, err
	}
	mark := strings.Fields(m.ActionExec)
	running, err := f.Tiles.ActionRunning(ctx, it, mark[0])
	if err != nil {
		return false, err
	}
	if running {
		return false, stillRunning(it)
	}
	s, err := f.outsideSlice(ctx, p)
	if err != nil || restoreOwed(m) || len(mark) != 3 || mark[1] != "slice_drop" || mark[2] != s.ID {
		return false, err
	}
	code, ended, err := f.Tiles.ActionExit(ctx, it, mark[0])
	return ended && code == 0, err
}

// askNeverMade asks a neverMade slice's ensure once more: the first may have
// run and never been heard of. True only when the engine answers no; success
// leaves the slice made, and no answer leaves it open, so it is kept.
func (f *Flow) askNeverMade(ctx context.Context, it store.Tile, m store.OperatedInstance, o outside, p store.Provision) bool {
	err := f.ensureSlice(ctx, it, m, o, p, true)
	var a answered
	return errors.As(err, &a) && !a.busy
}

// neverMade says there is nothing of p to keep: its slice_ensure never
// succeeded, and no data is recorded under its name (a kept slice added back
// is pending too). A restore still owed leaves that open.
func (f *Flow) neverMade(ctx context.Context, p store.Provision) (bool, error) {
	if p.State != "pending" {
		return false, nil
	}
	m, err := f.Instances.Get(ctx, p.InstanceID)
	if err != nil || restoreOwed(m) {
		return false, err
	}
	kept, err := f.Instances.KeptNames(ctx, p.InstanceID)
	return err == nil && !slices.Contains(kept, p.DBName), err
}

// keepRecord records p's data as kept under its slice's address.
func (f *Flow) keepRecord(ctx context.Context, instanceID string, p store.Provision) error {
	t, err := f.Tiles.Get(ctx, p.TileID)
	if err != nil {
		return err
	}
	a, err := f.address(ctx, t)
	if err != nil {
		return err
	}
	return f.Instances.Keep(ctx, instanceID, a, p.DBName)
}

// outsideReady is one try of an instance deploy's wait; the lock is free
// between tries.
func (f *Flow) outsideReady(ctx context.Context, it store.Tile, m store.OperatedInstance, o outside) error {
	ctx, err := f.Tiles.OnNode(ctx, it)
	if err != nil {
		return err
	}
	mu := f.poolerLock(m.ID)
	mu.Lock()
	defer mu.Unlock()
	return f.outsideReconcile(ctx, it, m, o, true, "")
}

// outsideReplay forgets the marker, so every slice and login is made again:
// the data under the engine was replaced.
func (f *Flow) outsideReplay(ctx context.Context, it store.Tile, m store.OperatedInstance, o outside) error {
	ctx, err := f.Tiles.OnNode(ctx, it)
	if err != nil {
		return err
	}
	mu := f.poolerLock(m.ID)
	mu.Lock()
	defer mu.Unlock()
	if err := f.Instances.SetReplayed(ctx, m.ID, ""); err != nil {
		return err
	}
	return f.outsideReconcile(ctx, it, m, o, false, "")
}

func (f *Flow) outsideProvision(ctx context.Context, it store.Tile, m store.OperatedInstance, o outside, s store.Tile) (store.Provision, error) {
	var p store.Provision
	ctx, err := f.Tiles.OnNode(ctx, it)
	if err != nil {
		return p, err
	}
	mu := f.poolerLock(m.ID)
	mu.Lock()
	defer mu.Unlock()
	own, err := f.pendingID(ctx, s.ID)
	if err != nil {
		return p, err
	}
	if err := f.outsideReconcile(ctx, it, m, o, false, own); err != nil {
		return p, err
	}
	p, ok, err := f.Instances.ProvisionOf(ctx, s.ID)
	if err != nil {
		return p, err
	}
	if ok {
		switch {
		case p.InstanceID != m.ID:
			return p, errs.Conflictf("slice %s lives on another instance than %s; moving a slice is not supported, "+
				"remove it in one release and add it back in the next", s.Slug, it.Slug)
		case p.State == "deleting":
			return p, errs.Conflictf("slice %s is still being removed: %s", s.Slug, p.StateReason)
		case p.State == "pending":
			if err := f.ensureSlice(ctx, it, m, o, p, false); err != nil {
				return p, fmt.Errorf("provision %s on %s: %w", p.DBName, it.Slug, err)
			}
			p.State, p.StateReason = "", ""
		}
		return p, f.Instances.Forget(ctx, m.ID, p.DBName) // a crash after the row leaves a kept record
	}
	def := o.Definition()
	a, err := f.address(ctx, s)
	if err != nil {
		return p, err
	}
	name, kept, err := f.Instances.Kept(ctx, m.ID, a)
	if err != nil {
		return p, err
	}
	names := f.Instances.Names
	if kept {
		names = f.Instances.LiveNames // its own kept record must not refuse it
	} else {
		name = sliceName(def, a)
	}
	taken, err := names(ctx, m.ID)
	if err != nil {
		return p, err
	}
	if slices.Contains(taken, name) {
		return p, errs.Conflictf("slice %s: %s on %s is held by another slice, binding or kept data; rename the slice tile",
			s.Slug, name, it.Slug)
	}
	held, err := f.Instances.Slots(ctx, m.ID)
	if err != nil {
		return p, err
	}
	fresh := !slices.ContainsFunc(held, func(h store.OperatedSlot) bool { return h.DBName == name })
	first, last, numbered := o.r.File.Slots()
	if !numbered {
		first, last = 1, opfile.MaxSlot // the row still gives the slice its id
	}
	if _, err := f.Instances.AllocateSlot(ctx, m.ID, name, first, last-first+1); err != nil {
		return p, err
	}
	p, err = f.Instances.CreatePendingProvision(ctx, m, s.ID, operated.Slice{DBName: name, DBUser: name})
	if err != nil {
		return p, err
	}
	if err := f.ensureSlice(ctx, it, m, o, p, false); err != nil {
		if refused(err) {
			c := context.WithoutCancel(ctx)
			derr := f.Instances.DeleteProvision(c, p.ID)
			if derr == nil && fresh {
				derr = f.Instances.ReleaseSlot(c, m.ID, name)
			}
			err = errors.Join(err, derr)
		}
		return p, fmt.Errorf("provision %s on %s: %w", name, it.Slug, err)
	}
	p.State = ""
	if kept {
		return p, f.Instances.Forget(ctx, m.ID, name)
	}
	return p, nil
}

// pendingID is slice tile id's provision when it is pending, else "".
func (f *Flow) pendingID(ctx context.Context, sliceTileID string) (string, error) {
	p, ok, err := f.Instances.ProvisionOf(ctx, sliceTileID)
	if !ok || p.State != "pending" {
		return "", err
	}
	return p.ID, err
}

// binding is provision p's binding that match picks.
func (f *Flow) binding(ctx context.Context, provisionID string, match func(store.Binding) bool) (store.Binding, bool, error) {
	bs, err := f.Instances.Bindings(ctx, provisionID)
	if err != nil {
		return store.Binding{}, false, err
	}
	i := slices.IndexFunc(bs, match)
	if i < 0 {
		return store.Binding{}, false, nil
	}
	return bs[i], true, nil
}

func (f *Flow) outsideBind(ctx context.Context, it store.Tile, m store.OperatedInstance, o outside, provisionID string, c store.Tile, access string) (store.Binding, error) {
	var none store.Binding
	ctx, err := f.Tiles.OnNode(ctx, it)
	if err != nil {
		return none, err
	}
	mine := func(b store.Binding) bool { return b.ConsumerTileID == c.ID }
	own, ok, err := f.binding(ctx, provisionID, mine)
	if err != nil {
		return none, err
	}
	// on the row before anything can fail, so the loop finishes it. Only under
	// the lock: before it, this could bring a 'deleting' login back
	if ok && own.State != "deleting" && (own.State != "" || own.Access != access) {
		if own, err = f.Instances.SetBindingState(ctx, own, "pending", own.StateReason, access); err != nil {
			return none, err
		}
	}
	if !ok || own.State != "pending" {
		own.ID = ""
	}
	if err := f.outsideReconcile(ctx, it, m, o, false, own.ID); err != nil {
		if c, ok := errs.IsConflict(err); ok && own.ID != "" { // the row is pending: the loop makes the change
			return none, errs.Conflictf("%s. The change is saved and stackr keeps trying.", strings.TrimSuffix(c.Msg, "."))
		}
		return none, err
	}
	p, err := f.Instances.GetProvision(ctx, provisionID)
	if err != nil {
		return none, err
	}
	if p.State != "" {
		return none, errs.Conflictf("%s is not ready: %s", p.DBName, p.StateReason)
	}
	b, ok, err := f.binding(ctx, p.ID, mine)
	if err != nil {
		return none, err
	}
	if ok && b.State == "deleting" {
		return b, errs.Conflictf("the old login %s is still being removed: %s", b.DBUser, b.StateReason)
	}
	inst := f.facts(ctx, it, m, o.Definition())
	if ok && b.State == "" && b.Access == access {
		want, err := f.mint(ctx, o, inst, p, b)
		if err != nil {
			return b, err
		}
		return f.Instances.SetOutputs(ctx, b, want)
	}
	if ok {
		if b, err = f.Instances.SetBindingState(ctx, b, "pending", "", access); err != nil {
			return b, err
		}
	} else {
		taken, err := f.Instances.Names(ctx, m.ID)
		if err != nil {
			return none, err
		}
		def := o.Definition()
		g := Grant{
			User:     uniqueSliceName(def.SliceName(p.DBName+def.SliceSep+c.Slug), taken, def.SliceSep),
			Password: operated.Password(),
		}
		out, err := f.mint(ctx, o, inst, p, store.Binding{DBUser: g.User, DBPassword: g.Password})
		if err != nil {
			return none, err
		}
		b, err = f.Instances.BindPending(ctx, p, c.ID, operated.Cred{Access: access, User: g.User, Password: g.Password, Outputs: out})
		if err != nil {
			return none, err
		}
	}
	if err := f.ensureGrant(ctx, it, m, o, p, b, false); err != nil {
		if !ok && refused(err) {
			err = errors.Join(err, f.Instances.Unbind(context.WithoutCancel(ctx), b.ID))
		}
		return b, fmt.Errorf("bind %s on %s: %w", b.DBUser, p.DBName, err)
	}
	b, _, err = f.binding(ctx, p.ID, mine)
	return b, err
}

// outsideUnbind marks the row first, so a login that cannot go now still goes
// later. The caller holds the lock.
func (f *Flow) outsideUnbind(ctx context.Context, it store.Tile, m store.OperatedInstance, o outside, provisionID, bindingID string) error {
	ctx, err := f.Tiles.OnNode(ctx, it)
	if err != nil {
		return err
	}
	mine := func(b store.Binding) bool { return b.ID == bindingID }
	b, ok, err := f.binding(ctx, provisionID, mine)
	if err != nil || !ok {
		return err
	}
	if _, err := f.Instances.SetBindingState(ctx, b, "deleting", b.StateReason, ""); err != nil {
		return err
	}
	now, stale, headErr := f.outsideHead(ctx, it, m, o, false)
	if held := f.loginsHeld(ctx, m.ID, headErr); held != nil {
		b, ok, berr := f.binding(ctx, provisionID, mine)
		if ok {
			_, berr = f.Instances.SetBindingState(ctx, b, "deleting", held.Error(), "")
		}
		return errors.Join(held, berr)
	}
	// what reconcile cannot do for other rows is not this call's
	if headErr == nil {
		if err := f.outsideRest(ctx, it, m, o, false, bindingID, now, stale); err != nil {
			slog.Debug("operator: reconcile", "tile", it.ID, "err", err)
		}
	}
	p, err := f.Instances.GetProvision(ctx, provisionID)
	if errors.Is(err, errs.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	b, ok, err = f.binding(ctx, provisionID, mine)
	if err != nil || !ok {
		return err
	}
	return f.dropGrant(ctx, it, m, o, p, b, false)
}

// outsideDrop is Drop. Keeping never marks the slice 'deleting': the row does
// not say keep or drop, and a later pass would drop kept data. Keeping one that
// is marked calls the drop off. One the engine says was never made is dropped
// either way.
func (f *Flow) outsideDrop(ctx context.Context, m store.OperatedInstance, o outside, p store.Provision, drop bool, log io.Writer) error {
	it, err := f.Tiles.Get(ctx, m.TileID)
	if err != nil {
		return err
	}
	if ctx, err = f.Tiles.OnNode(ctx, it); err != nil {
		return err
	}
	// read before the wait for the lock: only a change since calls the drop off.
	// A forced drop of a slice set to keep is not one.
	wanted := false
	if drop {
		if wanted, err = f.dropWanted(ctx, p); err != nil {
			return err
		}
	}
	mu := f.poolerLock(m.ID)
	mu.Lock()
	defer mu.Unlock()
	p, err = f.Instances.GetProvision(ctx, p.ID)
	if errors.Is(err, errs.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	addr := func() (operated.Address, error) {
		t, err := f.Tiles.Get(ctx, p.TileID)
		if err != nil {
			return operated.Address{}, err
		}
		return f.address(ctx, t)
	}
	never := false
	if !drop {
		if never, err = f.neverMade(ctx, p); err != nil {
			return err
		}
	}
	was, why := p.State, p.StateReason
	switch {
	case drop:
		if p, err = f.Instances.SetProvisionState(ctx, p, "deleting", ""); err != nil {
			return err
		}
	case p.State == "deleting":
		done, err := f.dropDone(ctx, it, m.ID, p)
		if err != nil {
			return err
		}
		if done {
			logf(log, "dropped %s\n", p.DBName)
			return f.forgetSlice(ctx, m.ID, p)
		}
		if _, err := addr(); err != nil {
			return err
		}
		// off on the row first, so no pass after this one drops it. Settled, not
		// pending: pending reads as never made
		if p, err = f.Instances.SetProvisionState(ctx, p, "", ""); err != nil {
			return err
		}
	default:
		// before anything goes: data kept without its address is never found again
		if _, err := addr(); err != nil {
			return err
		}
	}
	now, stale, headErr := f.outsideHead(ctx, it, m, o, false)
	cur, err := f.Instances.GetProvision(ctx, p.ID)
	if errors.Is(err, errs.ErrNotFound) {
		logf(log, "dropped %s\n", p.DBName) // its drop had ended, the head recorded it
		return nil
	}
	if err != nil {
		return err
	}
	p = cur
	if drop && headErr != nil {
		_, serr := f.Instances.SetProvisionState(context.WithoutCancel(ctx), p, "deleting", headErr.Error())
		return errors.Join(headErr, serr)
	}
	own := ""
	if drop {
		own = p.ID // a kept slice's logins are replayed first: a failed keep leaves them live
	}
	if never && headErr == nil {
		drop = f.askNeverMade(ctx, it, m, o, p)
		own = p.ID // asked already
		if p, err = f.Instances.GetProvision(ctx, p.ID); err != nil {
			return err
		}
		if drop {
			if p, err = f.Instances.SetProvisionState(ctx, p, "deleting", ""); err != nil {
				return err
			}
		}
	}
	if headErr == nil {
		if err := f.outsideRest(ctx, it, m, o, false, own, now, stale); err != nil {
			slog.Debug("operator: reconcile", "tile", it.ID, "err", err)
		}
	}
	if wanted {
		still, err := f.dropWanted(ctx, p)
		if err != nil {
			return err
		}
		if !still {
			if stale { // the replay above left p out: still owed
				if err := f.Instances.SetReplayed(ctx, m.ID, ""); err != nil {
					return err
				}
			}
			if was != "deleting" {
				if _, err := f.Instances.SetProvisionState(ctx, p, was, why); err != nil {
					return err
				}
			}
			return errs.Conflictf("On remove of %s was set to keep meanwhile. Nothing was dropped.", p.DBName)
		}
	}
	if drop {
		kept, err := f.dropSlice(ctx, it, m, o, p, false, wanted)
		if err != nil {
			return err
		}
		logDropped(log, p.DBName, kept)
		return nil
	}
	bs, err := f.Instances.Bindings(ctx, p.ID)
	if err != nil {
		return err
	}
	if len(bs) > 0 {
		if held := f.loginsHeld(ctx, m.ID, headErr); held != nil {
			return held
		}
	}
	for _, b := range bs {
		if err := f.dropGrant(ctx, it, m, o, p, b, false); err != nil {
			return err
		}
	}
	a, err := addr() // now: a rename while the logins went moved it
	if err != nil {
		return err
	}
	if err := f.Instances.Keep(ctx, m.ID, a, p.DBName); err != nil {
		return err
	}
	logf(log, "kept %s on the instance (on_remove: keep)\n", p.DBName)
	return f.Instances.DeleteProvision(ctx, p.ID)
}

func logDropped(log io.Writer, name string, kept bool) {
	if kept {
		logf(log, "kept %s on the instance (on_remove: keep)\n", name)
		return
	}
	logf(log, "dropped %s\n", name)
}

// Guarded says b's login is on an imported engine: its row must not go while
// the login is still there.
func (f *Flow) Guarded(ctx context.Context, b store.Binding) (bool, error) {
	p, err := f.Instances.GetProvision(ctx, b.ProvisionID)
	if err != nil {
		return false, err
	}
	m, err := f.Instances.Get(ctx, p.InstanceID)
	return m.OperatorRevisionID != nil, err
}

// Watch finishes what is owed on imported engines every tick until ctx ends:
// a new start's logins, pending rows and deleting rows.
func (f *Flow) Watch(ctx context.Context, every time.Duration) {
	var wg sync.WaitGroup
	defer wg.Wait()
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			f.Tick(ctx, &wg)
		}
	}
}

// Tick is one pass of Watch. An instance whose lock is held is skipped, and
// each runs on its own, so one that hangs stalls no other.
func (f *Flow) Tick(ctx context.Context, wg *sync.WaitGroup) {
	for _, name := range outsideNow().everyName() {
		ms, err := f.Instances.WithEngine(ctx, name)
		if err != nil {
			slog.Warn("operator: list instances", "engine", name, "err", err)
			continue
		}
		for _, m := range ms {
			o, imported, err := outsideOf(m)
			if !imported || err != nil {
				continue
			}
			mu := f.poolerLock(m.ID)
			if !mu.TryLock() {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer mu.Unlock()
				it, err := f.Tiles.Get(ctx, m.TileID)
				if err != nil {
					return
				}
				nctx, err := f.Tiles.OnNode(ctx, it)
				if err == nil {
					err = f.outsideReconcile(nctx, it, m, o, true, "")
				}
				if err != nil { // a stopped instance says this every tick
					slog.Debug("operator: reconcile", "tile", it.ID, "err", err)
				}
			}()
		}
	}
}
