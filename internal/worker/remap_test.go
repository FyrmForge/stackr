package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/stackr/internal/exits"
	"github.com/FyrmForge/stackr/internal/wgapply"
)

// dockerRow is one row of the container list; pinned is the pause's IPAMConfig.
func dockerRow(tile, role, state, network, ip, pinned string) string {
	n := map[string]any{"IPAddress": ip, "IPAMConfig": nil}
	if pinned != "" {
		n["IPAMConfig"] = map[string]string{"IPv4Address": pinned}
	}
	b, _ := json.Marshal(map[string]any{
		"State":           state,
		"Labels":          map[string]string{labelManaged: "true", labelTile: tile, labelRole: role},
		"NetworkSettings": map[string]any{"Networks": map[string]any{network: n}},
	})
	return string(b)
}

func pause(tile, vip string) string { return dockerRow(tile, "pause", "running", "net", vip, vip) }
func replica(tile, ip string) string {
	return dockerRow(tile, "replica", "running", "net", ip, "")
}

func ctrs(t *testing.T, rows ...string) []remapCtr {
	t.Helper()
	var cs []remapCtr
	if err := json.Unmarshal([]byte("["+strings.Join(rows, ",")+"]"), &cs); err != nil {
		t.Fatal(err)
	}
	return cs
}

// naming is the lines of script that name addr.
func naming(script, addr string) (out []string) {
	for _, l := range strings.Split(script, "\n") {
		if f := strings.Fields(l); slices.Contains(f, addr) || slices.Contains(f, addr+"/32") {
			out = append(out, l)
		}
	}
	return out
}

func TestRemapUnchangedIsByteForByte(t *testing.T) {
	got, missing := remap(vipScript, ctrs(t, pause("a", "10.208.1.10"), pause("b", "10.208.1.11"),
		replica("a", "10.208.1.129"), replica("b", "10.208.1.130")))
	if got != vipScript || missing {
		t.Errorf("missing %v:\n%s", missing, got)
	}
}

// Every case here leaves app a with nothing: no DNAT line, no LAN line.
func TestRemapNeverGuesses(t *testing.T) {
	a := replica("a", "10.208.1.130")
	for name, rows := range map[string][]string{
		"unpinned pause":      {dockerRow("a", "pause", "running", "net", "10.208.1.10", ""), a},
		"no pause":            {a},
		"two apps claim it":   {pause("a", "10.208.1.10"), dockerRow("c", "pause", "exited", "net", "", "10.208.1.10"), a},
		"replica not running": {pause("a", "10.208.1.10"), dockerRow("a", "replica", "exited", "net", "10.208.1.130", "")},
		"other network":       {pause("a", "10.208.1.10"), dockerRow("a", "replica", "running", "other", "10.208.1.130", "")},
	} {
		got, missing := remap(vipScript, ctrs(t, rows...))
		if !missing || strings.Contains(got, "--to-destination") || strings.Contains(got, "-j RETURN") {
			t.Errorf("%s: missing %v:\n%s", name, missing, got)
		}
		if !hasLine(got, ":STKR-10.208.1.10 - [0:0]") || !hasLine(got, "-A STACKR-VIP -d 10.208.1.10/32 -j STKR-10.208.1.10") {
			t.Errorf("%s: lost the chain or its jump:\n%s", name, got)
		}
	}
}

// A stopped pause still says, by its pin, whose VIP it is.
func TestRemapPinOfAStoppedPause(t *testing.T) {
	got, _ := remap(vipScript, ctrs(t, dockerRow("a", "pause", "exited", "net", "", "10.208.1.10"), replica("a", "10.208.1.140")))
	if !hasLine(got, "-A STKR-10.208.1.10 -j DNAT --to-destination 10.208.1.140") {
		t.Errorf("not mapped:\n%s", got)
	}
}

