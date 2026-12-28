package worker

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	"github.com/FyrmForge/stackr/internal/exits"
	"github.com/FyrmForge/stackr/internal/mesh"
	"github.com/FyrmForge/stackr/internal/wgapply"
)

// MeshSpec is POST /v1/mesh: everything the controller wants this node's mesh
// and exits to be, as one whole state. The node's private keys never travel;
// the worker makes them (wg.key, exit.key in the state dir) and GET /v1/mesh
// reports the public halves.
type MeshSpec struct {
	Iface      string // wg interface, mesh.Iface when empty
	Address    netip.Prefix
	ListenPort int
	Peers      []mesh.Peer
	// Links are the exits this node routes over, Serves the nodes this node is
	// an exit for. KeyFile and Uplink may be empty: the worker fills them.
	Links   []exits.Link
	Serves  []exits.Serve
	Ladders []LadderSpec
	// NoUplink are the env subnets of a node without egress. Together with the
	// ranges of forced exits (forcedSources) the worker drops whatever of theirs
	// would leave by the uplink (exits.Fence). An old controller sends none, so
	// only the forced ranges are fenced then.
	NoUplink []string `json:",omitempty"`
	// Controller is the controller's mesh listener,
	// https://<controller transit>:<panel port>, where the node cert renews
	// over the tunnel. "" on the controller itself.
	Controller string `json:",omitempty"`
	// Panel is the panel's public URL, where the worker recovers its spec
	// when the controller goes quiet. "" on the controller itself.
	Panel string `json:",omitempty"`
	// TrustRoots is the cluster's trust list, one PEM root each: the current
	// root, and the previous one while a rollover runs. The worker trusts
	// exactly these (the worker owns applying it). Empty = the controller does
	// not send one (an old controller, or the controller's own spec): keep
	// the CA file from join.
	TrustRoots []string `json:",omitempty"`
	// ControllerSerials is the allow list of controller cert serials (hex):
	// the worker accepts a controller only when its cert's serial is listed.
	// Empty = no allow list, any controller cert from a trusted root.
	ControllerSerials []string `json:",omitempty"`
	// Hold marks a saved spec whose ladder sources are held at boot. Only the
	// worker that lifts the hold sets it, in MeshFile.
	Hold bool `json:"hold,omitempty"`
}

// LadderSpec is one subject (env subnets that share a ladder) and its rungs.
type LadderSpec struct {
	Subject exits.Subject
	Rungs   []exits.Rung
}

// MeshInfo is GET /v1/mesh.
type MeshInfo struct {
	WGPublic   string
	ExitPublic string
	Ladders    []LadderStatus
}

type LadderStatus struct {
	Sources []string
	State   exits.State
}

// MeshConfig is the node-side kernel boundary of the mesh.
type MeshConfig struct {
	WG            wgapply.Applier // wgapply.Kernel{} or a *wgapply.Recorder; nil = /v1/mesh answers 501
	Pinger        exits.Pinger    // nil = `ping -I iface -c1 -W2 target` through Config.Runner
	FailoverEvery time.Duration   // 0 = 15s
	LadderEvery   time.Duration   // 0 = 5s
	ReassertEvery time.Duration   // 0 = 30s; re-adds exit rules a chain rebuild flushed
	// WGPort is the UDP port this node's mesh listens on, reported in its
	// facts so the controller plans it; 0 = mesh.DefaultPort.
	WGPort int
}

type runningLadder struct {
	spec   LadderSpec
	l      *exits.Ladder
	cancel context.CancelFunc
	done   chan struct{}
}

type meshState struct {
	fo      *wgapply.Failover
	applied *MeshSpec // the last good apply, key files and uplink filled in
	ladders map[int]*runningLadder
	// dirty are the links and serves built or torn down since applied, by
	// iface, the newest entry of each.
	dirty map[string]interface{ Down() []exits.Step }
	reMu  sync.Mutex
	// fence is the applied exits.Fence; zero = none. fenceSure says the kernel
	// holds exactly that fence: false after a restart or a failed step.
	fence     exits.Fence
	fenceSure bool
	fenceLost bool // the upkeep failed to put it back: the next apply writes it again
	// replySure says the port reply rules are in (exits.PortReplies).
	replySure bool
	// legacyGone is set once the pre-stackr0 wg0 was checked for.
	legacyGone bool
}

