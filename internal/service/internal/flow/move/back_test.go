package move

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
)

// world is two nodes whose volumes really hold files, so a copy that goes the
// wrong way, or not at all, shows in the content.
type world struct {
	mu    sync.Mutex
	nodes map[string]*cnode
	addrs map[string]string // address -> node id
	// untars counts cold copies, per node.
	untars map[string]int
}

type cnode struct {
	w       *world
	id      string
	vols    map[string]map[string]string
	dead    bool
	daemons map[int]string // published port -> volume
	clients map[string]docker.ContainerSpec
	cleaned []string           // volumes whose leftovers were cleared
	removed []string           // containers StopRemove was asked for
	helpers []docker.Container // rsync helpers List shows
	// failRemove, when set, answers a StopRemove of that name
	failRemove func(name string) error
	// rsync, when set, runs instead of the mirror: it may copy part of it and
	// fail.
	rsync func(from, to *cnode, src, dst string) error
	// noEnsure: EnsureVolume does nothing for this volume (the node lost it).
}

func newWorld() *world {
	w := &world{nodes: map[string]*cnode{}, addrs: map[string]string{"10.1.0.1": "a", "10.1.0.2": "b"}, untars: map[string]int{}}
	for _, id := range []string{"a", "b"} {
		w.nodes[id] = &cnode{w: w, id: id, vols: map[string]map[string]string{}, daemons: map[int]string{}, clients: map[string]docker.ContainerSpec{}}
	}
	return w
}

func (w *world) Docker(id string) (Docker, error) {
	n, ok := w.nodes[id]
	if !ok {
		return nil, errors.New("no such node " + id)
	}
	return n, nil
}

func (w *world) Addr(_ context.Context, id string) (string, error) {
	return map[string]string{"a": "10.1.0.1", "b": "10.1.0.2"}[id], nil
}

var errDead = errors.New("node does not answer")

func (n *cnode) up() error {
	if n.dead {
		return errDead
	}
	return nil
}

func (n *cnode) EnsureVolume(_ context.Context, name string, _ map[string]string) error {
	if err := n.up(); err != nil {
		return err
	}
	n.w.mu.Lock()
	defer n.w.mu.Unlock()
	if n.vols[name] == nil {
		n.vols[name] = map[string]string{}
	}
	return nil
}

func (n *cnode) Kept(_ context.Context, name string) (bool, error) {
	if err := n.up(); err != nil {
		return false, err
	}
	n.w.mu.Lock()
	defer n.w.mu.Unlock()
	_, ok := n.vols[name]
	return ok, nil
}

// InspectVolume answers a missing volume as the daemon does and sizes it by its files.
func (n *cnode) InspectVolume(_ context.Context, name string) (docker.VolumeInfo, error) {
	if err := n.up(); err != nil {
		return docker.VolumeInfo{}, err
	}
	n.w.mu.Lock()
	defer n.w.mu.Unlock()
	files, ok := n.vols[name]
	if !ok {
		return docker.VolumeInfo{}, docker.ErrNotFound
	}
	var size int64
	for _, c := range files {
		size += int64(len(c))
	}
	return docker.VolumeInfo{Name: name, SizeBytes: size}, nil
}
func (n *cnode) EnsureTool(context.Context) error                      { return n.up() }
func (n *cnode) Pull(context.Context, string, string, io.Writer) error { return n.up() }
func (n *cnode) LocalDigest(context.Context, string) (string, error)   { return "sha", n.up() }

func (n *cnode) TarVolume(_ context.Context, name string, w io.Writer, _ bool) error {
	if err := n.up(); err != nil {
		return err
	}
	n.w.mu.Lock()
	b, _ := json.Marshal(n.vols[name])
	n.w.mu.Unlock()
	_, err := w.Write(b)
	return err
}

