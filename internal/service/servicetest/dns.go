package servicetest

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
)

// DNS is the fake DNS account every harness wires in: Zones is what each
// account lists; an account whose key is BadKey is refused like a wrong
// key. TookOver records the take-overs asked for. Appended and
// Deleted are the record calls ("zone name data"); Overlap is set when two
// calls were ever inside one zone at once.
type DNS struct {
	mu        sync.Mutex
	Zones     []service.DNSZone
	TookOver  []string
	Opened    []service.DNSCreds
	Records   map[string][]libdns.RR // zone -> records
	Calls     int                    // record calls made
	ZoneCalls int                    // zone list calls made
	Appended  []string
	Deleted   []string
	Overlap   bool
	inZone    map[string]int
	failZone  map[string]error             // set by FailZone
	readErr   error                        // set by FailReads
	fail      error                        // set by Fail: what every record write returns
	failIn    int                          // set by FailAfter: writes left before every one fails
	failWith  error                        // what FailAfter then returns
	noRepl    bool                         // set by NoReplace: the account has no Replace
	noMX      map[string]string            // set by NoMX: zone -> why it drops MX records
	afterGet  func()                       // set by AfterNextGet
	lose      error                        // set by LoseNextAnswer
	ingress   []connectors.Ingress         // set by OfferIngress
	trusted   []netip.Prefix               // set by SetTrusted
	trustErr  error                        // set by SetTrusted
	trustHook func()                       // set by SetTrustedHook
	ingOpts   map[string]map[string]string // ingress -> its record options
	recOpts   map[string]map[string]string // "zone|name|type|data" -> options of the record
	facts     map[string][]connectors.Fact // set by SetFacts: zone -> its facts
	notMine   int                          // set by NotMineOnce: Zones calls left that list nothing
	factsErr  error                        // set by SetFacts with a nil list and an error
}

func optKey(zone, name, typ, data string) string {
	return strings.ToLower(zone + "|" + name + "|" + typ + "|" + data)
}

// OfferProxy makes every account offer an ingress named proxy, labelled
// "Fake proxy", whose records carry proxied=true.
func (d *DNS) OfferProxy() {
	d.OfferIngress(connectors.Ingress{Name: "proxy", Label: "Fake proxy", Hint: "Hidden behind the proxy.", MaxDepth: 1}, map[string]string{"proxied": "true"})
}

// OfferIngress makes every account offer ing, whose records carry opts
// (what a TileIngress's RecordOptions answers).
func (d *DNS) OfferIngress(ing connectors.Ingress, opts map[string]string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ingress = append(d.ingress, ing)
	if d.ingOpts == nil {
		d.ingOpts = map[string]map[string]string{}
	}
	d.ingOpts[ing.Name] = opts
}

// SetFacts sets what every account reports about zone (DomainFacts); a
// non-nil err makes the call fail instead.
func (d *DNS) SetFacts(zone string, fs []connectors.Fact, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.facts == nil {
		d.facts = map[string][]connectors.Fact{}
	}
	d.facts[zone], d.factsErr = fs, err
}

func (a fakeAccount) DomainFacts(_ context.Context, zone string) ([]connectors.Fact, error) {
	a.d.mu.Lock()
	defer a.d.mu.Unlock()
	if a.d.factsErr != nil {
		return nil, a.d.factsErr
	}
	return slices.Clone(a.d.facts[zone]), nil
}

// OfferNamed is OfferIngress for callers that cannot name the ingress type.
func (d *DNS) OfferNamed(name, label, hint string, opts map[string]string) {
	d.OfferIngress(connectors.Ingress{Name: name, Label: label, Hint: hint}, opts)
}

// SetOptions sets the options of a record at the provider, as someone
// flipping a switch in its dashboard (nil clears them).
func (d *DNS) SetOptions(zone, name, typ, data string, opts map[string]string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.setOpts(zone, libdns.RR{Name: name, Type: typ, Data: data}, opts)
}

// OptionsOf is the options of a record now; none for a plain one.
func (d *DNS) OptionsOf(zone, name, typ, data string) map[string]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.recOpts[optKey(zone, name, typ, data)]
}

