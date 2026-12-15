package service

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"github.com/FyrmForge/stackr/internal/pubip"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// addresswatch.go finds the public IPv4 of a node behind a router and turns
// a moved one into an AddressChange (address.go). Sources: the mesh (what
// other nodes see of the node's tunnel) and the outside lookup (two HTTPS
// services that must agree, run from the node itself).

const (
	// addressEvery is the watch's pace.
	addressEvery = 5 * time.Minute
	// lookupSilent is how long the lookup, the only source, may stay silent
	// before the admin hears of it.
	lookupSilent = time.Hour

	addrLookupAlert = "alert.address.lookup"
)

func addrDisagreeAlert(id string) string { return "alert.address.disagree." + id }

// addressSeams are the watch's two questions to the world; nil = the real
// one. now is for the one hour rule.
type addressSeams struct {
	view   func(ctx context.Context, nodeID string) (ip string, observers []string)
	lookup func(ctx context.Context, nodeID string) (ip string, err error)
	now    func() time.Time
}

// WithAddressSeams replaces the watch's mesh view (the address other nodes
// see for a node, and which nodes), its outside lookup (run from that node)
// and its clock in tests. nil keeps the real one. The other source is asked
// through the same two seams when a candidate differs from the saved address.
func WithAddressSeams(view func(ctx context.Context, nodeID string) (ip string, observers []string), lookup func(ctx context.Context, nodeID string) (ip string, err error), now func() time.Time) Option {
	return func(o *options) { o.addrSeam = addressSeams{view: view, lookup: lookup, now: now} }
}

func (o *Orchestrator) addressLookupOn(ctx context.Context) bool {
	v, _ := o.settings.Get(ctx, "address_lookup")
	b, err := strconv.ParseBool(v)
	return b || err != nil
}

func (o *Orchestrator) addrView(ctx context.Context, id string) (string, []string) {
	if f := o.addr.seam.view; f != nil {
		return f(ctx, id)
	}
	return o.meshAddr(ctx, id)
}

