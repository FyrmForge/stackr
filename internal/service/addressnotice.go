package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/mailtmpl"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// addressnotice.go tells people about the address: the info notice for a
// finished move, the mail to server admins, the typed address hints, the
// "nothing answers there" warning, and the read only plan for switching a
// node from Fixed to Automatic. The watch (addresswatch.go) and the moves
// (addressmove.go) raise the rest of the alert.address.* problems.

const (
	// noticeLife is how long a finished change's notice stays on its own.
	noticeLife = 24 * time.Hour
	// closedEvery is how often the cluster map is read for the closed
	// warning; the probe behind it caches for a minute anyway.
	closedEvery = 5 * time.Minute

	addressNotesKey = "address.notices"
	auditAddrKeep   = "address.keep_typed"

	// Address modes as the node outputs say them.
	AddressAutomatic = "automatic"
	AddressFixed     = "fixed"
	AddressOff       = "off" // stackr does not follow the node's address
)

func addrChangedAlert(id string) string { return "alert.address.changed." + id }
func addrTypedAlert(id string) string   { return "alert.address.typed." + id }
func addrClosedAlert(id string) string  { return "alert.address.closed." + id }

// addressNotes is the settings row address.notices: which mails went out
// (so a restart sends none twice) and the typed addresses an admin said to
// keep, by node id.
type addressNotes struct {
	Mailed []string          `json:"mailed,omitempty"`
	Kept   map[string]string `json:"kept,omitempty"`
	// KeptWrong is a typed address kept while the internet saw another one
	// (a load balancer, a relay): it hides the red problem, apart from Kept.
	KeptWrong map[string]string `json:"kept_wrong,omitempty"`
}

// addrNoteMu guards every read-modify-write of address.notices.
// ponytail: one lock for all panels in a process (tests run several); the
// row is tiny and written rarely.
var addrNoteMu sync.Mutex

func (o *Orchestrator) loadNotes(ctx context.Context) (addressNotes, error) {
	var n addressNotes
	v, ok, err := o.store.Settings.Get(ctx, addressNotesKey)
	if err != nil || !ok || v == "" {
		return n, err
	}
	return n, json.Unmarshal([]byte(v), &n)
}

// editNotes runs fn on the row under the lock and saves it when fn says it
// changed.
func (o *Orchestrator) editNotes(ctx context.Context, fn func(*addressNotes) bool) error {
	addrNoteMu.Lock()
	defer addrNoteMu.Unlock()
	n, err := o.loadNotes(ctx)
	if err != nil {
		return err
	}
	if !fn(&n) {
		return nil
	}
	b, err := json.Marshal(n)
	if err != nil {
		return err
	}
	return o.store.Settings.Set(ctx, addressNotesKey, string(b))
}

// addressNotices is one pass of everything above. It runs after each watch
// pass and each records sync, one at a time: an older pass writing last would
// clear a problem a newer one opened. A call that finds a pass going leaves
// one more to it and returns, so a slow node never holds up the watch.
func (o *Orchestrator) addressNotices(ctx context.Context) {
	o.addr.note.Do(func() {
		ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
		defer cancel()
		o.noticePass(ctx)
	})
}

func (o *Orchestrator) noticePass(ctx context.Context) {
	cs, err := o.AddressChanges(ctx)
	if err != nil {
		return
	}
	ns, err := o.store.Nodes.List(ctx)
	if err != nil {
		return
	}
	now := o.addrNow()
	o.changeNotices(ctx, cs, now)
	o.typedNotices(ctx, ns)
	o.closedNotices(ctx, ns, now)
	o.pruneNotes(ctx)
	o.refreshDNSProblem(ctx) // a change that waits, or stopped waiting, shows in the banner
}

// moveCounts is what a change moved and what it left alone.
func moveCounts(c AddressChange) (moved, left int) {
	for _, z := range c.Done {
		moved += len(z.Moved)
		left += len(z.Left)
	}
	return moved, left + len(c.Files)
}

// changedText is the notice and the mail's first line.
func changedText(c AddressChange) string {
	moved, left := moveCounts(c)
	s := fmt.Sprintf("Address changed from %s to %s. %s moved.", c.Old, c.New, plural(moved, "record"))
	if left > 0 {
		s = strings.TrimSuffix(s, ".") + fmt.Sprintf(", %d not moved.", left)
	}
	return s
}

