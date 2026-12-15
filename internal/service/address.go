package service

import (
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
	HoldShared    = "shared"
	HoldOneSource = "one_source"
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
		case a.Is4() && !out.V4.IsValid():
			out.V4 = a
		case a.Is6() && !a.Is4In6() && !out.V6.IsValid():
			out.V6 = a
		}
	}
	if out.From == addrOwn && !out.V4.IsValid() {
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
	Local     bool     `json:"local,omitempty"`     // a source ran on the controller itself
}

func (t *AddressTrust) merge(u AddressTrust) {
	for _, id := range u.Observers {
		if !slices.Contains(t.Observers, id) {
			t.Observers = append(t.Observers, id)
		}
	}
	t.Lookup = t.Lookup || u.Lookup
	t.Local = t.Local || u.Local
}

// trustedChange: foreign records may move on this evidence alone. Two other
// nodes saw the address, or one saw it and the outside lookup agrees, or the
// lookup ran on the controller itself (both providers agreed there). A
// worker's agent alone, or one tunnel alone, is held for "Move now".
func trustedChange(t AddressTrust) bool {
	return len(t.Observers) >= 2 || (len(t.Observers) >= 1 && t.Lookup) || t.Local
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
}

func (c AddressChange) open() bool { return c.DoneAt == nil && !c.Dismissed }

// Runnable: the zone sync may move it now (open, not held, zones left).
func (c AddressChange) Runnable() bool { return c.open() && c.Hold == "" && len(c.Zones) > 0 }

// addressRow is the address.moves row. Typed holds the typed address a node
// left when switched to Automatic before anything was found.
type addressRow struct {
	Changes []AddressChange   `json:"changes"`
	Typed   map[string]string `json:"typed,omitempty"`
}

// addrState is the watch's memory (in memory only) and its locks.
type addrState struct {
	rowMu sync.Mutex // every read-modify-write of address.moves
	run   sync.Mutex // one pass at a time
	seam  addressSeams

	mu     sync.Mutex
	pend   map[string]addrPend // per node: a candidate seen, and how often in a row
	src    map[string]string   // per node: the source of the current found address
	silent map[string]time.Time
}

type addrPend struct {
	ip string
	n  int
}

func (o *Orchestrator) loadAddressRow(ctx context.Context) (addressRow, error) {
	var r addressRow
	v, ok, err := o.store.Settings.Get(ctx, addressMovesKey)
	if err != nil || !ok || v == "" {
		return r, err
	}
	return r, json.Unmarshal([]byte(v), &r)
}

// editAddressRow is the only way to change the row: one lock around read,
// change and write. fn's error leaves the row as it was.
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

// AddressChanges are the changes the watch recorded, newest last.
func (o *Orchestrator) AddressChanges(ctx context.Context) ([]AddressChange, error) {
	o.addr.rowMu.Lock()
	defer o.addr.rowMu.Unlock()
	r, err := o.loadAddressRow(ctx)
	return r.Changes, err
}

// addChange puts "old is gone, new is the new one" in the row. A change
// with the same old and new that is still open takes the nodes in (one
// router, several nodes). A new change Y to Z retargets every open X to Y
// to X to Z, and drops it when X is Z.
func addChange(r *addressRow, old, new string, nodes []string, t AddressTrust, approved bool, now time.Time) {
	for i, c := range r.Changes {
		if c.open() && c.Old == old && c.New == new {
			for _, id := range nodes {
				if !slices.Contains(c.Nodes, id) {
					c.Nodes = append(c.Nodes, id)
				}
			}
			c.Trust.merge(t)
			c.Approved = c.Approved || approved
			r.Changes[i] = c
			return
		}
	}
	// The exact reverse of a change that was never released: nothing moved,
	// so nothing moves back. A released one may have rewritten typed values or
	// landed a zone write, so Y to X is kept.
	undone := false
	r.Changes = slices.DeleteFunc(r.Changes, func(c AddressChange) bool {
		if c.open() && c.New == old && c.Old == new {
			undone = undone || (len(c.Zones) == 0 && len(c.Done) == 0)
			return true
		}
		return false
	})
	// X to Y becomes X to Z. What backed Y says nothing of Z: the evidence
	// and the admin's say are the new change's.
	for i, c := range r.Changes {
		if c.open() && c.New == old {
			c.New, c.Trust, c.Approved = new, AddressTrust{}, approved
			c.Trust.merge(t)
			for _, id := range nodes {
				if !slices.Contains(c.Nodes, id) {
					c.Nodes = append(c.Nodes, id)
				}
			}
			r.Changes[i] = c
		}
	}
	if undone {
		return
	}
	r.Changes = append(r.Changes, AddressChange{ID: uuid.NewString(), Old: old, New: new, At: now, Nodes: slices.Clone(nodes), Trust: t, Approved: approved})
}

