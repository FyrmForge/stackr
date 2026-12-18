package move

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
)

type nodes struct{ src, dst *dockerfake.Fake }

// ensuring is the fake as the router's nodeDocker: EnsureVolume is the leaf's
// ensure, which on a node with no disk is a plain create.
type ensuring struct{ *dockerfake.Fake }

func (e ensuring) EnsureVolume(ctx context.Context, name string, labels map[string]string) error {
	return e.CreateVolume(ctx, name, "local", nil, labels)
}

func (e ensuring) Kept(ctx context.Context, name string) (bool, error) {
	found, _, err := e.VolumeDevice(ctx, name)
	return found, err
}

func (n nodes) Docker(id string) (Docker, error) {
	switch id {
	case "a":
		return ensuring{n.src}, nil
	case "b":
		return ensuring{n.dst}, nil
	}
	return nil, errors.New("no such node " + id)
}

func (n nodes) Addr(_ context.Context, id string) (string, error) {
	return map[string]string{"a": "10.1.0.1", "b": "10.1.0.2"}[id], nil
}

// env records what the flow asked of the env, in order.
type env struct {
	mu   sync.Mutex
	log  []string
	vols []store.Volume
	err  map[string]error
	// guard runs inside Stop: the copy must not have begun.
	guard func()
	// wrote is what Wrote answers: a volume-holding container ran on the target.
	wrote bool
	asked int
}

func (e *env) rec(s string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.log = append(e.log, s)
	return e.err[s]
}

func (e *env) Volumes(context.Context, string) ([]store.Volume, error) { return e.vols, nil }
func (e *env) Stop(_ context.Context, _ string) error {
	if e.guard != nil {
		e.guard()
	}
	return e.rec("stop")
}
func (e *env) Start(_ context.Context, _, node string) error  { return e.rec("start " + node) }
func (e *env) Remove(_ context.Context, _, node string) error { return e.rec("remove " + node) }
func (e *env) Wrote(context.Context, string, string) (bool, time.Time, error) {
	e.asked++
	return e.wrote, time.Time{}, nil
}

type rig struct {
	f        *Flow
	src, dst *dockerfake.Fake
	env      *env
	moves    store.MoveStore
}

func newRig(t *testing.T) *rig {
	t.Helper()
	st := storetest.Store(t)
	now := time.Now()
	for _, q := range []string{
		`INSERT INTO orgs VALUES ('o1','Acme','acme','','','{}',NULL,'',?,'','','','',0,NULL,'')`,
		`INSERT INTO stacks VALUES ('s1','o1','Shop','shop','','{}','','','','',?,NULL)`,
		`INSERT INTO environments VALUES ('e1','s1','Dev','dev','static',NULL,'{}','',0,'net',NULL,'branch','main',1,?,1,'','','',NULL)`,
	} {
		if _, err := st.DB().Exec(q, now); err != nil {
			t.Fatal(err)
		}
	}
	src, dst := dockerfake.New(), dockerfake.New()
	src.RunID = "helper"
	dst.RunID = "helper"
	src.TarOut = []byte("tar bytes")
	src.Volumes = []docker.VolumeInfo{{Name: "stackr-vol-v1"}} // the data exists on the source
	e := &env{vols: []store.Volume{{ID: "v1", Slug: "data", Name: "stackr-vol-v1"}}}
	m := store.NewMoves(st.DB(), nil)
	return &rig{&Flow{Moves: m, Nodes: nodes{src, dst}, Env: e}, src, dst, e, m}
}