const threeScript = `*nat
-A STKR-10.208.1.10 -m statistic --mode random --probability 0.33333 -j DNAT --to-destination 10.208.1.129
-A STKR-10.208.1.10 -m statistic --mode random --probability 0.50000 -j DNAT --to-destination 10.208.1.130
-A STKR-10.208.1.10 -j DNAT --to-destination 10.208.1.131
COMMIT
*filter
-A STACKR-FWD-OWN -s 10.208.1.129/32 -d 192.168.1.10/32 -j RETURN
-A STACKR-FWD-OWN -s 10.208.1.130/32 -d 192.168.1.10/32 -j RETURN
-A STACKR-FWD-OWN -s 10.208.1.131/32 -d 192.168.1.10/32 -j RETURN
-A STACKR-FWD-OWN -s 10.208.1.200/32 -d 192.168.1.10/32 -j RETURN
COMMIT
`

// Fewer replicas than saved: addresses repeat, only a's are named, the last
// rule still takes all that is left. .200 (at its health gate) is dropped.
func TestRemapFewerReplicas(t *testing.T) {
	got, missing := remap(threeScript, ctrs(t, pause("a", "10.208.1.10"), replica("a", "10.208.1.141"), replica("a", "10.208.1.140")))
	want := strings.NewReplacer(".129", ".140", ".130", ".141", ".131", ".140").Replace(threeScript)
	want = strings.Replace(want, "-A STACKR-FWD-OWN -s 10.208.1.200/32 -d 192.168.1.10/32 -j RETURN\n", "", 1)
	if got != want || !missing {
		t.Errorf("missing %v:\n%s", missing, got)
	}
}

// More replicas than saved: the extra one waits for the panel.
func TestRemapMoreReplicas(t *testing.T) {
	got, missing := remap(vipScript, ctrs(t, pause("a", "10.208.1.10"), pause("b", "10.208.1.11"),
		replica("a", "10.208.1.141"), replica("a", "10.208.1.140"), replica("b", "10.208.1.130")))
	if missing || len(naming(got, "10.208.1.141")) != 0 || len(naming(got, "10.208.1.140")) != 5 {
		t.Errorf("missing %v:\n%s", missing, got)
	}
}

func TestFilterSectionKeepsTheControllerLine(t *testing.T) {
	ctl := "-A STACKR-IN -i stackr0 -s 10.250.0.1/32 -p tcp --dport 7443 -j RETURN"
	got, _, err := FilterSection("*filter\n" + ctl + "\n-A STACKR-IN-OWN -s 10.208.1.129/32 -d 10.0.0.1/32 -j RETURN\nCOMMIT\n")
	if err != nil || got != "*filter\n"+ctl+"\nCOMMIT\n" {
		t.Errorf("err %v:\n%s", err, got)
	}
}

// .129 is saved under both VIPs (A's line is stale): it maps to nothing, and
// no order of the map walk, nor a third VIP, brings it back.
func TestRemapAmbiguousAddress(t *testing.T) {
	saved := strings.ReplaceAll(vipScript, "destination 10.208.1.130", "destination 10.208.1.129")
	saved = strings.Replace(saved, "COMMIT", "-A STKR-10.208.1.12 -j DNAT --to-destination 10.208.1.129\nCOMMIT", 1)
	cs := ctrs(t, pause("a", "10.208.1.10"), pause("b", "10.208.1.11"), pause("c", "10.208.1.12"),
		replica("a", "10.208.1.130"), replica("b", "10.208.1.129"), replica("c", "10.208.1.131"))
	for range 50 {
		got, missing := remap(saved, cs)
		if !missing || strings.Contains(got, "--to-destination") || strings.Contains(got, "-j RETURN") {
			t.Fatalf("missing %v:\n%s", missing, got)
		}
	}
}