func (n *cnode) UntarVolume(_ context.Context, name string, r io.Reader) error {
	if err := n.up(); err != nil {
		return err
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	m := map[string]string{}
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	n.w.mu.Lock()
	n.vols[name] = m // wipes first, as the real untar does
	n.w.untars[n.id]++
	n.w.mu.Unlock()
	return nil
}

func (n *cnode) Run(_ context.Context, s docker.ContainerSpec) (string, error) {
	if err := n.up(); err != nil {
		return "", err
	}
	n.w.mu.Lock()
	defer n.w.mu.Unlock()
	vol, _, _ := strings.Cut(s.Volumes[0], ":")
	if strings.HasPrefix(s.Cmd[2], "find /data") { // leftovers of an aborted pass
		n.cleaned = append(n.cleaned, vol)
		n.clients[s.Name] = s
		return s.Name, nil
	}
	if strings.Contains(s.Cmd[2], "rsync --daemon") {
		for p := range s.Ports {
			port, _ := strconv.Atoi(p)
			n.daemons[port] = vol
		}
		return "d-" + s.Name, nil
	}
	n.clients[s.Name] = s
	return s.Name, nil
}

var rsyncURL = regexp.MustCompile(`rsync://([0-9.]+):(\d+)/data/`)

func (n *cnode) Wait(_ context.Context, id string) (int, error) {
	if err := n.up(); err != nil {
		return -1, err
	}
	n.w.mu.Lock()
	s := n.clients[id]
	n.w.mu.Unlock()
	if strings.HasPrefix(s.Cmd[2], "find /data") {
		return 0, nil
	}
	mt := rsyncURL.FindStringSubmatch(s.Cmd[2])
	if mt == nil {
		return -1, fmt.Errorf("no rsync target in %q", s.Cmd[2])
	}
	port, _ := strconv.Atoi(mt[2])
	to := n.w.nodes[n.w.addrs[mt[1]]]
	if err := to.up(); err != nil {
		return 1, nil
	}
	n.w.mu.Lock()
	dst, src := to.daemons[port], strings.TrimSuffix(strings.SplitN(s.Volumes[0], ":", 2)[0], ":ro")
	n.w.mu.Unlock()
	if n.rsync != nil {
		if err := n.rsync(n, to, src, dst); err != nil {
			return 1, nil
		}
		return 0, nil
	}
	n.w.mu.Lock()
	to.vols[dst] = maps.Clone(n.vols[src]) // --delete: a mirror
	n.w.mu.Unlock()
	return 0, nil
}

func (n *cnode) List(_ context.Context, labels map[string]string) ([]docker.Container, error) {
	if err := n.up(); err != nil {
		return nil, err
	}
	n.w.mu.Lock()
	defer n.w.mu.Unlock()
	var out []docker.Container
	for _, c := range n.helpers {
		ok := true
		for k, v := range labels {
			ok = ok && c.Labels[k] == v
		}
		if ok {
			out = append(out, c)
		}
	}
	return out, nil
}

func (n *cnode) StopRemove(_ context.Context, name string) error {
	n.w.mu.Lock()
	n.removed = append(n.removed, name)
	n.w.mu.Unlock()
	if n.failRemove != nil {
		return n.failRemove(name)
	}
	return nil
}

// cenv is the env's side: starting a node writes what the tiles there would.
type cenv struct {
	w     *world
	mu    sync.Mutex
	log   []string
	wrote bool
	// onStart runs inside Start(node); its error is Start's.
	onStart func(node string) error
	err     map[string]error
	vols    []store.Volume // nil = one volume, "data"
	// beforeStart runs first in Start(node); with ctxBound a cancelled ctx
	// then fails the start, as the real one does.
	beforeStart func(node string)
	ctxBound    bool
}

func (e *cenv) rec(s string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.log = append(e.log, s)
	return e.err[s]
}

func (e *cenv) Volumes(context.Context, string) ([]store.Volume, error) {
	if e.vols != nil {
		return e.vols, nil
	}
	return []store.Volume{{ID: "v1", Slug: "data", Name: "vol1"}}, nil
}

// Stop and Remove need the node to answer, like the real ones.
func (e *cenv) Stop(_ context.Context, _ string) error {
	if err := e.rec("stop"); err != nil {
		return err
	}
	for _, n := range e.w.nodes {
		if n.dead {
			return errDead
		}
	}
	return nil
}

func (e *cenv) Start(ctx context.Context, _, node string) error {
	if e.beforeStart != nil {
		e.beforeStart(node)
	}
	if e.ctxBound && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := e.rec("start " + node); err != nil {
		return err
	}
	if e.onStart != nil {
		return e.onStart(node)
	}
	return nil
}

func (e *cenv) Remove(ctx context.Context, _, node string) error {
	if e.ctxBound && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := e.rec("remove " + node); err != nil {
		return err
	}
	if e.w.nodes[node].dead {
		return errDead
	}
	return nil
}

func (e *cenv) Wrote(context.Context, string, string) (bool, time.Time, error) {
	return e.wrote, time.Time{}, nil
}

func (e *cenv) calls() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.log)
}

type backRig struct {
	f      *Flow
	w      *world
	env    *cenv
	moves  store.MoveStore
	since  map[string]time.Time
	landed []string
}

func newBackRig(t *testing.T) *backRig {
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
	w := newWorld()
	w.nodes["a"].vols["vol1"] = map[string]string{"old.txt": "old"}
	e := &cenv{w: w, wrote: true}
	r := &backRig{w: w, env: e, moves: store.NewMoves(st.DB(), nil), since: map[string]time.Time{}}
	r.f = &Flow{Moves: r.moves, Nodes: w, Env: e, EnsureRsync: func(context.Context) error { return nil },
		Remember: func(_ context.Context, id string, at time.Time) error { r.since[id] = at; return nil },
		Landed:   func(_ context.Context, _, slug string) error { r.landed = append(r.landed, slug); return nil }}
	return r
}

