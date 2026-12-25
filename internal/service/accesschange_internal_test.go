package service

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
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

// The main pool has one connection and a panel backup holds it for its whole
// run: open streams stay open, their checks keep answering.
func TestAccessChecksRunWhileMainConnHeld(t *testing.T) {
	t.Parallel()
	o := accessPanel(t)
	ctx := context.Background()
	u := store.User{ID: "u1", Email: "u@x", Name: "u", Role: "user", Active: true, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	must(t, o.store.Users.Create(ctx, u))
	sess, err := o.sessions.CreateSession(ctx, u.ID, nil)
	must(t, err)
	p, err := o.SessionPrincipal(ctx, u.ID)
	must(t, err)
	key, read := o.AccessRead(p, sess.Token)
	var good, bad atomic.Int32
	c := echo.New().NewContext(httptest.NewRequest("GET", "/", nil), httptest.NewRecorder())
	stream.SetRights(c, stream.Rights{Key: key, Read: func(ctx context.Context) (any, error) {
		who, err := read(ctx)
		if err != nil {
			bad.Add(1)
			return nil, err
		}
		good.Add(1)
		return who, nil
	}})
	g, release, err := stream.Open(c)
	must(t, err)
	defer release()

	held, err := o.db.Conn(ctx)
	must(t, err)
	defer func() { _ = held.Close() }()
	time.Sleep(21 * time.Second) // past the 20 s a stream lives without a good check
	if !g.Live() || good.Load() < 3 || bad.Load() != 0 {
		t.Fatalf("live %v, good %d, failed %d", g.Live(), good.Load(), bad.Load())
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
