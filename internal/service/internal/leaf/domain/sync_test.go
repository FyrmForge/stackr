package domain_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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

func cfgs(nodes ...string) func(context.Context) (map[string]json.RawMessage, error) {
	return func(context.Context) (map[string]json.RawMessage, error) {
		m := map[string]json.RawMessage{}
		for _, n := range nodes {
			m[n] = json.RawMessage(`{}`)
		}
		return m, nil
	}
}

func soft(n string) bool { return n != "ctl" }

func node(t *testing.T, s *domain.Syncer, name string) domain.NodeState {
	t.Helper()
	for _, n := range s.Nodes() {
		if n.Node == name {
			return n
		}
	}
	t.Fatalf("node %q not listed: %v", name, s.Nodes())
	return domain.NodeState{}
}

// A Soft node whose push blocks delays neither Sync nor another worker.
func TestLaneSlowNodeDelaysNobody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		landed := map[string]uint64{}
		var mu sync.Mutex
		s := &domain.Syncer{
			BuildAll: cfgs("ctl", "slow", "fast"),
			PushNode: func(ctx context.Context, n string, _ json.RawMessage) error {
				if n == "slow" {
					select {
					case <-gate:
					case <-ctx.Done():
					}
				}
				return nil
			},
			Soft:   soft,
			Landed: func(n string, g uint64) { mu.Lock(); landed[n] = g; mu.Unlock() },
		}
		defer s.Close()
		if err := s.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		mu.Lock()
		if landed["ctl"] != 1 || landed["fast"] != 1 || landed["slow"] != 0 {
			t.Errorf("landed = %v", landed)
		}
		mu.Unlock()
		if n := node(t, s, "slow"); n.Wanted != 1 || n.Applied != 0 || n.Since.IsZero() {
			t.Errorf("slow = %+v", n)
		}
		close(gate)
		synctest.Wait()
		if n := node(t, s, "slow"); n.Applied != 1 || !n.Since.IsZero() {
			t.Errorf("slow after = %+v", n)
		}
	})
}

// While a push is in flight, newer configs replace each other: only the last
// is pushed next.
func TestLaneLatestWins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		var pushed []string
		var mu sync.Mutex
		gen := 0
		s := &domain.Syncer{
			BuildAll: func(context.Context) (map[string]json.RawMessage, error) {
				mu.Lock()
				gen++
				g := gen
				mu.Unlock()
				return map[string]json.RawMessage{"x": json.RawMessage(fmt.Sprint(g))}, nil
			},
			PushNode: func(_ context.Context, _ string, c json.RawMessage) error {
				mu.Lock()
				pushed = append(pushed, string(c))
				first := len(pushed) == 1
				mu.Unlock()
				if first {
					<-gate
				}
				return nil
			},
			Soft: soft,
		}
		defer s.Close()
		ctx := context.Background()
		for range 4 {
			if err := s.Sync(ctx); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		close(gate)
		synctest.Wait()
		if fmt.Sprint(pushed) != "[1 4]" {
			t.Errorf("pushed %v, want [1 4]", pushed)
		}
		if n := node(t, s, "x"); n.Applied != 4 || n.Wanted != 4 {
			t.Errorf("x = %+v", n)
		}
	})
}

