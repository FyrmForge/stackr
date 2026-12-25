package vip

import (
	"cmp"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/FyrmForge/stackr/internal/mesh"
)

// Filter chains: FWD sees what a stackr container sends through the host,
// IN what it sends to the host itself. FWD is jumped to from DOCKER-USER
// (Docker keeps that chain across restarts, FORWARD it rewrites), IN from
// INPUT, each at position 1.
const (
	FwdChain = "STACKR-FWD"
	InChain  = "STACKR-IN"
	// XNChain is jumped to from inside FwdChain, after the local range's own
	// returns and before the supernet drops: where cross-node accepts go
	// (step 5). Empty, it falls through. It is not a second jump from
	// DOCKER-USER: FwdChain keeps the only rule-1 claim there.
	XNChain = "STACKR-XN"
	// FwdOwnChain and InOwnChain hold the rules for traffic from this node's
	// own networks (Base.Own), jumped to once per network: a node's
	// networks are many /24s of the cluster pool, no longer one range.
	FwdOwnChain = "STACKR-FWD-OWN"
	InOwnChain  = "STACKR-IN-OWN"
	// RawChain hangs off raw PREROUTING and NATChain off nat POSTROUTING,
	// each at rule 1. Empty for now: the mesh (step 3) fills them (the mesh
	// accept for the supernet, the no-SNAT accept into the mesh interface).
	RawChain = "STACKR-RAW"
	// PubChain is jumped to from FwdChain for connections DNAT'd from outside
	// the pool (published ports), and holds the port source rules. It falls
	// through, so a port with no rule stays open.
	PubChain = "STACKR-PUB"
	NATChain = "STACKR-NAT"
	// ConnectorPublicChain is the IPv4 forwarding policy for public-enabled
	// lifecycle stages. It never enters ordinary tile LAN or DNS exceptions.
	ConnectorPublicChain = "STACKR-CONN-PUBLIC"
)

// Ports the mesh interface accepts on the host: the exit links, one UDP port
// per (client, exit) pair, and the worker API.
const (
	ExitPortLo    = 52000
	ExitPortHi    = 52255
	WorkerAPIPort = 7443
)

// Entry is one VIP's state: the live replica IPs and the lan grants of its
// tile (a grant line, "lan:192.168.1.0/24", "lan:192.168.1.10:8123"; the
// "lan:" prefix is optional).
type Entry struct {
	Replicas []string
	Lan      []string
}

// Base is what the filter rules need beyond the VIPs. The zero value (no
// Range) renders no filter table at all.
type Base struct {
	Range     netip.Prefix   // the cluster pool every stackr network comes from (the supernet); zero = no filter table
	Own       []netip.Prefix // this node's stackr networks (env, shared, ingress): the containers the filter is about
	Closed    []netip.Prefix // the closed ranges (docker.ClosedRange) of this node's layout 2 networks: dropped from unless the destination is stackr's own
	Cluster   netip.Prefix   // the cluster supernet; with the transit net it is kept out of every grant. Zero = no cluster drops
	Resolvers []string       // DNS servers a container may reach on :53
	ProxyIP   string         // Caddy on docker0; "" = unknown, the hairpin rule is left out
	HostProxy bool           // Caddy on the host network (an ingress worker): containers may reach the host on 80/443
	Front     []string       // IPs or CIDRs of the front proxy, reachable on 80/443
	PanelBind string         // the panel's listen address; "" = not locked
	PanelPort int            // the panel's real listen port
	// WGIface is the mesh interface; set, STACKR-IN lets only the exit links
	// (UDP ExitPortLo-ExitPortHi) and the worker API (WorkerAPIPort, from
	// WGController alone when set) in from it and drops the rest.
	WGIface      string
	WGController netip.Addr
	// WGPanelPort, set on the controller, is the panel's tcp port a worker
	// reaches over the mesh: its node cert renews on the mesh listener there.
	WGPanelPort int

	// Flows are the cross-node connections this node accepts (or, Out, sends):
	// ingress from another node's Caddy, link consumers. Each one is a single
	// accept in STACKR-XN on the pre-NAT VIP and port.
	Flows []Flow

	// Connectors are the installed connectors' networks on this node, each
	// with the address of its bridge, and ConnectorPort the one port the
	// node's connector API listens on there. A source in a network's subnet
	// may reach its own gateway on that port, no other source may.
	Connectors    []ConnNet
	ConnectorPort int
	ConnectorLANs []netip.Prefix // node addresses and non-default routes, including publicly addressed LANs

	// Private are the private listeners on this node: the one address and
	// port the connector's network may reach on the proxy, and nothing else
	// of the proxy there.
	Private []PrivateListener

	// Ports limit who may reach a published port of this node: one rule per
	// (protocol, host port). A port with no rule is open to anyone.
	Ports []PortRule

	early map[string]Entry // set by Table: replica IP -> its lan lines and addresses to close, before it is routed
}

