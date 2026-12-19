package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

// withCfgVersion sets the running build before New boots.
func withCfgVersion(v string) Option {
	return withSetup(func(o *Orchestrator) { o.cfg.Version = v })
}

const testImage = "localhost:5000/stackr.system/stackr:9.9.9"

// rolloutRig is a controller with three more workers, each its own fake
// daemon, and a rollout whose facts and image are scripted.
type rolloutRig struct {
	n     *twoNodes
	fakes map[string]*dockerfake.Fake
	facts map[string]func() *worker.Facts // nil func or nil result = unreachable
	ro    rollout
}

func newRolloutRig(t *testing.T, names ...string) *rolloutRig {
	t.Helper()
	return newRolloutRigWith(t, nil, names...)
}

func newRolloutRigWith(t *testing.T, opts []Option, names ...string) *rolloutRig {
	t.Helper()
	n := newTwoNodes(t, append([]Option{withCfgVersion("v9.9.9")}, opts...)...)
	ctx := context.Background()
	r := &rolloutRig{n: n, fakes: map[string]*dockerfake.Fake{n.ctl.ID: n.ctlFake}, facts: map[string]func() *worker.Facts{}}
	// twoNodes already made w1; the rig replaces its fake so all share one shape.
	all := append([]string{"w1"}, names...)
	for i, id := range all {
		if id != "w1" {
			must(t, n.st.Nodes.Create(ctx, store.Node{
				ID: id, Name: id, Slug: id, Role: node.Worker, Tags: "[]", RangeCIDR: fmt.Sprintf("10.%d.0.0/16", 210+i),
				Status: node.StatusOnline, CreatedAt: time.Now(),
			}))
		}
		f := dockerfake.New()
		f.RunID = "helper-" + id
		r.fakes[id] = f
		r.facts[id] = func() *worker.Facts { return &worker.Facts{Version: "v9.8.0", Arch: "amd64"} }
	}
	docks := map[string]Docker{}
	for id, f := range r.fakes {
		docks[id] = f
	}
	r.ro = rollout{
		o:        n.orch,
		docker:   NewRouter(docks),
		image:    func(context.Context) (string, error) { return testImage, nil },
		hops:     func(context.Context) map[string]bool { return nil },
		allowOld: func(ctx context.Context) context.Context { return ctx },
		facts: func(_ context.Context, id string) (*worker.Facts, error) {
			if f := r.facts[id]; f != nil {
				if got := f(); got != nil {
					return got, nil
				}
			}
			return nil, errors.New("unreachable")
		},
		arch:     "amd64",
		interval: 2 * time.Millisecond,
		wait:     60 * time.Millisecond,
		exitWait: 20 * time.Millisecond,
		log:      io.Discard,
	}
	return r
}

func (r *rolloutRig) state(t *testing.T, id string) nodeUpgrade {
	t.Helper()
	return r.ro.o.upgradeOf(context.Background(), id)
}

func (r *rolloutRig) setting(key string) string {
	v, _, _ := r.n.orch.store.Settings.Get(context.Background(), key)
	return v
}

// The nodes others are reached through go last, then by name.
func TestRolloutOrder(t *testing.T) {
	t.Parallel()
	ns := []store.Node{{ID: "a", Name: "vm106"}, {ID: "b", Name: "h4"}, {ID: "c", Name: "ct110"}, {ID: "d", Name: "h3"}}
	got := rolloutOrder(ns, map[string]bool{"b": true})
	var names []string
	for _, n := range got {
		names = append(names, n.Name)
	}
	if want := []string{"ct110", "h3", "vm106", "h4"}; !slices.Equal(names, want) {
		t.Fatalf("order = %v, want %v", names, want)
	}
}

// An offline node is skipped with a reason; the rest still go.
func TestRolloutSkipsOffline(t *testing.T) {
	t.Parallel()
	r := newRolloutRig(t, "w2")
	ctx := context.Background()
	w1, err := r.n.st.Nodes.Get(ctx, "w1")
	must(t, err)
	w1.Status = node.StatusOffline
	must(t, r.n.st.Nodes.Update(ctx, w1))
	r.facts["w2"] = r.upgradeOnRun("w2")

	if err := r.ro.run(ctx); err != nil {
		t.Fatal(err)
	}
	if s := r.state(t, "w1"); s.State != stateSkipped || s.Error == "" {
		t.Fatalf("offline node = %+v, want skipped with a reason", s)
	}
	if s := r.state(t, "w2"); s.State != stateDone {
		t.Fatalf("w2 = %+v, want done", s)
	}
	if len(r.fakes["w1"].Specs) != 0 {
		t.Fatal("a helper ran on an offline node")
	}
}

// upgradeOnRun reports the old version until the helper ran on id, then the new one.
func (r *rolloutRig) upgradeOnRun(id string) func() *worker.Facts {
	return func() *worker.Facts {
		v := "v9.8.0"
		if len(r.fakes[id].Specs) > 0 {
			v = "9.9.9" // no v: the comparison ignores it
		}
		return &worker.Facts{Version: v, Arch: "amd64"}
	}
}