// MeshFile in the state dir is the last applied mesh spec, replayed at
// start; the installer writes the first one from the join answer.
const MeshFile = "mesh.json"

func (s *Server) meshPath() string { return filepath.Join(s.cfg.StateDir, MeshFile) }

// loadKey reads a base64 WireGuard private key file, making it (0600) when
// missing, and returns it with its public key.
func loadKey(path string) (priv, pub string, err error) {
	b, err := os.ReadFile(path)
	var k wgtypes.Key
	switch {
	case err == nil:
		k, err = wgtypes.ParseKey(strings.TrimSpace(string(b)))
	case errors.Is(err, os.ErrNotExist):
		if k, err = wgtypes.GeneratePrivateKey(); err == nil {
			if err = os.MkdirAll(filepath.Dir(path), 0o700); err == nil {
				err = os.WriteFile(path, []byte(k.String()+"\n"), 0o600)
			}
		}
	}
	if err != nil {
		return "", "", fmt.Errorf("worker: key %s: %w", path, err)
	}
	return k.String(), k.PublicKey().String(), nil
}

// EnsureWGKey makes the node's WireGuard key in stateDir when missing and
// returns its public half: the installer needs it for the join request
// before any worker runs.
func EnsureWGKey(stateDir string) (string, error) {
	_, pub, err := loadKey(filepath.Join(stateDir, "wg.key"))
	return pub, err
}

func (s *Server) wgKeyPath() string   { return filepath.Join(s.cfg.StateDir, "wg.key") }
func (s *Server) exitKeyPath() string { return filepath.Join(s.cfg.StateDir, "exit.key") }

func (s *Server) exitRunner() exits.Runner {
	return exits.RunnerFunc(func(ctx context.Context, argv []string) error {
		out, err := s.cfg.Runner.Run(ctx, nil, argv[0], argv[1:]...)
		if err != nil {
			return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	})
}

type execPinger struct{ r Runner }

func (p execPinger) Ping(ctx context.Context, r exits.Rung) error {
	args := []string{"-c1", "-W2", r.Target}
	if r.Iface != "" {
		args = append([]string{"-I", r.Iface}, args...)
	}
	out, err := p.r.Run(ctx, nil, "ping", args...)
	if err != nil {
		return pingErr(out, err)
	}
	return nil
}

// pingErr is a failed ping in one line for the ladder's reason: "no reply to
// ping" when it ran and nothing came back, else ping's last line of output.
func pingErr(out []byte, err error) error {
	s := strings.TrimSpace(string(out))
	if strings.Contains(s, "100% packet loss") {
		return errors.New("no reply to ping")
	}
	if s == "" {
		return fmt.Errorf("ping: %w", err)
	}
	return errors.New(s[strings.LastIndexByte(s, '\n')+1:])
}

func (s *Server) pinger() exits.Pinger {
	if s.cfg.Mesh.Pinger != nil {
		return s.cfg.Mesh.Pinger
	}
	return execPinger{s.cfg.Runner}
}

func dur(v, d time.Duration) time.Duration {
	if v <= 0 {
		return d
	}
	return v
}

// uplink is the interface of the default route, for an exit's MASQUERADE.
func (s *Server) uplink(ctx context.Context) (string, error) {
	out, err := s.cfg.Runner.Run(ctx, nil, "ip", "-o", "route", "get", "1.1.1.1")
	if err != nil {
		return "", fmt.Errorf("uplink: %w: %s", err, out)
	}
	f := strings.Fields(string(out))
	for i, w := range f {
		if w == "dev" && i+1 < len(f) {
			return f[i+1], nil
		}
	}
	return "", fmt.Errorf("uplink: no dev in %q", out)
}

// ApplyMesh makes the node match spec and saves it for replay. The ladders'
// first tick runs before it returns, so a caller that starts containers after
// it never sees a subject that is not routed yet. Safe to repeat: unchanged
// links and ladders are left alone. The controller's own node calls this in
// process.
func (s *Server) ApplyMesh(ctx context.Context, spec MeshSpec) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.applyTrust(spec.TrustRoots, spec.ControllerSerials); err != nil {
		return err
	}
	if err := s.meshNet(spec); err != nil {
		return err
	}
	if err := s.meshExits(ctx, spec); err != nil {
		return err
	}
	spec.Hold = true
	b, _ := json.Marshal(spec)
	return writeAtomic(s.meshPath(), b)
}