func (r *rig) begin(t *testing.T, live bool) store.EnvMove {
	t.Helper()
	m, err := r.f.Begin(context.Background(), Request{EnvID: "e1", From: "a", To: "b", Live: live})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func methods(f *dockerfake.Fake) []string {
	var out []string
	for _, c := range f.Calls() {
		out = append(out, c.Method)
	}
	return out
}

func TestColdMove(t *testing.T) {
	r := newRig(t)
	r.env.guard = func() {
		if slices.Contains(methods(r.src), "TarVolume") {
			t.Error("copied before the env was stopped")
		}
	}
	m := r.begin(t, false)
	got, err := r.f.Run(context.Background(), m.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.Phase != Done || got.FinishedAt == nil || got.Bytes != int64(len("tar bytes")) {
		t.Fatalf("move = %+v", got)
	}
	if want := []string{"stop", "start b", "remove a"}; !slices.Equal(r.env.log, want) {
		t.Fatalf("env calls = %v, want %v", r.env.log, want)
	}
	if !bytes.Equal(r.dst.Untarred, r.src.TarOut) {
		t.Fatalf("target got %q", r.dst.Untarred)
	}
	if len(r.dst.Created) != 1 || r.dst.Created[0].Name != "stackr-vol-v1" {
		t.Fatalf("target volumes = %+v", r.dst.Created)
	}
	if slices.Contains(methods(r.src), "RemoveVolume") {
		t.Fatal("old volume must be kept")
	}
	saved, _ := r.moves.Get(context.Background(), m.ID)
	if saved.Phase != Done {
		t.Fatalf("saved phase %s", saved.Phase)
	}
}

func TestColdCopyFailureRollsBack(t *testing.T) {
	r := newRig(t)
	r.src.Err = map[string]error{"TarVolume": errors.New("disk gone")}
	m := r.begin(t, false)
	got, err := r.f.Run(context.Background(), m.ID, nil)
	if err == nil || !strings.Contains(err.Error(), "disk gone") {
		t.Fatalf("err = %v", err)
	}
	if got.Phase != RolledBack || got.Error == "" {
		t.Fatalf("move = %+v", got)
	}
	if want := []string{"stop", "remove b", "start a"}; !slices.Equal(r.env.log, want) {
		t.Fatalf("env calls = %v, want %v", r.env.log, want)
	}
}

func TestPrepareFailureLeavesEnvAlone(t *testing.T) {
	r := newRig(t)
	r.dst.Err = map[string]error{"EnsureTool": errors.New("target down")}
	m := r.begin(t, false)
	got, err := r.f.Run(context.Background(), m.ID, nil)
	if err == nil || got.Phase != RolledBack {
		t.Fatalf("move = %+v err = %v", got, err)
	}
	if len(r.env.log) != 0 {
		t.Fatalf("env touched: %v", r.env.log)
	}
}

func TestResumeFromRecordedPhase(t *testing.T) {
	r := newRig(t)
	m := r.begin(t, false)
	m.Phase = Copying // crashed after the stop
	if err := r.moves.Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	un, _ := r.f.Unfinished(context.Background())
	if len(un) != 1 {
		t.Fatalf("unfinished = %v", un)
	}
	got, err := r.f.Run(context.Background(), m.ID, nil)
	if err != nil || got.Phase != Done {
		t.Fatalf("move = %+v err = %v", got, err)
	}
	if want := []string{"stop", "start b", "remove a"}; !slices.Equal(r.env.log, want) { // a resume at the copy stops the env again first
		t.Fatalf("env calls = %v, want %v", r.env.log, want)
	}
	if un, _ = r.f.Unfinished(context.Background()); len(un) != 0 {
		t.Fatalf("unfinished after = %v", un)
	}
}

func TestStartFailureRemovesTargetAndRestartsSource(t *testing.T) {
	r := newRig(t)
	r.env.err = map[string]error{"start b": errors.New("no room")}
	m := r.begin(t, false)
	got, _ := r.f.Run(context.Background(), m.ID, nil)
	if got.Phase != RolledBack {
		t.Fatalf("move = %+v", got)
	}
	if want := []string{"stop", "start b", "remove b", "start a"}; !slices.Equal(r.env.log, want) {
		t.Fatalf("env calls = %v, want %v", r.env.log, want)
	}
}

// A rollback whose start of the old side fails (or half runs) must put the
// row back at a phase that copies again: the old side may have run and taken
// writes, so a resume at starting would start the target from older data.
func TestRollbackWithFailedOldStartCopiesAgain(t *testing.T) {
	for _, live := range []bool{false, true} {
		r := newRig(t)
		r.env.err = map[string]error{"start b": errors.New("no room"), "start a": errors.New("second tile")}
		m := r.begin(t, live)
		got, err := r.f.Run(context.Background(), m.ID, nil)
		if err == nil {
			t.Fatal("run succeeded")
		}
		want := Copying
		if live {
			want = Final
		}
		if row, _ := r.moves.Get(context.Background(), m.ID); row.Phase != want || got.Phase != want {
			t.Fatalf("live=%t phase = %q / %q, want %q", live, row.Phase, got.Phase, want)
		}
		r.env.err = nil
		r.env.log = nil
		got, err = r.f.Run(context.Background(), m.ID, nil)
		if err != nil || got.Phase != Done {
			t.Fatalf("live=%t rerun = %+v err = %v", live, got, err)
		}
		if want := []string{"stop", "start b", "remove a"}; !slices.Equal(r.env.log, want) {
			t.Fatalf("live=%t rerun env calls = %v, want %v (stop again, then copy)", live, r.env.log, want)
		}
		if c := 0; !live {
			for _, call := range r.dst.Calls() {
				if call.Method == "UntarVolume" {
					c++
				}
			}
			if c != 2 {
				t.Fatalf("untar calls = %d, want 2 (a full copy again)", c)
			}
		}
	}
}

func TestCleaningFailureIsRetried(t *testing.T) {
	r := newRig(t)
	r.env.err = map[string]error{"remove a": errors.New("busy")}
	m := r.begin(t, false)
	got, err := r.f.Run(context.Background(), m.ID, nil)
	if err == nil || got.Phase != Cleaning || got.Error == "" {
		t.Fatalf("move = %+v err = %v", got, err)
	}
	r.env.err = nil
	if got, err = r.f.Run(context.Background(), m.ID, nil); err != nil || got.Phase != Done {
		t.Fatalf("retry = %+v err = %v", got, err)
	}
	// A move already on the target cannot be rolled back.
	if _, err := r.f.Rollback(context.Background(), got, nil, nil); err == nil {
		t.Fatal("rollback of a finished move succeeded")
	}
}

func TestOneUnfinishedMovePerEnv(t *testing.T) {
	r := newRig(t)
	r.begin(t, false)
	if _, err := r.f.Begin(context.Background(), Request{EnvID: "e1", From: "a", To: "b"}); err == nil {
		t.Fatal("second move accepted")
	}
	if _, err := r.f.Begin(context.Background(), Request{EnvID: "e1", From: "a", To: "a"}); err == nil {
		t.Fatal("move to the same node accepted")
	}
}

func TestLiveMove(t *testing.T) {
	r := newRig(t)
	ensured := 0
	r.f.EnsureRsync = func(context.Context) error { ensured++; return nil }
	r.dst.Gone = []string{RsyncImage} // the source has the helper, the target pulls it
	m := r.begin(t, true)
	got, err := r.f.Run(context.Background(), m.ID, nil)
	if err != nil || got.Phase != Done {
		t.Fatalf("move = %+v err = %v", got, err)
	}
	if want := []string{"stop", "start b", "remove a"}; !slices.Equal(r.env.log, want) {
		t.Fatalf("env calls = %v, want %v", r.env.log, want)
	}
	// Two passes: a daemon on the target and a client on the source each.
	if len(r.dst.Specs) != 2 || len(r.src.Specs) != 2 {
		t.Fatalf("helpers: dst %d src %d", len(r.dst.Specs), len(r.src.Specs))
	}
	if ensured != 1 {
		t.Fatalf("EnsureRsync calls = %d, want 1", ensured)
	}
	if slices.Contains(methods(r.src), "Pull") || !slices.Contains(methods(r.dst), "Pull") {
		t.Fatalf("pulls: src %v dst %v, want only the target", methods(r.src), methods(r.dst))
	}
	d := r.dst.Specs[0]
	if d.Image != RsyncImage || d.Env[0] != "RSYNC_ALLOW=10.1.0.1" || d.Ports["8873"] != "873" ||
		!strings.Contains(d.Cmd[2], "rsync --daemon") {
		t.Fatalf("daemon spec = %+v", d)
	}
	first, second := r.src.Specs[0], r.src.Specs[1]
	if first.Volumes[0] != "stackr-vol-v1:/data:ro" || !strings.Contains(first.Cmd[2], "rsync://10.1.0.2:8873/data/") {
		t.Fatalf("client spec = %+v", first)
	}
	if strings.Contains(first.Cmd[2], "--checksum") || !strings.Contains(second.Cmd[2], "--checksum") {
		t.Fatalf("checksum only on the final pass: %q / %q", first.Cmd[2], second.Cmd[2])
	}
	if slices.Contains(methods(r.dst), "UntarVolume") {
		t.Fatal("live move must not tar")
	}
	// Every helper is removed again.
	removed := 0
	for _, c := range r.dst.Calls() {
		if c.Method == "StopRemove" && c.Args[0] == "helper" {
			removed++
		}
	}
	if removed != 2 {
		t.Fatalf("daemons removed = %d", removed)
	}
}

func TestLiveSyncFailureNeverStopsTheEnv(t *testing.T) {
	r := newRig(t)
	r.src.ExitCode = 23 // rsync: partial transfer
	m := r.begin(t, true)
	got, err := r.f.Run(context.Background(), m.ID, nil)
	if err == nil || got.Phase != RolledBack {
		t.Fatalf("move = %+v err = %v", got, err)
	}
	if len(r.env.log) != 0 {
		t.Fatalf("env touched: %v", r.env.log)
	}
}

func TestLiveFinalFailureRestartsSource(t *testing.T) {
	r := newRig(t)
	m := r.begin(t, true)
	m.Phase = Final
	if err := r.moves.Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	r.src.ExitCode = 1
	got, _ := r.f.Run(context.Background(), m.ID, nil)
	if got.Phase != RolledBack {
		t.Fatalf("move = %+v", got)
	}
	if want := []string{"stop", "remove b", "start a"}; !slices.Equal(r.env.log, want) {
		t.Fatalf("env calls = %v, want %v", r.env.log, want)
	}
}

func TestCancelledRunResumesInsteadOfRollingBack(t *testing.T) {
	r := newRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	r.env.guard = cancel
	r.env.err = map[string]error{"stop": context.Canceled}
	m := r.begin(t, false)
	if _, err := r.f.Run(ctx, m.ID, nil); err == nil {
		t.Fatal("cancelled run reported success")
	}
	saved, _ := r.moves.Get(context.Background(), m.ID)
	if saved.Phase != Stopping {
		t.Fatalf("phase = %s, want stopping", saved.Phase)
	}
}

// DL: the source helpers mount the volume by name, so the flow ensures it on
// the source node first (the leaf rebinds a disk volume whose object is gone
// instead of Docker auto-creating an empty one).
func TestMoveSourceTarAndRsyncEnsureTheSourceVolume(t *testing.T) {
	ensuredBefore := func(f *dockerfake.Fake, later string) bool {
		ms := methods(f)
		i, j := slices.Index(ms, "CreateVolume"), slices.Index(ms, later)
		return i >= 0 && j >= 0 && i < j
	}
	cold := newRig(t)
	if _, err := cold.f.Run(context.Background(), cold.begin(t, false).ID, nil); err != nil {
		t.Fatal(err)
	}
	if !ensuredBefore(cold.src, "TarVolume") {
		t.Errorf("source calls %v: the volume is not ensured before the tar", methods(cold.src))
	}
	live := newRig(t)
	live.f.EnsureRsync = func(context.Context) error { return nil }
	if _, err := live.f.Run(context.Background(), live.begin(t, true).ID, nil); err != nil {
		t.Fatal(err)
	}
	if !ensuredBefore(live.src, "Run") {
		t.Errorf("source calls %v: the volume is not ensured before the rsync client", methods(live.src))
	}
}

// The rollback writes its mark before it touches the target or the old side.
func TestRollbackMarksBeforeItTouchesAnything(t *testing.T) {
	r := newRig(t)
	var at []string
	r.f.Rolling = func(context.Context, string) error { at = append(at, "mark "+strings.Join(r.env.log, ",")); return nil }
	r.env.err = map[string]error{"start b": errors.New("no room")}
	m := r.begin(t, false)
	if _, err := r.f.Run(context.Background(), m.ID, nil); err == nil {
		t.Fatal("run succeeded")
	}
	if len(at) != 1 || at[0] != "mark stop,start b" {
		t.Fatalf("mark came %v, want once, after the failed start and before remove a / start a", at)
	}
	r2 := newRig(t)
	r2.f.Rolling = func(context.Context, string) error { return errors.New("db down") }
	r2.env.err = map[string]error{"start b": errors.New("no room")}
	m2 := r2.begin(t, false)
	_, _ = r2.f.Run(context.Background(), m2.ID, nil)
	if slices.Contains(r2.env.log, "start a") {
		t.Fatalf("the old side started without the mark: %v", r2.env.log)
	}
}

// A step that fails with a plain error once the run was cancelled still
// carries the cancel cause, so the runner can tell a cut from a failure.
func TestCancelledStepErrorCarriesTheCause(t *testing.T) {
	r := newRig(t)
	cut := errors.New("shutting down")
	ctx, cancel := context.WithCancelCause(context.Background())
	r.env.guard = func() { cancel(cut) }
	r.env.err = map[string]error{"stop": errors.New("docker said no")}
	m := r.begin(t, false)
	_, err := r.f.Run(ctx, m.ID, nil)
	if err == nil || !errors.Is(err, cut) {
		t.Fatalf("err = %v, want it to carry the cancel cause", err)
	}
}

// A rollback past the stop never trusts the phase alone: something may have
// started the target since, so it asks first, and tears the target down
// before the old side starts.
func TestRollbackPastTheStopAsksTheTarget(t *testing.T) {
	r := newRig(t)
	r.src.Err = map[string]error{"TarVolume": errors.New("disk gone")}
	m := r.begin(t, false)
	if _, err := r.f.Run(context.Background(), m.ID, nil); err == nil {
		t.Fatal("run succeeded")
	}
	if r.env.asked != 1 {
		t.Fatalf("Wrote asked %d times, want 1", r.env.asked)
	}
	if i, j := slices.Index(r.env.log, "remove b"), slices.Index(r.env.log, "start a"); i < 0 || j < i {
		t.Fatalf("env calls = %v, want remove b before start a", r.env.log)
	}
}