// A worker of another CPU type is refused with a reason naming both; the
// rollout goes on.
func TestRolloutRefusesOtherArch(t *testing.T) {
	t.Parallel()
	r := newRolloutRig(t, "w2")
	r.facts["w1"] = func() *worker.Facts { return &worker.Facts{Version: "v9.8.0", Arch: "arm64"} }
	r.facts["w2"] = r.upgradeOnRun("w2")
	if err := r.ro.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := r.state(t, "w1")
	if s.State != stateSkipped || s.Error != "w1 is arm64; the stackr image is amd64 only" {
		t.Fatalf("arm64 node = %+v", s)
	}
	if len(r.fakes["w1"].Specs) != 0 {
		t.Fatal("a helper ran on a node of the wrong arch")
	}
	if r.state(t, "w2").State != stateDone {
		t.Fatal("the rollout stopped at a refused node")
	}
}

// The helper is the contract's: privileged, host pid and network, / at /host,
// the swap command; it is removed once the node reports the new version, and
// the node is done. A node already current is left alone.
func TestRolloutRunsHelperAndCommits(t *testing.T) {
	t.Parallel()
	r := newRolloutRig(t, "w2")
	r.facts["w1"] = r.upgradeOnRun("w1")
	r.facts["w2"] = func() *worker.Facts { return &worker.Facts{Version: "v9.9.9", Arch: "amd64"} }
	r.fakes["w1"].Containers = []docker.Container{{ID: "stale", Name: hostHelperName, Labels: map[string]string{"stackr.role": "host-helper"}}}

	if err := r.ro.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	f := r.fakes["w1"]
	if len(f.Specs) != 1 {
		t.Fatalf("helper runs = %d, want 1", len(f.Specs))
	}
	s := f.Specs[0]
	if s.Name != "stackr-host-helper" || s.Image != testImage || !s.Privileged || !s.PidHost || !s.HostNetwork ||
		!slices.Equal(s.Volumes, []string{"/:/host"}) || s.Restart != "no" || s.Labels["stackr.role"] != "host-helper" ||
		!slices.Equal(s.Cmd, []string{"worker-swap", "--deadline", "150s"}) {
		t.Fatalf("helper spec = %+v", s)
	}
	names := callNames(f)
	if !slices.Contains(names, "Pull("+testImage+")") && !sawCall(f, "Pull") {
		t.Fatalf("no pull: %v", names)
	}
	if !sawCall(f, "Exec(helper-w1, /stackrd, worker-swap, --commit") {
		t.Fatalf("the helper was not told to commit: %v", names)
	}
	if !sawCall(f, "StopRemove(stale") || !sawCall(f, "StopRemove(helper-w1") {
		t.Fatalf("leftover or finished helper not removed: %v", names)
	}
	if got := r.state(t, "w1"); got.State != stateDone || got.Version != "v9.9.9" {
		t.Fatalf("w1 = %+v", got)
	}
	if got := r.state(t, "w2"); got.State != stateDone || len(r.fakes["w2"].Specs) != 0 {
		t.Fatalf("a current node was touched: %+v %v", got, r.fakes["w2"].Specs)
	}
	if r.setting(keyRolloutStopped) != "" {
		t.Fatal("a clean rollout stopped")
	}
}

// M1: removing the helper is not the commit. When the explicit commit
// cannot be delivered the node is reported as rolling back, and the helper is
// left to restore at its deadline.
func TestRolloutCommitFailureIsNotRemoval(t *testing.T) {
	t.Parallel()
	r := newRolloutRig(t)
	r.facts["w1"] = r.upgradeOnRun("w1")
	r.fakes["w1"].Err = map[string]error{"Exec": errors.New("exec refused")}
	if err := r.ro.run(context.Background()); err == nil {
		t.Fatal("an undelivered commit must stop the rollout")
	}
	if got := r.state(t, "w1"); got.State != stateFailed {
		t.Fatalf("w1 = %+v", got)
	}
	if sawCall(r.fakes["w1"], "StopRemove(helper-w1") {
		t.Fatalf("the helper was removed without a commit: %v", callNames(r.fakes["w1"]))
	}
}

// A node that never shows the new version is failed after the helper rolled
// it back; the rollout stops, later nodes stay waiting.
func TestRolloutStopsWhenTheVersionNeverShows(t *testing.T) {
	t.Parallel()
	r := newRolloutRig(t, "w2") // w1 sorts first, w2 after
	err := r.ro.run(context.Background())
	if err == nil {
		t.Fatal("want the failure")
	}
	if got := r.state(t, "w1"); got.State != stateFailed || got.Error == "" {
		t.Fatalf("w1 = %+v", got)
	}
	if got := r.state(t, "w2"); got.State != stateWaiting {
		t.Fatalf("w2 = %+v, want waiting", got)
	}
	if want := "w1 failed to update, rolled back"; r.setting(keyRolloutStopped) != want {
		t.Fatalf("stopped = %q, want %q", r.setting(keyRolloutStopped), want)
	}
	f := r.fakes["w1"]
	if !sawCall(f, "Wait(helper-w1") || !sawCall(f, "StopRemove(helper-w1") {
		t.Fatalf("the helper's exit was not awaited and the helper removed: %v", callNames(f))
	}
	if len(r.fakes["w2"].Specs) != 0 {
		t.Fatal("the rollout went on after a failure")
	}
}