// Twice under one VIP is not ambiguous.
func TestRemapSameAddressTwiceUnderOneVIP(t *testing.T) {
	line := "-A STKR-10.208.1.10 -j DNAT --to-destination 10.208.1.129"
	got, missing := remap(line+"\n"+line, ctrs(t, pause("a", "10.208.1.10"), replica("a", "10.208.1.140"), replica("a", "10.208.1.141")))
	if missing || strings.Count(got, "--to-destination 10.208.1.14") != 2 {
		t.Errorf("missing %v:\n%s", missing, got)
	}
}

// liveDocker is a container list that can change; "" answers 500.
type liveDocker struct {
	mu    sync.Mutex
	list  string
	query string
	calls int
	ok    int // lists answered
	fail  int // this many first calls answer 500
}

func (d *liveDocker) set(rows ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.list = "[" + strings.Join(rows, ",") + "]"
}

func (d *liveDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	d.query = r.URL.Query().Encode()
	if d.list == "" || d.calls <= d.fail {
		w.WriteHeader(500)
		return
	}
	d.ok++
	_, _ = io.WriteString(w, d.list)
}

func lateServer(t *testing.T, st State, r Runner) (*Server, *liveDocker) {
	t.Helper()
	dir, err := os.MkdirTemp("", "wr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	if err != nil {
		t.Fatal(err)
	}
	d := &liveDocker{}
	srv := &http.Server{Handler: d}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	b, _ := json.Marshal(st)
	if err := os.WriteFile(filepath.Join(dir, "applied.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(Config{DockerSock: ln.Addr().String(), StateDir: dir, Runner: r, DockerUserPoll: time.Millisecond, DockerUserWait: time.Second})
	t.Cleanup(s.Stop)
	s.lateEvery = time.Millisecond
	return s, d
}

func restores(r *fakeRunner) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.stdin)
}

func runLate(t *testing.T, s *Server) <-chan struct{} {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.lateReplicas(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return done
}

func within(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never: " + what)
		}
	}
}

func closed(c <-chan struct{}) func() bool {
	return func() bool {
		select {
		case <-c:
			return true
		default:
			return false
		}
	}
}

func TestLateDockerDownAtStart(t *testing.T) {
	r := &fakeRunner{}
	s, d := lateServer(t, State{Chains: vipScript}, r)
	if err := s.replayState(context.Background()); err != nil {
		t.Fatal(err)
	}
	first := restores(r)
	if len(first) != 1 || strings.Contains(first[0], "--to-destination") || strings.Contains(first[0], "-j RETURN") ||
		!hasLine(first[0], "-A STACKR-VIP -d 10.208.1.10/32 -j STKR-10.208.1.10") {
		t.Fatalf("first restore: %q", first)
	}
	done := runLate(t, s)
	lists := func(n int) func() bool {
		return func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.calls > n }
	}
	within(t, "a few lists", lists(6))
	if n := len(restores(r)); n != 1 {
		t.Fatalf("%d restores with Docker down", n)
	}
	all := []string{pause("a", "10.208.1.10"), pause("b", "10.208.1.11"), replica("a", "10.208.1.130"), replica("b", "10.208.1.129")}
	d.set(all...)
	within(t, "the loop ends", closed(done))
	wantRestored(t, r, "-A STKR-10.208.1.10 -j DNAT --to-destination 10.208.1.130")
	if len(restores(r)) != 2 {
		t.Errorf("restores: %d", len(restores(r)))
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ok != 1 {
		t.Errorf("a changed late pass listed Docker %d times", d.ok)
	}
	if !strings.Contains(d.query, "all=true") || !strings.Contains(d.query, "stackr.managed") {
		t.Errorf("query %q", d.query)
	}
}

