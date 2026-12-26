package service

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// shellWorld is an admin with a session (no key), the node shell switched on
// and one online worker w1. opts go to newWorld.
func shellWorld(t *testing.T, opts ...Option) (*world, *Principal) {
	t.Helper()
	w := newWorld(t, opts...)
	u, err := w.orch.users.CreateAdmin(context.Background(), "adm@x.test", pwHash(t, adminPW), "Adm")
	must(t, err)
	ctx := context.Background()
	must(t, w.orch.settings.Set(ctx, "node_shell", "true"))
	shellNode(t, w, "w1", node.StatusOnline)
	by := &Principal{User: u}
	by.Access.ID, by.Access.Active, by.Access.Admin = u.ID, true, true
	return w, by
}

func shellNode(t *testing.T, w *world, id, status string) {
	t.Helper()
	must(t, w.orch.store.Nodes.Create(context.Background(), store.Node{ID: id, Name: id, Role: node.Worker, Status: status, CreatedAt: time.Now()}))
}

// refusedAs reports whether err is a shell refusal for reason.
func refusedAs(err error, reason string) bool {
	var r ShellRefusal
	return errors.As(err, &r) && r.Reason == reason
}

// shellRefusedRows counts node.shell_refused rows about node w1.
func shellRefusedRows(t *testing.T, w *world) int {
	t.Helper()
	n := 0
	for _, e := range events(t, w, securitylog.NodeShellRefused) {
		if e.TargetID == "w1" {
			n++
		}
	}
	return n
}

// Each refusal is its own typed reason and writes one node.shell_refused row
// that names the reason and the node, and nothing is started.
func TestNodeShellTicketRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cases := []struct {
		name   string
		setup  func(t *testing.T, w *world)
		pw     string
		reason string
		detail string
	}{
		{"setting off", func(t *testing.T, w *world) { must(t, w.orch.settings.Set(ctx, "node_shell", "false")) }, adminPW, ShellOff, "setting off, w1"},
		{"node offline", func(t *testing.T, w *world) { setStatus(t, w.orch, "w1", node.StatusOffline) }, adminPW, ShellOffline, "node offline, w1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w, by := shellWorld(t)
			c.setup(t, w)
			tk, err := w.orch.NodeShellTicket(ctx, by, "sess-1", "w1", c.pw, pwMeta)
			if !refusedAs(err, c.reason) {
				t.Fatalf("err = %v, want reason %q", err, c.reason)
			}
			if tk != "" {
				t.Error("a ticket came out of a refusal")
			}
			if n := shellRefusedRows(t, w); n != 1 {
				t.Fatalf("node.shell_refused rows = %d, want 1", n)
			}
			if es := events(t, w, securitylog.NodeShellRefused); es[0].Detail != c.detail || es[0].KeyID != "" {
				t.Errorf("row = %+v, want detail %q, no key", es[0], c.detail)
			}
		})
	}
}

// A wrong password is a field error on the form and one password.refused row,
// with no second row about the node shell.
func TestNodeShellTicketWrongPasswordIsAFormError(t *testing.T) {
	t.Parallel()
	w, by := shellWorld(t)
	_, err := w.orch.NodeShellTicket(context.Background(), by, "sess-1", "w1", "wrong", pwMeta)
	if bad, ok := errs.IsInvalid(err); !ok || bad.Field != "password" {
		t.Fatalf("err = %v, want an Invalid on password", err)
	}
	if n := events(t, w, securitylog.PasswordRefused); len(n) != 1 {
		t.Errorf("password.refused rows = %d, want 1", len(n))
	}
	if n := shellRefusedRows(t, w); n != 0 {
		t.Errorf("node.shell_refused rows = %d, want 0", n)
	}
}