// changeNotices opens the info notice of each finished change that moved
// something and drops it after a day or on dismiss; it also sends the two
// mails a change can cause.
func (o *Orchestrator) changeNotices(ctx context.Context, cs []AddressChange, now time.Time) {
	for _, c := range cs {
		key := addrChangedAlert(c.ID)
		finished := c.DoneAt != nil && !c.Dismissed && now.Sub(*c.DoneAt) < noticeLife
		if finished {
			// the pass may have read the change before an admin dismissed it
			cur, err := o.AddressChanges(ctx)
			if err != nil {
				continue
			}
			if i := slices.IndexFunc(cur, func(x AddressChange) bool { return x.ID == c.ID }); i < 0 || cur[i].Dismissed {
				o.clearProblem(ctx, key)
				continue
			}
		}
		moved, left := moveCounts(c)
		switch {
		case finished && moved > 0:
			o.openProblem(ctx, key, SevInfo, changedText(c))
		default:
			o.clearProblem(ctx, key)
		}
		if finished && moved+left > 0 { // nothing moved and nothing left behind: no mail; its row stays
			o.mailAdmins(ctx, "changed:"+c.ID,
				o.addressMail(ctx, "/-/admin/domains", "Open domains", "Your server's address changed",
					changedText(c),
					"Some visitors may reach the old address for a few more minutes, until their DNS cache runs out.",
					o.leftText(c)))
		}
		if c.open() && c.Hold != "" && now.Sub(c.At) >= heldMailAfter { // short holds are normal: a node found a pass later, a router starting
			o.mailAdmins(ctx, "held:"+c.ID,
				o.addressMail(ctx, "/-/admin/domains?change="+c.ID, "Move now", "Your server's address changed and waits for you",
					o.heldMailText(ctx, c),
					"The button opens the domains page at this change, where Move now asks first."))
		}
	}
}

// heldMailAfter is how long a change waits before its mail goes.
const heldMailAfter = 15 * time.Minute

// heldMailText is the mail's first paragraph for a held change: why it waits.
func (o *Orchestrator) heldMailText(ctx context.Context, c AddressChange) string {
	switch c.Hold {
	case HoldUnverified:
		return fmt.Sprintf("The address changed from %s to %s. %s", c.Old, c.New, c.ProbeText())
	case HoldShared:
		who := "another node"
		if n, err := o.store.Nodes.Get(ctx, c.HoldNode); err == nil {
			who = "node " + n.Name
		}
		return fmt.Sprintf("stackr found the new address %s in place of %s, but %s still uses one of them. Managed records wait until you press Move now.", c.New, c.Old, who)
	}
	return fmt.Sprintf("stackr found the new address %s in place of %s, but only one source says so. Managed records wait until you press Move now.", c.New, c.Old)
}

// leftText is the paragraph about what a finished change did not move.
func (o *Orchestrator) leftText(c AddressChange) string {
	_, left := moveCounts(c)
	if left == 0 {
		return ""
	}
	return plural(left, "record") + " outside what stackr manages or declared in a stack file stayed at " + c.Old + ". Change them where they live."
}

// serverAdmins are the users who may read and act on server mail.
func (o *Orchestrator) serverAdmins(ctx context.Context) []store.User {
	all, err := o.users.List(ctx)
	if err != nil {
		return nil
	}
	return slices.DeleteFunc(all, func(u store.User) bool { return !u.Admin() || !u.Active || u.Email == "" })
}

// mailAdmins sends m once, ever, to every enabled server admin: flag is kept
// in the notes row so a restart does not send it again. Nothing is sent, and
// nothing kept, while account mail is off or nobody could be mailed.
func (o *Orchestrator) mailAdmins(ctx context.Context, flag string, m mailtmpl.Mail) {
	if !o.MailOn(ctx) {
		return
	}
	// claim the flag under the lock, send outside it, give it back when
	// nothing went out
	claimed := false
	if err := o.editNotes(ctx, func(n *addressNotes) bool {
		if claimed = !slices.Contains(n.Mailed, flag); claimed {
			n.Mailed = append(n.Mailed, flag)
		}
		return claimed
	}); err != nil || !claimed {
		return
	}
	sent := false
	for _, u := range o.serverAdmins(ctx) {
		sent = o.sendMail(ctx, mailAddr(u.Name, u.Email), "address", m) || sent
	}
	if sent {
		return
	}
	if err := o.editNotes(ctx, func(n *addressNotes) bool {
		n.Mailed = slices.DeleteFunc(n.Mailed, func(f string) bool { return f == flag })
		return true
	}); err != nil {
		slog.Warn("address: mail flag not given back", "err", err)
	}
}

