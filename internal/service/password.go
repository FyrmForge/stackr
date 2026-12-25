package service

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Every password prompt (recovery key, master key, change my password, node
// shell) goes through guardPassword: one limit per user across all of them.
const (
	passwordSlots  = 5
	passwordWindow = 15 * time.Minute
)

// passwordRefusal is a refused password prompt. It is an errs.Invalid on the
// prompt's field, so each form shows it where a wrong password shows. Limited
// marks a window that no hash check reached; First marks its first refusal.
type passwordRefusal struct {
	bad     errs.Invalid
	Limited bool
	First   bool
}

func (e passwordRefusal) Error() string { return e.bad.Error() }
func (e passwordRefusal) Unwrap() error { return e.bad }

type pwWindow struct {
	n      int
	reset  time.Time
	logged bool // the limited row of this window is written
}

// pwTries is the per-user window of password tries. Each prompt takes a slot
// before its check, so parallel guesses cannot all pass; a right password
// gives its slot back.
// ponytail: in memory, one lock, a restart clears it; keys are user ids, so
// the map stays as small as the user list.
type pwTries struct {
	mu sync.Mutex
	m  map[string]pwWindow
}

// take takes a slot for userID. first is set on the first refusal of a
// window, so one limited window leaves one row.
func (t *pwTries) take(userID string) (ok bool, reset time.Time, first bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[string]pwWindow{}
	}
	now := time.Now()
	w := t.m[userID]
	if !now.Before(w.reset) {
		w = pwWindow{reset: now.Add(passwordWindow)}
	}
	if w.n >= passwordSlots {
		first = !w.logged
		w.logged = true
		t.m[userID] = w
		return false, w.reset, first
	}
	w.n++
	t.m[userID] = w
	return true, w.reset, false
}

// give hands back a slot taken on userID in the window that ends at reset; a
// window that rolled over meanwhile is not lowered.
func (t *pwTries) give(userID string, reset time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if w, ok := t.m[userID]; ok && w.reset.Equal(reset) && w.n > 0 {
		w.n--
		t.m[userID] = w
	}
}

// guardPassword runs check for one prompt. It takes a slot first, so a
// limited user is refused with no check at all. A wrong password (check's
// error is an Invalid on field) keeps its slot and is logged. Any other
// outcome gives the slot back, so a right password, a database error and a
// weak new password cost nothing.
func (o *Orchestrator) guardPassword(ctx context.Context, userID, prompt, field string, meta RequestMeta, check func() error) error {
	ok, reset, first := o.passwords.take(userID)
	if !ok {
		if first {
			o.logPassword(ctx, userID, prompt+", too many tries", meta)
		}
		wait := max(1, int(time.Until(reset).Round(time.Minute).Minutes()))
		unit := "minutes"
		if wait == 1 {
			unit = "minute"
		}
		return passwordRefusal{
			bad:     errs.Invalid{Field: field, Msg: fmt.Sprintf("Too many tries. Try again in %d %s.", wait, unit)},
			Limited: true,
			First:   first,
		}
	}
	err := check()
	if bad, isBad := errs.IsInvalid(err); isBad && bad.Field == field {
		o.logPassword(ctx, userID, prompt, meta)
		return passwordRefusal{bad: bad}
	}
	o.passwords.give(userID, reset)
	return err
}

// checkPassword is the password check of a prompt that only confirms who is
// asking. A wrong one is refused on the password field.
func (o *Orchestrator) checkPassword(ctx context.Context, userID, password, prompt string, meta RequestMeta) error {
	return o.guardPassword(ctx, userID, prompt, "password", meta, func() error {
		return o.users.VerifyPassword(ctx, userID, password)
	})
}

// logPassword writes one password.refused row for the actor in ctx. A failed
// write is logged and the refusal still stands. A caller that hangs up does
// not get out of its row.
func (o *Orchestrator) logPassword(ctx context.Context, userID, detail string, meta RequestMeta) {
	ctx = context.WithoutCancel(ctx)
	by, key := store.ActorFrom(ctx)
	err := o.store.Tx(ctx, func(tx store.Tx) error {
		return audit(tx).Append(ctx, securitylog.Event{
			Action: securitylog.PasswordRefused, ActorID: by, KeyID: key,
			TargetKind: "user", TargetID: userID, Detail: detail,
			IP: meta.IP, UserAgent: meta.agent(),
		})
	})
	if err != nil {
		slog.Error("audit", "action", securitylog.PasswordRefused, "error", err.Error(), "detail", detail)
	}
}
