package service

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// coalesce runs fn off the caller, one run at a time: kicks that land
// while a run is going fold into one more run after it.
type coalesce struct {
	fn          func()
	mu          sync.Mutex
	busy, again bool
	closed      bool           // Close ran: a late Kick does nothing
	wg          sync.WaitGroup // a run going; Wait is for tests
}

func (k *coalesce) isClosed() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.closed
}

// isBusy: a records sync is running or queued.
func (k *coalesce) isBusy() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.busy
}

func (k *coalesce) Kick() {
	if k.start() {
		go k.loop(k.fn)
	}
}

// Do is Kick with fn on the caller's goroutine: a caller that finds a run
// going leaves one more to it and returns at once.
func (k *coalesce) Do(fn func()) {
	if k.start() {
		k.loop(fn)
	}
}

// start says the caller has to loop; else the run going does one more.
func (k *coalesce) start() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return false
	}
	if k.busy {
		k.again = true
		return false
	}
	k.busy = true
	k.wg.Add(1)
	return true
}

func (k *coalesce) loop(fn func()) {
	defer k.wg.Done()
	for {
		fn()
		k.mu.Lock()
		if !k.again {
			k.busy = false
			k.mu.Unlock()
			return
		}
		k.again = false
		k.mu.Unlock()
	}
}

// Wait returns once no run is going.
func (k *coalesce) Wait() { k.wg.Wait() }

// Close stops new runs and waits for the one going: a Kick from a goroutine
// that outlives the shutdown starts nothing.
func (k *coalesce) Close() {
	k.mu.Lock()
	k.closed, k.again = true, false
	k.mu.Unlock()
	k.wg.Wait()
}

// dnsState is the last background records sync's failure (nil = it worked).
type dnsState struct {
	mu  sync.Mutex
	err error
	at  time.Time // when it failed
	end time.Time // when the last one ended; zero until one has run since boot

	// started counts the syncs that began; tickets holds, per node, the
	// number of the first sync that carries its saved address; failed is
	// why the last sync that carried a node's address failed.
	started uint64
	tickets map[string]uint64
	failed  map[string]string
}

// begin numbers a sync as it starts.
func (s *dnsState) begin() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started++
	return s.started
}

// finish ends sync seq: every address it carried is done, and a failure is
// kept for those nodes until a later sync works. s.mu is held.
func (s *dnsState) finish(seq uint64, err error) {
	for id, t := range s.tickets {
		if t > seq {
			continue
		}
		delete(s.tickets, id)
		if err != nil {
			if s.failed == nil {
				s.failed = map[string]string{}
			}
			s.failed[id] = named(err)
		}
	}
	if err == nil {
		clear(s.failed)
		return
	}
	for id := range s.failed { // an older reason may be solved by now
		s.failed[id] = named(err)
	}
}

// missingAddress: failed is the last sync's, and all that kept it from
// working is nodes with no address to write (only). own: node id is one.
func (s *dnsState) missingAddress(failed, id string) (only, own bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil || failed != named(s.err) {
		return false, false
	}
	return missingOnly(s.err, id)
}

func missingOnly(err error, id string) (only, own bool) {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range j.Unwrap() {
			o, mine := missingOnly(e, id)
			if !o {
				return false, false
			}
			own = own || mine
		}
		return true, own
	}
	np, ok := err.(*NoPublicIP)
	return ok, ok && np.NodeID == id
}

// addressSaved notes that node id's address was saved, before the kick: the
// sync that starts after this call carries it (one already running does not).
func (o *Orchestrator) addressSaved(id string) {
	o.dnsSync.mu.Lock()
	defer o.dnsSync.mu.Unlock()
	if o.dnsSync.tickets == nil {
		o.dnsSync.tickets = map[string]uint64{}
	}
	o.dnsSync.tickets[id] = o.dnsSync.started + 1
}

const dnsAlertKey = "alert.dns.records"

// dnsRetryEvery is how long a failed records sync waits before the tick runs it again.
const dnsRetryEvery = 5 * time.Minute

// syncDNS is the proxy push's follow-up, kicked after a run whose pushes
// landed: the records sync runs on its own, under its own time limit, so a
// slow provider never holds a proxy push or a deploy. Its failure is
// logged and kept for the DNS connectors section (DNSSyncError); the next
// push tries again.
func (o *Orchestrator) syncDNS() {
	ctx, cancel := context.WithTimeout(context.Background(), domain.Timeout)
	defer cancel()
	seq := o.dnsSync.begin()
	finished := false
	defer func() { // a sync that dies must not leave an address busy for ever
		if !finished {
			o.dnsSync.mu.Lock()
			o.dnsSync.finish(seq, errors.New("the records sync did not finish"))
			o.dnsSync.mu.Unlock()
		}
	}()
	ctx = o.withPanelFacts(ctx, true) // the outside is asked once, before the records lock
	if o.dnsOptsDue.Swap(false) {
		ctx = dnscap.WithOptionsCheck(ctx)
	}
	ctx, moveFails := o.withAddressMoves(ctx) // pending address moves ride this sync
	err := o.reconcileDNS(ctx, nil)
	if dnscap.OptionsAtRisk(err) {
		o.dnsOptsDue.Store(true) // a write may have half landed: the retry reads the records back
	}
	o.checkPanelName(ctx) // the panel's name, after every sync and the daily one
	o.addressProblems(context.Background(), err, true, moveFails)
	o.detach(context.Background(), o.addressNotices) // it may send mail: never hold the sync
	o.dnsSync.mu.Lock()
	o.dnsSync.end = time.Now()
	o.dnsSync.finish(seq, err)
	finished = true
	if err != nil {
		slog.Warn("dns: records", "err", err)
		o.dnsSync.err, o.dnsSync.at = err, time.Now()
	} else {
		o.dnsSync.err = nil
	}
	o.dnsSync.mu.Unlock()
	o.refreshDNSProblem(context.Background())
}