// A failing lane retries at 2s, 4s, 8s, capped at 60s; a new config resets it
// and goes at once; After fires on a land only.
func TestLaneBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var at []time.Duration
		var mu sync.Mutex
		start := time.Now()
		fail := true
		var after, landed atomic.Int32
		s := &domain.Syncer{
			BuildAll: cfgs("w"),
			PushNode: func(context.Context, string, json.RawMessage) error {
				mu.Lock()
				defer mu.Unlock()
				at = append(at, time.Since(start))
				if fail {
					return errors.New("down")
				}
				return nil
			},
			Soft:   soft,
			After:  func() { after.Add(1) },
			Landed: func(string, uint64) { landed.Add(1) },
		}
		defer s.Close()
		if err := s.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(400 * time.Second)
		synctest.Wait()
		// Pushes at 0, 2, 6, 14, 30, 62, 122, ...: gaps 2,4,8,16,32,60,60.
		want := []time.Duration{0, 2, 6, 14, 30, 62, 122, 182}
		mu.Lock()
		for i, w := range want {
			if i >= len(at) || at[i] != w*time.Second {
				t.Fatalf("push times %v, want prefix %v", at, want)
			}
		}
		n := len(at)
		mu.Unlock()
		if after.Load() != 1 || landed.Load() != 0 { // the run's own After, none from failed lane pushes
			t.Errorf("hooks fired for failures: after %d landed %d", after.Load(), landed.Load())
		}
		if st := node(t, s, "w"); st.Err == nil || st.Since.IsZero() {
			t.Errorf("state %+v", st)
		}

		fail = false
		if err := s.Sync(context.Background()); err != nil { // new config: at once
			t.Fatal(err)
		}
		synctest.Wait()
		mu.Lock()
		if len(at) != n+1 || at[n] != time.Since(start) {
			t.Errorf("new config not pushed at once: %v", at[n:])
		}
		mu.Unlock()
		if after.Load() != 3 || landed.Load() != 1 { // run After, second run After, lane land
			t.Errorf("after %d landed %d", after.Load(), landed.Load())
		}
		if st := node(t, s, "w"); st.Err != nil || !st.Since.IsZero() || st.Applied != 2 {
			t.Errorf("state %+v", st)
		}
	})
}

// A new config after failures restarts the backoff at 2s.
func TestLaneBackoffResets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var at []time.Duration
		var mu sync.Mutex
		start := time.Now()
		s := &domain.Syncer{
			BuildAll: cfgs("w"),
			PushNode: func(context.Context, string, json.RawMessage) error {
				mu.Lock()
				at = append(at, time.Since(start))
				mu.Unlock()
				return errors.New("down")
			},
			Soft: soft,
		}
		defer s.Close()
		_ = s.Sync(context.Background())
		time.Sleep(7 * time.Second) // pushes at 0, 2, 6; next wait is 8
		_ = s.Sync(context.Background())
		time.Sleep(3 * time.Second)
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		want := []time.Duration{0, 2, 6, 7, 9}
		if len(at) != len(want) {
			t.Fatalf("pushes at %v, want %v", at, want)
		}
		for i, w := range want {
			if at[i] != w*time.Second {
				t.Fatalf("pushes at %v, want %v", at, want)
			}
		}
	})
}

// A node missing from the build loses its lane: nothing more is pushed and
// it is no longer listed.
func TestLaneDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var pushes atomic.Int32
		nodes := []string{"ctl", "w"}
		s := &domain.Syncer{
			BuildAll: func(c context.Context) (map[string]json.RawMessage, error) { return cfgs(nodes...)(c) },
			PushNode: func(_ context.Context, n string, _ json.RawMessage) error {
				if n == "w" {
					pushes.Add(1)
					return errors.New("down")
				}
				return nil
			},
			Soft: soft,
		}
		defer s.Close()
		_ = s.Sync(context.Background())
		synctest.Wait()
		nodes = []string{"ctl"}
		_ = s.Sync(context.Background())
		before := pushes.Load()
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if pushes.Load() != before {
			t.Errorf("dropped lane kept pushing: %d -> %d", before, pushes.Load())
		}
		if ns := s.Nodes(); len(ns) != 1 || ns[0].Node != "ctl" {
			t.Errorf("nodes = %+v", ns)
		}
	})
}

// Nodes lists inline nodes too, sorted; Since survives new offers.
func TestNodesSince(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		s := &domain.Syncer{
			BuildAll: cfgs("w", "ctl"),
			PushNode: func(ctx context.Context, n string, _ json.RawMessage) error {
				if n == "w" {
					<-gate
				}
				return nil
			},
			Soft: soft,
		}
		defer s.Close()
		ctx := context.Background()
		_ = s.Sync(ctx)
		synctest.Wait()
		ns := s.Nodes()
		if len(ns) != 2 || ns[0].Node != "ctl" || ns[1].Node != "w" {
			t.Fatalf("nodes %+v", ns)
		}
		if ns[0].Applied != 1 || !ns[0].Since.IsZero() {
			t.Errorf("ctl %+v", ns[0])
		}
		since := ns[1].Since
		if since.IsZero() {
			t.Fatal("Since not set while behind")
		}
		time.Sleep(time.Minute)
		_ = s.Sync(ctx)
		if n := node(t, s, "w"); !n.Since.Equal(since) || n.Wanted != 2 {
			t.Errorf("Since moved on a new offer: %+v (was %v)", n, since)
		}
		close(gate)
		synctest.Wait()
		if n := node(t, s, "w"); !n.Since.IsZero() || n.Applied != 2 {
			t.Errorf("w %+v", n)
		}
	})
}

