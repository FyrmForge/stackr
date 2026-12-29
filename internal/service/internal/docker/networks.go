package docker

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"

	"github.com/FyrmForge/stackr/internal/mesh"
)

const (
	// NetBits is the size of one stackr network; a node's range is cut into
	// them (leaf/node reserves, never Docker). Docker's own default pools
	// run out near 30 networks.
	NetBits = 24
	// rangeBits is the prefix length of a node range: a host interface at least
	// this narrow sits inside one, so it blocks its whole subnet; a wider one
	// (a 10.0.0.0/8 LAN, loopback) blocks only the host's own address.
	rangeBits = 16
)

var (
	// ErrNeedsSubnet is EnsureNetwork refusing to invent a subnet: the
	// network is not there and the caller gave none. Reserve one and ask again.
	ErrNeedsSubnet = errors.New("docker: network does not exist and no subnet was given")
	// ErrSubnetTaken is Docker refusing a subnet as an overlap: something
	// else holds it that the caller's list did not show.
	ErrSubnetTaken = errors.New("docker: subnet is taken")
	// ErrNetworkIsolation means a named bridge exists with different isolation.
	ErrNetworkIsolation = errors.New("docker: network with this name has different isolation")
)

type ipv4BridgeKey struct{}

// WithIPv4Bridge requires a bridge with IPv6 disabled and the given mode.
func WithIPv4Bridge(ctx context.Context, internal bool) context.Context {
	return context.WithValue(ctx, ipv4BridgeKey{}, internal)
}

// IPv4Bridge gives the internal flag of a bridge constrained to IPv4.
func IPv4Bridge(ctx context.Context) (internal, constrained bool) {
	internal, constrained = ctx.Value(ipv4BridgeKey{}).(bool)
	return
}

// EnsureNetwork creates a plain bridge network carrying labels on the given
// subnet, which the caller reserved. One that already exists is fine (its
// labels and subnet are left as they are), so a zero subnet only asks
// whether it is there: ErrNeedsSubnet when it is not. Docker refusing the
// subnet as an overlap is ErrSubnetTaken. WithFirstGateway in ctx sets the
// subnet's first usable address as the gateway; without one a daemon takes the first address of the
// IPRange, which is not the subnet's first address.
func (d *Client) EnsureNetwork(ctx context.Context, name string, subnet netip.Prefix, labels map[string]string) error {
	internal, constrained := IPv4Bridge(ctx)
	// Every network, not a name filter: the filter is a SUBSTRING match.
	nets, err := d.cli.NetworkList(ctx, network.ListOptions{})
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(nets, func(n network.Summary) bool { return n.Name == name }); i >= 0 {
		if constrained {
			n := nets[i]
			if n.Internal != internal || n.EnableIPv6 || n.Driver != "bridge" {
				return ErrNetworkIsolation
			}
			for key, val := range labels {
				if n.Labels[key] != val {
					return ErrNetworkIsolation
				}
			}
		}
		if name != BuilderNetwork || inPool(nets[i]) {
			return nil
		}
		if err := d.dropBuilderNetwork(ctx, nets[i].ID); err != nil {
			return err
		}
	}
	if !subnet.IsValid() {
		return ErrNeedsSubnet
	}
	all := map[string]string{LabelManaged: "true"}
	maps.Copy(all, labels)
	all[LabelLayout] = "2"
	cfg := network.IPAMConfig{Subnet: subnet.Masked().String(), IPRange: OpenRange(subnet).String()}
	if FirstGateway(ctx) {
		cfg.Gateway = subnet.Masked().Addr().Next().String()
	}
	options := network.CreateOptions{
		Driver:   "bridge",
		Labels:   all,
		Internal: internal,
		IPAM:     &network.IPAM{Config: []network.IPAMConfig{cfg}},
	}
	if constrained {
		enabled := true
		disabled := false
		options.EnableIPv4 = &enabled
		options.EnableIPv6 = &disabled
	}
	_, err = d.cli.NetworkCreate(ctx, name, options)
	// A concurrent create of the same name reports "already exists"; both
	// callers wanted it.
	if err != nil && (cerrdefs.IsConflict(err) || strings.Contains(err.Error(), "already exists")) {
		if constrained {
			// Rechecking at the isolation boundary is the caller's responsibility.
			return ErrNetworkIsolation
		}
		return nil
	}
	if err != nil && isOverlap(err) {
		return fmt.Errorf("%w: %v", ErrSubnetTaken, err)
	}
	return err
}