func TestLateReplicaArrives(t *testing.T) {
	r := &fakeRunner{}
	s, d := lateServer(t, State{Chains: vipScript}, r)
	d.set(pause("a", "10.208.1.10"), pause("b", "10.208.1.11"), replica("b", "10.208.1.129"))
	if err := s.replayState(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, l := range naming(restores(r)[0], "10.208.1.129") {
		if !strings.HasPrefix(l, "-A STKR-10.208.1.11 ") {
			t.Errorf("b's address in: %q", l)
		}
	}
	done := runLate(t, s)
	within(t, "a few lists", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.calls > 3 })
	if n := len(restores(r)); n != 1 {
		t.Fatalf("restored an unchanged script: %d", n)
	}
	d.set(pause("a", "10.208.1.10"), pause("b", "10.208.1.11"), replica("a", "10.208.1.130"), replica("b", "10.208.1.129"))
	within(t, "the loop ends", closed(done))
	wantRestored(t, r, "-A STKR-10.208.1.10 -j DNAT --to-destination 10.208.1.130")
	if len(restores(r)) != 2 {
		t.Errorf("restores: %d", len(restores(r)))
	}
}

// noInsert fails every jump insert.
type noInsert struct{ *fakeRunner }

func (n noInsert) Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	if slices.Contains(args, "-I") {
		return nil, errors.New("no")
	}
	return n.fakeRunner.Run(ctx, stdin, name, args...)
}

// Also when the push fails after its restore: those rules are live. A replay
// that never completes goes on after the push, without the saved chains.
func TestLatePushStopsTheLoop(t *testing.T) {
	for name, jumps := range map[string]string{"ok": "", "jumps fail": "*filter\n-I INPUT 1 -j STACKR-IN\nCOMMIT\n"} {
		r := &fakeRunner{}
		s, d := lateServer(t, State{Chains: vipScript, Jumps: jumps}, noInsert{r})
		d.set()
		_ = s.replayState(context.Background())
		s.lateEvery = 50 * time.Millisecond
		done := runLate(t, s)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/v1/iptables", strings.NewReader("*nat\nCOMMIT\n")))
		if (w.Code == 204) != (jumps == "") {
			t.Fatalf("%s: code %d", name, w.Code)
		}
		d.set(pause("a", "10.208.1.10"), replica("a", "10.208.1.130"))
		if jumps == "" {
			within(t, "the loop ends", closed(done))
		} else {
			looks := func() (n int) {
				r.mu.Lock()
				defer r.mu.Unlock()
				for _, c := range r.calls {
					if strings.HasSuffix(c, "-S INPUT") {
						n++
					}
				}
				return n
			}
			n := looks()
			within(t, "more tries at the jumps", func() bool { return looks() > n+1 })
			if closed(done)() {
				t.Errorf("%s: the loop ended on an incomplete replay", name)
			}
		}
		if got := restores(r); got[len(got)-1] != "*nat\nCOMMIT\n" {
			t.Errorf("%s: saved rules over pushed ones:\n%s", name, got[len(got)-1])
		}
	}
}

// blockedRunner fails every call containing block until released.
type blockedRunner struct {
	stdinMeshRunner
	block    string
	released atomic.Bool
}

func (r *blockedRunner) Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	if !r.released.Load() && strings.Contains(name+" "+strings.Join(args, " "), r.block) {
		return nil, errors.New("not yet")
	}
	return r.stdinMeshRunner.Run(ctx, stdin, name, args...)
}

// release lets the blocked call through and says how many calls came before.
func (r *blockedRunner) release() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.released.Store(true)
	return len(r.calls)
}

func (r *blockedRunner) since(n int) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.calls[n:], "\n")
}

// countingWG counts the mesh applies.
type countingWG struct {
	wgapply.Recorder
	n atomic.Int32
}

func (w *countingWG) Apply(c wgapply.Config) error {
	w.n.Add(1)
	return w.Recorder.Apply(c)
}