func (r *backRig) begin(t *testing.T, live bool) store.EnvMove {
	t.Helper()
	m, err := r.f.Begin(context.Background(), Request{EnvID: "e1", From: "a", To: "b", Live: live})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func (r *backRig) vol(node string) map[string]string {
	r.w.mu.Lock()
	defer r.w.mu.Unlock()
	return maps.Clone(r.w.nodes[node].vols["vol1"])
}

// tile 1 starts on the target and writes; tile 3 then fails to start.
func tileThreeFails(r *backRig) func(string) error {
	return func(node string) error {
		if node != "b" {
			return nil
		}
		r.w.mu.Lock()
		r.w.nodes["b"].vols["vol1"]["new.txt"] = "written on b after tile 1 started"
		r.w.mu.Unlock()
		return errors.New("tile 3 did not start")
	}
}

func TestWriteOnTheTargetIsOnTheSourceAfterRollback(t *testing.T) {
	for _, live := range []bool{true, false} {
		t.Run(fmt.Sprintf("live=%t", live), func(t *testing.T) {
			r := newBackRig(t)
			r.env.onStart = tileThreeFails(r)
			var opened []string // the firewall is opened for each pass's direction, and closed after it
			open := 0
			r.f.Open = func(_ context.Context, m store.EnvMove) (func(), error) {
				opened = append(opened, m.FromNode+">"+m.ToNode)
				open++
				return func() { open-- }, nil
			}
			m := r.begin(t, live)
			got, err := r.f.Run(context.Background(), m.ID, nil)
			if want := map[bool]string{true: "a>b a>b b>a", false: "b>a"}[live]; strings.Join(opened, " ") != want || open != 0 {
				t.Fatalf("firewall opened for %v (%d still open), want %s", opened, open, want)
			}
			if err == nil || !strings.Contains(err.Error(), "tile 3 did not start") {
				t.Fatalf("the job must end with the cause, got %v", err)
			}
			if got.ID != m.ID || got.Phase != RolledBack || !strings.Contains(got.Error, "tile 3 did not start") {
				t.Fatalf("original = %+v", got)
			}
			if v := r.vol("a"); v["new.txt"] != "written on b after tile 1 started" || v["old.txt"] != "old" {
				t.Fatalf("source after rollback = %v: the write was lost", v)
			}
			back, err := r.moves.Get(context.Background(), BackID(m.ID))
			if err != nil || back.Phase != Done || back.FromNode != "b" || back.ToNode != "a" || !back.Live {
				t.Fatalf("back row = %+v err %v", back, err)
			}
			if want := []string{"stop", "start b", "stop", "start a", "remove b"}; !slices.Equal(r.env.calls(), want) {
				t.Fatalf("env calls = %v, want %v", r.env.calls(), want)
			}
			if r.w.untars["a"] != 0 {
				t.Fatal("the forward copy ran over the source")
			}
			if _, ok := r.since[BackID(m.ID)]; !ok {
				t.Fatal("since not remembered")
			}
			if un, _ := r.f.Unfinished(context.Background()); len(un) != 0 {
				t.Fatalf("unfinished = %v", un)
			}
		})
	}
}

func TestNoVolumeTileRanMeansPlainRollback(t *testing.T) {
	r := newBackRig(t)
	r.env.wrote = false
	r.env.onStart = func(node string) error {
		if node == "b" {
			return errors.New("no room")
		}
		return nil
	}
	m := r.begin(t, true)
	got, _ := r.f.Run(context.Background(), m.ID, nil)
	if got.Phase != RolledBack {
		t.Fatalf("move = %+v", got)
	}
	if want := []string{"stop", "start b", "remove b", "start a"}; !slices.Equal(r.env.calls(), want) {
		t.Fatalf("env calls = %v, want %v", r.env.calls(), want)
	}
	if _, err := r.moves.Get(context.Background(), BackID(m.ID)); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("a back row exists: %v", err)
	}
}

// Wrote that cannot tell counts as yes.
type unsure struct{ *cenv }

func (unsure) Wrote(context.Context, string, string) (bool, time.Time, error) {
	return false, time.Time{}, errors.New("node does not answer")
}

func TestCannotTellIsTreatedAsWritten(t *testing.T) {
	r := newBackRig(t)
	r.env.onStart = tileThreeFails(r)
	r.f.Env = unsure{r.env}
	m := r.begin(t, true)
	if _, err := r.f.Run(context.Background(), m.ID, nil); err == nil {
		t.Fatal("no error")
	}
	if v := r.vol("a"); v["new.txt"] == "" {
		t.Fatalf("source = %v", v)
	}
}

