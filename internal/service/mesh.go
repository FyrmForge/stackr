package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/exits"
	"github.com/FyrmForge/stackr/internal/mesh"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

// The mesh service is the controller's half of the node mesh and the exits:
// it works out, for every node, the wg peers (a pair with no direct tunnel
// routed through a node both reach) and the exit links and ladders from the nodes and exit_ladders tables, and pushes each
// node its whole desired state (POST /v1/mesh) on every change and on a timer.
// The node applies only what differs from what it already runs.
//
// Wiring (orchestrator.go): a field `mesh *meshSvc`, then
//
//	o.mesh = newMeshSvc(o.store, nodeClients)
//	go o.mesh.Run(ctx)
//
// and o.mesh.Kick() after a node is added, removed or changes tags, an env is
// created, moved or deleted, or an exit ladder is set.

// MeshNode is how the mesh service reaches one node's worker:
// *workerclient.Client, or an in-process adapter for the controller's own node.
type MeshNode interface {
	Facts(ctx context.Context) (worker.Facts, error)
	MeshInfo(ctx context.Context) (worker.MeshInfo, error)
	ApplyMesh(ctx context.Context, spec worker.MeshSpec) error
	// PutDisks replaces the node worker's registered disks (PUT /v1/disks).
	PutDisks(ctx context.Context, regs []worker.DiskReg) error
}

// MeshNodes finds a node's worker; false when it has no client (yet).
type MeshNodes func(nodeID string) (MeshNode, bool)

const (
	// MeshWGPort is a node's mesh listen port until its facts name its own.
	MeshWGPort = mesh.DefaultPort

	exitPortBase  = 52000  // + pair index
	exitPrefBase  = 10000  // + 2 per env /24 of the pool (envPref)
	exitPrefServe = 20000  // + client slot, the exit side's fwmark rule
	exitTableLink = 1000   // + exit slot (mesh.Slot, 1..254), client side
	exitTableServ = 1300   // + client slot, exit side
	exitMarkBase  = 0x5000 // + client slot
	maxPairs      = 256    // /30s in mesh.ExitNet, so exit pairs in use at once

	meshEvery = time.Minute
	// sampleEvery is how often facts are read between full pushes, so a
	// dead tunnel shows within a minute.
	sampleEvery = 20 * time.Second
	// refreshCap is how many nodes one cycle reads at once.
	refreshCap = 16
	// factsFresh is how old a node's facts may be and still tell whether
	// its tunnels are up: two missed syncs and they say nothing.
	factsFresh = 2 * meshEvery
	// rxSilent is how long a peer may send nothing before its tunnel counts
	// as dead: two missed 25 s keepalives.
	rxSilent = 60 * time.Second
	// downConfirm is how long a pair must look dead before it is routed
	// through another node: one more sample, so a blip does not reroute.
	downConfirm = sampleEvery
	routesKey   = "mesh.routes"
	pairsKey    = "mesh.exit_pairs"
)

var (
	exitNet    = mesh.ExitNet.Addr() // /30 per (client, exit) pair
	pingTarget = "1.1.1.1"           // the own uplink's probe
	// refreshTimeout bounds one node's read in a cycle (a var for tests).
	refreshTimeout = 5 * time.Second
)

type meshSvc struct {
	// wide, when set, is told per node which reported prefixes on the pool
	// were wider than an env network (none = clear): the pool ignores them,
	// the admin must still hear a new env may overlap that network.
	wide  func(ctx context.Context, nodeID string, prefixes []netip.Prefix)
	st    *store.Store
	nodes MeshNodes
	// syncMu runs one plan-and-push at a time: a sync planned with a key
	// that a controller rotation is replacing must not push after it.
	syncMu sync.Mutex
	// planMu runs one plan at a time: a recover re-plans outside syncMu, and
	// two plans adding the same new pair would save different addresses.
	planMu sync.Mutex
	ctlID  string
	// Controller is the controller's mesh listener URL, named in every
	// worker's spec (cert renewal over the tunnel); "" = none.
	Controller string
	// Panel is the panel's public URL, named in every worker's spec.
	Panel string
	// Trust names the cluster's trust list (PEM roots) and the controller cert
	// serials workers accept, for every worker's spec; nil (or empty answers)
	// = none, which is today's behaviour. Never set on the controller's own
	// spec.
	Trust func(ctx context.Context) (roots, controllerSerials []string)

	kick chan struct{}

	// exitsDead hears every plan's envs with no exit left; nil = nobody.
	exitsDead func(ctx context.Context, envs []meshEnvIn)
	// saved is the controller's saved mesh, nil when none holds anything.
	saved func() *worker.MeshSpec

	mu     sync.Mutex
	facts  map[string]worker.Facts
	at     map[string]time.Time // when facts last came in, per node
	exitPK map[string]string    // exit public key per node
	wgPK   map[string]string    // wg public key per node, for a row that holds none (the controller's)
	pushed map[string][32]byte
	next   map[[2]string]string           // {src, dst}: src's next hop to dst, from the last sync
	down   map[[2]string]time.Time        // since when a pair looked down
	up     map[[2]string]bool             // per pair (PairKey): its own tunnel carries traffic, from the last sync
	rx     map[string]map[string]rxSample // per node, per peer key
	specs  map[string]worker.MeshSpec

	// ruled is per node the forced env subnets (no own rung) of its last good
	// apply, and is cleared by a failed one. A panel start has none: the gate
	// asks for an apply first.
	ruled map[string]map[string]bool
	// heard is the last rotated key and heardBy when the rotation gate stops
	// waiting to hear it (rotate.go).
	heard   string
	heardBy time.Time
}