// meshLateServer is a lateServer with a saved mesh spec and every copy up.
func meshLateServer(t *testing.T, st State, r Runner, spec MeshSpec) (*Server, *countingWG) {
	t.Helper()
	s, d := lateServer(t, st, r)
	wg := &countingWG{}
	s.cfg.Mesh = MeshConfig{WG: wg, Pinger: &pingFake{}, LadderEvery: time.Hour, FailoverEvery: time.Hour}
	b, _ := json.Marshal(spec)
	if err := os.WriteFile(s.meshPath(), b, 0o600); err != nil {
		t.Fatal(err)
	}
	d.set(pause("a", "10.208.1.10"), pause("b", "10.208.1.11"), replica("a", "10.208.1.130"), replica("b", "10.208.1.129"))
	return s, wg
}

// A route fails at start and the panel pushes before the next try.
func TestLatePushDoesNotEndAFailedReplay(t *testing.T) {
	r := &blockedRunner{block: "10.209.0.0/16"}
	st := State{Chains: vipScript, Routes: [][]string{{"route", "replace", "10.209.0.0/16", "dev", "wg0"}}}
	s, _ := meshLateServer(t, st, r, meshSpec())
	if err := s.replayState(context.Background()); err == nil {
		t.Fatal("the route did not fail")
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/v1/iptables", strings.NewReader("*nat\nCOMMIT\n")))
	if w.Code != 204 {
		t.Fatalf("push: %d %s", w.Code, w.Body)
	}
	n := r.release()
	within(t, "the loop ends", closed(runLate(t, s)))
	after := r.since(n)
	for _, want := range []string{"ip route replace 10.209.0.0/16 dev wg0", "-I STACKR-NAT 1 -o " + exits.Iface("nx")} {
		if !strings.Contains(after, want) {
			t.Errorf("never applied: %q", want)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.in {
		if strings.Contains(p, "-A STKR-") {
			t.Errorf("saved chains over pushed ones:\n%s", p)
		}
	}
}

// The chains went in with every copy, then DOCKER-USER or the exits failed.
func TestLateRetriesWhatFollowsTheChains(t *testing.T) {
	jumps := "*filter\n-I INPUT 1 -j STACKR-IN\nCOMMIT\n"
	for name, c := range map[string]struct{ block, want string }{
		"DOCKER-USER": {"-n -L DOCKER-USER", "-I INPUT 1 -j STACKR-IN"},
		"exits":       {"ip link add " + exits.Iface("nc"), "ip link add " + exits.Iface("nc")},
	} {
		t.Run(name, func(t *testing.T) {
			r := &blockedRunner{block: c.block}
			s, wg := meshLateServer(t, State{Chains: vipScript, Jumps: jumps}, r, meshSpec())
			s.cfg.DockerUserWait = 10 * time.Millisecond
			if err := s.replayState(context.Background()); err == nil {
				t.Fatal("did not fail")
			}
			// A retry must not sit on the lock for the whole wait.
			s.cfg.DockerUserWait = 2 * time.Minute
			done := runLate(t, s)
			within(t, "more tries", func() bool { return wg.n.Load() > 3 })
			n := r.release()
			within(t, "the loop ends", closed(done))
			if after := r.since(n); !strings.Contains(after, c.want) {
				t.Errorf("never applied %q:\n%s", c.want, after)
			}
			if s.cfg.DockerUserWait != 2*time.Minute {
				t.Errorf("wait left at %v", s.cfg.DockerUserWait)
			}
		})
	}
}

// One exit link keeps failing: the one that works is not torn down again.
func TestLateRepeatKeepsWorkingLinks(t *testing.T) {
	spec := meshSpec()
	bad := spec.Links[0]
	bad.Iface, bad.Port, bad.Table = exits.Iface("ny"), 52002, 1002
	spec.Links = append(spec.Links, bad)
	good := spec.Links[0].Iface
	r := &blockedRunner{block: "ip link add " + bad.Iface}
	s, wg := meshLateServer(t, State{Chains: vipScript}, r, spec)
	if err := s.replayState(context.Background()); err == nil {
		t.Fatal("did not fail")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.lateReplicas(ctx); close(done) }()
	within(t, "several passes", func() bool { return wg.n.Load() > 4 || closed(done)() })
	cancel()
	<-done
	if wg.n.Load() <= 4 {
		t.Fatalf("%d mesh applies", wg.n.Load())
	}
	if n := r.count("ip link add " + good); n != 1 {
		t.Errorf("working link created %d times", n)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	last := 0
	for i, c := range r.calls {
		if strings.HasPrefix(c, "iptables-restore") {
			last = i
		}
	}
	after := strings.Join(r.calls[last:], "\n")
	for _, want := range []string{"-I STACKR-NAT 1 -o " + good, "-A STACKR-XN -i " + good + " -j DROP", "-I STACKR-RAW 1 -i " + good} {
		if !strings.Contains(after, want) {
			t.Errorf("rule gone after the last pass: %q", want)
		}
	}
}

// A newer mesh from the controller that failed halfway is not saved: a retry
// must not put the older saved one over it.
func TestLateKeepsANewerMesh(t *testing.T) {
	r := &blockedRunner{block: "ip link add " + exits.Iface("nc")}
	s, wg := meshLateServer(t, State{}, r, meshSpec())
	if err := s.replayState(context.Background()); err == nil {
		t.Fatal("did not fail")
	}
	if err := s.ApplyMesh(context.Background(), meshSpec()); err == nil {
		t.Fatal("push did not fail")
	}
	n := wg.n.Load()
	within(t, "the loop ends", closed(runLate(t, s)))
	if got := wg.n.Load(); got != n {
		t.Errorf("the saved mesh was applied %d times over the newer one", got-n)
	}
	// A push that goes through is the saved one again.
	r.release()
	if err := s.ApplyMesh(context.Background(), meshSpec()); err != nil {
		t.Fatal(err)
	}
	n = wg.n.Load()
	if err := s.replayState(context.Background()); err != nil || wg.n.Load() != n+1 {
		t.Errorf("err %v, %d applies", err, wg.n.Load()-n)
	}
}

// A link taken away and put back is created again.
func TestMeshBuildsATornDownLinkAgain(t *testing.T) {
	s, run, _ := newMeshServer(t, t.TempDir(), &pingFake{})
	bare := meshSpec()
	bare.Links, bare.Ladders = nil, nil
	for _, spec := range []MeshSpec{meshSpec(), bare, meshSpec()} {
		if err := s.ApplyMesh(context.Background(), spec); err != nil {
			t.Fatal(err)
		}
	}
	if n := run.count("ip link add " + exits.Iface("nx")); n != 2 {
		t.Errorf("created %d times", n)
	}
}

func TestLateNothingToWaitFor(t *testing.T) {
	s, d := lateServer(t, State{}, &fakeRunner{})
	if err := s.replayState(context.Background()); err != nil {
		t.Fatal(err)
	}
	within(t, "the loop ends", closed(runLate(t, s)))
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.calls != 0 {
		t.Errorf("%d lists", d.calls)
	}
}

// failOnceWG fails the first apply only.
type failOnceWG struct{ calls atomic.Int32 }

func (w *failOnceWG) Apply(context.Context, []byte) error {
	if w.calls.Add(1) == 1 {
		return errors.New("not yet")
	}
	return nil
}

func TestLateReplayFailedBeforeTheChains(t *testing.T) {
	r := &fakeRunner{}
	s, d := lateServer(t, State{Chains: vipScript, WG: json.RawMessage(`{}`)}, r)
	s.cfg.WG = &failOnceWG{}
	d.set(pause("a", "10.208.1.10"), pause("b", "10.208.1.11"), replica("a", "10.208.1.130"), replica("b", "10.208.1.129"))
	if err := s.replayState(context.Background()); err == nil {
		t.Fatal("wg did not fail")
	}
	within(t, "the loop ends", closed(runLate(t, s)))
	wantRestored(t, r, "-A STKR-10.208.1.10 -j DNAT --to-destination 10.208.1.130",
		"-A STKR-10.208.1.11 -j DNAT --to-destination 10.208.1.129")
}

// stdinMeshRunner is a meshRunner that keeps what was piped in.
type stdinMeshRunner struct {
	meshRunner
	in []string
}

func (r *stdinMeshRunner) Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	if stdin != nil {
		r.mu.Lock()
		r.in = append(r.in, string(stdin))
		r.mu.Unlock()
	}
	return r.meshRunner.Run(ctx, stdin, name, args...)
}

// A push that got in first is not overwritten; all else is still replayed.
func TestReplayAfterPushKeepsThePushedChains(t *testing.T) {
	r := &stdinMeshRunner{}
	s, d := lateServer(t, State{Chains: vipScript, Jumps: "*filter\n-I INPUT 1 -j STACKR-IN\nCOMMIT\n"}, r)
	s.cfg.Mesh = MeshConfig{WG: &wgapply.Recorder{}, Pinger: &pingFake{}, LadderEvery: time.Hour, FailoverEvery: time.Hour}
	b, _ := json.Marshal(meshSpec())
	if err := os.WriteFile(s.meshPath(), b, 0o600); err != nil {
		t.Fatal(err)
	}
	d.set(pause("a", "10.208.1.10"), replica("a", "10.208.1.130"))
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/v1/iptables", strings.NewReader("*nat\nCOMMIT\n")))
	if w.Code != 204 {
		t.Fatalf("push: %d %s", w.Code, w.Body)
	}
	r.mu.Lock()
	n := len(r.calls)
	r.mu.Unlock()
	if err := s.replayState(context.Background()); err != nil {
		t.Fatal(err)
	}
	within(t, "the loop ends", closed(runLate(t, s)))
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.in {
		if strings.Contains(p, "-A STKR-") {
			t.Errorf("saved chains over pushed ones:\n%s", p)
		}
	}
	after := strings.Join(r.calls[n:], "\n")
	for _, want := range []string{"-I INPUT 1 -j STACKR-IN", "-I STACKR-NAT 1 -o " + exits.Iface("nx")} {
		if !strings.Contains(after, want) {
			t.Errorf("replay did not apply %q", want)
		}
	}
}

func TestReplayRetriesTheListBeforeTheFirstRestore(t *testing.T) {
	r := &fakeRunner{}
	s, d := lateServer(t, State{Chains: vipScript}, r)
	d.fail = 2
	d.set(pause("a", "10.208.1.10"), pause("b", "10.208.1.11"), replica("a", "10.208.1.130"), replica("b", "10.208.1.129"))
	if err := s.replayState(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := restores(r)
	if len(got) != 1 || !hasLine(got[0], "-A STKR-10.208.1.10 -j DNAT --to-destination 10.208.1.130") {
		t.Fatalf("restores: %q", got)
	}
	// A later replay that Docker does not answer leaves what is in.
	d.mu.Lock()
	d.list = ""
	n := d.calls
	d.mu.Unlock()
	// It asks once: what is in stays, so there is nothing to hold mu for.
	defer func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.calls != n+1 {
			t.Errorf("a later replay listed %d times", d.calls-n)
		}
	}()
	if err := s.replayState(context.Background()); err == nil || len(restores(r)) != 1 {
		t.Fatalf("err %v, %d restores", err, len(restores(r)))
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// An app gone for good: 15 quick passes, then one look per 30 s.
func TestLateBacksOff(t *testing.T) {
	s, _ := lateServer(t, State{Chains: vipScript}, &fakeRunner{})
	list := "[" + strings.Join([]string{pause("a", "10.208.1.10"), pause("b", "10.208.1.11"), replica("b", "10.208.1.129")}, ",") + "]"
	synctest.Test(t, func(t *testing.T) {
		var lists atomic.Int32
		// No real socket: it would not block durably in the bubble.
		s.docker = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			lists.Add(1)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(list))}, nil
		})}
		s.lateEvery = 2 * time.Second
		if err := s.replayState(t.Context()); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { s.lateReplicas(ctx); close(done) }()
		defer func() { cancel(); <-done }()
		for _, at := range []struct {
			sleep time.Duration
			lists int32
		}{{31 * time.Second, 16}, {270 * time.Second, 25}} {
			time.Sleep(at.sleep)
			synctest.Wait()
			if n := lists.Load(); n != at.lists {
				t.Errorf("after %v more: %d lists, want %d", at.sleep, n, at.lists)
			}
		}
	})
}

