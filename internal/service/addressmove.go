package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/serverconfig"
	"github.com/FyrmForge/stackr/internal/service/internal/git"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// addressmove.go is card B's service half: it finishes the address changes
// the watch recorded (address.go). Before a background records sync the
// typed A values that held the old address are rewritten; the sync then
// repoints the live records inside its own zone write (dnscap.WithMoves)
// and reports each zone back to the change.
//
// Lock order, outermost first (nothing may take one while holding a later
// one): dns row mutex (rowLock) > panelMu > the records lock (dnscap recMu)
// > addr.rowMu (the address.moves row). The zone-done callback runs under
// the records lock and takes only addr.rowMu and the settings and audit
// tables; no holder of addr.rowMu takes any of the others.

const (
	auditAddrMoved = "address.moved"
	// Problem keys, one pair per change: red while a zone failed, amber
	// while the change is held.
	addrMoveAlert = "alert.address.move."
	addrHoldAlert = "alert.address.hold."
)

func (o *Orchestrator) runnableChanges(ctx context.Context) []AddressChange {
	cs, err := o.AddressChanges(ctx)
	if err != nil {
		slog.Warn("address: changes not read", "err", err)
		return nil
	}
	return slices.DeleteFunc(cs, func(c AddressChange) bool { return !c.Runnable() })
}

// withAddressMoves is the background sync's part: the typed values first,
// then the moves handed to the zone writes. SetNodePublicIP carries them
// too (its change would otherwise be counted after its own records moved).
// Other user driven syncs (attach a domain) carry none: they read the wants
// as the typed rewrite left them, and the next background sync, kicked by
// every proxy push and by retryDNS, finishes the moves. Two syncs carrying
// the same moves cannot double count: the records lock serialises them, the
// first reports each zone and clears it, and a later report of a zone no
// longer in Zones is ignored. The caller shows the typed failures it gets
// back as the red problem.
func (o *Orchestrator) withAddressMoves(ctx context.Context) (context.Context, typedFails) {
	cs := o.runnableChanges(ctx)
	if len(cs) == 0 {
		return ctx, typedFails{}
	}
	zones, err := o.dns.All(ctx)
	if err != nil {
		return ctx, typedFails{}
	}
	managed := map[string]bool{}
	for _, z := range zones {
		managed[z.Name] = true
	}
	gone := false
	for _, c := range cs { // a zone unmanaged meanwhile has nothing left to move
		for _, z := range c.Zones {
			if !managed[z] {
				gone = true
				o.addressZoneDone(ctx, dnscap.ZoneMoved{Zone: z, Old: c.Old, New: c.New}, false)
			}
		}
	}
	if gone {
		if cs = o.runnableChanges(ctx); len(cs) == 0 {
			return ctx, typedFails{}
		}
	}
	// A zone whose typed values could not be rewritten is left out of the
	// moves: it must not finish while one still says the old address. It
	// never reaches addressZoneDone (so nothing kicks a sync); it stays in
	// Zones and the 5 minute path tries it again.
	fails := o.rewriteTyped(ctx, cs, zones)
	blocked := map[string]bool{} // changes whose last zone waits for panel_address
	var moves []dnscap.Move
	for _, c := range cs {
		if fails.panel[c.ID] != "" {
			blocked[c.Old+"|"+c.New] = true
		}
		zs := slices.DeleteFunc(slices.Clone(c.Zones), func(z string) bool { return fails.zone[z] != "" })
		if len(zs) > 0 {
			moves = append(moves, dnscap.Move{Old: c.Old, New: c.New, Zones: zs})
		}
	}
	done := context.WithoutCancel(ctx) // a zone that landed is recorded even if the sync ran out of time
	return dnscap.WithMoves(ctx, moves, func(z dnscap.ZoneMoved) {
		o.addressZoneDone(done, z, blocked[z.Old+"|"+z.New])
	}), fails
}

