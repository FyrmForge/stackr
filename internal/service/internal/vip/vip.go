// Package vip keeps the iptables DNAT rules that turn a virtual IP (a pause
// container's address) into its live replica IPs. IPs in, rules out: it knows
// nothing about tiles. The rules live in stackr-owned chains: STACKR-VIP in
// the nat table, STACKR-FWD and STACKR-IN in filter (filter.go), so nothing
// else's rules are touched.
package vip

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"os/exec"
	"slices"
	"strings"
	"sync"

	"github.com/FyrmForge/stackr/internal/worker"
)

// Chain is the one chain PREROUTING and OUTPUT jump to; each VIP gets its own
// sub-chain under it.
const Chain = "STACKR-VIP"

func vipChain(ip string) string { return "STKR-" + ip } // <= 20 chars, iptables allows 28

// Table is the full VIP → replicas map, applied as one atomic
// iptables-restore on every change.
type Table struct {
	mu   sync.Mutex
	vips map[string]Entry
	base Base
	// early are replicas at their health gate: their lan rules exist before
	// the VIP routes to them (Allow); apply drops one once a VIP lists it.
	// Replicas is the one address, Close the addresses of a none tile.
	early map[string]Entry
	// Restore applies a restore script, Exec runs an argv, Read runs one and
	// returns its output; tests swap all three.
	Restore func(ctx context.Context, script string) error
	Exec    func(ctx context.Context, argv ...string) error
	Read    func(ctx context.Context, argv ...string) (string, error)
	// Flush deletes the established flows a tightening leaves alive (nil =
	// none): the filter returns every non-NEW packet before the port and
	// internet drops. Cuts that fail stay pending and are retried by the next
	// apply.
	Flush func(ctx context.Context, cuts []worker.Cut) error
	cuts  []worker.Cut
	// built is set once a Rebuild or Merge has been applied. Until then Set,
	// Remove and Allow only record their state: a ruleset rendered from the
	// zero base would flush STACKR-FWD. The first Rebuild or Merge renders it.
	built bool
	// committed is set by apply once Restore succeeded and the state was
	// swapped: an error after that (a hook, the flush) leaves the rules in place.
	committed bool
	// Save, when set, gets the full rule script after every applied change
	// (nil = none): the controller keeps it for the boot unit. A failure is
	// only logged: the rules are in place.
	Save func(full string) error
}

func New() *Table {
	return &Table{vips: map[string]Entry{}, Restore: restore, Exec: run, Read: read}
}

// Set rewrites the rules for one VIP; lan are the tile's lan grant lines,
// closed every IPv4 address of its containers when the tile has no internet.
func (t *Table) Set(ctx context.Context, vip string, replicas, lan, closed []string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	next := clone(t.vips)
	next[vip] = Entry{Replicas: slices.Clone(replicas), Lan: slices.Clone(lan), Close: slices.Clone(closed)}
	if !t.built {
		t.vips = next
		return nil
	}
	return t.apply(ctx, next, t.base)
}

// AllowTCP opens (on) or closes the host to tcp ports lo..hi from src, safe
// to repeat: the live move's rsync helper on the target admits the source
// node, and only while the move runs. The helper publishes its ports, so
// Docker DNATs them and the packets are forwarded: one rule in INPUT (a
// host-local listener) and one in DOCKER-USER (FORWARD without it) matching
// the original destination port.
func (t *Table) AllowTCP(ctx context.Context, src string, lo, hi int, on bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	ports := fmt.Sprintf("%d:%d", lo, hi)
	fwd := "FORWARD"
	if t.Exec(ctx, "iptables", "-S", "DOCKER-USER") == nil {
		fwd = "DOCKER-USER"
	}
	rules := [][]string{
		{"INPUT", "-s", src, "-p", "tcp", "--dport", ports, "-m", "comment", "--comment", "stackr-move", "-j", "ACCEPT"},
		{fwd, "-s", src, "-p", "tcp", "-m", "conntrack", "--ctorigdstport", ports,
			"-m", "comment", "--comment", "stackr-move", "-j", "ACCEPT"},
	}
	ipt := func(op string, rest ...string) []string { return append([]string{"iptables", op}, rest...) }
	for _, rule := range rules {
		if !on {
			for t.Exec(ctx, ipt("-D", rule...)...) == nil {
			}
			continue
		}
		if t.Exec(ctx, ipt("-C", rule...)...) == nil {
			continue
		}
		if err := t.Exec(ctx, ipt("-I", append([]string{rule[0], "1"}, rule[1:]...)...)...); err != nil {
			return err
		}
	}
	return nil
}