// refreshDNSProblem opens or closes the banner from the last sync's error
// as DNSSyncError shows it. The sync, the watch's notices and a dismissed
// change call it, so the banner follows a change that starts or stops
// waiting. dnsSync.mu is never held over its store reads.
func (o *Orchestrator) refreshDNSProblem(ctx context.Context) {
	o.dnsBanner.Lock()
	defer o.dnsBanner.Unlock()
	o.dnsSync.mu.Lock()
	err, ran := o.dnsSync.err, !o.dnsSync.end.IsZero()
	o.dnsSync.mu.Unlock()
	if !ran {
		return // no sync since boot: a banner from before stays
	}
	if err = o.shownSyncErr(ctx, err); err != nil {
		o.openProblem(ctx, dnsAlertKey, SevWarning, "DNS records are not in sync: "+o.syncBanner(ctx, err))
		return
	}
	o.clearProblem(ctx, dnsAlertKey)
}

// shownSyncErr is err as the screens show it: a node's "no public address
// yet" is left out while its new address waits for the admin (an open held
// change names it) and its records hold every host, since nothing is wrong
// with them. Any other part stays; an unreadable store hides nothing. nil
// when nothing is left.
func (o *Orchestrator) shownSyncErr(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	var parts []error
	var walk func(error)
	walk = func(e error) {
		if j, ok := e.(interface{ Unwrap() []error }); ok {
			for _, x := range j.Unwrap() {
				walk(x)
			}
			return
		}
		parts = append(parts, e)
	}
	walk(err)
	if !slices.ContainsFunc(parts, func(e error) bool { _, ok := e.(*NoPublicIP); return ok }) {
		return err
	}
	cs, cerr := o.AddressChanges(ctx)
	zones, zerr := o.dns.All(ctx)
	rows, rerr := o.dns.Records(ctx)
	if cerr != nil || zerr != nil || rerr != nil {
		return err
	}
	hasA := func(host string) bool {
		z, ok := dnscap.ZoneOf(host, zones)
		return ok && slices.ContainsFunc(rows, func(r store.DNSRecord) bool {
			return r.Type == "A" && r.Zone == z.Name && strings.EqualFold(r.Name, dnscap.Name(host, z.Name))
		})
	}
	var kept []error
	for _, e := range parts {
		np, ok := e.(*NoPublicIP)
		waits := ok && len(np.Hosts) > 0 && slices.ContainsFunc(cs, func(c AddressChange) bool {
			return c.open() && c.Hold != "" && slices.Contains(c.Nodes, np.NodeID)
		})
		if !waits || slices.ContainsFunc(np.Hosts, func(h string) bool { return !hasA(h) }) {
			kept = append(kept, e)
		}
	}
	if len(kept) == len(parts) {
		return err
	}
	return errors.Join(kept...)
}

// retryDNS runs the records sync again once a failed one is dnsRetryEvery
// old; the 30s tick calls it, so an outage heals without a deploy. A
// runnable address change also runs one when no sync has ended for that
// long, which is also the first tick after a restart: a move that a failed
// zone or a restart left is never forgotten.
func (o *Orchestrator) retryDNS() {
	o.dnsSync.mu.Lock()
	due := o.dnsSync.err != nil && time.Since(o.dnsSync.at) >= dnsRetryEvery
	idle := time.Since(o.dnsSync.end) >= dnsRetryEvery
	o.dnsSync.mu.Unlock()
	if o.retryAddress(idle) {
		due = true
	}
	if due {
		o.dnsKick.Kick()
	}
}

// DNSSyncError is the last background records sync's failure; "" while
// the last one worked.
func (o *Orchestrator) DNSSyncError() string {
	o.dnsSync.mu.Lock()
	err := o.dnsSync.err
	o.dnsSync.mu.Unlock()
	if err = o.shownSyncErr(context.Background(), err); err == nil {
		return ""
	}
	return named(err)
}

// DNSSyncErrorFor is DNSSyncError as orgID's connectors list shows it
// (nil = the server's, all of it): an org sees only the parts about the
// domains its own connectors manage, since the rest can name other orgs'
// hosts.
func (o *Orchestrator) DNSSyncErrorFor(ctx context.Context, orgID *string) string {
	if orgID == nil {
		return o.DNSSyncError()
	}
	o.dnsSync.mu.Lock()
	err := o.dnsSync.err
	o.dnsSync.mu.Unlock()
	if err = o.shownSyncErr(ctx, err); err == nil {
		return ""
	}
	zones, zerr := o.dns.All(ctx)
	if zerr != nil {
		return ""
	}
	var mine []error
	for _, z := range zones {
		if z.OrgID != nil && *z.OrgID == *orgID {
			mine = append(mine, zoneErrs(err, z.Name)...)
		}
	}
	if len(mine) == 0 {
		return ""
	}
	return errors.Join(mine...).Error()
}

// zoneErrs is the parts of a sync's error about zone.
func zoneErrs(err error, zone string) []error {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		var out []error
		for _, x := range j.Unwrap() {
			out = append(out, zoneErrs(x, zone)...)
		}
		return out
	}
	if ze := (*dnscap.ZoneError)(nil); errors.As(err, &ze) && ze.Zone == zone {
		return []error{err}
	}
	return nil
}

// WaitDNS returns once no background records sync is running: tests read
// the zones after it.
func (o *Orchestrator) WaitDNS() { o.dnsKick.Wait() }
