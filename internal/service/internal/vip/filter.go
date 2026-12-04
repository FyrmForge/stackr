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
// "lan:" prefix is optional). Close, set only for a tile with no internet, is
// every IPv4 address its containers hold on any network: each one is dropped
// in FwdOwnChain after the lan grants, whatever network it sends from.
type Entry struct {
	Replicas []string
	Lan      []string
	Close    []string
}

// checkClose refuses what is not an IPv4 address: it reaches the script as text.
func checkClose(addrs []string) error {
	for _, ip := range addrs {
		if a, err := netip.ParseAddr(ip); err != nil || !a.Is4() {
			return fmt.Errorf("vip: %q is not an IPv4 address", ip)
		}
	}
	return nil
}

// Base is what the filter rules need beyond the VIPs. The zero value (no
// Range) renders no filter table at all.
type Base struct {
	Range     netip.Prefix   // the cluster pool every stackr network comes from (the supernet); zero = no filter table
	Own       []netip.Prefix // this node's stackr networks (env, shared, ingress): the containers the filter is about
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

	// Ports limit who may reach a published port of this node: one rule per
	// (protocol, host port). A port with no rule is open to anyone.
	Ports []PortRule

	early map[string]Entry // set by Table: replica IP -> its lan lines and addresses to close, before it is routed
}

// ConnNet is one connector network: its subnet and the gateway address the
// node's connector API listens on.
type ConnNet struct {
	Subnet  netip.Prefix
	Gateway netip.Addr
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
	for _, c := range b.Connectors {
		if !c.Subnet.Addr().Is4() || !c.Gateway.Is4() || !c.Subnet.Contains(c.Gateway) {
			return fmt.Errorf("vip: connector network %s with gateway %s is not usable", c.Subnet, c.Gateway)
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

// clusterNets are the prefixes kept out of every grant: the supernet and the
// transit net. None when the base carries no cluster.
func (b Base) clusterNets() []string {
	if !b.Cluster.IsValid() {
		return nil
	}
	return []string{b.Cluster.Masked().String(), mesh.Transit.String()}
}

// lanRules are the match specs of every replica's lan grants, shared by
// STACKR-FWD and STACKR-IN.
// want picks the entries: a tile with no internet has its lines in the block
// that precedes its drops, the rest after the front proxy.
func lanRules(next, early map[string]Entry, want func(Entry) bool) []string {
	var out []string
	// A replica still at its health gate has no VIP entry yet.
	next = merged(next, early)
	for _, v := range slices.Sorted(maps.Keys(next)) {
		e := next[v]
		if !want(e) {
			continue
		}
		for _, rep := range e.Replicas {
			for _, line := range e.Lan {
				l, _ := parseLan(line)
				if l.port == 0 {
					out = append(out, fmt.Sprintf("-s %s/32 -d %s -j RETURN", rep, l.dst))
					continue
				}
				for _, proto := range []string{"tcp", "udp"} {
					out = append(out, fmt.Sprintf("-s %s/32 -d %s -p %s --dport %d -j RETURN", rep, l.dst, proto, l.port))
				}
			}
		}
	}
	return out
}

// noneDrops are the addresses of every tile with no internet, sorted: the
// ones inside an own network (drops in FwdOwnChain) and the rest (STACKR-FWD,
// before the own jumps, so an address no jump covers still fails closed).
func noneDrops(next, early map[string]Entry, own []netip.Prefix) (inOwn, outside []string) {
	seen := map[string]bool{}
	for _, e := range merged(next, early) {
		for _, a := range e.Close {
			if seen[a] {
				continue
			}
			seen[a] = true
			ad, _ := netip.ParseAddr(a)
			if slices.ContainsFunc(own, func(p netip.Prefix) bool { return p.Contains(ad) }) {
				inOwn = append(inOwn, a)
			} else {
				outside = append(outside, a)
			}
		}
	}
	slices.Sort(inOwn)
	slices.Sort(outside)
	return inOwn, outside
}

// renderFilter is the *filter section: both chains are declared (so
// flushed) and rewritten whole. Addresses are already checked.
func renderFilter(next map[string]Entry, b Base) string {
	var w strings.Builder
	w.WriteString("*filter\n:" + FwdChain + " - [0:0]\n:" + InChain + " - [0:0]\n:" + XNChain + " - [0:0]\n")
	w.WriteString(":" + FwdOwnChain + " - [0:0]\n:" + InOwnChain + " - [0:0]\n")
	w.WriteString(":" + PubChain + " - [0:0]\n") // always declared: restore --noflush leaves a chain it does not name, so the last port rule would stay
	own := make([]string, len(b.Own))
	for i, o := range b.Own {
		own[i] = o.Masked().String()
	}
	f := func(format string, a ...any) { fmt.Fprintf(&w, "-A "+FwdChain+" "+format+"\n", a...) }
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
	// A tile with no internet whose address no own jump covers: dropped here.
	_, outside := noneDrops(next, b.early, b.Own)
	for _, a := range outside {
		f("-s %s/32 -j DROP", a)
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
	for _, r := range b.Resolvers {
		d, _ := target(r)
		f("-d %s -p udp --dport 53 -j RETURN", d)
		f("-d %s -p tcp --dport 53 -j RETURN", d)
	}
	if b.ProxyIP != "" {
		f("-d %s -p tcp -m multiport --dports 80,443 -j ACCEPT", b.ProxyIP+"/32")
	}
	// A tile with no internet: its lan grants, then every address it has is
	// dropped. Before the front proxy, whose ranges would let it out on 80/443.
	noneLan := lanRules(next, b.early, func(e Entry) bool { return len(e.Close) > 0 })
	for _, r := range noneLan {
		f("%s", r)
	}
	inOwn, _ := noneDrops(next, b.early, b.Own)
	for _, a := range inOwn {
		f("-s %s/32 -j DROP", a)
	}
	for _, fr := range b.Front {
		d, _ := target(fr)
		f("-d %s -p tcp -m multiport --dports 80,443 -j RETURN", d)
	}
	lans := lanRules(next, b.early, func(e Entry) bool { return len(e.Close) == 0 })
	for _, r := range lans {
		f("%s", r)
	}
	for _, p := range private {
		f("-d %s -j DROP", p)
	}

	in := func(format string, a ...any) { fmt.Fprintf(&w, "-A "+InChain+" "+format+"\n", a...) }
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
	for _, r := range append(noneLan, lans...) { // a lan grant to the server's own address opens INPUT too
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