// A pull that fails changes nothing on the node and stops the rollout too.
func TestRolloutPullFailure(t *testing.T) {
	t.Parallel()
	r := newRolloutRig(t)
	r.fakes["w1"].Err = map[string]error{"Pull": errors.New("registry down")}
	if err := r.ro.run(context.Background()); err == nil {
		t.Fatal("want the failure")
	}
	if got := r.state(t, "w1"); got.State != stateFailed || got.Error == "" {
		t.Fatalf("w1 = %+v", got)
	}
	if len(r.fakes["w1"].Specs) != 0 {
		t.Fatal("the helper ran without the image")
	}
	if r.setting(keyRolloutStopped) == "" {
		t.Fatal("rollout not stopped")
	}
}

// UpdateWorkers clears a stop, sets the target to the running version and
// queues the rollout; one already queued refuses a second.
func TestUpdateWorkers(t *testing.T) {
	t.Parallel()
	n := newTwoNodes(t, withCfgVersion("v9.9.9"))
	n.orch.upgrading.Store(true)
	ctx := context.Background()
	must(t, n.orch.store.Settings.Set(ctx, keyRolloutStopped, "w1 failed to update, rolled back"))
	j, err := n.orch.UpdateWorkers(ctx, adminP())
	must(t, err)
	if j.Kind != string(kindWorkerRollout) {
		t.Fatalf("job kind = %q", j.Kind)
	}
	if v, _, _ := n.orch.store.Settings.Get(ctx, keyRolloutStopped); v != "" {
		t.Fatalf("stop not cleared: %q", v)
	}
	if v, _, _ := n.orch.store.Settings.Get(ctx, keyRolloutTarget); v != "v9.9.9" {
		t.Fatalf("target = %q", v)
	}
	_, updateErr := n.orch.UpdateWorkers(ctx, adminP())
	_, enqueueErr := n.orch.enqueueRollout(ctx)
	for _, err := range []error{updateErr, enqueueErr} {
		var active *WorkerRolloutActiveError
		if !errors.As(err, &active) || active.JobID != j.ID {
			t.Fatalf("duplicate rollout error = %v, want rollout %s", err, j.ID)
		}
		if _, ok := errs.IsConflict(err); !ok {
			t.Fatalf("duplicate rollout lost its conflict type: %v", err)
		}
	}
}

// Only a server admin starts a rollout, whoever the HTTP layer let through.
func TestUpdateWorkersNeedsAdmin(t *testing.T) {
	t.Parallel()
	n := newTwoNodes(t, withCfgVersion("v9.9.9"))
	for _, by := range []*Principal{nil, {}} {
		if _, err := n.orch.UpdateWorkers(context.Background(), by); err == nil {
			t.Fatalf("UpdateWorkers(%v) was allowed", by)
		}
	}
	if n.orch.rolloutActive(context.Background()) {
		t.Fatal("a refused call queued a rollout")
	}
}

// M1: a double click and reconnecting workers racing enqueue one rollout.
func TestRolloutEnqueueIsAtomic(t *testing.T) {
	t.Parallel()
	n := newTwoNodes(t, withCfgVersion("v9.9.9"))
	ctx := context.Background()
	must(t, n.orch.setRolloutTarget(ctx, "v9.9.9"))
	n.orch.upgrading.Store(true) // the runner holds: the job stays queued, not done before a slow goroutine checks
	t.Cleanup(func() { n.orch.upgrading.Store(false) })
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				_, _ = n.orch.UpdateWorkers(ctx, adminP())
			} else {
				n.orch.rolloutAfterBoot(ctx)
			}
		}()
	}
	wg.Wait()
	js, err := n.orch.store.Jobs.ListByState(ctx)
	must(t, err)
	got := 0
	for _, j := range js {
		if j.Kind == string(kindWorkerRollout) {
			got++
		}
	}
	if got != 1 {
		t.Fatalf("rollout jobs = %d, want 1", got)
	}
}

// Boot queues the rollout only when the admin's target is this build and the
// rollout is not stopped.
func TestRolloutAfterBoot(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, target, stopped string
		want                  bool
	}{
		{"target is this build", "v9.9.9", "", true},
		{"target without the v", "9.9.9", "", true},
		{"another target", "v9.8.0", "", false},
		{"no target", "", "", false},
		{"stopped", "v9.9.9", "w1 failed to update, rolled back", false},
	} {
		n := newTwoNodes(t, withCfgVersion("v9.9.9"))
		ctx := context.Background()
		if c.target != "" {
			must(t, n.orch.store.Settings.Set(ctx, keyRolloutTarget, c.target))
		}
		if c.stopped != "" {
			must(t, n.orch.store.Settings.Set(ctx, keyRolloutStopped, c.stopped))
		}
		n.orch.rolloutAfterBoot(ctx)
		if got := n.orch.rolloutActive(ctx); got != c.want {
			t.Errorf("%s: queued = %v, want %v", c.name, got, c.want)
		}
	}
}

