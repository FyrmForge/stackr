package service_test

import (
	"context"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// A revoke is the row and the closed access together, or neither.
func TestRevokeIsOneTransaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, tc := range map[string]struct {
		admin bool
		act   func(env *servicetest.Env, org, id string) error
	}{
		"disable":       {false, func(env *servicetest.Env, _, id string) error { return env.Orch.DisableUser(ctx, id) }},
		"demote admin":  {true, func(env *servicetest.Env, _, id string) error { return env.Orch.SetAdmin(ctx, id, false) }},
		"remove member": {false, func(env *servicetest.Env, org, id string) error { return env.Orch.RemoveMember(ctx, org, id) }},
		"lower role":    {false, func(env *servicetest.Env, org, id string) error { return env.Orch.SetRole(ctx, org, id, "viewer") }},
	} {
		t.Run(name, func(t *testing.T) {
			env := servicetest.New(t)
			env.User(t, "root@x", true)
			org := env.Org(t, "acme")
			id := env.User(t, "jo@x", tc.admin)
			env.Member(t, org, env.User(t, "keeper@x", false), "owner")
			env.Member(t, org, id, "member")
			env.Session(t, id)
			state := func() (s string) {
				must0(t, env.Store.DB().QueryRow(`SELECT u.role || u.active || COALESCE(m.role, '-')
					FROM users u LEFT JOIN org_members m ON m.user_id = u.id WHERE u.id = ?`, id).Scan(&s))
				return s
			}
			before := state()
			_, err := env.Store.DB().Exec(
				"CREATE TRIGGER keep_sessions BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'no'); END")
			must0(t, err)
			if err := tc.act(env, org, id); err == nil {
				t.Fatal("the sessions could not be closed and nothing said so")
			}
			if after := state(); after != before {
				t.Errorf("the row changed with its sessions still open: %s -> %s", before, after)
			}
		})
	}
}

// Deleting an org or a stack takes memberships and keys with it: their
// owners' streams are told.
func TestDeleteSignalsWhoLostAccess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	woken := func(t *testing.T, env *servicetest.Env, id string, act func() error) {
		t.Helper()
		next, done := env.Orch.AccessChanges(id)
		defer done()
		ch := next()
		must0(t, act())
		select {
		case <-ch:
		default:
			t.Errorf("%s was not told", id)
		}
	}
	env := servicetest.New(t)
	env.Org(t, "other") // the last org stays
	org := env.Org(t, "acme")
	member := env.User(t, "jo@x", false)
	env.Member(t, org, member, "owner")
	// an admin's key bound to the org, no membership
	keyed := env.User(t, "root@x", true)
	env.APIKey(t, keyed, org)
	for _, id := range []string{member, keyed} {
		o := env.Org(t, "gone-"+id[:8])
		env.Member(t, o, member, "owner")
		env.APIKey(t, keyed, o)
		woken(t, env, id, func() error { return env.Orch.DeleteOrg(ctx, o) })
	}

	st, err := env.Orch.CreateStack(ctx, org, "shop", "")
	must0(t, err)
	env.APIKey(t, keyed, org)
	_, err = env.Store.DB().Exec("UPDATE api_keys SET stack_id = ?", st.ID)
	must0(t, err)
	woken(t, env, keyed, func() error { return env.Orch.DeleteStack(ctx, st.ID) })
}