// Full is the script that rebuilds every rule from nothing: what a node
// replays after a reboot. Not the delta Rebuild and Set send.
func (t *Table) Full() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	b := t.base
	b.early = t.early
	return withFwdCleared(Render(nil, t.vips, b), b)
}

// withFwdCleared adds, to a script that renders no filter table (no Range),
// the declaration that flushes STACKR-FWD: a boot fallback (stackr-install
// firewall-boot) must never outlive a running stackr. Declaring creates the
// chain when it is missing, which is harmless.
func withFwdCleared(script string, b Base) string {
	if b.Range.IsValid() {
		return script
	}
	return script + "*filter\n:" + FwdChain + " - [0:0]\nCOMMIT\n"
}

// Allow opens a tile's lan grants to one replica address before the VIP
// routes to it, so an app that needs the LAN at start passes its health gate.
// No lan and nothing to close clears it. closed are the container's addresses
// when its tile has no internet. Route's Set takes over once the replica is
// routed.
func (t *Table) Allow(ctx context.Context, ip string, lan, closed []string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if a, err := netip.ParseAddr(ip); err != nil || !a.Is4() {
		return fmt.Errorf("vip: %q is not an IPv4 address", ip)
	}
	old, had := t.early[ip]
	if len(lan) == 0 && len(closed) == 0 && !had {
		return nil
	}
	if t.early == nil {
		t.early = map[string]Entry{}
	}
	if len(lan) == 0 && len(closed) == 0 {
		delete(t.early, ip)
	} else {
		t.early[ip] = Entry{Replicas: []string{ip}, Lan: slices.Clone(lan), Close: slices.Clone(closed)}
	}
	if !t.built { // declared; the first Rebuild or Merge renders it
		return nil
	}
	err := t.apply(ctx, clone(t.vips), t.base)
	if err != nil && !t.committed {
		// Only a Restore that failed puts the old entry back: after it, the
		// rules are in place and memory must match them.
		if had {
			t.early[ip] = old
		} else {
			delete(t.early, ip)
		}
	}
	return err
}

// Built reports whether a Rebuild or Merge has been applied.
func (t *Table) Built() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.built
}

// EarlyKeys lists the addresses holding an early entry (Allow's keys).
func (t *Table) EarlyKeys() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Sorted(maps.Keys(t.early))
}

// Legacy reports a host whose iptables lacks DOCKER-USER while Docker runs:
// the legacy backend. The drops still hold; the hairpin ACCEPT cannot skip
// Docker's isolation chains there.
func (t *Table) Legacy(ctx context.Context) bool {
	return t.Exec(ctx, "iptables", "-S", "DOCKER-USER") != nil
}

// Remove drops one VIP's rules.
func (t *Table) Remove(ctx context.Context, vip string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	next := clone(t.vips)
	delete(next, vip)
	if !t.built {
		t.vips = next
		return nil
	}
	return t.apply(ctx, next, t.base)
}

// Rebuild replaces every rule with all and the filter inputs with b, in one
// apply (stackrd calls it on start).
func (t *Table) Rebuild(ctx context.Context, all map[string]Entry, b Base) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.apply(ctx, clone(all), b)
}

// Merge rewrites the rules of every VIP in all and keeps the rest as they
// are, with b as the filter inputs: a rebuild that could not read every tile
// must not drop the ones it could not read. drop names the VIPs that are
// known to be gone (a deleted tile, a tile with no replicas): they go even
// though the rebuild is partial.
func (t *Table) Merge(ctx context.Context, all map[string]Entry, drop []string, b Base) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	next := clone(t.vips)
	for _, v := range drop {
		delete(next, v)
	}
	maps.Copy(next, clone(all))
	return t.apply(ctx, next, b)
}