// meshNet is the wg interface and the failover.
func (s *Server) meshNet(spec MeshSpec) error {
	if s.cfg.Mesh.WG == nil {
		return errNoWG
	}
	priv, _, err := loadKey(s.wgKeyPath())
	if err != nil {
		return err
	}
	iface := spec.Iface
	if iface == "" {
		iface = mesh.Iface
	}
	if !s.mesh.legacyGone {
		// Before stackr0 the mesh was wg0: drop it if it is ours, so the old
		// and new tunnels never fight over the peers. A user's own wg0 stays.
		if gone, err := s.cfg.Mesh.WG.RemoveOwned(mesh.LegacyIface, priv); err != nil {
			slog.Warn("worker: remove old wg0", "err", err)
		} else {
			s.mesh.legacyGone = true
			if gone {
				slog.Info("worker: removed the old wg0 mesh interface")
			}
		}
	}
	if err := s.cfg.Mesh.WG.Apply(wgapply.Config{Iface: iface, PrivateKey: priv,
		// The node's own port wins over a saved or pushed spec: a spec saved
		// before a port change would otherwise strand the node off the mesh.
		ListenPort: cmp.Or(s.cfg.Mesh.WGPort, mesh.DefaultPort), Address: spec.Address, Peers: spec.Peers}); err != nil {
		return err
	}
	if s.mesh.fo == nil {
		s.mesh.fo = &wgapply.Failover{A: s.cfg.Mesh.WG, Iface: iface}
		go s.mesh.fo.Run(s.ctx, dur(s.cfg.Mesh.FailoverEvery, 15*time.Second), func(err error) {
			slog.Warn("worker: wg failover", "err", err)
		})
	}
	s.mesh.fo.Reset(spec.Peers)
	return nil
}

