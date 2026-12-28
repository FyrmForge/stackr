package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/mesh"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/extconn"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/workerclient"
	"github.com/FyrmForge/stackr/internal/worker"
)

// Running an installed connector: one container per install on the node the
// install names, on a network of its own from the cluster pool. The loop
// makes the container match the install row, and warns when it does not stay
// up. The container is not a tile: no stackr.tile label, no mount, no
// published port, no capability, one network that nothing else joins.

// ErrConnectorNodeOld is a worker that has no connector route yet.
var ErrConnectorNodeOld = errs.Conflict{Msg: "This node needs a newer stackr to run connectors."}

const (
	// connectorPids caps processes and threads in a connector container.
	connectorPids = 256
	// connectorGrace is how long a new container is left alone before a
	// failed health check counts.
	connectorGrace = 20 * time.Second
	// connectorBadChecks failed checks in a row open the warning.
	connectorBadChecks = 2
	// connectorDefaultCall is the deadline of a call whose context has none.
	connectorDefaultCall = worker.ConnectorTimeout
	// connectorHealthWait is the deadline of one health check.
	connectorHealthWait = 5 * time.Second
	// connectorRunBudget is the deadline of one run of the loop.
	connectorRunBudget = 5 * time.Minute
	// nilInstall is an id no install has: a probe of a node's route asks it.
	nilInstall = "00000000-0000-0000-0000-000000000000"
)

// connectorNode is the part of a worker's client the connector pass through
// uses (workerclient.Client satisfies it; tests swap it).
type connectorNode interface {
	Connector(ctx context.Context, installID, method, path string, body []byte) (int, []byte, error)
}

// xconnRun is the state of the run loop.
type xconnRun struct {
	mu    sync.Mutex               // one run of the loop at a time
	busy  sync.Mutex               // guards inst
	inst  map[string]chan struct{} // install ids being ensured or removed: one at a time per install
	badMu sync.Mutex               // guards bad
	bad   map[string]int           // install id -> failed health checks in a row
	had   bool                     // the last run had installs: strays are looked for once more after the last goes
	// swept is the nodes a whole sweep has reached since the last run that had
	// installs; with no installs a node is swept until it is in here.
	swept map[string]bool
	// api is the controller's own listener set (nil before it starts).
	api *worker.APISet
	// A candidate token may use storage only during its named activation.
	activating sync.Map
	// dial calls a container on the controller's node; nil = worker.CallConnector.
	dial func(ctx context.Context, ip string, port int, method, path string, body []byte) (int, string, []byte, error)
	// node is a worker's connector client; nil = its extras client.
	node func(nodeID string) (connectorNode, error)
}

// connectorListener is the optional part of a worker's client that asks the
// worker to listen for an install's network now. An older worker lacks the
// route (workerclient.ErrConnectorRoute).
type connectorListener interface {
	ConnectorListen(ctx context.Context, installID string) (bool, error)
}

var (
	// connectorListenWait bounds the wait for a node's listener before the
	// container starts; connectorListenEvery is the pause between asks.
	connectorListenWait  = 5 * time.Second
	connectorListenEvery = 250 * time.Millisecond
)