func (t *Table) apply(ctx context.Context, next map[string]Entry, base Base) (err error) {
	t.committed = false
	// The script is text: an address that is not one must never reach it.
	for v, e := range next {
		for _, ip := range append([]string{v}, e.Replicas...) {
			if a, err := netip.ParseAddr(ip); err != nil || !a.Is4() {
				return fmt.Errorf("vip: %q is not an IPv4 address", ip)
			}
		}
		for _, l := range e.Lan {
			if _, err := parseLan(l); err != nil {
				return err
			}
		}
		if err := checkClose(e.Close); err != nil {
			return err
		}
	}
	// A VIP that routes an address takes its early entry over, unless the
	// entry closes it and the VIP does not: a stale VIP (a removed replica's
	// address) must not swallow a new container's DROP.
	early := maps.Clone(t.early)
	if early == nil {
		early = map[string]Entry{}
	}
	for _, e := range next {
		for _, ip := range e.Replicas {
			if ee, ok := early[ip]; ok && (len(ee.Close) == 0 || slices.Contains(e.Close, ip)) {
				delete(early, ip)
			}
		}
	}
	for _, e := range early {
		for _, line := range e.Lan {
			if _, err := parseLan(line); err != nil {
				return err
			}
		}
		if err := checkClose(e.Close); err != nil {
			return err
		}
	}
	if err := base.check(); err != nil {
		return err
	}
	withEarly := base
	withEarly.early = early
	if err := t.Restore(ctx, withFwdCleared(Render(t.vips, next, withEarly), withEarly)); err != nil {
		return err
	}
	t.cuts = append(t.cuts, tightened(t.vips, t.early, t.base, next, early, base)...)
	t.vips, t.base, t.early = next, base, early
	t.built, t.committed = true, true
	if t.Save != nil {
		wb := base
		wb.early = early
		if err := t.Save(withFwdCleared(Render(nil, next, wb), wb)); err != nil {
			slog.Warn("vip: boot rules not saved", "err", err)
		}
	}
	// Rules are in place whatever happens next; the flush reports its own failure.
	defer func() {
		if ferr := t.flush(ctx); err == nil {
			err = ferr
		}
	}()
	for _, hook := range []string{"PREROUTING", "OUTPUT"} {
		// -C fails when the jump is missing; only then insert it.
		if t.Exec(ctx, "iptables", "-t", "nat", "-C", hook, "-j", Chain) != nil {
			if err := t.Exec(ctx, "iptables", "-t", "nat", "-I", hook, "-j", Chain); err != nil {
				return err
			}
		}
	}
	if !base.Range.IsValid() {
		return nil
	}
	// FWD hangs off DOCKER-USER, which Docker leaves alone on a restart; a
	// host without it falls back to FORWARD.
	fwd := "FORWARD"
	if t.Exec(ctx, "iptables", "-S", "DOCKER-USER") == nil {
		fwd = "DOCKER-USER"
		// Delete until -D fails: the jump an older build left in FORWARD goes.
		for t.Exec(ctx, "iptables", "-D", "FORWARD", "-j", FwdChain) == nil {
		}
	}
	// Docker 28+ drops traffic to containers in raw PREROUTING, so the raw
	// and nat chains sit at rule 1 too, ahead of Docker's own.
	for _, h := range []hook{
		{"raw", "PREROUTING", RawChain},
		{"nat", "POSTROUTING", NATChain},
		{"", fwd, FwdChain},
		{"", "INPUT", InChain},
	} {
		if err := t.first(ctx, h); err != nil {
			return err
		}
	}
	return nil
}

// hook is one jump of ours: chain in the table's hook chain ("" = filter).
type hook struct{ table, name, chain string }

// first makes h's jump rule 1 of its hook, once. Docker puts its own jumps on
// top at every daemon start: ours must be rule 1, so anything else is removed
// and re-inserted there.
func (t *Table) first(ctx context.Context, h hook) error {
	var tbl []string
	if h.table != "" {
		tbl = []string{"-t", h.table}
	}
	ipt := func(args ...string) []string { return append(append([]string{"iptables"}, tbl...), args...) }
	out, err := t.Read(ctx, ipt("-S", h.name, "1")...)
	if err == nil && strings.TrimSpace(out) == "-A "+h.name+" -j "+h.chain {
		return nil
	}
	// Delete until -D fails: a duplicate jump must not survive.
	for t.Exec(ctx, ipt("-D", h.name, "-j", h.chain)...) == nil {
	}
	return t.Exec(ctx, ipt("-I", h.name, "1", "-j", h.chain)...)
}