// A node coming back online behind the target is picked up; one that is
// current is not.
func TestWorkerBack(t *testing.T) {
	t.Parallel()
	n := newTwoNodes(t, withCfgVersion("v9.9.9"))
	ctx := context.Background()
	must(t, n.orch.store.Settings.Set(ctx, keyRolloutTarget, "v9.9.9"))
	w, err := n.st.Nodes.Get(ctx, "w1")
	must(t, err)

	if !n.orch.workerBehind(w, &worker.Facts{Version: "v9.8.0"}) || !n.orch.workerBehind(w, &worker.Facts{}) {
		t.Fatal("a different or empty version is behind")
	}
	if n.orch.workerBehind(w, &worker.Facts{Version: "9.9.9"}) || n.orch.workerBehind(w, nil) {
		t.Fatal("a current or unknown worker is not behind")
	}
	n.orch.workerBack(ctx, w, &worker.Facts{Version: "v9.9.9"})
	if n.orch.rolloutActive(ctx) {
		t.Fatal("a current worker queued a rollout")
	}
	n.orch.workerBack(ctx, w, &worker.Facts{Version: "v9.8.0"})
	if !n.orch.rolloutActive(ctx) {
		t.Fatal("a worker behind did not queue a rollout")
	}
}

// panel_prev_version follows panel_version across boots; booting the same
// build twice changes nothing.
func TestRecordPanelVersion(t *testing.T) {
	t.Parallel()
	n := newTwoNodes(t)
	ctx := context.Background()
	get := func(k string) string { v, _, _ := n.orch.store.Settings.Get(ctx, k); return v }
	boot := func(v string) { // recordPanelVersion reads only the build and the store: one throwaway per boot
		must(t, (&Orchestrator{store: n.orch.store, cfg: Config{Version: v}}).recordPanelVersion(ctx))
	}

	boot("v0.5.0")
	if get(keyPanelVersion) != "v0.5.0" || get(keyPanelPrevVersion) != "" {
		t.Fatalf("first boot: %q / %q", get(keyPanelVersion), get(keyPanelPrevVersion))
	}
	boot("v0.5.0")
	if get(keyPanelPrevVersion) != "" {
		t.Fatalf("the same build moved prev: %q", get(keyPanelPrevVersion))
	}
	boot("v0.6.0")
	if get(keyPanelVersion) != "v0.6.0" || get(keyPanelPrevVersion) != "v0.5.0" {
		t.Fatalf("upgrade: %q / %q", get(keyPanelVersion), get(keyPanelPrevVersion))
	}
	boot("v0.6.0")
	if get(keyPanelPrevVersion) != "v0.5.0" {
		t.Fatalf("a restart lost prev: %q", get(keyPanelPrevVersion))
	}
}

// With STACKR_FAKE_HOST the rollout does nothing and says so.
func TestRolloutFakeHostIsANoOp(t *testing.T) {
	t.Parallel()
	n := newTwoNodes(t, withSetup(func(o *Orchestrator) { o.cfg.FakeHost = "/tmp/fake" }))
	var log bytes.Buffer
	if err := n.orch.runWorkerRollout(context.Background(), &jobs.Run{Log: &log}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "fake workers are not upgraded") {
		t.Fatalf("log = %q", log.String())
	}
}

// The Update tab's view: every worker with its stored state and whether it
// is behind.
func TestWorkerRolloutView(t *testing.T) {
	t.Parallel()
	r := newRolloutRig(t)
	ctx := context.Background()
	o := r.n.orch
	must(t, o.store.Settings.Set(ctx, keyRolloutTarget, "v9.9.9"))
	must(t, o.store.Settings.Set(ctx, keyRolloutStopped, "w1 failed to update, rolled back"))
	o.setUpgrade(ctx, "w1", nodeUpgrade{Version: "v9.9.9", State: stateFailed, Error: "x", At: time.Now()})

	v, err := o.WorkerRollout(ctx)
	must(t, err)
	if v.Target != "v9.9.9" || v.Stopped == "" || len(v.Nodes) != 1 || v.Nodes[0].Name != "w1" || v.Nodes[0].State != stateFailed {
		t.Fatalf("view = %+v", v)
	}
}

// A worker done for an older build reads behind once the panel moves on.
func TestWorkerRolloutViewDoneThenBehind(t *testing.T) {
	t.Parallel()
	r := newRolloutRig(t)
	ctx := context.Background()
	o := r.n.orch
	o.setUpgrade(ctx, "w1", nodeUpgrade{Version: "v9.8.0", State: stateDone, At: time.Now()})
	o.mesh.Report(ctx, "w1", worker.Facts{Version: "v9.8.0"})
	v, err := o.WorkerRollout(ctx)
	must(t, err)
	if g := v.Nodes[0]; g.State != "" || !g.Behind {
		t.Fatalf("row = %+v", g)
	}
	must(t, o.store.Nodes.Create(ctx, store.Node{
		ID: "off", Name: "off", Slug: "off", Role: node.Worker, Tags: "[]", RangeCIDR: "10.230.0.0/16",
		Status: node.StatusOffline, CreatedAt: time.Now(),
	}))
	o.setUpgrade(ctx, "off", nodeUpgrade{Version: "v9.8.0", State: stateDone, At: time.Now()})
	v, err = o.WorkerRollout(ctx)
	must(t, err)
	for _, g := range v.Nodes {
		if g.Name == "off" && (g.State != "" || !g.Behind) {
			t.Fatalf("offline row = %+v", g)
		}
	}
	o.mesh.Report(ctx, "w1", worker.Facts{Version: "v9.9.9"})
	o.setUpgrade(ctx, "w1", nodeUpgrade{Version: "v9.9.9", State: stateDone, At: time.Now()})
	v, _ = o.WorkerRollout(ctx)
	if g := v.Nodes[len(v.Nodes)-1]; g.Name != "w1" || g.State != stateDone || g.Behind {
		t.Fatalf("row = %+v", g)
	}
	// done on a direct ask, mesh copy still the old build: not behind
	o.mesh.Report(ctx, "w1", worker.Facts{Version: "v9.8.0"})
	v, _ = o.WorkerRollout(ctx)
	if g := v.Nodes[len(v.Nodes)-1]; g.State != stateDone || g.Behind || g.Current != "v9.9.9" {
		t.Fatalf("stale facts row = %+v", g)
	}
}