// setOpts keeps r's options (mu held): a plain record has none.
func (d *DNS) setOpts(zone string, r libdns.RR, opts map[string]string) {
	k := optKey(zone, r.Name, r.Type, r.Data)
	if len(opts) == 0 {
		delete(d.recOpts, k)
		return
	}
	if d.recOpts == nil {
		d.recOpts = map[string]map[string]string{}
	}
	d.recOpts[k] = opts
}

// putOpts keeps rs's options as they come (mu held).
func (d *DNS) putOpts(zone string, rs []libdns.Record) {
	for _, r := range rs {
		o, _ := r.(connectors.OptRecord)
		d.setOpts(zone, r.RR(), o.Options)
	}
}

// Ingresses, RecordOptions and Trusted make every account a TileIngress.
func (a fakeAccount) Ingresses() []connectors.Ingress {
	a.d.mu.Lock()
	defer a.d.mu.Unlock()
	return slices.Clone(a.d.ingress)
}

func (a fakeAccount) RecordOptions(ingress string) map[string]string {
	a.d.mu.Lock()
	defer a.d.mu.Unlock()
	return a.d.ingOpts[ingress]
}

func (a fakeAccount) Trusted(context.Context, string) ([]netip.Prefix, error) {
	a.d.mu.Lock()
	hook := a.d.trustHook
	a.d.mu.Unlock()
	if hook != nil {
		hook()
	}
	a.d.mu.Lock()
	defer a.d.mu.Unlock()
	return slices.Clone(a.d.trusted), a.d.trustErr
}

// SetTrusted is what every ingress answers to Trusted: ranges, and an
// error that may come with them.
func (d *DNS) SetTrusted(ps []netip.Prefix, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.trusted, d.trustErr = ps, err
}

// SetTrustedHook runs fn at the start of every Trusted call, with no lock held:
// a stall to see calls overlap.
func (d *DNS) SetTrustedHook(fn func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.trustHook = fn
}

// AfterNextGet runs fn once, right after the next zone read answered: what
// someone else does between stackr's read and its write.
func (d *DNS) AfterNextGet(fn func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.afterGet = fn
}

// LoseNextAnswer makes the next record write land and then answer err: a
// reply lost on the way back.
func (d *DNS) LoseNextAnswer(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lose = err
}

// record logs rs under zone into to, holding the zone a moment so two
// unlocked writers would overlap.
func (d *DNS) record(zone string, rs []libdns.Record, to *[]string) {
	d.mu.Lock()
	if d.inZone == nil {
		d.inZone = map[string]int{}
	}
	d.inZone[zone]++
	if d.inZone[zone] > 1 {
		d.Overlap = true
	}
	d.mu.Unlock()
	time.Sleep(5 * time.Millisecond)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.inZone[zone]--
	for _, r := range rs {
		rr := r.RR()
		*to = append(*to, zone+" "+rr.Name+" "+rr.Data)
	}
}

// LastOpened is the creds of the newest account opened, read under the
// lock: a background DNS sync may be opening one at the same time.
func (d *DNS) LastOpened() service.DNSCreds {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.Opened) == 0 {
		return nil
	}
	return d.Opened[len(d.Opened)-1]
}

// BadKey is the key the fake refuses.
const BadKey = "bad-key"

func (d *DNS) open(_ string, c service.DNSCreds) (service.DNSProvider, error) {
	d.mu.Lock()
	d.Opened = append(d.Opened, c)
	plain := d.noRepl
	d.mu.Unlock()
	if plain {
		return struct {
			service.DNSProvider
			connectors.TileIngress
		}{fakeAccount{d, c}, fakeAccount{d, c}}, nil
	}
	return fakeAccount{d, c}, nil
}

// Option hands these accounts to another orchestrator (NewWith): a restart
// in a test boots with the records already there.
func (d *DNS) Option() service.Option { return service.WithDNS(d.open) }

type fakeAccount struct {
	d *DNS
	c service.DNSCreds
}

func (a fakeAccount) Zones(context.Context) ([]service.DNSZone, error) {
	a.d.mu.Lock()
	a.d.ZoneCalls++
	if a.d.notMine > 0 {
		a.d.notMine--
		a.d.mu.Unlock()
		return nil, nil
	}
	a.d.mu.Unlock()
	if a.c["key"] == BadKey {
		return nil, errs.Invalidf("key", "The provider refused the API key")
	}
	a.d.mu.Lock()
	defer a.d.mu.Unlock()
	return append([]service.DNSZone(nil), a.d.Zones...), nil
}