// The restore of a late replay empties the chains the exits have rules in.
func TestLateReplicaKeepsExitRules(t *testing.T) {
	r := &meshRunner{}
	s, d := lateServer(t, State{Chains: vipScript}, r)
	s.cfg.Mesh = MeshConfig{WG: &wgapply.Recorder{}, Pinger: &pingFake{}, LadderEvery: time.Hour, FailoverEvery: time.Hour}
	b, _ := json.Marshal(meshSpec())
	if err := os.WriteFile(s.meshPath(), b, 0o600); err != nil {
		t.Fatal(err)
	}
	d.set(pause("a", "10.208.1.10"), pause("b", "10.208.1.11"), replica("b", "10.208.1.129"))
	if err := s.replayState(context.Background()); err != nil {
		t.Fatal(err)
	}
	d.set(pause("a", "10.208.1.10"), pause("b", "10.208.1.11"), replica("a", "10.208.1.130"), replica("b", "10.208.1.129"))
	within(t, "the loop ends", closed(runLate(t, s)))
	r.mu.Lock()
	defer r.mu.Unlock()
	last := 0
	for i, c := range r.calls {
		if strings.HasPrefix(c, "iptables-restore") {
			last = i
		}
	}
	if !strings.Contains(strings.Join(r.calls[last:], "\n"), "-I STACKR-NAT 1 -o "+exits.Iface("nx")) {
		t.Errorf("exit rule not put back after the last restore:\n%s", strings.Join(r.calls[last:], "\n"))
	}
}

