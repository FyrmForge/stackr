package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
)

// A domain reads applying while its push is held, failed (with a terse
// reason) when it fails and ok once a push lands. ?wait=true returns after
// the push and carries its error; without it the add answers at the save.
func TestDomainStatusAndWait(t *testing.T) {
	gate, entered := make(chan struct{}), make(chan struct{}, 8)
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	var held, fail atomic.Bool
	w := newWorld(t, service.WithInlineDomainApply(false), service.WithProxy(func(ctx context.Context, _ json.RawMessage) error {
		if held.Load() {
			entered <- struct{}{}
			select {
			case <-gate:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if fail.Load() {
			return errors.New("caddy unreachable")
		}
		return nil
	}))
	w.env.Orch.WaitDomainApply()
	const tile = "/orgs/acme/stacks/shop/envs/dev/tiles/api/domains"
	status := func(id string) (string, string) {
		code, out := w.do(t, w.owner, "GET", tile, "")
		var ds []struct{ ID, Status, Reason string }
		if err := json.Unmarshal([]byte(out), &ds); code != 200 || err != nil {
			t.Fatalf("list = %d %s", code, out)
		}
		for _, d := range ds {
			if d.ID == id {
				return d.Status, d.Reason
			}
		}
		t.Fatalf("domain %s not listed", id)
		return "", ""
	}
	attach := func(path, host string) (int, string, string) {
		code, out := w.do(t, w.owner, "POST", path, `{"host":"`+host+`"}`)
		var d struct{ ID, Status string }
		_ = json.Unmarshal([]byte(out), &d)
		return code, d.ID, out
	}

	held.Store(true)
	code, id, out := attach(tile, "a.example.org")
	if code != 201 {
		t.Fatalf("attach = %d %s", code, out)
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the push never started")
	}
	if s, _ := status(id); s != "applying" {
		t.Errorf("while pushing: %q", s)
	}
	held.Store(false)
	fail.Store(true)
	release()
	w.env.Orch.WaitDomainApply()
	if s, why := status(id); s != "failed" || why == "" || why == "caddy unreachable" {
		t.Errorf("after a failed push: %q %q", s, why)
	}
	fail.Store(false)
	if err := w.env.Orch.SyncProxy(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s, why := status(id); s != "ok" || why != "" {
		t.Errorf("after a good push: %q %q", s, why)
	}

	fail.Store(true)
	if code, _, out := attach(tile+"?wait=true", "b.example.org"); code != 409 || !strings.Contains(out, "Proxy update failed on") || strings.Contains(out, "caddy") {
		t.Errorf("wait with a failing push = %d %s, want 409 and the short reason", code, out)
	}
}