// A key, or no session, is refused before anything is read or written.
func TestNodeShellTicketNeedsASession(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w, by := shellWorld(t)
	keyed := *by
	keyed.KeyID = "k-1"
	for name, call := range map[string]func() error{
		"no session id": func() error { _, err := w.orch.NodeShellTicket(ctx, by, "", "w1", adminPW, pwMeta); return err },
		"api key": func() error {
			_, err := w.orch.NodeShellTicket(ctx, &keyed, "sess-1", "w1", adminPW, pwMeta)
			return err
		},
	} {
		if err := call(); !errors.Is(err, errs.ErrRefused) {
			t.Errorf("%s: err = %v, want refused", name, err)
		}
	}
	if n := shellRefusedRows(t, w); n != 0 {
		t.Errorf("rows = %d, want none", n)
	}
}

// The admin's own password, admin grant or a reset within 24 hours holds the
// shell. 25 hours ago, or another user, does not. Real verbs for the "now"
// rows; hand made rows for the old ones and other users.
func TestNodeShellCoolingOff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	row := func(w *world, userID, action, detail string, age time.Duration) {
		t.Helper()
		must(t, w.orch.store.SecurityEvents.Create(ctx, store.SecurityEvent{
			ID: uuid.NewString(), At: time.Now().Add(-age), Action: action,
			TargetKind: "user", TargetID: userID, Detail: detail,
		}))
	}
	cases := []struct {
		name  string
		setup func(t *testing.T, w *world, userID string)
		held  bool
	}{
		{"password set now", func(t *testing.T, w *world, id string) {
			must(t, w.orch.SetPassword(ctx, id, "new password 2"))
		}, true},
		{"password changed now", func(t *testing.T, w *world, id string) {
			must(t, w.orch.ChangePassword(ctx, id, "sess-1", adminPW, "new password 2", pwMeta))
		}, true},
		{"password reset an hour ago", func(t *testing.T, w *world, id string) {
			row(w, id, securitylog.PasswordReset, "", time.Hour)
		}, true},
		{"made admin an hour ago", func(t *testing.T, w *world, id string) {
			row(w, id, securitylog.UserAdmin, adminGranted, time.Hour)
		}, true},
		{"password set 25 hours ago", func(t *testing.T, w *world, id string) {
			row(w, id, securitylog.PasswordSet, "", 25*time.Hour)
		}, false},
		{"another user's password set now", func(t *testing.T, w *world, id string) {
			row(w, uuid.NewString(), securitylog.PasswordSet, "", 0)
		}, false},
		{"enabled again an hour ago", func(t *testing.T, w *world, id string) {
			row(w, id, "user.enable", "", time.Hour)
		}, true},
		{"disabled an hour ago", func(t *testing.T, w *world, id string) {
			row(w, id, "user.disable", "", time.Hour)
		}, false},
		{"enabled 25 hours ago", func(t *testing.T, w *world, id string) {
			row(w, id, "user.enable", "", 25*time.Hour)
		}, false},
		{"admin removed an hour ago", func(t *testing.T, w *world, id string) {
			row(w, id, securitylog.UserAdmin, adminRemoved, time.Hour)
		}, false},
		{"first admin, no rows", func(t *testing.T, w *world, id string) {}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w, by := shellWorld(t)
			c.setup(t, w, by.User.ID)
			pw := adminPW
			if c.name == "password changed now" {
				pw = "new password 2"
			}
			tk, err := w.orch.NodeShellTicket(ctx, by, "sess-1", "w1", pw, pwMeta)
			if c.held {
				if !refusedAs(err, ShellCoolingOff) || tk != "" {
					t.Fatalf("err = %v, want cooling off", err)
				}
				if n := shellRefusedRows(t, w); n != 1 {
					t.Errorf("rows = %d, want 1", n)
				}
				return
			}
			if err != nil || tk == "" {
				t.Fatalf("err = %v, ticket %q: want a ticket", err, tk)
			}
		})
	}
}

// A failed read of the log refuses: the shell fails closed.
func TestNodeShellCoolingOffFailedReadRefuses(t *testing.T) {
	t.Parallel()
	w, by := shellWorld(t)
	breakAudit(t, w)
	tk, err := w.orch.NodeShellTicket(context.Background(), by, "sess-1", "w1", adminPW, pwMeta)
	if err == nil || tk != "" {
		t.Fatalf("ticket %q, err %v: want a refusal", tk, err)
	}
}

