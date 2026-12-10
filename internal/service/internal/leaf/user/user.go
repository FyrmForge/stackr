// Package user owns the users table, and closes a user's sessions and keys
// when their standing drops (B16).
package user

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/FyrmForge/hamr/pkg/auth"
	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type Leaf struct {
	users    store.UserStore
	sessions store.SessionStore
	keys     store.APIKeyStore
}

func New(users store.UserStore, sessions store.SessionStore, keys store.APIKeyStore) *Leaf {
	return &Leaf{users: users, sessions: sessions, keys: keys}
}

// ErrBadLogin is one answer for unknown email, wrong password and disabled
// account, so the form cannot be used to probe which emails exist.
var ErrBadLogin = errs.Invalidf("", "invalid email or password")

func (l *Leaf) Get(ctx context.Context, id string) (store.User, error) {
	return l.users.Get(ctx, id)
}

// MinPassword is the one password rule ("Auth mechanics": minimum length only).
const MinPassword = 8

// HashPassword checks the password rule and hashes it. Callers hash before
// opening a Tx (argon2 is slow; the pool has one connection) and pass the
// result to Register or CreateAdmin.
func HashPassword(pw string) (string, error) {
	if len(pw) < MinPassword {
		return "", errs.Invalidf("password", "must be at least %d characters", MinPassword)
	}
	h, err := auth.HashPassword(pw)
	if err != nil {
		return "", fmt.Errorf("hash password: %w", err)
	}
	return h, nil
}

// Register creates an active user; an invite is the only way in. hash is
// HashPassword's answer.
func (l *Leaf) Register(ctx context.Context, email, hash, name string) (store.User, error) {
	return l.create(ctx, email, hash, name, "user")
}

// CreateAdmin makes the install's first account, the stackr admin. The
// installer calls it once; with any account present it refuses.
func (l *Leaf) CreateAdmin(ctx context.Context, email, hash, name string) (store.User, error) {
	all, err := l.users.List(ctx)
	if err != nil {
		return store.User{}, err
	}
	if len(all) > 0 {
		return store.User{}, errs.Conflictf("this install already has an admin")
	}
	return l.create(ctx, email, hash, name, "admin")
}