// meshExits brings links, serves and ladders to spec. Only what changed since
// the last good apply is rebuilt (Up deletes and recreates the interface).
func (s *Server) meshExits(ctx context.Context, spec MeshSpec) error {
	run := s.exitRunner()
	if len(spec.Links)+len(spec.Serves)+len(spec.Ladders) > 0 {
		if _, _, err := loadKey(s.exitKeyPath()); err != nil {
			return err
		}
	}
	var uplink string
	links := append([]exits.Link(nil), spec.Links...)
	for i := range links {
		if links[i].KeyFile == "" {
			links[i].KeyFile = s.exitKeyPath()
		}
	}
	serves := append([]exits.Serve(nil), spec.Serves...)
	for i := range serves {
		if serves[i].KeyFile == "" {
			serves[i].KeyFile = s.exitKeyPath()
		}
		if serves[i].Uplink == "" {
			if uplink == "" {
				var err error
				if uplink, err = s.uplink(ctx); err != nil {
					return err
				}
			}
			serves[i].Uplink = uplink
		}
	}
	// The first apply of this process (a restart, the panel's own node after
	// an upgrade) knows nothing it built: everything is built again, and the
	// saved spec says what the last run left behind for teardown.
	prev, fresh := s.mesh.applied, s.mesh.applied == nil
	if fresh {
		if prev, _ = s.savedMesh(); prev == nil {
			prev = &MeshSpec{}
		}
	}

	want := map[int]LadderSpec{}
	for _, l := range spec.Ladders {
		want[l.Subject.PrefBase] = l
	}
	// What this apply builds or tears down stays dirty until a good one: a
	// failed apply may leave it half built.
	dirty := map[string]interface{ Down() []exits.Step }{} // kept once the hold is in
	maps.Copy(dirty, s.mesh.dirty)
	for _, l := range slices.Concat(prev.Links, links) {
		same := func(o exits.Link) bool { return reflect.DeepEqual(o, l) }
		if !slices.ContainsFunc(prev.Links, same) || !slices.ContainsFunc(links, same) {
			dirty[l.Iface] = l
		}
	}
	for _, v := range slices.Concat(prev.Serves, serves) {
		same := func(o exits.Serve) bool { return reflect.DeepEqual(o, v) }
		if !slices.ContainsFunc(prev.Serves, same) || !slices.ContainsFunc(serves, same) {
			dirty[v.Iface] = v
		}
	}
	// The env ranges this apply leaves without their own line.
	fenced := slices.Compact(slices.Sorted(slices.Values(slices.Concat(spec.NoUplink, forcedSources(spec.Ladders)))))
	// One restore puts in every range that must be blocked and lets out every
	// range that need not be, before anything moves. It does not depend on what
	// an earlier failed apply left. A missing DOCKER-USER fails it: tryHold
	// makes the chain, and the call at the end works.
	fenceErr := s.meshFence(ctx, run, fenced)
	if fenceErr != nil {
		slog.Warn("worker: exit fence", "err", fenceErr) // tried again at the end
	}
	// Held until the end of this apply: what it routes anew (all of it on a
	// first apply) or takes the rules or the link from under, not all of them,
	// one silent exit would cut every env. The hold leaves out ladders with an
	// own line rung.
	hold := &MeshSpec{Hold: true}
	for _, l := range spec.Ladders {
		rl := s.mesh.ladders[l.Subject.PrefBase]
		if rl == nil || !reflect.DeepEqual(rl.spec, l) ||
			slices.ContainsFunc(l.Rungs, func(r exits.Rung) bool { return dirty[r.Iface] != nil }) {
			hold.Ladders = append(hold.Ladders, l)
		}
	}
	for _, l := range prev.Ladders {
		_, ok := want[l.Subject.PrefBase]
		if !ok && slices.ContainsFunc(forcedSources([]LadderSpec{{Subject: l.Subject}}), func(src string) bool {
			return slices.Contains(fenced, src)
		}) {
			hold.Ladders = append(hold.Ladders, l)
		}
	}
	if fenceErr != nil { // no block to rely on: hold all it would cover
		hold.Ladders = []LadderSpec{{Subject: exits.Subject{Sources: fenced}}}
	}
	// A hold a failed apply left is taken away when this one holds nothing: the
	// envs it cut may use their line now.
	if fenceErr == nil && holdScript(hold) == "" {
		if err := s.liftHold(ctx); err != nil {
			slog.Warn("worker: lift exit hold", "err", err)
		}
	}
	// No hold, no change: the old links and rules stay and the next apply tries
	// again. DOCKER-USER is made here when Docker has not yet, as at boot.
	// An empty hold runs nothing.
	if err := s.tryHold(ctx, hold, true); err != nil {
		return fmt.Errorf("hold forced exit traffic: %w", err)
	}
	s.mesh.dirty = dirty

	// Stop what changed or went and clear its rules before links move.
	for base, rl := range s.mesh.ladders {
		if w, ok := want[base]; ok && reflect.DeepEqual(w, rl.spec) {
			continue
		}
		rl.cancel()
		<-rl.done
		if _, ok := want[base]; !ok {
			if err := exits.Apply(ctx, run, rl.spec.Subject.Clear()); err != nil {
				return err
			}
		}
		delete(s.mesh.ladders, base)
	}

	oldL, oldS := map[string]exits.Link{}, map[string]exits.Serve{}
	for _, l := range prev.Links {
		oldL[l.Iface] = l
	}
	for _, v := range prev.Serves {
		oldS[v.Iface] = v
	}
	// What went is torn down first: a renamed interface frees its port and
	// name before its successor binds them. An interface name torn down is
	// built again even when its own entry did not change.
	gone := map[string]bool{}
	for _, l := range oldL {
		if !slices.ContainsFunc(links, func(n exits.Link) bool { return n.Iface == l.Iface }) {
			_ = exits.Apply(ctx, run, l.Down())
			gone[l.Iface] = true
		}
	}
	for _, v := range oldS {
		if !slices.ContainsFunc(serves, func(n exits.Serve) bool { return n.Iface == v.Iface }) {
			_ = exits.Apply(ctx, run, v.Down())
			gone[v.Iface] = true
		}
	}
	// What only a failed apply added and spec no longer has goes too.
	for iface, d := range s.mesh.dirty {
		_, wasL := oldL[iface]
		_, wasS := oldS[iface]
		if !wasL && !wasS && !slices.ContainsFunc(links, func(l exits.Link) bool { return l.Iface == iface }) &&
			!slices.ContainsFunc(serves, func(v exits.Serve) bool { return v.Iface == iface }) {
			_ = exits.Apply(ctx, run, d.Down())
		}
	}
	for _, l := range links {
		if o, ok := oldL[l.Iface]; ok && !fresh && !gone[l.Iface] && s.mesh.dirty[l.Iface] == nil && reflect.DeepEqual(o, l) {
			continue
		}
		steps, err := l.Up()
		if err == nil {
			err = exits.Apply(ctx, run, steps)
		}
		if err != nil {
			return err
		}
	}
	for _, v := range serves {
		if o, ok := oldS[v.Iface]; ok && !fresh && !gone[v.Iface] && s.mesh.dirty[v.Iface] == nil && reflect.DeepEqual(o, v) {
			continue
		}
		steps, err := v.Up()
		if err == nil {
			err = exits.Apply(ctx, run, steps)
		}
		if err != nil {
			return err
		}
	}

	if len(spec.Ladders) > 0 && !s.mesh.replySure {
		s.putReplies(ctx, run)
	}
	// The first tick of every new ladder runs here, before the caller starts
	// containers on this node.
	if s.mesh.ladders == nil {
		s.mesh.ladders = map[int]*runningLadder{}
	}
	for _, w := range spec.Ladders {
		if s.mesh.ladders[w.Subject.PrefBase] != nil {
			continue
		}
		l := exits.NewLadder(w.Subject, w.Rungs, run, s.pinger())
		tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		_, err := l.Tick(tctx)
		cancel()
		if err != nil {
			return fmt.Errorf("ladder %v: %w", w.Subject.Sources, err)
		}
		lctx, lcancel := context.WithCancel(s.ctx)
		rl := &runningLadder{spec: w, l: l, cancel: lcancel, done: make(chan struct{})}
		go func() {
			defer close(rl.done)
			l.Loop(lctx, dur(s.cfg.Mesh.LadderEvery, 5*time.Second), func(err error) {
				slog.Warn("worker: exit ladder", "sources", w.Subject.Sources, "err", err)
			})
		}()
		s.mesh.ladders[w.Subject.PrefBase] = rl
	}
	if fresh {
		// Only now, so no env still routed by the last run's rules loses
		// them before its new ladder has routed it.
		_ = exits.Apply(ctx, run, staleRules(prev.Ladders, spec.Ladders))
	}
	if err := s.meshFence(ctx, run, fenced); err != nil {
		return err
	}
	// Last: every exit rule is in, so the boot hold can go.
	if err := s.liftHold(ctx); err != nil {
		return err
	}
	cp := spec
	cp.Links, cp.Serves = links, serves
	s.mesh.applied, s.mesh.dirty = &cp, nil
	return nil
}