// Every wrong try writes one password.refused row, a limited window one more,
// and neither writes a node.shell_refused row.
func TestNodeShellWrongPasswordRowsAndLimit(t *testing.T) {
	t.Parallel()
	w, by := shellWorld(t)
	ctx := context.Background()
	for i := range 5 {
		if _, err := w.orch.NodeShellTicket(ctx, by, "sess-1", "w1", "wrong", pwMeta); err == nil || limited(err) {
			t.Fatalf("try %d: err = %v, want a wrong password", i+1, err)
		}
	}
	for range 3 {
		if _, err := w.orch.NodeShellTicket(ctx, by, "sess-1", "w1", adminPW, pwMeta); !limited(err) {
			t.Fatalf("right password in a limited window: err = %v, want limited", err)
		}
	}
	if n := len(events(t, w, securitylog.PasswordRefused)); n != 6 {
		t.Errorf("password.refused rows = %d, want 6 (five wrong, one for the window)", n)
	}
	if n := shellRefusedRows(t, w); n != 0 {
		t.Errorf("node.shell_refused rows = %d, want 0", n)
	}
}

// The ticket is random, opaque in the store, and a session keeps at most
// three unused tickets: the fourth drops the oldest.
func TestNodeShellTicketIssue(t *testing.T) {
	t.Parallel()
	w, by := shellWorld(t)
	ctx := context.Background()
	var tickets []string
	for range 4 {
		tk, err := w.orch.NodeShellTicket(ctx, by, "sess-1", "w1", adminPW, pwMeta)
		must(t, err)
		if raw, err := base64.RawURLEncoding.DecodeString(tk); err != nil || len(raw) != 32 {
			t.Fatalf("ticket %q is not 32 random bytes", tk)
		}
		tickets = append(tickets, tk)
	}
	for _, tk := range tickets[1:] {
		if _, ok := w.orch.shells.m[sha256.Sum256([]byte(tk))]; !ok {
			t.Fatalf("ticket %q is not stored under its hash", tk)
		}
	}
	if err := w.orch.takeTicket(tickets[0], "sess-1", by.User.ID, "w1"); err == nil {
		t.Error("the oldest ticket is still usable after a fourth was issued")
	}
	for _, tk := range tickets[1:] {
		if err := w.orch.takeTicket(tk, "sess-1", by.User.ID, "w1"); err != nil {
			t.Errorf("ticket %q: %v", tk, err)
		}
	}
}

// A ticket works once, for its own session, user and node. A presented ticket
// that does not match is refused and burnt.
func TestNodeShellTicketTake(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name             string
		sess, user, node string
		burnt            bool
	}{
		{"own session, user and node", "s1", "u1", "n1", false},
		{"another session", "s2", "u1", "n1", true},
		{"another user", "s1", "u2", "n1", true},
		{"another node", "s1", "u1", "n2", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var o Orchestrator
			tk, err := o.issueTicket("s1", "u1", "n1")
			must(t, err)
			err = o.takeTicket(tk, c.sess, c.user, c.node)
			if (err == nil) == c.burnt {
				t.Fatalf("take = %v, want refused=%v", err, c.burnt)
			}
			if c.burnt {
				if err := o.takeTicket(tk, "s1", "u1", "n1"); err == nil {
					t.Error("a refused ticket was still usable")
				}
				return
			}
			if err := o.takeTicket(tk, "s1", "u1", "n1"); err == nil {
				t.Error("a used ticket was taken twice")
			}
		})
	}
}

// A ticket is good for 30 seconds only.
func TestNodeShellTicketExpires(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var o Orchestrator
		tk, err := o.issueTicket("s1", "u1", "n1")
		must(t, err)
		time.Sleep(29 * time.Second)
		if err := o.takeTicket(tk, "s1", "u1", "n1"); err != nil {
			t.Fatalf("at 29 seconds: %v", err)
		}
		tk, err = o.issueTicket("s1", "u1", "n1")
		must(t, err)
		time.Sleep(31 * time.Second)
		if err := o.takeTicket(tk, "s1", "u1", "n1"); err == nil {
			t.Fatal("a ticket was taken after 30 seconds")
		}
	})
}

