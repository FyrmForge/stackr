package service

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// dnsrecords.go keeps the records of managed domains in step with the tile
// domains: an A (and an AAAA when the node has a public IPv6) for every
// host in a managed domain the tile's org may use, pointing at the node
// whose proxy serves it. Every proxy push kicks reconcileDNS (syncDNS), so a domain
// added, an ingress moved and a domain removed all land the same way.

// RecordTaken refuses a host whose name already has a DNS record stackr
// did not create; attaching again with replace takes the record over.
type RecordTaken = dnscap.RecordTaken

// NoPublicIP refuses records for Hosts: their ingress node has no public
// address, detected or set. The panel links the node's Network tab.
type NoPublicIP struct {
	NodeID, Node string
	Hosts        []string
	// Automatic: the node follows its address, so the fix is to wait.
	Automatic bool
}

// noPublicIP is the refusal for node id, told whether the node is Automatic.
func (o *Orchestrator) noPublicIP(ctx context.Context, id, name string, hosts ...string) *NoPublicIP {
	e := &NoPublicIP{NodeID: id, Node: name, Hosts: hosts}
	if n, err := o.store.Nodes.Get(ctx, id); err == nil {
		e.Automatic = n.PublicIP == "" && !n.AddressOff
	}
	return e
}

func (e *NoPublicIP) Error() string {
	if e.Automatic {
		return "Node " + e.Node + " has no public IP address for DNS records yet. stackr is looking for it."
	}
	return "Node " + e.Node + " has no public IP address for DNS records; set one on the node"
}

// Is makes errors.Is(err, errs.ErrRefused) true.
func (e *NoPublicIP) Is(target error) bool { return target == errs.ErrRefused }

// ManagedHost is the host a tile domain gets from a managed domain and a
// subdomain ("" = the domain itself).
func ManagedHost(domain, sub string) string {
	domain, sub = dnscap.Normal(domain), strings.Trim(strings.ToLower(strings.TrimSpace(sub)), ".")
	if sub == "" {
		return domain
	}
	return sub + "." + domain
}

// DNSScope is the scope a manage of domain asks for when under is typed:
// the name below the domain, the full name pasted reads the same ("" =
// the whole domain).
func DNSScope(domain, under string) string {
	d := strings.ToLower(strings.Trim(strings.TrimSpace(domain), "."))
	sub := strings.ToLower(strings.Trim(strings.TrimSpace(under), "."))
	if sub == d {
		return ""
	}
	if sub = strings.TrimSuffix(sub, "."+d); sub == "" {
		return ""
	}
	return ManagedHost(domain, sub)
}

// dnsAccounts opens a managed domain's connector account.
func (o *Orchestrator) dnsAccounts(ctx context.Context, connectorID string, orgID *string) (dnscap.Provider, error) {
	_, p, err := o.dnsAccountAs(ctx, orgID, connectorID, false) // shared: never names a node
	return p, err
}

// ipv6On is the admin's IPv6 setting, off until set.
func (o *Orchestrator) ipv6On(ctx context.Context) bool {
	v, _ := o.settings.Get(ctx, "ipv6")
	b, _ := strconv.ParseBool(v)
	return b
}

// nodeAddrs is where a node's records point (nodeAddress in address.go). v6
// stays unset while the IPv6 setting is off.
func (o *Orchestrator) nodeAddrs(ctx context.Context, id string) (v4, v6 netip.Addr, name string, err error) {
	t, err := o.nodeTarget(ctx, id)
	return t.V4, t.V6, t.Name, err
}

// recTarget is what stackr writes for a node's hosts: the addresses, and
// HoldA, which keeps the A records it has as they are (no A is written or
// deleted for the node).
type recTarget struct {
	V4, V6 netip.Addr
	Name   string
	HoldA  bool
}