// typedFails is what a typed rewrite could not do: by zone (the plain
// reason, naming the domain) and by change for panel_address, which has no
// zone to pin to.
type typedFails struct {
	zone  map[string]string
	panel map[string]string
}

func (f *typedFails) failZone(zone, why string) {
	if f.zone == nil {
		f.zone = map[string]string{}
	}
	if f.zone[zone] == "" {
		f.zone[zone] = why
	}
}

// addressZoneDone clears z.Zone from the change z belongs to. A zone
// reported again merges into its Done entry. The last zone finishes the
// change and writes its audit entry once.
func (o *Orchestrator) addressZoneDone(ctx context.Context, z dnscap.ZoneMoved, panelWaits bool) {
	left := o.typedLeft(ctx, z)
	if left {
		// A user verb wrote its stale copy of a record back over the
		// rewrite (the read-modify-write of AddTileDomainRecord and
		// RemoveTileDomainRecord, dnscustom.go, holds no lock): the zone
		// stays (what moved is still recorded), and the sync that follows
		// rewrites it again.
		o.dnsKick.Kick()
	}
	var fin *AddressChange
	err := o.updateAddressChanges(ctx, func(cs []AddressChange) ([]AddressChange, error) {
		for i, c := range cs {
			j := slices.Index(c.Zones, z.Zone)
			if !c.open() || c.Old != z.Old || c.New != z.New || j < 0 {
				continue
			}
			c.Done = mergeZoneMoved(c.Done, z)
			// A last zone also waits while panel_address still says Old: no
			// kick for that one, the 5 minute path retries it.
			if !left && (!panelWaits || len(c.Zones) != 1) {
				c.Zones = slices.Delete(slices.Clone(c.Zones), j, j+1)
			}
			if len(c.Zones) == 0 {
				t := o.addrNow().UTC()
				c.DoneAt = &t
				cp := c
				fin = &cp
			}
			cs[i] = c
		}
		return cs, nil
	})
	if err != nil {
		slog.Warn("address: zone not recorded", "zone", z.Zone, "err", err)
		return
	}
	if fin != nil {
		o.auditAddressMoved(ctx, *fin)
	}
}

func mergeZoneMoved(done []dnscap.ZoneMoved, z dnscap.ZoneMoved) []dnscap.ZoneMoved {
	i := slices.IndexFunc(done, func(d dnscap.ZoneMoved) bool { return d.Zone == z.Zone })
	if i < 0 {
		return append(slices.Clone(done), z)
	}
	same := func(a, b dnscap.MovedRecord) bool { return a.Name == b.Name && a.Type == b.Type }
	merge := func(have, add []dnscap.MovedRecord) []dnscap.MovedRecord {
		out := slices.Clone(have)
		for _, r := range add {
			if !slices.ContainsFunc(out, func(x dnscap.MovedRecord) bool { return same(x, r) }) {
				out = append(out, r)
			}
		}
		return out
	}
	d := done[i]
	d.Moved, d.Left = merge(d.Moved, z.Moved), merge(d.Left, z.Left)
	out := slices.Clone(done)
	out[i] = d
	return out
}

// auditAddressMoved is the one entry of a finished change: addresses, how
// many records moved, which zones. No record names (an org's hosts are not
// the server log's business).
func (o *Orchestrator) auditAddressMoved(ctx context.Context, c AddressChange) {
	n := 0
	var zones []string
	for _, d := range c.Done {
		n += len(d.Moved)
		zones = append(zones, d.Zone)
	}
	more := ""
	if len(zones) > 10 {
		more = fmt.Sprintf(" and %d more", len(zones)-10)
		zones = zones[:10]
	}
	err := securitylog.New(o.store.SecurityEvents).Append(ctx, securitylog.Event{
		Action: auditAddrMoved, TargetKind: "address", TargetID: c.ID,
		Detail: fmt.Sprintf("%s to %s, %d records, zones %s%s", c.Old, c.New, n, strings.Join(zones, " "), more),
	})
	if err != nil {
		slog.Error("audit", "action", auditAddrMoved, "error", err.Error())
	}
}

