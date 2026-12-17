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

type transient struct{ error }

func (transient) RetryableError() bool { return true }

// A dial error comes back from every Admin method as its bare cause, not
// wrapped in what the SDK and net/http add.
func TestAdminDialErrorIsBare(t *testing.T) {
	t.Parallel()
	a := Admin{
		Endpoint: "http://x:1", AccessKey: "k", SecretKey: "s",
		HTTP: NewDialClient(func(context.Context) (net.Conn, error) { return nil, errBoom }),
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
			_, err := a.Restore(ctx, "b", "", false, time.Now(), nil)
			return err
		},
	}
	for name, f := range calls {
		if err := f(); err != errBoom {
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
			if n, err := run(transient{errBoom}, 1); err != nil || n != 2 {
				t.Errorf("retryable, 1 failure: dials %d, err %v; want 2 dials and success", n, err)
			}
			if n, err := run(errBoom, 100); err != errBoom || n != 1 {
				t.Errorf("final: dials %d, err %v; want 1 dial and the cause", n, err)
			}
		})
	}
}