// Two sockets race for one ticket: exactly one wins.
func TestNodeShellTicketRace(t *testing.T) {
	t.Parallel()
	var o Orchestrator
	tk, err := o.issueTicket("s1", "u1", "n1")
	must(t, err)
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if o.takeTicket(tk, "s1", "u1", "n1") == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("wins = %d, want 1", wins)
	}
}

// A real grant holds the new admin's node shell, a removal does not, and a
// save that changes nothing writes nothing. No row, no grant.
func TestNodeShellAdminGrantIsLogged(t *testing.T) {
	t.Parallel()
	w, by := shellWorld(t)
	ctx := WithActor(context.Background(), by.User.ID, "k-1")
	u, err := w.orch.users.Register(ctx, "second@x.test", pwHash(t, adminPW), "Second")
	must(t, err)
	must(t, w.orch.SetAdmin(ctx, u.ID, true))
	must(t, w.orch.SetAdmin(ctx, u.ID, true))
	es := events(t, w, securitylog.UserAdmin)
	if len(es) != 1 || es[0].Detail != adminGranted || es[0].ActorID != by.User.ID || es[0].KeyID != "k-1" || es[0].TargetKind != "user" || es[0].TargetID != u.ID {
		t.Fatalf("grant rows = %+v", es)
	}
	second, err := w.orch.SessionPrincipal(ctx, u.ID)
	must(t, err)
	if _, err := w.orch.NodeShellTicket(ctx, second, "sess-2", "w1", adminPW, pwMeta); !refusedAs(err, ShellCoolingOff) {
		t.Errorf("new admin: err = %v, want cooling off", err)
	}
	if _, err := w.orch.NodeShellTicket(ctx, by, "sess-1", "w1", adminPW, pwMeta); err != nil {
		t.Errorf("the admin who granted is held too: %v", err)
	}
	must(t, w.orch.SetAdmin(ctx, u.ID, false))
	if es := events(t, w, securitylog.UserAdmin); len(es) != 2 || es[0].Detail != adminRemoved {
		t.Fatalf("removal rows = %+v", es)
	}
	breakAudit(t, w)
	if err := w.orch.SetAdmin(ctx, u.ID, true); err == nil {
		t.Error("granted with no row")
	}
	if got, _ := w.orch.users.Get(ctx, u.ID); got.Admin() {
		t.Error("the refused grant went through")
	}
}

// NodeShellState and NodeShellTicket refuse for the same reason. The state
// read writes no row and hands out no ticket.
func TestNodeShellTicketStateAgrees(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cases := []struct {
		name   string
		setup  func(t *testing.T, w *world, by *Principal)
		reason string // "" = a shell may open
	}{
		{"open", func(*testing.T, *world, *Principal) {}, ""},
		{"setting off", func(t *testing.T, w *world, _ *Principal) {
			must(t, w.orch.settings.Set(ctx, "node_shell", "false"))
		}, ShellOff},
		{"node offline", func(t *testing.T, w *world, _ *Principal) {
			setStatus(t, w.orch, "w1", node.StatusOffline)
		}, ShellOffline},
		{"cooling off", func(t *testing.T, w *world, by *Principal) {
			must(t, w.orch.SetPassword(ctx, by.User.ID, "new password 2"))
		}, ShellCoolingOff},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w, by := shellWorld(t)
			c.setup(t, w, by)
			before := len(events(t, w, securitylog.NodeShellRefused))
			st, err := w.orch.NodeShellState(ctx, by.User.ID, "w1")
			if err != nil {
				t.Fatalf("state: %v", err)
			}
			if st.Reason != c.reason {
				t.Fatalf("state = %q, want %q", st.Reason, c.reason)
			}
			if n := len(events(t, w, securitylog.NodeShellRefused)); n != before {
				t.Errorf("state wrote %d refusal rows, want 0", n-before)
			}
			_, err = w.orch.NodeShellTicket(ctx, by, "sess-1", "w1", adminPW, pwMeta)
			if c.reason == "" {
				if err != nil {
					t.Errorf("ticket = %v, want none refused", err)
				}
				return
			}
			if !refusedAs(err, c.reason) {
				t.Errorf("ticket err = %v, want reason %q", err, c.reason)
			}
		})
	}
}