// typedNotices raises the hint on each typed node behind a router: info
// while the typed address is what was found (or nothing was found yet), red
// plus one mail when the internet sees another.
func (o *Orchestrator) typedNotices(ctx context.Context, ns []store.Node) {
	for _, n := range ns {
		key := addrTypedAlert(n.ID)
		t, err := netip.ParseAddr(n.PublicIP)
		if n.Status == node.StatusPending || n.AddressOff || err != nil || !t.Is4() {
			o.clearProblem(ctx, key)
			continue
		}
		found, differs, behind := o.typedDiffers(ctx, n)
		// read after the slow typedDiffers: a keep pressed meanwhile counts
		notes, err := o.loadNotes(ctx)
		if err != nil {
			slog.Warn("address: notices row unreadable", "err", err)
			return
		}
		switch {
		case !behind:
			o.clearProblem(ctx, key)
		case differs && notes.KeptWrong[n.ID] == t.String():
			o.clearProblem(ctx, key)
		case differs:
			msg := fmt.Sprintf("%s's typed address is %s, but the internet sees %s.", n.Name, t, found)
			o.openProblem(ctx, key, SevCritical, msg)
			o.mailAdmins(ctx, "typed:"+n.ID+":"+t.String()+":"+found,
				o.addressMail(ctx, "/-/admin/nodes?drawer=node:"+n.ID+"&tab=network", "Open node", n.Name+"'s typed address differs from what the internet sees",
					msg,
					"Records made from the typed address point at "+t.String()+". Switch the node to Automatic on its network tab and stackr follows the address from then on, or keep the typed address if it is a load balancer or a relay."))
		case notes.Kept[n.ID] == t.String():
			o.clearProblem(ctx, key)
		default:
			o.openProblem(ctx, key, SevInfo, n.Name+"'s address is typed in. Switch to Automatic so stackr follows changes.")
		}
	}
}

// KeepTypedAddress (server admin) says a node's typed address is meant: the
// hint stays away for that node and that value. Pressed while the internet
// sees another address (a load balancer, a relay), it also keeps the red
// problem away for that value; an address kept while it matched goes red when
// it stops matching. A new typed value brings both back.
func (o *Orchestrator) KeepTypedAddress(ctx context.Context, by *Principal, ref string) error {
	if err := nodeAdmin(by); err != nil {
		return err
	}
	n, err := o.nodeByRef(ctx, ref)
	if err != nil {
		return err
	}
	if n.AddressOff {
		return errs.Conflictf("%s is not watched: there is nothing to keep", n.Name)
	}
	if n.PublicIP == "" {
		return errs.Conflictf("%s is on Automatic: there is no typed address to keep", n.Name)
	}
	_, differs, _ := o.typedDiffers(ctx, n)
	err = o.editNotes(ctx, func(a *addressNotes) bool {
		if a.Kept == nil {
			a.Kept = map[string]string{}
		}
		a.Kept[n.ID] = n.PublicIP
		if differs { // the red problem has its own flag: it comes back if the match is lost later
			if a.KeptWrong == nil {
				a.KeptWrong = map[string]string{}
			}
			a.KeptWrong[n.ID] = n.PublicIP
		}
		return true
	})
	if err != nil {
		return err
	}
	defer o.dropSnapshot()
	if err := securitylog.New(o.store.SecurityEvents).Append(ctx, securitylog.Event{
		Action: auditAddrKeep, ActorID: by.User.ID, KeyID: by.KeyID, TargetKind: "node", TargetID: n.ID, Detail: n.PublicIP,
	}); err != nil {
		slog.Error("audit", "action", auditAddrKeep, "error", err.Error())
	}
	o.clearProblem(ctx, addrTypedAlert(n.ID))
	o.detach(ctx, o.addressNotices) // opens it again if the match was lost meanwhile
	return nil
}

// closedNotices warns about a found address nothing answers on from outside
// (a carrier NAT, a router that forwards nowhere). It reads the cluster map,
// whose probe is the one the ingress switch uses, at most every closedEvery;
// a node with no ingress is never probed, so it never gets the claim.
func (o *Orchestrator) closedNotices(ctx context.Context, ns []store.Node, now time.Time) {
	cand := map[string]string{} // node id to the found address
	for _, n := range ns {
		if n.Status == node.StatusPending || n.AddressOff || n.PublicIP != "" || n.FoundIP == "" {
			continue
		}
		if a := o.nodeAddress(ctx, n); a.From == addrFound {
			cand[n.ID] = n.FoundIP
		}
	}
	o.sweep(ctx, "address.closed", func(rest string) bool { _, ok := cand[strings.TrimPrefix(rest, ".")]; return ok })
	if len(cand) == 0 {
		return
	}
	// the cache is the probe's own sync.Map; this key never meets a url
	if v, ok := o.probeCache.Load("address.closed"); ok && now.Sub(v.(cachedProbe).at) < closedEvery {
		return
	}
	m, err := o.ClusterMap(ctx)
	if err != nil {
		return
	}
	o.probeCache.Store("address.closed", cachedProbe{at: now})
	o.applyClosed(ctx, m, cand)
}