// putHold puts the boot hold in again, for a boot unit that failed. A failure
// is logged only: stopping here would leave the exits unset.
func (s *Server) putHold(ctx context.Context, spec *MeshSpec) {
	if err := s.tryHold(ctx, spec, false); err != nil {
		slog.Error("worker: hold forced exit traffic", "err", err)
	}
}

func (s *Server) tryHold(ctx context.Context, spec *MeshSpec, create bool) error {
	_, err := PutHold(ctx, func(ctx context.Context, stdin, name string, args ...string) error {
		out, err := s.cfg.Runner.Run(ctx, []byte(stdin), name, args...)
		if err != nil {
			return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}, spec, create)
	return err
}

// liftHold takes the boot hold away, jump and chain, so no jump of ours has to
// share the top of DOCKER-USER with it afterwards.
func (s *Server) liftHold(ctx context.Context) error {
	if s.cfg.Runner == nil {
		return nil // no commands, nothing was ever held
	}
	ipt := func(args ...string) []byte {
		out, _ := s.cfg.Runner.Run(ctx, nil, "iptables", append([]string{"-w", "5"}, args...)...)
		return out
	}
	// each fails when there is nothing to take away
	ipt("-D", "DOCKER-USER", "-j", HoldChain)
	ipt("-F", HoldChain)
	ipt("-X", HoldChain)
	// read back: a jump that stayed would drop these apps' internet for good
	if strings.Contains(string(ipt("-S", "DOCKER-USER")), "-j "+HoldChain) {
		return errors.New("worker: the exit hold is still in place")
	}
	return nil
}

// staleRules deletes the ip rules of the old ladders that no current
// ladder holds (two priorities per source from its PrefBase).
func staleRules(old, cur []LadderSpec) []exits.Step {
	prefs := func(ls []LadderSpec) []int {
		var out []int
		for _, l := range ls {
			for i := range 2 * len(l.Subject.Sources) {
				out = append(out, l.Subject.PrefBase+i)
			}
		}
		return out
	}
	keep := prefs(cur)
	var st []exits.Step
	for _, p := range prefs(old) {
		if !slices.Contains(keep, p) {
			st = append(st, exits.Step{Argv: []string{"ip", "rule", "del", "pref", strconv.Itoa(p)}, IgnoreErr: true})
		}
	}
	return st
}

// putReplies puts the port reply rules in. A failure is logged and tried again
// by the upkeep: the exits and the fence do not wait for it. They stay
// until uninstall: without a ladder they change nothing.
func (s *Server) putReplies(ctx context.Context, run exits.Runner) {
	if s.cfg.Runner == nil {
		return
	}
	if err := exits.Apply(ctx, run, exits.PortReplies(mesh.Supernet.String())); err != nil {
		slog.Error("worker: port replies", "err", err)
		return
	}
	out, err := s.cfg.Runner.Run(ctx, nil, "ip", "rule", "show")
	if err != nil || !strings.Contains(string(out), fmt.Sprintf("fwmark %#x lookup main", exits.ReplyMark)) {
		slog.Error("worker: port replies: the kernel does not list the rule", "err", err)
		return
	}
	s.mesh.replySure = true
}

// putFence restores the fence chain from want in one step, then puts its
// jump in. The callers decide what fenceSure says.
func (s *Server) putFence(ctx context.Context, run exits.Runner, want exits.Fence) error {
	script, jump, err := want.Up()
	if err != nil {
		return err
	}
	if out, err := s.cfg.Runner.Run(ctx, []byte(script), "iptables-restore", "-w", "5", "--noflush"); err != nil {
		return fmt.Errorf("fence: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return exits.Apply(ctx, run, []exits.Step{jump})
}

// meshFence brings the uplink fence to the wanted env subnets. It runs before
// the hold and the links, and again at the end of an apply. The chain is
// replaced by one restore, so a range is never without its drop in between.
func (s *Server) meshFence(ctx context.Context, run exits.Runner, noUplink []string) error {
	if len(noUplink) == 0 {
		if (s.mesh.fenceSure && len(s.mesh.fence.Sources) == 0) || s.cfg.Runner == nil {
			return nil // no commands, nothing to take down
		}
		s.mesh.fenceSure = false
		_ = exits.Apply(ctx, run, exits.Fence{}.Down())
		// read back: a jump that stayed would keep the old block in place
		out, err := s.cfg.Runner.Run(ctx, nil, "iptables", "-w", "5", "-S")
		if err != nil {
			return fmt.Errorf("fence: read back: %w", err)
		}
		if slices.Contains(strings.Split(string(out), "\n"), "-A DOCKER-USER -j "+exits.FenceChain) {
			return fmt.Errorf("fence: the jump is still in place")
		}
		s.mesh.fence, s.mesh.fenceSure = exits.Fence{}, true
		return nil
	}
	up, err := s.uplink(ctx)
	if err != nil {
		return err
	}
	want := exits.Fence{Sources: noUplink, Uplink: up}
	if s.mesh.fenceSure && !s.mesh.fenceLost && reflect.DeepEqual(want, s.mesh.fence) {
		return nil
	}
	s.mesh.fenceSure = false
	if err := s.putFence(ctx, run, want); err != nil {
		return err
	}
	s.mesh.fence, s.mesh.fenceSure, s.mesh.fenceLost = want, true, false
	return nil
}

// reassert re-adds the iptables rules of every applied link and serve. The
// controller's chain rebuild redeclares STACKR-NAT, STACKR-RAW and
// STACKR-XN, which empties them; the steps that carry a check are exactly the
// idempotent rule adds, so the links themselves are not touched.
func (s *Server) reassert(ctx context.Context) error {
	s.mesh.reMu.Lock()
	defer s.mesh.reMu.Unlock()
	a := s.mesh.applied
	if a == nil {
		return nil
	}
	// The block first, whole: a reload of the firewall can empty it. The rest
	// does not wait for it.
	var fenceErr error
	if s.mesh.fenceSure && len(s.mesh.fence.Sources) > 0 {
		fenceErr = s.putFence(ctx, s.exitRunner(), s.mesh.fence)
		s.mesh.fenceLost = fenceErr != nil
	}
	var steps []exits.Step
	for _, l := range a.Links {
		up, err := l.Up()
		if err != nil {
			return err
		}
		steps = append(steps, checked(up)...)
	}
	for _, v := range a.Serves {
		up, err := v.Up()
		if err != nil {
			return err
		}
		steps = append(steps, checked(up)...)
	}
	if len(a.Ladders) > 0 {
		s.putReplies(ctx, s.exitRunner())
	}
	return errors.Join(fenceErr, exits.Apply(ctx, s.exitRunner(), steps))
}

func checked(in []exits.Step) []exits.Step {
	var out []exits.Step
	for _, st := range in {
		if st.Check != nil {
			out = append(out, st)
		}
	}
	return out
}

// Reassert is for an in-process caller that rebuilds the chains itself (the
// controller's own node), right after the rebuild.
func (s *Server) Reassert(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reassert(ctx)
}

func (s *Server) reassertLoop() {
	t := time.NewTicker(dur(s.cfg.Mesh.ReassertEvery, 30*time.Second))
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			if err := s.Reassert(s.ctx); err != nil {
				slog.Warn("worker: reassert exit rules", "err", err)
			}
			s.mu.Lock()
			err := s.jumpsFirst(s.ctx, s.savedJumps())
			s.mu.Unlock()
			if err != nil {
				slog.Warn("worker: iptables jumps", "err", err)
			}
		}
	}
}

// MeshInfo is the node's public keys and the state of each ladder.
func (s *Server) MeshInfo() (MeshInfo, error) {
	_, wgPub, err := loadKey(s.wgKeyPath())
	if err != nil {
		return MeshInfo{}, err
	}
	_, exPub, err := loadKey(s.exitKeyPath())
	if err != nil {
		return MeshInfo{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	info := MeshInfo{WGPublic: wgPub, ExitPublic: exPub}
	for _, rl := range s.mesh.ladders {
		info.Ladders = append(info.Ladders, LadderStatus{Sources: rl.spec.Subject.Sources, State: rl.l.State()})
	}
	return info, nil
}

func (s *Server) postMesh(w http.ResponseWriter, r *http.Request) {
	b, ok := readBody(w, r)
	if !ok {
		return
	}
	var spec MeshSpec
	if err := json.Unmarshal(b, &spec); err != nil {
		fail(w, 400, err)
		return
	}
	if err := s.ApplyMesh(r.Context(), spec); err != nil {
		code := 500
		if errors.Is(err, errNoWG) {
			code = 501
		}
		fail(w, code, err)
		return
	}
	w.WriteHeader(204)
}

func (s *Server) getMesh(w http.ResponseWriter, r *http.Request) {
	info, err := s.MeshInfo()
	if err != nil {
		fail(w, 500, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(info)
}

// ReplayMesh re-applies the saved mesh interface, which a reboot drops.
// No saved mesh is a no-op.
func (s *Server) ReplayMesh() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ms, err := s.savedMesh()
	if err != nil || ms == nil {
		return err
	}
	// Always, until the next ApplyMesh: rules left by the last run do not prove
	// their table still has its route.
	s.putHold(s.ctx, ms)
	return s.meshNet(*ms)
}

// savedMesh is the last applied mesh spec, nil when none was applied.
func (s *Server) savedMesh() (*MeshSpec, error) { return SavedMesh(s.cfg.StateDir) }

// Stop ends the background loops (failover, ladders, reassert).
func (s *Server) Stop() {
	s.cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rl := range s.mesh.ladders {
		rl.cancel()
		<-rl.done
	}
}