func TestPanelKilledMidCopyBackResumesTheCopyBack(t *testing.T) {
	r := newBackRig(t)
	r.env.onStart = tileThreeFails(r)
	ctx, kill := context.WithCancel(context.Background())
	r.w.nodes["b"].rsync = func(from, to *cnode, src, dst string) error {
		if to.id != "a" {
			return nil
		}
		r.w.mu.Lock()
		to.vols[dst] = map[string]string{"new.txt": "half"} // the copy is cut in the middle
		r.w.mu.Unlock()
		kill()
		return errors.New("panel killed")
	}
	m := r.begin(t, true)
	// first the forward sync and final pass run from a (their client is on a)
	if _, err := r.f.Run(ctx, m.ID, nil); err == nil {
		t.Fatal("no error")
	}
	back, _ := r.moves.Get(context.Background(), BackID(m.ID))
	if back.Phase != Final || back.Error != "" {
		t.Fatalf("a cut run must stay resumable at final, got %+v", back)
	}
	if slices.Contains(r.env.calls(), "start a") {
		t.Fatalf("the old side started on a half copy: %v", r.env.calls())
	}
	orig, _ := r.moves.Get(context.Background(), m.ID)
	if orig.Phase != RolledBack {
		t.Fatalf("original = %+v", orig)
	}
	// after the restart only the back row is queued, and it is the one that runs
	un, _ := r.f.Unfinished(context.Background())
	if len(un) != 1 || un[0].ID != BackID(m.ID) {
		t.Fatalf("unfinished = %+v", un)
	}
	r.w.nodes["b"].rsync = nil
	got, err := r.f.Run(context.Background(), un[0].ID, nil)
	if err == nil || !strings.Contains(err.Error(), "tile 3 did not start") || got.ID != m.ID {
		t.Fatalf("resume = %+v err %v", got, err)
	}
	if v := r.vol("a"); v["new.txt"] != "written on b after tile 1 started" || len(v) != 2 {
		t.Fatalf("source = %v", v)
	}
	if r.w.untars["a"] != 0 || r.w.untars["b"] != 0 {
		t.Fatalf("the forward copy ran again: %v", r.w.untars)
	}
	if c := r.env.calls(); c[len(c)-2] != "start a" || c[len(c)-1] != "remove b" {
		t.Fatalf("env calls = %v", c)
	}
}

