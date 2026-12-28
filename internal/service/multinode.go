package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/vip"
	"github.com/FyrmForge/stackr/internal/service/internal/workerclient"
	"github.com/FyrmForge/stackr/internal/worker"
)

// The last wiring of the multi-node build: the mesh service, the controller's
// own node in it, the VIP table of a worker, and the daily chores.

// startMesh builds the mesh service and runs it until Close. The controller's
// own node is in the mesh when Config.MeshWG is set (a real host); a fake
// host or a test leaves it out.
func (o *Orchestrator) startMesh(ctlID string) {
	var local *worker.Server
	if o.cfg.MeshWG != nil {
		runner := o.cfg.MeshRunner
		if runner == nil {
			runner = worker.ExecRunner{}
		}
		// keys/wg.key is the panel's WireGuard identity (installspec.WGKeyFile).
		local = worker.New(worker.Config{
			DockerSock: "/var/run/docker.sock",
			Version:    o.cfg.Version,
			StateDir:   filepath.Join(o.cfg.DataDir, "keys"),
			Runner:     runner,
			Mesh:       worker.MeshConfig{WG: o.cfg.MeshWG, WGPort: o.cfg.MeshWGPort},
			HostRoot:   o.cfg.HostRoot,
			DiskPath:   o.cfg.DataDir,
		})
		local.ReplayDisks() // the registry the panel last pushed, before the first poll
		// A reboot drops the kernel interface; bring it up now so the boot's
		// node dials do not wait on a mesh that only starts later.
		// A lone controller with a saved mesh replays too; a failed read is a yes.
		saved, serr := worker.HasSavedMesh(filepath.Join(o.cfg.DataDir, "keys"))
		if ns, err := o.store.Nodes.List(context.Background()); err != nil || serr != nil || saved || len(ns) >= 2 {
			if err := local.ReplayMesh(); err != nil {
				slog.Warn("mesh: boot replay failed", "err", err)
			}
		}
	}
	var self MeshNode
	if local != nil {
		self = localMesh{local}
	}
	stateDir := filepath.Join(o.cfg.DataDir, "keys")
	o.mesh = newMeshSvc(o.store, o.meshNodes(ctlID, self, stateDir))
	o.mesh.wide, o.mesh.exitsDead = o.wideProblem, o.exitProblems
	ctx, cancel := context.WithCancel(context.Background())
	o.stopMesh, o.meshCtx, o.localWorker = cancel, ctx, local
	if local != nil {
		o.mesh.saved = savedMesh(stateDir)
		o.mesh.ctlID, o.mesh.Panel = ctlID, o.panelURL()
		if addr, ok := o.registryWGAddr(); ok {
			o.mesh.Controller = "https://" + addr
		}
		o.mesh.Trust = o.meshTrust
	}
	// Not started here: its first sync reads leaves New builds after this.
	o.runMesh = func() {
		if o.mesh != nil { // a test may run without one
			o.track(func() { o.mesh.Run(ctx) })
		}
	}
	if local != nil {
		o.track(func() { o.serveRegistryWG(ctx) })
		o.track(func() {
			defer local.Stop()
			t := time.NewTicker(30 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if err := local.Reassert(ctx); err != nil && ctx.Err() == nil {
						slog.Warn("mesh: controller exit rules", "err", err)
					}
				}
			}
		})
	}
}

// exitsAfterRestore puts the exit rules back right after each rebuild of the
// controller's chains, which empties them: until then a forced env is offline.
// A worker does the same itself. A failure is left to the 30 s loop.
func exitsAfterRestore(t *vip.Table, reassert func(context.Context) error) {
	restore := t.Restore
	t.Restore = func(ctx context.Context, script string) error {
		if err := restore(ctx, script); err != nil {
			return err
		}
		if err := reassert(ctx); err != nil {
			slog.Warn("mesh: controller exit rules", "err", err)
		}
		return nil
	}
}