// lookupFrom runs the outside lookup from node n: the controller here, a
// worker through its agent.
func (o *Orchestrator) lookupFrom(ctx context.Context, n store.Node) (string, error) {
	if f := o.addr.seam.lookup; f != nil {
		return f(ctx, n.ID)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if n.Role == node.Controller {
		a, err := pubip.Finder{URLs: o.cfg.AddressLookup}.Lookup(ctx)
		if err != nil {
			return "", err
		}
		return a.String(), nil
	}
	c, err := o.nodeExtras(n.ID)
	if err != nil {
		return "", err
	}
	ip, err := c.PublicIP(ctx)
	if err == nil && ip == "" {
		err = errors.New("no answer")
	}
	return ip, err
}

// addrNode is what one pass found for one node.
type addrNode struct {
	n        store.Node
	cand     string // "" = nothing answered
	src      string // own, mesh or lookup
	trust    AddressTrust
	disagree string // the two sources' answers, when they differ
}

func publicV4(s string) string {
	if a, err := netip.ParseAddr(s); err == nil && a.Is4() && publicUnicast(a) {
		return a.String()
	}
	return ""
}

// evalAddress asks the sources for one automatic node. Sticky: the source
// that gave the saved address is asked first; when its answer differs from
// the saved one the other is asked too, and a different answer there is a
// disagreement, not a change.
func (o *Orchestrator) evalAddress(ctx context.Context, n store.Node, lookupOn bool, now time.Time) (r addrNode) {
	r.n = n
	local := n.Role == node.Controller
	viewIP, by := o.addrView(ctx, n.ID)
	viewIP = publicV4(viewIP)
	// several own IPv4: the saved one while it is still among them, so an
	// interface reorder is no move
	for _, a := range o.ownAddrs(ctx, n) {
		if a.Is4() && (r.cand == "" || a.String() == n.FoundIP) {
			r.cand, r.src = a.String(), "own"
		}
	}
	if r.cand != "" {
		r.trust.Local = local
		if viewIP == r.cand {
			r.trust.Observers = by
		}
		return r
	}
	var lookIP string
	asked, silent := false, false
	look := func() string {
		if !asked && lookupOn {
			asked = true
			ip, err := o.lookupFrom(ctx, n)
			lookIP = publicV4(ip)
			silent = err != nil || lookIP == ""
		}
		return lookIP
	}
	o.addr.mu.Lock()
	sticky := o.addr.src[n.ID]
	o.addr.mu.Unlock()
	order := []string{"mesh", "lookup"}
	if sticky == "lookup" {
		order = []string{"lookup", "mesh"}
	}
	ans := map[string]string{}
	get := func(src string) string {
		if src == "mesh" {
			return viewIP
		}
		return look()
	}
	for _, s := range order {
		if a := get(s); a != "" {
			r.cand, r.src = a, s
			ans[s] = a
			break
		}
	}
	if r.cand != "" && r.cand != n.FoundIP {
		other := order[1]
		if order[0] != r.src {
			other = order[0]
		}
		if a := get(other); a != "" && a != r.cand {
			r.disagree, r.cand = r.cand+" and "+a, ""
			return r
		} else if a != "" {
			ans[other] = a
		}
	}
	if r.cand == "" {
		// the lookup is the only source and it did not answer
		o.addr.mu.Lock()
		if _, ok := o.addr.silent[n.ID]; silent && viewIP == "" {
			if !ok {
				o.addr.silent[n.ID] = now
			}
		} else {
			delete(o.addr.silent, n.ID)
		}
		o.addr.mu.Unlock()
		return r
	}
	o.addr.mu.Lock()
	delete(o.addr.silent, n.ID)
	o.addr.mu.Unlock()
	if ans["mesh"] == r.cand {
		r.trust.Observers = by
	}
	if ans["lookup"] == r.cand {
		r.trust.Lookup, r.trust.Local = true, local
	}
	return r
}

// forgetAddress drops what the watch remembers of a node.
func (o *Orchestrator) forgetAddress(id string) {
	o.addr.mu.Lock()
	delete(o.addr.pend, id)
	delete(o.addr.silent, id)
	o.addr.mu.Unlock()
}

// CheckAddresses is one pass of the address watch: every automatic node
// gets its address read, the ones that moved are saved and recorded as
// changes together (several nodes behind one router are one change), and
// the held changes are judged again.
func (o *Orchestrator) CheckAddresses(ctx context.Context) {
	if !o.addr.run.TryLock() {
		return
	}
	defer o.addr.run.Unlock()
	ns, err := o.store.Nodes.List(ctx)
	if err != nil {
		return
	}
	now := o.addrNow().UTC()
	lookupOn := o.addressLookupOn(ctx)
	var moved []addrNode
	for _, n := range ns {
		if n.Status == node.StatusPending {
			o.forgetAddress(n.ID)
			o.clearProblem(ctx, addrDisagreeAlert(n.ID))
			continue
		}
		// a typed node is watched too (its found address is shown and
		// compared), but never raises a change or a disagree problem
		r := o.evalAddress(ctx, n, lookupOn, now)
		if r.disagree != "" && n.PublicIP == "" {
			o.openProblem(ctx, addrDisagreeAlert(n.ID), SevWarning, n.Name+": the public address is "+r.disagree+" depending on who is asked. Nothing moves until they agree.")
		} else {
			o.clearProblem(ctx, addrDisagreeAlert(n.ID))
		}
		o.addr.mu.Lock()
		switch {
		case r.cand == "":
			delete(o.addr.pend, n.ID)
		case r.cand == n.FoundIP:
			delete(o.addr.pend, n.ID)
			o.addr.src[n.ID] = r.src
		default:
			p := o.addr.pend[n.ID]
			if p.ip != r.cand {
				p = addrPend{ip: r.cand}
			}
			p.n++
			o.addr.pend[n.ID] = p
			if p.n >= 2 { // two passes in a row
				moved = append(moved, r)
			}
		}
		o.addr.mu.Unlock()
	}
	// only a node that is still there and Automatic can miss the lookup
	o.addr.mu.Lock()
	maps.DeleteFunc(o.addr.silent, func(id string, _ time.Time) bool {
		return !slices.ContainsFunc(ns, func(n store.Node) bool { return n.ID == id && n.PublicIP == "" })
	})
	o.addr.mu.Unlock()
	o.addrLookupProblem(ctx, now)
	o.applyAddresses(ctx, moved, now)
	if err := o.editAddressRow(ctx, func(r *addressRow) error { o.judgeAddressRow(ctx, r, now); return nil }); err != nil {
		slog.Warn("address: judging changes", "err", err)
	}
	o.addressNotices(ctx)
}

// addrLookupProblem is the amber problem for a lookup that has said nothing
// for an hour while it is the only source.
func (o *Orchestrator) addrLookupProblem(ctx context.Context, now time.Time) {
	o.addr.mu.Lock()
	long := false
	for _, since := range o.addr.silent {
		long = long || now.Sub(since) >= lookupSilent
	}
	o.addr.mu.Unlock()
	if long {
		o.openProblem(ctx, addrLookupAlert, SevWarning, "Cannot check the public address.")
	} else {
		o.clearProblem(ctx, addrLookupAlert)
	}
}

// applyAddresses saves every found address, then records the moves: one
// change per (old, new), with all its nodes.
func (o *Orchestrator) applyAddresses(ctx context.Context, moved []addrNode, now time.Time) {
	type key struct{ old, new string }
	type group struct {
		nodes []string
		trust AddressTrust
	}
	groups := map[key]*group{}
	var order []key
	first := map[string]string{} // node id to its first found address
	for _, m := range moved {
		if err := o.store.Nodes.SetFound(ctx, m.n.ID, m.cand, now); err != nil {
			slog.Warn("address: not saved", "node", m.n.ID, "err", err)
			continue
		}
		o.addr.mu.Lock()
		delete(o.addr.pend, m.n.ID)
		o.addr.src[m.n.ID] = m.src
		o.addr.mu.Unlock()
		if m.n.PublicIP != "" {
			continue
		}
		if m.n.FoundIP == "" {
			first[m.n.ID] = m.cand
			continue
		}
		k := key{m.n.FoundIP, m.cand}
		if groups[k] == nil {
			groups[k] = &group{}
			order = append(order, k)
		}
		g := groups[k]
		g.nodes = append(g.nodes, m.n.ID)
		g.trust.merge(m.trust)
	}
	if len(moved) == 0 {
		return
	}
	err := o.editAddressRow(ctx, func(r *addressRow) error {
		for _, k := range order {
			g := groups[k]
			addChange(r, k.old, k.new, g.nodes, g.trust, false, now)
		}
		for id, ip := range first { // a typed address left before anything was found
			if prev, ok := r.Typed[id]; ok {
				delete(r.Typed, id)
				if prev != ip {
					addChange(r, prev, ip, []string{id}, AddressTrust{}, true, now)
				}
			}
		}
		return nil
	})
	if err != nil {
		slog.Warn("address: changes not kept", "err", err)
	}
	o.dnsKick.Kick() // stackr's own records follow the saved address
}

// runAddressCheck is the loop's pass: under the panel's lifetime.
func (o *Orchestrator) runAddressCheck(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	o.CheckAddresses(ctx)
}

// addressTick is how often the loop runs.
func (o *Orchestrator) addressTick() time.Duration {
	if d := o.cfg.AddressEvery; d > 0 {
		return d
	}
	return addressEvery
}