// inPool: the network's subnet is a block of the cluster pool.
func inPool(n network.Summary) bool {
	for _, c := range n.IPAM.Config {
		if p, err := netip.ParsePrefix(c.Subnet); err == nil && mesh.Supernet.Contains(p.Addr()) {
			return true
		}
	}
	return false
}

// dropBuilderNetwork removes a BuilderNetwork made before it came from the
// cluster pool (Docker's default pool, which the tenant filter misses), and
// the builder container on it. The builder's cache volume stays, and buildx
// remakes the container on the new network at its next build.
func (d *Client) dropBuilderNetwork(ctx context.Context, id string) error {
	info, err := d.cli.NetworkInspect(ctx, id, network.InspectOptions{})
	if err != nil {
		return err
	}
	for cid := range info.Containers {
		if err := d.cli.ContainerRemove(ctx, cid, container.RemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
			return err
		}
	}
	return d.cli.NetworkRemove(ctx, id)
}

// DynamicRange is the upper half of subnet, where Docker hands out addresses
// on its own; the lower half is stackr's for pinned VIPs, so a container that
// starts first after a reboot can never take a tile's VIP.
func DynamicRange(subnet netip.Prefix) netip.Prefix {
	p := subnet.Masked()
	if p.Bits() >= 31 {
		return p
	}
	half := netip.PrefixFrom(p.Addr(), p.Bits()+1)
	a := p.Addr().As4()
	bit := p.Bits() // the first host bit
	a[bit/8] |= 0x80 >> (bit % 8)
	return netip.PrefixFrom(netip.AddrFrom4(a), half.Bits())
}

// LabelLayout marks how a network's addresses are split. Missing means layout
// 1 (Docker picks anywhere in the upper half); "2" is the quarter split, see
// OpenRange and ClosedRange. EnsureNetwork sets it on every network it creates.
const LabelLayout = "stackr.layout"

// Layout is the address layout a network's labels declare: 1 when missing.
func Layout(labels map[string]string) int {
	if labels[LabelLayout] == "2" {
		return 2
	}
	return 1
}

// OpenRange is the third quarter of subnet (.128/26 of a /24): where Docker
// picks for a layout 2 network.
func OpenRange(subnet netip.Prefix) netip.Prefix { return quarter(subnet, 2) }

// ClosedRange is the top quarter of subnet (.192/26 of a /24): addresses of
// containers with no internet, which one firewall rule drops.
func ClosedRange(subnet netip.Prefix) netip.Prefix { return quarter(subnet, 3) }

func quarter(subnet netip.Prefix, i uint32) netip.Prefix {
	p := subnet.Masked()
	if p.Bits() > 29 {
		return p
	}
	b := p.Addr().As4()
	n := binary.BigEndian.Uint32(b[:]) + i<<(32-p.Bits()-2)
	binary.BigEndian.PutUint32(b[:], n)
	return netip.PrefixFrom(netip.AddrFrom4(b), p.Bits()+2)
}

// StaticAddr is the pinned address for key in subnet's lower half (past the
// gateway): a stable hash, stepped past taken ones. "" when the half is full.
func StaticAddr(subnet netip.Prefix, key string, taken func(netip.Addr) bool) string {
	p := subnet.Masked()
	if !p.Addr().Is4() || p.Bits() > 29 {
		return ""
	}
	n := uint32(1) << (32 - p.Bits() - 1) // lower half size
	base := binary.BigEndian.Uint32(p.Addr().AsSlice())
	h := fnv32(key)
	for i := uint32(0); i < n; i++ {
		off := (h+i)%(n-2) + 2 // skip network .0 and gateway .1
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], base+off)
		a := netip.AddrFrom4(b)
		if !taken(a) {
			return a.String()
		}
	}
	return ""
}