// FailReads makes zone reads fail until called with nil.
func (d *DNS) FailReads(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.readErr = err
}

// Get is the zone's records as set by the test (Records) and the writes.
func (a fakeAccount) Get(_ context.Context, zone string) ([]libdns.Record, error) {
	a.d.mu.Lock()
	a.d.Calls++
	if err := a.d.readErr; err != nil {
		a.d.mu.Unlock()
		return nil, err
	}
	var out []libdns.Record
	for _, r := range a.d.Records[zone] {
		if o := a.d.recOpts[optKey(zone, r.Name, r.Type, r.Data)]; len(o) > 0 {
			out = append(out, connectors.OptRecord{Rec: r, Options: o})
			continue
		}
		out = append(out, r)
	}
	fn := a.d.afterGet
	a.d.afterGet = nil
	a.d.mu.Unlock()
	if fn != nil {
		fn()
	}
	return out, nil
}

// NoMX makes zone drop MX records as Namecheap's mail forwarding does:
// reads hide them and GetMail says why ("" = takes them again).
func (d *DNS) NoMX(zone, why string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.noMX == nil {
		d.noMX = map[string]string{}
	}
	d.noMX[zone] = why
}

// GetMail is Get and the zone's NoMX reason.
func (a fakeAccount) GetMail(ctx context.Context, zone string) ([]libdns.Record, string, error) {
	rs, err := a.Get(ctx, zone)
	a.d.mu.Lock()
	defer a.d.mu.Unlock()
	why := a.d.noMX[zone]
	if why != "" {
		rs = slices.DeleteFunc(rs, func(r libdns.Record) bool { return r.RR().Type == "MX" })
	}
	return rs, why, err
}

// Fail makes every record append answer err (nil: answer again).
func (d *DNS) Fail(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.fail, d.failIn, d.failWith = err, 0, nil
}

// FailAfter lets n more record writes through, then makes every one answer
// err (Fail(nil) answers again).
func (d *DNS) FailAfter(n int, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.fail, d.failIn, d.failWith = nil, n, err
}

// FailZone makes every record write in zone answer err (nil: answer again).
func (d *DNS) FailZone(zone string, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failZone == nil {
		d.failZone = map[string]error{}
	}
	d.failZone[zone] = err
}

// NoReplace makes the accounts opened from now on a provider without the
// one-write Replace: changes are Appends and Deletes.
func (d *DNS) NoReplace() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.noRepl = true
}

func (d *DNS) failing(zone string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.failZone[zone]; err != nil {
		return err
	}
	if d.fail == nil && d.failWith != nil {
		if d.failIn == 0 {
			d.fail = d.failWith
			return d.fail
		}
		d.failIn--
	}
	return d.fail
}

func (a fakeAccount) Append(_ context.Context, zone string, rs []libdns.Record) ([]libdns.Record, error) {
	if err := a.d.failing(zone); err != nil {
		return nil, err
	}
	a.d.record(zone, rs, &a.d.Appended)
	a.d.mu.Lock()
	defer a.d.mu.Unlock()
	a.d.Calls++
	if a.d.Records == nil {
		a.d.Records = map[string][]libdns.RR{}
	}
	for _, r := range rs {
		if !slices.Contains(a.d.Records[zone], r.RR()) {
			a.d.Records[zone] = append(a.d.Records[zone], r.RR())
			a.d.putOpts(zone, []libdns.Record{r})
		}
	}
	if e := a.d.lose; e != nil {
		a.d.lose = nil
		return nil, e
	}
	return rs, nil
}

func (a fakeAccount) Set(_ context.Context, zone string, rs []libdns.Record) ([]libdns.Record, error) {
	if err := a.d.failing(zone); err != nil {
		return nil, err
	}
	a.d.record(zone, rs, &a.d.Appended)
	a.d.mu.Lock()
	defer a.d.mu.Unlock()
	a.d.Calls++
	if a.d.Records == nil {
		a.d.Records = map[string][]libdns.RR{}
	}
	for _, r := range rs {
		rr := r.RR()
		a.d.Records[zone] = slices.DeleteFunc(a.d.Records[zone], func(x libdns.RR) bool {
			gone := x.Name == rr.Name && x.Type == rr.Type
			if gone {
				a.d.setOpts(zone, x, nil)
			}
			return gone
		})
	}
	for _, r := range rs {
		a.d.Records[zone] = append(a.d.Records[zone], r.RR())
	}
	a.d.putOpts(zone, rs)
	return rs, nil
}