func TestCrashBetweenBackRowAndRolledBackSettlesTheOriginal(t *testing.T) {
	r := newBackRig(t)
	r.env.onStart = tileThreeFails(r)
	m := r.begin(t, true)
	// the state a crash leaves: the cause on the original, the back row made, the original still starting
	m.Phase, m.Error = Starting, "tile 3 did not start"
	if err := r.moves.Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if err := r.moves.Create(context.Background(), store.EnvMove{ID: BackID(m.ID), EnvID: "e1", FromNode: "b", ToNode: "a", Live: true, Phase: Stopping, StartedAt: time.Now().Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	r.w.nodes["b"].vols["vol1"] = map[string]string{"old.txt": "old", "new.txt": "x"}
	un, _ := r.f.Unfinished(context.Background())
	if len(un) != 1 || !IsBack(un[0]) {
		t.Fatalf("unfinished = %+v", un)
	}
	// even a run of the original itself goes on with the back row
	got, err := r.f.Run(context.Background(), m.ID, nil)
	if err == nil || got.Phase != RolledBack || got.Error != "tile 3 did not start" {
		t.Fatalf("got %+v err %v", got, err)
	}
	for _, c := range r.env.calls() {
		if c == "start b" {
			t.Fatalf("the original ran again: %v", r.env.calls())
		}
	}
	if v := r.vol("a"); v["new.txt"] != "x" {
		t.Fatalf("source = %v", v)
	}
}

func TestDeadTargetDuringCopyBackStartsNothingThenStartOldCopy(t *testing.T) {
	r := newBackRig(t)
	r.env.onStart = func(node string) error {
		if node == "b" {
			r.w.nodes["b"].vols["vol1"]["new.txt"] = "b only"
			r.w.nodes["b"].dead = true // the node dies as tile 3 fails
			return errors.New("tile 3 did not start")
		}
		return nil
	}
	m := r.begin(t, true)
	got, err := r.f.Run(context.Background(), m.ID, nil)
	if err == nil || !strings.Contains(err.Error(), "tile 3 did not start") {
		t.Fatalf("err = %v", err)
	}
	back, _ := r.moves.Get(context.Background(), BackID(m.ID))
	if !Holding(back) || back.Phase != Stopping || back.Error == "" || got.ID != back.ID {
		t.Fatalf("back = %+v", back)
	}
	orig, _ := r.moves.Get(context.Background(), m.ID)
	if orig.Phase != RolledBack || !strings.Contains(orig.Error, "tile 3") {
		t.Fatalf("original = %+v", orig)
	}
	if slices.Contains(r.env.calls(), "start a") {
		t.Fatalf("the old side started: %v", r.env.calls())
	}
	if v := r.vol("a"); len(v) != 1 || v["old.txt"] != "old" {
		t.Fatalf("source touched: %v", v)
	}
	// a retry while the node is still dead changes nothing and stays put
	if _, err := r.f.Run(context.Background(), back.ID, nil); err == nil {
		t.Fatal("retry succeeded against a dead node")
	}
	if slices.Contains(r.env.calls(), "start a") {
		t.Fatal("the old side started on a retry")
	}
	// the way out
	b, err := r.f.StartOldCopy(context.Background(), back.ID)
	if err != nil || b.Phase != Starting || Holding(b) {
		t.Fatalf("StartOldCopy = %+v %v", b, err)
	}
	if _, err := r.f.StartOldCopy(context.Background(), back.ID); err == nil {
		t.Fatal("a second StartOldCopy was accepted")
	}
	// the old side starts; removing the dead node's containers waits for it
	got, err = r.f.Run(context.Background(), back.ID, nil)
	if err == nil || got.ID != back.ID || got.Phase != Cleaning {
		t.Fatalf("got %+v err %v", got, err)
	}
	if c := r.env.calls(); !slices.Contains(c, "start a") {
		t.Fatalf("env calls = %v", c)
	}
	if v := r.vol("a"); len(v) != 1 {
		t.Fatalf("source changed: %v", v)
	}
	r.w.nodes["b"].dead = false
	got, err = r.f.Run(context.Background(), back.ID, nil)
	if got.ID != m.ID || err == nil || !strings.Contains(err.Error(), "tile 3") {
		t.Fatalf("got %+v err %v", got, err)
	}
	if b, _ := r.moves.Get(context.Background(), back.ID); b.Phase != Done {
		t.Fatalf("back = %+v", b)
	}
}

// The old side never opens its volume while a receiver of the copy may still
// write into it: the daemon on that node is removed first, and a failure stops the start.
func TestBackStartRemovesTheReceiversFirst(t *testing.T) {
	r := newBackRig(t)
	r.env.onStart = func(node string) error {
		if node == "b" {
			r.w.nodes["b"].vols["vol1"]["new.txt"] = "b only"
			r.w.nodes["b"].dead = true
			return errors.New("tile 3 did not start")
		}
		return nil
	}
	m := r.begin(t, true)
	_, _ = r.f.Run(context.Background(), m.ID, nil)
	back, _ := r.moves.Get(context.Background(), BackID(m.ID))
	if _, err := r.f.StartOldCopy(context.Background(), back.ID); err != nil {
		t.Fatal(err)
	}
	daemon := helperName(back.ID, 0, "d")
	// a receiver of a volume no longer listed (index 1, made by an older
	// build: no label), and one with the label
	stale := helperName(back.ID, 1, "d")
	r.w.nodes["a"].helpers = []docker.Container{
		{ID: daemon, Name: "/" + daemon, Labels: map[string]string{docker.LabelSystem: "move", LabelMove: back.ID}},
		{ID: stale, Name: "/" + stale, Labels: map[string]string{docker.LabelSystem: "move"}},
		{ID: "other", Name: "/stkr-rsync-zz-0-d", Labels: map[string]string{docker.LabelSystem: "move"}},
	}
	r.w.nodes["a"].failRemove = func(name string) error {
		if name == daemon {
			return errors.New("docker is down")
		}
		return nil
	}
	if _, err := r.f.Run(context.Background(), back.ID, nil); err == nil || !strings.Contains(err.Error(), "docker is down") {
		t.Fatalf("err = %v, want the failed removal", err)
	}
	if slices.Contains(r.env.calls(), "start a") {
		t.Fatalf("the old side started beside a receiver: %v", r.env.calls())
	}
	r.w.nodes["a"].failRemove = nil
	_, _ = r.f.Run(context.Background(), back.ID, nil)
	if slices.Contains(r.w.nodes["a"].removed, "other") || !slices.Contains(r.w.nodes["a"].removed, stale) {
		t.Fatalf("removed %v: want the stale receiver, never another move's", r.w.nodes["a"].removed)
	}
	if !slices.Contains(r.env.calls(), "start a") || !slices.Contains(r.w.nodes["a"].removed, daemon) {
		t.Fatalf("calls %v removed %v", r.env.calls(), r.w.nodes["a"].removed)
	}
}

// Two presses that land together make one move row, not two.
func TestBeginMakesOneRowForTwoPresses(t *testing.T) {
	r := newBackRig(t)
	var wg sync.WaitGroup
	var made atomic.Int32
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.f.Begin(context.Background(), Request{EnvID: "e1", From: "a", To: "b", Live: true}); err == nil {
				made.Add(1)
			}
		}()
	}
	wg.Wait()
	if made.Load() != 1 {
		t.Fatalf("%d rows made, want 1", made.Load())
	}
}

func TestStartOldCopyRefusesWhatIsNotAHeldCopyBack(t *testing.T) {
	r := newBackRig(t)
	m := r.begin(t, true)
	if _, err := r.f.StartOldCopy(context.Background(), m.ID); err == nil {
		t.Fatal("an original move was accepted")
	}
	if _, err := r.f.StartOldCopy(context.Background(), BackID(m.ID)); err == nil {
		t.Fatal("a missing row was accepted")
	}
}