// Spec is the node's mesh spec from the last sync: a joining worker gets
// its first one in the join answer, so its tunnel comes up without the
// controller dialling it outside the mesh.
func (m *meshSvc) Spec(nodeID string) (worker.MeshSpec, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.specs[nodeID]
	return s, ok
}

func newMeshSvc(st *store.Store, nodes MeshNodes) *meshSvc {
	return &meshSvc{st: st, nodes: nodes, kick: make(chan struct{}, 1),
		facts: map[string]worker.Facts{}, at: map[string]time.Time{}, down: map[[2]string]time.Time{}, rx: map[string]map[string]rxSample{}, exitPK: map[string]string{}, wgPK: map[string]string{}, pushed: map[string][32]byte{}, ruled: map[string]map[string]bool{}}
}

// Ruled reports whether nodeID's last good apply ruled the forced env subnet.
func (m *meshSvc) Ruled(nodeID, subnet string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ruled[nodeID][subnet]
}

// Forced reports whether env e must leave nodeID through another server: its
// effective ladder there has no own rung. It resolves the exits the way the
// plan does.
func (m *meshSvc) Forced(ctx context.Context, e store.Environment, n store.Node) (bool, error) {
	st, err := m.st.Stacks.Get(ctx, e.StackID)
	if err != nil {
		return false, err
	}
	res, own, err := envResolution(ctx, m.st, e, st.OrgID, n)
	if err != nil {
		return false, err
	}
	return !own && !slices.Contains(res.Nodes, n.ID), nil
}

// forcedSubnets are the env subnets of spec that may not use the own line.
func forcedSubnets(spec worker.MeshSpec) map[string]bool {
	out := map[string]bool{}
	for _, l := range spec.Ladders {
		if !slices.ContainsFunc(l.Rungs, func(r exits.Rung) bool { return r.Own }) {
			for _, s := range l.Subject.Sources {
				out[s] = true
			}
		}
	}
	return out
}

// Via is a's first hop towards b, "" when they connect directly.
func (m *meshSvc) Via(a, b string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.next[[2]string{a, b}]
}

// Direct reports whether a and b's own tunnel carries their traffic; ok is
// false before the first sync has judged the pair.
func (m *meshSvc) Direct(a, b string) (direct, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	direct, ok = m.up[mesh.PairKey(a, b)]
	return direct, ok
}

// Report takes facts a node sent itself (a recovery call through the panel)
// as if the controller had read them over the tunnel.
func (m *meshSvc) Report(ctx context.Context, id string, f worker.Facts) {
	m.mu.Lock()
	m.facts[id], m.at[id] = f, time.Now()
	m.sampleRx(id, f, m.at[id])
	m.mu.Unlock()
	m.keepPublic(ctx, id, publicAddrs(f))
	m.checkWide(ctx, id, f)
}

// Kick asks Run for a sync soon; it never blocks.
// FactsOf is the node's last facts the mesh read; false when none yet.
func (m *meshSvc) FactsOf(id string) (worker.Facts, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.facts[id]
	return f, ok
}