// PrivateListener is the proxy's private listener. Addr:Port is where it
// binds and Subnet the connector network it is on. Source is the one address
// that may reach it: the connector's container on that network (zero = not
// known yet, so nothing is let in). HostNet is a
// proxy on the host network (an ingress worker, Addr is the bridge's
// gateway); otherwise it is a container on the bridge (the controller, Addr
// is its address on it).
type PrivateListener struct {
	Subnet  netip.Prefix
	Addr    netip.Addr
	Source  netip.Addr
	Port    int
	HostNet bool
}

// ConnNet is one connector network: its subnet and the gateway address the
// node's connector API listens on.
type ConnNet struct {
	Subnet  netip.Prefix
	Gateway netip.Addr
	// StorageOnly limits a lifecycle bridge to the host's connector API.
	StorageOnly bool
	// PublicInternet enables IPv4 forwarding through ConnectorPublicChain.
	PublicInternet bool
}

// connNets are the connector networks sorted by subnet, none when the port is unset.
func (b Base) connNets() []ConnNet {
	if b.ConnectorPort == 0 {
		return nil
	}
	return slices.SortedFunc(slices.Values(b.Connectors), func(x, y ConnNet) int { return x.Subnet.Addr().Compare(y.Subnet.Addr()) })
}

// PortRule is the source list of one published host port. Closed drops every
// source (a list that does not resolve); otherwise Sources are the IPv4
// ranges let through, all others are dropped.
type PortRule struct {
	Proto   string // tcp or udp
	Port    int
	Sources []netip.Prefix
	Closed  bool
}

// Flow is one cross-node connection: Src (a node's transit /32 or an env's
// range) to a VIP and tcp port. Out marks the sending side (a local consumer
// to a remote VIP), which only needs to pass the supernet drop.
type Flow struct {
	Src  netip.Prefix
	VIP  netip.Addr
	Port int
	Out  bool
}

// meshOn is a node in a cluster: the mesh interface and the supernet known.
func (b Base) meshOn() bool { return b.WGIface != "" && b.Cluster.IsValid() && b.Range.IsValid() }

// private are the ranges a tile cannot start connections to unless granted.
var private = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16", "100.64.0.0/10"}

var connectorNonPublic = []string{
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
	"172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16",
	"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/3",
}

// lanSpec is a parsed lan grant.
type lanSpec struct {
	dst  netip.Prefix
	port int // 0 = any
}

// parseLan reads ip | cidr, each with an optional :port.
func parseLan(line string) (lanSpec, error) {
	s := strings.TrimPrefix(strings.TrimSpace(line), "lan:")
	var l lanSpec
	if i := strings.LastIndexByte(s, ':'); i >= 0 {
		p, err := strconv.Atoi(s[i+1:])
		if err != nil || p < 1 || p > 65535 {
			return l, fmt.Errorf("vip: lan %q has a bad port", line)
		}
		l.port, s = p, s[:i]
	}
	if p, err := netip.ParsePrefix(s); err == nil && p.Addr().Is4() {
		l.dst = p.Masked()
		return l, nil
	}
	if a, err := netip.ParseAddr(s); err == nil && a.Is4() {
		l.dst = netip.PrefixFrom(a, 32)
		return l, nil
	}
	return l, fmt.Errorf("vip: lan %q is not an IPv4 address or CIDR", line)
}

