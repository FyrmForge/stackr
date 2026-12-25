package service_test

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/user"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

var resetLink = regexp.MustCompile(`/login/reset/([0-9a-f]{64})`)

// mailOn adds the server's SMTP connector with account mail switched on.
func mailOn(t *testing.T, env *servicetest.Env) string {
	t.Helper()
	add, err := env.Orch.AddConnector(context.Background(), service.ConnectorAdd{Kind: "smtp", Values: smtpValues(true)})
	if err != nil {
		t.Fatal(err)
	}
	return add.Connector.ID
}

// userWithPassword seeds a user whose password is pw.
func userWithPassword(t *testing.T, env *servicetest.Env, addr, pw string) string {
	t.Helper()
	id := env.User(t, addr, false)
	u, err := env.Store.Users.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if u.PasswordHash, err = user.HashPassword(pw); err != nil {
		t.Fatal(err)
	}
	if err := env.Store.Users.Update(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	return id
}

// next waits for the async sends and returns the last one.
func (o *outbox) next(t *testing.T, env *servicetest.Env) sentMail {
	t.Helper()
	env.WaitMail(t)
	o.mu.Lock()
	defer o.mu.Unlock()
	m := o.sent[len(o.sent)-1]
	return sentMail{m.Subject, m.Text}
}

type sentMail struct{ Subject, Text string }

func (o *outbox) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.sent)
}

func rows(t *testing.T, env *servicetest.Env, action string) []store.SecurityEvent {
	t.Helper()
	es, err := securitylog.New(env.Store.SecurityEvents).List(context.Background(), store.SecurityFilter{Action: action})
	if err != nil {
		t.Fatal(err)
	}
	return es
}

// token asks for a reset and returns the token from the mail.
func token(t *testing.T, env *servicetest.Env, box *outbox, addr string) string {
	t.Helper()
	if err := env.Orch.RequestPasswordReset(context.Background(), addr, service.RequestMeta{IP: "203.0.113.9", UserAgent: "ua"}); err != nil {
		t.Fatal(err)
	}
	m := box.next(t, env)
	if m.Subject != "Reset your stackr password" {
		t.Fatalf("subject = %q", m.Subject)
	}
	g := resetLink.FindStringSubmatch(m.Text)
	if g == nil || !strings.Contains(m.Text, "https://panel.example.com:8443/login/reset/") || !strings.Contains(m.Text, "valid for 1 hour") {
		t.Fatalf("reset mail = %q", m.Text)
	}
	return g[1]
}

func TestPasswordResetFlow(t *testing.T) {
	t.Parallel()
	env, box := mailRig(t)
	mailOn(t, env)
	ctx := context.Background()
	id := userWithPassword(t, env, "jo@example.com", "old password 1")
	sess := env.Session(t, id)
	env.APIKey(t, id, "")

	// an unknown address gets the same nil and no mail, but leaves an ask row
	if err := env.Orch.RequestPasswordReset(ctx, "nobody@example.com", service.RequestMeta{IP: "203.0.113.9", UserAgent: "ua"}); err != nil {
		t.Fatalf("unknown email = %v", err)
	}
	env.WaitMail(t) // the detached lookup ended, with nothing to send
	if box.count() != 0 {
		t.Fatal("mail sent to an unknown address")
	}
	if es := rows(t, env, securitylog.PasswordResetAsk); len(es) != 1 || es[0].TargetID != "nobody@example.com" || es[0].IP != "203.0.113.9" {
		t.Fatalf("ask rows = %+v", es)
	}

	tok := token(t, env, box, "Jo@Example.com")
	for range 2 { // looking does not spend
		if err := env.Orch.CheckPasswordReset(ctx, tok); err != nil {
			t.Fatalf("check = %v", err)
		}
	}
	if err := env.Orch.ResetPassword(ctx, tok, "short", service.RequestMeta{}); err == nil {
		t.Fatal("a weak password was accepted")
	}
	if err := env.Orch.CheckPasswordReset(ctx, tok); err != nil {
		t.Fatalf("a weak password spent the token: %v", err)
	}
	if err := env.Orch.ResetPassword(ctx, tok, "new password 2", service.RequestMeta{IP: "203.0.113.9"}); err != nil {
		t.Fatal(err)
	}
	m := box.next(t, env)
	if m.Subject != "Your stackr password was reset" || !strings.Contains(m.Text, "You were signed out everywhere.") {
		t.Fatalf("after mail = %+v", m)
	}
	if err := env.Orch.ResetPassword(ctx, tok, "third password 3", service.RequestMeta{}); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("second use = %v", err)
	}
	if err := env.Orch.CheckPasswordReset(ctx, tok); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("check after use = %v", err)
	}
	if _, err := env.Orch.Login(ctx, "jo@example.com", "new password 2", service.RequestMeta{}); err != nil {
		t.Errorf("login with the new password = %v", err)
	}
	if _, err := env.Orch.Login(ctx, "jo@example.com", "old password 1", service.RequestMeta{}); err == nil {
		t.Error("the old password still works")
	}
	if s, _ := env.Orch.Sessions().ValidateSession(ctx, sess); s != nil {
		t.Error("an old session survived the reset")
	}
	var keys int
	if err := env.Store.DB().Get(&keys, "SELECT COUNT(*) FROM api_keys WHERE user_id = ?", id); err != nil || keys != 1 {
		t.Errorf("keys after reset = %d %v", keys, err)
	}
	if es := rows(t, env, securitylog.PasswordReset); len(es) != 1 || es[0].TargetID != id || es[0].IP != "203.0.113.9" {
		t.Errorf("reset rows = %+v", es)
	}
}