// StaticClosedAddr is StaticAddr inside ClosedRange (the broadcast address
// left out): the stable pin of a container that has no internet.
func StaticClosedAddr(subnet netip.Prefix, key string, taken func(netip.Addr) bool) string {
	p := subnet.Masked()
	if !p.Addr().Is4() || p.Bits() > 29 {
		return ""
	}
	rng := ClosedRange(p)
	n := uint32(1) << (32 - rng.Bits())
	base := binary.BigEndian.Uint32(rng.Addr().AsSlice())
	h := fnv32(key)
	for i := uint32(0); i < n-1; i++ {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], base+(h+i)%(n-1))
		if a := netip.AddrFrom4(b); !taken(a) {
			return a.String()
		}
	}
	return ""
}

func fnv32(s string) uint32 {
	h := uint32(2166136261)
	for i := 0; i < len(s); i++ {
		h = (h ^ uint32(s[i])) * 16777619
	}
	return h
}

// UsedSubnets is every prefix a new network must stay clear of: the subnets
// of all Docker networks (any driver; IPv6 and subnet-less configs are
// skipped harmlessly) and the addresses of this host's interfaces.
// A remote node's interfaces come from its worker facts, not from this
// process's host: adding the panel host's bridges here made every worker
// "own" the controller's networks.
func (d *Client) UsedSubnets(ctx context.Context) ([]netip.Prefix, error) {
	nets, err := d.cli.NetworkList(ctx, network.ListOptions{})
	if err != nil {
		return nil, err
	}
	// Failing to read the interfaces only loses the host check; Docker still
	// refuses a block that overlaps one of its own networks.
	var addrs []net.Addr
	if !d.remote {
		addrs, _ = net.InterfaceAddrs()
	}
	return usedSubnets(nets, addrs), nil
}

// usedSubnets is the prefixes of the Docker networks and the interface
// addresses; see rangeBits for which interfaces block more than their address.
func usedSubnets(nets []network.Summary, addrs []net.Addr) []netip.Prefix {
	var used []netip.Prefix
	for _, n := range nets {
		for _, c := range n.IPAM.Config {
			if p, err := netip.ParsePrefix(c.Subnet); err == nil {
				used = append(used, p.Masked())
			}
		}
	}
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip, ok := netip.AddrFromSlice(ipn.IP)
		if !ok {
			continue
		}
		ip = ip.Unmap()
		if ones, _ := ipn.Mask.Size(); ip.Is4() && ones >= rangeBits {
			used = append(used, netip.PrefixFrom(ip, ones).Masked())
		} else {
			used = append(used, netip.PrefixFrom(ip, ip.BitLen()))
		}
	}
	return used
}

// FirstFree is the first /24 of rng overlapping nothing in used.
func FirstFree(rng netip.Prefix, used []netip.Prefix) (netip.Prefix, bool) {
	if !rng.Addr().Is4() || rng.Bits() > NetBits {
		return netip.Prefix{}, false
	}
	rng = rng.Masked()
	b := rng.Addr().As4()
	base := binary.BigEndian.Uint32(b[:])
	for i := range 1 << (NetBits - rng.Bits()) {
		binary.BigEndian.PutUint32(b[:], base+uint32(i)<<(32-NetBits))
		p := netip.PrefixFrom(netip.AddrFrom4(b), NetBits)
		if !slices.ContainsFunc(used, p.Overlaps) {
			return p, true
		}
	}
	return netip.Prefix{}, false
}

// isOverlap matches the refusals for a subnet already taken. Docker sends
// them as a plain 400, so only the text tells them apart: "invalid pool
// request: Pool overlaps with other one on this address space", the bridge
// driver's "networks have overlapping IPv4", and a gateway "Address already
// in use".
func isOverlap(err error) bool {
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "overlap") || IsAddrInUse(err)
}