// Retry reruns only after an inline failure; a failing lane is its own job.
func TestRetryOnlyAfterHardFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ctlDown atomic.Bool
		var builds atomic.Int32
		s := &domain.Syncer{
			BuildAll: func(c context.Context) (map[string]json.RawMessage, error) {
				builds.Add(1)
				return cfgs("ctl", "w")(c)
			},
			PushNode: func(_ context.Context, n string, _ json.RawMessage) error {
				if n == "w" || ctlDown.Load() {
					return errors.New("down")
				}
				return nil
			},
			Soft: soft,
		}
		defer s.Close()
		ctx := context.Background()
		if err := s.Sync(ctx); err != nil {
			t.Fatalf("soft failure failed the run: %v", err)
		}
		if err := s.Retry(ctx); err != nil || builds.Load() != 1 {
			t.Fatalf("retry after soft failure: err %v builds %d", err, builds.Load())
		}
		ctlDown.Store(true)
		var pe *domain.NodePushError
		if err := s.Sync(ctx); !errors.As(err, &pe) || pe.Node != "ctl" {
			t.Fatalf("err = %v", err)
		}
		ctlDown.Store(false)
		if err := s.Retry(ctx); err != nil || builds.Load() != 3 {
			t.Fatalf("retry: err %v builds %d", err, builds.Load())
		}
		if err := s.Retry(ctx); err != nil || builds.Load() != 3 {
			t.Fatalf("retry when healthy rebuilt: %d", builds.Load())
		}
	})
}

func TestLaneWakeSkipsBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var at []time.Duration
		start := time.Now()
		fail := true
		s := &domain.Syncer{
			BuildAll: cfgs("w"),
			PushNode: func(context.Context, string, json.RawMessage) error {
				mu.Lock()
				defer mu.Unlock()
				at = append(at, time.Since(start))
				if fail {
					return errors.New("down")
				}
				return nil
			},
			Soft: soft,
		}
		defer s.Close()
		if err := s.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Second) // pushes at 0, 2, 6; the next is due at 14
		synctest.Wait()
		mu.Lock()
		fail = false
		n := len(at)
		mu.Unlock()
		s.Wake("w")
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		if len(at) != n+1 || at[n] != 10*time.Second {
			t.Fatalf("push times %v, want a push at 10s", at)
		}
		s.Wake("none")
	})
}

// A build that built nothing keeps every lane, is not "pushed", and is retried.
func TestSyncNothingBuiltKeepsLanes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var builds, after int
		broken := false
		s := &domain.Syncer{
			BuildAll: func(context.Context) (map[string]json.RawMessage, error) {
				builds++
				if broken {
					return nil, errors.New("no database")
				}
				return map[string]json.RawMessage{"w": json.RawMessage(`1`)}, nil
			},
			PushNode: func(context.Context, string, json.RawMessage) error { return errors.New("w is away") },
			Soft:     func(string) bool { return true },
			After:    func() { after++ },
		}
		defer s.Close()
		ctx := context.Background()
		if err := s.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		broken, after = true, 0
		if s.Sync(ctx) == nil {
			t.Fatal("no error")
		}
		if n := s.Nodes(); len(n) != 1 || after != 0 {
			t.Fatalf("lanes = %v, after = %d", n, after)
		}
		_ = s.Retry(ctx)
		if builds != 3 {
			t.Fatalf("builds = %d, want the retry", builds)
		}
	})
}