func TestPasswordResetSpendsOtherTokens(t *testing.T) {
	t.Parallel()
	env, box := mailRig(t)
	mailOn(t, env)
	ctx := context.Background()
	userWithPassword(t, env, "jo@example.com", "old password 1")
	t1 := token(t, env, box, "jo@example.com")
	t2 := token(t, env, box, "jo@example.com")
	if err := env.Orch.ResetPassword(ctx, t1, "new password 2", service.RequestMeta{}); err != nil {
		t.Fatal(err)
	}
	box.next(t, env)
	if err := env.Orch.ResetPassword(ctx, t2, "other password 3", service.RequestMeta{}); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("the second link = %v", err)
	}
}

func TestPasswordResetExpires(t *testing.T) {
	t.Parallel()
	env, box := mailRig(t)
	mailOn(t, env)
	ctx := context.Background()
	userWithPassword(t, env, "jo@example.com", "old password 1")
	tok := token(t, env, box, "jo@example.com")
	var exp time.Time
	if err := env.Store.DB().Get(&exp, "SELECT expires_at FROM password_resets"); err != nil {
		t.Fatal(err)
	}
	if d := time.Until(exp); d < 59*time.Minute || d > 61*time.Minute {
		t.Errorf("link lives %v", d)
	}
	if _, err := env.Store.DB().Exec("UPDATE password_resets SET expires_at = ?", time.Now().Add(-time.Minute).UTC()); err != nil {
		t.Fatal(err)
	}
	if err := env.Orch.CheckPasswordReset(ctx, tok); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("check = %v", err)
	}
	if err := env.Orch.ResetPassword(ctx, tok, "new password 2", service.RequestMeta{}); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("reset = %v", err)
	}
}

func TestPasswordResetNeedsMail(t *testing.T) {
	t.Parallel()
	env, box := mailRig(t)
	ctx := context.Background()
	userWithPassword(t, env, "jo@example.com", "old password 1")
	check := func(when string) {
		t.Helper()
		if err := env.Orch.RequestPasswordReset(ctx, "jo@example.com", service.RequestMeta{}); !errors.Is(err, errs.ErrNotFound) {
			t.Errorf("%s: request = %v", when, err)
		}
		if err := env.Orch.CheckPasswordReset(ctx, strings.Repeat("a", 64)); !errors.Is(err, errs.ErrNotFound) {
			t.Errorf("%s: check = %v", when, err)
		}
		if err := env.Orch.ResetPassword(ctx, strings.Repeat("a", 64), "new password 2", service.RequestMeta{}); !errors.Is(err, errs.ErrNotFound) {
			t.Errorf("%s: reset = %v", when, err)
		}
	}
	check("no connector")
	a, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{Kind: "smtp", Values: smtpValues(false)})
	if err != nil {
		t.Fatal(err)
	}
	check("switch off")
	if box.count() != 0 {
		t.Error("mail sent while off")
	}
	_ = a
}

