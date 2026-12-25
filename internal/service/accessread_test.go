package service_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// streamOf opens a guard the way the middleware stores one.
func streamOf(t *testing.T, env *servicetest.Env, p *service.Principal, token string) *stream.Guard {
	t.Helper()
	c := echo.New().NewContext(httptest.NewRequest("GET", "/", nil), httptest.NewRecorder())
	key, read := env.Orch.AccessRead(p, token)
	stream.SetRights(c, stream.Rights{
		Key:     key,
		Changes: func() (func() <-chan struct{}, func()) { return env.Orch.AccessChanges(p.User.ID) },
		Read: func(ctx context.Context) (any, error) {
			u, err := read(ctx)
			if errors.Is(err, errs.ErrNotFound) {
				err = errors.Join(stream.ErrRevoked, err)
			}
			return u, err
		},
	})
	g, release, err := stream.Open(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	return g
}

func must0(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Every revoke that goes through the service cuts the user's open streams
// within 5 s of its commit.
func TestAccessRevokePointsCutStreams(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const pw, next = "old password 1", "new password 2"
	cases := []struct {
		name  string
		admin bool // the watched user is a stackr admin
		key   bool // the stream is opened by API key, else by session
		act   func(t *testing.T, env *servicetest.Env, box *outbox, org, id, token string, p *service.Principal)
	}{
		{"disable", false, false, func(t *testing.T, env *servicetest.Env, _ *outbox, _, id, _ string, _ *service.Principal) {
			must0(t, env.Orch.DisableUser(ctx, id))
		}},
		{"demote admin", true, false, func(t *testing.T, env *servicetest.Env, _ *outbox, _, id, _ string, _ *service.Principal) {
			must0(t, env.Orch.SetAdmin(ctx, id, false))
		}},
		{"remove member", false, false, func(t *testing.T, env *servicetest.Env, _ *outbox, org, id, _ string, _ *service.Principal) {
			must0(t, env.Orch.RemoveMember(ctx, org, id))
		}},
		{"lower role", false, false, func(t *testing.T, env *servicetest.Env, _ *outbox, org, id, _ string, _ *service.Principal) {
			must0(t, env.Orch.SetRole(ctx, org, id, "viewer"))
		}},
		{"logout", false, false, func(t *testing.T, env *servicetest.Env, _ *outbox, _, _, token string, _ *service.Principal) {
			must0(t, env.Orch.Logout(ctx, token))
		}},
		{"change password", false, false, func(t *testing.T, env *servicetest.Env, _ *outbox, _, id, _ string, _ *service.Principal) {
			must0(t, env.Orch.ChangePassword(ctx, id, "sess-1", pw, next, service.RequestMeta{}))
		}},
		{"set password", false, false, func(t *testing.T, env *servicetest.Env, _ *outbox, _, id, _ string, _ *service.Principal) {
			must0(t, env.Orch.SetPassword(ctx, id, next))
		}},
		{"reset password", false, false, func(t *testing.T, env *servicetest.Env, box *outbox, _, _, _ string, _ *service.Principal) {
			must0(t, env.Orch.ResetPassword(ctx, token(t, env, box, "jo@example.com"), next, service.RequestMeta{}))
		}},
		{"revoke key", false, true, func(t *testing.T, env *servicetest.Env, _ *outbox, _, _, _ string, p *service.Principal) {
			must0(t, env.Orch.RevokeKey(ctx, p, p.KeyID))
		}},
		{"revoke org key", false, true, func(t *testing.T, env *servicetest.Env, _ *outbox, org, _, _ string, p *service.Principal) {
			by, err := env.Orch.SessionPrincipal(ctx, env.User(t, "boss@x", true))
			must0(t, err)
			must0(t, env.Orch.RevokeOrgKey(ctx, by, org, p.KeyID))
		}},
		{"rotate key", false, true, func(t *testing.T, env *servicetest.Env, _ *outbox, _, _, _ string, p *service.Principal) {
			_, _, err := env.Orch.RotateKey(ctx, p, p.KeyID)
			must0(t, err)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, box := mailRig(t)
			mailOn(t, env)
			env.User(t, "root@x", true) // so the last admin rule is not in the way
			org := env.Org(t, "acme")
			id := userWithPassword(t, env, "jo@example.com", pw)
			if tc.admin {
				must0(t, env.Orch.SetAdmin(ctx, id, true))
			}
			env.Member(t, org, env.User(t, "keeper@x", false), "owner")
			env.Member(t, org, id, "member")
			var tok string
			var p *service.Principal
			var err error
			if tc.key {
				tok = env.APIKey(t, id, org)
				p, err = env.Orch.KeyPrincipal(ctx, tok)
			} else {
				tok = env.Session(t, id)
				p, err = env.Orch.SessionPrincipal(ctx, id)
			}
			must0(t, err)
			g := streamOf(t, env, p, tok)
			tc.act(t, env, box, org, id, tok, p)
			select {
			case <-g.Context().Done():
			case <-time.After(5 * time.Second):
				t.Fatal("still open 5 s after the revoke")
			}
			if cause := context.Cause(g.Context()); !errors.Is(cause, stream.ErrRevoked) {
				t.Errorf("cause = %v, want revoked", cause)
			}
		})
	}
}

// The read refuses what is gone, expired or rotated, never widens a key and
// writes nothing to it.
func TestAccessReadRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := servicetest.New(t)
	org := env.Org(t, "acme")
	id := env.User(t, "jo@x", false)
	env.Member(t, org, id, "owner")

	// a narrow key stays narrow, and the key row is not stamped
	tok, k, err := env.Orch.MintKey(ctx, mustSession(t, env, id), org, "ci", "viewer", "")
	must0(t, err)
	p, err := env.Orch.KeyPrincipal(ctx, tok)
	must0(t, err)
	before, err := env.Store.APIKeys.Get(ctx, k.ID)
	must0(t, err)
	_, read := env.Orch.AccessRead(p, tok)
	again, err := read(ctx)
	must0(t, err)
	if !reflect.DeepEqual(again.Access, p.Access) || again.KeyID != k.ID {
		t.Errorf("re-check principal = %+v, want %+v", again.Access, p.Access)
	}
	after, err := env.Store.APIKeys.Get(ctx, k.ID)
	must0(t, err)
	if !reflect.DeepEqual(before, after) {
		t.Errorf("the check wrote the key row: %+v -> %+v", before, after)
	}

	refused := func(name string, read func(context.Context) (*service.Principal, error)) {
		t.Helper()
		if _, err := read(ctx); !errors.Is(err, errs.ErrNotFound) {
			t.Errorf("%s: err = %v, want not found", name, err)
		}
	}
	past := time.Now().Add(-time.Minute)
	expired := after
	expired.ExpiresAt = &past
	must0(t, env.Store.APIKeys.Update(ctx, expired))
	refused("expired key", read)
	must0(t, env.Store.APIKeys.Delete(ctx, k.ID))
	refused("deleted key", read)

	sess := env.Session(t, id)
	_, bySession := env.Orch.AccessRead(mustSession(t, env, id), sess)
	_, err = bySession(ctx)
	must0(t, err)
	_, unknown := env.Orch.AccessRead(mustSession(t, env, id), "no such session")
	refused("missing session", unknown)
	_, err = env.Store.DB().ExecContext(ctx, "UPDATE sessions SET expires_at = ?", past)
	must0(t, err)
	refused("expired session", bySession)

	// a session deleted with no signal is gone at the next read, never memory
	sess = env.Session(t, id)
	_, bySession = env.Orch.AccessRead(mustSession(t, env, id), sess)
	_, err = bySession(ctx)
	must0(t, err)
	must0(t, env.Store.Sessions.DeleteBySubjectID(ctx, id))
	refused("deleted session", bySession)

	sess = env.Session(t, id)
	_, bySession = env.Orch.AccessRead(mustSession(t, env, id), sess)
	_, err = env.Store.DB().ExecContext(ctx, "DELETE FROM org_members WHERE user_id = ?", id)
	must0(t, err)
	got, err := bySession(ctx)
	must0(t, err)
	if len(got.Access.Roles) != 0 {
		t.Errorf("a lost role is still there: %v", got.Access.Roles)
	}
	_, err = env.Store.DB().ExecContext(ctx, "PRAGMA foreign_keys = OFF")
	must0(t, err)
	_, err = env.Store.DB().ExecContext(ctx, "DELETE FROM users WHERE id = ?", id)
	must0(t, err)
	refused("missing user", bySession)
}

// A change to one user wakes that user's streams and no other.
func TestAccessSignalPerUser(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := servicetest.New(t)
	a, b := env.User(t, "a@x", false), env.User(t, "b@x", false)
	nextA, doneA := env.Orch.AccessChanges(a)
	nextB, doneB := env.Orch.AccessChanges(b)
	defer doneA()
	defer doneB()
	chA, chB := nextA(), nextB()
	must0(t, env.Orch.DisableUser(ctx, b))
	select {
	case <-chB:
	default:
		t.Error("b was not woken")
	}
	select {
	case <-chA:
		t.Error("a was woken by b's change")
	default:
	}
}

func mustSession(t *testing.T, env *servicetest.Env, id string) *service.Principal {
	t.Helper()
	p, err := env.Orch.SessionPrincipal(context.Background(), id)
	must0(t, err)
	return p
}

// Disabling and enabling an account each write one row with the actor and
// the address, and a repeat of the same change writes none.
// Fails first: no row was written.
func TestUserDisableEnableWriteTheirRows(t *testing.T) {
	t.Parallel()
	env := servicetest.New(t)
	id := env.User(t, "a@x", false)
	ctx := store.WithActor(service.WithMeta(context.Background(), service.RequestMeta{IP: "203.0.113.5", UserAgent: "curl/8"}), id, "")
	must0(t, env.Orch.DisableUser(ctx, id))
	must0(t, env.Orch.DisableUser(ctx, id))
	must0(t, env.Orch.EnableUser(ctx, id))
	must0(t, env.Orch.EnableUser(ctx, id))
	for _, action := range []string{"user.disable", "user.enable"} {
		es, err := env.Orch.SecurityLog(context.Background(), service.SecurityFilter{Action: action})
		must0(t, err)
		if len(es) != 1 {
			t.Fatalf("%s rows = %d, want 1", action, len(es))
		}
		if e := es[0]; e.ActorID != id || e.IP != "203.0.113.5" || e.UserAgent != "curl/8" || e.TargetKind != "user" || e.TargetID != id {
			t.Errorf("%s row = %+v", action, e)
		}
	}
}

// A disable whose row cannot be written does not happen.
// Fails first: the disable went through with no row.
func TestUserDisableNeedsItsRow(t *testing.T) {
	t.Parallel()
	env := servicetest.New(t)
	id := env.User(t, "b@x", false)
	ctx := store.WithActor(context.Background(), id, "")
	_, err := env.Store.DB().ExecContext(ctx, `DROP TABLE security_events`)
	must0(t, err)
	if err := env.Orch.DisableUser(ctx, id); err == nil {
		t.Fatal("the disable passed with a broken log")
	}
	p, err := env.Orch.SessionPrincipal(ctx, id)
	must0(t, err)
	if !p.Access.Active {
		t.Error("the account was disabled although its row failed")
	}
}