// nodeTarget is nodeAddrs plus the one place an A record is held:
//   - a node with no IPv4 but an IPv6 (and nothing typed) keeps its A records,
//     which stay live until an IPv4 is found;
//   - a node that is pending (see pendingAddress) keeps them while its address
//     would be one that is not the saved one: its own interface's new IPv4
//     before the outside test. Hosts with no row yet get none.
//
// The node is read before the address row, so a switch to Automatic that
// lands between the two reads is seen whole or not at all.
func (o *Orchestrator) nodeTarget(ctx context.Context, id string) (recTarget, error) {
	n, err := o.store.Nodes.Get(ctx, id)
	if err != nil {
		return recTarget{}, err
	}
	a := o.nodeAddress(ctx, n)
	t := recTarget{V4: a.V4, Name: n.Name}
	if o.ipv6On(ctx) {
		t.V6 = a.V6
	}
	if n.PublicIP != "" {
		return t, nil
	}
	if !a.V4.IsValid() {
		t.HoldA = t.V6.IsValid()
		return t, nil
	}
	if a.V4.String() != n.FoundIP {
		pend, err := o.pendingAddress(ctx)
		if err != nil {
			return recTarget{}, err
		}
		t.HoldA = pend[id]
	}
	return t, nil
}

// tileOrg is the org a tile belongs to.
func (o *Orchestrator) tileOrg(ctx context.Context, t store.Tile) (string, error) {
	st, err := o.stacks.Get(ctx, t.StackID)
	return st.OrgID, err
}

// dnsWants is every record stackr should have now. A node with no public
// address yields an error naming it and a hold on its hosts' records (left
// as they are); the other records still come back.
func (o *Orchestrator) dnsWants(ctx context.Context) ([]dnscap.Want, error) {
	zones, err := o.dns.All(ctx)
	if err != nil || len(zones) == 0 {
		return nil, err
	}
	ds, err := o.domains.List(ctx)
	if err != nil {
		return nil, err
	}
	def, err := o.DefaultIngress(ctx)
	if err != nil {
		return nil, err
	}
	type tileFacts struct {
		org, node string
		err       error
	}
	tiles := map[string]tileFacts{}
	hi := domain.HostIngresses(ds)
	memo := ingressMemo{}
	var out []dnscap.Want
	var bad []error
	goneZone := map[string]bool{}
	noIP := map[string]*NoPublicIP{}
	held := o.DNSHeld(ctx)
	plan, err := o.ingressPlan(ctx) // public records follow the plan as the cutover steps leave it
	if err != nil {
		return nil, err
	}
	for host := range excludedAddressHosts(plan, held) {
		dnscap.ExcludeMove(ctx, host)
	}
	for _, d := range ds {
		if strings.HasPrefix(d.Host, "*.") {
			continue
		}
		z, ok := dnscap.ZoneOf(d.Host, zones)
		if !ok {
			continue
		}
		pol, known := plan.Hosts[canonHost(d.Host)]
		switch {
		case !known: // its ingress could not be resolved: judged below, and never written
		case !pol.PublicRecords: // private or closed: stackr writes none, and the ones it made are removed (adopted and foreign ones stay)
			continue
		case pol.Private: // a move to private, closed-host answer not acknowledged yet: what stackr has stays, nothing new is made
			out = append(out, dnscap.Want{Zone: z.Name, Name: dnscap.Name(d.Host, z.Name), Hold: true})
			continue
		}
		if slices.Contains(held, d.Host) { // unticked in a move: the record stays as it is
			out = append(out, dnscap.Want{Zone: z.Name, Name: dnscap.Name(d.Host, z.Name), Hold: true})
			continue
		}
		f, seen := tiles[d.TileID]
		if !seen {
			t, err := o.tiles.Get(ctx, d.TileID)
			if err == nil {
				f.org, f.err = o.tileOrg(ctx, t)
			} else {
				f.err = err
			}
			if f.err == nil {
				f.node, f.err = o.IngressFor(ctx, t.ID)
				if f.node == "" {
					f.node = def
				}
			}
			tiles[d.TileID] = f
		}
		if f.err != nil {
			return nil, f.err
		}
		if !dnscap.MayUse(z, f.org) {
			continue // an auto name under a domain its org may not use: the admin's own DNS
		}
		tg, err := o.nodeTarget(ctx, f.node)
		if err != nil {
			return nil, err
		}
		if !tg.V4.IsValid() && !tg.V6.IsValid() {
			if noIP[f.node] == nil {
				noIP[f.node] = o.noPublicIP(ctx, f.node, tg.Name)
				bad = append(bad, noIP[f.node])
			}
			noIP[f.node].Hosts = append(noIP[f.node].Hosts, d.Host)
			out = append(out, dnscap.Want{Zone: z.Name, Name: dnscap.Name(d.Host, z.Name), Hold: true})
			continue
		}
		pk, err := o.pickHost(ctx, z, d, hi[d.Host], memo)
		if err != nil {
			return nil, err
		}
		if pk.kindGone { // its record stays as it is: never rewritten without the ingress options
			if !goneZone[z.Name] {
				goneZone[z.Name] = true
				if pk.openErr != nil {
					bad = append(bad, &dnscap.ZoneError{Zone: z.Name, Err: errs.Conflictf("its connection cannot be opened, so its records were left as they are")})
				} else {
					bad = append(bad, errs.Conflictf("The connector of %s is not loaded, so its records were left as they are.", z.Name))
				}
			}
			out = append(out, dnscap.Want{Zone: z.Name, Name: dnscap.Name(d.Host, z.Name), Hold: true})
			continue
		}
		if !known { // the plan could not resolve it: its records stay as they are
			out = append(out, dnscap.Want{Zone: z.Name, Name: dnscap.Name(d.Host, z.Name), Hold: true})
			continue
		}
		w := dnscap.Want{DNSDomainID: z.ID, Zone: z.Name, Name: dnscap.Name(d.Host, z.Name), DomainID: d.ID, Options: pk.options()}
		out = append(out, addrWants(w, tg.V4, tg.V6, tg.HoldA)...)
	}
	names, err := o.nameWants(ctx, zones)
	if err != nil {
		return nil, err
	}
	custom, err := o.customWants(ctx, zones, plan, ds)
	if err != nil {
		return nil, err
	}
	return append(append(out, names...), custom...), errors.Join(bad...)

}