func (m *meshSvc) Kick() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// Run syncs at once, on every Kick and on a timer, until ctx ends. The timer
// pass pushes every node again, which repairs a node that lost its state.
func (m *meshSvc) Run(ctx context.Context) {
	m.loadRoutes(ctx) // the first push keeps the routes from before a restart
	t := time.NewTicker(sampleEvery)
	defer t.Stop()
	force, last := true, time.Time{}
	for {
		if force {
			last = time.Now()
		}
		if err := m.Sync(ctx, "", force); err != nil && ctx.Err() == nil {
			slog.Warn("mesh: sync", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-m.kick:
			force = false
			select { // a burst of changes is one sync; a stop cuts the wait
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
		case <-t.C:
			force = time.Since(last) >= meshEvery
		}
	}
}

// Ensure pushes one node now and returns when its exit ladders have run their
// first tick. Call it before env containers start on the node, so their
// traffic never leaves by the wrong uplink.
func (m *meshSvc) Ensure(ctx context.Context, nodeID string) error {
	return m.Sync(ctx, nodeID, false)
}

// Sync computes every node's spec and pushes it: all nodes when only is "",
// else that one and the exits serving it, so an env that just landed there
// finds its exit answering. Unchanged specs are skipped unless force.
func (m *meshSvc) Sync(ctx context.Context, only string, force bool) error {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	in, specs, err := m.plan(ctx)
	if err != nil {
		return errors.Join(err, m.applySaved(ctx))
	}
	// Exit sides first, so a client's first probe finds its link answering.
	ids := make([]string, 0, len(specs))
	for id := range specs {
		serves := slices.ContainsFunc(specs[id].Serves, func(v exits.Serve) bool { return v.Iface == exits.ServeIface(only) })
		if only == "" || id == only || serves {
			ids = append(ids, id)
		}
	}
	sort.SliceStable(ids, func(i, j int) bool {
		return len(specs[ids[i]].Serves) > 0 && len(specs[ids[j]].Serves) == 0
	})
	return m.push(ctx, in, specs, ids, force)
}

// plan gathers the nodes, decides the routes and builds every node's spec,
// keeping them as the last sync's.
func (m *meshSvc) plan(ctx context.Context) (meshIn, map[string]worker.MeshSpec, error) {
	m.planMu.Lock()
	defer m.planMu.Unlock()
	in, err := m.gather(ctx)
	if err != nil {
		return meshIn{}, nil, err
	}
	in.Next = m.routes(in, time.Now())
	in.Pairs = m.loadPairs(ctx, in)
	before := len(in.Pairs)
	specs := buildMesh(in)
	if len(in.Pairs) != before {
		m.savePairs(ctx, in.Pairs)
	}
	// A worker's spec names the panel's public URL (where it recovers); the
	// controller's own does not.
	var roots, serials []string
	if m.Trust != nil {
		roots, serials = m.Trust(ctx)
	}
	for id, sp := range specs {
		if id != m.ctlID {
			sp.Panel, sp.Controller = m.Panel, m.Controller
			sp.TrustRoots, sp.ControllerSerials = roots, serials
			specs[id] = sp
		}
	}
	m.mu.Lock()
	changed := !maps.Equal(m.next, in.Next)
	m.next, m.specs = in.Next, specs
	m.mu.Unlock()
	if changed {
		m.saveRoutes(ctx, in.Next)
	}
	if m.exitsDead != nil {
		m.exitsDead(ctx, deadEnvs(in, specs))
	}
	return in, specs, nil
}

// deadEnvs are the envs whose ladder, as built for its node, ended empty.
func deadEnvs(in meshIn, specs map[string]worker.MeshSpec) []meshEnvIn {
	var out []meshEnvIn
	for _, n := range in.Nodes {
		for _, l := range specs[n.ID].Ladders {
			if len(l.Rungs) > 0 {
				continue
			}
			for _, e := range n.Envs {
				if e.Subnet == l.Subject.Sources[0] {
					out = append(out, e)
				}
			}
		}
	}
	return out
}

// applySaved gives the controller the mesh it saved when there is no plan to
// push and this process has not applied one yet: a reboot blocks what the
// saved one names until an apply.
func (m *meshSvc) applySaved(ctx context.Context) error {
	m.mu.Lock()
	_, applied := m.pushed[m.ctlID]
	m.mu.Unlock()
	if m.saved == nil || applied {
		return nil
	}
	spec := m.saved()
	cl, ok := m.nodes(m.ctlID)
	if spec == nil || !ok {
		return nil
	}
	if err := cl.ApplyMesh(ctx, *spec); err != nil {
		return fmt.Errorf("saved mesh: %w", err)
	}
	b, _ := json.Marshal(*spec)
	m.mu.Lock()
	m.pushed[m.ctlID] = sha256.Sum256(b)
	m.ruled[m.ctlID] = forcedSubnets(*spec)
	m.mu.Unlock()
	return nil
}

// push sends ids their specs, in that order; unchanged ones are skipped
// unless force.
func (m *meshSvc) push(ctx context.Context, in meshIn, specs map[string]worker.MeshSpec, ids []string, force bool) error {
	var errs []error
	for _, id := range ids {
		spec := specs[id]
		cl, ok := m.nodes(id)
		if !ok {
			continue
		}
		b, _ := json.Marshal(spec)
		sum := sha256.Sum256(b)
		m.mu.Lock()
		same := m.pushed[id] == sum
		m.mu.Unlock()
		if same && !force {
			continue
		}
		if err := cl.ApplyMesh(ctx, spec); err != nil {
			m.mu.Lock()
			delete(m.pushed, id)
			delete(m.ruled, id) // the failed apply may have changed the rules
			m.mu.Unlock()
			errs = append(errs, fmt.Errorf("node %s: %w", in.nameOf(id), err))
			continue
		}
		m.mu.Lock()
		m.pushed[id] = sum
		m.ruled[id] = forcedSubnets(spec)
		m.mu.Unlock()
	}
	return errors.Join(errs...)
}

// RemoveNode takes the node out of the ladders that name it and tells it to
// drop its mesh and exits (best effort: it may be gone). Rungs naming a
// placement on it stay: a ladder with nothing left is no internet. Call it
// before deleting the row; the caller kicks the sync of the others after.
func (m *meshSvc) RemoveNode(ctx context.Context, nodeID string) error {
	_ = m.st.Settings.Delete(ctx, publicKey(nodeID))
	_ = m.st.Settings.Delete(ctx, memoryKey(nodeID)) // the map forgets it too
	rungs, err := m.st.ExitLadders.ListByTarget(ctx, nodeID)
	if err != nil {
		return err
	}
	for _, r := range rungs {
		cur, err := m.st.ExitLadders.List(ctx, r.ScopeKind, r.ScopeID)
		if err != nil {
			return err
		}
		var keep []string
		for _, c := range cur {
			if c.TargetID != nodeID {
				keep = append(keep, c.TargetID)
			}
		}
		if err := m.st.ExitLadders.Set(ctx, r.ScopeKind, r.ScopeID, keep); err != nil {
			return err
		}
	}
	if cl, ok := m.nodes(nodeID); ok {
		if err := cl.ApplyMesh(ctx, worker.MeshSpec{}); err != nil {
			slog.Warn("mesh: tear down removed node", "node", nodeID, "err", err)
		}
	}
	m.mu.Lock()
	delete(m.pushed, nodeID)
	delete(m.ruled, nodeID)
	delete(m.facts, nodeID)
	delete(m.exitPK, nodeID)
	delete(m.wgPK, nodeID)
	m.mu.Unlock()
	// No sync here: the node's row is still there, so a sync would push to
	// a box the remove job just uninstalled. dropNode kicks one once the row
	// is gone.
	return nil
}

// envPrefixBits is the size of one env network (node.Reserve hands out /24s).
const envPrefixBits = 24

// maxNodePoolPrefixes caps the pool /24s one node may report as in use.
const maxNodePoolPrefixes = 64

// taken is every block of the cluster pool in use: each env's network and
// each node's reported interfaces on the pool (its shared and ingress
// bridges). The node leaf's Reserve avoids them, so a network is unique
// across the cluster.
func (m *meshSvc) taken(ctx context.Context) ([]netip.Prefix, error) {
	subs, err := m.st.Environments.Subnets(ctx)
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, sub := range subs {
		if p, err := netip.ParsePrefix(sub); err == nil {
			out = append(out, p)
		}
	}
	// an installed connector's network: written before the network is made
	cs, err := m.st.ConnectorInstalls.ListAll(ctx)
	if err != nil {
		return nil, err
	}
	for _, c := range cs {
		if p, err := netip.ParsePrefix(c.Subnet); err == nil {
			out = append(out, p)
		}
	}
	// a standby's network on its node: written before the network is made
	ms, err := m.st.OperatedMembers.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, x := range ms {
		if p, err := netip.ParsePrefix(x.Subnet); err == nil {
			out = append(out, p)
		}
	}
	wide := map[string][]netip.Prefix{} // node -> prefixes the pool ignored
	m.mu.Lock()
	for id, f := range m.facts {
		mine, w := poolPrefixes(id, f)
		out = append(out, mine...)
		wide[id] = w
	}
	m.mu.Unlock()
	if m.wide != nil {
		for id, ps := range wide {
			m.wide(ctx, id, ps)
		}
	}
	return out, nil
}

// poolPrefixes splits a node's reported interface prefixes on the pool into
// the ones taken counts and the ones it ignores (wider than an env network,
// or too many); both masked.
func poolPrefixes(id string, f worker.Facts) (mine, wide []netip.Prefix) {
	for _, p := range ifacePrefixes(f) {
		if !p.Overlaps(mesh.Supernet) {
			continue
		}
		// Networks are /24s: a wider reported prefix (one worker claiming
		// the whole pool) would block every new env, so it is ignored.
		if p.Bits() < envPrefixBits {
			slog.Warn("mesh: ignoring a reported interface prefix wider than an env network", "node", id, "prefix", p.Masked())
			wide = append(wide, p.Masked())
			continue
		}
		mine = append(mine, p.Masked())
	}
	// A node holds a few bridges, never hundreds: one reporting more
	// would fill the pool, so all its pool prefixes are ignored.
	mine = slices.Compact(slices.SortedFunc(slices.Values(mine), netip.Prefix.Compare))
	if len(mine) > maxNodePoolPrefixes {
		slog.Warn("mesh: ignoring a node reporting too many pool prefixes", "node", id, "count", len(mine))
		return nil, append(wide, mine...)
	}
	return mine, wide
}

// checkWide re-evaluates the node's wide-prefix problem from facts it just
// reported, so it clears without waiting for a network reservation.
func (m *meshSvc) checkWide(ctx context.Context, id string, f worker.Facts) {
	if m.wide != nil {
		_, w := poolPrefixes(id, f)
		m.wide(ctx, id, w)
	}
}

// transitOf is a node's transit address; the controller's row of a cluster
// from before transit addresses were stored says nothing, its address is the
// fixed one.
func transitOf(n store.Node) netip.Addr {
	if a, err := netip.ParseAddr(n.WGAddress); err == nil && mesh.Transit.Contains(a) {
		return a
	}
	if n.Role == node.Controller {
		return mesh.ControllerTransit
	}
	return netip.Addr{}
}

// meshIn is everything buildMesh needs; gather reads it from the database and
// the nodes.
type meshIn struct {
	Nodes []meshNodeIn
	// Next is, keyed {src, dst}, src's next hop to a dst it has no working
	// tunnel to.
	Next map[[2]string]string
	// Pairs are the exit pairs' indices, keyed {client, exit}: each pair in
	// use keeps its index, so its /30, port, tables and marks never move.
	// buildMesh adds the new ones; nil = numbered fresh.
	Pairs map[[2]string]int
}

type meshNodeIn struct {
	mesh.Node
	Name    string
	ExitKey string
	// Fresh is set when the node's facts are recent enough to say which of
	// its tunnels are up; Hears is, per peer public key, 1 when the tunnel
	// carries traffic (or a fresh handshake), -1 when the peer has sent
	// nothing for rxSilent; absent = can't tell.
	Fresh bool
	Hears map[string]int
	// Envs are the exit ladders of the envs on this node, one per env with a
	// subnet; Ladder is the resolved ordered node ids (empty = own uplink).
	Envs []meshEnvIn
	// NoUplink is set on a node without egress: every env of it is in Envs,
	// and the worker fences their ranges off the uplink.
	NoUplink bool
}

type meshEnvIn struct {
	Subnet string
	Ladder []string
	ID     string
	Source string // exits.Source*: the level the ladder came from
}

func (in meshIn) nameOf(id string) string {
	for _, n := range in.Nodes {
		if n.ID == id {
			return n.Name
		}
	}
	return id
}

func (m *meshSvc) gather(ctx context.Context) (meshIn, error) {
	ns, err := m.st.Nodes.List(ctx)
	if err != nil {
		return meshIn{}, err
	}
	in := meshIn{}
	stackOrg := map[string]string{}
	m.refreshAll(ctx, ns)
	members, err := m.st.OperatedMembers.List(ctx)
	if err != nil {
		return meshIn{}, err
	}
	for _, n := range ns {
		if n.Status == node.StatusPending || n.Status == StateNeedsRejoin { // no transit address yet; or cut off until it rejoins with new keys
			continue
		}
		mn := meshNodeIn{Name: n.Name, Node: mesh.Node{ID: n.ID, PublicKey: n.WGPublicKey, Port: MeshWGPort, Transit: transitOf(n)}}
		m.mu.Lock()
		f, haveF := m.facts[n.ID]
		mn.Fresh = haveF && time.Since(m.at[n.ID]) < factsFresh
		mn.ExitKey = m.exitPK[n.ID]
		if mn.PublicKey == "" {
			mn.PublicKey = m.wgPK[n.ID]
		}
		m.mu.Unlock()
		if !haveF {
			// Not reached yet (a node that just joined): what it reported
			// at join, so peers can dial it before its tunnel is up.
			if jt, err := m.st.JoinTokens.GetByNode(ctx, n.ID); err == nil && jt.Facts != "" {
				haveF = json.Unmarshal([]byte(jt.Facts), &f) == nil
			}
		}
		if mn.Fresh {
			mn.Hears = map[string]int{}
			for k := range f.Seen {
				mn.Hears[k] = 1
			}
			m.mu.Lock()
			for k, smp := range m.rx[n.ID] {
				if ev := smp.ev(time.Now()); ev != 0 {
					mn.Hears[k] = ev // bytes beat a handshake up to 3 min old
				}
			}
			m.mu.Unlock()
		}
		if haveF {
			mn.Ifaces = ifacePrefixes(f)
			mn.Public = publicAddrs(f)
			if f.WGPort > 0 && f.WGPort < 65536 {
				mn.Port = uint16(f.WGPort)
			}
		}
		envs, err := m.st.Environments.ListByNode(ctx, n.ID)
		if err != nil {
			return meshIn{}, err
		}
		for _, e := range envs {
			sub, err := netip.ParsePrefix(e.Subnet)
			if err != nil {
				continue
			}
			mn.Subnets = append(mn.Subnets, sub)
			org, ok := stackOrg[e.StackID]
			if !ok {
				st, err := m.st.Stacks.Get(ctx, e.StackID)
				if err != nil {
					return meshIn{}, err
				}
				org = st.OrgID
				stackOrg[e.StackID] = org
			}
			// own = the node's own uplink: no ladder. Anything else is
			// routed, and a ladder with nothing left is a blackhole.
			res, own, err := envResolution(ctx, m.st, e, org, n)
			if err != nil {
				return meshIn{}, err
			}
			if !own {
				mn.Envs = append(mn.Envs, meshEnvIn{Subnet: e.Subnet, Ladder: res.Nodes, ID: e.ID, Source: res.Source})
			}
		}
		// a standby's network on this node: peers route to it, or the
		// standby's replies to its primary are lost
		for _, x := range members {
			if sub, err := netip.ParsePrefix(x.Subnet); err == nil && x.NodeID == n.ID {
				mn.Subnets = append(mn.Subnets, sub)
			}
		}
		mn.NoUplink = !hasEgress(n)
		in.Nodes = append(in.Nodes, mn)
	}
	return in, nil
}

// refreshAll reads every node at once, at most refreshCap at a time, so a
// node that hangs costs the cycle one refreshTimeout, not one per node in
// line. Only reads run in parallel: pushes keep their order (push).
func (m *meshSvc) refreshAll(ctx context.Context, ns []store.Node) {
	sem := make(chan struct{}, refreshCap)
	var wg sync.WaitGroup
	for _, n := range ns {
		if n.Status == node.StatusPending || n.Status == StateNeedsRejoin {
			continue
		}
		cl, ok := m.nodes(n.ID)
		if !ok {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			m.refresh(ctx, n.ID, cl)
		}()
	}
	wg.Wait()
}

// refresh reads a node's facts and exit public key; a node that does not
// answer keeps what was known, fresh for factsFresh (several missed reads),
// so one miss never drops it.
func (m *meshSvc) refresh(ctx context.Context, id string, cl MeshNode) {
	cctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	if f, err := cl.Facts(cctx); err == nil {
		m.mu.Lock()
		m.facts[id], m.at[id] = f, time.Now()
		m.sampleRx(id, f, m.at[id])
		m.mu.Unlock()
		m.keepPublic(ctx, id, publicAddrs(f))
		m.checkWide(ctx, id, f)
	}
	m.mu.Lock()
	have := m.exitPK[id] != ""
	m.mu.Unlock()
	if have {
		return
	}
	if info, err := cl.MeshInfo(cctx); err == nil {
		m.mu.Lock()
		m.wgPK[id] = info.WGPublic
		m.exitPK[id] = info.ExitPublic
		m.mu.Unlock()
	}
}

func ifacePrefixes(f worker.Facts) []netip.Prefix {
	var out []netip.Prefix
	for _, i := range f.Interfaces {
		out = append(out, i.LANs()...)
	}
	return out
}

// publicOf is a node's public addresses from its last known facts.
func (m *meshSvc) publicOf(id string) []netip.Addr {
	m.mu.Lock()
	f, ok := m.facts[id]
	m.mu.Unlock()
	if ok {
		return publicAddrs(f)
	}
	// Not reached since the panel started (its tunnel may be down): the
	// addresses it last reported.
	v, _, _ := m.st.Settings.Get(context.Background(), publicKey(id))
	var out []netip.Addr
	for _, s := range strings.Fields(v) {
		if a, err := netip.ParseAddr(s); err == nil {
			out = append(out, a)
		}
	}
	return out
}

// publicKey is the setting holding a node's last reported public addresses,
// kept so the liveness check has somewhere to dial after a panel restart.
func publicKey(id string) string { return "node.public." + id }

// keepPublic stores a node's public addresses when they changed.
func (m *meshSvc) keepPublic(ctx context.Context, id string, as []netip.Addr) {
	var ss []string
	for _, a := range as {
		ss = append(ss, a.String())
	}
	v := strings.Join(ss, " ")
	if old, _, err := m.st.Settings.Get(ctx, publicKey(id)); err == nil && old != v {
		if err := m.st.Settings.Set(ctx, publicKey(id), v); err != nil {
			slog.Warn("mesh: keep public addresses", "node", id, "err", err)
		}
	}
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// isPublicAddr: global unicast, not private, not CGNAT.
func isPublicAddr(a netip.Addr) bool {
	return a.IsGlobalUnicast() && !a.IsPrivate() && !cgnat.Contains(a)
}

func publicAddrs(f worker.Facts) []netip.Addr {
	var out []netip.Addr
	for _, i := range f.Interfaces {
		if !i.Public {
			continue
		}
		for _, s := range i.Prefixes {
			if p, err := netip.ParsePrefix(s); err == nil {
				if a := p.Addr().Unmap(); isPublicAddr(a) {
					out = append(out, a)
				}
			}
		}
	}
	return out
}

// pairBlock is the /30 of exit pair idx; the client is .1 and the exit .2.
func pairBlock(idx int) (cAddr, sAddr netip.Addr) {
	b := exitNet.As4()
	b[2], b[3] = byte(idx*4/256), byte(idx*4%256)
	b[3]++
	cAddr = netip.AddrFrom4(b)
	b[3]++
	sAddr = netip.AddrFrom4(b)
	return cAddr, sAddr
}

// pairIdx is pair {client, exit}'s index in pairs, the lowest free one
// added when the pair is new; -1 when all maxPairs are in use.
func pairIdx(pairs map[[2]string]int, client, exit string) int {
	k := [2]string{client, exit}
	if i, ok := pairs[k]; ok {
		return i
	}
	used := map[int]bool{}
	for _, i := range pairs {
		used[i] = true
	}
	for i := range maxPairs {
		if !used[i] {
			pairs[k] = i
			return i
		}
	}
	return -1
}

// routes decides how nodes without a working tunnel reach each other. A
// pair is up when either side hears the other (Hears 1); one that a side
// reports silent (Hears -1) for downConfirm is down. A pair nobody can
// judge keeps its last state, so stale or missing facts never drop a route. Routes are
// shortest paths over the up pairs (mesh.Routes): any number of hops,
// preferring public nodes.
func (m *meshSvc) routes(in meshIn, now time.Time) map[[2]string]string {
	byID := map[string]meshNodeIn{}
	var ids []string
	for _, n := range in.Nodes {
		if mesh.Transit.Contains(n.Transit) && n.PublicKey != "" {
			byID[n.ID] = n
			ids = append(ids, n.ID)
		}
	}
	sort.Strings(ids)
	hears := func(a, b meshNodeIn) int {
		if !a.Fresh {
			return 0
		}
		return a.Hears[b.PublicKey]
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	prev := m.next
	up := map[[2]string]bool{}
	for i, a := range ids {
		for _, b := range ids[i+1:] {
			na, nb := byID[a], byID[b]
			k := mesh.PairKey(a, b)
			ea, eb := hears(na, nb), hears(nb, na)
			switch {
			case ea > 0 || eb > 0:
				up[k] = true
				delete(m.down, k)
			case ea < 0 || eb < 0:
				if _, ok := m.down[k]; !ok {
					m.down[k] = now
				}
				// Until confirmed, as last time: a routed pair whose direct
				// path is still dead must not lose its route meanwhile.
				up[k] = now.Sub(m.down[k]) < downConfirm && prev[[2]string{a, b}] == ""
			default:
				up[k] = prev[[2]string{a, b}] == "" // unknown: as last time
			}
		}
	}
	m.up = up
	pub := func(id string) bool { return len(mesh.FilterAddrs(byID[id].Public)) > 0 }
	// ponytail: hop count, not latency; weigh tunnels by latency once
	// clusters have paths of equal length that differ much.
	return mesh.Routes(ids, func(a, b string) bool { return up[mesh.PairKey(a, b)] }, pub)
}

// buildMesh is the whole plan: one spec per node. Pure, so it is tested with
// plain values.
func buildMesh(in meshIn) map[string]worker.MeshSpec {
	byID := map[string]meshNodeIn{}
	var all []mesh.Node
	for _, n := range in.Nodes {
		byID[n.ID] = n
		all = append(all, n.Node)
	}
	usable := func(n meshNodeIn) bool { return mesh.Transit.Contains(n.Transit) }
	if in.Pairs == nil {
		in.Pairs = map[[2]string]int{}
	}

	next := func(src, dst string) string { return in.Next[[2]string{src, dst}] }

	// Per client node: its links by exit node and the sources routed over each.
	type linkPlan struct{ sources []string }
	clientLinks := map[string]map[string]*linkPlan{}
	specs := map[string]worker.MeshSpec{}

	for _, n := range in.Nodes {
		if !usable(n) {
			continue
		}
		spec := worker.MeshSpec{ListenPort: int(n.Port)}
		spec.Address = netip.PrefixFrom(n.Transit, mesh.Transit.Bits())
		spec.Peers, _ = mesh.Peers(n.Node, all, next)

		// One subject per env, its rule block fixed by its network: an env
		// arriving or leaving never moves another env's rules, so no ladder
		// of an untouched env restarts (a restart clears its rules: its
		// traffic would leave by the uplink until the next tick).
		envs := slices.Clone(n.Envs)
		slices.SortFunc(envs, func(a, b meshEnvIn) int { return strings.Compare(a.Subnet, b.Subnet) })
		clientLinks[n.ID] = map[string]*linkPlan{}
		for _, e := range envs {
			pref, ok := envPref(e.Subnet)
			if !ok {
				continue
			}
			srcs := []string{e.Subnet}
			// An empty ladder is kept: it blackholes the env's internet, and
			// never falls back to the own uplink.
			var ids []string
			for _, id := range e.Ladder {
				if x, ok := byID[id]; id == n.ID || ok && usable(x) {
					ids = append(ids, id)
				}
			}
			ls := worker.LadderSpec{Subject: exits.Subject{Sources: srcs, PrefBase: pref}}
			for _, id := range ids {
				if id == n.ID {
					ls.Rungs = append(ls.Rungs, exits.Rung{NodeID: id, Own: true, Target: pingTarget})
					continue
				}
				x := byID[id]
				idx := pairIdx(in.Pairs, n.ID, id)
				if idx < 0 {
					continue // ponytail: maxPairs exit pairs in use; widen ExitNet if a cluster needs more
				}
				_, sAddr := pairBlock(idx)
				ls.Rungs = append(ls.Rungs, exits.Rung{NodeID: id, Iface: exits.Iface(id),
					Table: exitTableLink + mesh.Slot(x.Transit), Target: sAddr.String()})
				lp := clientLinks[n.ID][id]
				if lp == nil {
					lp = &linkPlan{}
					clientLinks[n.ID][id] = lp
				}
				lp.sources = append(lp.sources, srcs...)
			}
			spec.Ladders = append(spec.Ladders, ls)
		}
		if n.NoUplink {
			for _, e := range n.Envs {
				spec.NoUplink = append(spec.NoUplink, e.Subnet)
			}
			sort.Strings(spec.NoUplink)
		}
		specs[n.ID] = spec
	}

	// Links on the client side, serves on the exit side, from the same table.
	for cid, links := range clientLinks {
		c := byID[cid]
		cs := mesh.Slot(c.Transit)
		spec := specs[cid]
		ids := make([]string, 0, len(links))
		for id := range links {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, xid := range ids {
			x := byID[xid]
			if c.ExitKey == "" || x.ExitKey == "" {
				continue // the node has not told us its exit key yet
			}
			xs := mesh.Slot(x.Transit)
			idx, ok := in.Pairs[[2]string{cid, xid}]
			if !ok {
				continue
			}
			cAddr, sAddr := pairBlock(idx)
			srcs := uniq(links[xid].sources)
			xt := x.Transit
			spec.Links = append(spec.Links, exits.Link{
				Iface: exits.Iface(xid), Port: exitPortBase + idx, PeerKey: x.ExitKey,
				Endpoint: netip.AddrPortFrom(xt, uint16(exitPortBase+idx)).String(),
				Addr:     netip.PrefixFrom(cAddr, 30).String(),
				Table:    exitTableLink + xs, Sources: srcs,
			})
			ex := specs[xid]
			ex.Serves = append(ex.Serves, exits.Serve{
				Iface: exits.ServeIface(cid), Port: exitPortBase + idx, PeerKey: c.ExitKey,
				Addr:     netip.PrefixFrom(sAddr, 30).String(),
				PeerAddr: netip.PrefixFrom(cAddr, 32).String(),
				Subnets:  srcs,
				Table:    exitTableServ + cs, Mark: exitMarkBase + cs, Pref: exitPrefServe + cs,
			})
			specs[xid] = ex
		}
		specs[cid] = spec
	}
	for id, sp := range specs {
		sort.Slice(sp.Serves, func(i, j int) bool { return sp.Serves[i].Iface < sp.Serves[j].Iface })
		specs[id] = sp
	}
	return specs
}

// envPref is the first of the two ip rule priorities of the env on network
// sub: fixed by the network's /24 in the cluster pool, so below exitPrefServe.
func envPref(sub string) (int, bool) {
	p, err := netip.ParsePrefix(sub)
	if err != nil || !mesh.Supernet.Contains(p.Addr()) {
		return 0, false
	}
	a, base := p.Addr().As4(), mesh.Supernet.Addr().As4()
	return exitPrefBase + 2*(int(a[1]-base[1])<<8|int(a[2])), true
}

func uniq(in []string) []string {
	s := append([]string(nil), in...)
	sort.Strings(s)
	return slices.Compact(s)
}

// rxSample is what the controller knows of the bytes a node received from
// one peer: the last count, when it was first read and when it last moved.
type rxSample struct {
	n              int64
	first, changed time.Time
}

// ev is the sample's verdict: 1 when bytes moved within rxSilent, -1 when
// they have not for rxSilent, 0 when there is not enough history yet.
func (s rxSample) ev(now time.Time) int {
	if !s.changed.IsZero() && now.Sub(s.changed) < rxSilent {
		return 1
	}
	last := s.first
	if s.changed.After(last) {
		last = s.changed
	}
	if now.Sub(last) >= rxSilent {
		return -1
	}
	return 0
}

// sampleRx records a node's per-peer received bytes. m.mu is held.
func (m *meshSvc) sampleRx(id string, f worker.Facts, now time.Time) {
	if m.rx == nil {
		m.rx = map[string]map[string]rxSample{}
	}
	seen := m.rx[id]
	if seen == nil {
		seen = map[string]rxSample{}
		m.rx[id] = seen
	}
	for k, n := range f.Rx {
		s, ok := seen[k]
		switch {
		case !ok:
			s = rxSample{n: n, first: now}
		case n != s.n:
			s.n, s.changed = n, now
		}
		seen[k] = s
	}
}

// saveRoutes keeps the routing decision, so a restarted controller pushes
// the same routes before it has heard from any node.
func (m *meshSvc) saveRoutes(ctx context.Context, next map[[2]string]string) {
	rows := make([][3]string, 0, len(next))
	for k, v := range next {
		rows = append(rows, [3]string{k[0], k[1], v})
	}
	slices.SortFunc(rows, func(a, b [3]string) int { return strings.Compare(a[0]+a[1], b[0]+b[1]) })
	b, _ := json.Marshal(rows)
	if err := m.st.Settings.Set(ctx, routesKey, string(b)); err != nil {
		slog.Warn("mesh: keep routes", "err", err)
	}
}

// loadRoutes reads the routing decision saved before a restart.
func (m *meshSvc) loadRoutes(ctx context.Context) {
	v, ok, err := m.st.Settings.Get(ctx, routesKey)
	if err != nil || !ok || v == "" {
		return
	}
	var rows [][3]string
	if json.Unmarshal([]byte(v), &rows) != nil {
		return
	}
	next := map[[2]string]string{}
	for _, r := range rows {
		next[[2]string{r[0], r[1]}] = r[2]
	}
	m.mu.Lock()
	m.next = next
	m.mu.Unlock()
}

// loadPairs reads the exit pairs' indices, dropping those of nodes gone.
func (m *meshSvc) loadPairs(ctx context.Context, in meshIn) map[[2]string]int {
	out := map[[2]string]int{}
	v, ok, err := m.st.Settings.Get(ctx, pairsKey)
	if err != nil || !ok || v == "" {
		return out
	}
	var rows []struct {
		C, X string
		I    int
	}
	if json.Unmarshal([]byte(v), &rows) != nil {
		return out
	}
	known := map[string]bool{}
	for _, n := range in.Nodes {
		known[n.ID] = true
	}
	for _, r := range rows {
		if known[r.C] && known[r.X] {
			out[[2]string{r.C, r.X}] = r.I
		}
	}
	return out
}

// savePairs keeps the exit pairs' indices.
func (m *meshSvc) savePairs(ctx context.Context, pairs map[[2]string]int) {
	type row struct {
		C, X string
		I    int
	}
	rows := make([]row, 0, len(pairs))
	for k, i := range pairs {
		rows = append(rows, row{k[0], k[1], i})
	}
	slices.SortFunc(rows, func(a, b row) int { return a.I - b.I })
	b, _ := json.Marshal(rows)
	if err := m.st.Settings.Set(ctx, pairsKey, string(b)); err != nil {
		slog.Warn("mesh: keep exit pairs", "err", err)
	}
}

// wideProblem opens a warning for a node that reports an interface prefix on
// the cluster pool wider than an env network, and clears it when the node
// stops. The pool ignores such a prefix, so a new env could overlap it.
func (o *Orchestrator) wideProblem(ctx context.Context, nodeID string, ps []netip.Prefix) {
	key := "alert.mesh-wide-prefix." + nodeID
	if len(ps) == 0 {
		o.clearProblem(ctx, key)
		return
	}
	name := nodeID
	if n, err := o.store.Nodes.Get(ctx, nodeID); err == nil {
		name = n.Name
	}
	var l []string
	for _, p := range ps[:min(len(ps), 3)] {
		l = append(l, p.String())
	}
	more := ""
	if len(ps) > 3 {
		more = fmt.Sprintf(" and %d more", len(ps)-3)
	}
	o.openProblem(ctx, key, SevWarning, fmt.Sprintf("%s reports %s%s on the cluster network pool (wider than an env network, or too many): the pool ignores them, so new envs may overlap.", name, strings.Join(l, ", "), more))
}