// applyClosed opens the closed problem on each candidate the probe says
// nothing answers for, and clears it on the others. Only a sure probe that
// nobody answered counts.
func (o *Orchestrator) applyClosed(ctx context.Context, m ClusterMap, cand map[string]string) {
	for _, c := range m.Nodes {
		ip, ok := cand[c.ID]
		if !ok {
			continue
		}
		// NoForward is also set when the router forwards to another node, or
		// when an unsure probe was answered by one: neither is "nothing answers"
		quiet := slices.ContainsFunc(m.Networks, func(n ClusterNet) bool { return n.ID == c.Net && (n.Unsure || n.Forward != "") })
		if !c.NoForward || quiet {
			o.clearProblem(ctx, addrClosedAlert(c.ID))
			continue
		}
		o.openProblem(ctx, addrClosedAlert(c.ID), SevWarning, fmt.Sprintf("%s was found at %s, but nothing answers there from outside.", c.Name, ip))
	}
}

// pruneNotes forgets mail flags and kept addresses of changes and nodes that
// are gone.
func (o *Orchestrator) pruneNotes(ctx context.Context) {
	err := o.editNotes(ctx, func(a *addressNotes) bool {
		// read under the notes lock: a pass that started earlier must not
		// prune the flag of a change another pass mailed meanwhile
		cs, err := o.AddressChanges(ctx)
		if err != nil {
			return false
		}
		ns, err := o.store.Nodes.List(ctx)
		if err != nil {
			return false
		}
		live := map[string]bool{}
		for _, c := range cs {
			live[c.ID] = true
		}
		for _, n := range ns {
			live[n.ID] = true
		}
		before := len(a.Mailed) + len(a.Kept) + len(a.KeptWrong)
		a.Mailed = slices.DeleteFunc(a.Mailed, func(f string) bool {
			parts := strings.SplitN(f, ":", 3)
			return len(parts) < 2 || !live[parts[1]]
		})
		for _, m := range []map[string]string{a.Kept, a.KeptWrong} {
			for id := range m {
				if !live[id] {
					delete(m, id)
				}
			}
		}
		return len(a.Mailed)+len(a.Kept)+len(a.KeptWrong) != before
	})
	if err != nil {
		slog.Warn("address: notices row not pruned", "err", err)
	}
}

// AddressChangesFor is the changes as one org may see them: only the zones
// its own connectors manage (the same rule as DNSSyncErrorFor), and no
// nodes, evidence or stack file names, which can name other orgs' hosts. A
// change with nothing of the org's in it is left out. nil = the server's
// whole view.
func (o *Orchestrator) AddressChangesFor(ctx context.Context, orgID *string) ([]AddressChange, error) {
	cs, err := o.AddressChanges(ctx)
	if err != nil || orgID == nil {
		return cs, err
	}
	zs, err := o.dns.All(ctx)
	if err != nil {
		return nil, err
	}
	mine := map[string]bool{}
	for _, z := range zs {
		if z.OrgID != nil && *z.OrgID == *orgID {
			mine[z.Name] = true
		}
	}
	out := []AddressChange{}
	for _, c := range cs {
		v := AddressChange{ID: c.ID, Old: c.Old, New: c.New, At: c.At, Hold: c.Hold, DoneAt: c.DoneAt, Dismissed: c.Dismissed}
		for _, z := range c.Zones {
			if mine[z] {
				v.Zones = append(v.Zones, z)
			}
		}
		for _, d := range c.Done {
			if mine[d.Zone] {
				v.Done = append(v.Done, d)
			}
		}
		if len(v.Zones)+len(v.Done) > 0 {
			out = append(out, v)
		}
	}
	return out, nil
}

