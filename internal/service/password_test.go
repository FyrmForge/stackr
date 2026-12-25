package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

var pwMeta = RequestMeta{IP: "203.0.113.7", UserAgent: "curl/8"}

// limited reports whether err is the limiter's refusal.
func limited(err error) bool {
	var r passwordRefusal
	return errors.As(err, &r) && r.Limited
}

// Six wrong tries lock the prompts for the user. The sixth uses the right
// password and is still refused, so no hash check ran for it.
func TestPasswordLimitHoldsTheRightPassword(t *testing.T) {
	t.Parallel()
	w, adm := secWorld(t)
	ctx := context.Background()
	for i := range 5 {
		err := w.orch.checkPassword(ctx, adm.User.ID, "wrong", "show recovery key", pwMeta)
		if _, ok := errs.IsInvalid(err); !ok || limited(err) {
			t.Fatalf("try %d: err = %v, want a wrong password", i+1, err)
		}
	}
	err := w.orch.checkPassword(ctx, adm.User.ID, adminPW, "show recovery key", pwMeta)
	if !limited(err) {
		t.Fatalf("sixth try with the right password: err = %v, want limited", err)
	}
	if bad, _ := errs.IsInvalid(err); bad.Field != "password" {
		t.Errorf("field = %q, want password", bad.Field)
	}
}

// The limit is shared by every prompt: a right password at master key
// rotation is refused once the recovery key prompt used up the window.
func TestPasswordLimitSharedAcrossPrompts(t *testing.T) {
	t.Parallel()
	w, adm := secWorld(t)
	ctx := context.Background()
	for range 5 {
		_, err := w.orch.RevealRecoveryKey(ctx, adm.User.ID, "wrong", pwMeta)
		if err == nil {
			t.Fatal("a wrong password was accepted")
		}
	}
	if err := w.orch.RotateMasterKey(ctx, adm.User.ID, adminPW, pwMeta); !limited(err) {
		t.Fatalf("rotate master key with the right password: err = %v, want limited", err)
	}
	if _, err := os.Stat(filepath.Join(w.orch.cfg.DataDir, installspec.KeyNextFile)); err == nil {
		t.Error("a next key was written behind the limit")
	}
}

// Ten parallel wrong tries: only five reach the check.
func TestPasswordParallelTriesTakeSlotsFirst(t *testing.T) {
	t.Parallel()
	w, adm := secWorld(t)
	ctx := context.Background()
	var calls atomic.Int32
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = w.orch.guardPassword(ctx, adm.User.ID, "show recovery key", "password", pwMeta, func() error {
				calls.Add(1)
				return errs.Invalidf("password", "the password is wrong")
			})
		}()
	}
	wg.Wait()
	if n := calls.Load(); n != 5 {
		t.Fatalf("checks run = %d, want 5", n)
	}
}

// A right password gives its slot back, so ten right ones in a row pass.
func TestPasswordRightGivesSlotBack(t *testing.T) {
	t.Parallel()
	w, adm := secWorld(t)
	ctx := context.Background()
	for i := range 10 {
		if err := w.orch.checkPassword(ctx, adm.User.ID, adminPW, "show recovery key", pwMeta); err != nil {
			t.Fatalf("right password %d: %v", i+1, err)
		}
	}
}

// A weak new password costs no slot: ten weak ones, then five wrong current
// passwords are still checked, and only the sixth is limited.
func TestChangePasswordWeakNewCostsNoSlot(t *testing.T) {
	t.Parallel()
	w, adm := secWorld(t)
	ctx := context.Background()
	for range 10 {
		err := w.orch.ChangePassword(ctx, adm.User.ID, adminPW, "short", pwMeta)
		if bad, ok := errs.IsInvalid(err); !ok || bad.Field != "password" || limited(err) {
			t.Fatalf("weak new password: err = %v", err)
		}
	}
	for i := range 5 {
		err := w.orch.ChangePassword(ctx, adm.User.ID, "wrong", "a new long password", pwMeta)
		if bad, ok := errs.IsInvalid(err); !ok || bad.Field != "current_password" || limited(err) {
			t.Fatalf("wrong current %d: err = %v", i+1, err)
		}
	}
	if err := w.orch.ChangePassword(ctx, adm.User.ID, "wrong", "a new long password", pwMeta); !limited(err) {
		t.Fatalf("sixth wrong current: err = %v, want limited", err)
	}
}