// tileSrc is where a tile's custom records are declared.
type tileSrc struct {
	org  string
	file string // the stack file's path; "" = records are made in the panel
}

// tileSource: a stack bound to a config repo has its domain records set by
// every apply of the file (promote's planRecords replaces them), so a
// rewrite would be fought by the next deploy.
func (o *Orchestrator) tileSource(ctx context.Context, tileID string) (tileSrc, error) {
	t, err := o.tiles.Get(ctx, tileID)
	if err != nil {
		return tileSrc{}, err
	}
	st, err := o.stacks.Get(ctx, t.StackID)
	if err != nil {
		return tileSrc{}, err
	}
	s := tileSrc{org: st.OrgID}
	if st.ConfigRepo != "" {
		s.file = cmp.Or(st.ConfigPath, promote.DefaultPath)
	}
	return s, nil
}

type addressPolicy struct {
	HostPlan
	excluded map[string]bool
}

func (o *Orchestrator) addressPolicy(ctx context.Context) (addressPolicy, error) {
	plan, err := o.ingressPlan(ctx)
	if err != nil {
		return addressPolicy{}, err
	}
	return addressPolicy{plan, excludedAddressHosts(plan, o.DNSHeld(ctx))}, nil
}

// movedTo is the change that repoints custom record r at host, if one
// does: an A in zone z, a name inside the connector's scope, z still to do.
func movedTo(plan addressPolicy, cs []AddressChange, z store.DNSDomain, host string, r store.CustomRecord) (AddressChange, bool) {
	if r.PrivateOnly || plan.excluded[canonHost(host)] || r.Type != "A" || !dnscap.InScope(z, dnscap.Name(host, z.Name)) {
		return AddressChange{}, false
	}
	i := slices.IndexFunc(cs, func(c AddressChange) bool {
		return slices.Contains(c.Zones, z.Name) && dnscap.SameValue("A", r.Value, c.Old)
	})
	if i < 0 {
		return AddressChange{}, false
	}
	return cs[i], true
}

// typedLeft says whether a typed A record, outside a stack file, still
// holds z's old address in z's zone.
func (o *Orchestrator) typedLeft(ctx context.Context, z dnscap.ZoneMoved) bool {
	zones, err := o.dns.All(ctx)
	if err != nil {
		return false
	}
	plan, err := o.addressPolicy(ctx)
	if err != nil {
		return true
	}
	cs := []AddressChange{{Old: z.Old, New: z.New, Zones: []string{z.Zone}}}
	for _, row := range zones {
		if row.Name == z.Zone && slices.ContainsFunc(row.Records, func(r store.CustomRecord) bool {
			_, ok := movedTo(plan, cs, row, dnscap.CustomFQDN(r.Name, row.Name), r)
			return ok
		}) {
			return true
		}
	}
	ds, err := o.domains.List(ctx)
	if err != nil {
		return false
	}
	srcs := map[string]tileSrc{}
	for _, d := range ds {
		for _, r := range d.Records {
			if row, ok := dnscap.ZoneOf(dnscap.CustomFQDN(r.Name, d.Host), zones); ok && row.Name == z.Zone {
				if _, file, ok, err := o.tileMove(ctx, plan, cs, zones, d, r, srcs); ok && err == nil && file == "" {
					return true
				}
			}
		}
	}
	return false
}

// tileMove is the one rule for a tile domain's custom record: the change
// that repoints it, and the stack file that declares it ("" = made in the
// panel). ok is false for a wildcard host, a zone the tile's org may not
// use (the sync writes no record there) and a record no change covers.
func (o *Orchestrator) tileMove(ctx context.Context, plan addressPolicy, cs []AddressChange, zones []store.DNSDomain, d store.Domain, r store.CustomRecord, srcs map[string]tileSrc) (c AddressChange, file string, ok bool, err error) {
	if strings.HasPrefix(d.Host, "*.") || plan.excluded[canonHost(d.Host)] || holdCustomRecord(plan.HostPlan, d.Host, dnscap.CustomFQDN(r.Name, d.Host), r) {
		return c, "", false, nil
	}
	src, seen := srcs[d.TileID]
	if !seen {
		if src, err = o.tileSource(ctx, d.TileID); err != nil {
			return c, "", false, err
		}
		srcs[d.TileID] = src
	}
	host := dnscap.CustomFQDN(r.Name, d.Host)
	z, found := dnscap.ZoneOf(host, zones)
	if !found || !dnscap.MayUse(z, src.org) {
		return c, "", false, nil
	}
	c, ok = movedTo(plan, cs, z, host, r)
	return c, src.file, ok, nil
}

