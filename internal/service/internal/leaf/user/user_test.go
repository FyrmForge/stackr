package user_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FyrmForge/hamr/pkg/auth"
	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/user"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

var ctx = context.Background()

func seed(t *testing.T, st *store.Store, email string, admin bool) store.User {
	t.Helper()
	role := "user"
	if admin {
		role = "admin"
	}
	now := time.Now().UTC()
	u := store.User{
		ID:           uuid.NewString(),
		Email:        email,
		PasswordHash: "x",
		Name:         email,
		Role:         role,
		Active:       true,
		Theme:        "system",
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := st.Users.Create(ctx, u); err != nil {
		t.Fatal(err)
	}
	return u
}

func seedOrg(t *testing.T, st *store.Store) string {
	t.Helper()
	id := uuid.NewString()
	if err := st.Orgs.Create(ctx, store.Org{
		ID:        id,
		Name:      id,
		Slug:      id[:8],
		EnvColors: "{}",
		Settings:  "{}",
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

// B36: a key never holds more than its minter.
func TestMintKey(t *testing.T) {
	st := servicetest.Store(t)
	l := user.New(st.Users, st.Sessions, st.APIKeys)
	u, admin := seed(t, st, "u@x.io", false), seed(t, st, "a@x.io", true)
	org := seedOrg(t, st)

	if _, k, err := l.MintKey(ctx, u, "", "", "k", "", ""); err != nil || k.OrgID != nil {
		t.Errorf("non-admin account key = %+v, %v", k, err)
	}
	if _, _, err := l.MintKey(ctx, u, org, "", "k", "", ""); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("mint into an org the minter is not in = %v", err)
	}
	_, _, err := l.MintKey(ctx, u, org, "owner", "  ", "", "")
	if v, ok := errs.IsInvalid(err); !ok || v.Field != "name" {
		t.Errorf("blank name = %v, want invalid on name", err)
	}
	tok, k, err := l.MintKey(ctx, u, org, "owner", "k", "", "")
	if err != nil || k.OrgID == nil || *k.OrgID != org {
		t.Fatalf("mint = %+v, %v", k, err)
	}
	if _, got, err := l.ByKey(ctx, tok); err != nil || got.ID != k.ID || got.TokenHash == tok {
		t.Errorf("ByKey = %+v, %v", got, err)
	}
	if _, _, err := l.MintKey(ctx, admin, "", "", "k", "", ""); err != nil {
		t.Errorf("admin unbound key: %v", err)
	}
	if err := l.RevokeKey(ctx, admin.ID, k.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("revoke someone else's key = %v", err)
	}
}

// A ceiling above the minter's role is refused; an admin ceiling needs an admin.
func TestMintKeyCeiling(t *testing.T) {
	st := servicetest.Store(t)
	l := user.New(st.Users, st.Sessions, st.APIKeys)
	u, admin := seed(t, st, "u@x.io", false), seed(t, st, "a@x.io", true)
	org := seedOrg(t, st)

	for role, bad := range map[string][]string{"viewer": {"member", "owner", "admin"}, "member": {"owner", "admin"}, "owner": {"admin"}} {
		for _, level := range bad {
			if _, _, err := l.MintKey(ctx, u, org, role, "k", level, ""); !errors.Is(err, errs.ErrRefused) {
				t.Errorf("%s minting %s = %v, want refused", role, level, err)
			}
		}
	}
	if _, k, err := l.MintKey(ctx, u, org, "member", "k", "member", ""); err != nil || k.Level != "member" {
		t.Errorf("member minting member = %+v, %v", k, err)
	}
	if _, _, err := l.MintKey(ctx, u, org, "owner", "k", "boss", ""); err == nil {
		t.Error("unknown level accepted")
	}
	if _, k, err := l.MintKey(ctx, admin, org, "", "k", "admin", ""); err != nil || k.Level != "admin" {
		t.Errorf("admin minting admin = %+v, %v", k, err)
	}
}

func TestFirstAccountIsAdmin(t *testing.T) {
	st := servicetest.Store(t)
	l := user.New(st.Users, st.Sessions, st.APIKeys)
	if _, err := user.HashPassword("short"); err == nil {
		t.Error("short password accepted")
	}
	first, err := l.CreateAdmin(ctx, "A@x.io", hashed(t, "longenough"), "a")
	if err != nil || first.Role != "admin" {
		t.Fatalf("first = %+v, %v; want admin", first, err)
	}
	if _, err := l.CreateAdmin(ctx, "c@x.io", hashed(t, "longenough"), "c"); !errors.As(err, new(errs.Conflict)) {
		t.Errorf("a second admin: err = %v, want conflict", err)
	}
	second, err := l.Register(ctx, "b@x.io", hashed(t, "longenough"), "b")
	if err != nil || second.Role != "user" {
		t.Fatalf("second = %+v, %v; want user", second, err)
	}
	if err := l.ChangePassword(ctx, second.ID, "wrong-one", "newpassword"); err == nil {
		t.Error("change without the current password accepted")
	}
	if err := l.ChangePassword(ctx, second.ID, "longenough", "newpassword"); err != nil {
		t.Fatal(err)
	}
	if err := l.SetPassword(ctx, second.ID, "x"); err == nil {
		t.Error("admin set a too-short password")
	}
	if _, err := l.Authenticate(ctx, "b@x.io", "newpassword"); err != nil {
		t.Errorf("login with the new password: %v", err)
	}
}

// A theme is one of three words; anything else is refused and the stored
// one kept.
func TestSetTheme(t *testing.T) {
	st := servicetest.Store(t)
	l := user.New(st.Users, st.Sessions, st.APIKeys)
	u := seed(t, st, "a@x.io", false)
	if err := l.SetTheme(ctx, u.ID, "light"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "blue", "Dark", "system "} {
		if _, ok := errs.IsInvalid(l.SetTheme(ctx, u.ID, bad)); !ok {
			t.Errorf("SetTheme(%q) not refused as invalid", bad)
		}
	}
	if got, _ := l.Get(ctx, u.ID); got.Theme != "light" {
		t.Errorf("theme = %q, want light", got.Theme)
	}
}

// A time zone is empty (the browser's) or an IANA name; anything else,
// "Local" included, is refused and the stored one kept.
func TestSetTimeZone(t *testing.T) {
	st := servicetest.Store(t)
	l := user.New(st.Users, st.Sessions, st.APIKeys)
	u := seed(t, st, "a@x.io", false)
	for _, good := range []string{"UTC", "", "Europe/Berlin"} {
		if err := l.SetTimeZone(ctx, u.ID, good); err != nil {
			t.Fatalf("SetTimeZone(%q): %v", good, err)
		}
	}
	for _, bad := range []string{"Mars/Base", "Local", "europe/berlin "} {
		if _, ok := errs.IsInvalid(l.SetTimeZone(ctx, u.ID, bad)); !ok {
			t.Errorf("SetTimeZone(%q) not refused as invalid", bad)
		}
	}
	if got, _ := l.Get(ctx, u.ID); got.TimeZone != "Europe/Berlin" {
		t.Errorf("time zone = %q, want Europe/Berlin", got.TimeZone)
	}
}

// B16: one "loses powers" rule for demote and disable. Both close every
// session and key; the last admin cannot lose them.
func TestLosePowers(t *testing.T) {
	st := servicetest.Store(t)
	l := user.New(st.Users, st.Sessions, st.APIKeys)
	a, b := seed(t, st, "a@x.io", true), seed(t, st, "b@x.io", true)
	org := seedOrg(t, st)

	if err := l.SetAdmin(ctx, b.ID, false); err != nil {
		t.Fatal(err)
	}
	for _, lose := range []struct {
		name string
		do   func() error
	}{
		{"demote last admin", func() error { return l.SetAdmin(ctx, a.ID, false) }},
		{"disable last admin", func() error { return l.SetActive(ctx, a.ID, false) }},
	} {
		if err := lose.do(); err == nil {
			t.Errorf("%s accepted", lose.name)
		}
	}

	for _, lose := range []struct {
		name string
		do   func(id string) error
	}{
		{"demote", func(id string) error { return l.SetAdmin(ctx, id, false) }},
		{"disable", func(id string) error { return l.SetActive(ctx, id, false) }},
	} {
		if err := l.SetAdmin(ctx, b.ID, true); err != nil {
			t.Fatal(err)
		}
		if err := l.SetActive(ctx, b.ID, true); err != nil {
			t.Fatal(err)
		}
		tok, _, err := l.MintKey(ctx, b, org, "owner", "k", "", "")
		if err != nil {
			t.Fatal(err)
		}
		se := &auth.Session{
			ID:        uuid.NewString(),
			SubjectID: b.ID,
			Token:     uuid.NewString(),
			ExpiresAt: time.Now().Add(time.Hour),
			CreatedAt: time.Now(),
		}
		if err := st.Sessions.Create(ctx, se); err != nil {
			t.Fatal(err)
		}
		if err := lose.do(b.ID); err != nil {
			t.Fatalf("%s: %v", lose.name, err)
		}
		if _, _, err := l.ByKey(ctx, tok); !errors.Is(err, errs.ErrNotFound) {
			t.Errorf("%s left the key: %v", lose.name, err)
		}
		if got, _ := st.Sessions.GetByToken(ctx, se.Token); got != nil {
			t.Errorf("%s left the session", lose.name)
		}
	}
}

// A password change or reset ends every session and key of the user.
func TestSetPasswordClosesAccess(t *testing.T) {
	st := servicetest.Store(t)
	l := user.New(st.Users, st.Sessions, st.APIKeys)
	u := seed(t, st, "a@x.io", true)
	org := seedOrg(t, st)
	tok, _, err := l.MintKey(ctx, u, org, "owner", "k", "", "")
	if err != nil {
		t.Fatal(err)
	}
	se := &auth.Session{ID: uuid.NewString(), SubjectID: u.ID, Token: uuid.NewString(), ExpiresAt: time.Now().Add(time.Hour), CreatedAt: time.Now()}
	if err := st.Sessions.Create(ctx, se); err != nil {
		t.Fatal(err)
	}
	if err := l.SetPassword(ctx, u.ID, "a-new-password"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.ByKey(ctx, tok); err != nil {
		t.Errorf("key lost on a reset: %v", err)
	}
	if got, _ := st.Sessions.GetByToken(ctx, se.Token); got != nil {
		t.Error("session survived a reset")
	}
}

// A change or login checked against the old password loses to a reset that
// landed in between.
func TestStaleHashRefused(t *testing.T) {
	st := servicetest.Store(t)
	l := user.New(st.Users, st.Sessions, st.APIKeys)
	u := seed(t, st, "a@x.io", false)
	if err := l.SetPassword(ctx, u.ID, "password123"); err != nil {
		t.Fatal(err)
	}
	u, _ = l.Get(ctx, u.ID)
	old, hash, err := l.HashChange(ctx, u.ID, "password123", "another-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.SetPassword(ctx, u.ID, "reset-password"); err != nil {
		t.Fatal(err)
	}
	if err := l.ReplaceHash(ctx, u.ID, old, hash); err == nil {
		t.Error("a change overwrote a reset")
	}
	if err := l.StillCurrent(ctx, u); !errors.Is(err, user.ErrBadLogin) {
		t.Errorf("StillCurrent after a reset = %v, want ErrBadLogin", err)
	}
}

// An unknown email gets the same refusal as a wrong password.
func TestAuthenticateUnknownEmail(t *testing.T) {
	st := servicetest.Store(t)
	l := user.New(st.Users, st.Sessions, st.APIKeys)
	if _, err := l.Authenticate(ctx, "nobody@x.io", "whatever-pw"); !errors.Is(err, user.ErrBadLogin) {
		t.Fatalf("err = %v", err)
	}
}

func hashed(t *testing.T, pw string) string {
	t.Helper()
	h, err := user.HashPassword(pw)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// staleUsers answers Get with a row read before a demotion, the way a save
// that reads the whole row first would see it.
type staleUsers struct {
	store.UserStore
	stale store.User
}

func (s staleUsers) Get(ctx context.Context, id string) (store.User, error) {
	if id == s.stale.ID {
		return s.stale, nil
	}
	return s.UserStore.Get(ctx, id)
}

// A theme save must not give back an admin role taken after it read the row.
func TestThemeSaveKeepsDemotion(t *testing.T) {
	st := servicetest.Store(t)
	seed(t, st, "a@x.io", true)
	u := seed(t, st, "u@x.io", true)
	stale := user.New(staleUsers{st.Users, u}, st.Sessions, st.APIKeys)
	if err := user.New(st.Users, st.Sessions, st.APIKeys).SetAdmin(ctx, u.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := stale.SetTheme(ctx, u.ID, "dark"); err != nil {
		t.Fatal(err)
	}
	got, err := st.Users.Get(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Role != "user" || got.Theme != "dark" {
		t.Errorf("role, theme = %q, %q; want user, dark", got.Role, got.Theme)
	}
}
