package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/mesh"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
)

// WithNode names the node a Docker call is for. The DockerRouter sends the
// call to that node's client; a call without one fails with docker.ErrNoNode,
// so every caller has to decide which node it means:
//
//   - env-bound work (deploy, logs, exec, terminal, forward, shares, volumes,
//     limits) runs on the env's node (nodeOfEnv, nodeOfTile);
//   - controller-only work (proxy inspect, ingress reopen, panel backup) runs
//     on the controller (withController);
//   - multi-env jobs (push, org and server config, image watch) decide per env;
//   - per-node work (VIP rebuild, prune) loops over the nodes (eachNode).
func WithNode(ctx context.Context, nodeID string) context.Context {
	return docker.WithNode(ctx, nodeID)
}

// DockerRouter is the one Docker the service tree holds: it picks the node's
// client from the node id in ctx. A single-node install has one client.
type DockerRouter struct {
	mu      sync.RWMutex
	clients map[string]Docker
	// OwnRegistry answers stackr's registry host (Pull); nil = none.
	OwnRegistry func(ctx context.Context) string
	// ToolReady makes sure a node's tool image can be pulled (EnsureTool);
	// nil = nothing to do.
	ToolReady func(ctx context.Context, nodeID string) error
	// Gate is asked on every call with whether the node has a client; its
	// error refuses the call (offline, too old). nil = no gate.
	Gate func(ctx context.Context, nodeID string, connected bool) error
	// Closed says whether a tile's containers run without internet (see
	// closeSpec); nil = every tile is open.
	Closed func(ctx context.Context, tileID string) (bool, error)
	// Used lists the addresses taken on ctx's node, for picking closed ones.
	Used func(ctx context.Context) (map[netip.Addr]bool, error)
	// Rules makes sure the node's firewall drops these closed ranges, building
	// it now when it does not yet; its error refuses the create. nil = nothing
	// to do.
	Rules func(ctx context.Context, closed []netip.Prefix) error
}

// NewRouter routes to the given clients, by node id.
func NewRouter(clients map[string]Docker) *DockerRouter {
	r := &DockerRouter{clients: map[string]Docker{}}
	for id, c := range clients {
		r.clients[id] = c
	}
	return r
}

// Set adds or replaces a node's client (a worker coming up, step 2).
func (r *DockerRouter) Set(nodeID string, c Docker) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clients[nodeID] = c
}

// Remove drops a node's client.
func (r *DockerRouter) Remove(nodeID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.clients, nodeID)
}

