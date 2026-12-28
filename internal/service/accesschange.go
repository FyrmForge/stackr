package service

import (
	"context"
	"net/url"
	"path/filepath"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/extconn"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/org"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/user"
	"github.com/FyrmForge/stackr/internal/service/internal/secrets"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// What an open stream asks while it runs: is this credential still good, and
// has this user's access changed.

// openReads opens a second, read only connection. The main pool has one, and
// a panel backup holds it for its whole run: the checks must not wait for it.
func (o *Orchestrator) openReads(path string, box *secrets.Box) error {
	abs, err := filepath.Abs(path) // a file: URL reads a relative first part as a host
	if err != nil {
		return err
	}
	dsn := url.URL{Scheme: "file", Path: abs, RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}
	db, err := sqlx.Open("sqlite", dsn.String())
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return err
	}
	st := store.New(db, box)
	// only the leaves the re-check reads through
	o.readDB, o.readSessions = db, st.Sessions
	o.reads = &Orchestrator{
		settings: settings.New(st.Settings, bootSettings(o.cfg)),
		users:    user.New(st.Users, st.Sessions, st.APIKeys),
		orgs:     org.New(st.Orgs, st.OrgMembers, st.Invites),
		extconn:  extconn.New(st.ConnectorInstalls, st.ConnectorGrants, st.ConnectorKV),
	}
	return nil
}

// AccessRead is the re-check of p's credential: token is the session cookie,
// or the bearer token when p came from a key. read loads the principal again
// and answers errs.ErrNotFound when the session, key or user is gone, expired
// or rotated; it writes nothing. key names the credential.
func (o *Orchestrator) AccessRead(p *Principal, token string) (key string, read func(context.Context) (*Principal, error)) {
	userID, keyID, hash := p.User.ID, p.KeyID, user.HashToken(token)
	reads, sessions := o.reads, o.readSessions
	return userID + "/" + keyID + "/" + hash, func(ctx context.Context) (*Principal, error) {
		var k *store.APIKey
		if keyID == "" {
			s, err := sessions.GetByToken(ctx, token)
			if err != nil {
				return nil, err
			}
			if s == nil || s.SubjectID != userID || time.Now().After(s.ExpiresAt) {
				return nil, errs.ErrNotFound
			}
		} else {
			row, err := reads.users.KeyOf(ctx, keyID)
			if err != nil {
				return nil, err
			}
			// a rotated key keeps its id and changes its hash
			if row.UserID != userID || row.TokenHash != hash ||
				(row.ExpiresAt != nil && !time.Now().Before(*row.ExpiresAt)) {
				return nil, errs.ErrNotFound
			}
			k = &row
		}
		u, err := reads.users.Active(ctx, userID)
		if err != nil {
			return nil, err
		}
		again, err := reads.principal(ctx, u, k)
		if err != nil {
			return nil, err
		}
		again.KeyID = keyID
		return again, nil
	}
}

// ConnectorInstallAllowed says by may still see the install, for an open
// stream: the rights and the row, nothing else.
func (o *Orchestrator) ConnectorInstallAllowed(ctx context.Context, by *Principal, org *string, id string) error {
	_, err := o.reads.installAuth(ctx, by, org, id)
	return err
}

// accessSignals is one "your access changed" channel per watched user.
type accessSignals struct {
	mu sync.Mutex // never held during database work
	m  map[string]*accessSignal
}

type accessSignal struct {
	ch   chan struct{}
	subs int
}

// AccessChanges subscribes to userID's changes: next is the channel the next
// one closes. Take it before reading, so no change is missed. done must be
// called once.
func (o *Orchestrator) AccessChanges(userID string) (next func() <-chan struct{}, done func()) {
	a := &o.access
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.m[userID]
	if s == nil {
		if a.m == nil {
			a.m = map[string]*accessSignal{}
		}
		s = &accessSignal{ch: make(chan struct{})}
		a.m[userID] = s
	}
	s.subs++
	return func() <-chan struct{} {
			a.mu.Lock()
			defer a.mu.Unlock()
			return s.ch
		}, func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			if s.subs--; s.subs == 0 {
				delete(a.m, userID)
			}
		}
}

// accessChanged wakes userID's streams. Call it after the commit, never
// inside a transaction.
func (o *Orchestrator) accessChanged(userID string) {
	a := &o.access
	a.mu.Lock()
	defer a.mu.Unlock()
	if s := a.m[userID]; s != nil {
		close(s.ch)
		s.ch = make(chan struct{})
	}
}

// accessChangedAll wakes every stream to check again, for a delete that
// cascades over memberships and keys. Call it after the commit.
func (o *Orchestrator) accessChangedAll() {
	a := &o.access
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, s := range a.m {
		close(s.ch)
		s.ch = make(chan struct{})
	}
}