func TestPasswordChangedMails(t *testing.T) {
	t.Parallel()
	env, box := mailRig(t)
	mailOn(t, env)
	ctx := context.Background()
	id := userWithPassword(t, env, "jo@example.com", "old password 1")
	adm := env.User(t, "sam@example.com", true)

	// the user's own change
	uctx := service.WithActor(ctx, id, "")
	if err := env.Orch.ChangePassword(uctx, id, "sess-1", "old password 1", "new password 2", service.RequestMeta{}); err != nil {
		t.Fatal(err)
	}
	m := box.next(t, env)
	if m.Subject != "Your stackr password was changed" || !strings.Contains(m.Text, "/login/forgot") || !strings.Contains(m.Text, "You were signed out everywhere.") || !strings.Contains(m.Text, "UTC") {
		t.Errorf("byyou = %+v", m)
	}
	if es := rows(t, env, securitylog.PasswordChange); len(es) != 1 || es[0].TargetID != id || es[0].ActorID != id {
		t.Errorf("change rows = %+v", es)
	}
	if err := env.Orch.ChangePassword(uctx, id, "sess-1", "wrong", "new password 3", service.RequestMeta{}); err == nil {
		t.Fatal("wrong current password accepted")
	}
	if len(rows(t, env, securitylog.PasswordChange)) != 1 || box.count() != 1 {
		t.Error("a failed change mailed or logged")
	}

	// an admin's set names the admin
	actx := service.WithActor(ctx, adm, "")
	if err := env.Orch.SetPassword(actx, id, "admin chose 4"); err != nil {
		t.Fatal(err)
	}
	m = box.next(t, env)
	if m.Subject != "An admin changed your stackr password" || !strings.Contains(m.Text, "sam@example.com, an admin on panel.example.com") ||
		!strings.Contains(m.Text, "/login") || !strings.Contains(m.Text, "API keys still work.") {
		t.Errorf("byadmin = %+v", m)
	}
	if es := rows(t, env, securitylog.PasswordSet); len(es) != 1 || es[0].TargetID != id || es[0].ActorID != adm {
		t.Errorf("set rows = %+v", es)
	}

	// no actor in ctx (an internal caller): nothing mailed, but logged with no
	// actor, since the node shell's 24 hour hold reads the row
	if err := env.Orch.SetPassword(ctx, id, "cli chose 5"); err != nil {
		t.Fatal(err)
	}
	if es := rows(t, env, securitylog.PasswordSet); box.count() != 2 || len(es) != 2 || es[0].TargetID != id || es[0].ActorID != "" {
		t.Errorf("a set with no actor: %d mails, rows %+v", box.count(), es)
	}
}

func TestInviteMail(t *testing.T) {
	t.Parallel()
	env, box := mailRig(t)
	ctx := context.Background()
	org := env.Org(t, "acme")
	by := env.User(t, "sam@example.com", false)
	env.Member(t, org, by, "owner")

	if _, err := env.Orch.Invite(ctx, org, "a@example.com", "member", by); err != nil { // mail off
		t.Fatal(err)
	}
	if box.count() != 0 {
		t.Fatal("invite mailed while off")
	}
	mailOn(t, env)
	i, err := env.Orch.Invite(ctx, org, "b@example.com", "viewer", by)
	if err != nil {
		t.Fatal(err)
	}
	m := box.next(t, env)
	want := i.ExpiresAt.UTC().Format("02-01-2006")
	if m.Subject != "sam@example.com invited you to acme on stackr" ||
		!strings.Contains(m.Text, "as a viewer") || !strings.Contains(m.Text, "expires on "+want) ||
		!strings.Contains(m.Text, "https://panel.example.com:8443/invite/"+i.ID) {
		t.Errorf("invite mail = %+v", m)
	}
}

func TestTestMailNamesAdmin(t *testing.T) {
	t.Parallel()
	env, box := mailRig(t)
	cid := mailOn(t, env)
	adm := env.User(t, "sam@example.com", true)
	if err := env.Orch.SendTestMail(service.WithActor(context.Background(), adm, ""), nil, cid, "jo@example.com"); err != nil {
		t.Fatal(err)
	}
	box.mu.Lock()
	defer box.mu.Unlock()
	m := box.sent[0]
	if m.Subject != "Test email from panel.example.com" || !strings.Contains(m.Text, "sam@example.com sent it from the connector settings.") {
		t.Errorf("test mail = %q %q", m.Subject, m.Text)
	}
}

func TestInviteMailCapPerOrg(t *testing.T) {
	t.Parallel()
	env, box := mailRig(t)
	ctx := context.Background()
	mailOn(t, env)
	org := env.Org(t, "acme")
	by := env.User(t, "sam@example.com", false)
	env.Member(t, org, by, "owner")
	mailed := 0
	for i := 0; i < 25; i++ {
		inv, err := env.Orch.Invite(ctx, org, fmt.Sprintf("u%d@example.com", i), "viewer", by)
		if err != nil {
			t.Fatal(err)
		}
		if inv.Mailed {
			mailed++
		}
	}
	env.Orch.WaitMail()
	if mailed != 20 || box.count() != 20 {
		t.Errorf("mailed %d, sent %d, want 20", mailed, box.count())
	}
}