// AddressPlan is what switching a node from Fixed to Automatic does to the
// records, read only: they follow from the typed address to the found one.
type AddressPlan struct {
	Node string `json:"node"`
	// Typed is the address the records point at now: the typed one, or for an
	// Off node the one its held records still have. "" = none: no A record follows.
	Typed string `json:"typed"`
	Found string `json:"found"` // "" = nothing found yet: the records move once something is
	// Off: the node is not watched and has nothing typed; switching it moves
	// no record. With Typed "" and Off false it is Automatic already.
	// Watched is false for a node stackr does not follow (Off, or Fixed from
	// before the upgrade): clearing its typed address leaves it Off.
	Off     bool `json:"off"`
	Watched bool `json:"watched"`
	// Zones are the records that would move, by zone; Foreign marks the
	// ones stackr did not make.
	Zones []AddressPlanZone `json:"zones"`
	// Left are the records outside what a connector manages, Files the ones
	// a stack file declares: they stay at the typed address.
	Left  []AddressPlanRecord `json:"left"`
	Files []string            `json:"files"`
	// Unread are the zones whose provider did not answer.
	Unread []string `json:"unread"`
	// Others are the other addresses the node's records hold (not Typed, not
	// Found): those records are rewritten to the found address too, once it
	// is proven or confirmed. Never null.
	Others []string `json:"others"`
}

// AddressPlanZone is one zone's records that would move.
type AddressPlanZone struct {
	Zone    string              `json:"zone"`
	Records []AddressPlanRecord `json:"records"`
}

// AddressPlanRecord is one A record.
type AddressPlanRecord struct {
	Host    string `json:"host"`
	Type    string `json:"type"`
	Foreign bool   `json:"foreign"`
}

// leavingAddress is the IPv4 a node's records point at now, for a node that
// is Fixed or Off ("" = none, or the node is Automatic already): the typed
// IPv4; else, only when the node has no IPv4 of its own, the A value of
// stackr's own records for the hosts it serves (the most common one, ties
// sorted). Records held while the node had no address live on at that value.
// An error is never read as none: the first find would move them untested.
func (o *Orchestrator) leavingAddress(ctx context.Context, n store.Node) (string, error) {
	if t, err := netip.ParseAddr(n.PublicIP); err == nil {
		if t.Is4() {
			return t.String(), nil
		}
		return "", nil
	}
	if !n.AddressOff || o.nodeAddress(ctx, n).V4.IsValid() {
		return "", nil
	}
	f, err := o.recordFacts(ctx)
	if err != nil {
		return "", err
	}
	return topValue(f.values(n.ID, "A"), nil), nil
}

// recordFacts is stackr's stored records and the hosts each node serves (the
// panel name too, on the default ingress), read once for any number of nodes.
// No zones: nothing is held and hosts is empty.
type recordFacts struct {
	zones []store.DNSDomain
	rows  []store.DNSRecord
	hosts map[string][]string // node id -> hosts
}

func (o *Orchestrator) recordFacts(ctx context.Context) (recordFacts, error) {
	var f recordFacts
	zones, err := o.dns.All(ctx)
	if err != nil || len(zones) == 0 {
		return f, err
	}
	rows, err := o.dns.Records(ctx)
	if err != nil {
		return f, err
	}
	served, nodes, err := o.servedBy(ctx, "", "")
	if err != nil {
		return f, err
	}
	def, err := o.DefaultIngress(ctx)
	if err != nil {
		return f, err
	}
	f = recordFacts{zones: zones, rows: rows, hosts: map[string][]string{}}
	for i, d := range served {
		f.hosts[nodes[i]] = append(f.hosts[nodes[i]], d.Host)
	}
	if p := o.panelDomain(ctx); p != "" {
		f.hosts[def] = append(f.hosts[def], p)
	}
	return f, nil
}

// values counts the typ records' values on the hosts node id serves.
func (f recordFacts) values(id, typ string) map[string]int {
	count := map[string]int{}
	for _, h := range f.hosts[id] {
		z, ok := dnscap.ZoneOf(h, f.zones)
		if !ok {
			continue
		}
		name := dnscap.Name(h, z.Name)
		for _, r := range f.rows {
			if r.Type == typ && r.Zone == z.Name && strings.EqualFold(r.Name, name) {
				count[r.Value]++
			}
		}
	}
	return count
}

// recordsAt is the addresses a node's records hold now, from stackr's own
// rows: the distinct A values, sorted; only without any A, the AAAA ones.
// Never nil.
func (f recordFacts) recordsAt(id string) []string {
	vs := f.values(id, "A")
	if len(vs) == 0 {
		vs = f.values(id, "AAAA")
	}
	return nonNil(slices.Sorted(maps.Keys(vs)))
}