// pick is the client for the node in ctx. No node is a bug in the caller;
// a node with no client is a node that is not connected.
func (r *DockerRouter) pick(ctx context.Context) (Docker, error) {
	id, ok := docker.NodeFrom(ctx)
	if !ok {
		return nil, docker.ErrNoNode
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.clients[id]
	if r.Gate != nil {
		if err := r.Gate(ctx, id, ok); err != nil {
			return nil, err
		}
	}
	// The panel's Gate (Orchestrator.gate) refuses a node with no client
	// first, as a NodeDownError that names it for admins only; this is the
	// gateless router's (tests), which names no node: members read it.
	if !ok {
		return nil, fmt.Errorf("%w: no connection to the node", errs.ErrBusy)
	}
	return c, nil
}

// via runs f on the client for ctx's node.
func via[T any](r *DockerRouter, ctx context.Context, f func(Docker) (T, error)) (T, error) {
	c, err := r.pick(ctx)
	if err != nil {
		var zero T
		return zero, err
	}
	return f(c)
}

// do is via for calls that answer only an error.
func (r *DockerRouter) do(ctx context.Context, f func(Docker) error) error {
	c, err := r.pick(ctx)
	if err != nil {
		return err
	}
	return f(c)
}

func (r *DockerRouter) Run(ctx context.Context, spec docker.ContainerSpec) (string, error) {
	spec.Image = r.pinnedLocal(ctx, spec.Image)
	return r.gated(ctx, spec, func(c Docker, s docker.ContainerSpec) (string, error) { return c.Run(ctx, s) })
}

func (r *DockerRouter) Create(ctx context.Context, spec docker.ContainerSpec) (string, error) {
	spec.Image = r.pinnedLocal(ctx, spec.Image)
	return r.gated(ctx, spec, func(c Docker, s docker.ContainerSpec) (string, error) { return c.Create(ctx, s) })
}

func (r *DockerRouter) HostInfo(ctx context.Context) (docker.HostInfo, error) {
	return via(r, ctx, func(c Docker) (docker.HostInfo, error) { return c.HostInfo(ctx) })
}

func (r *DockerRouter) Start(ctx context.Context, id string) error {
	return r.do(ctx, func(c Docker) error {
		if err := r.refuseOpenStart(ctx, c, id, true); err != nil {
			return err
		}
		return c.Start(ctx, id)
	})
}

// StartWithoutRemoval checks the same network policy as Start, retaining the
// reviewed repair container if it cannot be started safely.
func (r *DockerRouter) StartWithoutRemoval(ctx context.Context, id string) error {
	return r.do(ctx, func(c Docker) error {
		if err := r.refuseOpenStart(ctx, c, id, false); err != nil {
			return err
		}
		return c.Start(ctx, id)
	})
}

// ErrStaleOpen is a start refused: the container of a tile with no internet
// holds an open address, so it was removed. Its owner makes it again through
// Create on its next pass.
var ErrStaleOpen = errors.New("the container was made while its tile had internet; it was removed and is made again")

// refuseOpenStart is the gate of a start of an existing container, which
// Create does not see: a closed tile's container with an open address on a
// layout 2 network never starts. Normal starts may discard it; repair keeps
// the container for inspection. Unreadable = refused.
func (r *DockerRouter) refuseOpenStart(ctx context.Context, c Docker, id string, remove bool) error {
	if r.Closed == nil {
		return nil
	}
	tileID, role, err := r.ownerOf(ctx, c, id)
	if err != nil {
		return err
	}
	if tileID == "" || role == "pause" {
		return nil
	}
	closed, err := r.Closed(ctx, tileID)
	if err != nil || !closed {
		return err
	}
	d, err := c.Inspect(ctx, id)
	if err != nil {
		return err
	}
	l2, err := c.ListNetworks(ctx, map[string]string{docker.LabelLayout: "2"})
	if err != nil {
		return err
	}
	// A stopped container lists no address, and an unpinned one gets an open
	// address on start: on a layout 2 network only a closed pin or a closed
	// current address is safe to start.
	for n, ip := range d.Networks {
		if !slices.Contains(l2, n) {
			continue
		}
		if p := d.Pinned[n]; p != "" {
			ip = p
		}
		if a, perr := netip.ParseAddr(ip); perr == nil && mesh.Supernet.Contains(a) &&
			docker.ClosedRange(netip.PrefixFrom(a, docker.NetBits)).Contains(a) {
			continue
		}
		if !remove {
			return errs.Conflictf("The repair replica does not have an approved closed address.")
		}
		if err := c.StopRemove(ctx, id); err != nil {
			return err
		}
		return fmt.Errorf("%w: %s on %s", ErrStaleOpen, id, n)
	}
	return nil
}

func (r *DockerRouter) Stop(ctx context.Context, id string) error {
	return r.do(ctx, func(c Docker) error { return c.Stop(ctx, id) })
}

func (r *DockerRouter) Restart(ctx context.Context, id string) error {
	return r.do(ctx, func(c Docker) error {
		if err := r.refuseOpenStart(ctx, c, id, true); err != nil {
			return err
		}
		return c.Restart(ctx, id)
	})
}

func (r *DockerRouter) UpdateRestart(ctx context.Context, id, policy string) error {
	return r.do(ctx, func(c Docker) error { return c.UpdateRestart(ctx, id, policy) })
}

func (r *DockerRouter) StopRemove(ctx context.Context, id string) error {
	return r.do(ctx, func(c Docker) error { return c.StopRemove(ctx, id) })
}

func (r *DockerRouter) RemoveStopped(ctx context.Context, id string) error {
	return r.do(ctx, func(c Docker) error { return c.RemoveStopped(ctx, id) })
}

func (r *DockerRouter) CopyTo(ctx context.Context, id, dir, name string, mode int64, data []byte) error {
	return r.do(ctx, func(c Docker) error { return c.CopyTo(ctx, id, dir, name, mode, data) })
}

func (r *DockerRouter) Rename(ctx context.Context, id, name string) error {
	return r.do(ctx, func(c Docker) error { return c.Rename(ctx, id, name) })
}

func (r *DockerRouter) Pause(ctx context.Context, id string) error {
	return r.do(ctx, func(c Docker) error { return c.Pause(ctx, id) })
}

func (r *DockerRouter) Unpause(ctx context.Context, id string) error {
	return r.do(ctx, func(c Docker) error { return c.Unpause(ctx, id) })
}

func (r *DockerRouter) List(ctx context.Context, labels map[string]string) ([]docker.Container, error) {
	return via(r, ctx, func(c Docker) ([]docker.Container, error) { return c.List(ctx, labels) })
}

func (r *DockerRouter) Inspect(ctx context.Context, id string) (docker.Detail, error) {
	return via(r, ctx, func(c Docker) (docker.Detail, error) { return c.Inspect(ctx, id) })
}

func (r *DockerRouter) Wait(ctx context.Context, id string) (int, error) {
	return via(r, ctx, func(c Docker) (int, error) { return c.Wait(ctx, id) })
}

func (r *DockerRouter) EnsureNetwork(ctx context.Context, name string, subnet netip.Prefix, labels map[string]string) error {
	return r.do(ctx, func(c Docker) error { return c.EnsureNetwork(ctx, name, subnet, labels) })
}

func (r *DockerRouter) UsedSubnets(ctx context.Context) ([]netip.Prefix, error) {
	return via(r, ctx, func(c Docker) ([]netip.Prefix, error) { return c.UsedSubnets(ctx) })
}

func (r *DockerRouter) RemoveNetwork(ctx context.Context, name string) error {
	return r.do(ctx, func(c Docker) error { return c.RemoveNetwork(ctx, name) })
}

func (r *DockerRouter) ListNetworks(ctx context.Context, labels map[string]string) ([]string, error) {
	return via(r, ctx, func(c Docker) ([]string, error) { return c.ListNetworks(ctx, labels) })
}

func (r *DockerRouter) Gateways(ctx context.Context, labels map[string]string) ([]string, error) {
	return via(r, ctx, func(c Docker) ([]string, error) { return c.Gateways(ctx, labels) })
}

func (r *DockerRouter) Connect(ctx context.Context, network, containerID string, aliases []string, ipv4 string) error {
	return r.do(ctx, func(c Docker) error {
		if r.Closed == nil {
			return c.Connect(ctx, network, containerID, aliases, ipv4)
		}
		tileID, role, err := r.ownerOf(ctx, c, containerID)
		if err != nil {
			return err
		}
		if tileID == "" || role == "pause" {
			return c.Connect(ctx, network, containerID, aliases, ipv4)
		}
		closed, err := r.Closed(ctx, tileID)
		if err != nil || !closed {
			if err != nil {
				return err
			}
			return c.Connect(ctx, network, containerID, aliases, ipv4)
		}
		return r.withClosed(ctx, c, []docker.NetAttach{{Name: network, IPv4: ipv4}}, func(n []docker.NetAttach) error {
			return c.Connect(ctx, network, containerID, aliases, n[0].IPv4)
		})
	})
}

func (r *DockerRouter) Disconnect(ctx context.Context, network, containerID string) error {
	return r.do(ctx, func(c Docker) error { return c.Disconnect(ctx, network, containerID) })
}

func (r *DockerRouter) NetworkMembers(ctx context.Context, network string) ([]string, error) {
	return via(r, ctx, func(c Docker) ([]string, error) { return c.NetworkMembers(ctx, network) })
}

func (r *DockerRouter) MemberAddr(ctx context.Context, network, containerID string) (ip, cidr string, err error) {
	c, err := r.pick(ctx)
	if err != nil {
		return "", "", err
	}
	return c.MemberAddr(ctx, network, containerID)
}

func (r *DockerRouter) CreateVolume(ctx context.Context, name, driver string, opts, labels map[string]string) error {
	return r.do(ctx, func(c Docker) error { return c.CreateVolume(ctx, name, driver, opts, labels) })
}

func (r *DockerRouter) RemoveVolume(ctx context.Context, name string) error {
	return r.do(ctx, func(c Docker) error { return c.RemoveVolume(ctx, name) })
}

func (r *DockerRouter) InspectVolume(ctx context.Context, name string) (docker.VolumeInfo, error) {
	return via(r, ctx, func(c Docker) (docker.VolumeInfo, error) { return c.InspectVolume(ctx, name) })
}

func (r *DockerRouter) VolumeDevice(ctx context.Context, name string) (found bool, device string, err error) {
	err = r.do(ctx, func(c Docker) error {
		var e error
		found, device, e = c.VolumeDevice(ctx, name)
		return e
	})
	return
}

func (r *DockerRouter) ListVolumes(ctx context.Context, labels map[string]string) ([]docker.VolumeInfo, error) {
	return via(r, ctx, func(c Docker) ([]docker.VolumeInfo, error) { return c.ListVolumes(ctx, labels) })
}

func (r *DockerRouter) EnsureTool(ctx context.Context) error {
	if id, ok := docker.NodeFrom(ctx); ok && r.ToolReady != nil {
		if err := r.ToolReady(ctx, id); err != nil {
			return fmt.Errorf("tool image: %w", err)
		}
	}
	return r.do(ctx, func(c Docker) error { return c.EnsureTool(ctx) })
}

func (r *DockerRouter) TarVolume(ctx context.Context, name string, w io.Writer, live bool) error {
	return r.do(ctx, func(c Docker) error { return c.TarVolume(ctx, name, w, live) })
}

func (r *DockerRouter) UntarVolume(ctx context.Context, name string, rd io.Reader) error {
	return r.do(ctx, func(c Docker) error { return c.UntarVolume(ctx, name, rd) })
}

// Pull fetches ref on ctx's node. An image of stackr's own registry
// (registry.<panel domain>/...) is loaded under its localhost:5000 name from
// the registry on the controller (docker.Client.Pull). A tag ref is then
// tagged with the ref, so containers name it as given; Docker refuses to tag
// a digest ref, so that one is used under its localhost name everywhere
// instead (pinnedLocal).
func (r *DockerRouter) Pull(ctx context.Context, ref, auth string, log io.Writer) error {
	return r.do(ctx, func(c Docker) error {
		if local, ok := r.ownLocal(ctx, ref); ok {
			if err := c.Pull(ctx, local, "", log); err != nil {
				return err
			}
			if strings.Contains(ref, "@") {
				return nil
			}
			return c.Tag(ctx, local, ref)
		}
		return c.Pull(ctx, ref, auth, log)
	})
}

// ownLocal maps an image of stackr's own registry to its localhost:5000 name.
func (r *DockerRouter) ownLocal(ctx context.Context, ref string) (string, bool) {
	own := r.ownRegistry(ctx)
	if own == "" {
		return "", false
	}
	path, ok := strings.CutPrefix(ref, own+"/")
	if !ok {
		return "", false
	}
	return "localhost:" + installspec.RegistryPort + "/" + path, true
}

// pinnedLocal is the name a digest ref of the own registry has on a node.
func (r *DockerRouter) pinnedLocal(ctx context.Context, ref string) string {
	if local, ok := r.ownLocal(ctx, ref); ok && strings.Contains(ref, "@") {
		return local
	}
	return ref
}

// ownRegistry is RegistryHost, "" until the orchestrator sets it.
func (r *DockerRouter) ownRegistry(ctx context.Context) string {
	if r.OwnRegistry == nil {
		return ""
	}
	return r.OwnRegistry(ctx)
}

// LocalDigest asks for an image of stackr's registry by its localhost name:
// the loaded copy is checked against the registry's.
func (r *DockerRouter) LocalDigest(ctx context.Context, ref string) (string, error) {
	if local, ok := r.ownLocal(ctx, ref); ok {
		ref = local
	}
	return via(r, ctx, func(c Docker) (string, error) { return c.LocalDigest(ctx, ref) })
}

func (r *DockerRouter) Tag(ctx context.Context, src, dst string) error {
	return r.do(ctx, func(c Docker) error { return c.Tag(ctx, src, dst) })
}

func (r *DockerRouter) RemoveImage(ctx context.Context, ref string) error {
	return r.do(ctx, func(c Docker) error { return c.RemoveImage(ctx, ref) })
}

func (r *DockerRouter) ListImages(ctx context.Context, labels map[string]string) ([]docker.Image, error) {
	return via(r, ctx, func(c Docker) ([]docker.Image, error) { return c.ListImages(ctx, labels) })
}

func (r *DockerRouter) PruneImages(ctx context.Context, labels map[string]string, keep []string) (removed []string, bytes int64, err error) {
	c, err := r.pick(ctx)
	if err != nil {
		return nil, 0, err
	}
	return c.PruneImages(ctx, labels, keep)
}

func (r *DockerRouter) PruneDangling(ctx context.Context, labels map[string]string) (n int, bytes int64, err error) {
	c, err := r.pick(ctx)
	if err != nil {
		return 0, 0, err
	}
	return c.PruneDangling(ctx, labels)
}

func (r *DockerRouter) BuildCachePrune(ctx context.Context, builder string, olderThan time.Duration) (n int, total string, err error) {
	c, err := r.pick(ctx)
	if err != nil {
		return 0, "", err
	}
	return c.BuildCachePrune(ctx, builder, olderThan)
}

func (r *DockerRouter) RemoveBuilder(ctx context.Context, name string) error {
	return r.do(ctx, func(c Docker) error { return c.RemoveBuilder(ctx, name) })
}

func (r *DockerRouter) EnsureBuilder(ctx context.Context, name string, memMB int) error {
	return r.do(ctx, func(c Docker) error { return c.EnsureBuilder(ctx, name, memMB) })
}

func (r *DockerRouter) Build(
	ctx context.Context,
	builder, dir, dockerfile, tag string,
	buildArgs, labels map[string]string,
	log io.Writer,
) (imageID string, err error) {
	return via(r, ctx, func(c Docker) (string, error) {
		return c.Build(ctx, builder, dir, dockerfile, tag, buildArgs, labels, log)
	})
}

func (r *DockerRouter) Save(ctx context.Context, ref string, w io.Writer) error {
	return r.do(ctx, func(c Docker) error { return c.Save(ctx, ref, w) })
}

func (r *DockerRouter) Load(ctx context.Context, ref string, rd io.Reader) error {
	return r.do(ctx, func(c Docker) error { return c.Load(ctx, ref, rd) })
}

func (r *DockerRouter) Logs(ctx context.Context, id string, tail int) (string, error) {
	return via(r, ctx, func(c Docker) (string, error) { return c.Logs(ctx, id, tail) })
}

func (r *DockerRouter) StreamLogs(ctx context.Context, id string, tail int) (lines <-chan string, stop func(), err error) {
	c, err := r.pick(ctx)
	if err != nil {
		return nil, nil, err
	}
	return c.StreamLogs(ctx, id, tail)
}

func (r *DockerRouter) Exec(ctx context.Context, id string, cmd []string) (string, error) {
	return via(r, ctx, func(c Docker) (string, error) { return c.Exec(ctx, id, cmd) })
}

func (r *DockerRouter) ExecStream(
	ctx context.Context,
	id string,
	cmd []string,
	stdin io.Reader,
) (out io.Reader, wait func() error, err error) {
	c, err := r.pick(ctx)
	if err != nil {
		return nil, nil, err
	}
	return c.ExecStream(ctx, id, cmd, stdin)
}

// ExecAction and ExecRunning take their node from ctx, as every call here does:
// the exec id names no node, so the caller's ctx must carry it (the tile leaf does).
func (r *DockerRouter) ExecAction(ctx context.Context, id string, s docker.ActionSpec) (docker.ActionResult, error) {
	return via(r, ctx, func(c Docker) (docker.ActionResult, error) { return c.ExecAction(ctx, id, s) })
}

func (r *DockerRouter) ExecRunning(ctx context.Context, execID string) (bool, error) {
	return via(r, ctx, func(c Docker) (bool, error) { return c.ExecRunning(ctx, execID) })
}

func (r *DockerRouter) ExecExit(ctx context.Context, execID string) (int, bool, error) {
	type end struct {
		code  int
		ended bool
	}
	e, err := via(r, ctx, func(c Docker) (end, error) {
		code, ended, err := c.ExecExit(ctx, execID)
		return end{code, ended}, err
	})
	return e.code, e.ended, err
}

func (r *DockerRouter) ExecTTY(ctx context.Context, id string, cmd []string) (
	conn io.ReadWriteCloser, resize func(cols, rows uint) error, exit func() (int, error), err error) {
	c, err := r.pick(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	return c.ExecTTY(ctx, id, cmd)
}

func (r *DockerRouter) Stats(ctx context.Context, id string) (docker.Usage, error) {
	return via(r, ctx, func(c Docker) (docker.Usage, error) { return c.Stats(ctx, id) })
}

// ErrNetworkUpgrade is a closed tile asked to join a network made before the
// address layout with a closed range (docker.Layout 1): the network has to be
// rebuilt first. Nothing was created.
var ErrNetworkUpgrade = errors.New("the network needs a one-time upgrade before a tile can run without internet")

// gated is the one gate a container passes to be created or run: it needs an
// owner (a tile or a system role), and a tile with no internet gets an
// address from the closed range of every stackr network it joins, which one
// firewall rule drops. Host network containers have no address to pick.
func (r *DockerRouter) gated(ctx context.Context, spec docker.ContainerSpec, f func(Docker, docker.ContainerSpec) (string, error)) (string, error) {
	tileID, sys := spec.Labels[tile.LabelTile], spec.Labels[docker.LabelSystem]
	if tileID == "" && sys == "" {
		return "", fmt.Errorf("container %q has no owner label (stackr.tile or stackr.system): refused", spec.Name)
	}
	c, err := r.pick(ctx)
	if err != nil {
		return "", err
	}
	if spec.HostNetwork || tileID == "" || r.Closed == nil || spec.Labels[tile.LabelRole] == "pause" {
		return f(c, spec)
	}
	closed, err := r.Closed(ctx, tileID)
	if err != nil || !closed {
		if err != nil {
			return "", err
		}
		return f(c, spec)
	}
	var id string
	err = r.withClosed(ctx, c, spec.Networks, func(n []docker.NetAttach) error {
		s := spec
		s.Networks = n
		s.DNS = []string{closedDNS} // closed wins over any DNS the spec set
		var err error
		id, err = f(c, s)
		return err
	})
	return id, err
}

// closedDNS is the only upstream resolver a closed container is given: a
// TEST-NET address that is never routed, so outside lookups go nowhere (the
// embedded DNS still answers sibling names itself) and the closed-range drop
// catches the attempt. A loopback host resolver would be forwarded to from the
// host's namespace, which no source-address rule sees.
const closedDNS = "192.0.2.53"

// closeAttempts is how often a pick that raced another container is redone.
const closeAttempts = 5

// withClosed runs f with nets pinned into the closed range, and again with
// fresh picks when Docker says an address is already in use (another create
// took it since the list).
func (r *DockerRouter) withClosed(ctx context.Context, c Docker, nets []docker.NetAttach, f func([]docker.NetAttach) error) error {
	skip := map[netip.Addr]bool{}
	for try := 0; ; try++ {
		pinned, err := r.closeNets(ctx, c, nets, skip)
		if err != nil {
			return err
		}
		err = f(pinned)
		if err == nil || try == closeAttempts || !docker.IsAddrInUse(err) {
			return err
		}
		for _, n := range pinned {
			if a, perr := netip.ParseAddr(n.IPv4); perr == nil {
				skip[a] = true
			}
		}
	}
}

// closeNets is nets with an address from the closed range pinned on every
// network inside the cluster supernet. A network of the first layout has no
// closed range: ErrNetworkUpgrade. skip holds addresses a try found taken.
func (r *DockerRouter) closeNets(ctx context.Context, c Docker, nets []docker.NetAttach, skip map[netip.Addr]bool) ([]docker.NetAttach, error) {
	out := slices.Clone(nets)
	var used map[netip.Addr]bool
	var ranges []netip.Prefix
	for i, n := range out {
		_, cidr, err := c.MemberAddr(ctx, n.Name, "-")
		if err != nil {
			return nil, err
		}
		sub, err := netip.ParsePrefix(cidr)
		if err != nil || !mesh.Supernet.Contains(sub.Addr()) {
			continue
		}
		layout2, err := c.ListNetworks(ctx, map[string]string{docker.LabelLayout: "2"})
		if err != nil {
			return nil, err
		}
		if !slices.Contains(layout2, n.Name) {
			return nil, fmt.Errorf("%w: %s", ErrNetworkUpgrade, n.Name)
		}
		ranges = append(ranges, docker.ClosedRange(sub))
		if used == nil {
			if r.Used == nil {
				return nil, errors.New("no address book to pick a closed address from")
			}
			if used, err = r.Used(ctx); err != nil {
				return nil, err
			}
			maps.Copy(used, skip)
		}
		if n.IPv4 != "" {
			a, perr := netip.ParseAddr(n.IPv4)
			if perr != nil || !docker.ClosedRange(sub).Contains(a) {
				return nil, fmt.Errorf("pinned address %s on %s is outside the closed range of a tile without internet", n.IPv4, n.Name)
			}
			continue
		}
		a, ok := pickAddr(sub, used)
		if !ok {
			return nil, fmt.Errorf("no free closed address on %s", n.Name)
		}
		used[a] = true
		out[i].IPv4 = a.String()
	}
	if len(ranges) > 0 && r.Rules != nil {
		if err := r.Rules(ctx, ranges); err != nil {
			return nil, fmt.Errorf("the firewall does not drop the closed range yet: %w", err)
		}
	}
	return out, nil
}

// ownerOf is the tile label and role of container id, "" when it is not
// listed (the daemon then answers the connect itself). A failed read is an
// error: the container may be a closed tile's.
func (r *DockerRouter) ownerOf(ctx context.Context, c Docker, id string) (tileID, role string, err error) {
	cs, err := c.List(ctx, nil)
	if err != nil {
		return "", "", err
	}
	for _, x := range cs {
		if x.ID == id || x.Name == id {
			return x.Labels[tile.LabelTile], x.Labels[tile.LabelRole], nil
		}
	}
	return "", "", nil
}