// lockInstall is the lock of one install's container work (ensure, remove),
// so a long image pull on one install holds up no other. The wait ends with
// ctx.
func (x *xconnRun) lockInstall(ctx context.Context, id string) (func(), error) {
	for {
		x.busy.Lock()
		ch, held := x.inst[id]
		if !held {
			if x.inst == nil {
				x.inst = map[string]chan struct{}{}
			}
			ch = make(chan struct{})
			x.inst[id] = ch
			x.busy.Unlock()
			return func() {
				x.busy.Lock()
				delete(x.inst, id)
				x.busy.Unlock()
				close(ch)
			}, nil
		}
		x.busy.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// tryLockInstall is lockInstall without waiting: false when it is held.
func (x *xconnRun) tryLockInstall(id string) (func(), bool) {
	x.busy.Lock()
	defer x.busy.Unlock()
	if _, held := x.inst[id]; held {
		return nil, false
	}
	if x.inst == nil {
		x.inst = map[string]chan struct{}{}
	}
	ch := make(chan struct{})
	x.inst[id] = ch
	return func() {
		x.busy.Lock()
		delete(x.inst, id)
		x.busy.Unlock()
		close(ch)
	}, true
}

func connectorName(id string) string { return "stackr-xconn-" + id }

// connectorWarnKey is the alert key of the run warning of an install; the
// problem row is problem.xconn.<id>.run. Other xconn.<id>.* rows are not the
// run loop's.
func connectorWarnKey(id string) string { return "alert.xconn." + id + ".run" }

// installRunRef is what a node pulls: the install's image repository pinned
// by its digest. Image is the ref in the cluster registry (the import's
// local ref); a tag on it is dropped, the digest is the truth.
func installRunRef(in store.ConnectorInstall) string {
	repo, _, _ := strings.Cut(in.Image, "@")
	if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
		repo = repo[:i]
	}
	return repo + "@" + in.Digest
}

// connectorSpec is the container an install runs as on its network.
func connectorSpec(in store.ConnectorInstall, gw netip.Addr) docker.ContainerSpec {
	s := docker.ContainerSpec{
		Name:  connectorName(in.ID),
		Image: installRunRef(in),
		Env: []string{
			"PORT=" + strconv.Itoa(in.Port),
			"STACKR_URL=http://" + gw.String() + ":" + strconv.Itoa(extconn.APIPort),
			"STACKR_TOKEN=" + in.Token,
		},
		Labels: map[string]string{
			installspec.LabelRole:     worker.ConnectorRole,
			worker.LabelConnector:     in.ID,
			worker.LabelConnectorPort: strconv.Itoa(in.Port),
			// Docker merges the image's labels in: empty, so an inherited tile or member never counts
			docker.LabelSystem: "connector",
			"stackr.tile":      "",
			"stackr.member":    "",
		},
		Networks:   []docker.NetAttach{{Name: worker.ConnectorNetwork(in.ID)}},
		CapDrop:    []string{"ALL"},
		PidsLimit:  connectorPids,
		MemLimitMB: in.MemoryMB,
		CPULimit:   in.CPULimit,
		Restart:    "always",
		// the root file system is read only; /tmp is the connector's scratch
		NoNewPrivileges: true,
		ReadOnlyRoot:    true,
		Tmpfs:           map[string]string{"/tmp": "size=64m,mode=1777"},
	}
	s.Labels[installspec.LabelSpec] = connectorStamp(s, in.TokenHash)
	return s
}

// connectorStamp is a hash of the spec, with the token stood in for by the
// hash the row keeps of it, so the label shows nothing of the token and a
// new token still changes the stamp.
func connectorStamp(s docker.ContainerSpec, tokenHash string) string {
	s.Env = slices.Clone(s.Env)
	for i, e := range s.Env {
		if strings.HasPrefix(e, "STACKR_TOKEN=") {
			s.Env[i] = "STACKR_TOKEN=" + tokenHash
		}
	}
	s.Labels = map[string]string{
		installspec.LabelRole:     s.Labels[installspec.LabelRole],
		worker.LabelConnector:     s.Labels[worker.LabelConnector],
		worker.LabelConnectorPort: s.Labels[worker.LabelConnectorPort],
	}
	b, _ := json.Marshal(s)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// connectorClient is the worker client for a node.
func (o *Orchestrator) connectorClient(nodeID string) (connectorNode, error) {
	if o.xconn.node != nil {
		return o.xconn.node(nodeID)
	}
	c, err := o.nodeExtras(nodeID)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// NodeRunsConnectors is nil when the node can host a connector: the
// controller always, a worker when it has the connector route.
func (o *Orchestrator) NodeRunsConnectors(ctx context.Context, nodeID string) error {
	id, err := o.controllerID(ctx)
	if err != nil || id == nodeID {
		return err
	}
	if err := o.nodeUp(ctx, nodeID); err != nil {
		return err
	}
	c, err := o.connectorClient(nodeID)
	if err != nil {
		return err
	}
	if _, _, err := c.Connector(ctx, nilInstall, http.MethodGet, "/healthz", nil); errors.Is(err, workerclient.ErrConnectorRoute) {
		return ErrConnectorNodeOld
	} else if err != nil && !errors.Is(err, workerclient.ErrConnectorUnreachable) { // the probe's install is not hosted: its 404 is the answer wanted
		return err
	}
	return nil
}

// connectorContainers are the install's containers on its node.
// The labels alone are not enough: a container inherits the labels of its
// image, a name it cannot.
func (o *Orchestrator) connectorContainers(ctx context.Context, id, nodeID string) ([]docker.Container, error) {
	cs, err := o.docker.List(WithNode(ctx, nodeID), map[string]string{
		installspec.LabelRole: worker.ConnectorRole, worker.LabelConnector: id,
	})
	return slices.DeleteFunc(cs, func(c docker.Container) bool { return c.Name != connectorName(id) }), err
}

// setConnectorSubnet writes the install's block on its row.
func (o *Orchestrator) setConnectorSubnet(ctx context.Context, id, subnet string) error {
	return o.extconn.SetSubnet(ctx, id, subnet)
}

// ownConnectorNet refuses a network of the install's name that is not the
// install's: one without its label, or on another block than its row says
// (an existing network is accepted by name alone by EnsureNetwork).
func (o *Orchestrator) ownConnectorNet(ctx context.Context, in store.ConnectorInstall, name string, want netip.Prefix) error {
	names, err := o.docker.ListNetworks(ctx, map[string]string{docker.LabelManaged: "true", worker.LabelConnector: in.ID})
	if err != nil {
		return err
	}
	if !slices.Contains(names, name) {
		return errs.Conflictf("A network named %s exists that is not %s's. Remove it, then try again.", name, in.Label)
	}
	if !want.IsValid() { // an adopted network: its block is read from it
		return nil
	}
	if _, cidr, err := o.docker.MemberAddr(ctx, name, ""); err == nil {
		if got, perr := netip.ParsePrefix(cidr); perr == nil && got.Masked() != want.Masked() {
			return errs.Conflictf("The network of %s is on %s, not the block %s recorded for it.", in.Label, got, want)
		}
	}
	return nil
}

// connectorNet makes the install's network on its node and returns the row
// with its subnet. The block comes from the cluster pool the way an
// environment's does (docker.EnsureReserved, so no two networks share one)
// and is written on the row before the network is made. A block the install
// kept from another node that this node cannot use is replaced by a new one.
// The network is made with the subnet's first usable address as its gateway:
// that is where every connector path expects stackr (see extconn.Gateway).
func (o *Orchestrator) connectorNet(ctx context.Context, in store.ConnectorInstall) (store.ConnectorInstall, error) {
	nctx := WithNode(ctx, in.NodeID)
	cctx := docker.WithFirstGateway(nctx)
	name := worker.ConnectorNetwork(in.ID)
	labels := map[string]string{worker.LabelConnector: in.ID}
	if internal, scoped := docker.IPv4Bridge(cctx); scoped {
		labels[connectorBridgeLabel(!internal)] = "true"
	}
	if p, err := netip.ParsePrefix(in.Subnet); err == nil && mesh.Supernet.Contains(p.Addr()) {
		err := o.docker.EnsureNetwork(cctx, name, p, labels)
		if !errors.Is(err, docker.ErrSubnetTaken) {
			if err == nil {
				err = o.ownConnectorNet(nctx, in, name, p)
			}
			if err == nil {
				err = o.connectorGatewayRight(nctx, in, name, p, labels)
			}
			return in, err
		}
	}
	if in.Subnet != "" {
		if err := o.setConnectorSubnet(ctx, in.ID, ""); err != nil {
			return in, err
		}
		in.Subnet = ""
	}
	p, err := docker.EnsureReserved(cctx, o.docker, o.nodePool, name, labels, nil, func(p netip.Prefix) error {
		return o.setConnectorSubnet(ctx, in.ID, p.String())
	})
	if err != nil {
		return in, err
	}
	if !p.IsValid() { // the network was already there: it must be the install's, then read its block
		if err := o.ownConnectorNet(nctx, in, name, netip.Prefix{}); err != nil {
			return in, err
		}
		_, cidr, merr := o.docker.MemberAddr(nctx, name, "")
		if p, err = netip.ParsePrefix(cidr); merr != nil || err != nil {
			return in, fmt.Errorf("the network of %s exists but its block is unknown", in.Label)
		}
		if err := o.setConnectorSubnet(ctx, in.ID, p.String()); err != nil {
			return in, err
		}
		if err := o.connectorGatewayRight(nctx, in, name, p, labels); err != nil {
			return in, err
		}
	}
	if !mesh.Supernet.Contains(p.Addr()) {
		return in, errs.Conflictf("No private network of the cluster pool could be made for %s.", in.Label)
	}
	in.Subnet = p.String()
	return in, nil
}

// connectorGatewayRight makes sure the network's gateway is the first usable
// address of its block: every address stackr uses for the connector (the
// listener, the firewall rules, STACKR_URL) is computed from the block. A
// network made by an older build has the first address of the daemon's range
// instead. It is replaced when nothing but the install's own container is on
// it (that container is made again by the caller); a network somebody else
// uses is refused with a plain sentence, so a mismatch is never silent.
func (o *Orchestrator) connectorGatewayRight(ctx context.Context, in store.ConnectorInstall, name string, block netip.Prefix, labels map[string]string) error {
	want, err := extconn.Gateway(block.String())
	if err != nil {
		return nil
	}
	gws, err := o.docker.Gateways(ctx, map[string]string{docker.LabelManaged: "true", worker.LabelConnector: in.ID})
	if err != nil {
		return err
	}
	// only a gateway inside the install's block counts: a daemon that gives
	// new bridges an IPv6 range reports a second one
	var bad string
	for _, g := range gws {
		if a, perr := netip.ParseAddr(g); perr == nil && block.Contains(a) && a != want {
			bad = g
		}
	}
	if bad == "" {
		return nil
	}
	members, err := o.docker.NetworkMembers(ctx, name)
	if err != nil {
		return err
	}
	if len(members) > 0 {
		own, err := o.connectorContainers(ctx, in.ID, in.NodeID)
		if err != nil {
			return err
		}
		// refuse before anything is stopped: a foreign member stays, so the
		// connector must not be taken down for nothing
		if slices.ContainsFunc(members, func(m string) bool {
			return !slices.ContainsFunc(own, func(c docker.Container) bool { return c.ID == m })
		}) {
			return errs.Conflictf("The network of %s has the gateway %s, not %s, and something else is on it. Remove %s, then try again.", in.Label, bad, want, name)
		}
		for _, c := range own {
			if err := o.docker.StopRemove(ctx, c.ID); err != nil && !errors.Is(err, docker.ErrNotFound) {
				return err
			}
		}
		if members, err = o.docker.NetworkMembers(ctx, name); err != nil {
			return err
		}
	}
	if len(members) > 0 {
		return errs.Conflictf("The network of %s has the gateway %s, not %s, and something else is on it. Remove %s, then try again.", in.Label, bad, want, name)
	}
	if err := o.docker.RemoveNetwork(ctx, name); err != nil {
		return err
	}
	if err := o.docker.EnsureNetwork(docker.WithFirstGateway(ctx), name, block, labels); err != nil {
		return err
	}
	return o.ownConnectorNet(ctx, in, name, block)
}

// ensureConnector makes one install's container match its row. It returns
// the container's id.
func (o *Orchestrator) ensureConnector(ctx context.Context, in store.ConnectorInstall) (string, error) {
	stage, err := o.connectorActiveStage(in)
	if err != nil {
		return "", err
	}
	if !connectorActivating(ctx, in.ID) {
		if err := o.connectorServingAvailable(ctx, in.ID, stage != nil); err != nil {
			return "", err
		}
	}
	// A node only ever loads an image from the cluster registry.
	if !strings.HasPrefix(in.Image, docker.ClusterPrefix) {
		return "", errs.Conflictf("The image of %s is not in the cluster registry.", in.Label)
	}
	n, err := o.nodeLeaf().Get(ctx, in.NodeID)
	if errors.Is(err, errs.ErrNotFound) {
		return "", errs.Conflictf("The node of %s is gone. Move it to another node.", in.Label)
	}
	if err != nil {
		return "", err
	}
	if err := o.nodeUp(ctx, n.ID); err != nil {
		return "", err
	}
	if err := o.NodeRunsConnectors(ctx, n.ID); err != nil {
		return "", err
	}
	if err := o.checkLimits(ctx, n, in.CPULimit, in.MemoryMB, "cpu", "memory"); err != nil {
		return "", err
	}
	nctx := WithNode(ctx, n.ID)
	var spec docker.ContainerSpec
	if stage == nil {
		if in, err = o.connectorNet(ctx, in); err != nil {
			return "", err
		}
		gw, err := extconn.Gateway(in.Subnet)
		if err != nil {
			return "", err
		}
		spec = connectorSpec(in, gw)
	} else {
		public := slices.Contains(stage.Permissions, extmanifest.LifecyclePublicInternet)
		if public {
			if err := o.requireConnectorPublicInternet(ctx, in.ID, "active"); err != nil {
				return "", err
			}
		}
		row, gw, err := o.connectorLifecycleBridge(nctx, in, public)
		if err != nil {
			return "", err
		}
		in, spec = row, lifecycleActiveSpec(row, gw, stage)
	}
	cs, err := o.connectorContainers(ctx, in.ID, n.ID)
	if err != nil {
		return "", err
	}
	keep, stopped := "", false
	for _, c := range cs {
		if keep == "" && c.Labels[installspec.LabelSpec] == spec.Labels[installspec.LabelSpec] {
			keep, stopped = c.ID, c.State != "running"
		}
	}
	// The image is on the node before the old container goes: a registry that
	// fails must not take a working connector down.
	if keep == "" {
		if _, err := o.docker.LocalDigest(nctx, spec.Image); err != nil {
			if err := o.docker.Pull(nctx, spec.Image, "", io.Discard); err != nil {
				return "", fmt.Errorf("image of %s on %s: %w", in.Label, n.Name, err)
			}
		}
	}
	for _, c := range cs {
		if c.ID == keep {
			continue
		}
		if err := o.docker.StopRemove(nctx, c.ID); err != nil && !errors.Is(err, docker.ErrNotFound) {
			return "", fmt.Errorf("remove the old container of %s: %w", in.Label, err)
		}
	}
	if keep != "" && !stopped {
		return keep, nil
	}
	// The node's filter knows the new network before the first container
	// joins it: a source outside it is not filtered. A container left stopped
	// (a node reboot) waits for the same two steps.
	if err := o.filterBuildNode(nctx); err != nil {
		return "", fmt.Errorf("the firewall of %s could not be applied: %w", n.Name, err)
	}
	o.connectorListen(nctx, in, n.ID)
	if keep != "" {
		if err := o.docker.Start(nctx, keep); err != nil {
			return "", fmt.Errorf("start %s on %s: %w", in.Label, n.Name, err)
		}
		return keep, nil
	}
	id, err := o.docker.Run(nctx, spec)
	if err != nil {
		return "", fmt.Errorf("start %s on %s: %w", in.Label, n.Name, err)
	}
	return id, nil
}

// connectorListen makes the node listen on the install's network before the
// container starts, so its first call is not refused: the connector exits or
// restarts when it is. The controller binds at once; a worker is asked, and an
// older worker (no route) keeps finding the network on its own schedule. The
// wait is bounded: a late start is better than none.
func (o *Orchestrator) connectorListen(ctx context.Context, in store.ConnectorInstall, nodeID string) {
	ctx, cancel := context.WithTimeout(ctx, connectorListenWait)
	defer cancel()
	ctl, err := o.controllerID(ctx)
	if err != nil {
		return
	}
	var ask func() (bool, error)
	if nodeID == ctl {
		if o.xconn.api == nil {
			return
		}
		ask = func() (bool, error) {
			o.xconn.api.Sync(ctx)
			_, ok := o.xconn.api.Addr(in.ID)
			return ok, nil
		}
	} else {
		c, err := o.connectorClient(nodeID)
		l, ok := c.(connectorListener)
		if err != nil || !ok {
			return
		}
		ask = func() (bool, error) { return l.ConnectorListen(ctx, in.ID) }
	}
	for {
		ok, err := ask()
		if err != nil {
			if !errors.Is(err, workerclient.ErrConnectorRoute) {
				slog.Warn("connectors: node not asked to listen", "install", in.ID, "err", err)
			}
			return
		}
		if ok {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(connectorListenEvery):
		}
	}
}

// EnsureConnector makes one install's container match its row now, for the
// flow that just changed it (install, update, move, limits). It does not wait
// for health: see ConnectorHealthy.
func (o *Orchestrator) EnsureConnector(ctx context.Context, installID string) error {
	unlock, err := o.xconn.lockInstall(ctx, installID)
	if err != nil {
		return err
	}
	defer unlock()
	in, err := o.extconn.Get(ctx, installID)
	if err != nil {
		return err
	}
	_, err = o.ensureConnector(ctx, in)
	o.connectorWarn(ctx, in, err)
	if err == nil {
		// after the new copy runs: a move must not take the old one down before the pull
		o.removeStrayConnectors(ctx, installID)
	}
	return err
}

// ConnectorHealthy is nil when the install's container answers GET /healthz
// with a 2xx through the path stackr uses to call it.
func (o *Orchestrator) ConnectorHealthy(ctx context.Context, installID string) error {
	ctx, cancel := context.WithTimeout(ctx, connectorHealthWait)
	defer cancel()
	st, _, err := o.CallInstall(ctx, installID, http.MethodGet, "/healthz", nil)
	if err != nil {
		return err
	}
	if st < 200 || st > 299 {
		return fmt.Errorf("the connector answered %d to its health check", st)
	}
	return nil
}

// CallInstall sends one request to an installed connector and returns its
// status and answer (at most 4 MB). On the controller it dials the
// container's address on the install's network; on another node it goes
// through that node's /v1/connector/<install id>/ route. A call without a
// deadline gets 35 seconds.
func (o *Orchestrator) CallInstall(ctx context.Context, installID, method, path string, body []byte) (int, []byte, error) {
	if !worker.ValidConnectorPath(path) {
		return 0, nil, errs.Invalidf("path", "That path is not allowed.")
	}
	in, err := o.extconn.Get(ctx, installID)
	if err != nil {
		return 0, nil, err
	}
	if err := o.connectorActiveCall(ctx, in, method, path); err != nil {
		return 0, nil, err
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, connectorDefaultCall)
		defer cancel()
	}
	if err := o.nodeUp(ctx, in.NodeID); err != nil {
		return 0, nil, err
	}
	ctl, err := o.controllerID(ctx)
	if err != nil {
		return 0, nil, err
	}
	if in.NodeID != ctl {
		c, err := o.connectorClient(in.NodeID)
		if err != nil {
			return 0, nil, err
		}
		st, out, err := c.Connector(ctx, in.ID, method, path, body)
		if errors.Is(err, workerclient.ErrConnectorRoute) {
			err = ErrConnectorNodeOld
		}
		return st, out, err
	}
	cs, err := o.connectorContainers(ctx, in.ID, ctl)
	if err != nil {
		return 0, nil, err
	}
	sub, perr := netip.ParsePrefix(in.Subnet)
	for _, c := range cs {
		if c.State != "running" || c.Labels[worker.LabelConnector] != in.ID || c.Labels[installspec.LabelRole] != worker.ConnectorRole {
			continue
		}
		ip, aerr := netip.ParseAddr(c.Nets[worker.ConnectorNetwork(in.ID)])
		port, nerr := strconv.Atoi(c.Labels[worker.LabelConnectorPort])
		if perr != nil || aerr != nil || nerr != nil || !sub.Contains(ip) {
			continue
		}
		dial := o.xconn.dial
		if dial == nil {
			dial = worker.CallConnector
		}
		st, _, out, err := dial(ctx, ip.String(), port, method, path, body)
		return st, out, err
	}
	return 0, nil, errs.Conflictf("%s is not running.", in.Label)
}

// ConnectorLogs follows the log of an install's container on its node, in
// docker.StreamLogs' line format. tail is how many past lines come first.
func (o *Orchestrator) ConnectorLogs(
	ctx context.Context,
	installID string,
	tail int,
	since func(container string) time.Time, // as in FollowLogsSince; may be nil
) (<-chan string, func(), error) {
	in, err := o.extconn.Get(ctx, installID)
	if err != nil {
		return nil, nil, err
	}
	cs, err := o.connectorContainers(ctx, in.ID, in.NodeID)
	if err != nil {
		return nil, nil, err
	}
	// A crash looping container is when the log is wanted: the running one,
	// else any that is left.
	pick := -1
	for i, c := range cs {
		if pick < 0 || c.State == "running" {
			pick = i
		}
	}
	if pick < 0 {
		return nil, nil, errs.Conflictf("%s has no container.", in.Label)
	}
	ctx, tail = logsSince(WithNode(ctx, in.NodeID), cs[pick].ID, tail, since)
	return o.docker.StreamLogs(ctx, cs[pick].ID, tail)
}

// removeStrayConnectors removes the containers of install id (every id when
// "") that run on a node the row does not name, and the container and
// network of an install whose row is gone. A node that does not answer is
// left for the next run.
func (o *Orchestrator) removeStrayConnectors(ctx context.Context, only string) {
	rows, err := o.extconn.ListAll(ctx)
	if err != nil {
		return
	}
	nodeOf := map[string]string{}
	for _, in := range rows {
		nodeOf[in.ID] = in.NodeID
	}
	_ = o.eachNode(ctx, func(ctx context.Context, n store.Node) error {
		if n.Role == node.Worker && n.Status != node.StatusOnline {
			return nil
		}
		if only == "" && len(rows) == 0 && o.xconn.swept[n.ID] {
			return nil
		}
		sel := map[string]string{installspec.LabelRole: worker.ConnectorRole}
		if only != "" {
			sel[worker.LabelConnector] = only
		}
		cs, err := o.docker.List(ctx, sel)
		if err != nil {
			return nil
		}
		failed := false
		for _, c := range cs {
			id := c.Labels[worker.LabelConnector]
			if c.Name != connectorName(id) { // not made by stackr: an image's own labels
				continue
			}
			if want, ok := nodeOf[id]; ok && want == n.ID {
				continue
			}
			release, ok, busy := o.claimStray(ctx, id, n.ID, only)
			if !ok {
				failed = failed || busy // a flow works on it: looked at again next run
				continue
			}
			if err := o.docker.StopRemove(ctx, c.ID); err != nil && !errors.Is(err, docker.ErrNotFound) {
				slog.Warn("connectors: stray container not removed", "node", n.Name, "err", err)
				failed = true
				release()
				continue
			}
			if err := o.docker.RemoveNetwork(ctx, worker.ConnectorNetwork(id)); err != nil && !errors.Is(err, docker.ErrNotFound) {
				slog.Warn("connectors: stray network not removed", "node", n.Name, "err", err)
				failed = true
			}
			release()
		}
		if !o.removeStrayConnectorNets(ctx, n, only, nodeOf) {
			failed = true
		}
		// swept only after a pass that removed everything it found: a failed
		// removal is tried again on the next run
		if only == "" && !failed {
			if o.xconn.swept == nil {
				o.xconn.swept = map[string]bool{}
			}
			o.xconn.swept[n.ID] = true
		}
		return nil
	})
}

// claimStray takes the install's lock and looks at its row again: the rows
// were read before the lists, so an install made since, or one a move or its
// rollback just put on this node, is no stray. The loop's sweep (only "")
// never waits for a flow; EnsureConnector's (only = id) already holds the lock.
func (o *Orchestrator) claimStray(ctx context.Context, id, nodeID, only string) (release func(), ok, busy bool) {
	release = func() {}
	if only == "" {
		unlock, got := o.xconn.tryLockInstall(id)
		if !got {
			return nil, false, true
		}
		release = unlock
	}
	if row, err := o.extconn.Get(ctx, id); err == nil && row.NodeID == nodeID {
		release()
		return nil, false, false
	}
	return release, true, false
}

// removeStrayConnectorNets drops the networks of installs that are not on
// node n (any, or only one), left when a container went another way. Docker
// refuses one that still has a member. It is false when something was not
// removed.
func (o *Orchestrator) removeStrayConnectorNets(ctx context.Context, n store.Node, only string, nodeOf map[string]string) (ok bool) {
	names, err := o.docker.ListNetworks(ctx, map[string]string{docker.LabelManaged: "true"})
	if err != nil {
		return false
	}
	ok = true
	for _, name := range names {
		id, found := strings.CutPrefix(name, worker.ConnectorNetwork(""))
		if !found || (only != "" && id != only) {
			continue
		}
		if want, live := nodeOf[id]; live && want == n.ID {
			continue
		}
		release, claimed, busy := o.claimStray(ctx, id, n.ID, only)
		if !claimed {
			ok = ok && !busy
			continue
		}
		if err := o.docker.RemoveNetwork(ctx, name); err != nil && !errors.Is(err, docker.ErrNotFound) {
			slog.Warn("connectors: stray network not removed", "node", n.Name, "err", err)
			ok = false
		}
		release()
	}
	return ok
}

// RemoveConnectorRuntime stops the install's container and drops its network
// on its node, for the flow that removes the install. Nothing there is fine.
func (o *Orchestrator) RemoveConnectorRuntime(ctx context.Context, installID, nodeID string) error {
	unlock, err := o.xconn.lockInstall(ctx, installID)
	if err != nil {
		return err
	}
	defer unlock()
	nctx := WithNode(ctx, nodeID)
	cs, err := o.connectorContainers(ctx, installID, nodeID)
	if err != nil {
		return err
	}
	for _, c := range cs {
		if err := o.docker.StopRemove(nctx, c.ID); err != nil && !errors.Is(err, docker.ErrNotFound) {
			return err
		}
	}
	if err := o.docker.RemoveNetwork(nctx, worker.ConnectorNetwork(installID)); err != nil && !errors.Is(err, docker.ErrNotFound) {
		return err
	}
	o.clearProblem(ctx, connectorWarnKey(installID))
	_ = o.store.Settings.Delete(ctx, connectorWarnKey(installID))
	return nil
}

// reconcileConnectors is the run loop: every install's container matches its
// row, strays are gone, and each install's warning is current. A node that is
// offline is skipped and tried again on the next tick.
func (o *Orchestrator) reconcileConnectors(ctx context.Context) {
	if !o.xconn.mu.TryLock() { // the last run is still going
		return
	}
	defer o.xconn.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, connectorRunBudget)
	defer cancel()
	o.reconcileConnectorLifecycle(ctx)
	rows, err := o.extconn.ListAll(ctx)
	if err != nil {
		slog.Warn("connectors: installs not read", "err", err)
		return
	}
	if len(rows) > 0 || o.xconn.had {
		o.xconn.swept = nil
	}
	// with no installs a node is swept until a sweep has reached it, then not again
	o.removeStrayConnectors(ctx, "")
	o.xconn.had = len(rows) > 0
	live := map[string]bool{}
	for _, in := range rows {
		live[in.ID] = true
		unlock, ok := o.xconn.tryLockInstall(in.ID)
		if !ok { // a flow is working on it; the next tick looks again
			continue
		}
		// the row was read before the lock: a flow may have moved or removed it since
		fresh, gerr := o.extconn.Get(ctx, in.ID)
		if gerr != nil {
			if errors.Is(gerr, errs.ErrNotFound) {
				delete(live, in.ID)
			}
			unlock()
			continue
		}
		in = fresh
		_, err := o.ensureConnector(ctx, in)
		if !errors.Is(err, errConnectorLifecycleActive) {
			o.connectorWarn(ctx, in, err)
		}
		unlock()
	}
	o.sweep(ctx, "xconn.", func(rest string) bool {
		id, kind, _ := strings.Cut(rest, ".")
		return kind != "run" || live[id]
	})
	o.tsProblems(ctx)
	o.detach(ctx, o.tsFollowWatch)
	o.ts.stopStuckRejoins(time.Now())
}

// connectorWarn opens or clears the install's run warning: its container is
// not up, keeps restarting, was killed for memory, or does not answer its
// health check. runErr is why the loop could not run it, if it could not.
func (o *Orchestrator) connectorWarn(ctx context.Context, in store.ConnectorInstall, runErr error) {
	key := connectorWarnKey(in.ID)
	open := func(msg string) {
		// Docker's words never carry the token; this is for any that did.
		o.openProblem(ctx, key, SevCritical, strings.ReplaceAll(msg, in.Token, "[token]"))
	}
	if runErr != nil {
		var down *NodeDownError
		if errors.As(runErr, &down) {
			open(fmt.Sprintf("%s is not running: its node %s is offline.", in.Label, down.Name))
		} else {
			slog.Warn("connectors: not running", "install", in.ID, "err", runErr)
			open(fmt.Sprintf("%s is not running.", in.Label))
		}
		return
	}
	cs, err := o.connectorContainers(ctx, in.ID, in.NodeID)
	if err != nil || len(cs) == 0 {
		return // not read: leave the warning as it is
	}
	nctx := WithNode(ctx, in.NodeID)
	d, err := o.docker.Inspect(nctx, cs[0].ID)
	if err != nil {
		return
	}
	switch {
	case o.crashSample(cs[0].ID, d.RestartCount, time.Now()):
		open(fmt.Sprintf("%s keeps restarting.", in.Label))
		return
	case d.OOMKilled:
		open(fmt.Sprintf("%s was killed for running out of memory. Give it more in its limits.", in.Label))
		return
	case !d.Running:
		open(fmt.Sprintf("%s is not running.", in.Label))
		return
	}
	if started, err := time.Parse(time.RFC3339Nano, d.Started); err == nil && time.Since(started) < connectorGrace {
		return
	}
	if err := o.ConnectorHealthy(ctx, in.ID); err != nil {
		o.xconn.badMu.Lock()
		if o.xconn.bad == nil {
			o.xconn.bad = map[string]int{}
		}
		o.xconn.bad[in.ID]++
		failing := o.xconn.bad[in.ID] >= connectorBadChecks
		o.xconn.badMu.Unlock()
		if failing {
			open(fmt.Sprintf("%s does not answer its health check.", in.Label))
		}
		return
	}
	o.xconn.badMu.Lock()
	delete(o.xconn.bad, in.ID)
	o.xconn.badMu.Unlock()
	o.clearProblem(ctx, key)
}