// PlanAutomaticAddress (server admin) lists what moves when node ref goes
// from its typed address to Automatic. Nothing is written.
func (o *Orchestrator) PlanAutomaticAddress(ctx context.Context, by *Principal, ref string) (AddressPlan, error) {
	if err := nodeAdmin(by); err != nil {
		return AddressPlan{}, err
	}
	n, err := o.nodeByRef(ctx, ref)
	if err != nil {
		return AddressPlan{}, err
	}
	p := AddressPlan{Node: n.Name, Zones: []AddressPlanZone{}, Left: []AddressPlanRecord{}, Files: []string{}, Unread: []string{}, Others: []string{}}
	p.Off, p.Watched = n.AddressOff && n.PublicIP == "", !n.AddressOff
	from, err := o.leavingAddress(ctx, n)
	if err != nil {
		return p, err
	}
	if from == "" {
		return p, nil // nothing typed (or an IPv6 one), no records held: no A record follows
	}
	p.Typed = from
	after := n // as it is once switched: an IPv4 of its own comes before a found one
	after.PublicIP, after.AddressOff = "", false
	if a := o.nodeAddress(ctx, after); a.V4.IsValid() {
		p.Found = a.V4.String()
	}
	rf, err := o.recordFacts(ctx)
	if err != nil {
		return p, err
	}
	for _, a := range rf.recordsAt(n.ID) {
		if a != p.Typed && a != p.Found {
			p.Others = append(p.Others, a)
		}
	}
	zones, err := o.dns.All(ctx)
	if err != nil {
		return p, err
	}
	rows, err := o.dns.Records(ctx)
	if err != nil {
		return p, err
	}
	plan, err := o.addressPolicy(ctx)
	if err != nil {
		return p, err
	}
	excluded := plan.excluded
	if p.Files, err = o.planFiles(ctx, plan, zones, p.Typed); err != nil {
		return p, err
	}
	for _, z := range zones {
		recs, ok := o.planLive(ctx, z, p.Typed)
		if !ok {
			p.Unread = append(p.Unread, z.Name)
			continue
		}
		pz := AddressPlanZone{Zone: z.Name}
		for _, r := range recs {
			rec := AddressPlanRecord{Host: zoneHost(r.Name, z.Name), Type: "A", Foreign: !ownedRow(rows, z, r)}
			if !rec.Foreign && !excluded[canonHost(rec.Host)] && dnscap.InScope(z, r.Name) {
				pz.Records = append(pz.Records, rec)
			} else {
				p.Left = append(p.Left, rec)
			}
		}
		if len(pz.Records) > 0 {
			p.Zones = append(p.Zones, pz)
		}
	}
	return p, nil
}

// planLive is the live A records at addr in zone z; false when the provider
// could not be read.
func (o *Orchestrator) planLive(ctx context.Context, z store.DNSDomain, addr string) ([]libdns.RR, bool) {
	c, err := o.store.Connectors.Get(ctx, z.ConnectorID)
	if err != nil {
		return nil, false
	}
	pr, err := o.dnsOf(c)
	if err != nil {
		return nil, false
	}
	live, err := o.dns.Live(ctx, z.ConnectorID, pr, z.Name)
	if err != nil {
		return nil, false
	}
	return slices.DeleteFunc(live, func(r libdns.RR) bool { return r.Type != "A" || !dnscap.SameValue("A", r.Data, addr) }), true
}

// Exclude private hosts even when a previously adopted public record survives
// a cutover. The preview and the write both use the current ingress decision.
func excludedAddressHosts(plan HostPlan, held []string) map[string]bool {
	out := map[string]bool{}
	for h, p := range plan.Hosts {
		if p.Private || !p.PublicRecords {
			out[h] = true
		}
	}
	for h := range plan.Unknown {
		out[h] = true
	}
	if plan.Panel != nil {
		out[plan.Panel.Host] = true
	}
	for _, h := range held {
		out[canonHost(h)] = true
	}
	return out
}

// ownedRow includes explicit adoptions in the current managed zone.
func ownedRow(rows []store.DNSRecord, z store.DNSDomain, r libdns.RR) bool {
	return slices.ContainsFunc(rows, func(x store.DNSRecord) bool {
		return x.Zone == z.Name && x.DNSDomainID != nil && *x.DNSDomainID == z.ID && strings.EqualFold(x.Name, r.Name) && x.Type == "A" && dnscap.SameValue("A", x.Value, r.Data)
	})
}

