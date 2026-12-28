package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func accessPanel(t *testing.T) *Orchestrator {
	t.Helper()
	o, err := New(Config{DataDir: t.TempDir(), SecretsKey: testKey, Conntrack: "/nonexistent"},
		WithDocker(dockerfake.New()), WithVIP(vipStub{}),
		WithProxy(func(context.Context, json.RawMessage) error { return nil }))
	must(t, err)
	t.Cleanup(func() { _ = o.Close() })
	return o
}

func TestAccessReadPoolCannotWrite(t *testing.T) {
	t.Parallel()
	o := accessPanel(t)
	if _, err := o.readDB.Exec("DELETE FROM sessions"); err == nil {
		t.Fatal("the read only pool wrote")
	}
}

// A panel backup holds the main connection for its whole run. The checks do
// not wait for it, and a revoke that does is seen by the first check after it.
func TestAccessChecksWhileABackupHoldsTheDatabase(t *testing.T) {
	t.Parallel()
	o := accessPanel(t)
	ctx := context.Background()
	u := store.User{ID: "u1", Email: "u@x", Name: "u", Role: "user", Active: true, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	must(t, o.store.Users.Create(ctx, u))
	sess, err := o.sessions.CreateSession(ctx, u.ID, nil)
	must(t, err)
	p, err := o.SessionPrincipal(ctx, u.ID)
	must(t, err)
	_, read := o.AccessRead(p, sess.Token)
	check := func() error {
		ctx, cancel := context.WithTimeout(ctx, time.Minute) // only so a check that waits fails
		defer cancel()
		_, err := read(ctx)
		return err
	}

	held, err := o.db.Connx(ctx)
	must(t, err)
	_, err = held.ExecContext(ctx, "BEGIN IMMEDIATE") // more than VACUUM INTO takes
	must(t, err)

	waits := o.db.Stats().WaitCount
	var disableErr error
	disabled := make(chan struct{})
	go func() {
		defer close(disabled)
		disableErr = o.DisableUser(ctx, u.ID)
	}()
	for o.db.Stats().WaitCount == waits { // until the revoke queues for the connection
		time.Sleep(time.Millisecond)
	}
	for range 3 {
		must(t, check())
	}
	select {
	case <-disabled:
		t.Fatal("the revoke did not wait for the connection")
	default:
	}

	_, err = held.ExecContext(ctx, "COMMIT")
	must(t, err)
	must(t, held.Close())
	<-disabled
	must(t, disableErr)
	if err := check(); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("check after the revoke: %v", err)
	}
}

// The main database sits wherever DB_PATH says: relative, or with characters
// a URL gives meaning to.
func TestAccessReadPoolAnyPath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	for _, path := range []string{"rel/stackr.db", "a b#c%20/stackr.db"} {
		db, err := openDB(context.Background(), path)
		must(t, err)
		o := &Orchestrator{}
		must(t, o.openReads(path, nil))
		var n int
		if err := o.readDB.Get(&n, "SELECT count(*) FROM users"); err != nil {
			t.Errorf("%s: %v", path, err)
		}
		must(t, o.readDB.Close())
		must(t, db.Close())
	}
}

// Another user's changes, one a second for a minute, never touch a's stream.
func TestAccessOtherUserSignalsLeaveStreamAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := &Orchestrator{}
		var reads atomic.Int32
		open := func(user string) *stream.Guard {
			c := echo.New().NewContext(httptest.NewRequest("GET", "/", nil), httptest.NewRecorder())
			stream.SetRights(c, stream.Rights{
				Key:     user,
				Changes: func() (func() <-chan struct{}, func()) { return o.AccessChanges(user) },
				Read: func(context.Context) (any, error) {
					if user == "a" {
						reads.Add(1)
					}
					return nil, nil
				},
			})
			g, release, err := stream.Open(c)
			must(t, err)
			t.Cleanup(release)
			return g
		}
		a := open("a")
		open("b")
		for range 60 {
			time.Sleep(time.Second)
			o.accessChanged("b")
		}
		synctest.Wait()
		// one at the start and one per tick: none for b
		if !a.Live() || reads.Load() != 7 {
			t.Errorf("a live %v after %d reads, want live and 7", a.Live(), reads.Load())
		}
	})
}

// The last admin check is part of the demote: two admins demoted at the same
// moment do not both pass.
func TestTwoAdminsDemotedAtOnce(t *testing.T) {
	t.Parallel()
	o := accessPanel(t)
	ctx := context.Background()
	for _, id := range []string{"a1", "a2"} {
		must(t, o.store.Users.Create(ctx, store.User{ID: id, Email: id + "@x", Role: "admin", Active: true}))
	}
	for range 20 {
		_, err := o.db.Exec("UPDATE users SET role = 'admin'")
		must(t, err)
		// both wait for the one connection, then go
		held, err := o.db.Conn(ctx)
		must(t, err)
		waited := o.db.Stats().WaitCount
		done := make(chan error, 2)
		for _, id := range []string{"a1", "a2"} {
			go func() { done <- o.SetAdmin(ctx, id, false) }()
		}
		for o.db.Stats().WaitCount < waited+2 {
			runtime.Gosched()
		}
		must(t, held.Close())
		errA, errB := <-done, <-done
		var admins int
		must(t, o.db.Get(&admins, "SELECT count(*) FROM users WHERE role = 'admin'"))
		if admins != 1 {
			t.Fatalf("%d admins left (%v, %v), want 1", admins, errA, errB)
		}
	}
}