// A stop leaves the nodes after the failed one waiting, but no job runs, so
// the view is not running (the tab offers Retry); a queued rollout is.
func TestWorkerRolloutRunning(t *testing.T) {
	t.Parallel()
	r := newRolloutRig(t)
	ctx := context.Background()
	o := r.n.orch
	must(t, o.store.Settings.Set(ctx, keyRolloutStopped, "w1 failed to update, rolled back"))
	o.setUpgrade(ctx, "w1", nodeUpgrade{Version: "v9.9.9", State: stateWaiting, At: time.Now()})
	if v, _ := o.WorkerRollout(ctx); v.Running {
		t.Fatalf("stopped rollout reads running: %+v", v)
	}
	_, err := o.UpdateWorkers(ctx, adminP())
	must(t, err)
	if v, _ := o.WorkerRollout(ctx); !v.Running {
		t.Fatalf("queued rollout reads idle: %+v", v)
	}
}

// Pending is the boot window only: a wanted rollout before the publish waits
// on the panel's own rollout, whether or not a worker has reported yet (the
// boot rolls them all), and the publish or a stop ends the window.
func TestWorkerRolloutPending(t *testing.T) {
	t.Parallel()
	r := newRolloutRigWith(t, []Option{withUnpublished()}) // a boot mid-publish
	ctx := context.Background()
	o := r.n.orch
	if v, _ := o.WorkerRollout(ctx); v.Pending {
		t.Fatalf("no rollout target reads pending: %+v", v)
	}
	must(t, o.store.Settings.Set(ctx, keyRolloutTarget, "v9.9.9"))
	if v, _ := o.WorkerRollout(ctx); !v.Pending {
		t.Fatalf("wanted rollout before the publish, no facts yet, reads not pending: %+v", v)
	}
	must(t, o.store.Settings.Set(ctx, keyRolloutStopped, "x"))
	if v, _ := o.WorkerRollout(ctx); v.Pending {
		t.Fatalf("stopped rollout reads pending: %+v", v)
	}
	must(t, o.store.Settings.Delete(ctx, keyRolloutStopped))
	o.markStackrPublished()
	if v, _ := o.WorkerRollout(ctx); v.Pending {
		t.Fatalf("pending after the publish: %+v", v)
	}
}

// upgrader is the panel upgrade helper container in state.
func upgrader(state string) docker.Container {
	return docker.Container{ID: "u", State: state, Labels: map[string]string{"stackr.role": "upgrader"}}
}

// watchFast makes watchUpgrader's waits short: the fake's Wait returns
// after a millisecond, as a real one returns when the helper exits.
func watchFast(t *testing.T, n *twoNodes) {
	t.Helper()
	n.ctlFake.WaitFor = time.Millisecond
	old := upgradeRetry
	upgradeRetry = time.Millisecond
	t.Cleanup(func() { upgradeRetry = old })
}

