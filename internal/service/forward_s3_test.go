package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
)

// s3Server answers what the S3 admin calls below ask for.
func s3Server(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/" {
			_, _ = fmt.Fprint(w, `<ListAllMyBucketsResult><Buckets></Buckets></ListAllMyBucketsResult>`)
		}
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

// The instance's S3 API goes through the worker, the SDK calls and the admin
// API alike, and a whole run of calls on one Admin rides one tunnel.
func TestS3ThroughWorker(t *testing.T) {
	t.Parallel()
	r := newWrig(t, s3Server(t))
	ctx := context.Background()
	a := r.w.orch.s3Admin(r.tile, "", "root", "secret")
	if err := a.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}
	if err := a.CreateBucket(ctx, "files"); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	if err := a.AddUser(ctx, "app", "pw"); err != nil {
		t.Fatalf("add user: %v", err)
	}
	for range 30 {
		if err := a.Ping(ctx); err != nil {
			t.Fatal(err)
		}
		if err := a.AddUser(ctx, "app", "pw"); err != nil {
			t.Fatal(err)
		}
	}
	if n := r.dials.Load(); n < 1 || n > 2 {
		t.Fatalf("the worker opened %d tunnels for one Admin, want 1 or 2", n)
	}
}

// Every failure is our one sentence, whatever the SDK wrapped it in, for the
// SDK calls and the admin API alike.
func TestS3WorkerErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(*testing.T, *wrig)
		want  string
	}{
		{"not running", func(_ *testing.T, r *wrig) { r.mu.Lock(); r.run = false; r.mu.Unlock() }, "api is not running"},
		{"port not reachable", func(_ *testing.T, r *wrig) { r.mu.Lock(); r.fail = true; r.mu.Unlock() }, "cannot reach api:9000"},
		{"worker too old", func(t *testing.T, r *wrig) {
			old := httptest.NewTLSServer(http.NotFoundHandler())
			t.Cleanup(old.Close)
			r.useWorker(old)
		}, "this node's worker is too old for this; an admin must upgrade it"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWrig(t, s3Server(t))
			tc.setup(t, r)
			a := r.w.orch.s3Admin(r.tile, "", "root", "secret")
			for name, err := range map[string]error{
				"ping":     a.Ping(context.Background()),
				"add user": a.AddUser(context.Background(), "app", "pw"),
			} {
				var c errs.Conflict
				if !errors.As(err, &c) || err.Error() != tc.want {
					t.Errorf("%s: err = %v, want a conflict saying %q", name, err, tc.want)
				}
			}
		})
	}
}

// A node that does not answer is the offline refusal, not the SDK's text.
func TestS3NodeDown(t *testing.T) {
	t.Parallel()
	r := newWrig(t, s3Server(t))
	dead := httptest.NewTLSServer(http.NotFoundHandler())
	r.useWorker(dead)
	dead.Close()
	a := r.w.orch.s3Admin(r.tile, "", "root", "secret")
	var nd *NodeDownError
	if err := a.Ping(context.Background()); !errors.As(err, &nd) || strings.Contains(err.Error(), "operation error") {
		t.Errorf("ping = %v, want the node offline refusal alone", err)
	}
	if err := a.AddUser(context.Background(), "app", "pw"); !errors.As(err, &nd) {
		t.Errorf("add user = %v, want the node offline refusal", err)
	}
}