// An admin who was disabled and enabled again is held for a day, with the
// right password.
func TestNodeShellHeldAfterDisableThenEnable(t *testing.T) {
	t.Parallel()
	w, by := shellWorld(t)
	ctx := context.Background()
	two, err := w.orch.users.Register(ctx, "two@x.test", pwHash(t, adminPW), "Two")
	must(t, err)
	must(t, w.orch.SetAdmin(ctx, two.ID, true)) // a second admin, so the first may be disabled
	must(t, w.orch.DisableUser(ctx, by.User.ID))
	must(t, w.orch.EnableUser(ctx, by.User.ID))
	tk, err := w.orch.NodeShellTicket(ctx, by, "sess-1", "w1", adminPW, pwMeta)
	if !refusedAs(err, ShellCoolingOff) || tk != "" {
		t.Fatalf("err = %v, want cooling off", err)
	}
}

// Enabling an account that is already on writes no row and holds nothing.
func TestEnableOfActiveAdminWritesNoHold(t *testing.T) {
	t.Parallel()
	w, by := shellWorld(t)
	ctx := context.Background()
	must(t, w.orch.EnableUser(ctx, by.User.ID))
	if n := count(t, w, `SELECT COUNT(*) FROM security_events WHERE action = ?`, "user.enable"); n != 0 {
		t.Fatalf("user.enable rows = %d, want 0", n)
	}
	if _, err := w.orch.NodeShellTicket(ctx, by, "sess-1", "w1", adminPW, pwMeta); err != nil {
		t.Fatalf("ticket after a no-op enable: %v", err)
	}
}

// The hold says when it ends, counted from the newest row that holds, as a
// duration so no time zone is needed.
func TestNodeShellHoldSaysWhenItEnds(t *testing.T) {
	t.Parallel()
	const lead = "Held for 24 hours after a password, admin or account change. Opens "
	type row struct {
		action, detail string
		ago            time.Duration
	}
	for _, c := range []struct {
		name string
		rows []row
		want string
	}{
		{"hours", []row{{securitylog.PasswordSet, "", 19 * time.Hour}}, "in 5 hours."},
		{"rounded up to hours", []row{{securitylog.PasswordSet, "", 22*time.Hour + 30*time.Minute}}, "in 2 hours."},
		{"just under an hour", []row{{securitylog.PasswordSet, "", 23*time.Hour + 30*time.Second}}, "in 1 hour."},
		{"minutes", []row{{securitylog.PasswordSet, "", 23*time.Hour + 30*time.Minute}}, "in 30 minutes."},
		{"the last minute", []row{{securitylog.PasswordSet, "", 24*time.Hour - 40*time.Second}}, "in 1 minute."},
		{"the newest row counts", []row{
			{securitylog.PasswordSet, "", 20 * time.Hour},
			{securitylog.UserEnable, "", 2 * time.Hour},
			{securitylog.UserAdmin, adminRemoved, time.Hour},
		}, "in 22 hours."},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w, by := shellWorld(t)
			for i, r := range c.rows { // security_events is append only, so old rows go in by hand
				_, err := w.orch.db.Exec(`INSERT INTO security_events (id, at, action, target_kind, target_id, detail) VALUES (?, ?, ?, 'user', ?, ?)`,
					fmt.Sprint("r", i), time.Now().Add(-r.ago), r.action, by.User.ID, r.detail)
				must(t, err)
			}
			st, err := w.orch.NodeShellState(context.Background(), by.User.ID, "w1")
			must(t, err)
			if st.Reason != ShellCoolingOff || st.Err.Error() != lead+c.want {
				t.Errorf("state = %q %v, want %q", st.Reason, st.Err, lead+c.want)
			}
		})
	}
}
