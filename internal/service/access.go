package service

import (
	"context"
	"errors"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/org"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/user"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type (
	Org         = store.Org
	Stack       = store.Stack
	Environment = store.Environment
	Tile        = store.Tile
)

// Principal is the request's user, loaded once per request from live rows.
type Principal struct {
	User   User
	Access authz.User
	KeyID  string // the API key behind the request, "" for a session
}

// SessionPrincipal loads the principal behind a browser session.
func (o *Orchestrator) SessionPrincipal(ctx context.Context, userID string) (*Principal, error) {
	u, err := o.users.Get(ctx, userID)
	if err != nil {
		return nil, err
	}
	return o.principal(ctx, u, nil)
}

// KeyPrincipal loads the principal behind a bearer token. The key carries
// no rights of its own: the user's live role and memberships are read.
func (o *Orchestrator) KeyPrincipal(ctx context.Context, token string) (*Principal, error) {
	u, k, err := o.users.ByKey(ctx, token)
	if err != nil {
		return nil, err
	}
	p, err := o.principal(ctx, u, &k)
	if p != nil {
		p.KeyID = k.ID
	}
	return p, err
}

func (o *Orchestrator) principal(ctx context.Context, u User, k *store.APIKey) (*Principal, error) {
	roles, err := o.orgs.Roles(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	a := authz.User{ID: u.ID, Admin: u.Admin(), Active: u.Active, Roles: roles}
	if k != nil {
		a.Key = true
		if k.OrgID != nil {
			a.KeyOrg = *k.OrgID
		}
		if k.StackID != nil {
			a.KeyStack = *k.StackID
		}
		var ok bool
		a.KeyLevel, ok = authz.ParseLevel(k.Level)
		a.KeyCapped = ok
		if k.Level != "" && !ok {
			return nil, errs.ErrNotFound // an unknown ceiling fails closed, not as no ceiling
		}
	}
	return &Principal{User: u, Access: a}, nil
}

// Scope is what /:org/:stack/:env/:tile resolved to; nil past the last
// segment the route has.
type Scope struct {
	Org   *Org
	Stack *Stack
	Env   *Environment
	Tile  *Tile
	// Envs is the stack's environments (List's order) when an env
	// resolved: the top bar's env picker and every env's hue.
	Envs []Environment
}

// Resolve walks the slugs in order and stops at the first empty one; the
// first miss is errs.ErrNotFound.
func (o *Orchestrator) Resolve(ctx context.Context, org, stack, env, tile string) (Scope, error) {
	var s Scope
	if org == "" {
		return s, nil
	}
	og, err := o.orgs.GetBySlug(ctx, org)
	if errors.Is(err, errs.ErrNotFound) {
		// ponytail: an org answers to its id too (v0 did), for the setup
		// wizard's wait on an apply that renames the org under it; authz
		// still gates it. Drop it if an id-shaped slug ever matters.
		og, err = o.orgs.Get(ctx, org)
	}
	if err != nil {
		return s, err
	}
	s.Org = &og
	if stack == "" {
		return s, nil
	}
	st, err := o.stacks.GetBySlug(ctx, og.ID, stack)
	if err != nil {
		return s, err
	}
	s.Stack = &st
	if env == "" {
		return s, nil
	}
	en, err := o.envs.GetBySlug(ctx, st.ID, env)
	if err != nil {
		return s, err
	}
	s.Env = &en
	if s.Envs, err = o.envs.List(ctx, st.ID); err != nil {
		return s, err
	}
	if tile == "" {
		return s, nil
	}
	ti, err := o.tiles.GetBySlug(ctx, en.ID, tile)
	if err != nil {
		return s, err
	}
	s.Tile = &ti
	return s, nil
}

// DisableUser turns the account off and closes all its access (B16).
func (o *Orchestrator) DisableUser(ctx context.Context, userID string) error {
	defer o.accessChanged(userID) // also on an error: the row may have changed
	return o.setActive(ctx, userID, false)
}

// EnableUser turns the account back on. Only the flag returns: the sessions
// and keys DisableUser closed stay closed.
func (o *Orchestrator) EnableUser(ctx context.Context, userID string) error {
	return o.setActive(ctx, userID, true)
}

// setActive flips the flag and its row in one transaction, as SetAdmin does.
// A repeat of the same change writes no row. The node shell's hold reads the
// enable rows.
func (o *Orchestrator) setActive(ctx context.Context, userID string, active bool) error {
	by, key := store.ActorFrom(ctx)
	return o.store.Tx(ctx, func(tx store.Tx) error {
		users := user.New(tx.Users, tx.Sessions, tx.APIKeys)
		u, err := users.Get(ctx, userID)
		if err != nil {
			return err
		}
		if err := users.SetActive(ctx, userID, active); err != nil || u.Active == active {
			return err
		}
		action := securitylog.UserDisable
		if active {
			action = securitylog.UserEnable
		}
		meta := metaFrom(ctx)
		return audit(tx).Append(ctx, securitylog.Event{
			Action: action, ActorID: by, KeyID: key, TargetKind: "user", TargetID: userID,
			IP: meta.IP, UserAgent: meta.agent(),
		})
	})
}

// SetAdmin grants or takes the stackr admin role. Taking it closes the
// user's sessions and keys (B16). A real change commits with its log row: the
// node shell's 24 hour hold reads it.
func (o *Orchestrator) SetAdmin(ctx context.Context, userID string, admin bool) error {
	defer o.accessChanged(userID)
	by, key := store.ActorFrom(ctx)
	return o.store.Tx(ctx, func(tx store.Tx) error {
		users := user.New(tx.Users, tx.Sessions, tx.APIKeys)
		u, err := users.Get(ctx, userID)
		if err != nil {
			return err
		}
		if err := users.SetAdmin(ctx, userID, admin); err != nil || u.Admin() == admin {
			return err
		}
		word := adminRemoved
		if admin {
			word = adminGranted
		}
		meta := metaFrom(ctx)
		return audit(tx).Append(ctx, securitylog.Event{
			Action: securitylog.UserAdmin, ActorID: by, KeyID: key, TargetKind: "user", TargetID: userID, Detail: word,
			IP: meta.IP, UserAgent: meta.agent(),
		})
	})
}

// standingTx changes a membership (change answers the old role and the new,
// "" = gone) and closes what the drop takes (B16), in one transaction, then
// signals.
func (o *Orchestrator) standingTx(
	ctx context.Context,
	orgID, userID string,
	change func(*org.Leaf) (from, to string, err error),
) (from string, err error) {
	err = o.store.Tx(ctx, func(tx store.Tx) error {
		var to string
		if from, to, err = change(org.New(tx.Orgs, tx.OrgMembers, tx.Invites)); err != nil {
			return err
		}
		if closeIt, scope := authz.StandingChanged(orgID, from, to); closeIt {
			return user.New(tx.Users, tx.Sessions, tx.APIKeys).CloseAccess(ctx, userID, scope)
		}
		return nil
	})
	if err == nil {
		o.accessChanged(userID)
	}
	return from, err
}

// RemoveMember takes a user out of an org and applies the revoke rule.
func (o *Orchestrator) RemoveMember(ctx context.Context, orgID, userID string) error {
	role, err := o.standingTx(ctx, orgID, userID, func(l *org.Leaf) (string, string, error) {
		role, err := l.RemoveMember(ctx, orgID, userID)
		return role, "", err
	})
	if errors.Is(err, errs.ErrNotFound) {
		return errs.ErrNotFound
	}
	return o.noted(ctx, err, securitylog.MemberRemove, "user", userID, "org="+orgID+" role="+role)
}