// released waits for the upgrade hold to end.
func released(t *testing.T, n *twoNodes) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); n.orch.UpgradeHeld(); {
		if time.Now().After(deadline) {
			t.Fatal("the hold never ended")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// UpgradeUnderway: a queued or running upgrade job, or a running upgrade
// helper; a helper that exited is over. The helper is looked up once at
// boot, then waited on: no Docker call per ask.
func TestUpgradeUnderway(t *testing.T) {
	n := newTwoNodes(t, withSetup(func(o *Orchestrator) { o.upgrade.Version = "v1.0.0" }))
	watchFast(t, n)
	ctx := context.Background()
	if n.orch.UpgradeUnderway(ctx) {
		t.Fatal("underway with nothing done")
	}
	n.ctlFake.Edit(func() { n.ctlFake.Containers = []docker.Container{upgrader("running")} })
	if n.orch.UpgradeUnderway(ctx) {
		t.Fatal("a helper started behind this panel's back held it before a boot")
	}
	n.orch.bootUpgradeHold(ctx)
	if !n.orch.UpgradeUnderway(ctx) {
		t.Fatal("not underway while the helper runs")
	}
	n.ctlFake.Edit(func() { n.ctlFake.Containers = []docker.Container{upgrader("exited")} })
	released(t, n)
	if n.orch.UpgradeUnderway(ctx) {
		t.Fatal("underway after the helper exited")
	}
	// a Docker error at boot holds, and the hold ends once Docker answers
	n.ctlFake.Edit(func() { n.ctlFake.Err = map[string]error{"List": errors.New("daemon down")} })
	n.orch.bootUpgradeHold(ctx)
	if !n.orch.UpgradeHeld() {
		t.Fatal("a Docker error at boot did not hold")
	}
	n.ctlFake.Edit(func() { n.ctlFake.Err = nil })
	released(t, n)
	must(t, n.st.Jobs.Create(ctx, store.Job{
		ID: uuid.NewString(), Kind: string(kindUpgrade), State: job.Running, Payload: "{}", CreatedAt: time.Now(),
	}))
	if !n.orch.UpgradeUnderway(ctx) {
		t.Fatal("not underway with an upgrade job running")
	}
	// A second upgrade is refused, not queued to supersede the first.
	if _, err := n.orch.Upgrade(ctx, "v1.0.1"); !isConflictErr(err) {
		t.Fatalf("second upgrade: %v, want a conflict", err)
	}
}

// The upgrade row still running at the new panel's boot landed when its
// tag is the running build; any other ends as a restart.
func TestUpgradeLanded(t *testing.T) {
	t.Parallel()
	n := newTwoNodes(t, withCfgVersion("v1.2.0"))
	for kind, payload := range map[jobs.Kind]string{kindUpgrade: `{"tag":"v1.1.0"}`, kindOrphans: `{"tag":"v1.2.0"}`} {
		if n.orch.upgradeLanded(store.Job{Kind: string(kind), Payload: payload}) {
			t.Errorf("%s %s landed", kind, payload)
		}
	}
	if !n.orch.upgradeLanded(store.Job{Kind: string(kindUpgrade), Payload: `{"tag":"v1.2.0"}`}) {
		t.Error("the upgrade to the running build did not land")
	}
}

// The queue starts nothing while the upgrade helper runs: the old panel
// right after the launch, the new one through its trial. The helper's exit
// releases it, whether it passed (the new panel stays) or rolled back (the
// old panel is back); a panel with no helper running is never held.
func TestUpgradeHoldsQueue(t *testing.T) {
	n := newTwoNodes(t)
	ctx := context.Background()
	state := func(id string) string {
		j, err := n.st.Jobs.Get(ctx, id)
		must(t, err)
		return j.State
	}
	started := func(id string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); state(id) == job.Queued; {
			if time.Now().After(deadline) {
				t.Fatal("the job never started")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	watchFast(t, n)
	for _, end := range []string{"passed", "rolled back"} {
		n.ctlFake.Edit(func() { n.ctlFake.Containers = []docker.Container{upgrader("running")} })
		n.orch.bootUpgradeHold(ctx) // the new panel on trial, or the old one back
		j, err := n.orch.enqueue(ctx, kindOrphans, nil, "orphans")
		must(t, err)
		time.Sleep(300 * time.Millisecond) // the enqueue pokes the runner
		if got := state(j.ID); got != job.Queued {
			t.Fatalf("%s: job %s while the helper runs, want queued", end, got)
		}
		// Either way the helper exits; its code is only for its logs.
		n.ctlFake.Edit(func() { n.ctlFake.Containers = []docker.Container{upgrader("exited")} })
		started(j.ID)
	}
	n.ctlFake.Edit(func() { n.ctlFake.Containers = nil }) // a restart with no upgrade
	j, err := n.orch.enqueue(ctx, kindOrphans, nil, "orphans")
	must(t, err)
	started(j.ID)
}

// The jobs lists say why a queued job waits and mark a rebuild; the Update
// tab counts what the queued upgrade waits for.
func TestJobsWaitsAndLine(t *testing.T) {
	t.Parallel()
	n := newTwoNodes(t)
	ctx := context.Background()
	n.orch.upgrading.Store(true) // holds the runner: these rows stay put
	at := time.Now().Add(-time.Minute)
	row := func(kind, state, payload string, lock ...string) string {
		id := uuid.NewString()
		must(t, n.st.Jobs.Create(ctx, store.Job{
			ID: id, Kind: kind, State: state, LockSet: lock, Payload: payload, CreatedAt: at,
		}))
		at = at.Add(time.Second)
		return id
	}
	rebuild := row(string(kindDeploy), job.Running, `{"tile_id":"t1","rebuild":true}`, "t1")
	up := row(string(kindUpgrade), job.Queued, "{}", job.All)
	after := row(string(kindDeploy), job.Queued, `{"tile_id":"t9"}`, "t9")

	js, err := n.orch.Jobs(ctx, 0)
	must(t, err)
	got := map[string]Job{}
	for _, j := range js {
		got[j.ID] = j
	}
	if j := got[rebuild]; j.Line != "rebuild" || j.Waits != "" {
		t.Errorf("rebuild: line %q waits %q", j.Line, j.Waits)
	}
	if j := got[up]; j.Waits != "Waits for the panel upgrade" || j.Line != "" { // held: every kind says so
		t.Errorf("upgrade: line %q waits %q", j.Line, j.Waits)
	}
	if j := got[after]; j.Waits != "Waits for the panel upgrade" || j.Line != "" {
		t.Errorf("after: line %q waits %q", j.Line, j.Waits)
	}
	if w, err := n.orch.UpgradeWaits(ctx); err != nil || w != "Update waits for 1 running job" {
		t.Errorf("UpgradeWaits = %q, %v", w, err)
	}
	if j, err := n.orch.GetJob(ctx, after); err != nil || j.Waits == "" {
		t.Errorf("GetJob waits %q, %v", j.Waits, err)
	}
}

// Before the boot publish (which runs after the boot's Docker log cap) no
// rollout is queued, by the boot or by a worker reconnecting; after it, it is.
func TestRolloutWaitsForTheBootPublish(t *testing.T) {
	t.Parallel()
	n := newTwoNodes(t, withUnpublished(), withCfgVersion("v9.9.9")) // a boot mid-publish
	ctx := context.Background()
	must(t, n.orch.store.Settings.Set(ctx, keyRolloutTarget, "v9.9.9"))
	w, err := n.st.Nodes.Get(ctx, "w1")
	must(t, err)

	n.orch.rolloutAfterBoot(ctx)
	n.orch.workerBack(ctx, w, &worker.Facts{Version: "v9.8.0"})
	if n.orch.rolloutActive(ctx) {
		t.Fatal("a rollout was queued before the boot publish")
	}
	n.orch.markStackrPublished()
	n.orch.rolloutAfterBoot(ctx)
	if !n.orch.rolloutActive(ctx) {
		t.Fatal("no rollout after the boot publish")
	}
}

// A run cancelled mid-node (the panel going down with its Docker) records no
// failure and no stop, so the next boot queues it again.
func TestRolloutCancelledIsNotAStop(t *testing.T) {
	t.Parallel()
	r := newRolloutRig(t)
	must(t, r.n.orch.store.Settings.Set(context.Background(), keyRolloutTarget, "v9.9.9"))
	var log bytes.Buffer
	r.ro.log = &log
	ctx, cancel := context.WithCancel(context.Background())
	r.ro.image = func(ctx context.Context) (string, error) { cancel(); return "", ctx.Err() }
	if err := r.ro.run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the cancellation", err)
	}
	if strings.Contains(log.String(), stateFailed) || r.setting(keyRolloutStopped) != "" {
		t.Fatalf("a cancelled run was recorded as a failure: %q", log.String())
	}
	if !r.n.orch.rolloutWanted(context.Background()) {
		t.Fatal("the rollout is no longer wanted after a cancel")
	}
}

// A node already on the target with a swap helper still running (a panel
// restart cut the last run short) gets that helper committed, not left to
// roll it back at its deadline.
func TestRolloutCommitsALeftoverHelper(t *testing.T) {
	t.Parallel()
	r := newRolloutRig(t)
	r.facts["w1"] = func() *worker.Facts { return &worker.Facts{Version: "v9.9.9", Arch: "amd64"} }
	f := r.fakes["w1"]
	f.Containers = []docker.Container{
		{ID: "left", Name: hostHelperName, State: "running", Labels: map[string]string{"stackr.role": "host-helper"}},
		{ID: "gone", State: "exited", Labels: map[string]string{"stackr.role": "host-helper"}},
	}
	if err := r.ro.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !sawCall(f, "Exec(left, /stackrd, worker-swap, --commit") || !sawCall(f, "StopRemove(left") {
		t.Fatalf("the leftover helper was not committed and removed: %v", callNames(f))
	}
	if sawCall(f, "Exec(gone") || len(f.Specs) != 0 {
		t.Fatalf("an exited helper was told to commit, or a new swap ran: %v", callNames(f))
	}
	if got := r.state(t, "w1"); got.State != stateDone {
		t.Fatalf("w1 = %+v", got)
	}
}

// The boot's Docker log cap waits for the upgrade helper, runs the host
// helper from the panel's own image and waits for it, once per build.
func TestControllerLogCap(t *testing.T) {
	n := newTwoNodes(t, withSetup(func(o *Orchestrator) {
		o.cfg.Version = "v9.9.9"
		o.cfg.PanelSpec = func(image string) ContainerSpec { return ContainerSpec{Image: image} }
	}))
	ctx := context.Background()
	f := n.ctlFake
	f.RunID = "cap"
	panel := docker.Container{ID: "p", State: "running", Image: "ghcr.io/fyrmforge/stackr:9.9.9", Labels: map[string]string{"stackr.role": "panel"}}
	upgrader := docker.Container{ID: "u", State: "running", Labels: map[string]string{"stackr.role": "upgrader"}}
	oldWait, oldPoll := logCapWait, logCapPoll
	logCapWait, logCapPoll = 20*time.Millisecond, time.Millisecond
	t.Cleanup(func() { logCapWait, logCapPoll = oldWait, oldPoll })

	// The swap is still running: no cap now, and the build is not recorded.
	f.Containers = []docker.Container{panel, upgrader}
	n.orch.upgrading.Store(true) // the hold the boot set for it
	n.orch.controllerLogCap(ctx)
	if len(f.Specs) != 0 {
		t.Fatal("the cap ran while the upgrade helper still ran")
	}
	if v, _, _ := n.orch.store.Settings.Get(ctx, keyLogCapVersion); v != "" {
		t.Fatalf("build recorded without a run: %q", v)
	}

	upgrader.State = "exited"
	f.Containers = []docker.Container{panel, upgrader}
	n.orch.upgrading.Store(false)
	n.orch.controllerLogCap(ctx)
	if len(f.Specs) != 2 {
		t.Fatalf("helper runs = %d, want 2", len(f.Specs))
	}
	if s := f.Specs[0]; s.Image != panel.Image || !slices.Equal(s.Cmd, []string{"host-run", "firewall-unit", filepath.Join(n.orch.cfg.DataDir, "keys", worker.StateFile)}) || !s.Privileged {
		t.Fatalf("firewall helper spec = %+v", s)
	}
	if s := f.Specs[1]; s.Image != panel.Image || !slices.Equal(s.Cmd, []string{"host-run", "docker-logcap"}) || !s.Privileged {
		t.Fatalf("helper spec = %+v", s)
	}
	if !sawCall(f, "Wait(cap") || !sawCall(f, "StopRemove(cap") {
		t.Fatalf("the helper was not waited for and removed: %v", callNames(f))
	}
	n.orch.controllerLogCap(ctx) // the boot after Docker's restart
	if len(f.Specs) != 2 {
		t.Fatal("the cap ran twice for one build")
	}
}

// The boot after an Update removes the helper that swapped it in, once it
// exited 0; a failed one stays for its logs.
func TestClearUpgrader(t *testing.T) {
	n := newTwoNodes(t)
	f := n.ctlFake
	oldWait, oldPoll := logCapWait, logCapPoll
	logCapWait, logCapPoll = 20*time.Millisecond, time.Millisecond
	t.Cleanup(func() { logCapWait, logCapPoll = oldWait, oldPoll })
	up := map[string]string{"stackr.role": "upgrader"}

	f.Containers = []docker.Container{{ID: "busy", State: "running", Labels: up}}
	n.orch.upgrading.Store(true)
	n.orch.clearUpgrader(context.Background())
	if sawCall(f, "StopRemove(") {
		t.Fatal("a running helper was removed")
	}

	n.orch.upgrading.Store(false)
	f.Containers = []docker.Container{{ID: "ok", State: "exited", Labels: up}, {ID: "bad", State: "exited", Labels: up}}
	f.Details = map[string]docker.Detail{"ok": {State: "exited"}, "bad": {State: "exited", ExitCode: 1}}
	n.orch.clearUpgrader(context.Background())
	if !sawCall(f, "StopRemove(ok") || sawCall(f, "StopRemove(bad") {
		t.Fatalf("removed: %v", callNames(f))
	}
}

// A boot publish that gives up on the stackr image stops a wanted rollout
// with the reason, and leaves an unwanted or already stopped one alone.
func TestRolloutBlockedByThePublish(t *testing.T) {
	t.Parallel()
	n := newTwoNodes(t, withCfgVersion("v9.9.9"))
	ctx := context.Background()
	stopped := func() string { v, _, _ := n.orch.store.Settings.Get(ctx, keyRolloutStopped); return v }

	n.orch.rolloutBlocked(ctx, errors.New("push refused"))
	if s := stopped(); s != "" {
		t.Fatalf("no rollout wanted, yet stopped: %q", s)
	}
	must(t, n.orch.store.Settings.Set(ctx, keyRolloutTarget, "v9.9.9"))
	n.orch.rolloutBlocked(ctx, errors.Join(errors.New("stackr image: push refused"), errors.New("alpine:3: timeout")))
	if s := stopped(); !strings.Contains(s, "could not be published") || !strings.Contains(s, "push refused; alpine:3: timeout") {
		t.Fatalf("stop = %q", s)
	}
	n.orch.rolloutBlocked(ctx, errors.New("later"))
	if s := stopped(); strings.Contains(s, "later") {
		t.Fatalf("an existing stop was overwritten: %q", s)
	}
}

func TestWorkerRolloutEventsDistinguishDurablePause(t *testing.T) {
	t.Parallel()
	n := newTwoNodes(t)
	ctx := context.Background()
	n.orch.upgrading.Store(true)
	rollout, err := n.orch.UpdateWorkers(ctx, adminP())
	must(t, err)
	assertWait := func(id, want string) {
		t.Helper()
		j, log, err := n.orch.PollJobEvents(ctx, id, 0)
		if err != nil || j.State != job.Queued || j.Waits != want || log.Next != 0 || log.End {
			t.Fatalf("event job %q: state=%q waits=%q next=%d end=%t err=%v", id, j.State, j.Waits, log.Next, log.End, err)
		}
	}
	held, err := n.orch.GetJob(ctx, rollout.ID)
	must(t, err)
	if held.Waits == "" {
		t.Fatal("job view did not report the ordinary upgrade hold")
	}
	assertWait(rollout.ID, "")
	movePause := store.JobPause{
		Resource: job.ClaimSet(job.Node("w1"))[0], OperationID: "old-move",
		Phase: "restore", Reason: "The target restore could not be verified",
	}
	must(t, n.st.JobPauses.Acquire(ctx, []store.JobPause{movePause}))
	assertWait(rollout.ID, movePause.Reason)
	other, err := n.orch.enqueue(ctx, kindImageWatch, struct{}{}, job.All)
	must(t, err)
	assertWait(other.ID, "")
}