// target is an IPv4 address or CIDR, as the script prints it.
func target(s string) (string, error) {
	if p, err := netip.ParsePrefix(s); err == nil && p.Addr().Is4() {
		return p.Masked().String(), nil
	}
	if a, err := netip.ParseAddr(s); err == nil && a.Is4() {
		return a.String() + "/32", nil
	}
	return "", fmt.Errorf("vip: %q is not an IPv4 address or CIDR", s)
}

// check validates everything that reaches the filter script as text.
func (b Base) check() error {
	if !b.Range.IsValid() {
		return nil
	}
	if !b.Range.Addr().Is4() {
		return fmt.Errorf("vip: range %s is not IPv4", b.Range)
	}
	for _, o := range b.Own {
		if !o.Addr().Is4() {
			return fmt.Errorf("vip: network %s is not IPv4", o)
		}
	}
	if b.ConnectorPort < 0 || b.ConnectorPort > 65535 {
		return fmt.Errorf("vip: connector port %d out of range", b.ConnectorPort)
	}
	for _, p := range b.Private {
		if !p.Subnet.Addr().Is4() || !p.Addr.Is4() || !p.Subnet.Contains(p.Addr) || p.Port < 1 || p.Port > 65535 ||
			(p.Source.IsValid() && (!p.Source.Is4() || !p.Subnet.Contains(p.Source) || p.Source == p.Addr)) {
			return fmt.Errorf("vip: private listener %s:%d on %s is not usable", p.Addr, p.Port, p.Subnet)
		}
	}
	for _, c := range b.Connectors {
		if !c.Subnet.Addr().Is4() || !c.Gateway.Is4() || !c.Subnet.Contains(c.Gateway) {
			return fmt.Errorf("vip: connector network %s with gateway %s is not usable", c.Subnet, c.Gateway)
		}
		if c.StorageOnly && c.PublicInternet {
			return fmt.Errorf("vip: connector network %s has conflicting modes", c.Subnet)
		}
		if (c.StorageOnly || c.PublicInternet) && b.ConnectorPort == 0 {
			return fmt.Errorf("vip: connector network %s has no API port", c.Subnet)
		}
	}
	for _, p := range b.ConnectorLANs {
		if !p.Addr().Is4() || p.Bits() == 0 {
			return fmt.Errorf("vip: connector LAN %s must name a non-default IPv4 route", p)
		}
	}
	if b.Cluster.IsValid() && !b.Cluster.Addr().Is4() {
		return fmt.Errorf("vip: cluster range %s is not IPv4", b.Cluster)
	}
	for _, r := range b.Resolvers {
		if _, err := target(r); err != nil {
			return err
		}
	}
	for _, r := range b.Ports {
		if (r.Proto != "tcp" && r.Proto != "udp") || r.Port < 1 || r.Port > 65535 {
			return fmt.Errorf("vip: port rule %s/%d is not a tcp or udp port", r.Proto, r.Port)
		}
		for _, p := range r.Sources {
			if !p.Addr().Is4() {
				return fmt.Errorf("vip: port source %s is not IPv4", p)
			}
		}
	}
	for _, f := range b.Front {
		if _, err := target(f); err != nil {
			return err
		}
	}
	if b.WGIface != "" && (len(b.WGIface) > 15 || strings.ContainsAny(b.WGIface, " \t\n/")) {
		return fmt.Errorf("vip: %q is not an interface name", b.WGIface)
	}
	if b.WGController.IsValid() && !b.WGController.Is4() {
		return fmt.Errorf("vip: %s is not an IPv4 address", b.WGController)
	}
	if b.WGPanelPort < 0 || b.WGPanelPort > 65535 {
		return fmt.Errorf("vip: panel port %d out of range", b.WGPanelPort)
	}
	for _, c := range b.Closed {
		if !c.Addr().Is4() {
			return fmt.Errorf("vip: closed range %s is not IPv4", c)
		}
	}
	for _, a := range []string{b.ProxyIP, b.PanelBind} {
		if a == "" {
			continue
		}
		if p, err := netip.ParseAddr(a); err != nil || !p.Is4() {
			return fmt.Errorf("vip: %q is not an IPv4 address", a)
		}
	}
	if b.PanelPort < 0 || b.PanelPort > 65535 {
		return fmt.Errorf("vip: panel port %d out of range", b.PanelPort)
	}
	return nil
}