func TestCopyBackFailureKeepsTheEnvStoppedAndRetriesTheSameRow(t *testing.T) {
	r := newBackRig(t)
	r.env.onStart = tileThreeFails(r)
	fail := true
	r.w.nodes["b"].rsync = func(from, to *cnode, src, dst string) error {
		if to.id == "a" && fail {
			return errors.New("link dropped")
		}
		r.w.mu.Lock()
		to.vols[dst] = maps.Clone(from.vols[src])
		r.w.mu.Unlock()
		return nil
	}
	m := r.begin(t, true)
	if _, err := r.f.Run(context.Background(), m.ID, nil); err == nil {
		t.Fatal("no error")
	}
	back, _ := r.moves.Get(context.Background(), BackID(m.ID))
	if back.Phase != Final || back.Error == "" || !Holding(back) {
		t.Fatalf("back = %+v", back)
	}
	if slices.Contains(r.env.calls(), "start a") {
		t.Fatal("started with a failed copy back")
	}
	if v := r.vol("a"); len(v) != 1 {
		t.Fatalf("nothing may be overwritten: %v", v)
	}
	fail = false
	if _, err := r.f.Run(context.Background(), back.ID, nil); err == nil || !strings.Contains(err.Error(), "tile 3") {
		t.Fatalf("err = %v", err)
	}
	if v := r.vol("a"); v["new.txt"] == "" {
		t.Fatalf("source = %v", v)
	}
	if got, _ := r.moves.Get(context.Background(), back.ID); got.Phase != Done {
		t.Fatalf("back = %+v", got)
	}
}

func TestMissingSourceVolumeIsRefusedNotMirroredEmpty(t *testing.T) {
	t.Run("forward, the target holds an older copy", func(t *testing.T) {
		r := newBackRig(t)
		delete(r.w.nodes["a"].vols, "vol1")
		r.w.nodes["b"].vols["vol1"] = map[string]string{"older.txt": "from an earlier move"}
		m := r.begin(t, false)
		got, err := r.f.Run(context.Background(), m.ID, nil)
		if !isMissing(err) || got.Phase != RolledBack {
			t.Fatalf("got %+v err %v", got, err)
		}
		if len(r.env.calls()) != 0 {
			t.Fatalf("the env was touched: %v", r.env.calls())
		}
		if v := r.vol("b"); v["older.txt"] == "" {
			t.Fatalf("the target's data was emptied: %v", v)
		}
	})
	t.Run("forward, nothing on either side yet", func(t *testing.T) {
		// declared and never ran: nothing to lose, so the move goes on
		r := newBackRig(t)
		delete(r.w.nodes["a"].vols, "vol1")
		m := r.begin(t, false)
		if got, err := r.f.Run(context.Background(), m.ID, nil); err != nil || got.Phase != Done {
			t.Fatalf("got %+v err %v", got, err)
		}
	})
	t.Run("copy back", func(t *testing.T) {
		r := newBackRig(t)
		r.env.onStart = func(node string) error {
			if node == "b" {
				delete(r.w.nodes["b"].vols, "vol1") // the target lost it
				return errors.New("tile 3 did not start")
			}
			return nil
		}
		m := r.begin(t, true)
		_, err := r.f.Run(context.Background(), m.ID, nil)
		if !isMissing(err) {
			t.Fatalf("err = %v", err)
		}
		if v := r.vol("a"); v["old.txt"] != "old" || len(v) != 1 {
			t.Fatalf("the old data was emptied: %v", v)
		}
		if slices.Contains(r.env.calls(), "start a") {
			t.Fatal("started")
		}
	})
}

func TestBackRowIsNeverRolledBackAndIsHeldOnlyBeforeStarting(t *testing.T) {
	for phase, want := range map[string]bool{Stopping: true, Final: true, Copying: true, Starting: false, Cleaning: false, Done: false, RolledBack: false} {
		if got := Holding(store.EnvMove{ID: "x-back", Phase: phase}); got != want {
			t.Errorf("Holding(%s) = %t", phase, got)
		}
	}
	if Holding(store.EnvMove{ID: "x", Phase: Stopping}) {
		t.Error("an original is never a copy back")
	}
	r := newBackRig(t)
	if _, err := r.f.Rollback(context.Background(), store.EnvMove{ID: "x-back", Phase: Final}, nil, nil); err == nil {
		t.Fatal("a back row was rolled back")
	}
}