// Jumps, exits and the fence name no replica: a silent Docker does not hold
// them back, so a push that ends the loop leaves them in place.
func TestLateDockerDownKeepsExitsAndFence(t *testing.T) {
	r := &meshRunner{}
	s, _ := lateServer(t, State{Chains: vipScript, Jumps: "*filter\n-I INPUT 1 -j STACKR-IN\nCOMMIT\n"}, r)
	s.cfg.Mesh = MeshConfig{WG: &wgapply.Recorder{}, Pinger: &pingFake{}, LadderEvery: time.Hour, FailoverEvery: time.Hour}
	spec := meshSpec()
	spec.NoUplink = []string{"10.213.1.0/24"}
	b, _ := json.Marshal(spec)
	if err := os.WriteFile(s.meshPath(), b, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = s.replayState(context.Background())
	nat := "-I STACKR-NAT 1 -o " + exits.Iface("nx")
	for _, want := range []string{nat, "-A STACKR-FENCE -s 10.213.1.0/24 -o eth0 -j DROP", "-I INPUT 1 -j STACKR-IN"} {
		if r.count(want) == 0 {
			t.Errorf("not applied at once: %q", want)
		}
	}
	done := runLate(t, s)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/v1/iptables", strings.NewReader("*nat\nCOMMIT\n")))
	if w.Code != 204 {
		t.Fatalf("push: %d %s", w.Code, w.Body)
	}
	within(t, "the loop ends", closed(done))
	r.mu.Lock()
	defer r.mu.Unlock()
	last := 0
	for i, c := range r.calls {
		if strings.HasPrefix(c, "iptables-restore") {
			last = i
		}
	}
	if !strings.Contains(strings.Join(r.calls[last:], "\n"), nat) {
		t.Errorf("exit rule gone after the push:\n%s", strings.Join(r.calls[last:], "\n"))
	}
}