// rewriteTyped moves the typed values of the runnable changes cs from Old
// to New: custom A records on tile domains and on managed domains, and
// panel_address in ip mode. Idempotent: a value already at New matches no
// change. What a file declares is not touched; it is named in the change's
// Files instead. It runs before the sync reads its wants, and the wants are
// read inside the records lock, so that sync wants New. A sync that read its
// wants before the rewrite may write Old back; this sync waits for the
// records lock and repoints it. One write per row, no cross table
// transaction: a tx bound domain leaf would have to repeat the wiring at
// orchestrator.go (WithSubnets, WithController, WithOrgNames, WithOrgOf)
// and the host alignment of domain.Leaf.Update. A failure part way leaves
// some rows at New, which the rerun skips, and holds the moves back
// (withAddressMoves).
func (o *Orchestrator) rewriteTyped(ctx context.Context, cs []AddressChange, zones []store.DNSDomain) (fails typedFails) {
	files := map[string][]string{}
	note := func(c AddressChange, s string) {
		if !slices.Contains(files[c.ID], s) {
			files[c.ID] = append(files[c.ID], s)
		}
	}
	// A failure is the zone's alone: the other zones move on.
	failAll := func(why string) {
		for _, c := range cs {
			for _, z := range c.Zones {
				fails.failZone(z, why)
			}
		}
	}
	plan, err := o.addressPolicy(ctx)
	if err != nil {
		failAll("the ingress plan could not be read: " + err.Error())
		return fails
	}
	ds, err := o.domains.List(ctx)
	if err != nil {
		failAll("the domains could not be read: " + err.Error())
		return fails
	}
	srcs := map[string]tileSrc{}
	for _, d := range ds {
		var touched []string
		for _, r := range d.Records {
			c, _, ok, err := o.tileMove(ctx, plan, cs, zones, d, r, srcs)
			if err != nil {
				failAll("the tiles could not be read: " + err.Error())
				return fails
			}
			if z, found := dnscap.ZoneOf(dnscap.CustomFQDN(r.Name, d.Host), zones); ok && found && slices.Contains(c.Zones, z.Name) {
				touched = append(touched, z.Name)
			}
		}
		if len(touched) == 0 {
			continue
		}
		if err := o.rewriteTileRow(ctx, plan, cs, zones, d.ID, srcs, note); err != nil {
			for _, z := range touched {
				fails.failZone(z, fmt.Sprintf("%s could not be saved: %v", d.Host, err))
			}
		}
	}
	// Managed domains' own records are made in the panel only: no file
	// (org or server) carries them.
	for _, z := range zones {
		if !slices.ContainsFunc(z.Records, func(r store.CustomRecord) bool {
			_, ok := movedTo(plan, cs, z, dnscap.CustomFQDN(r.Name, z.Name), r)
			return ok
		}) {
			continue
		}
		if err := o.rewriteZoneRecords(ctx, plan, cs, z.ID); err != nil {
			fails.failZone(z.Name, fmt.Sprintf("the records of %s could not be saved: %v", z.Name, err))
		}
	}
	if id, err := o.rewritePanelAddress(ctx, cs, note); err != nil {
		if fails.panel == nil {
			fails.panel = map[string]string{}
		}
		fails.panel[id] = "panel_address could not be saved: " + err.Error()
	}
	if len(files) == 0 {
		return fails
	}
	err = o.updateAddressChanges(ctx, func(all []AddressChange) ([]AddressChange, error) {
		for i, c := range all {
			for _, f := range files[c.ID] {
				if !slices.Contains(c.Files, f) {
					all[i].Files = append(all[i].Files, f)
				}
			}
		}
		return all, nil
	})
	if err != nil {
		slog.Warn("address: files not recorded", "err", err)
	}
	return fails
}

