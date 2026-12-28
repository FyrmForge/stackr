package jobs_test

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

var ctx = context.Background()

// gate is a handler that reports it started and then blocks until released
// or cancelled; swap makes it enter the swap phase first.
type gate struct {
	started chan string
	release chan struct{}
	swap    bool
}

func newGate(swap bool) *gate {
	return &gate{started: make(chan string, 10), release: make(chan struct{}), swap: swap}
}

func (g *gate) run(ctx context.Context, r *jobs.Run) error {
	if g.swap {
		if err := r.Swap(); err != nil {
			return err
		}
	}
	g.started <- r.Job.ID
	select {
	case <-g.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func setup(t *testing.T, h map[jobs.Kind]jobs.Handler, opt jobs.Options) (*jobs.Runner, *job.Leaf) {
	t.Helper()
	st := servicetest.Store(t)
	l := job.New(st.Jobs)
	if opt.Poll == 0 {
		opt.Poll = 10 * time.Millisecond
	}
	if opt.Workers == nil {
		opt.Workers = func(context.Context) (int, error) { return 4, nil }
	}
	r := jobs.New(l, h, t.TempDir(), opt)
	return r, l
}

func start(t *testing.T, r *jobs.Runner) {
	t.Helper()
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
}

func enqueue(t *testing.T, r *jobs.Runner, kind jobs.Kind, tiles ...string) string {
	t.Helper()
	j, err := r.Enqueue(ctx, kind, job.LockSet(tiles...), "{}", nil)
	if err != nil {
		t.Fatal(err)
	}
	return j.ID
}

// waitState polls the row until it reaches want.
func waitState(t *testing.T, l *job.Leaf, id, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		j, err := l.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if j.State == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s: state %q (error %q), want %q", id, j.State, j.Error, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func started(t *testing.T, g *gate) string {
	t.Helper()
	select {
	case id := <-g.started:
		return id
	case <-time.After(5 * time.Second):
		t.Fatal("handler never started")
		return ""
	}
}

func notStarted(t *testing.T, g *gate) {
	t.Helper()
	select {
	case id := <-g.started:
		t.Fatalf("job %s started, want it held", id)
	case <-time.After(100 * time.Millisecond):
	}
}

// Two jobs on the same tile run one after the other; a job on another tile
// runs beside them.
func TestLockSet(t *testing.T) {
	a, b := newGate(false), newGate(false)
	r, l := setup(t, map[jobs.Kind]jobs.Handler{"a": a.run, "b": b.run}, jobs.Options{})
	start(t, r)

	first := enqueue(t, r, "a", "t1")
	if got := started(t, a); got != first {
		t.Fatalf("started %s, want %s", got, first)
	}
	second := enqueue(t, r, "b", "t1", "t2") // different kind: queues, never supersedes
	notStarted(t, b)
	waitState(t, l, second, job.Queued)

	// A job behind the blocked one on t2 must not overtake it.
	third := enqueue(t, r, "a", "t2")
	notStarted(t, a)

	other := enqueue(t, r, "a", "t9")
	if got := started(t, a); got != other {
		t.Fatalf("disjoint job: started %s, want %s", got, other)
	}

	a.release <- struct{}{} // first or other; either frees a slot
	a.release <- struct{}{}
	waitState(t, l, first, job.Done)
	if got := started(t, b); got != second {
		t.Fatalf("started %s, want %s", got, second)
	}
	close(b.release)
	waitState(t, l, second, job.Done)
	started(t, a)
	close(a.release)
	waitState(t, l, third, job.Done)
}

func TestWorkersCap(t *testing.T) {
	g := newGate(false)
	r, l := setup(
		t,
		map[jobs.Kind]jobs.Handler{"a": g.run},
		jobs.Options{Workers: func(context.Context) (int, error) { return 1, nil }},
	)
	start(t, r)
	one := enqueue(t, r, "a", "t1")
	started(t, g)
	two := enqueue(t, r, "a", "t2")
	notStarted(t, g)
	g.release <- struct{}{}
	waitState(t, l, one, job.Done)
	started(t, g)
	close(g.release)
	waitState(t, l, two, job.Done)
}

// The Railway rule: a newer job of the same kind covering the tiles
// supersedes older queued and building ones, and waits for a swapping one.
func TestSupersede(t *testing.T) {
	t.Run("queued", func(t *testing.T) {
		g := newGate(false)
		r, l := setup(t, map[jobs.Kind]jobs.Handler{"a": g.run}, jobs.Options{})
		old := enqueue(t, r, "a", "t1") // not started yet: the runner is off
		newer := enqueue(t, r, "a", "t1", "t2")
		waitState(t, l, old, job.Superseded)
		start(t, r)
		if got := started(t, g); got != newer {
			t.Fatalf("started %s, want %s", got, newer)
		}
		close(g.release)
		waitState(t, l, newer, job.Done)
	})
	t.Run("building", func(t *testing.T) {
		g := newGate(false)
		r, l := setup(t, map[jobs.Kind]jobs.Handler{"a": g.run}, jobs.Options{})
		start(t, r)
		old := enqueue(t, r, "a", "t1")
		started(t, g)
		newer := enqueue(t, r, "a", "t1")
		waitState(t, l, old, job.Superseded)
		started(t, g)
		close(g.release)
		waitState(t, l, newer, job.Done)
	})
	t.Run("swapping", func(t *testing.T) {
		g := newGate(true)
		r, l := setup(t, map[jobs.Kind]jobs.Handler{"a": g.run}, jobs.Options{})
		start(t, r)
		old := enqueue(t, r, "a", "t1")
		started(t, g)
		newer := enqueue(t, r, "a", "t1")
		notStarted(t, g)
		waitState(t, l, old, job.Running)
		g.release <- struct{}{}
		waitState(t, l, old, job.Done)
		started(t, g)
		close(g.release)
		waitState(t, l, newer, job.Done)
	})
	t.Run("smaller lock set queues", func(t *testing.T) {
		g := newGate(false)
		r, l := setup(t, map[jobs.Kind]jobs.Handler{"a": g.run}, jobs.Options{})
		old := enqueue(t, r, "a", "t1", "t2")
		enqueue(t, r, "a", "t1")
		waitState(t, l, old, job.Queued)
	})
}

func TestCancel(t *testing.T) {
	g, s := newGate(false), newGate(true)
	r, l := setup(t, map[jobs.Kind]jobs.Handler{"a": g.run, "s": s.run}, jobs.Options{})
	start(t, r)

	building := enqueue(t, r, "a", "t1")
	started(t, g)
	queued := enqueue(t, r, "s", "t1")
	if err := r.Cancel(ctx, queued); err != nil {
		t.Fatal(err)
	}
	waitState(t, l, queued, job.Cancelled)
	if err := r.Cancel(ctx, building); err != nil {
		t.Fatal(err)
	}
	waitState(t, l, building, job.Cancelled)
	if _, ok := errs.IsConflict(r.Cancel(ctx, building)); !ok {
		t.Fatal("cancelling a finished job: want a Conflict")
	}

	swapping := enqueue(t, r, "s", "t2")
	if got := started(t, s); got != swapping {
		j, _ := l.Get(ctx, queued)
		t.Fatalf("started %s, want %s; the cancelled queued job %s is %q", got, swapping, queued, j.State)
	}
	if _, ok := errs.IsConflict(r.Cancel(ctx, swapping)); !ok {
		t.Fatal("cancelling mid-swap: want a Conflict")
	}
	close(s.release)
	waitState(t, l, swapping, job.Done)
}

// A job that needs an unset param parks and comes back once it is set.
func TestWaiting(t *testing.T) {
	set := make(chan bool, 1)
	set <- false
	calls := 0
	h := func(ctx context.Context, r *jobs.Run) error {
		calls++
		if calls == 1 {
			return errs.Unset{Param: "DB_URL"}
		}
		return nil
	}
	r, l := setup(t, map[jobs.Kind]jobs.Handler{"a": h}, jobs.Options{
		ParamSet: func(_ context.Context, j store.Job) (bool, error) {
			if p := *j.WaitingParam; p != "DB_URL" {
				return false, errors.New("wrong param " + p)
			}
			select {
			case v := <-set:
				return v, nil
			default:
				return false, nil
			}
		},
	})
	start(t, r)
	id := enqueue(t, r, "a", "t1")
	waitState(t, l, id, job.Waiting)
	j, _ := l.Get(ctx, id)
	if j.WaitingParam == nil || *j.WaitingParam != "DB_URL" {
		t.Fatalf("waiting_param = %v", j.WaitingParam)
	}
	set <- true
	waitState(t, l, id, job.Done)
}

// A job that needs a server admin's approval parks with the text, and an
// unresolvable ParamSet keeps it parked until something requeues it.
func TestWaitingApproval(t *testing.T) {
	h := func(context.Context, *jobs.Run) error {
		return errs.NeedsApproval{Stack: "s1", What: "host access: +host:/a:/b"}
	}
	r, l := setup(t, map[jobs.Kind]jobs.Handler{"a": h}, jobs.Options{
		ParamSet: func(context.Context, store.Job) (bool, error) { return false, nil },
	})
	start(t, r)
	id := enqueue(t, r, "a", "t1")
	waitState(t, l, id, job.Waiting)
	j, _ := l.Get(ctx, id)
	if j.WaitingParam == nil || *j.WaitingParam != "host access: +host:/a:/b" {
		t.Fatalf("waiting_param = %v", j.WaitingParam)
	}
	b, err := os.ReadFile(j.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	want := "waiting: host access: +host:/a:/b; a server admin approves it on the stack\n"
	if string(b) != want {
		t.Errorf("log = %q", b)
	}
}

// A handler may rewrite its payload before it parks; the parked row keeps it.
func TestParkKeepsPayload(t *testing.T) {
	h := func(ctx context.Context, r *jobs.Run) error {
		r.Job.Payload = `{"owed":["t1"]}`
		return errs.Unset{Param: "DB_URL"}
	}
	r, l := setup(t, map[jobs.Kind]jobs.Handler{"a": h}, jobs.Options{
		ParamSet: func(context.Context, store.Job) (bool, error) { return false, nil },
	})
	start(t, r)
	id := enqueue(t, r, "a", "t1")
	waitState(t, l, id, job.Waiting)
	if j, _ := l.Get(ctx, id); j.Payload != `{"owed":["t1"]}` {
		t.Errorf("payload = %q", j.Payload)
	}
}

// A parked job re-run every poll says what it waits on once.
func TestWaitingSaysOnce(t *testing.T) {
	var calls atomic.Int32
	h := func(context.Context, *jobs.Run) error {
		if calls.Add(1) < 4 {
			return errs.Unset{Param: "app.db_url"}
		}
		return nil
	}
	r, l := setup(t, map[jobs.Kind]jobs.Handler{"a": h}, jobs.Options{})
	start(t, r)
	id := enqueue(t, r, "a", "t1")
	waitState(t, l, id, job.Done)
	j, _ := l.Get(ctx, id)
	b, err := os.ReadFile(j.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "waiting: param app.db_url is not set; the job resumes once it is\n" {
		t.Errorf("log = %q", b)
	}
}

// A parked job re-run every poll logs each tile's deploy line once.
func TestDeployLineOnce(t *testing.T) {
	var calls atomic.Int32
	h := func(_ context.Context, r *jobs.Run) error {
		_, _ = r.Log.Write([]byte("deploying api\n"))
		if calls.Add(1) < 4 {
			return errs.Unset{Param: "app.db_url"}
		}
		return nil
	}
	r, l := setup(t, map[jobs.Kind]jobs.Handler{"a": h}, jobs.Options{})
	start(t, r)
	id := enqueue(t, r, "a", "t1")
	waitState(t, l, id, job.Done)
	j, _ := l.Get(ctx, id)
	b, err := os.ReadFile(j.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	want := "deploying api\nwaiting: param app.db_url is not set; the job resumes once it is\n"
	if string(b) != want {
		t.Errorf("log = %q", b)
	}
}

func TestFailures(t *testing.T) {
	block := func(ctx context.Context, _ *jobs.Run) error {
		<-ctx.Done()
		return ctx.Err()
	}
	r, l := setup(
		t,
		map[jobs.Kind]jobs.Handler{
			"slow":  block,
			"boom":  func(context.Context, *jobs.Run) error { panic("kaboom") },
			"error": func(context.Context, *jobs.Run) error { return errors.New("pull failed") },
		},
		jobs.Options{Cap: 50 * time.Millisecond},
	)
	start(t, r)
	for _, c := range []struct {
		kind jobs.Kind
		want string
	}{
		{"slow", "cap"},
		{"boom", "panic: kaboom"},
		{"error", "pull failed"},
		{"nope", "no handler"},
	} {
		id := enqueue(t, r, c.kind, "t-"+string(c.kind))
		waitState(t, l, id, job.Failed)
		j, _ := l.Get(ctx, id)
		if !strings.Contains(j.Error, c.want) {
			t.Errorf("%s: error %q, want it to contain %q", c.kind, j.Error, c.want)
		}
	}
}

// An uncapped kind outlives the cap; its handler holds its own clock.
func TestUncapped(t *testing.T) {
	r, l := setup(
		t,
		map[jobs.Kind]jobs.Handler{
			"run": func(ctx context.Context, _ *jobs.Run) error {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(150 * time.Millisecond):
					return nil
				}
			},
		},
		jobs.Options{Cap: 50 * time.Millisecond, Uncapped: map[jobs.Kind]bool{"run": true}},
	)
	start(t, r)
	id := enqueue(t, r, "run", "t1")
	waitState(t, l, id, job.Done)
}

// A kind with its own cap outlives the default; a default kind is cut.
func TestKindCap(t *testing.T) {
	wait := func(ctx context.Context, _ *jobs.Run) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
			return nil
		}
	}
	r, l := setup(t, map[jobs.Kind]jobs.Handler{"long": wait, "short": wait},
		jobs.Options{Cap: 50 * time.Millisecond, Caps: map[jobs.Kind]time.Duration{"long": time.Hour}})
	start(t, r)
	long := enqueue(t, r, "long", "t1")
	short := enqueue(t, r, "short", "t2")
	waitState(t, l, long, job.Done)
	waitState(t, l, short, job.Failed)
}

// A row left running by a dead process is failed at boot, not resumed.
func TestRestartRecovery(t *testing.T) {
	r, l := setup(t, nil, jobs.Options{})
	j, err := l.Create(ctx, "a", []string{"t1"}, "{}", nil, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Start(ctx, j); err != nil {
		t.Fatal(err)
	}
	start(t, r)
	waitState(t, l, j.ID, job.Failed)
	got, _ := l.Get(ctx, j.ID)
	if !strings.Contains(got.Error, "restarted") {
		t.Fatalf("error = %q", got.Error)
	}
}

// A restore cut by a restart says its volume may be half written; other
// kinds keep the generic reason.
func TestRestartReasonByKind(t *testing.T) {
	r, l := setup(t, nil, jobs.Options{})
	var ids []string
	for _, kind := range []string{store.JobKindRestore, "a"} {
		j, err := l.Create(ctx, kind, []string{"t1"}, "{}", nil, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l.Start(ctx, j); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, j.ID)
	}
	start(t, r)
	waitState(t, l, ids[0], job.Failed)
	waitState(t, l, ids[1], job.Failed)
	got, _ := l.Get(ctx, ids[0])
	if want := "stackrd restarted during this restore. The volume may be half restored and its apps stopped. Restore again."; got.Error != want {
		t.Fatalf("restore error = %q", got.Error)
	}
	got, _ = l.Get(ctx, ids[1])
	if want := "stackrd restarted while this job ran; run it again"; got.Error != want {
		t.Fatalf("other error = %q", got.Error)
	}
}

// A running row the restart itself completed (Survived) ends done.
func TestRestartSurvived(t *testing.T) {
	r, l := setup(t, nil, jobs.Options{Survived: func(j store.Job) bool { return j.Kind == "upgrade" }})
	var ids []string
	for _, kind := range []string{"upgrade", "a"} {
		j, err := l.Create(ctx, kind, []string{job.All}, "{}", nil, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l.Start(ctx, j); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, j.ID)
	}
	start(t, r)
	waitState(t, l, ids[0], job.Done)
	waitState(t, l, ids[1], job.Failed)
}

// A cancel that lands after the handler returned and before the job parks
// wins: the job ends cancelled, not parked.
func TestCancelBeatsPark(t *testing.T) {
	h := func(context.Context, *jobs.Run) error { return errs.Unset{Param: "DB_URL"} }
	r, l := setup(t, map[jobs.Kind]jobs.Handler{"a": h}, jobs.Options{
		ParamSet: func(context.Context, store.Job) (bool, error) { return false, nil },
	})
	id := ""
	var once atomic.Bool
	r.BeforePark(func() {
		if once.CompareAndSwap(false, true) {
			if err := r.Cancel(ctx, id); err != nil {
				t.Error(err)
			}
		}
	})
	id = enqueue(t, r, "a", "t1")
	start(t, r)
	waitState(t, l, id, job.Cancelled)
}

// The All lock (the panel upgrade): it waits for every running job, an
// empty lock set included, and for older queued ones; a job queued after it
// waits for it even on a tile nothing else holds.
func TestAllLock(t *testing.T) {
	a, e, c, up, b := newGate(false), newGate(false), newGate(false), newGate(false), newGate(false)
	r, l := setup(t, map[jobs.Kind]jobs.Handler{"a": a.run, "e": e.run, "c": c.run, "up": up.run, "b": b.run}, jobs.Options{})
	start(t, r)

	a1 := enqueue(t, r, "a", "t1")
	started(t, a)
	e1 := enqueue(t, r, "e") // no lock at all
	started(t, e)
	q0 := enqueue(t, r, "c", "t1") // older, blocked on t1
	notStarted(t, c)
	u := enqueue(t, r, "up", job.All)
	notStarted(t, up)
	b1 := enqueue(t, r, "b", "t9")
	notStarted(t, b)

	close(a.release)
	waitState(t, l, a1, job.Done)
	started(t, c) // the older queued job goes first
	notStarted(t, up)
	close(e.release)
	waitState(t, l, e1, job.Done)
	notStarted(t, up)
	close(c.release)
	waitState(t, l, q0, job.Done)
	started(t, up)
	notStarted(t, b)
	close(up.release)
	waitState(t, l, u, job.Done)
	started(t, b)
	close(b.release)
	waitState(t, l, b1, job.Done)
}

// Hold starts nothing while it answers true.
func TestHold(t *testing.T) {
	g := newGate(false)
	var held atomic.Bool
	held.Store(true)
	r, l := setup(t, map[jobs.Kind]jobs.Handler{"a": g.run}, jobs.Options{Hold: held.Load})
	start(t, r)
	id := enqueue(t, r, "a", "t1")
	notStarted(t, g)
	held.Store(false)
	started(t, g)
	close(g.release)
	waitState(t, l, id, job.Done)
}

// Ended hears of a job that ends without its handler running (cancelled or
// superseded while queued) as well as one that ran.
func TestEnded(t *testing.T) {
	g := newGate(false)
	var mu sync.Mutex
	ended := map[string]bool{}
	r, l := setup(t, map[jobs.Kind]jobs.Handler{"a": g.run}, jobs.Options{Ended: func(j store.Job) {
		mu.Lock()
		ended[j.ID] = true
		mu.Unlock()
	}})
	cancelled := enqueue(t, r, "a", "t1") // the runner is off: it stays queued
	if err := r.Cancel(ctx, cancelled); err != nil {
		t.Fatal(err)
	}
	superseded := enqueue(t, r, "a", "t2")
	ran := enqueue(t, r, "a", "t2")
	waitState(t, l, superseded, job.Superseded)
	start(t, r)
	started(t, g)
	close(g.release)
	waitState(t, l, ran, job.Done)
	has := func(id string) bool {
		mu.Lock()
		defer mu.Unlock()
		return ended[id]
	}
	for range 200 { // the row says done just before Ended is called
		if has(ran) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	for _, id := range []string{cancelled, superseded, ran} {
		if !has(id) {
			t.Errorf("job %s: Ended not called", id)
		}
	}
}

// A handler may rewrite its payload before it fails; the finished row keeps
// it (a failed promote records where it stopped).
func TestFailKeepsPayload(t *testing.T) {
	h := func(ctx context.Context, r *jobs.Run) error {
		r.Job.Payload = `{"stopped_at":"api"}`
		return errors.New("boom")
	}
	r, l := setup(t, map[jobs.Kind]jobs.Handler{"a": h}, jobs.Options{})
	start(t, r)
	id := enqueue(t, r, "a", "t1")
	waitState(t, l, id, job.Failed)
	if j, _ := l.Get(ctx, id); j.Payload != `{"stopped_at":"api"}` {
		t.Errorf("payload = %q", j.Payload)
	}
}

// A job parked on an unset param is not re-run while its param is unset, and
// logs nothing; once it resolves the job runs once.
func TestParkedRechecksQuietly(t *testing.T) {
	var calls atomic.Int32
	var set atomic.Bool
	h := func(context.Context, *jobs.Run) error {
		if calls.Add(1) == 1 {
			return errs.Unset{Param: "app.db_url"}
		}
		return nil
	}
	r, l := setup(t, map[jobs.Kind]jobs.Handler{"a": h}, jobs.Options{
		ParamSet: func(context.Context, store.Job) (bool, error) { return set.Load(), nil },
	})
	start(t, r)
	id := enqueue(t, r, "a", "t1")
	waitState(t, l, id, job.Waiting)
	time.Sleep(200 * time.Millisecond)
	if n := calls.Load(); n != 1 {
		t.Fatalf("handler ran %d times while parked", n)
	}
	set.Store(true)
	waitState(t, l, id, job.Done)
	if n := calls.Load(); n != 2 {
		t.Fatalf("handler ran %d times", n)
	}
	j, _ := l.Get(ctx, id)
	b, _ := os.ReadFile(j.LogPath)
	if string(b) != "waiting: param app.db_url is not set; the job resumes once it is\n" {
		t.Errorf("log = %q", b)
	}
}

// A failing param read parks only its own job; the others of the tick go on.
func TestParkedReadErrorSkipsOnlyThatJob(t *testing.T) {
	var calls atomic.Int32
	h := func(_ context.Context, r *jobs.Run) error {
		if calls.Add(1) <= 2 {
			return errs.Unset{Param: "p." + r.Job.LockSet[0]}
		}
		return nil
	}
	r, l := setup(t, map[jobs.Kind]jobs.Handler{"a": h}, jobs.Options{
		ParamSet: func(_ context.Context, j store.Job) (bool, error) {
			if *j.WaitingParam == "p.bad" {
				return false, errors.New("read failed")
			}
			return true, nil
		},
	})
	start(t, r)
	bad := enqueue(t, r, "a", "bad")
	waitState(t, l, bad, job.Waiting)
	good := enqueue(t, r, "a", "good")
	waitState(t, l, good, job.Done)
	waitState(t, l, bad, job.Waiting)
}

// A job parked behind another job's wait re-runs once that job is cancelled,
// though the param it names is still unset.
func TestParkedBehindAJobResumesWhenItStopsWaiting(t *testing.T) {
	var owner atomic.Value
	var calls atomic.Int32
	hA := func(context.Context, *jobs.Run) error { return errs.Unset{Param: "p"} }
	hB := func(context.Context, *jobs.Run) error {
		if calls.Add(1) == 1 {
			return errs.Unset{Param: "p", Via: owner.Load().(string)}
		}
		return nil
	}
	r, l := setup(t, map[jobs.Kind]jobs.Handler{"a": hA, "b": hB}, jobs.Options{
		ParamSet: func(context.Context, store.Job) (bool, error) { return false, nil },
	})
	start(t, r)
	a := enqueue(t, r, "a", "t1")
	owner.Store(a)
	waitState(t, l, a, job.Waiting)
	b := enqueue(t, r, "b", "t2")
	waitState(t, l, b, job.Waiting)
	time.Sleep(200 * time.Millisecond)
	if n := calls.Load(); n != 1 {
		t.Fatalf("dependent ran %d times while its dependency waits", n)
	}
	if err := r.Cancel(ctx, a); err != nil {
		t.Fatal(err)
	}
	waitState(t, l, b, job.Done)
}

// A handler that grows its job's lock set and then fails keeps the growth:
// Finish writes the whole row.
func TestFinishKeepsLockSetGrowth(t *testing.T) {
	h := func(_ context.Context, r *jobs.Run) error {
		r.Job.LockSet = append(r.Job.LockSet, "t2")
		return errors.New("boom")
	}
	r, l := setup(t, map[jobs.Kind]jobs.Handler{"a": h}, jobs.Options{})
	start(t, r)
	id := enqueue(t, r, "a", "t1")
	waitState(t, l, id, job.Failed)
	j, _ := l.Get(ctx, id)
	if !slices.Contains(j.LockSet, "t2") {
		t.Fatalf("lock set %v lost t2", j.LockSet)
	}
}

// A tile a running job adds to its lock set holds a queued job on that tile.
func TestRunLockHoldsQueuedJob(t *testing.T) {
	g, b := newGate(false), newGate(false)
	h := func(ctx context.Context, r *jobs.Run) error {
		if err := r.Lock(ctx, "t2"); err != nil {
			return err
		}
		return g.run(ctx, r)
	}
	r, l := setup(t, map[jobs.Kind]jobs.Handler{"a": h, "b": b.run}, jobs.Options{})
	start(t, r)
	first := enqueue(t, r, "a", "t1")
	started(t, g)
	second := enqueue(t, r, "b", "t2")
	notStarted(t, b)
	if j, _ := l.Get(ctx, first); !slices.Contains(j.LockSet, "t2") {
		t.Fatalf("durable lock set %v lacks t2", j.LockSet)
	}
	close(g.release)
	if got := started(t, b); got != second {
		t.Fatalf("started %s, want %s", got, second)
	}
	close(b.release)
}