func (l *Leaf) create(ctx context.Context, email, hash, name, role string) (store.User, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if _, err := l.users.GetByEmail(ctx, email); err == nil {
		return store.User{}, errs.Invalidf("email", "an account with this email already exists")
	} else if !errors.Is(err, errs.ErrNotFound) {
		return store.User{}, err
	}
	now := time.Now().UTC()
	u := store.User{
		ID:           uuid.NewString(),
		Email:        email,
		PasswordHash: hash,
		Name:         name,
		Role:         role,
		Active:       true,
		Theme:        "system",
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	return u, l.users.Create(ctx, u)
}

// List is every account (admin screens).
func (l *Leaf) List(ctx context.Context) ([]store.User, error) { return l.users.List(ctx) }

// ChangePassword is the user's own change: it needs the current password.
func (l *Leaf) ChangePassword(ctx context.Context, id, current, next string) error {
	old, hash, err := l.HashChange(ctx, id, current, next)
	if err != nil {
		return err
	}
	return l.ReplaceHash(ctx, id, old, hash)
}

// HashChange checks current is the user's password and answers the stored
// hash it matched and next hashed, for a caller that does both before its
// transaction and then writes with ReplaceHash.
func (l *Leaf) HashChange(ctx context.Context, id, current, next string) (old, hash string, err error) {
	u, err := l.users.Get(ctx, id)
	if err != nil {
		return "", "", err
	}
	if ok, err := auth.CheckPassword(current, u.PasswordHash); err != nil {
		return "", "", fmt.Errorf("check password: %w", err)
	} else if !ok {
		return "", "", errs.Invalidf("current_password", "the current password is wrong")
	}
	hash, err = HashPassword(next)
	return u.PasswordHash, hash, err
}

// VerifyPassword re-checks the signed-in user's password before a
// sensitive act. It changes nothing.
func (l *Leaf) VerifyPassword(ctx context.Context, id, password string) error {
	u, err := l.users.Get(ctx, id)
	if err != nil {
		return err
	}
	if ok, err := auth.CheckPassword(password, u.PasswordHash); err != nil {
		return fmt.Errorf("check password: %w", err)
	} else if !ok {
		return errs.Invalidf("password", "the password is wrong")
	}
	return nil
}

// SetPassword is the admin's reset. Every session of the user ends with the
// old password, the caller's own included. API keys survive.
func (l *Leaf) SetPassword(ctx context.Context, id, next string) error {
	hash, err := HashPassword(next)
	if err != nil {
		return err
	}
	return l.SetHash(ctx, id, hash)
}

// SetHash is SetPassword with the password already hashed (HashPassword),
// for a caller that hashes before its transaction.
func (l *Leaf) SetHash(ctx context.Context, id, hash string) error {
	if err := l.update(ctx, id, func(u *store.User) { u.PasswordHash = hash }); err != nil {
		return err
	}
	return l.sessions.DeleteBySubjectID(ctx, id)
}

// ReplaceHash is SetHash only while old is still the stored hash, so a
// change checked against the old password cannot overwrite a reset that
// landed since. Call it inside the transaction.
func (l *Leaf) ReplaceHash(ctx context.Context, id, old, hash string) error {
	u, err := l.users.Get(ctx, id)
	if err != nil {
		return err
	}
	if u.PasswordHash != old {
		return errs.Invalidf("current_password", "the current password is wrong")
	}
	return l.SetHash(ctx, id, hash)
}

// StillCurrent says u, as read at Authenticate, still has the password and
// the active flag it was checked with; a reset or a disable in between is
// a bad login. Call it inside the transaction that opens the session.
func (l *Leaf) StillCurrent(ctx context.Context, u store.User) error {
	cur, err := l.users.Get(ctx, u.ID)
	if errors.Is(err, errs.ErrNotFound) {
		return ErrBadLogin
	}
	if err != nil {
		return err
	}
	if cur.PasswordHash != u.PasswordHash || !cur.Active {
		return ErrBadLogin
	}
	return nil
}

// ActiveByEmail is the active account behind an address, else ErrNotFound.
func (l *Leaf) ActiveByEmail(ctx context.Context, addr string) (store.User, error) {
	u, err := l.users.GetByEmail(ctx, strings.ToLower(strings.TrimSpace(addr)))
	if err == nil && !u.Active {
		return store.User{}, errs.ErrNotFound
	}
	return u, err
}

// Active is the user with this id when the account is active, else ErrNotFound.
func (l *Leaf) Active(ctx context.Context, id string) (store.User, error) {
	u, err := l.users.Get(ctx, id)
	if err == nil && !u.Active {
		return store.User{}, errs.ErrNotFound
	}
	return u, err
}

// Themes are the looks a user may pick: follow the OS, or pin one.
var Themes = []string{"system", "light", "dark"}

// SetTheme is the user's own look, one of Themes.
func (l *Leaf) SetTheme(ctx context.Context, id, theme string) error {
	if !slices.Contains(Themes, theme) {
		return errs.Invalidf("theme", "must be system, light or dark")
	}
	return l.update(ctx, id, func(u *store.User) { u.Theme = theme })
}

// SetTimeZone is the zone the user reads times in, empty for the browser's.
// else an IANA name. "Local" would be the server's zone, so it is refused.
func (l *Leaf) SetTimeZone(ctx context.Context, id, zone string) error {
	if zone != "" {
		if _, err := time.LoadLocation(zone); err != nil || zone == "Local" {
			return errs.Invalidf("time_zone", "unknown time zone %s", zone)
		}
	}
	return l.update(ctx, id, func(u *store.User) { u.TimeZone = zone })
}

// Authenticate checks the password of an active user.
func (l *Leaf) Authenticate(ctx context.Context, email, password string) (store.User, error) {
	u, err := l.users.GetByEmail(ctx, strings.ToLower(strings.TrimSpace(email)))
	if errors.Is(err, errs.ErrNotFound) {
		// Hash anyway, so an unknown email costs what a known one does.
		_, _ = auth.CheckPassword(password, dummyHash())
		return store.User{}, ErrBadLogin
	}
	if err != nil {
		return store.User{}, err
	}
	ok, err := auth.CheckPassword(password, u.PasswordHash)
	if err != nil {
		return store.User{}, fmt.Errorf("check password: %w", err)
	}
	if !ok || !u.Active {
		return store.User{}, ErrBadLogin
	}
	return u, nil
}

// dummyHash is a valid hash of a throwaway password, made once with the
// same parameters as a real one.
var dummyHash = sync.OnceValue(func() string {
	h, _ := auth.HashPassword("not-a-real-password")
	return h
})

// HashToken is how an API key's secret is stored: never the token itself.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// ByKey finds the key behind a bearer token and its owner, live. An expired
// key is as unknown as a wrong one. A good one is stamped as used.
func (l *Leaf) ByKey(ctx context.Context, token string) (store.User, store.APIKey, error) {
	k, err := l.keys.GetByHash(ctx, HashToken(token))
	if err != nil {
		return store.User{}, store.APIKey{}, err
	}
	now := time.Now().UTC()
	if k.ExpiresAt != nil && !now.Before(*k.ExpiresAt) {
		return store.User{}, store.APIKey{}, errs.ErrNotFound
	}
	if err := l.keys.Touch(ctx, k.ID, now); err != nil {
		return store.User{}, store.APIKey{}, err
	}
	u, err := l.users.Get(ctx, k.UserID)
	return u, k, err
}

// MintKey creates an API key and returns its bearer token, shown once; only
// the hash is stored. A key never holds more than its minter (B36): it is
// bound to orgID, where the minter must hold roleInOrg (the caller reads the
// membership); an unbound key (orgID "") is the account's, its user's live
// roles in every org (stkr login; the service gates who mints one). level is
// the key's ceiling ("" = none, else viewer|member|owner|admin) and may not
// exceed the minter's rung in that org; stackID narrows it to one stack
// (the caller checked it is in the org).
func (l *Leaf) MintKey(ctx context.Context, u store.User, orgID, roleInOrg, name, level, stackID string) (string, store.APIKey, error) {
	return l.MintKeyUntil(ctx, u, orgID, roleInOrg, name, level, stackID, nil)
}

// MintKeyUntil is MintKey for a key that stops working at expires (nil = never).
func (l *Leaf) MintKeyUntil(ctx context.Context, u store.User, orgID, roleInOrg, name, level, stackID string, expires *time.Time) (string, store.APIKey, error) {
	admin := u.Role == "admin"
	name = strings.TrimSpace(name)
	switch {
	case !u.Active:
		return "", store.APIKey{}, errs.ErrRefused
	case name == "":
		return "", store.APIKey{}, errs.Invalidf("name", "a name is required")
	case orgID != "" && roleInOrg == "" && !admin:
		return "", store.APIKey{}, errs.ErrNotFound
	case expires != nil && !expires.After(time.Now()):
		return "", store.APIKey{}, errs.Invalidf("expires_at", "expires_at must be in the future")
	}
	if level != "" {
		ceiling, ok := authz.ParseLevel(level)
		if !ok {
			return "", store.APIKey{}, errs.Invalidf("level", "level must be viewer, member, owner or admin")
		}
		have := authz.LevelAdmin
		if !admin {
			have, _ = authz.RoleLevel(roleInOrg)
		}
		if ceiling > have {
			return "", store.APIKey{}, errs.Refusedf("a key cannot be above your own role")
		}
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", store.APIKey{}, err
	}
	token := hex.EncodeToString(b)
	k := store.APIKey{
		Level:     level,
		ID:        uuid.NewString(),
		UserID:    u.ID,
		Name:      name,
		TokenHash: HashToken(token),
		CreatedAt: time.Now().UTC(),
	}
	if expires != nil {
		e := expires.UTC()
		k.ExpiresAt = &e
	}
	if orgID != "" {
		k.OrgID = &orgID
	}
	if stackID != "" {
		k.StackID = &stackID
	}
	return token, k, l.keys.Create(ctx, k)
}

// Keys lists a user's keys (hashes only).
func (l *Leaf) Keys(ctx context.Context, userID string) ([]store.APIKey, error) {
	return l.keys.ListByUser(ctx, userID)
}

// RevokeKey deletes one of the user's keys; someone else's is ErrNotFound.
func (l *Leaf) RevokeKey(ctx context.Context, userID, keyID string) error {
	k, err := l.keys.Get(ctx, keyID)
	if err != nil {
		return err
	}
	if k.UserID != userID {
		return errs.ErrNotFound
	}
	return l.keys.Delete(ctx, keyID)
}

// RotateKey gives one of the user's keys a new secret and returns it, shown
// once. The key keeps its id, scope, level and expiry; the old token stops
// working at once. Someone else's key is ErrNotFound.
func (l *Leaf) RotateKey(ctx context.Context, userID, keyID string) (string, store.APIKey, error) {
	k, err := l.keys.Get(ctx, keyID)
	if err != nil {
		return "", k, err
	}
	if k.UserID != userID {
		return "", store.APIKey{}, errs.ErrNotFound
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", store.APIKey{}, err
	}
	token := hex.EncodeToString(b)
	k.TokenHash, k.LastUsedAt = HashToken(token), nil
	return token, k, l.keys.Update(ctx, k)
}

// OrgKeys lists the keys bound to an org, Owner filled; AllKeys lists every
// key. Hashes never leave the store row (json:"-").
func (l *Leaf) OrgKeys(ctx context.Context, orgID string) ([]store.APIKey, error) {
	return l.withOwners(ctx)(l.keys.ListByOrg(ctx, orgID))
}

func (l *Leaf) AllKeys(ctx context.Context) ([]store.APIKey, error) {
	return l.withOwners(ctx)(l.keys.List(ctx))
}

func (l *Leaf) withOwners(ctx context.Context) func([]store.APIKey, error) ([]store.APIKey, error) {
	return func(ks []store.APIKey, err error) ([]store.APIKey, error) {
		if err != nil {
			return nil, err
		}
		emails := map[string]string{}
		for i := range ks {
			e, seen := emails[ks[i].UserID]
			if !seen {
				if u, err := l.users.Get(ctx, ks[i].UserID); err == nil {
					e = u.Email
				}
				emails[ks[i].UserID] = e
			}
			ks[i].Owner = e
		}
		return ks, nil
	}
}

// KeyOf is one key by id, for the checks above the leaf (its org, its owner).
func (l *Leaf) KeyOf(ctx context.Context, keyID string) (store.APIKey, error) {
	return l.keys.Get(ctx, keyID)
}

// DeleteKey removes a key by id; the caller has checked it may.
func (l *Leaf) DeleteKey(ctx context.Context, keyID string) error {
	return l.keys.Delete(ctx, keyID)
}

// SetActive flips the account on or off. Disabling goes through the one
// "loses powers" rule.
func (l *Leaf) SetActive(ctx context.Context, id string, active bool) error {
	if !active {
		return l.losePowers(ctx, id, func(u *store.User) { u.Active = false })
	}
	return l.update(ctx, id, func(u *store.User) { u.Active = true })
}

// SetAdmin grants or takes the stackr admin role. Taking it goes through the
// one "loses powers" rule.
func (l *Leaf) SetAdmin(ctx context.Context, id string, admin bool) error {
	if !admin {
		return l.losePowers(ctx, id, func(u *store.User) { u.Role = "user" })
	}
	return l.update(ctx, id, func(u *store.User) { u.Role = "admin" })
}

// losePowers is B16: one rule for demote and disable. The install's last
// active admin cannot lose its powers (nobody could give them back); anyone
// else gets the change and every session and key closed.
func (l *Leaf) losePowers(ctx context.Context, id string, change func(*store.User)) error {
	u, err := l.users.Get(ctx, id)
	if err != nil {
		return err
	}
	if u.Role == "admin" && u.Active {
		all, err := l.users.List(ctx)
		if err != nil {
			return err
		}
		others := 0
		for _, o := range all {
			if o.ID != id && o.Role == "admin" && o.Active {
				others++
			}
		}
		if others == 0 {
			return errs.Conflictf("the last stackr admin cannot be demoted or disabled")
		}
	}
	change(&u)
	u.UpdatedAt = time.Now().UTC()
	if err := l.users.Update(ctx, u); err != nil {
		return err
	}
	return l.CloseAccess(ctx, id, "")
}

func (l *Leaf) update(ctx context.Context, id string, f func(*store.User)) error {
	u, err := l.users.Get(ctx, id)
	if err != nil {
		return err
	}
	f(&u)
	u.UpdatedAt = time.Now().UTC()
	return l.users.Update(ctx, u)
}

// CloseAccess is the one revoke function (B16): it ends every session of
// the user and deletes their keys bound to orgID, or all their keys when
// orgID is "". Both are attempted; the errors are joined.
func (l *Leaf) CloseAccess(ctx context.Context, userID, orgID string) error {
	var org *string
	if orgID != "" {
		org = &orgID
	}
	return errors.Join(
		l.sessions.DeleteBySubjectID(ctx, userID),
		l.keys.DeleteByUser(ctx, userID, org),
	)
}