// planFiles names the custom A records at addr that a stack file declares:
// a move would be fought by the next apply of the file, so it leaves them.
func (o *Orchestrator) planFiles(ctx context.Context, plan addressPolicy, zones []store.DNSDomain, addr string) ([]string, error) {
	ds, err := o.domains.List(ctx)
	if err != nil {
		return nil, err
	}
	out := []string{}
	names := make([]string, len(zones))
	for i, z := range zones {
		names[i] = z.Name
	}
	probe := []AddressChange{{Old: addr, Zones: names}}
	for _, d := range ds {
		if len(d.Records) == 0 || strings.HasPrefix(d.Host, "*.") {
			continue
		}
		src, err := o.tileSource(ctx, d.TileID)
		if err != nil {
			return nil, err
		}
		for _, r := range d.Records {
			host := dnscap.CustomFQDN(r.Name, d.Host)
			z, ok := dnscap.ZoneOf(host, zones)
			if !ok || !dnscap.MayUse(z, src.org) {
				continue
			}
			if plan.excluded[canonHost(d.Host)] || holdCustomRecord(plan.HostPlan, d.Host, host, r) {
				plan.excluded[canonHost(host)] = true
				continue
			}
			if _, ok := movedTo(plan, probe, z, host, r); ok && src.file != "" {
				plan.excluded[canonHost(host)] = true
				out = append(out, fmt.Sprintf("%s A (%s)", host, src.file))
			}
		}
	}
	return out, nil
}

// addressLink is where an address.* problem is fixed: the node's network
// tab, or the domains page for the changes. ok is false once its node or
// change is gone.
func (o *Orchestrator) addressLink(ctx context.Context, rest string, nodes map[string]bool) (href, text string, ok bool) {
	kind, id, _ := strings.Cut(rest, ".")
	switch kind {
	case "typed", "closed", "disagree": // typed.<node id>, closed.<node id>, disagree.<node id>
		return "?drawer=node:" + id + "&tab=network", "Open node", nodes[id]
	case "changed", "move", "hold": // changed.<change id>, move.<change id>, hold.<change id>
		cs, err := o.AddressChanges(ctx)
		gone := err == nil && !slices.ContainsFunc(cs, func(c AddressChange) bool { return c.ID == id })
		return "/-/admin/domains", "Open domains", !gone
	}
	return "/-/admin/domains", "Open domains", true // lookup
}

// addressFields are a node's address as the outputs show it: Automatic,
// Fixed or Off (nothing typed and not watched), what the watch found and
// when, and the address stackr writes to records (not the one they hold:
// recordFacts.recordsAt says that). Fixed on a node that is not
// watched is told apart by NodeOut.AddressWatched.
func (o *Orchestrator) addressFields(ctx context.Context, n store.Node) (mode, found string, at *time.Time, effective string) {
	switch {
	case n.PublicIP != "":
		mode = AddressFixed
	case n.AddressOff:
		mode = AddressOff
	default:
		mode = AddressAutomatic
	}
	// the address the records get (nodeAddrs): an IPv6 only while that is on
	a := o.nodeAddress(ctx, n)
	switch {
	case a.V4.IsValid():
		effective = a.V4.String()
	case a.V6.IsValid() && o.ipv6On(ctx):
		effective = a.V6.String()
	}
	return mode, n.FoundIP, n.FoundAt, effective
}

// nodeAddressWord is the node's address as the server file says it: the typed
// address, else automatic or off.
func nodeAddressWord(n store.Node) string {
	switch {
	case n.PublicIP != "":
		return n.PublicIP
	case n.AddressOff:
		return AddressOff
	}
	return AddressAutomatic
}

// onlyIPv6 is noIPv4Yet for the node's own addresses, whether or not IPv6
// records are on (EffectiveIP is only what stackr writes).
func (o *Orchestrator) onlyIPv6(ctx context.Context, n store.Node, mode string) bool {
	a, eff := o.nodeAddress(ctx, n), ""
	if a.V4.IsValid() {
		eff = a.V4.String()
	} else if a.V6.IsValid() {
		eff = a.V6.String()
	}
	return noIPv4Yet(mode, eff)
}

// noIPv4Yet: an Automatic node whose records point at an IPv6 address only,
// so no IPv4 was found yet (a found address is always IPv4).
func noIPv4Yet(mode, effective string) bool {
	a, err := netip.ParseAddr(effective)
	return mode == AddressAutomatic && err == nil && a.Is6() && !a.Is4In6()
}