// A refused copy makes nothing, so asking again, or a crash in between, meets
// the same refusal and the data on the other side stays.
func TestRefusedMissingSourceStaysRefusedOnRetry(t *testing.T) {
	for _, live := range []bool{true, false} {
		t.Run(fmt.Sprintf("forward live=%t", live), func(t *testing.T) {
			r := newBackRig(t)
			delete(r.w.nodes["a"].vols, "vol1")
			r.w.nodes["b"].vols["vol1"] = map[string]string{"older.txt": "from an earlier move"}
			for try := 1; try <= 3; try++ {
				m := r.begin(t, live)
				_, err := r.f.Run(context.Background(), m.ID, nil)
				if !isMissing(err) {
					t.Fatalf("try %d: err = %v", try, err)
				}
				if _, made := r.w.nodes["a"].vols["vol1"]; made {
					t.Fatalf("try %d: the refusal made an empty source volume", try)
				}
				if v := r.vol("b"); v["older.txt"] == "" || len(v) != 1 {
					t.Fatalf("try %d: the target's data = %v", try, v)
				}
			}
		})
	}
	t.Run("copy back", func(t *testing.T) {
		r := newBackRig(t)
		r.env.onStart = func(node string) error {
			if node == "b" {
				delete(r.w.nodes["b"].vols, "vol1")
				return errors.New("tile 3 did not start")
			}
			return nil
		}
		m := r.begin(t, true)
		for try := 1; try <= 3; try++ {
			_, err := r.f.Run(context.Background(), m.ID, nil)
			if try > 1 {
				_, err = r.f.Run(context.Background(), BackID(m.ID), nil)
			}
			if !isMissing(err) {
				t.Fatalf("try %d: err = %v", try, err)
			}
			if _, made := r.w.nodes["b"].vols["vol1"]; made {
				t.Fatalf("try %d: the refusal made an empty source volume", try)
			}
			if v := r.vol("a"); v["old.txt"] != "old" || len(v) != 1 {
				t.Fatalf("try %d: the old data = %v", try, v)
			}
		}
		if slices.Contains(r.env.calls(), "start a") {
			t.Fatal("started")
		}
	})
}

func TestBackPassReplacesFilesOnlyAtTheEndAndCleansLeftovers(t *testing.T) {
	r := newBackRig(t)
	r.env.onStart = tileThreeFails(r)
	var cmds []string
	r.w.nodes["a"].rsync = nil
	r.w.nodes["b"].rsync = func(from, to *cnode, src, dst string) error {
		for _, s := range from.clients {
			cmds = append(cmds, s.Cmd[2])
		}
		r.w.mu.Lock()
		to.vols[dst] = maps.Clone(from.vols[src])
		r.w.mu.Unlock()
		return nil
	}
	m := r.begin(t, true)
	if _, err := r.f.Run(context.Background(), m.ID, nil); err == nil {
		t.Fatal("no error")
	}
	var back string
	for _, c := range cmds {
		if strings.Contains(c, "10.1.0.1") {
			back = c
		}
	}
	for _, f := range []string{"--delay-updates", "--delete-delay", "--checksum", "--delete"} {
		if !strings.Contains(back, f) {
			t.Errorf("copy back client %q lacks %s", back, f)
		}
	}
	for _, s := range r.w.nodes["a"].clients { // the forward passes run from a
		if strings.Contains(s.Cmd[2], "--delay-updates") {
			t.Errorf("a forward pass is delayed too: %s", s.Cmd[2])
		}
	}
	// the pass keeps its temp files in a folder of its own: the app's own .~tmp~ is never touched
	tmp := ".stkr-" + BackID(m.ID) + "~"
	if !strings.Contains(back, "--partial-dir="+tmp) {
		t.Errorf("copy back client %q lacks --partial-dir=%s", back, tmp)
	}
	for _, s := range r.w.nodes["a"].clients {
		if strings.HasPrefix(s.Cmd[2], "find /data") && (!strings.Contains(s.Cmd[2], "'"+tmp+"'") || strings.Contains(s.Cmd[2], ".~tmp~")) {
			t.Errorf("clean script %q must remove only %s", s.Cmd[2], tmp)
		}
	}
	// the old side's volume is cleared before the pass and again before it starts
	if got := r.w.nodes["a"].cleaned; len(got) != 2 || got[0] != "vol1" {
		t.Fatalf("cleaned on the old node = %v", got)
	}
	if len(r.w.nodes["b"].cleaned) != 0 {
		t.Fatalf("the new side was cleaned: %v", r.w.nodes["b"].cleaned)
	}
}

func TestPartlyBackIsRecordedPerVolume(t *testing.T) {
	r := newBackRig(t)
	r.env.vols = []store.Volume{{ID: "v1", Slug: "data", Name: "vol1"}, {ID: "v2", Slug: "logs", Name: "vol2"}}
	r.w.nodes["a"].vols["vol2"] = map[string]string{"l": "old"}
	r.env.onStart = func(node string) error {
		if node == "b" {
			r.w.nodes["b"].vols["vol1"]["new.txt"] = "x"
			r.w.nodes["b"].vols["vol2"]["l"] = "newer"
			return errors.New("tile 3 did not start")
		}
		return nil
	}
	fail := true
	r.w.nodes["b"].rsync = func(from, to *cnode, src, dst string) error {
		if to.id == "a" && dst == "vol2" && fail {
			return errors.New("link dropped")
		}
		r.w.mu.Lock()
		to.vols[dst] = maps.Clone(from.vols[src])
		r.w.mu.Unlock()
		return nil
	}
	m := r.begin(t, true)
	if _, err := r.f.Run(context.Background(), m.ID, nil); err == nil {
		t.Fatal("no error")
	}
	if !slices.Equal(r.landed, []string{"data"}) {
		t.Fatalf("landed = %v, want only the volume that is fully back", r.landed)
	}
	if v := r.vol("a"); v["new.txt"] == "" {
		t.Fatalf("data = %v", v)
	}
	if slices.Contains(r.env.calls(), "start a") {
		t.Fatal("started with one volume still old")
	}
	fail = false
	if _, err := r.f.Run(context.Background(), BackID(m.ID), nil); err == nil || !strings.Contains(err.Error(), "tile 3") {
		t.Fatalf("err = %v", err)
	}
	if !slices.Contains(r.landed, "logs") {
		t.Fatalf("landed = %v", r.landed)
	}
}

