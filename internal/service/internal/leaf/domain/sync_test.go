package domain_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
)

// Two nodes each get their own config; one failing does not stop the other.
func TestSyncPushesEachNode(t *testing.T) {
	got := map[string]string{}
	s := &domain.Syncer{
		BuildAll: func(context.Context) (map[string]json.RawMessage, error) {
			return map[string]json.RawMessage{"a": json.RawMessage(`1`), "b": json.RawMessage(`2`)}, nil
		},
		PushNode: func(_ context.Context, n string, c json.RawMessage) error {
			if n == "a" {
				return errors.New("down")
			}
			got[n] = string(c)
			return nil
		},
	}
	err := s.Sync(context.Background())
	if err == nil || got["b"] != "2" || len(got) != 1 {
		t.Fatalf("err %v got %v", err, got)
	}
}

// A Soft node's failed push does not fail the run; Retry pushes again only
// while that node is failing.
func TestSyncSoftNodeRetries(t *testing.T) {
	down := true
	pushes := 0
	s := &domain.Syncer{
		BuildAll: func(context.Context) (map[string]json.RawMessage, error) {
			return map[string]json.RawMessage{"w": json.RawMessage(`1`)}, nil
		},
		PushNode: func(context.Context, string, json.RawMessage) error {
			pushes++
			if down {
				return errors.New("down")
			}
			return nil
		},
		Soft: func(n string) bool { return n == "w" },
	}
	ctx := context.Background()
	if err := s.Sync(ctx); err != nil {
		t.Fatalf("soft failure failed the sync: %v", err)
	}
	if s.Clean() {
		t.Fatal("a run with a soft node unpushed reads clean")
	}
	down = false
	if err := s.Retry(ctx); err != nil || pushes != 2 {
		t.Fatalf("retry: err %v pushes %d", err, pushes)
	}
	if !s.Clean() {
		t.Fatal("the clean retry reads unclean")
	}
	if err := s.Retry(ctx); err != nil || pushes != 2 {
		t.Fatalf("retry after recovery pushed again: %d", pushes)
	}
}

// A hard failure (the controller's own Caddy not up yet) is retried too.
func TestSyncRetriesAHardFailure(t *testing.T) {
	down, calls := true, 0
	s := &domain.Syncer{
		Build: func(context.Context) (json.RawMessage, error) { return json.RawMessage(`1`), nil },
		Push: func(context.Context, json.RawMessage) error {
			calls++
			if down {
				return errors.New("caddy down")
			}
			return nil
		},
	}
	ctx := context.Background()
	if s.Sync(ctx) == nil {
		t.Fatal("the failed run returned no error")
	}
	down = false
	for range 2 {
		if err := s.Retry(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2 (one retry, none once healed)", calls)
	}
}

// Saves that land while a push runs collapse into exactly one follow-up run,
// and that run sees the last save.
func TestSyncCoalesces(t *testing.T) {
	var saved atomic.Int64
	var builds atomic.Int32
	var seen []int64
	gate := make(chan struct{})
	s := &domain.Syncer{
		Build: func(context.Context) (json.RawMessage, error) {
			if builds.Add(1) == 1 {
				<-gate
			}
			seen = append(seen, saved.Load())
			return json.RawMessage(`{}`), nil
		},
		Push: func(context.Context, json.RawMessage) error { return nil },
	}
	saved.Store(1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = s.Sync(context.Background())
	}()
	for builds.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	const n = 5
	saved.Store(2) // a save mid-run
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = s.Sync(context.Background())
		}()
	}
	for s.Requested() != n+1 {
		time.Sleep(time.Millisecond)
	}
	close(gate)
	wg.Wait()
	if builds.Load() != 2 || len(seen) != 2 || seen[1] != 2 {
		t.Errorf("builds = %d, seen = %v; want 2 runs, the second seeing save 2", builds.Load(), seen)
	}
}

// A cancelled request context does not cancel the run.
func TestSyncOffRequestContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := &domain.Syncer{
		Build: func(c context.Context) (json.RawMessage, error) { return json.RawMessage(`{}`), c.Err() },
		Push:  func(c context.Context, _ json.RawMessage) error { return c.Err() },
	}
	if err := s.Sync(ctx); err != nil {
		t.Errorf("sync on a cancelled request = %v", err)
	}
}