// addrWants is w as an A to v4 and an AAAA to v6, each when set. holdA keeps
// the A records stackr has at the name as they are instead of writing one.
func addrWants(w dnscap.Want, v4, v6 netip.Addr, holdA bool) []dnscap.Want {
	var out []dnscap.Want
	if v4.IsValid() && !holdA {
		w.Type, w.Value = "A", v4.String()
		out = append(out, w)
	}
	if v6.IsValid() {
		w.Type, w.Value = "AAAA", v6.String()
		out = append(out, w)
	}
	if holdA {
		w.Type, w.Value, w.Hold = "", "", true
		out = append(out, w)
	}
	return out
}

// nameWants is the panel's own record in zones: the panel name on the
// address panelTarget gives (the serving node's own, else what the mesh sees
// from outside, else the one the admin typed). A name outside every managed
// scope gets none. With nothing to point at, or when the admin handles the
// record (self), stackr holds what it has there: it writes nothing, and a
// lost detection never deletes a live record.
func (o *Orchestrator) nameWants(ctx context.Context, zones []store.DNSDomain) ([]dnscap.Want, error) {
	p := o.panelDomain(ctx)
	if len(zones) == 0 || p == "" {
		return nil, nil
	}
	z, ok := dnscap.ZoneOf(p, zones)
	if !ok {
		return nil, nil
	}
	def, err := o.DefaultIngress(ctx)
	if err != nil || def == "" {
		return nil, err
	}
	t, err := o.panelTarget(ctx, def)
	if err != nil {
		return nil, err
	}
	w := dnscap.Want{DNSDomainID: z.ID, Zone: z.Name, Name: dnscap.Name(p, z.Name), Kind: store.RecordName}
	if t.none() {
		w.Hold = true
		return []dnscap.Want{w}, nil
	}
	holdA := false
	if t.Mode == settings.PanelAuto {
		n, err := o.store.Nodes.Get(ctx, def)
		if err != nil {
			return nil, err
		}
		// auto cannot say the IPv4 (lookup failed, held, nothing seen), or the
		// default ingress node waits for its first move and it is not the saved
		// one: an A row stackr has stays as it is next to the AAAA
		holdA = !t.V4.IsValid()
		if t.V4.IsValid() && n.PublicIP == "" && t.V4.String() != n.FoundIP {
			pend, err := o.pendingAddress(ctx)
			if err != nil {
				return nil, err
			}
			holdA = pend[def]
		}
	}
	return addrWants(w, t.V4, t.V6, holdA), nil
}

// reconcileDNS brings the managed domains' records to the tile domains.
// replace names the hosts whose foreign records may be taken over.
func (o *Orchestrator) reconcileDNS(ctx context.Context, replace map[string]bool) error {
	err := o.reconcileDNSOnce(ctx, replace)
	if !inCutoverPass(ctx) { // a records sync is also a look at the hosts in a move
		o.cutoverKick(ctx)
	}
	return err
}