// Render is the iptables-restore --noflush script taking the rules from prev
// to next. Declaring a chain flushes it, so Chain and every VIP chain in next
// are rewritten whole; chains only in prev are flushed and deleted after the
// jumps to them are gone. Replicas share a VIP's traffic evenly: rule i of n
// takes 1/(n-i) of what is left (DECIDE 20).
func Render(prev, next map[string]Entry, base Base) string {
	var b strings.Builder
	b.WriteString("*nat\n:" + Chain + " - [0:0]\n")
	if base.Range.IsValid() {
		b.WriteString(":" + NATChain + " - [0:0]\n")
	}
	vips := slices.Sorted(maps.Keys(next))
	var gone []string
	for _, v := range slices.Sorted(maps.Keys(prev)) {
		if _, ok := next[v]; !ok {
			gone = append(gone, v)
		}
	}
	for _, v := range append(slices.Clone(vips), gone...) {
		b.WriteString(":" + vipChain(v) + " - [0:0]\n")
	}
	if base.meshOn() {
		// cluster traffic keeps its source into the mesh: the other node
		// reads the calling env from it (Docker's MASQUERADE comes after)
		fmt.Fprintf(&b, "-A %s -o %s -s %s -j ACCEPT\n", NATChain, base.WGIface, base.Cluster.Masked())
	}
	for _, v := range vips {
		fmt.Fprintf(&b, "-A %s -d %s/32 -j %s\n", Chain, v, vipChain(v))
		ips := next[v].Replicas
		for i, ip := range ips {
			if left := len(ips) - i; left > 1 {
				fmt.Fprintf(&b, "-A %s -m statistic --mode random --probability %.5f -j DNAT --to-destination %s\n",
					vipChain(v), 1/float64(left), ip)
			} else {
				fmt.Fprintf(&b, "-A %s -j DNAT --to-destination %s\n", vipChain(v), ip)
			}
		}
	}
	for _, v := range gone {
		b.WriteString("-X " + vipChain(v) + "\n")
	}
	b.WriteString("COMMIT\n")
	if base.Range.IsValid() {
		b.WriteString("*raw\n:" + RawChain + " - [0:0]\n")
		if base.meshOn() {
			// past Docker's per-container raw drop: the stateful decision is
			// STACKR-XN's, in FORWARD
			for _, src := range base.clusterNets() {
				fmt.Fprintf(&b, "-A %s -i %s -s %s -d %s -j ACCEPT\n", RawChain, base.WGIface, src, base.Range.Masked())
			}
		}
		b.WriteString("COMMIT\n")
		b.WriteString(renderFilter(next, base))
	}
	return b.String()
}

func (t *Table) flush(ctx context.Context) error {
	if t.Flush == nil || len(t.cuts) == 0 {
		return nil
	}
	if err := t.Flush(ctx, t.cuts); err != nil {
		return fmt.Errorf("vip: rules are in, established flows were not cut: %w", err)
	}
	t.cuts = nil
	return nil
}

// tightened are the cuts a change from the old rules to the new ones needs:
// a port rule that is new or changed cuts the flows from sources it no longer
// admits; an address that has no internet now cuts its flows leaving the own
// networks.
func tightened(oldV, oldE map[string]Entry, old Base, nextV, nextE map[string]Entry, base Base) []worker.Cut {
	var out []worker.Cut
	type key struct {
		proto string
		port  int
	}
	was := map[key]PortRule{}
	for _, r := range old.Ports {
		was[key{r.Proto, r.Port}] = r
	}
	for _, r := range base.Ports {
		o, had := was[key{r.Proto, r.Port}]
		if had && (o.Closed || (!r.Closed && slices.Equal(o.Sources, r.Sources))) {
			continue
		}
		c := worker.Cut{Proto: r.Proto, Port: r.Port, NotDst: []string{base.Range.String()}}
		if !r.Closed {
			for _, p := range r.Sources {
				c.Keep = append(c.Keep, p.String())
			}
		}
		out = append(out, c)
	}
	in, outside := noneDrops(oldV, oldE, old.Own)
	had := map[string]bool{}
	for _, a := range append(in, outside...) {
		had[a] = true
	}
	in, outside = noneDrops(nextV, nextE, base.Own)
	var own []string
	for _, o := range base.Own {
		own = append(own, o.Masked().String())
	}
	for _, a := range append(in, outside...) {
		if !had[a] {
			out = append(out, worker.Cut{Src: a, Own: own})
		}
	}
	return out
}

func restore(ctx context.Context, script string) error {
	cmd := exec.CommandContext(ctx, "iptables-restore", "--noflush")
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("iptables-restore: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func run(ctx context.Context, argv ...string) error {
	if out, err := exec.CommandContext(ctx, argv[0], argv[1:]...).CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %w: %s", strings.Join(argv, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func read(ctx context.Context, argv ...string) (string, error) {
	out, err := exec.CommandContext(ctx, argv[0], argv[1:]...).Output()
	return string(out), err
}

func clone(m map[string]Entry) map[string]Entry {
	out := make(map[string]Entry, len(m))
	for k, v := range m {
		out[k] = Entry{Replicas: slices.Clone(v.Replicas), Lan: slices.Clone(v.Lan), Close: slices.Clone(v.Close)}
	}
	return out
}
