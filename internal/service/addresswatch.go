package service

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/pubip"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/workerclient"
	"github.com/FyrmForge/stackr/internal/worker"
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
	// probe fetches url from vantage ("" = the controller), connecting to
	// addr; asked is false when the vantage could not be asked. A test that
	// sets view or lookup and no probe never reaches the network.
	probe func(ctx context.Context, vantage, url, addr string) (who string, asked bool)
	host  func(ctx context.Context, ids []string) string // tests: the name to ask for
}

// WithAddressProbe replaces the outside test of a new address in tests: the
// probe itself, and the name it asks for (nil keeps the real one).
func WithAddressProbe(f func(ctx context.Context, vantage, url, addr string) (who string, asked bool), host func(ctx context.Context, ids []string) string) Option {
	return func(o *options) { o.addrSeam.probe, o.addrSeam.host = f, host }
}

// WithAddressSeams replaces the watch's mesh view (the address other nodes
// see for a node, and which nodes), its outside lookup (run from that node)
// and its clock in tests. nil keeps the real one. The other source is asked
// through the same two seams when a candidate differs from the saved address.
func WithAddressSeams(view func(ctx context.Context, nodeID string) (ip string, observers []string), lookup func(ctx context.Context, nodeID string) (ip string, err error), now func() time.Time) Option {
	return func(o *options) {
		p, h := o.addrSeam.probe, o.addrSeam.host
		o.addrSeam = addressSeams{view: view, lookup: lookup, now: now, probe: p, host: h}
	}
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
		r.trust.Own = local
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
		r.trust.Lookup = true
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

// CheckAddresses is one pass of the address watch: every node that is not Off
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
	cands := map[string]string{} // node id to the address it gave this pass
	for _, n := range ns {
		if n.Status == node.StatusPending || n.AddressOff { // not asked: no source, no lookup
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
		if r.cand != "" {
			cands[n.ID] = r.cand
		}
		o.addr.mu.Lock()
		switch r.cand {
		case "":
			delete(o.addr.pend, n.ID)
		case n.FoundIP:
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
		return !slices.ContainsFunc(ns, func(n store.Node) bool { return n.ID == id && n.PublicIP == "" && !n.AddressOff })
	})
	o.addr.mu.Unlock()
	o.addrLookupProblem(ctx, now)
	o.applyAddresses(ctx, moved, now)
	back := map[string]bool{} // automatic nodes whose address is the saved one again
	for _, n := range ns {
		back[n.ID] = !n.AddressOff && n.PublicIP == "" && cands[n.ID] == n.FoundIP && n.FoundIP != ""
	}
	if err := o.editAddressRow(ctx, func(r *addressRow) error {
		for id, ok := range back {
			if ok {
				dropUnsaved(r, id)
			}
		}
		for id, ip := range r.Refused { // dismissed for that address only
			if c, ok := cands[id]; ok && c != ip {
				delete(r.Refused, id)
			}
		}
		for _, memo := range []map[string]string{r.Refused, r.Typed} { // nothing stays for a node that is gone
			maps.DeleteFunc(memo, func(id, _ string) bool {
				return !slices.ContainsFunc(ns, func(n store.Node) bool { return n.ID == id })
			})
		}
		o.judgeAddressRow(ctx, r, now)
		return nil
	}); err != nil {
		slog.Warn("address: judging changes", "err", err)
	}
	o.detach(ctx, o.addressNotices) // a slow node never holds up the watch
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

// applyAddresses records the moves of one pass: one change per (old, new),
// with all its nodes. A change backed only by the nodes' own lookup moves
// nothing until its new address answers from outside: the probe runs here,
// before any lock or transaction, and a change that did not pass is kept
// with the found address NOT saved (stackr's own records follow the saved
// one). Everything that is saved goes in one transaction with the row; if
// it fails nothing is saved, the pending counts stay, and the next pass
// tries again.
func (o *Orchestrator) applyAddresses(ctx context.Context, moved []addrNode, now time.Time) {
	if len(moved) == 0 {
		return
	}
	type key struct {
		old, new string
		memo     bool
	}
	type group struct {
		nodes []addrNode
		trust AddressTrust
		old   string
		prev  bool // old is an address stackr did not find: a typed one the node left, or what its rows hold
		memo  bool // ... and the row remembers it
		ids   []string
		why   probeVerdict
	}
	typed, refused := o.addressMemo(ctx)
	groups := map[key]*group{}
	var order []key
	var typedOnly []addrNode // typed nodes: the found address is kept, never a change
	var rf *recordFacts
	var all []store.Node
	for _, m := range moved {
		if m.n.PublicIP != "" {
			typedOnly = append(typedOnly, m)
			continue
		}
		if refused[m.n.ID] == m.cand {
			continue
		}
		old, prev, memo := m.n.FoundIP, false, false
		if old == "" {
			if t, ok := typed[m.n.ID]; ok {
				old, prev, memo = t, true, true
			} else if m.src != "own" { // an address on the node's own interface is followed at once
				// no memo: the node's rows may still hold an address (an ingress
				// moved here, a memo lost): the first find is a change from it
				if rf == nil {
					f, err := o.recordFacts(ctx)
					ns, err2 := o.store.Nodes.List(ctx)
					if err != nil || err2 != nil {
						slog.Warn("address: records not read, the find waits", "err", errors.Join(err, err2))
						continue
					}
					rf, all = &f, ns
				}
				if h := o.heldElsewhere(ctx, *rf, all, m.n.ID, m.cand); h != "" {
					old, prev = h, true
				}
			}
		}
		k := key{old, m.cand, memo}
		if groups[k] == nil {
			groups[k] = &group{old: old, prev: prev, memo: memo}
			order = append(order, k)
		}
		g := groups[k]
		g.nodes = append(g.nodes, m)
		g.ids = append(g.ids, m.n.ID)
		g.trust.merge(m.trust)
	}
	for _, k := range order {
		g := groups[k]
		first := g.old == "" || g.old == k.new // nothing found before (no record points anywhere), or the typed address itself
		// A first move (from an address stackr did not find) is tested whoever
		// saw the new address; a later one only when nothing but the node's own
		// lookup backs it.
		if !first && (g.prev || lookupOnly(g.trust)) {
			g.why = o.probeNewAddress(ctx, g.ids, g.old, k.new)
			g.trust.Probed = g.why.ok
		} else {
			g.why = probeVerdict{ok: true}
		}
	}
	saved := map[string]addrNode{}
	err := o.editAddressRowTx(ctx, func(tx store.Tx, r *addressRow) error {
		clear(saved) // a retried transaction starts again
		// The probes took seconds: read every node again. One that is gone,
		// changed mode or has another found address than the pass saw is left
		// for the next pass, and so is one whose unsaved address was dismissed.
		live := func(m addrNode) bool {
			cur, err := tx.Nodes.Get(ctx, m.n.ID)
			return err == nil && !cur.AddressOff && (cur.PublicIP == "") == (m.n.PublicIP == "") && cur.FoundIP == m.n.FoundIP
		}
		save := func(m addrNode) error {
			if err := tx.Nodes.SetFound(ctx, m.n.ID, m.cand, now); err != nil {
				return err
			}
			saved[m.n.ID] = m
			return nil
		}
		for _, m := range typedOnly {
			if live(m) {
				if err := save(m); err != nil {
					return err
				}
			}
		}
		for _, k := range order {
			g := groups[k]
			var nodes []addrNode
			var ids []string
			for _, m := range g.nodes {
				memoNow := r.Typed[m.n.ID]
				if !live(m) || r.Refused[m.n.ID] == m.cand || (g.memo && memoNow != g.old) || (!g.memo && m.n.FoundIP == "" && memoNow != "") {
					continue
				}
				nodes, ids = append(nodes, m), append(ids, m.n.ID)
			}
			if len(nodes) == 0 {
				continue
			}
			if g.old == "" || g.old == k.new { // the first find, or the typed address itself: nothing moved
				for _, m := range nodes {
					if err := save(m); err != nil {
						return err
					}
					delete(r.Typed, m.n.ID)
				}
				continue
			}
			// Keep the previous address for ordinary DNS sync too. One
			// observer without a lookup cannot authorise a new target.
			meshOnly := len(g.trust.Observers) == 1 && !trustedChange(g.trust) &&
				slices.ContainsFunc(nodes, func(n addrNode) bool { return n.src == "mesh" })
			if !g.why.ok || meshOnly {
				i := addChange(r, g.old, k.new, ids, g.trust, false, true, now)
				if i >= 0 {
					r.Changes[i].Reason, r.Changes[i].Inside = g.why.reason, g.why.inside
					r.Changes[i].First = r.Changes[i].First || g.prev
				}
				continue
			}
			for _, m := range nodes {
				if err := save(m); err != nil {
					return err
				}
			}
			if i := addChange(r, g.old, k.new, ids, g.trust, false, false, now); i >= 0 {
				r.Changes[i].First = r.Changes[i].First || g.prev
			}
			for _, id := range ids { // saved: the node is a normal one again
				delete(r.Typed, id)
			}
		}
		return nil
	})
	if err != nil {
		slog.Warn("address: changes not kept, trying again next pass", "err", err)
		return
	}
	o.addr.mu.Lock()
	for id, m := range saved {
		delete(o.addr.pend, id)
		o.addr.src[id] = m.src
	}
	o.addr.mu.Unlock()
	if len(saved) > 0 {
		o.dnsKick.Kick() // stackr's own records follow the saved address
	}
}

// heldElsewhere is the A value the stored rows of node id hold that is neither
// the candidate nor another node's address (an ingress just moved here): the
// address its records leave. "" = none.
func (o *Orchestrator) heldElsewhere(ctx context.Context, f recordFacts, ns []store.Node, id, cand string) string {
	skip := map[string]bool{cand: true}
	for _, n := range ns {
		if a := o.nodeAddress(ctx, n); n.ID != id && a.V4.IsValid() {
			skip[a.V4.String()] = true
		}
	}
	return topValue(f.values(id, "A"), skip)
}

// topValue is the most common value, ties sorted, leaving out skip.
func topValue(count map[string]int, skip map[string]bool) string {
	best := ""
	for v, c := range count {
		if skip[v] {
			continue
		}
		if best == "" || c > count[best] || (c == count[best] && v < best) {
			best = v
		}
	}
	return best
}

// addressMemo is what the row remembers per node: the typed address a node
// left, and the unsaved address an admin dismissed.
func (o *Orchestrator) addressMemo(ctx context.Context) (typed, refused map[string]string) {
	r, err := o.loadAddressRowLocked(ctx)
	if err != nil {
		return nil, nil
	}
	return r.Typed, r.Refused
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

// probeVerdict is the outside test of a new address.
type probeVerdict struct {
	ok     bool
	reason string // ReasonNoAnswer, ReasonOtherAnswer, ReasonCannotTest
	inside bool   // only a test from inside the node's own network was possible
}

// probeNewAddress asks, from outside, whether the nodes ids answer at ip:
// https://<one of their hosts> with the connection going to ip, so the name,
// the certificate and the answering Caddy are the real ones. It passes only
// when the body is the id of one of the nodes, not merely a 200. A host
// to ask for is needed; without one nothing can be tested. The vantage is a
// public worker whose agent can connect to a given address, else the
// controller when it sits in another network than the nodes, else the
// controller itself, which is a test from the inside.
func (o *Orchestrator) probeNewAddress(ctx context.Context, ids []string, oldIP, ip string) probeVerdict {
	host := o.probeHost(ctx, ids)
	ctl, cerr := o.controllerID(ctx)
	if host == "" || cerr != nil {
		return probeVerdict{reason: ReasonCannotTest}
	}
	vantage, inside := o.probeVantage(ctx, ids, ctl, oldIP, ip)
	who, asked := o.probeAt(ctx, vantage, "https://"+host+probePath(ctl), ip)
	switch {
	case !asked:
		return probeVerdict{reason: ReasonCannotTest}
	case who != "" && slices.Contains(ids, who):
		return probeVerdict{ok: true}
	case who != "":
		return probeVerdict{reason: ReasonOtherAnswer}
	case inside:
		return probeVerdict{reason: ReasonCannotTest, inside: true}
	}
	return probeVerdict{reason: ReasonNoAnswer}
}

// probeHost is a name one of the nodes serves: the panel's when one of them
// is the default ingress, else a plain (not wildcard) domain of its tiles.
func (o *Orchestrator) probeHost(ctx context.Context, ids []string) string {
	if f := o.addr.seam.host; f != nil {
		return f(ctx, ids)
	}
	def, _ := o.DefaultIngress(ctx)
	if p, _ := o.settings.Get(ctx, "panel_domain"); p != "" && slices.Contains(ids, def) {
		return p
	}
	for _, id := range ids {
		ds, _, err := o.servedBy(ctx, id, "")
		if err != nil {
			continue
		}
		for _, d := range ds {
			if !strings.HasPrefix(d.Host, "*.") {
				return d.Host
			}
		}
	}
	return ""
}

// probeVantage picks who asks. inside: the vantage shares the nodes' network
// as far as stackr can tell.
func (o *Orchestrator) probeVantage(ctx context.Context, ids []string, ctl, oldIP, newIP string) (vantage string, inside bool) {
	if o.mesh != nil {
		ns, _ := o.store.Nodes.List(ctx)
		slices.SortFunc(ns, func(a, b store.Node) int { return strings.Compare(a.ID, b.ID) })
		for _, n := range ns {
			if n.Role != node.Worker || n.Status != node.StatusOnline || slices.Contains(ids, n.ID) {
				continue
			}
			// a node with a public address on its own interface is in no
			// router's network; its agent must know to connect to a given one
			if f, ok := o.mesh.factsOf(n.ID); ok && f.ProbeAt && len(publicAddrs(f)) > 0 {
				return n.ID, false
			}
		}
	}
	if slices.Contains(ids, ctl) {
		return "", true
	}
	c, err := o.store.Nodes.Get(ctx, ctl)
	if err != nil {
		return "", true
	}
	a := o.nodeAddress(ctx, c)
	// the controller shares the network when it is on the old address, or
	// already on the new one (both behind the router that moved)
	return "", !a.V4.IsValid() || a.V4.String() == oldIP || a.V4.String() == newIP
}

// probeAt fetches url from the vantage, connecting to addr. Answers are
// cached for a minute per vantage, url and address.
func (o *Orchestrator) probeAt(ctx context.Context, vantage, url, addr string) (string, bool) {
	if f := o.addr.seam.probe; f != nil {
		return f(ctx, vantage, url, addr)
	}
	if o.addr.seam.view != nil || o.addr.seam.lookup != nil {
		return "", false
	}
	key := vantage + " " + url + " " + addr
	if v, ok := o.probeCache.Load(key); ok && time.Since(v.(cachedProbe).at) < probeTTL {
		return v.(cachedProbe).who, true
	}
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var r worker.ProbeResult
	var err error
	if vantage == "" {
		r, err = worker.ProbeAt(cctx, url, addr)
	} else {
		var cl *workerclient.Client
		if cl, err = o.nodeExtras(vantage); err == nil {
			r, err = cl.ProbeAt(cctx, url, addr)
		}
	}
	if err != nil {
		return "", false
	}
	who := ""
	if r.Status == http.StatusOK {
		who = r.Body
	}
	o.probeCache.Store(key, cachedProbe{who, time.Now()})
	return who, true
}