// meshNodes is the mesh's way to a node; self is the controller's own, nil =
// not in the mesh.
func (o *Orchestrator) meshNodes(ctlID string, self MeshNode, stateDir string) MeshNodes {
	return func(id string) (MeshNode, bool) {
		if id == ctlID {
			if self == nil || !o.controllerMeshed(ctlID, stateDir) {
				return nil, false
			}
			return self, true
		}
		c, err := o.nodeExtras(id)
		if err != nil {
			return nil, false
		}
		return c, true
	}
}

// controllerMeshed: the controller takes a mesh spec beside another node,
// while it has one saved (a reboot blocks what that one names until an apply),
// or while an env on it needs a ladder. A lone controller with none of these
// runs no mesh. A failed read is a yes: skipping could leave a block or a leak.
func (o *Orchestrator) controllerMeshed(ctlID, stateDir string) bool {
	if ns, err := o.store.Nodes.List(context.Background()); err != nil || len(ns) >= 2 {
		return true
	}
	if saved, err := worker.HasSavedMesh(stateDir); err != nil || saved {
		return true
	}
	spec, _ := o.mesh.Spec(ctlID)
	return len(spec.Ladders)+len(spec.NoUplink) > 0
}

// kickMesh asks for a mesh sync soon.
func (o *Orchestrator) kickMesh() {
	if o.mesh != nil {
		o.mesh.Kick()
	}
}

// ensureMesh pushes the mesh to the node in ctx before containers start on
// it, so their traffic never leaves by the wrong uplink. meshNodes decides
// whether a lone controller takes a push. A failure is logged here; the gate
// (meshGate) then refuses a forced env whose rules are not known to be set.
func (o *Orchestrator) ensureMesh(ctx context.Context) {
	if o.mesh == nil {
		return
	}
	id, ok := docker.NodeFrom(ctx)
	if !ok {
		return
	}
	if err := o.mesh.Ensure(ctx, id); err != nil {
		slog.Warn("mesh: ensure before start", "node", id, "err", err)
	}
}

// localMesh is the controller's own node as a MeshNode: the same worker code
// a remote node runs, called in process.
type localMesh struct{ s *worker.Server }

func (l localMesh) Facts(ctx context.Context) (worker.Facts, error) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/facts", nil).WithContext(ctx)
	l.s.Handler().ServeHTTP(rec, req)
	var f worker.Facts
	if rec.Code != 200 {
		return f, fmt.Errorf("facts: %d", rec.Code)
	}
	return f, json.Unmarshal(rec.Body.Bytes(), &f)
}

func (l localMesh) MeshInfo(context.Context) (worker.MeshInfo, error) { return l.s.MeshInfo() }

func (l localMesh) ApplyMesh(ctx context.Context, spec worker.MeshSpec) error {
	return l.s.ApplyMesh(ctx, spec)
}

func (l localMesh) PutDisks(_ context.Context, regs []worker.DiskReg) error {
	return l.s.PutDisks(regs)
}

// workerVIP is a worker's VIP table: the vip.Table logic, with its
// iptables-restore sent through the worker's extras API and the jumps (which
// the table installs with `iptables -C/-I`, argv the worker does not take)
// sent as restore payloads. After every change the whole table is saved as the
// worker's state, so a reboot replays it.
//
// The jumps are tracked here, not read back from the node; the worker keeps
// them at rule 1 itself (after each push, at replay and every 30 s), since
// Docker puts its own rules on top when it makes a network or restarts.
type workerVIP struct {
	*vip.Table
	ext *workerclient.Client

	op   sync.Mutex // one table change at a time
	jm   sync.Mutex // guards ins and pend, which the table's hooks touch
	ins  map[string]string
	pend []string // "table/hook" jumps added by the change in flight
}

func newWorkerVIP(ctx context.Context, ext *workerclient.Client) *workerVIP {
	w := &workerVIP{Table: vip.New(), ext: ext, ins: map[string]string{}}
	w.Restore = func(ctx context.Context, script string) error { return ext.ApplyIPTables(ctx, script) }
	w.Exec, w.Read = w.exec, w.read
	w.Flush = func(ctx context.Context, cuts []worker.Cut) error {
		// A worker older than this endpoint answers 404: its rules still apply.
		err := ext.CutConntrack(ctx, cuts)
		if workerclient.IsNotFound(err) {
			node, _ := docker.NodeFrom(ctx)
			slog.Warn("mesh: worker has no conntrack-cut endpoint: established connections are not cut until it is upgraded", "node", node)
			return nil
		}
		return err
	}
	// A controller restart must not insert the jumps a second time.
	if st, err := ext.GetState(ctx); err == nil {
		w.seed(st.Jumps)
	}
	return w
}