// privateBridged and privateHost are the private listeners by variant,
// sorted by subnet.
func (b Base) privateBridged() []PrivateListener { return b.privateOf(false) }
func (b Base) privateHost() []PrivateListener    { return b.privateOf(true) }

func (b Base) privateOf(host bool) []PrivateListener {
	var out []PrivateListener
	for _, p := range b.Private {
		if p.HostNet == host {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(x, y PrivateListener) int { return x.Subnet.Addr().Compare(y.Subnet.Addr()) })
	return out
}

// clusterNets are the prefixes kept out of every grant: the supernet and the
// transit net. None when the base carries no cluster.
func (b Base) clusterNets() []string {
	if !b.Cluster.IsValid() {
		return nil
	}
	return []string{b.Cluster.Masked().String(), mesh.Transit.String()}
}

// grant is one lan grant of a replica: its address, the range it may reach
// and the port (0 = any).
type grant struct {
	rep  string
	dst  netip.Prefix
	port int
}

// grants are the lan grants of every replica, in the order their rules render.
// A replica still at its health gate has no VIP entry yet, hence early.
func grants(next, early map[string]Entry) []grant {
	var out []grant
	next = merged(next, early)
	for _, v := range slices.Sorted(maps.Keys(next)) {
		e := next[v]
		for _, rep := range e.Replicas {
			for _, line := range e.Lan {
				l, _ := parseLan(line)
				out = append(out, grant{rep, l.dst, l.port})
			}
		}
	}
	return out
}

// lanRules are the match specs of every replica's lan grants, shared by
// STACKR-FWD and STACKR-IN.
// want picks the entries: a tile with no internet has its lines in the block
// that precedes its drops, the rest after the front proxy.
func lanRules(next, early map[string]Entry) []string {
	var out []string
	for _, g := range grants(next, early) {
		if g.port == 0 {
			out = append(out, fmt.Sprintf("-s %s/32 -d %s -j RETURN", g.rep, g.dst))
			continue
		}
		for _, proto := range []string{"tcp", "udp"} {
			out = append(out, fmt.Sprintf("-s %s/32 -d %s -p %s --dport %d -j RETURN", g.rep, g.dst, proto, g.port))
		}
	}
	return out
}

// renderFilter is the *filter section: both chains are declared (so
// flushed) and rewritten whole. Addresses are already checked.
func renderFilter(next map[string]Entry, b Base) string {
	var w strings.Builder
	w.WriteString("*filter\n:" + FwdChain + " - [0:0]\n:" + InChain + " - [0:0]\n:" + XNChain + " - [0:0]\n")
	w.WriteString(":" + FwdOwnChain + " - [0:0]\n:" + InOwnChain + " - [0:0]\n")
	w.WriteString(":" + PubChain + " - [0:0]\n") // always declared: restore --noflush leaves a chain it does not name, so the last port rule would stay
	w.WriteString(":" + ConnectorPublicChain + " - [0:0]\n")
	own := make([]string, len(b.Own))
	for i, o := range b.Own {
		own[i] = o.Masked().String()
	}
	f := func(format string, a ...any) { fmt.Fprintf(&w, "-A "+FwdChain+" "+format+"\n", a...) }
	// The proxy's address on a connector bridge: its listener port from the
	// connector's own address, nothing else, from nobody else. Above every
	// own-network rule, so a connection never reaches Docker's accept, and
	// the proxy's own 80 and 443 stay closed on that address. Traffic inside
	// one bridge only passes here when br_netfilter is on; the proxy's public
	// listeners abort the connector's block themselves for the case it is not.
	for _, p := range b.privateBridged() {
		if p.Source.IsValid() {
			f("-i br-+ -s %s/32 -d %s/32 -p tcp --dport %d -j ACCEPT", p.Source, p.Addr, p.Port)
			// The proxy shares the connector subnet. Its established TCP
			// replies must pass before the connector's public-only egress rules.
			f("-i br-+ -o br-+ -s %s/32 -d %s/32 -p tcp --sport %d -m conntrack --ctstate ESTABLISHED --ctdir REPLY -j ACCEPT", p.Addr, p.Source, p.Port)
		}
		f("-d %s/32 -j DROP", p.Addr)
	}
	connectors := b.connNets()
	public := false
	for _, c := range connectors {
		if c.StorageOnly {
			f("-s %s -j DROP", c.Subnet.Masked())
			f("-d %s -j DROP", c.Subnet.Masked())
		} else if c.PublicInternet {
			public = true
			// Goto returns to the caller of FwdChain, so permitted public
			// traffic still faces Docker and the host's remaining rules.
			f("-s %s -g %s", c.Subnet.Masked(), ConnectorPublicChain)
			f("-d %s -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN", c.Subnet.Masked())
			f("-d %s -j DROP", c.Subnet.Masked())
		}
	}
	if public {
		conn := func(format string, a ...any) { fmt.Fprintf(&w, "-A "+ConnectorPublicChain+" "+format+"\n", a...) }
		conn("-m conntrack --ctstate DNAT -j DROP")
		conn("-m addrtype ! --dst-type UNICAST -j DROP")
		if b.WGIface != "" {
			conn("-o %s -j DROP", b.WGIface)
		}
		for _, p := range connectorNonPublic {
			conn("-d %s -j DROP", p)
		}
		for _, p := range b.clusterNets() {
			conn("-d %s -j DROP", p)
		}
		for _, p := range slices.Concat(b.Own, b.ConnectorLANs) {
			conn("-d %s -j DROP", p.Masked())
		}
		conn("-j RETURN")
	}
	if b.meshOn() {
		// Mesh to mesh: this node is a hop for a pair without a tunnel of
		// its own. Only cluster addresses pass; the far node's own accepts
		// still decide what reaches its containers.
		for _, s := range b.clusterNets() {
			for _, d := range b.clusterNets() {
				f("-i %s -o %s -s %s -d %s -j ACCEPT", b.WGIface, b.WGIface, s, d)
			}
		}
	}
	f("-m conntrack ! --ctstate NEW -j RETURN")
	if len(b.Ports) > 0 {
		// A published port: a connection DNAT'd from outside the pool. A
		// tile's own internal traffic (its VIP, the proxy) was addressed in
		// the pool and never enters.
		f("-m conntrack --ctstate DNAT ! --ctorigdst %s -j %s", b.Range.Masked(), PubChain)
	}
	if b.meshOn() {
		// from the mesh, the per-flow accepts are the only way in: the raw
		// accept for the supernet skips Docker's per-container drop, so
		// whatever XN does not accept is dropped here
		f("-i %s -j %s", b.WGIface, XNChain)
		f("-i %s -j DROP", b.WGIface)
	}
	// A source outside this node's networks is not a container of this node;
	// what it may reach is the mesh's business (STACKR-XN, the mesh
	// interface), not ours. Its own containers go on in FwdOwnChain.
	for _, o := range own {
		f("-s %s -j %s", o, FwdOwnChain)
	}
	f("-j RETURN")
	f = func(format string, a ...any) { fmt.Fprintf(&w, "-A "+FwdOwnChain+" "+format+"\n", a...) }
	for _, o := range own {
		f("-d %s -j RETURN", o)
	}
	// The supernet and the transit net sit above every grant: a lan:10.0.0.0/8
	// must not open the other nodes' ranges or the WireGuard links. Cross-node
	// accepts (STACKR-XN) go first, so they are the only way in.
	clusterDrops := b.clusterNets()
	if len(clusterDrops) > 0 {
		f("-j %s", XNChain)
	}
	for _, c := range clusterDrops {
		f("-d %s -j DROP", c)
	}
	// LAN grants still apply to closed tiles. Every rule from here to the
	// closed drops is a RETURN, so their order among themselves is free; the
	// cluster drops above stay in front of all of them.
	lans := lanRules(next, b.early)
	for _, r := range lans {
		f("%s", r)
	}
	for _, c := range b.Closed {
		f("-s %s -j DROP", c.Masked())
	}
	for _, r := range b.Resolvers {
		d, _ := target(r)
		f("-d %s -p udp --dport 53 -j RETURN", d)
		f("-d %s -p tcp --dport 53 -j RETURN", d)
	}
	if b.ProxyIP != "" {
		f("-d %s -p tcp -m multiport --dports 80,443 -j ACCEPT", b.ProxyIP+"/32")
	}
	for _, fr := range b.Front {
		d, _ := target(fr)
		f("-d %s -p tcp -m multiport --dports 80,443 -j RETURN", d)
	}
	for _, p := range private {
		f("-d %s -j DROP", p)
	}

	in := func(format string, a ...any) { fmt.Fprintf(&w, "-A "+InChain+" "+format+"\n", a...) }
	// A host networked proxy's private listener sits on the bridge's gateway:
	// only that bridge's own sources reach the one port. Its 80 and 443 are
	// not for the connector either, whatever address it asks for.
	for _, p := range b.privateHost() {
		if p.Source.IsValid() {
			in("-i br-+ -s %s/32 -d %s/32 -p tcp --dport %d -j ACCEPT", p.Source, p.Addr, p.Port)
		}
		in("-d %s/32 -p tcp --dport %d -j DROP", p.Addr, p.Port)
		in("-s %s -p tcp -m multiport --dports 80,443 -j DROP", p.Subnet.Masked())
	}
	for _, c := range connectors {
		if c.StorageOnly || c.PublicInternet {
			in("-i br-+ -s %s -d %s/32 -p tcp --dport %d -j ACCEPT", c.Subnet.Masked(), c.Gateway, b.ConnectorPort)
			// The host initiates health and ordinary private listener calls.
			// Only their replies may use the host's ephemeral ports.
			in("-i br-+ -s %s -m conntrack --ctstate ESTABLISHED,RELATED --ctdir REPLY -j RETURN", c.Subnet.Masked())
			in("-s %s -j DROP", c.Subnet.Masked())
		}
	}
	in("-m conntrack ! --ctstate NEW -j RETURN")
	in("-i lo -j RETURN")
	if b.WGIface != "" {
		in("-i %s -p udp --dport %d:%d -j RETURN", b.WGIface, ExitPortLo, ExitPortHi)
		if b.WGController.IsValid() {
			in("-i %s -s %s/32 -p tcp --dport %d -j RETURN", b.WGIface, b.WGController, WorkerAPIPort)
		} else {
			in("-i %s -p tcp --dport %d -j RETURN", b.WGIface, WorkerAPIPort)
		}
		if b.WGPanelPort > 0 {
			in("-i %s -p tcp --dport %d -j RETURN", b.WGIface, b.WGPanelPort)
		}
		// Peers ping each other's transit address for link latency; replies
		// ride the conntrack RETURN above.
		in("-i %s -s %s -d %s -p icmp --icmp-type echo-request -j RETURN", b.WGIface, mesh.Transit.String(), mesh.Transit.String())
		in("-i %s -j DROP", b.WGIface)
	}
	// A connector network's gateway on the API port is for that network's
	// own sources, and only from its bridge: whatever else sends there (a
	// tile network, a lan grant, the mesh, a host interface) is dropped
	// before any own-network rule can let it through.
	for _, c := range b.connNets() {
		in("-d %s/32 -p tcp --dport %d ! -s %s -j DROP", c.Gateway, b.ConnectorPort, c.Subnet.Masked())
		in("-d %s/32 -p tcp --dport %d ! -i br-+ -j DROP", c.Gateway, b.ConnectorPort)
	}
	// From the node's own networks: the rules below, in InOwnChain.
	for _, o := range own {
		in("-s %s -j %s", o, InOwnChain)
	}
	in = func(format string, a ...any) { fmt.Fprintf(&w, "-A "+InOwnChain+" "+format+"\n", a...) }
	// A connector reaches its own gateway on the API port. First, above the
	// cluster drops that cover the gateway and the final drop to the host.
	// An ACCEPT, not a RETURN: a RETURN falls through to the host's own INPUT
	// rules, and a host whose policy drops (ufw, the NixOS firewall) would
	// then refuse the call. It is matched on the one source network, the
	// bridge interface, the one gateway address and the one port.
	for _, c := range b.connNets() {
		in("-i br-+ -s %s -d %s/32 -p tcp --dport %d -j ACCEPT", c.Subnet.Masked(), c.Gateway, b.ConnectorPort)
	}
	for _, c := range b.Closed {
		for _, r := range b.Resolvers {
			d, _ := target(r)
			in("-s %s -d %s -p udp --dport 53 -j DROP", c.Masked(), d)
			in("-s %s -d %s -p tcp --dport 53 -j DROP", c.Masked(), d)
		}
	}
	for _, r := range b.Resolvers {
		d, _ := target(r)
		in("-d %s -p udp --dport 53 -j RETURN", d)
		in("-d %s -p tcp --dport 53 -j RETURN", d)
	}
	// Same as in FWD: the host's own addresses on the WireGuard links, and
	// every other node's range, are not reachable by a lan grant.
	for _, c := range clusterDrops {
		in("-d %s -j DROP", c)
	}
	for _, r := range lans { // a lan grant to the server's own address opens INPUT too
		in("%s", r)
	}
	// After the lan returns: an admin-approved range that covers the panel
	// opens it. Always on, whatever Caddy's address is.
	if b.PanelBind != "" && b.PanelPort > 0 {
		in("-d %s/32 -p tcp --dport %d -j DROP", b.PanelBind, b.PanelPort)
	}
	if b.HostProxy {
		in("-p tcp -m multiport --dports 80,443 -j RETURN")
	}
	in("-j DROP")
	for _, fl := range b.Flows {
		if fl.Out {
			fmt.Fprintf(&w, "-A %s -s %s -d %s/32 -p tcp --dport %d -j ACCEPT\n", XNChain, fl.Src.Masked(), fl.VIP, fl.Port)
			continue
		}
		fmt.Fprintf(&w, "-A %s -i %s -s %s -p tcp -m conntrack --ctstate NEW --ctorigdst %s --ctorigdstport %d -j ACCEPT\n",
			XNChain, b.WGIface, fl.Src.Masked(), fl.VIP, fl.Port)
	}
	for _, r := range slices.SortedFunc(slices.Values(b.Ports), func(a, c PortRule) int {
		return cmp.Or(cmp.Compare(a.Port, c.Port), cmp.Compare(a.Proto, c.Proto))
	}) {
		m := fmt.Sprintf("-p %s -m conntrack --ctorigdstport %d", r.Proto, r.Port)
		if !r.Closed {
			for _, src := range r.Sources {
				fmt.Fprintf(&w, "-A %s %s -s %s -j RETURN\n", PubChain, m, src.Masked())
			}
		}
		fmt.Fprintf(&w, "-A %s %s -j DROP\n", PubChain, m)
	}
	w.WriteString("COMMIT\n")
	return w.String()
}

// merged is a and b under one map; keys of b that clash with a's get a
// suffix, only the rules rendered from them matter.
func merged(a, b map[string]Entry) map[string]Entry {
	out := maps.Clone(a)
	if out == nil {
		out = map[string]Entry{}
	}
	for k, v := range b {
		out["early-"+k] = v
	}
	return out
}