// A run that enters at the final pass stops the reading side again first.
func TestBackResumeAtFinalStopsTheNewSideFirst(t *testing.T) {
	r := newBackRig(t)
	m := r.begin(t, true)
	m.Phase, m.Error = RolledBack, "x"
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(r.moves.Update(context.Background(), m))
	must(r.moves.Create(context.Background(), store.EnvMove{ID: BackID(m.ID), EnvID: "e1", FromNode: "b", ToNode: "a", Live: true, Phase: Final, StartedAt: time.Now().Add(time.Second)}))
	r.w.nodes["b"].vols["vol1"] = map[string]string{"old.txt": "old"}
	_, _ = r.f.Run(context.Background(), BackID(m.ID), nil)
	if c := r.env.calls(); len(c) == 0 || c[0] != "stop" {
		t.Fatalf("env calls = %v, want stop first", c)
	}
}

func isMissing(err error) bool {
	return err != nil && strings.Contains(err.Error(), "is missing on the node it is copied from")
}

// Once the data is back on the old node a cancel has nothing left to cancel:
// the old side starts and the target's containers go, whatever the state of
// the job's context. The move ends rolled back and the copy back done.
func TestCancelAfterTheCopyBackStillStartsTheOldSide(t *testing.T) {
	r := newBackRig(t)
	r.env.ctxBound = true
	r.env.onStart = tileThreeFails(r)
	ctx, cancel := context.WithCancelCause(context.Background())
	r.env.beforeStart = func(node string) {
		if node == "a" {
			cancel(errors.New("cancelled")) // the user's cancel lands as the old side starts
		}
	}
	m := r.begin(t, true)
	got, _ := r.f.Run(ctx, m.ID, nil)
	back, err := r.moves.Get(context.Background(), BackID(m.ID))
	if err != nil || back.Phase != Done || got.Phase != RolledBack {
		t.Fatalf("back = %+v (%v), original = %+v", back, err, got)
	}
	if want := []string{"stop", "start b", "stop", "start a", "remove b"}; !slices.Equal(r.env.calls(), want) {
		t.Fatalf("env calls = %v, want %v", r.env.calls(), want)
	}
}

// A copy back an older build started (no partial folder mark) also clears the
// ".~tmp~" folder of rsync directly at the volume root, never one deeper; a
// row of this build never does.
func TestBackCleansTheLegacyRootTempOnlyForOlderRows(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		r := newBackRig(t)
		r.env.onStart = tileThreeFails(r)
		r.f.Legacy = func(context.Context, string) bool { return legacy }
		m := r.begin(t, true)
		if _, err := r.f.Run(context.Background(), m.ID, nil); err == nil {
			t.Fatal("no error")
		}
		var clean string
		for _, s := range r.w.nodes["a"].clients {
			if strings.HasPrefix(s.Cmd[2], "find /data") {
				clean = s.Cmd[2]
			}
		}
		if clean == "" {
			t.Fatal("no clean ran on the old node")
		}
		if got := strings.Contains(clean, "rm -rf '/data/.~tmp~'"); got != legacy {
			t.Fatalf("legacy=%t clean script %q", legacy, clean)
		}
		if strings.Contains(clean, "find /data -type d -name '.~tmp~'") {
			t.Fatalf("a deeper .~tmp~ is searched for: %q", clean)
		}
	}
}

// A copy back left at cleaning only holds its old node's leftovers: a move to
// any other node may begin, one to the leftover node waits.
func TestBeginAllowsAMoveWhileLeftoversSitOnAnotherNode(t *testing.T) {
	r := newBackRig(t)
	ctx := context.Background()
	now := time.Now()
	if err := r.moves.Create(ctx, store.EnvMove{ID: "x-back", EnvID: "e1", FromNode: "b", ToNode: "a", Live: true, Phase: Cleaning, StartedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.f.Begin(ctx, Request{EnvID: "e1", From: "a", To: "b", Live: true}); err == nil || !strings.Contains(err.Error(), "Leftovers on b are not removed yet. Try again in Runs on first.") {
		t.Fatalf("a move to the leftover node = %v", err)
	}
	if _, err := r.f.Begin(ctx, Request{EnvID: "e1", From: "a", To: "c", Live: true}); err != nil && (strings.Contains(err.Error(), "has not finished") || strings.Contains(err.Error(), "Leftovers")) {
		t.Fatalf("a move elsewhere was held: %v", err)
	}
}