func (o *Orchestrator) reconcileDNSOnce(ctx context.Context, replace map[string]bool) error {
	ctx = o.withPanelFacts(ctx, false)             // asked here, not inside the records lock
	if err := o.panelMu.LockCtx(ctx); err != nil { // a panel check never sees a write half done
		return err
	}
	defer o.panelMu.Unlock()
	before := o.panelRecordValues(ctx)
	if err := o.releaseMatchedHolds(ctx); err != nil {
		return err
	}
	err := o.dns.Reconcile(ctx, o.dnsWants, replace, o.dnsAccounts)
	if after := o.panelRecordValues(ctx); !slices.Equal(slices.Sorted(slices.Values(before)), slices.Sorted(slices.Values(after))) {
		o.panelDueAt.Store(time.Now().Add(dnscap.TTL * time.Second).UnixNano()) // a resolver may keep the old answer for a TTL
		o.panelGen.Add(1)                                                       // after due: a check that sees this gen sees this due
	}
	return err
}

// managedZone is the managed domain host sits in, for a tile of orgID. ok
// false: none. A domain the org may not use refuses a literal host.
func (o *Orchestrator) managedZone(ctx context.Context, orgID, host string) (store.DNSDomain, bool, error) {
	return o.managedZoneWith(ctx, orgID, host, hostChange{})
}

// managedZoneWith is managedZone with the zone edits (and removals) of c laid
// over the stored rows: the zone a host would sit in after the change.
func (o *Orchestrator) managedZoneWith(ctx context.Context, orgID, host string, c hostChange) (store.DNSDomain, bool, error) {
	zones, err := o.dns.All(ctx)
	if err != nil {
		return store.DNSDomain{}, false, err
	}
	if len(c.ZoneEdit) > 0 || len(c.ZoneGone) > 0 {
		zones = slices.DeleteFunc(slices.Clone(zones), func(z store.DNSDomain) bool { return c.ZoneGone[z.ID] })
		for i, z := range zones {
			if e, ok := c.ZoneEdit[z.ID]; ok {
				zones[i] = e
			}
		}
	}
	z, ok := dnscap.ZoneOf(host, zones)
	if !ok {
		return z, false, nil
	}
	if !dnscap.MayUse(z, orgID) {
		return z, false, errs.Conflictf("%s is managed by stackr for another organization; pick one of yours", z.Name)
	}
	return z, true, nil
}

// checkRecordFree refuses host when its name in z has a record stackr did
// not make, unless replace.
func (o *Orchestrator) checkRecordFree(ctx context.Context, z store.DNSDomain, host string, replace bool) error {
	if replace {
		return nil
	}
	a, err := o.dnsAccounts(ctx, z.ConnectorID, z.OrgID)
	if err != nil {
		return err
	}
	taken, err := o.dns.Taken(ctx, z.ConnectorID, a, z.Name, host)
	if err != nil {
		return err
	}
	if taken {
		return &RecordTaken{Hosts: []string{host}}
	}
	return nil
}

// TileDNSDomains is the managed domains a tile's domain may sit in: the
// tile domain form's list.
func (o *Orchestrator) TileDNSDomains(ctx context.Context, tileID string) ([]string, error) {
	t, err := o.tiles.Get(ctx, tileID)
	if err != nil {
		return nil, err
	}
	org, err := o.tileOrg(ctx, t)
	if err != nil {
		return nil, err
	}
	return o.UsableDNSDomains(ctx, org)
}

// domainUsers is the tile domains that sit in zone, for the refusal that
// keeps a domain in use managed. viewer is the org whose connection it is
// (nil = the server's): the tiles of any other org are told as one line,
// "another org", with no names.
func (o *Orchestrator) domainUsers(ctx context.Context, zone string, viewer *string) ([]Usage, error) {
	ds, err := o.domains.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []Usage
	hidden := false
	for _, d := range ds {
		if dnscap.Name(d.Host, zone) == "" {
			continue
		}
		u, err := o.usageOf(ctx, ScopeTile, d.TileID, d.Host)
		if err != nil {
			return nil, err
		}
		if viewer != nil && u.OrgID != *viewer {
			if !hidden {
				hidden = true
				out = append(out, Usage{Path: "another org"})
			}
			continue
		}
		out = append(out, u)
	}
	slices.SortFunc(out, func(a, b Usage) int { return strings.Compare(a.Path+a.What, b.Path+b.What) })
	return out, nil
}