// addressOwners is every node's effective IPv4, to the node ids.
func (o *Orchestrator) addressOwners(ctx context.Context) map[string][]string {
	out := map[string][]string{}
	ns, err := o.store.Nodes.List(ctx)
	if err != nil {
		return out
	}
	for _, n := range ns {
		if n.Status == node.StatusPending {
			continue
		}
		if a := o.nodeAddress(ctx, n); a.V4.IsValid() {
			out[a.V4.String()] = append(out[a.V4.String()], n.ID)
		}
	}
	return out
}

// judgeAddressRow re-decides every open change's hold: "shared" while Old is
// still another node's address or New already is one outside the moving
// set, else "one_source" when the evidence is thin, else none. A released
// change gets every managed zone to do. Old finished ones are dropped.
func (o *Orchestrator) judgeAddressRow(ctx context.Context, r *addressRow, now time.Time) {
	owners := o.addressOwners(ctx)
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
				if !slices.Contains(c.Nodes, id) {
					c.Hold, c.HoldNode = HoldShared, id
					break
				}
			}
			if c.Hold != "" {
				break
			}
		}
		if c.Hold == "" && !c.Approved && !trustedChange(c.Trust) {
			c.Hold = HoldOneSource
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

// addressTypedChanged is SetNodePublicIP's part: a node switched from a
// typed address to Automatic moves what pointed at the typed one to what
// was found, already trusted. Nothing found yet: the typed one is kept in
// the row and the first found address raises it.
func (o *Orchestrator) addressTypedChanged(ctx context.Context, n store.Node, prev string) {
	err := o.editAddressRow(ctx, func(r *addressRow) error {
		delete(r.Typed, n.ID)
		if n.PublicIP != "" || prev == "" {
			return nil
		}
		if a, err := netip.ParseAddr(prev); err != nil || !a.Is4() {
			return nil
		}
		switch f, err := netip.ParseAddr(n.FoundIP); {
		case err != nil:
			if r.Typed == nil {
				r.Typed = map[string]string{}
			}
			r.Typed[n.ID] = prev
		case f.String() != prev:
			addChange(r, prev, f.String(), []string{n.ID}, AddressTrust{}, true, time.Now().UTC())
			o.judgeAddressRow(ctx, r, time.Now().UTC())
		}
		return nil
	})
	if err != nil {
		slog.Warn("address: typed address left", "node", n.ID, "err", err)
	}
}

// MoveAddressNow (server admin) lets a change held for one source go.
func (o *Orchestrator) MoveAddressNow(ctx context.Context, by *Principal, id string) error {
	if err := nodeAdmin(by); err != nil {
		return err
	}
	err := o.editAddressRow(ctx, func(r *addressRow) error {
		i := slices.IndexFunc(r.Changes, func(c AddressChange) bool { return c.ID == id })
		if i < 0 {
			return errs.ErrNotFound
		}
		if c := r.Changes[i]; !c.open() || c.Hold != HoldOneSource {
			return errs.Conflictf("this change is not waiting for you")
		}
		r.Changes[i].Approved = true
		o.judgeAddressRow(ctx, r, time.Now().UTC())
		return nil
	})
	if err != nil {
		return err
	}
	o.auditAddress(ctx, by, auditAddrMove, id)
	o.dnsKick.Kick()
	return nil
}

// DismissAddressChange (server admin) drops a change: its records stay where
// they are.
func (o *Orchestrator) DismissAddressChange(ctx context.Context, by *Principal, id string) error {
	if err := nodeAdmin(by); err != nil {
		return err
	}
	err := o.editAddressRow(ctx, func(r *addressRow) error {
		i := slices.IndexFunc(r.Changes, func(c AddressChange) bool { return c.ID == id })
		if i < 0 {
			return errs.ErrNotFound
		}
		r.Changes[i].Dismissed = true
		return nil
	})
	if err != nil {
		return err
	}
	o.auditAddress(ctx, by, auditAddrDrop, id)
	for _, key := range []string{addrChangedAlert(id), addrMoveAlert + id, addrHoldAlert + id} {
		o.clearProblem(ctx, key) // gone with the press, not at the next pass
	}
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