// Five wrong tries and two limited ones leave six rows: one per wrong try,
// and one for the whole limited window. Each has the address and the actor.
func TestPasswordRefusedRows(t *testing.T) {
	t.Parallel()
	w, adm := secWorld(t)
	ctx := store.WithActor(context.Background(), adm.User.ID, "")
	for range 7 {
		_ = w.orch.checkPassword(ctx, adm.User.ID, "wrong", "show recovery key", pwMeta)
	}
	es := events(t, w, "password.refused")
	if len(es) != 6 {
		t.Fatalf("rows = %d, want 6: %+v", len(es), es)
	}
	for _, e := range es {
		if e.IP != pwMeta.IP || e.ActorID != adm.User.ID || e.TargetKind != "user" || e.TargetID != adm.User.ID {
			t.Errorf("row = %+v", e)
		}
	}
	if n := count(t, w, `SELECT COUNT(*) FROM security_events WHERE action = ? AND detail = ?`, "password.refused", "show recovery key, too many tries"); n != 1 {
		t.Errorf("limited rows = %d, want 1", n)
	}
}

// Another user's wrong tries do not lock this user out.
func TestPasswordLimitIsPerUser(t *testing.T) {
	t.Parallel()
	w, adm := secWorld(t)
	ctx := context.Background()
	other, err := w.orch.users.Register(ctx, "other@x.test", pwHash(t, adminPW), "Other")
	must(t, err)
	for range 6 {
		_ = w.orch.checkPassword(ctx, other.ID, "wrong", "show recovery key", pwMeta)
	}
	must(t, w.orch.checkPassword(ctx, adm.User.ID, adminPW, "show recovery key", pwMeta))
}

// The window is fifteen minutes from its first try; after it, tries work
// again. The limiter is tested on its own: the clock is the only input.
func TestPasswordWindowEndsAfterFifteenMinutes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var p pwTries
		for range passwordSlots {
			if ok, _, _ := p.take("u"); !ok {
				t.Fatal("refused inside the window")
			}
		}
		if ok, reset, _ := p.take("u"); ok || reset.Sub(time.Now()) != passwordWindow {
			t.Fatalf("sixth try: ok %v, reset in %v", ok, reset.Sub(time.Now()))
		}
		time.Sleep(passwordWindow - time.Second)
		if ok, _, _ := p.take("u"); ok {
			t.Fatal("open again a second early")
		}
		time.Sleep(time.Second)
		if ok, _, _ := p.take("u"); !ok {
			t.Fatal("still refused after the window")
		}
	})
}

// A password change whose audit row cannot be written does not happen.
func TestChangePasswordNeedsItsRow(t *testing.T) {
	t.Parallel()
	w, adm := secWorld(t)
	ctx := store.WithActor(context.Background(), adm.User.ID, "")
	before := adm.User.PasswordHash
	breakAudit(t, w)
	if err := w.orch.ChangePassword(ctx, adm.User.ID, adminPW, "a new long password", pwMeta); err == nil {
		t.Fatal("the change passed with a broken log")
	}
	if u, _ := w.orch.users.Get(ctx, adm.User.ID); u.PasswordHash != before {
		t.Error("the hash changed although its row failed")
	}
}

// An admin reset whose audit row cannot be written does not happen either.
func TestSetPasswordNeedsItsRow(t *testing.T) {
	t.Parallel()
	w, adm := secWorld(t)
	ctx := store.WithActor(context.Background(), adm.User.ID, "")
	before := adm.User.PasswordHash
	breakAudit(t, w)
	if err := w.orch.SetPassword(ctx, adm.User.ID, "a new long password"); err == nil {
		t.Fatal("the reset passed with a broken log")
	}
	if u, _ := w.orch.users.Get(ctx, adm.User.ID); u.PasswordHash != before {
		t.Error("the hash changed although its row failed")
	}
}

// Hanging up while the hash check runs must not hide the wrong try.
func TestPasswordRefusedRowSurvivesAHangUp(t *testing.T) {
	w := newWorld(t)
	ctx, cancel := context.WithCancel(context.Background())
	err := w.orch.guardPassword(ctx, "u1", "p", "password", RequestMeta{}, func() error {
		cancel()
		return errs.Invalidf("password", "wrong")
	})
	if err == nil {
		t.Fatal("no refusal")
	}
	es, err := w.orch.SecurityLog(context.Background(), SecurityFilter{Action: "password.refused"})
	must(t, err)
	if len(es) != 1 {
		t.Fatalf("rows = %d, want 1", len(es))
	}
}