// forgetDomain deletes the records stackr made in a managed domain, the
// domain row, and the domain resource stackr made for it. Refused while a
// tile uses the domain.
func (o *Orchestrator) forgetDomain(ctx context.Context, c Connector, p dnscap.Provider, name string) error {
	rows, err := o.dns.ByConnector(ctx, c.ID)
	if err != nil {
		return err
	}
	name = dnscap.Normal(name)
	i := slices.IndexFunc(rows, func(r store.DNSDomain) bool { return r.Name == name })
	if i < 0 {
		return errs.ErrNotFound // before anything is read or acted on: a name this connection does not manage
	}
	under := dnscap.Under(rows[i]) // tiles outside the scope do not use it
	defer o.rowLock(rows[i].ID)()  // a manage of the same row sees it go, never remake it unproven
	users, err := o.domainUsers(ctx, under, c.OrgID)
	if err != nil {
		return err
	}
	if len(users) > 0 {
		return &InUse{Msg: name + " is in use by", Tail: "; remove those domains first", Usages: users}
	}
	keep := map[string]bool{} // the panel's name keeps resolving
	names, err := o.nameWants(ctx, rows[i:i+1])
	if err != nil {
		return err
	}
	for _, w := range names {
		keep[strings.ToLower(w.Name)] = true
	}
	if err := o.dns.Forget(ctx, c.ID, p, name, keep); err != nil {
		return err
	}
	row, err := o.dns.Unmanage(ctx, c.ID, name)
	if err != nil || row.ResourceID == nil {
		return err
	}
	r, err := o.domainres.Get(ctx, *row.ResourceID)
	if errors.Is(err, errs.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	return o.domainres.Delete(ctx, r, 0)
}

// checkNotManaged refuses changing a domain resource whose host is a
// managed domain: the DNS connector holds it.
func (o *Orchestrator) checkNotManaged(ctx context.Context, r DomainResource) error {
	zones, err := o.dns.All(ctx)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(zones, func(z store.DNSDomain) bool { return dnscap.Under(z) == r.Host }) {
		return errs.Conflictf("%s is managed through a DNS connector; unmanage it there first", r.Host)
	}
	return nil
}

// SetNodePublicIP is SetNodeAddress for a caller that only knows the typed
// address: an address is Fixed, "" clears it and leaves the node's mode as
// it is (an old node goes back to Off).
func (o *Orchestrator) SetNodePublicIP(ctx context.Context, by *Principal, ref, ip string) (NodeOut, error) {
	return o.SetNodeAddress(ctx, by, ref, "", ip)
}

// SetNodeAddress (server admin) sets how a node's address is known: mode is
// automatic (stackr follows it), fixed (ip is typed; the watch setting is
// kept), off (stackr does not follow it; records use the node's own public
// address) or "" (see SetNodePublicIP). It saves and kicks the records sync
// and returns: addressSync tells whether the records are still being updated.
func (o *Orchestrator) SetNodeAddress(ctx context.Context, by *Principal, ref, mode, ip string) (NodeOut, error) {
	if err := nodeAdmin(by); err != nil {
		return NodeOut{}, err
	}
	n, err := o.nodeByRef(ctx, ref)
	if err != nil {
		return NodeOut{}, err
	}
	if n.Status == node.StatusPending {
		return NodeOut{}, errs.ErrNotFound
	}
	ip = strings.TrimSpace(ip)
	switch {
	case mode == "" || mode == AddressFixed:
	case (mode == AddressAutomatic || mode == AddressOff) && ip == "":
	case mode == AddressAutomatic || mode == AddressOff:
		return NodeOut{}, errs.Invalidf("address_mode", "An address goes with Fixed only.")
	default:
		return NodeOut{}, errs.Invalidf("address_mode", "address_mode is automatic, fixed or off.")
	}
	if mode == AddressFixed && ip == "" {
		return NodeOut{}, errs.Invalidf("public_ip", "Enter a public IPv4 or IPv6 address.")
	}
	if ip != "" {
		a, err := netip.ParseAddr(ip)
		if err != nil || !publicUnicast(a) {
			return NodeOut{}, errs.Invalidf("public_ip", "Enter a public IPv4 or IPv6 address.")
		}
		ip = a.Unmap().String()
	}
	prev, wasOff := n.PublicIP, n.AddressOff
	if wasOff && prev == "" && mode == AddressAutomatic {
		// read before the transaction; the memo carries it to the first find
		if prev, err = o.leavingAddress(ctx, n); err != nil {
			return NodeOut{}, err
		}
	}
	off := wasOff
	switch mode {
	case AddressAutomatic:
		off = false
	case AddressOff:
		off = true
	}
	detail := ip
	switch {
	case ip != "":
	case off:
		detail = AddressOff
	default:
		detail = AddressAutomatic
	}
	// the node row, its audit entry and the change are one write: a failure
	// leaves the node as it was, never a typed address left with no change.
	// The node is read again inside: the write is built on that row, and a
	// change of the address meanwhile is refused, not overwritten.
	was := n
	err = o.editAddressRowTx(ctx, func(tx store.Tx, r *addressRow) error {
		cur, err := tx.Nodes.Get(ctx, n.ID)
		if err != nil {
			return err
		}
		if cur.PublicIP != was.PublicIP || cur.AddressOff != was.AddressOff {
			return errs.Conflictf("The node's address was changed meanwhile. Try again.")
		}
		cur.PublicIP, cur.AddressOff = ip, off
		n = cur
		if err := tx.Nodes.Update(ctx, n); err != nil {
			return err
		}
		if off != wasOff || mode == AddressOff {
			if err := tx.Nodes.SetAddressOff(ctx, n.ID, off); err != nil {
				return err
			}
		}
		if typedChangeRow(r, n, prev) {
			if err := tx.Nodes.ClearFound(ctx, n.ID); err != nil {
				return err
			}
			n.FoundIP, n.FoundAt = "", nil
		}
		return audit(tx).Append(ctx, securitylog.Event{
			Action: auditNodeIP, ActorID: by.User.ID, KeyID: by.KeyID,
			TargetKind: "node", TargetID: n.ID, Detail: detail,
		})
	})
	if err != nil {
		return NodeOut{}, err
	}
	if mode == AddressOff { // what was found is gone with the row's write
		n.FoundIP, n.FoundAt = "", nil
	}
	o.judgeAddressChanges(ctx)
	o.detach(ctx, o.addressNotices)
	o.addressSaved(n.ID)
	o.dnsKick.Kick() // the records follow in the background: addressSync says when
	if !off && ip == "" && (wasOff || prev != "") {
		o.detach(ctx, o.runAddressCheck) // the admin does not wait for the next tick
	}
	// The save is done: facts that cannot be read are no reason to say it failed.
	rf, err := o.recordFacts(ctx)
	if err != nil {
		slog.Warn("address: records not read after a save", "node", n.ID, "err", err)
		rf = recordFacts{}
	}
	return o.nodeOutWith(ctx, n, rf)
}

// IngressDomain is a tile domain an ingress node serves: Org, Stack and
// Env are slugs, for the "Move ingress" link to the env's Placement tab.
type IngressDomain struct {
	Host, Org, Stack, Env string
}

// servedBy is every tile domain whose ingress node is nodeID ("" = any),
// with that node.
func (o *Orchestrator) servedBy(ctx context.Context, nodeID string, envID string) ([]IngressDomain, []string, error) {
	ds, err := o.domains.List(ctx)
	if err != nil {
		return nil, nil, err
	}
	def, err := o.DefaultIngress(ctx)
	if err != nil {
		return nil, nil, err
	}
	var out []IngressDomain
	var nodes []string
	for _, d := range ds {
		// a tile or domain deleted since the list is skipped, never an error
		t, err := o.tiles.Get(ctx, d.TileID)
		if errors.Is(err, errs.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if envID != "" && t.EnvironmentID != envID {
			continue
		}
		in, err := o.IngressFor(ctx, t.ID)
		if errors.Is(err, errs.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		in = cmp.Or(in, def)
		if nodeID != "" && in != nodeID {
			continue
		}
		ch, og, err := o.chain(ctx, ScopeTile, t.ID)
		if errors.Is(err, errs.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		st, err1 := o.store.Stacks.Get(ctx, ch[2].id)
		e, err2 := o.store.Environments.Get(ctx, ch[1].id)
		if err := errors.Join(err1, err2); errors.Is(err, errs.ErrNotFound) {
			continue
		} else if err != nil {
			return nil, nil, err
		}
		out = append(out, IngressDomain{Host: d.Host, Org: og.Slug, Stack: st.Slug, Env: e.Slug})
		nodes = append(nodes, in)
	}
	return out, nodes, nil
}

// DownIngressDomains is the domains node id serves while it is down (none
// while it is up): the node page lists them, each with Move ingress.
func (o *Orchestrator) DownIngressDomains(ctx context.Context, id string) ([]IngressDomain, error) {
	if o.nodeUp(ctx, id) == nil {
		return nil, nil
	}
	ds, _, err := o.servedBy(ctx, id, "")
	return ds, err
}

// IngressDown is an env's domains whose ingress node is down.
type IngressDown struct {
	Node  string
	Hosts []string
}

// EnvIngressDown reports the env's domains served by a down ingress node.
func (o *Orchestrator) EnvIngressDown(ctx context.Context, envID string) (IngressDown, bool) {
	ds, nodes, err := o.servedBy(ctx, "", envID)
	if err != nil {
		return IngressDown{}, false
	}
	var out IngressDown
	for i, d := range ds {
		var down *NodeDownError
		if errors.As(o.nodeUp(ctx, nodes[i]), &down) {
			out.Node = down.Name
			out.Hosts = append(out.Hosts, d.Host)
		}
	}
	slices.Sort(out.Hosts)
	out.Hosts = slices.Compact(out.Hosts)
	return out, len(out.Hosts) > 0
}

// dnsOwns says whether host sits in a managed scope: stackr writes its
// records (the panel's, a node's).
func (o *Orchestrator) dnsOwns(ctx context.Context, host string) bool {
	zones, err := o.dns.All(ctx)
	if err != nil {
		return false
	}
	_, ok := dnscap.ZoneOf(host, zones)
	return ok
}

// dnsFollows says whether stackr points host's records itself: a host in
// a managed domain the tile's org may use. An ingress move needs no DNS
// change from anyone for it.
func (o *Orchestrator) dnsFollows(ctx context.Context, tileID, host string) bool {
	t, err := o.tiles.Get(ctx, tileID)
	if err != nil {
		return false
	}
	org, err := o.tileOrg(ctx, t)
	if err != nil {
		return false
	}
	_, ok, err := o.managedZone(ctx, org, host)
	return ok && err == nil && !strings.HasPrefix(host, "*.")
}

// zoneWants is the records tile domains under zone z (inside its scope)
// would get: one A, and an AAAA when the node has a public IPv6, per host;
// then the panel's and the nodes' own (nameWants). hosts is the names
// (lower case, relative) stackr serves. A node with no public address
// yields nothing.
func (o *Orchestrator) zoneWants(ctx context.Context, z store.DNSDomain) (hosts map[string]bool, wants []dnscap.Want, err error) {
	ds, err := o.domains.List(ctx)
	if err != nil {
		return nil, nil, err
	}
	def, err := o.DefaultIngress(ctx)
	if err != nil {
		return nil, nil, err
	}
	plan, err := o.ingressPlan(ctx)
	if err != nil {
		return nil, nil, err
	}
	hosts = map[string]bool{}
	for _, d := range ds {
		name := dnscap.Name(d.Host, z.Name)
		if name == "" || !dnscap.InScope(z, name) || strings.HasPrefix(d.Host, "*.") {
			continue
		}
		if pol, known := plan.Hosts[canonHost(d.Host)]; known && pol.Private {
			continue // private or closed: no record to adopt or write
		}
		t, err := o.tiles.Get(ctx, d.TileID)
		if err != nil {
			return nil, nil, err
		}
		org, err := o.tileOrg(ctx, t)
		if err != nil {
			return nil, nil, err
		}
		if !dnscap.MayUse(z, org) {
			continue
		}
		in, err := o.IngressFor(ctx, t.ID)
		if err != nil {
			return nil, nil, err
		}
		tg, err := o.nodeTarget(ctx, cmp.Or(in, def))
		if err != nil {
			return nil, nil, err
		}
		hosts[strings.ToLower(name)] = true
		for _, w := range addrWants(dnscap.Want{Name: name}, tg.V4, tg.V6, tg.HoldA) {
			if !w.Hold {
				wants = append(wants, w)
			}
		}
	}
	names, err := o.nameWants(ctx, []store.DNSDomain{z})
	if err != nil {
		return nil, nil, err
	}
	for _, w := range names {
		hosts[strings.ToLower(w.Name)] = true // the panel's and nodes' own: adopted ones start ticked
		if !w.Hold {
			wants = append(wants, w)
		}
	}
	return hosts, wants, nil
}
