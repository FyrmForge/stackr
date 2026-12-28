package service

import (
	"cmp"
	"context"
	"encoding/json"
	"log/slog"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/mesh"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

// address.go is where a node's records point (nodeAddress) and the address
// changes the watch (addresswatch.go) records in the settings row
// address.moves. Nothing here writes DNS: card B's sync reads the changes.

// Where a node's address came from.
const (
	addrFixed = "fixed" // typed in: public_ip
	addrOwn   = "own"   // a public address on the node's own interface
	addrFound = "found" // behind a router: found by the address watch
)

// Why a change waits.
const (
	HoldShared     = "shared"
	HoldOneSource  = "one_source"
	HoldUnverified = "unverified" // the new address did not pass the outside test
)

// Why the outside test of a new address did not pass (AddressChange.Reason).
const (
	ReasonNoAnswer     = "no_answer"
	ReasonOtherAnswer  = "other_answer"
	ReasonCannotTest   = "cannot_test"
	offlineSharedAfter = 24 * time.Hour // a node offline longer than this no longer holds a shared address
)

const (
	addressMovesKey = "address.moves"
	auditAddrMove   = "address.move"
	auditAddrDrop   = "address.dismiss"
	// changeKeep is how long a finished or dismissed change stays listed.
	changeKeep = 7 * 24 * time.Hour
)

// nodeAddress is where a node's records point. V6 is set whatever the IPv6
// setting says: nodeAddrs applies it.
type nodeAddress struct {
	V4, V6 netip.Addr
	From   string // fixed, own, found
}

// ownAddrs are the public addresses a node reports on its own interfaces.
func (o *Orchestrator) ownAddrs(ctx context.Context, n store.Node) []netip.Addr {
	if n.Role == node.Controller {
		if f := o.controllerFacts(ctx, n); f != nil {
			return publicAddrs(*f)
		}
		return nil
	}
	if o.mesh != nil {
		return o.mesh.publicOf(n.ID)
	}
	return nil
}

// nodeAddress is the one place a node's addresses are worked out: the typed
// one, else its own public addresses, and without a public IPv4 of its own
// the one the address watch found. A typed IPv6 alone brings in no found one.
func (o *Orchestrator) nodeAddress(ctx context.Context, n store.Node) nodeAddress {
	out := nodeAddress{From: addrOwn}
	as := o.ownAddrs(ctx, n)
	if a, err := netip.ParseAddr(n.PublicIP); err == nil {
		as, out.From = []netip.Addr{a}, addrFixed
	}
	for _, a := range as {
		switch {
		case a.Is4() && (!out.V4.IsValid() || !n.AddressOff && a.String() == n.FoundIP):
			out.V4 = a
		case a.Is6() && !a.Is4In6() && !out.V6.IsValid():
			out.V6 = a
		}
	}
	if out.From == addrOwn && !n.AddressOff && !out.V4.IsValid() {
		if a, err := netip.ParseAddr(n.FoundIP); err == nil && a.Is4() && publicUnicast(a) {
			out.V4, out.From = a, addrFound
		}
	}
	return out
}

// AddressTrust is what backs a change: who saw the new address.
type AddressTrust struct {
	Observers []string `json:"observers,omitempty"` // other nodes whose tunnel saw it
	Lookup    bool     `json:"lookup,omitempty"`    // the outside lookup gave it
	Own       bool     `json:"own,omitempty"`       // the controller's own interface has it
	Probed    bool     `json:"probed,omitempty"`    // the new address answered from outside
}

func (t *AddressTrust) merge(u AddressTrust) {
	for _, id := range u.Observers {
		if !slices.Contains(t.Observers, id) {
			t.Observers = append(t.Observers, id)
		}
	}
	t.Lookup = t.Lookup || u.Lookup
	t.Own = t.Own || u.Own
	t.Probed = t.Probed || u.Probed
}

// lookupOnly: the evidence is the node's own outside lookup and nothing else.
// A server behind a VPN exit would see the exit's address there, so such a
// change moves nothing until the new address answers from outside.
func lookupOnly(t AddressTrust) bool { return t.Lookup && len(t.Observers) == 0 && !t.Own }

// trustedChange: managed records may move on this evidence alone. Two other
// nodes saw the address, or one saw it and the outside lookup agrees, or it
// is the controller's own interface, or the new address answered from
// outside (the way out for a lookup that stands alone). One tunnel alone is
// held for "Move now".
func trustedChange(t AddressTrust) bool {
	return len(t.Observers) >= 2 || (len(t.Observers) >= 1 && t.Lookup) || t.Own || t.Probed
}

// AddressChange is one "address Old is gone, New is the new one".
type AddressChange struct {
	ID, Old, New string
	At           time.Time
	Nodes        []string // node ids that moved
	Hold         string   // "" = running or done; "one_source"; "shared"
	HoldNode     string   // the node that still has Old, or already had New
	Zones        []string // zones left
	Done         []dnscap.ZoneMoved
	Files        []string // "host TYPE" declared in a stack file, not rewritten
	DoneAt       *time.Time
	Dismissed    bool
	// Trust is the evidence; Approved is an admin's say (Move now, or a
	// typed address switched to Automatic).
	Trust    AddressTrust
	Approved bool
	// Forced is Move now on a shared hold: the admin's word over the node
	// that still uses the address. A typed switch's approval never is.
	Forced bool
	// Unsaved: the new address is not saved as the node's found address, so
	// stackr's own records still point at the old one. Reason says why the
	// outside test did not pass (HoldUnverified); Inside: it could only be
	// run from inside the node's own network.
	Unsaved bool
	Reason  string
	Inside  bool
	// First: the first move away from an address stackr did not find itself
	// (a typed one, or one the records held before Automatic). It waits for
	// the outside test or Move now, whoever saw the new address: the old one
	// may have been right all along. Later changes go by the evidence rules:
	// when a home line changes address the old one is dead and the sites are
	// already down, so a wait for a click would fail when it matters most.
	// Kept with the change so it survives a restart.
	First bool
}

// probeWhy is why the outside test of an unverified change did not pass.
func (c AddressChange) probeWhy() string {
	switch {
	case c.Reason == ReasonNoAnswer:
		return "The new address " + c.New + " did not answer."
	case c.Reason == ReasonOtherAnswer:
		return "Another server answers at " + c.New + "."
	case c.Inside:
		return "Could not test " + c.New + " from here. Your router may not allow it."
	}
	return "Could not test " + c.New + " from here."
}

// ProbeText is what an unverified change tells the admin.
func (c AddressChange) ProbeText() string {
	if c.Reason == ReasonNoAnswer {
		return c.probeWhy() + " Nothing moves until it answers or you press Move now."
	}
	return c.probeWhy() + " Nothing moves until you press Move now."
}

func (c AddressChange) open() bool { return c.DoneAt == nil && !c.Dismissed }

// Runnable: the zone sync may move it now (open, not held, zones left).
func (c AddressChange) Runnable() bool { return c.open() && c.Hold == "" && len(c.Zones) > 0 }

// addressRow is the address.moves row. Typed holds the typed address a node
// left when switched to Automatic before anything was found.
type addressRow struct {
	Changes []AddressChange   `json:"changes"`
	Typed   map[string]string `json:"typed,omitempty"`
	// Refused is, per node, the unsaved address an admin dismissed: it is
	// not raised again while the lookup keeps giving that one.
	Refused map[string]string `json:"refused,omitempty"`
}

// addrState is the watch's memory (in memory only) and its locks.
type addrState struct {
	rowMu sync.Mutex // every read-modify-write of address.moves
	run   sync.Mutex // one pass at a time
	note  coalesce   // one addressNotices pass at a time
	seam  addressSeams

	mu     sync.Mutex
	pend   map[string]addrPend // per node: a candidate seen, and how often in a row
	src    map[string]string   // per node: the source of the current found address
	silent map[string]time.Time
	seen   map[string]time.Time // per node: the last judge that found it online
	boot   time.Time            // the first judge since the panel started
}

type addrPend struct {
	ip string
	n  int
}

func loadAddressRowFrom(ctx context.Context, ss store.SettingStore) (addressRow, error) {
	var r addressRow
	v, ok, err := ss.Get(ctx, addressMovesKey)
	if err != nil || !ok || v == "" {
		return r, err
	}
	return r, json.Unmarshal([]byte(v), &r)
}

func (o *Orchestrator) loadAddressRow(ctx context.Context) (addressRow, error) {
	return loadAddressRowFrom(ctx, o.store.Settings)
}

// editAddressRow is the only way to change the row: one lock around read,
// change and write. fn's error leaves the row as it was. fn may read through
// o.store: it is not in a transaction.
func (o *Orchestrator) editAddressRow(ctx context.Context, fn func(*addressRow) error) error {
	o.addr.rowMu.Lock()
	defer o.addr.rowMu.Unlock()
	r, err := o.loadAddressRow(ctx)
	if err != nil {
		return err
	}
	if err := fn(&r); err != nil {
		return err
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return o.store.Settings.Set(ctx, addressMovesKey, string(b))
}

// editAddressRowTx is editAddressRow with fn's other writes (the found
// address, the node row) in the same transaction: all or nothing. fn must
// read only through tx (the store has one connection) and must not probe or
// judge.
func (o *Orchestrator) editAddressRowTx(ctx context.Context, fn func(tx store.Tx, r *addressRow) error) error {
	o.addr.rowMu.Lock()
	defer o.addr.rowMu.Unlock()
	return o.store.Tx(ctx, func(tx store.Tx) error {
		r, err := loadAddressRowFrom(ctx, tx.Settings)
		if err != nil {
			return err
		}
		if err := fn(tx, &r); err != nil {
			return err
		}
		b, err := json.Marshal(r)
		if err != nil {
			return err
		}
		return tx.Settings.Set(ctx, addressMovesKey, string(b))
	})
}

// judgeAddressChanges re-decides the holds (and kicks the sync for what
// is released).
func (o *Orchestrator) judgeAddressChanges(ctx context.Context) {
	if err := o.editAddressRow(ctx, func(r *addressRow) error { o.judgeAddressRow(ctx, r, o.addrNow().UTC()); return nil }); err != nil {
		slog.Warn("address: judging changes", "err", err)
	}
}

// updateAddressChanges is editAddressRow for the zone sync: it hands over
// the changes, and what fn returns is saved.
func (o *Orchestrator) updateAddressChanges(ctx context.Context, fn func([]AddressChange) ([]AddressChange, error)) error {
	return o.editAddressRow(ctx, func(r *addressRow) error {
		cs, err := fn(r.Changes)
		if err != nil {
			return err
		}
		r.Changes = cs
		return nil
	})
}

func (o *Orchestrator) loadAddressRowLocked(ctx context.Context) (addressRow, error) {
	o.addr.rowMu.Lock()
	defer o.addr.rowMu.Unlock()
	return o.loadAddressRow(ctx)
}

// AddressChanges are the changes the watch recorded, newest last.
func (o *Orchestrator) AddressChanges(ctx context.Context) ([]AddressChange, error) {
	o.addr.rowMu.Lock()
	defer o.addr.rowMu.Unlock()
	r, err := o.loadAddressRow(ctx)
	return r.Changes, err
}

// addChange puts "old is gone, new is the new one" in the row and returns
// its index (-1: it undid a change that never ran, so there is nothing to
// do). See placeChange.
func addChange(r *addressRow, old, new string, nodes []string, t AddressTrust, approved, unsaved bool, now time.Time) int {
	return placeChange(r, AddressChange{Old: old, New: new, Nodes: nodes, Trust: t, Approved: approved, Unsaved: unsaved, At: now})
}

// placeChange puts change c in the row (its ID is kept; none gets a new one).
//
// An unsaved change (its address is not saved yet) leaves every saved change
// alone: it only replaces an open unsaved one of the same nodes that waits
// for another address, and joins one that waits for the same.
//
// A saved change takes the open unsaved ones of its nodes in (it is their
// release, so it keeps the ID of the one with its own old and new), then
// joins an open one with the same old and new (one router, several nodes),
// drops the exact reverse of an open one that never ran, and retargets every
// open X to Y to X to Z with the new evidence.
func placeChange(r *addressRow, c AddressChange) int {
	overlap := func(x AddressChange) bool {
		return slices.ContainsFunc(x.Nodes, func(id string) bool { return slices.Contains(c.Nodes, id) })
	}
	if c.Unsaved {
		r.Changes = slices.DeleteFunc(r.Changes, func(x AddressChange) bool {
			return x.open() && x.Unsaved && x.New != c.New && overlap(x)
		})
		for i, x := range r.Changes {
			if x.open() && x.Unsaved && x.Old == c.Old && x.New == c.New {
				for _, id := range c.Nodes {
					if !slices.Contains(x.Nodes, id) {
						x.Nodes = append(x.Nodes, id)
					}
				}
				x.Trust.merge(c.Trust)
				x.First = x.First || c.First
				r.Changes[i] = x
				return i
			}
		}
		c.ID = cmp.Or(c.ID, uuid.NewString())
		r.Changes = append(r.Changes, c)
		return len(r.Changes) - 1
	}
	// its release: the unsaved ones of these nodes are this change now
	r.Changes = slices.DeleteFunc(r.Changes, func(x AddressChange) bool {
		if !x.open() || !x.Unsaved || !overlap(x) {
			return false
		}
		if x.Old == c.Old && x.New == c.New {
			c.ID, c.Forced, c.At = cmp.Or(c.ID, x.ID), c.Forced || x.Forced, x.At
			c.Approved = c.Approved || x.Approved
			c.First = c.First || x.First
			c.Trust.merge(x.Trust)
			for _, id := range x.Nodes {
				if !slices.Contains(c.Nodes, id) {
					c.Nodes = append(c.Nodes, id)
				}
			}
		}
		return true
	})
	for i, x := range r.Changes {
		if x.open() && !x.Unsaved && x.Old == c.Old && x.New == c.New {
			for _, id := range c.Nodes {
				if !slices.Contains(x.Nodes, id) {
					x.Nodes = append(x.Nodes, id)
				}
			}
			x.Trust.merge(c.Trust)
			x.Approved = x.Approved || c.Approved
			x.Forced = x.Forced || c.Forced
			x.First = x.First || c.First
			r.Changes[i] = x
			return i
		}
	}
	// The exact reverse of a change that was never released: nothing moved,
	// so nothing moves back. A released one may have rewritten typed values or
	// landed a zone write, so Y to X is kept.
	undone := false
	r.Changes = slices.DeleteFunc(r.Changes, func(x AddressChange) bool {
		if x.open() && !x.Unsaved && x.New == c.Old && x.Old == c.New {
			undone = undone || (len(x.Zones) == 0 && len(x.Done) == 0)
			return true
		}
		return false
	})
	// X to Y becomes X to Z. What backed Y says nothing of Z: the evidence
	// and the admin's say are the new change's. A first move that got this far
	// was let go already (tested, or Move now) and only a zone is behind, so
	// what follows it is a later change.
	for i, x := range r.Changes {
		if x.open() && !x.Unsaved && x.New == c.Old {
			x.New, x.Trust, x.Approved, x.First = c.New, AddressTrust{}, c.Approved, c.First
			x.Trust.merge(c.Trust)
			for _, id := range c.Nodes {
				if !slices.Contains(x.Nodes, id) {
					x.Nodes = append(x.Nodes, id)
				}
			}
			r.Changes[i] = x
		}
	}
	if undone {
		return -1
	}
	c.ID = cmp.Or(c.ID, uuid.NewString())
	c.Nodes = slices.Clone(c.Nodes)
	r.Changes = append(r.Changes, c)
	return len(r.Changes) - 1
}

// dropUnsaved takes node id out of the open unsaved changes: its address is
// back to the saved one, so there is nothing to wait for.
func dropUnsaved(r *addressRow, id string) {
	for i, c := range r.Changes {
		if c.open() && c.Unsaved && slices.Contains(c.Nodes, id) {
			c.Nodes = slices.DeleteFunc(slices.Clone(c.Nodes), func(x string) bool { return x == id })
			r.Changes[i] = c
		}
	}
	r.Changes = slices.DeleteFunc(r.Changes, func(c AddressChange) bool { return c.open() && c.Unsaved && len(c.Nodes) == 0 })
}

// addressOwners is the effective IPv4 of every node that still counts, to
// the node ids. A node that has been offline for more than 24 hours does
// not: its address may be gone for good. The last time a node was seen online
// is kept in memory; after a restart it counts from the first judge, so the
// hold lasts longer rather than shorter. A node with no IPv4 to write (Off, or
// nothing found yet) and one that waits for its first move (typed) own the A
// values their records hold, however long they are offline: those records are
// not for another node's move to rewrite. An error means unknown: the caller
// holds.
func (o *Orchestrator) addressOwners(ctx context.Context, typed map[string]string, now time.Time) (map[string][]string, error) {
	out := map[string][]string{}
	ns, err := o.store.Nodes.List(ctx)
	if err != nil {
		return nil, err
	}
	o.addr.mu.Lock()
	if o.addr.boot.IsZero() {
		o.addr.boot = now
	}
	o.addr.mu.Unlock()
	var rf *recordFacts
	for _, n := range ns {
		if n.Status == node.StatusPending {
			continue
		}
		o.addr.mu.Lock()
		if n.Status == node.StatusOnline || n.Role == node.Controller {
			o.addr.seen[n.ID] = now
		}
		last, ok := o.addr.seen[n.ID]
		if !ok {
			last = o.addr.boot
		}
		o.addr.mu.Unlock()
		a := o.nodeAddress(ctx, n)
		if _, waits := typed[n.ID]; n.PublicIP == "" && (!a.V4.IsValid() || waits && n.FoundIP == "") {
			if rf == nil {
				f, err := o.recordFacts(ctx)
				if err != nil {
					return nil, err
				}
				rf = &f
			}
			for v := range rf.values(n.ID, "A") {
				out[v] = append(out[v], n.ID)
			}
		}
		if now.Sub(last) > offlineSharedAfter {
			continue
		}
		if a.V4.IsValid() {
			out[a.V4.String()] = append(out[a.V4.String()], n.ID)
		}
	}
	return out, nil
}

// judgeAddressRow re-decides every open change's hold: "shared" while Old is
// still another node's address or New already is one outside the moving
// set, else "one_source" when the evidence is thin, else none. A released
// change gets every managed zone to do. Old finished ones are dropped.
func (o *Orchestrator) judgeAddressRow(ctx context.Context, r *addressRow, now time.Time) {
	owners, err := o.addressOwners(ctx, r.Typed, now)
	if err != nil { // who owns what is unknown: nothing is held or released this time
		slog.Warn("address: owners not read", "err", err)
		return
	}
	var zones []string
	haveZones := false
	var released bool
	r.Changes = slices.DeleteFunc(r.Changes, func(c AddressChange) bool { return !c.open() && now.Sub(c.At) > changeKeep })
	for i, c := range r.Changes {
		if !c.open() {
			continue
		}
		was := c.Hold
		c.Hold, c.HoldNode = "", ""
		for _, ip := range []string{c.Old, c.New} {
			for _, id := range owners[ip] {
				if !c.Forced && !slices.Contains(c.Nodes, id) {
					c.Hold, c.HoldNode = HoldShared, id
					break
				}
			}
			if c.Hold != "" {
				break
			}
		}
		// A first move is never trusted on observers: it waits for the outside
		// test (Probed) or Move now, also when evidence arrives later.
		if c.Hold == "" && !c.Approved && (c.Unsaved || c.First && !c.Trust.Probed) {
			c.Hold = HoldUnverified
			if !c.First && c.Reason == "" && len(c.Trust.Observers) == 1 && !c.Trust.Lookup {
				c.Hold = HoldOneSource
			}
		}
		if c.Hold == "" && !c.Approved && !trustedChange(c.Trust) {
			c.Hold = HoldOneSource
		}
		if !c.Unsaved {
			c.Reason, c.Inside = "", false
		}
		if c.Hold == "" && len(c.Zones) == 0 && len(c.Done) == 0 {
			if !haveZones {
				zs, err := o.dns.All(ctx)
				if err != nil {
					continue // zones unknown: stays as saved (not runnable), the next pass retries
				}
				for _, z := range zs {
					zones = append(zones, z.Name)
				}
				haveZones = true
			}
			c.Zones = slices.Clone(zones)
			released = true // the sync must see the zones
			if len(zones) == 0 {
				t := now
				c.DoneAt = &t
			}
		}
		released = released || (was != "" && c.Hold == "")
		r.Changes[i] = c
	}
	if released {
		o.dnsKick.Kick()
	}
}

// typedChangeRow is SetNodeAddress's part of the row. A node that ends Fixed
// or Off forgets its memo and unsaved change. A node switched to Automatic
// from an address its records point at (a typed one, or the one an Off node's
// rows hold: prev) keeps that address in the row, whatever was found before:
// the first find is a change from prev, tested from outside or confirmed
// with Move now before anything moves. The memo is replaced by a new prev,
// never dropped by saving Automatic again. clearFound: the found address
// the watch stored for a typed node is not what the records hold, so it is
// forgotten in the same transaction and found again, tested.
func typedChangeRow(r *addressRow, n store.Node, prev string) (clearFound bool) {
	if n.PublicIP != "" || n.AddressOff { // Fixed or Off: its unsaved address change is moot
		delete(r.Typed, n.ID)
		dropUnsaved(r, n.ID)
		delete(r.Refused, n.ID)
		return false
	}
	if a, err := netip.ParseAddr(prev); err != nil || !a.Is4() {
		return false
	}
	delete(r.Typed, n.ID)
	if n.FoundIP == prev { // what the watch found is what the records hold
		return false
	}
	if r.Typed == nil {
		r.Typed = map[string]string{}
	}
	r.Typed[n.ID] = prev
	return n.FoundIP != ""
}

// pendingAddress is the nodes whose records point at an address stackr did
// not find: a memo with nothing found since, or an open unsaved change. Their
// existing A records stay as they are while the node's address would be
// another one that has not passed the outside test.
func (o *Orchestrator) pendingAddress(ctx context.Context) (map[string]bool, error) {
	r, err := o.loadAddressRowLocked(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, c := range r.Changes {
		if c.open() && c.Unsaved {
			for _, id := range c.Nodes {
				out[id] = true
			}
		}
	}
	if len(r.Typed) == 0 {
		return out, nil
	}
	ns, err := o.store.Nodes.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range ns { // a memo only counts while nothing is found
		if _, ok := r.Typed[n.ID]; ok && n.FoundIP == "" {
			out[n.ID] = true
		}
	}
	return out, nil
}

// MoveAddressNow (server admin) lets a held change go: the admin's word
// over a single source, over a new address that did not pass the outside
// test (it is saved as the node's address now, in the same write), and over
// a node that still uses the address (Forced).
func (o *Orchestrator) MoveAddressNow(ctx context.Context, by *Principal, id string) error {
	if err := nodeAdmin(by); err != nil {
		return err
	}
	now := o.addrNow().UTC()
	err := o.editAddressRowTx(ctx, func(tx store.Tx, r *addressRow) error {
		i := slices.IndexFunc(r.Changes, func(c AddressChange) bool { return c.ID == id })
		if i < 0 {
			return errs.ErrNotFound
		}
		c := r.Changes[i]
		if !c.open() || c.Hold == "" {
			return errs.Conflictf("This change is no longer waiting.")
		}
		if c.Unsaved {
			for _, nid := range c.Nodes {
				if n, err := tx.Nodes.Get(ctx, nid); err == nil && n.PublicIP == "" && !n.AddressOff {
					if err := tx.Nodes.SetFound(ctx, nid, c.New, now); err != nil {
						return err
					}
					// the address is found now: the node is a normal one again
					delete(r.Typed, nid)
					delete(r.Refused, nid)
				}
			}
		}
		c.Forced = c.Forced || c.Hold == HoldShared
		c.Approved = true
		if c.Unsaved { // its release: as a saved change, it retargets and merges
			c.Unsaved = false
			r.Changes = slices.Delete(r.Changes, i, i+1)
			placeChange(r, c)
			return nil
		}
		r.Changes[i] = c
		return nil
	})
	if err != nil {
		return err
	}
	o.judgeAddressChanges(ctx)
	o.auditAddress(ctx, by, auditAddrMove, id)
	o.dnsKick.Kick()
	return nil
}

// DismissAddressChange (server admin) drops a change: its records stay where
// they are. An unsaved change is not raised again for the same address.
func (o *Orchestrator) DismissAddressChange(ctx context.Context, by *Principal, id string) error {
	if err := nodeAdmin(by); err != nil {
		return err
	}
	if cs, err := o.AddressChanges(ctx); err == nil {
		if i := slices.IndexFunc(cs, func(c AddressChange) bool { return c.ID == id }); i >= 0 {
			// records are being updated: dismissing would hide a sync that goes on writing
			if st, _, _, _, _ := o.addressState(ctx, cs[i], "", false); st == "moving" {
				return errs.Conflictf("This change is being moved.")
			}
		}
	}
	err := o.editAddressRow(ctx, func(r *addressRow) error {
		i := slices.IndexFunc(r.Changes, func(c AddressChange) bool { return c.ID == id })
		if i < 0 {
			return errs.ErrNotFound
		}
		c := r.Changes[i]
		if c.open() && c.Unsaved {
			if r.Refused == nil {
				r.Refused = map[string]string{}
			}
			for _, nid := range c.Nodes {
				r.Refused[nid] = c.New
			}
		}
		r.Changes[i].Dismissed = true
		return nil
	})
	if err != nil {
		return err
	}
	defer o.dropSnapshot()
	o.auditAddress(ctx, by, auditAddrDrop, id)
	for _, key := range []string{addrChangedAlert(id), addrMoveAlert + id, addrHoldAlert + id} {
		o.clearProblem(ctx, key) // gone with the press, not at the next pass
	}
	o.refreshDNSProblem(ctx)
	o.detach(ctx, o.addressNotices) // a pass going read the change before it was dismissed
	return nil
}

func (o *Orchestrator) auditAddress(ctx context.Context, by *Principal, action, id string) {
	err := securitylog.New(o.store.SecurityEvents).Append(ctx, securitylog.Event{
		Action: action, ActorID: by.User.ID, KeyID: by.KeyID, TargetKind: "address", TargetID: id,
	})
	if err != nil {
		slog.Error("audit", "action", action, "error", err.Error())
	}
}

// Mesh view

// handshakeFresh is how old a tunnel's last handshake may be: WireGuard
// handshakes again every 2 minutes while traffic flows (and the 25 s
// keepalive keeps it flowing), so three minutes is a tunnel that is up.
const handshakeFresh = 3 * time.Minute

// meshObs is one other node's look at the target's end of their tunnel.
type meshObs struct {
	Node   string
	Direct bool         // the pair's own tunnel carries its traffic
	Fresh  bool         // online, facts not stale
	Key    string       // the target's wg key in this node's spec
	Facts  worker.Facts // this node's own facts
}

// meshSeen is an address the target was seen from, and by whom.
type meshSeen struct {
	Addr netip.Addr
	At   time.Time // the newest handshake behind it
	By   []string  // the observers that see it now
}

// meshView is the public IPv4 other nodes see the target's packets arrive
// from: each observer's Seen entry for the target's key, on a direct tunnel
// that is up (handshake recent), public unicast only. The newest handshake
// wins; By lists the distinct observers of the winner. It reads node facts
// only: not the cluster map, whose networks split two sites sharing a LAN
// prefix and a home node apart by its global IPv6.
func meshView(obs []meshObs, now time.Time) (meshSeen, bool) {
	seen := map[netip.Addr]*meshSeen{}
	for _, o := range obs {
		if !o.Fresh || !o.Direct || o.Key == "" {
			continue
		}
		hs := o.Facts.Handshake[o.Key]
		if hs <= 0 || now.Sub(time.Unix(hs, 0)) > handshakeFresh {
			continue
		}
		ap, err := netip.ParseAddrPort(o.Facts.Seen[o.Key])
		if a := ap.Addr().Unmap(); err != nil || !a.Is4() || !publicUnicast(a) {
			continue
		}
		a := ap.Addr().Unmap()
		s := seen[a]
		if s == nil {
			s = &meshSeen{Addr: a}
			seen[a] = s
		}
		if at := time.Unix(hs, 0); at.After(s.At) {
			s.At = at
		}
		if !slices.Contains(s.By, o.Node) {
			s.By = append(s.By, o.Node)
		}
	}
	var best *meshSeen
	for _, s := range seen {
		if best == nil || s.At.After(best.At) || (s.At.Equal(best.At) && s.Addr.Less(best.Addr)) {
			best = s
		}
	}
	if best == nil {
		return meshSeen{}, false
	}
	slices.Sort(best.By)
	return *best, true
}

// meshAddr is the real mesh view of node id: the observers are every other
// node that is online with fresh facts.
func (o *Orchestrator) meshAddr(ctx context.Context, id string) (string, []string) {
	if o.mesh == nil {
		return "", nil
	}
	ns, err := o.store.Nodes.List(ctx)
	if err != nil {
		return "", nil
	}
	var obs []meshObs
	for _, x := range ns {
		if x.ID == id || x.Status != node.StatusOnline {
			continue
		}
		sp, ok := o.mesh.Spec(x.ID)
		f, haveF := o.mesh.factsOf(x.ID)
		if !ok || !haveF {
			continue
		}
		var key string
		if i := slices.IndexFunc(sp.Peers, func(p mesh.Peer) bool { return p.NodeID == id }); i >= 0 {
			key = sp.Peers[i].PublicKey
		}
		direct, known := o.mesh.Direct(x.ID, id)
		obs = append(obs, meshObs{Node: x.ID, Direct: direct && known, Fresh: time.Since(o.mesh.seenAt(x.ID)) < factsFresh, Key: key, Facts: f})
	}
	s, ok := meshView(obs, o.addrNow())
	if !ok {
		return "", nil
	}
	return s.Addr.String(), s.By
}

func (o *Orchestrator) addrNow() time.Time {
	if f := o.addr.seam.now; f != nil {
		return f()
	}
	return time.Now()
}

// typedDiffers is what the node drawer asks of a typed node: the address the
// watch found, whether it differs from the typed one, and whether the node
// has no public IPv4 of its own (a typed floating IP on a node that has its
// own public address is normal, never "differs").
func (o *Orchestrator) typedDiffers(ctx context.Context, n store.Node) (found string, differs, behind bool) {
	behind = !slices.ContainsFunc(o.ownAddrs(ctx, n), netip.Addr.Is4)
	t, err := netip.ParseAddr(n.PublicIP)
	differs = behind && err == nil && t.Is4() && n.FoundIP != "" && n.FoundIP != t.String()
	return n.FoundIP, differs, behind
}

// addressSync is a node's records sync after a saved address: busy from the
// save until the sync that carries it has ended; failed is why that sync
// failed ("" = it worked), for the admin. The save is remembered in memory;
// after a restart an open runnable change for the node counts as busy until
// the first sync has ended, so a restart mid-move still shows work going on.
func (o *Orchestrator) addressSync(ctx context.Context, n store.Node) (busy bool, failed string) {
	if o.dnsKick.isClosed() {
		return false, ""
	}
	o.dnsSync.mu.Lock()
	_, ticket := o.dnsSync.tickets[n.ID]
	failed = o.dnsSync.failed[n.ID]
	fresh := o.dnsSync.end.IsZero()
	o.dnsSync.mu.Unlock()
	if ticket {
		return true, failed
	}
	if failed != "" || !fresh {
		return false, failed
	}
	for _, c := range o.runnableChanges(ctx) {
		if slices.Contains(c.Nodes, n.ID) {
			return true, ""
		}
	}
	return false, ""
}