var errNotEmulated = errors.New("not emulated")

// iptArgs splits an iptables argv into its table and the rest after it.
func iptArgs(argv []string) (tbl string, rest []string) {
	rest = argv[1:]
	if len(rest) >= 2 && rest[0] == "-w" { // the lock wait
		rest = rest[2:]
	}
	tbl = "filter"
	if len(rest) > 2 && rest[0] == "-t" {
		tbl, rest = rest[1], rest[2:]
	}
	return
}

func (w *workerVIP) exec(_ context.Context, argv ...string) error {
	tbl, rest := iptArgs(argv)
	w.jm.Lock()
	defer w.jm.Unlock()
	switch {
	case len(rest) >= 4 && rest[0] == "-C": // -C hook -j chain: present if we put it there
		if w.ins[tbl+"/"+rest[1]] == rest[3] {
			return nil
		}
	case len(rest) >= 4 && rest[0] == "-I": // -I hook [1] -j chain
		key := tbl + "/" + rest[1]
		w.ins[key] = rest[len(rest)-1]
		w.pend = append(w.pend, key)
		return nil
	case len(rest) >= 2 && rest[0] == "-S": // DOCKER-USER exists on any Docker 17+ host
		return nil
	}
	return errNotEmulated // also ends the table's `-D` loops
}

func (w *workerVIP) read(_ context.Context, argv ...string) (string, error) {
	tbl, rest := iptArgs(argv)
	w.jm.Lock()
	defer w.jm.Unlock()
	if len(rest) >= 2 && rest[0] == "-S" {
		if c := w.ins[tbl+"/"+rest[1]]; c != "" {
			return "-A " + rest[1] + " -j " + c + "\n", nil
		}
	}
	return "", errNotEmulated
}

// jumps is the restore payload of every jump we hold.
func (w *workerVIP) jumps() string {
	w.jm.Lock()
	defer w.jm.Unlock()
	return jumpPayload(w.ins, nil)
}

// jumpPayload renders the jumps in ins (only those in keys when given).
func jumpPayload(ins map[string]string, keys []string) string {
	by := map[string][]string{}
	for k, chain := range ins {
		if keys != nil && !slices.Contains(keys, k) {
			continue
		}
		tbl, hook, _ := strings.Cut(k, "/")
		by[tbl] = append(by[tbl], fmt.Sprintf("-I %s 1 -j %s\n", hook, chain))
	}
	var b strings.Builder
	for _, tbl := range slices.Sorted(maps.Keys(by)) {
		b.WriteString("*" + tbl + "\n")
		slices.Sort(by[tbl])
		for _, l := range by[tbl] {
			b.WriteString(l)
		}
		b.WriteString("COMMIT\n")
	}
	return b.String()
}

// seed reads back a jumps payload this type wrote.
func (w *workerVIP) seed(payload string) {
	tbl := ""
	for _, l := range strings.Split(payload, "\n") {
		f := strings.Fields(l)
		switch {
		case len(f) == 1 && strings.HasPrefix(f[0], "*"):
			tbl = f[0][1:]
		case len(f) == 5 && f[0] == "-I" && tbl != "":
			w.ins[tbl+"/"+f[1]] = f[4]
		}
	}
}

// finish runs after a table change: the jumps it added are sent and the whole
// table saved. A change that failed forgets its jumps, so the next one adds
// them again.
func (w *workerVIP) finish(ctx context.Context, err error) error {
	w.jm.Lock()
	pend := w.pend
	w.pend = nil
	w.jm.Unlock()
	forget := func() {
		w.jm.Lock()
		for _, k := range pend {
			delete(w.ins, k)
		}
		w.jm.Unlock()
	}
	if err != nil {
		forget()
		return err
	}
	if len(pend) > 0 {
		w.jm.Lock()
		payload := jumpPayload(w.ins, pend)
		w.jm.Unlock()
		if err := w.ext.ApplyIPTables(ctx, payload); err != nil {
			forget()
			return err
		}
	}
	return w.save(ctx)
}