// AddressChangeOut is a change as the API and the CLI show it: node names
// instead of ids, and the records counted.
type AddressChangeOut struct {
	ID        string           `json:"id"`
	Old       string           `json:"old"`
	New       string           `json:"new"`
	At        time.Time        `json:"at"`
	Nodes     []string         `json:"nodes"`
	Hold      string           `json:"hold"` // "", "one_source" (Move now) or "shared"
	HoldNode  string           `json:"hold_node,omitempty"`
	Zones     []string         `json:"zones"` // zones still to do
	Moved     int              `json:"moved"`
	NotMoved  int              `json:"not_moved"`
	Done      []AddressZoneOut `json:"done"`
	Files     []string         `json:"files"`
	DoneAt    *time.Time       `json:"done_at"`
	Dismissed bool             `json:"dismissed"`
	Summary   string           `json:"summary"`
	// State is "moving", "partly" (some zones moved, one could not be updated), "failed" (nothing could be done), "waits_you", "waits_node" or "done"; Why
	// says it in a sentence (empty while moving or done); Error is why the
	// records could not be updated when failed.
	State string `json:"state"`
	Why   string `json:"why,omitempty"`
	Error string `json:"error,omitempty"`
	// CanMove: Move now is offered, MoveWarn says what it also does.
	// CanDismiss: Dismiss is offered; Abandons: it leaves records that have
	// not moved at the old address.
	CanMove    bool   `json:"can_move"`
	MoveWarn   string `json:"move_warn,omitempty"`
	CanDismiss bool   `json:"can_dismiss"`
	Abandons   bool   `json:"abandons"`
}

// AddressZoneOut is one zone's finished move.
type AddressZoneOut struct {
	Zone  string              `json:"zone"`
	Moved []AddressPlanRecord `json:"moved"`
	Left  []AddressPlanRecord `json:"left"`
}

// ListAddressChanges (server admin) is the changes the watch recorded, newest
// last.
func (o *Orchestrator) ListAddressChanges(ctx context.Context, by *Principal) ([]AddressChangeOut, error) {
	if err := nodeAdmin(by); err != nil {
		return nil, err
	}
	cs, err := o.AddressChanges(ctx)
	if err != nil {
		return nil, err
	}
	names, offline := map[string]string{}, map[string]bool{}
	if ns, err := o.store.Nodes.List(ctx); err == nil {
		for _, n := range ns {
			names[n.ID] = n.Name
			offline[n.ID] = n.Status == node.StatusOffline
		}
	}
	name := func(id string) string {
		if n, ok := names[id]; ok {
			return n
		}
		return id
	}
	out := make([]AddressChangeOut, 0, len(cs))
	for _, c := range cs {
		v := AddressChangeOut{ID: c.ID, Old: c.Old, New: c.New, At: c.At, Nodes: []string{}, Hold: c.Hold, Zones: nonNil(c.Zones),
			Done: []AddressZoneOut{}, Files: nonNil(c.Files), DoneAt: c.DoneAt, Dismissed: c.Dismissed}
		for _, id := range c.Nodes {
			v.Nodes = append(v.Nodes, name(id))
		}
		if c.HoldNode != "" {
			v.HoldNode = name(c.HoldNode)
		}
		_, v.NotMoved = moveCounts(c)
		for _, z := range c.Done {
			zo := AddressZoneOut{Zone: z.Zone, Moved: []AddressPlanRecord{}, Left: []AddressPlanRecord{}}
			for _, r := range z.Moved {
				zo.Moved = append(zo.Moved, AddressPlanRecord{Host: zoneHost(r.Name, z.Zone), Type: r.Type, Foreign: r.Foreign})
			}
			for _, r := range z.Left {
				zo.Left = append(zo.Left, AddressPlanRecord{Host: zoneHost(r.Name, z.Zone), Type: r.Type, Foreign: r.Foreign})
			}
			v.Done = append(v.Done, zo)
		}
		for _, z := range v.Done {
			v.Moved += len(z.Moved)
		}
		v.State, v.Why, v.Error, v.CanMove, v.MoveWarn = o.addressState(ctx, c, v.HoldNode, offline[c.HoldNode])
		v.CanDismiss, v.Abandons = !c.Dismissed && v.State != "moving", c.open()
		if c.DoneAt != nil {
			v.Summary = changedText(c)
		} else {
			v.Summary = fmt.Sprintf("Address changing from %s to %s.", c.Old, c.New)
		}
		out = append(out, v)
	}
	return out, nil
}

func nonNil[T any](xs []T) []T {
	if xs == nil {
		return []T{}
	}
	return xs
}
