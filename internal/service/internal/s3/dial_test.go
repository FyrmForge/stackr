package s3

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var errBoom = errors.New("boom")

// final is a cause no retry fixes.
type final struct{ error }

func (final) RetryableError() bool { return false }

// A dial error comes back from every Admin method as its bare cause, not
// wrapped in what the SDK and net/http add.
func TestAdminDialErrorIsBare(t *testing.T) {
	t.Parallel()
	bare := final{errBoom}
	a := Admin{
		Endpoint: "http://x:1", AccessKey: "k", SecretKey: "s",
		HTTP: NewDialClient(func(context.Context) (net.Conn, error) { return nil, bare }),
	}
	ctx := context.Background()
	calls := map[string]func() error{
		"Ping":         func() error { return a.Ping(ctx) },
		"CreateBucket": func() error { return a.CreateBucket(ctx, "b") },
		"DropBucket":   func() error { return a.DropBucket(ctx, "b") },
		"SetPublic":    func() error { return a.SetPublic(ctx, "b", true) },
		"SetPrivate":   func() error { return a.SetPublic(ctx, "b", false) },
		"AddUser":      func() error { return a.AddUser(ctx, "u", "p") },
		"GrantUser":    func() error { return a.GrantUser(ctx, "u", "b", true) },
		"RemoveUser":   func() error { return a.RemoveUser(ctx, "u") },
		"Protect":      func() error { return a.Protect(ctx, "b", Protect{}) },
		"Sizes":        func() error { _, _, err := a.Sizes(ctx, "b"); return err },
		"Restore": func() error {
			_, err := a.Restore(ctx, "b", "", false, time.Now(), nil, nil)
			return err
		},
	}
	for name, f := range calls {
		if err := f(); err != bare {
			t.Errorf("%s = %v, want the bare cause", name, err)
		}
	}
}

// okServer answers every request 200 with an empty bucket list.
func okServer(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `<ListAllMyBucketsResult><Buckets></Buckets></ListAllMyBucketsResult>`)
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

// A retryable cause is tried again, for an SDK call and for admin(), and the
// second dial that works ends in success; a final cause is dialled once.
// The retry waits its real backoff (up to 2s) once per kind.
func TestDialRetries(t *testing.T) {
	t.Parallel()
	for _, call := range []string{"sdk", "admin"} {
		t.Run(call, func(t *testing.T) {
			t.Parallel()
			to := okServer(t)
			run := func(cause error, failures int) (int32, error) {
				var n atomic.Int32
				a := Admin{Endpoint: "http://x:1", AccessKey: "k", SecretKey: "s"}
				a.HTTP = NewDialClient(func(ctx context.Context) (net.Conn, error) {
					if int(n.Add(1)) <= failures {
						return nil, cause
					}
					return (&net.Dialer{}).DialContext(ctx, "tcp", to)
				})
				var err error
				if call == "sdk" {
					err = a.Ping(context.Background())
				} else {
					err = a.AddUser(context.Background(), "u", "p")
				}
				return n.Load(), err
			}
			if n, err := run(errBoom, 1); err != nil || n != 2 {
				t.Errorf("retryable, 1 failure: dials %d, err %v; want 2 dials and success", n, err)
			}
			if n, err := run(final{errBoom}, 100); err != (final{errBoom}) || n != 1 {
				t.Errorf("final: dials %d, err %v; want 1 dial and the cause", n, err)
			}
		})
	}
}

// A 302 on a PUT is an error and is not followed: it would turn the PUT into
// a GET that may answer 200 (the SDK's own client follows only 307 and 308
// as well).
func TestDialClientDoesNotFollow302(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	t.Cleanup(redir.Close)
	a := Admin{Endpoint: "http://x:1", AccessKey: "k", SecretKey: "s"}
	a.HTTP = NewDialClient(func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", strings.TrimPrefix(redir.URL, "http://"))
	})
	if err := a.AddUser(context.Background(), "u", "p"); err == nil { // the admin client
		t.Error("admin: a 302 was no error")
	}
	req, _ := http.NewRequest(http.MethodPut, "http://x:1/b/k", strings.NewReader("data")) // the SDK's client
	resp, err := a.HTTP.Do(req)
	if err != nil || resp.StatusCode != http.StatusFound {
		t.Errorf("sdk client: %v %v, want the 302 itself", resp, err)
	}
	if n := hits.Load(); n != 2 { // one request each, no second for the Location
		t.Errorf("%d requests, want 2", n)
	}
}