func (a fakeAccount) ReplaceChecked(ctx context.Context, zone string, del, put []libdns.Record, check func([]libdns.Record) bool) error {
	live, err := a.Get(ctx, zone)
	if err != nil {
		return err
	}
	if !check(live) {
		return errs.Conflictf("DNS changed")
	}
	return a.Replace(ctx, zone, del, put)
}

// Replace is one write: the del records (name, type, value) go, the put
// ones are added, other records of the names stay.
func (a fakeAccount) Replace(_ context.Context, zone string, del, put []libdns.Record) error {
	if err := a.d.failing(zone); err != nil {
		return err
	}
	a.d.record(zone, put, &a.d.Appended)
	a.d.record(zone, del, &a.d.Deleted)
	a.d.mu.Lock()
	defer a.d.mu.Unlock()
	a.d.Calls++
	if a.d.Records == nil {
		a.d.Records = map[string][]libdns.RR{}
	}
	a.d.Records[zone] = slices.DeleteFunc(a.d.Records[zone], func(x libdns.RR) bool {
		gone := slices.ContainsFunc(del, func(r libdns.Record) bool {
			o := r.RR()
			return x.Name == o.Name && x.Type == o.Type && x.Data == o.Data
		})
		if gone {
			a.d.setOpts(zone, x, nil)
		}
		return gone
	})
	for _, r := range put {
		if p := r.RR(); !slices.Contains(a.d.Records[zone], p) {
			a.d.Records[zone] = append(a.d.Records[zone], p)
			a.d.putOpts(zone, []libdns.Record{r})
		}
	}
	if e := a.d.lose; e != nil {
		a.d.lose = nil
		return e
	}
	return nil
}

// Delete removes records by name, type and value.
func (a fakeAccount) Delete(_ context.Context, zone string, rs []libdns.Record) ([]libdns.Record, error) {
	if err := a.d.failing(zone); err != nil {
		return nil, err
	}
	a.d.record(zone, rs, &a.d.Deleted)
	a.d.mu.Lock()
	defer a.d.mu.Unlock()
	a.d.Calls++
	a.d.Records[zone] = slices.DeleteFunc(a.d.Records[zone], func(x libdns.RR) bool {
		gone := slices.ContainsFunc(rs, func(r libdns.Record) bool {
			rr := r.RR()
			return rr.Name == x.Name && rr.Type == x.Type && rr.Data == x.Data
		})
		if gone {
			a.d.setOpts(zone, x, nil)
		}
		return gone
	})
	if e := a.d.lose; e != nil {
		a.d.lose = nil
		return nil, e
	}
	return rs, nil
}

// Zone is zone's records now, for a test to read.
func (d *DNS) Zone(zone string) []libdns.RR {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.Records[zone])
}

// Put sets zone's records, someone else's: what was there before stackr.
func (d *DNS) Put(zone string, rs ...libdns.RR) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.Records == nil {
		d.Records = map[string][]libdns.RR{}
	}
	d.Records[zone] = append(d.Records[zone], rs...)
}

func (a fakeAccount) TakeOver(_ context.Context, zone string) error {
	a.d.mu.Lock()
	defer a.d.mu.Unlock()
	a.d.TookOver = append(a.d.TookOver, zone)
	for i := range a.d.Zones {
		if a.d.Zones[i].Name == zone {
			a.d.Zones[i].OurDNS = true
		}
	}
	return nil
}

// Log is Appended, Deleted and Overlap read under the lock.
func (d *DNS) Log() (appended, deleted []string, overlap bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.Appended...), append([]string(nil), d.Deleted...), d.Overlap
}

// NotMineOnce makes the next Zones call list nothing and every later one
// answer as usual: a connector that lies to the first ask.
func (d *DNS) NotMineOnce() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.notMine = 1
}