// save writes the table and its jumps as the worker's saved state, leaving
// the other parts (wg, routes) alone.
func (w *workerVIP) save(ctx context.Context) error {
	st, err := w.ext.GetState(ctx)
	if err != nil && !workerclient.IsNotFound(err) {
		return err
	}
	st.Chains, st.Jumps = w.Full(), w.jumps()
	return w.ext.PutState(ctx, st)
}

func (w *workerVIP) Set(ctx context.Context, v string, replicas, lan []string) error {
	w.op.Lock()
	defer w.op.Unlock()
	if !w.Built() { // declared only: nothing to push before the first Rebuild
		return w.Table.Set(ctx, v, replicas, lan)
	}
	return w.finish(ctx, w.Table.Set(ctx, v, replicas, lan))
}

func (w *workerVIP) Remove(ctx context.Context, v string) error {
	w.op.Lock()
	defer w.op.Unlock()
	if !w.Built() { // declared only: nothing to push before the first Rebuild
		return w.Table.Remove(ctx, v)
	}
	return w.finish(ctx, w.Table.Remove(ctx, v))
}

func (w *workerVIP) Allow(ctx context.Context, ip string, lan []string) error {
	w.op.Lock()
	defer w.op.Unlock()
	if !w.Built() { // declared only: nothing to push before the first Rebuild
		return w.Table.Allow(ctx, ip, lan)
	}
	return w.finish(ctx, w.Table.Allow(ctx, ip, lan))
}

func (w *workerVIP) Rebuild(ctx context.Context, all map[string]vip.Entry, b vip.Base) error {
	w.op.Lock()
	defer w.op.Unlock()
	return w.finish(ctx, w.Table.Rebuild(ctx, all, b))
}

func (w *workerVIP) Merge(ctx context.Context, all map[string]vip.Entry, drop []string, b vip.Base) error {
	w.op.Lock()
	defer w.op.Unlock()
	return w.finish(ctx, w.Table.Merge(ctx, all, drop, b))
}

// AllowTCP is the live move's rsync door on this node (the worker holds the
// INPUT and the forward rule, see worker.AllowTCP).
func (w *workerVIP) AllowTCP(ctx context.Context, src string, lo, hi int, on bool) error {
	return w.ext.AllowTCP(ctx, src, lo, hi, on)
}

// registryTokenKeep is how long an expired registry token row stays, as the
// audit trail of who pulled what.
const registryTokenKeep = 7 * 24 * time.Hour

// dailyChores renews and announces the controller cert (announceControllerCert;
// New also runs it once at boot), prunes expired registry tokens and
// refreshes the query planner's stats.
func (o *Orchestrator) dailyChores(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, dailyChoresBudget)
	defer cancel()
	// The contract stubs answer errors.ErrUnsupported until their workers land.
	if err := o.announceControllerCert(ctx); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		slog.Warn("cluster: controller cert announce failed", "err", err)
	}
	if err := o.rootRolloverTick(ctx); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		slog.Warn("cluster: root rollover tick failed", "err", err)
	}
	o.certAlerts(ctx)
	o.backupWatch(ctx)
	o.pruneOld(ctx)
	if err := o.store.Optimize(ctx); err != nil {
		slog.Warn("db: optimize", "err", err)
	}
	o.replanConfigs(ctx)
	o.trustedWatch(ctx)
	if err := o.store.RegistryTokens.DeleteExpiredBefore(ctx, time.Now().UTC().Add(-registryTokenKeep)); err != nil {
		slog.Warn("registry: prune expired tokens", "err", err)
	}
}

// savedMesh reads the controller's saved mesh; nil when it holds nothing.
func savedMesh(stateDir string) func() *worker.MeshSpec {
	return func() *worker.MeshSpec {
		if has, _ := worker.HasSavedMesh(stateDir); !has {
			return nil
		}
		m, _ := worker.SavedMesh(stateDir)
		return m
	}
}