// IsAddrInUse matches a gateway or pinned address another container holds.
// Docker sends it as a plain 400, so only the text tells it apart.
func IsAddrInUse(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "address already in use")
}

// RemoveNetwork removes a network; a missing one is fine. Docker refuses while
// any container is still attached.
func (d *Client) RemoveNetwork(ctx context.Context, name string) error {
	err := d.cli.NetworkRemove(ctx, name)
	if cerrdefs.IsNotFound(err) {
		return nil
	}
	return err
}

// ListNetworks returns the names of networks carrying all of labels.
func (d *Client) ListNetworks(ctx context.Context, labels map[string]string) ([]string, error) {
	if err := d.negotiate(ctx); err != nil {
		return nil, err
	}
	nets, err := d.cli.NetworkList(ctx, network.ListOptions{Filters: labelFilter(labels)})
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(nets))
	for _, n := range nets {
		out = append(out, n.Name)
	}
	return out, nil
}

// Gateways returns the gateway IPs of the networks carrying all of labels.
func (d *Client) Gateways(ctx context.Context, labels map[string]string) ([]string, error) {
	if err := d.negotiate(ctx); err != nil {
		return nil, err
	}
	nets, err := d.cli.NetworkList(ctx, network.ListOptions{Filters: labelFilter(labels)})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range nets {
		for _, c := range n.IPAM.Config {
			if c.Gateway != "" {
				out = append(out, c.Gateway)
			}
		}
	}
	return out, nil
}

// Connect joins a container to a network with optional DNS aliases and, when
// ipv4 is set, that address (the endpoint's IPAMConfig, as a created
// container's pinned address is). Already-connected is not an error: treating it as one made a reattach
// abandon the rest of its networks halfway through.
func (d *Client) Connect(ctx context.Context, netName, containerID string, aliases []string, ipv4 string) error {
	var cfg *network.EndpointSettings
	if len(aliases) > 0 || ipv4 != "" {
		cfg = &network.EndpointSettings{Aliases: aliases}
		if ipv4 != "" {
			cfg.IPAMConfig = &network.EndpointIPAMConfig{IPv4Address: ipv4}
		}
	}
	err := d.cli.NetworkConnect(ctx, netName, containerID, cfg)
	if err != nil && (strings.Contains(err.Error(), "already exists") ||
		strings.Contains(err.Error(), "already attached")) {
		return nil
	}
	return wrap(err)
}

// Disconnect forces a running container off a network; not being on it is fine.
func (d *Client) Disconnect(ctx context.Context, netName, containerID string) error {
	err := d.cli.NetworkDisconnect(ctx, netName, containerID, true)
	if err != nil && (cerrdefs.IsNotFound(err) || strings.Contains(err.Error(), "is not connected")) {
		return nil
	}
	return wrap(err)
}

// NetworkMembers lists the container ids on a network. A missing network is
// empty. Ids that do not inspect (docker lists the network's own
// "<net>-endpoint" sandbox among them) are skipped.
func (d *Client) NetworkMembers(ctx context.Context, name string) ([]string, error) {
	n, err := d.cli.NetworkInspect(ctx, name, network.InspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	for id := range n.Containers {
		if _, err := d.cli.ContainerInspect(ctx, id); err == nil {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// MemberAddr returns a container's IP on one network plus the network's
// subnet. Not being on the network is not an error: ip is "".
func (d *Client) MemberAddr(ctx context.Context, netName, containerID string) (ip, cidr string, err error) {
	n, err := d.cli.NetworkInspect(ctx, netName, network.InspectOptions{})
	if err != nil {
		return "", "", wrap(err)
	}
	if len(n.IPAM.Config) > 0 {
		cidr = n.IPAM.Config[0].Subnet
	}
	for id, ep := range n.Containers {
		if id == containerID || strings.HasPrefix(id, containerID) {
			// docker suffixes the NETWORK's prefix; IPAM stays the authority.
			ip, _, _ = strings.Cut(ep.IPv4Address, "/")
		}
	}
	return ip, cidr, nil
}
