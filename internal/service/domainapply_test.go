package service_test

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
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// A domain add returns once the row is saved, whatever the proxy push is
// doing. The row reads applying until a push that carries it lands; a
// failed push shows its reason, and a later good push clears it.
func TestAttachDomainDoesNotWaitOnPush(t *testing.T) {
	t.Parallel()
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	var held, fail atomic.Bool
	entered := make(chan struct{}, 8)
	env := servicetest.NewWith(t, []service.Option{
		service.WithInlineDomainApply(false),
		service.WithProxy(func(ctx context.Context, _ json.RawMessage) error {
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
		}),
	})
	ctx := context.Background()
	tl := env.Tile(t, env.Org(t, "acme"))
	env.Orch.WaitDomainApply()

	held.Store(true)
	d, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "a.example.org"})
	if err != nil {
		t.Fatal(err)
	}
	select { // the push is in flight and blocked; the add has already returned
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the push never started")
	}
	if applying, failed := env.Orch.DomainApply(ctx, d.ID); !applying || failed != "" {
		t.Fatalf("while pushing: applying=%v failed=%q", applying, failed)
	}
	held.Store(false)
	fail.Store(true)
	release()
	env.Orch.WaitDomainApply()
	if applying, failed := env.Orch.DomainApply(ctx, d.ID); applying || !strings.HasPrefix(failed, "Proxy update failed on ") || strings.Contains(failed, "caddy") {
		t.Fatalf("after a failed push: applying=%v failed=%q", applying, failed)
	}

	fail.Store(false)
	if err := env.Orch.SyncProxy(ctx); err != nil {
		t.Fatal(err)
	}
	if applying, failed := env.Orch.DomainApply(ctx, d.ID); applying || failed != "" {
		t.Fatalf("after a good push: applying=%v failed=%q", applying, failed)
	}

	// an add whose push lands is applied
	d2, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "b.example.org"})
	if err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDomainApply()
	if applying, failed := env.Orch.DomainApply(ctx, d2.ID); applying || failed != "" {
		t.Fatalf("after a good add: applying=%v failed=%q", applying, failed)
	}
}