// A dropped lane's push can still be running when the fresh build is pushed.
// The fresh push waits for it, so the old config never lands last.
func TestDroppedLaneOldPushEndsFirst(t *testing.T) {
	release := make(chan struct{})
	oldStarted := make(chan struct{})
	freshStarted := make(chan struct{})
	var mu sync.Mutex
	var events []string
	fresh := false
	s := &domain.Syncer{
		BuildAll: func(context.Context) (map[string]json.RawMessage, error) {
			cfg := `1`
			if fresh {
				cfg = `2`
			}
			return map[string]json.RawMessage{"w": json.RawMessage(cfg)}, nil
		},
		PushNode: func(_ context.Context, _ string, c json.RawMessage) error {
			mu.Lock()
			events = append(events, "start "+string(c))
			mu.Unlock()
			switch string(c) {
			case `1`:
				close(oldStarted)
				<-release
			case `2`:
				close(freshStarted)
			}
			mu.Lock()
			events = append(events, "end "+string(c))
			mu.Unlock()
			return nil
		},
		Soft: func(string) bool { return true },
	}
	ctx := context.Background()
	if err := s.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	<-oldStarted
	s.Drop("w")
	fresh = true
	if err := s.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-freshStarted: // the fresh push ran while the old one was in flight
	case <-time.After(500 * time.Millisecond):
	}
	close(release)
	s.Close()
	mu.Lock()
	defer mu.Unlock()
	want := "[start 1 end 1 start 2 end 2]"
	if got := fmt.Sprint(events); got != want {
		t.Fatalf("pushes %s, want %s", got, want)
	}
}

// A node left out of a build and back again keeps its push lock while the old
// push runs, so the old config never lands last.
func TestOmittedNodeOldPushEndsFirst(t *testing.T) {
	release := make(chan struct{})
	oldStarted := make(chan struct{})
	freshStarted := make(chan struct{})
	var mu sync.Mutex
	var events []string
	nodes, cfg := []string{"w"}, `1`
	s := &domain.Syncer{
		BuildAll: func(context.Context) (map[string]json.RawMessage, error) {
			out := map[string]json.RawMessage{"ctl": json.RawMessage(`0`)}
			for _, n := range nodes {
				out[n] = json.RawMessage(cfg)
			}
			return out, nil
		},
		PushNode: func(_ context.Context, n string, c json.RawMessage) error {
			if n != "w" {
				return nil
			}
			mu.Lock()
			events = append(events, "start "+string(c))
			mu.Unlock()
			switch string(c) {
			case `1`:
				close(oldStarted)
				<-release
			case `2`:
				close(freshStarted)
			}
			mu.Lock()
			events = append(events, "end "+string(c))
			mu.Unlock()
			return nil
		},
		Soft: soft,
	}
	ctx := context.Background()
	run := func() {
		if err := s.Sync(ctx); err != nil {
			t.Fatal(err)
		}
	}
	run()
	<-oldStarted
	nodes = nil
	run()
	nodes, cfg = []string{"w"}, `2`
	run()
	// real time: synctest does not count a mutex wait as blocked
	select {
	case <-freshStarted:
	case <-time.After(500 * time.Millisecond):
	}
	close(release)
	<-freshStarted
	s.Close()
	mu.Lock()
	defer mu.Unlock()
	want := "[start 1 end 1 start 2 end 2]"
	if got := fmt.Sprint(events); got != want {
		t.Fatalf("pushes %s, want %s", got, want)
	}
}

// A push that hangs is cut after Timeout, so it cannot hold the node's lock
// for ever.
func TestHungLanePushIsCapped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var events []string
		note := func(e string) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, e)
		}
		cfg := `1`
		s := &domain.Syncer{
			BuildAll: func(context.Context) (map[string]json.RawMessage, error) {
				return map[string]json.RawMessage{"w": json.RawMessage(cfg)}, nil
			},
			PushNode: func(ctx context.Context, _ string, c json.RawMessage) error {
				note("start " + string(c))
				if string(c) == `1` {
					<-ctx.Done()
					note("end 1")
					return ctx.Err()
				}
				return nil
			},
			Soft: soft,
		}
		defer s.Close()
		_ = s.Sync(context.Background())
		synctest.Wait()
		s.Drop("w")
		time.Sleep(domain.Timeout + time.Second)
		synctest.Wait()
		mu.Lock()
		ended := len(events) == 2
		mu.Unlock()
		if !ended {
			t.Fatal("the hung push was not cut") // Close ends it
		}
		cfg = `2`
		_ = s.Sync(context.Background())
		synctest.Wait()
		if got := fmt.Sprint(events); got != "[start 1 end 1 start 2]" {
			t.Errorf("pushes %s", got)
		}
	})
}