// rewriteTileRow rewrites tile domain id's typed A records. It reads the
// row again right before the write (dns01 is worked out first), so a user's
// edit since the list is kept; a row that is gone is skipped.
func (o *Orchestrator) rewriteTileRow(ctx context.Context, plan addressPolicy, cs []AddressChange, zones []store.DNSDomain, id string, srcs map[string]tileSrc, note func(AddressChange, string)) error {
	list, err := o.domains.List(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(list, func(d store.Domain) bool { return d.ID == id })
	if i < 0 {
		return nil
	}
	dns01 := o.dns01(ctx, list[i].Host) // before the read below: nothing slow between it and the write
	d, err := o.domains.Get(ctx, id)
	if errors.Is(err, errs.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	recs := slices.Clone(d.Records)
	changed := false
	for i, r := range recs {
		c, file, ok, err := o.tileMove(ctx, plan, cs, zones, d, r, srcs)
		switch {
		case err != nil:
			return err
		case !ok:
		case file != "":
			note(c, fmt.Sprintf("%s A (%s)", dnscap.CustomFQDN(r.Name, d.Host), file))
		default:
			recs[i].Value, changed = c.New, true
		}
	}
	if !changed {
		return nil
	}
	s, err := specOf(d)
	if err != nil {
		return err
	}
	s.Records = recs
	_, err = o.domains.Update(ctx, d, s, dns01)
	return err
}

// rewriteZoneRecords reads managed domain id again under its row mutex, so
// a write of its records never lands on a row another verb changed meanwhile.
func (o *Orchestrator) rewriteZoneRecords(ctx context.Context, plan addressPolicy, cs []AddressChange, id string) error {
	unlock := o.rowLock(id)
	defer unlock()
	rows, err := o.dns.All(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(rows, func(r store.DNSDomain) bool { return r.ID == id })
	if i < 0 {
		return nil
	}
	z := rows[i]
	recs := slices.Clone(z.Records)
	changed := false
	for j, r := range recs {
		if c, ok := movedTo(plan, cs, z, dnscap.CustomFQDN(r.Name, z.Name), r); ok {
			recs[j].Value, changed = c.New, true
		}
	}
	if !changed {
		return nil
	}
	_, err = o.dns.SetRecords(ctx, id, recs)
	return err
}

// rewritePanelAddress moves panel_address when it is ip:<Old>, unless the
// server config file declares it: that one is named instead.
func (o *Orchestrator) rewritePanelAddress(ctx context.Context, cs []AddressChange, note func(AddressChange, string)) (changeID string, err error) {
	raw, _ := o.settings.Get(ctx, "panel_address")
	mode, ip, _, ok := settings.ParsePanelAddress(raw)
	if !ok || mode != settings.PanelIP || !ip.Is4() {
		return "", nil
	}
	i := slices.IndexFunc(cs, func(c AddressChange) bool { return c.Old == ip.String() })
	if i < 0 {
		return "", nil
	}
	if o.serverFileDeclares(ctx, "panel_address") {
		note(cs[i], "panel_address (server config file)")
		return "", nil
	}
	return cs[i].ID, o.settings.Set(ctx, "panel_address", settings.PanelIP+":"+cs[i].New)
}

// serverFileDeclares says whether the bound server config file mentions
// key. It reads the newest plan's file from the local clone, no fetch; when
// that cannot be read it says yes, which only means "named, not rewritten".
func (o *Orchestrator) serverFileDeclares(ctx context.Context, key string) bool {
	b, err := o.ServerConfigBinding(ctx)
	if err != nil {
		return true
	}
	if b.Repo == "" {
		return false
	}
	ps, err := o.ServerPlans(ctx, 1)
	if err != nil || len(ps) == 0 {
		return true
	}
	text := ps[0].File
	if text == "" {
		dir := filepath.Join(o.cfg.DataDir, "repos", "serverconfig")
		r := git.Repo{Dir: dir, Root: filepath.Join(o.cfg.DataDir, "repos"), URL: b.Repo, Branch: b.Branch}
		data, err := r.ReadFile(ctx, ps[0].Commit, cmp.Or(b.Path, serverconfig.DefaultPath))
		if err != nil {
			return true
		}
		text = string(data)
	}
	return strings.Contains(text, key)
}

// addressProblems keeps the two problems per change in step with the row:
// amber while it is held, red while a zone of a runnable change failed in
// the sync that just ran (synced; err is that sync's result). Without a
// sync only holds and closed changes are looked at. A sync that failed
// before it reached any zone says nothing about the zones: red stays as it
// is. Server level problems: only the admin sees them, so zone names and
// the connector's words are fine here; record names never are.
func (o *Orchestrator) addressProblems(ctx context.Context, err error, synced bool, fails typedFails) {
	cs, rerr := o.AddressChanges(ctx)
	if rerr != nil {
		return
	}
	live := map[string]bool{}
	var ze *dnscap.ZoneError
	zoneKnown := err == nil || errors.As(err, &ze)
	for _, c := range cs {
		if !c.open() {
			continue
		}
		live["."+c.ID] = true
		if c.Hold != "" {
			o.clearProblem(ctx, addrMoveAlert+c.ID)
			o.openProblem(ctx, addrHoldAlert+c.ID, SevWarning, o.holdText(ctx, c))
			continue
		}
		o.clearProblem(ctx, addrHoldAlert+c.ID)
		if !synced {
			continue
		}
		var parts []string
		for _, z := range c.Zones {
			if why := fails.zone[z]; why != "" {
				parts = append(parts, z+": "+why)
			} else if es := zoneErrs(err, z); len(es) > 0 {
				parts = append(parts, z+": "+o.syncBanner(ctx, errors.Join(es...)))
			}
		}
		if why := fails.panel[c.ID]; why != "" {
			parts = append(parts, why)
		}
		if len(parts) == 0 && !zoneKnown {
			continue
		}
		if len(parts) == 0 {
			o.clearProblem(ctx, addrMoveAlert+c.ID)
			continue
		}
		o.openProblem(ctx, addrMoveAlert+c.ID, SevCritical,
			fmt.Sprintf("The address changed from %s to %s and its records did not all move. %s", c.Old, c.New, strings.Join(parts, "; ")))
	}
	for _, kind := range []string{"address.move", "address.hold"} {
		o.sweep(ctx, kind, func(rest string) bool { return live[rest] })
	}
}

// holdText is what a held change tells the admin.
func (o *Orchestrator) holdText(ctx context.Context, c AddressChange) string {
	if c.Hold == HoldUnverified {
		return fmt.Sprintf("The address changed from %s to %s. %s", c.Old, c.New, c.ProbeText())
	}
	if c.Hold != HoldShared {
		return fmt.Sprintf("The address changed from %s to %s. Managed records wait for you.", c.Old, c.New)
	}
	who := "another node"
	if n, err := o.store.Nodes.Get(ctx, c.HoldNode); err == nil {
		who = "node " + n.Name
	}
	return fmt.Sprintf("The address changed from %s to %s, but %s uses one of them. Records wait until it is settled.", c.Old, c.New, who)
}

// retryAddress is retryDNS's address part: it shows holds without waiting
// for a sync, and says whether a runnable change wants a sync although
// none failed (idle: none ended for dnsRetryEvery, which is also the first
// tick after a restart).
func (o *Orchestrator) retryAddress(idle bool) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	o.addressProblems(ctx, nil, false, typedFails{})
	return idle && len(o.runnableChanges(ctx)) > 0
}
