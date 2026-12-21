package adapter

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
)

// Caller sends one HTTP request to an installed connector and returns its
// status and the whole answer. The adapter knows no nodes or networks: the
// service supplies the Caller. A Caller should read at most MaxBody+1 bytes.
type Caller func(ctx context.Context, method, path string, body []byte) (status int, answer []byte, err error)

// HTTPCaller is a Caller over client to the connector at base (scheme and
// host, no path).
func HTTPCaller(client *http.Client, base string) Caller {
	return func(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, method, base+path, bytesReader(body))
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set(ContractHdr, ContractValue)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := client.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer func() { _ = res.Body.Close() }()
		b, err := io.ReadAll(io.LimitReader(res.Body, MaxBody+1))
		return res.StatusCode, b, err
	}
}

// Kind is one installed connector as a connectors.Kind.
type Kind struct {
	id      string
	label   string
	hint    string
	steps   []connectors.Step
	jobs    map[string]bool
	ingress []extmanifest.TileIngress
	call    Caller

	trustedMu sync.Mutex
	trusted   map[[32]byte]*trustedEntry
}

// NewKind is the kind of install id, from its checked manifest.
func NewKind(id string, m *extmanifest.Manifest, call Caller) *Kind {
	k := &Kind{id: id, label: m.Label, hint: m.Hint, jobs: map[string]bool{}, call: call}
	for _, j := range m.Jobs {
		k.jobs[j] = true
	}
	for _, s := range m.Setup {
		st := connectors.Step{Title: s.Title, Intro: s.Hint, Busy: s.Busy, BusyNote: s.BusyNote}
		for _, f := range s.Fields {
			st.Fields = append(st.Fields, field(f))
		}
		for _, g := range s.Guides {
			st.Guides = append(st.Guides, connectors.Guide{Title: g.Title, Steps: slices.Clone(g.Steps), Code: slices.Clone(g.Code), When: when(g.When), Closed: g.Closed})
		}
		k.steps = append(k.steps, st)
	}
	for _, t := range m.TileIngress {
		t.RecordOptions = cloneMap(t.RecordOptions)
		k.ingress = append(k.ingress, t)
	}
	return k
}

// field is the one place a manifest field becomes a form field.
func field(f extmanifest.Field) connectors.Field {
	return connectors.Field{
		Name: f.Name, Label: f.Label, Help: f.Hint, Optional: !f.Required,
		Secret:    f.Type == extmanifest.TypeSecret,
		Multiline: f.Type == extmanifest.TypeMultiline,
		Type:      f.Type, Lowest: f.Lowest, Highest: f.Highest, Choices: f.Choices,
		ChoiceLabels: maps.Clone(f.ChoiceLabels), Pattern: f.Pattern, Message: f.Message, NotPattern: f.NotPattern, NotMessage: f.NotMessage, Lower: f.Lowercase, EditOnly: f.EditOnly,
		When: when(f.When),
	}
}

func when(w *extmanifest.When) *connectors.When {
	if w == nil {
		return nil
	}
	return &connectors.When{Field: w.Field, Equals: w.Equals}
}

func (k *Kind) Name() string             { return "x-" + k.id }
func (k *Kind) Label() string            { return k.label }
func (k *Kind) Hint() string             { return k.hint }
func (k *Kind) Steps() []connectors.Step { return slices.Clone(k.steps) }
func (k *Kind) New() connectors.Conn     { return &Conn{k: k} }

// Capabilities are the stored ones the manifest's jobs give.
func (k *Kind) Capabilities() []string {
	var out []string
	if k.jobs["dns"] {
		out = append(out, connectors.CapDNS)
	}
	if k.jobs["tile_ingress"] {
		out = append(out, connectors.CapTileIngress)
	}
	return out
}

// Has is true for the capabilities the jobs give. The connection answers
// the same.
func (k *Kind) Has(c string) bool {
	switch c {
	case connectors.CapDNS, connectors.CapReplace, connectors.CapFacts:
		return k.jobs["dns"]
	case connectors.CapTileIngress:
		return k.jobs["tile_ingress"]
	case connectors.CapValues, connectors.CapValidate:
		return true
	}
	return false
}

var (
	_ connectors.Kind        = (*Kind)(nil)
	_ connectors.Lister      = (*Kind)(nil)
	_ connectors.Capable     = (*Kind)(nil)
	_ connectors.Capable     = (*Conn)(nil)
	_ connectors.DNS         = (*Conn)(nil)
	_ connectors.ReplaceDNS  = (*Conn)(nil)
	_ connectors.TileIngress = (*Conn)(nil)
	_ connectors.DomainFacts = (*Conn)(nil)
	_ connectors.Valuer      = (*Conn)(nil)
	_ json.Marshaler         = (*Conn)(nil)
	_ json.Unmarshaler       = (*Conn)(nil)
)

// Conn is one connection: the settings the connector made, kept as raw JSON
// and sent with every question, and the name it gave at setup. Stored as
// {"name": "...", "settings": {...}}; only the settings go over the wire.
type Conn struct {
	k *Kind

	mu       sync.Mutex
	settings json.RawMessage
	name     string
}

// maxStored is the most a stored connection may take: the settings and room for the name.
const maxStored = MaxSettings + 1<<10

type stored struct {
	Name     string          `json:"name"`
	Settings json.RawMessage `json:"settings"`
}

func (c *Conn) Has(cap string) bool { return c.k.Has(cap) }

func (c *Conn) MarshalJSON() ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.settings
	if len(s) == 0 {
		s = json.RawMessage("{}")
	}
	return json.Marshal(stored{Name: c.name, Settings: s})
}

func (c *Conn) UnmarshalJSON(b []byte) error {
	var s stored
	if len(b) > maxStored || decode(b, &s) != nil || !isObject(s.Settings) || len(s.Settings) > MaxSettings {
		return errors.New("the stored connector settings are {name, settings} with settings one JSON object")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.settings, c.name = append(json.RawMessage(nil), s.Settings...), clean(s.Name)
	return nil
}

func (c *Conn) snapshot() json.RawMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.settings
}

// Keep makes old's settings the ones the next Setup sends along, so a blank
// secret on an update is the connector's to keep: it leaves secrets out of
// its show answer.
func (c *Conn) Keep(old connectors.Conn) {
	if o, ok := old.(*Conn); ok && o != c {
		c.mu.Lock()
		c.settings = o.snapshot()
		c.mu.Unlock()
	}
}

// Setup sends the form values; the connector checks them and answers with
// the settings to keep.
func (c *Conn) Setup(values map[string]string) error {
	ctx, cancel := context.WithTimeout(context.Background(), WriteTimeout)
	defer cancel()
	var a setupAnswer
	if err := c.k.ask(ctx, true, PathSetup, request{Settings: c.snapshot(), Values: values}, &a); err != nil {
		return err
	}
	if !isObject(a.Settings) {
		return c.k.malformed("setup sent no settings object")
	}
	// the form that is stored, as it is written: json.Marshal writes & < > as
	// six bytes each, and the load refuses what is over its limits
	name := clean(a.Name)
	esc, err := json.Marshal(a.Settings)
	if err != nil || len(esc) > MaxSettings {
		return c.k.malformed("setup sent settings over 64 KB")
	}
	if b, err := json.Marshal(stored{Name: name, Settings: esc}); err != nil || len(b) > maxStored {
		return c.k.malformed("setup sent settings over 64 KB")
	}
	c.mu.Lock()
	c.settings, c.name = a.Settings, name
	c.mu.Unlock()
	return nil
}

// Validate asks whether the credentials are good, without changing them.
func (c *Conn) Validate(ctx context.Context) error {
	return c.k.ask(ctx, false, PathValidate, request{Settings: c.snapshot()}, new(empty))
}

func (c *Conn) show() (showAnswer, error) {
	ctx, cancel := context.WithTimeout(context.Background(), ReadTimeout)
	defer cancel()
	var a showAnswer
	err := c.k.ask(ctx, false, PathShow, request{Settings: c.snapshot()}, &a)
	return a, err
}

// Name is the name the connector gave at setup, kept with the settings; no
// call is ever made. The kind's label while there is none.
func (c *Conn) Name() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.name == "" {
		return c.k.label
	}
	return c.name
}

// Values are the setup fields' values; nil while the connector does not answer.
func (c *Conn) Values() map[string]string {
	a, err := c.show()
	if err != nil {
		return nil
	}
	return a.Values
}

func (c *Conn) Zones(ctx context.Context) ([]connectors.Zone, error) {
	var a zonesAnswer
	if err := c.k.ask(ctx, false, PathZones, request{Settings: c.snapshot()}, &a); err != nil {
		return nil, err
	}
	if len(a.Zones) > maxZones {
		return nil, c.k.malformed("too many zones")
	}
	out := make([]connectors.Zone, 0, len(a.Zones))
	for _, z := range a.Zones {
		if err := checkZone(z.Name); err != nil {
			return nil, c.k.malformed(err.Error())
		}
		out = append(out, connectors.Zone{Name: normName(z.Name), OurDNS: z.OurDNS})
	}
	return out, nil
}

func (c *Conn) Get(ctx context.Context, zone string) ([]libdns.Record, error) {
	return c.records(ctx, false, PathGet, request{Zone: normName(zone)})
}

func (c *Conn) Append(ctx context.Context, zone string, rs []libdns.Record) ([]libdns.Record, error) {
	return c.records(ctx, true, PathAppend, request{Zone: normName(zone), Records: toWire(rs)})
}

func (c *Conn) Set(ctx context.Context, zone string, rs []libdns.Record) ([]libdns.Record, error) {
	return c.records(ctx, true, PathSet, request{Zone: normName(zone), Records: toWire(rs)})
}

func (c *Conn) Delete(ctx context.Context, zone string, rs []libdns.Record) ([]libdns.Record, error) {
	return c.records(ctx, true, PathDelete, request{Zone: normName(zone), Records: toWire(rs)})
}

func (c *Conn) Replace(ctx context.Context, zone string, del, put []libdns.Record) error {
	r := request{Settings: c.snapshot(), Zone: normName(zone), Del: toWire(del), Put: toWire(put)}
	return c.k.ask(ctx, true, PathReplace, r, new(empty))
}

func (c *Conn) TakeOver(ctx context.Context, zone string) error {
	return c.k.ask(ctx, true, PathTakeover, request{Settings: c.snapshot(), Zone: normName(zone)}, new(empty))
}

func toWire(rs []libdns.Record) []record {
	out := make([]record, len(rs))
	for i, r := range rs {
		out[i] = fromLibdns(r)
		out[i].Name = normName(out[i].Name)
	}
	return out
}

// normName is a zone or record name as the wire takes it: lower case, no
// trailing dot (the proxy's libdns module names zones "example.com."). The
// built in kinds do the same at their own edge.
func normName(s string) string { return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), ".")) }

func (c *Conn) records(ctx context.Context, write bool, path string, r request) ([]libdns.Record, error) {
	r.Settings = c.snapshot()
	var a recordsAnswer
	if err := c.k.ask(ctx, write, path, r, &a); err != nil {
		return nil, err
	}
	if len(a.Records) > maxRecords {
		return nil, c.k.malformed("too many records")
	}
	out := make([]libdns.Record, 0, len(a.Records))
	for _, w := range a.Records {
		if err := checkRecord(&w, r.Zone); err != nil {
			return nil, c.k.malformed(err.Error())
		}
		out = append(out, w.libdns())
	}
	return out, nil
}

func (c *Conn) DomainFacts(ctx context.Context, zone string) ([]connectors.Fact, error) {
	var a factsAnswer
	if err := c.k.ask(ctx, false, PathFacts, request{Settings: c.snapshot(), Zone: normName(zone)}, &a); err != nil {
		return nil, err
	}
	if len(a.Facts) > maxFacts {
		return nil, c.k.malformed("too many facts")
	}
	out := make([]connectors.Fact, 0, len(a.Facts))
	for _, f := range a.Facts {
		x := connectors.Fact{Label: clean(f.Label), Value: clean(f.Value), Warning: clean(f.Warning), LinkLabel: clean(f.LinkLabel), LinkURL: f.LinkURL}
		if x.Label == "" || len(f.Label) > maxText || len(f.Value) > maxText || len(f.Warning) > maxText || len(f.LinkLabel) > maxText {
			return nil, c.k.malformed("a fact is empty or too long")
		}
		if f.LinkURL != "" {
			u, err := url.Parse(f.LinkURL)
			if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || len(f.LinkURL) > 2000 {
				return nil, c.k.malformed("a fact link is not a web address")
			}
		}
		out = append(out, x)
	}
	return out, nil
}

// The tile ingress offers are the manifest's own.

func (c *Conn) Ingresses() []connectors.Ingress {
	out := make([]connectors.Ingress, len(c.k.ingress))
	for i, t := range c.k.ingress {
		out[i] = connectors.Ingress{Name: t.Name, Label: t.Label, Hint: t.Hint, NeedsPublicIP: t.NeedsPublicIP, MaxDepth: t.MaxDepth, Private: t.Private()}
	}
	return out
}

func (c *Conn) RecordOptions(ingress string) map[string]string {
	for _, t := range c.k.ingress {
		if t.Name == ingress {
			return cloneMap(t.RecordOptions)
		}
	}
	return nil
}

// The ranges a connector may name as its proxy: public and not wider than
// a /12 (IPv4) or /24 (IPv6), at most maxTrusted of them, and under
// maxTrustedV4 IPv4 addresses together.
const (
	maxTrusted   = 200
	maxTrustedV4 = 1 << 24
)

var blockedRanges = parseBlocked(
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
	"172.16.0.0/12", "192.168.0.0/16", "224.0.0.0/4",
	"::/128", "::1/128", "::ffff:0:0/96", "fc00::/7", "fe80::/10", "ff00::/8",
	"fec0::/10", "64:ff9b::/96", "2002::/16",
)

func parseBlocked(ss ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(ss))
	for i, s := range ss {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

// How long the ranges are kept, how long a failure is remembered and how
// long a fetch may take, as the built in proxy kind does.
const (
	trustedRetry   = time.Hour
	trustedTimeout = 5 * time.Second
)

// A variable so a test can shorten it.
var trustedKeep = 24 * time.Hour

// trustedRetryNoList is how long a failure is remembered while there is no
// good list yet: long enough that a dead connector does not cost every proxy
// build its whole deadline. A variable so a test can shorten it.
var trustedRetryNoList = 5 * time.Minute

// trustedRetryDown is the same for a connector, or the node that hosts it,
// that could not be reached: right after a panel restart the worker may not
// be connected yet, and that passes within seconds. A variable for a test.
var trustedRetryDown = 30 * time.Second

// trustedEntry is one connection's and ingress's answer; mu is held while
// it is asked, so only the same question waits for itself.
type trustedEntry struct {
	mu         sync.Mutex
	at, failAt time.Time
	ps         []netip.Prefix
	warn, fail error
	down       bool // the failure is one of not being reached
}

// Carry copies the good range lists of from into to when both are adapter
// kinds, so a connector update does not start with an empty cache.
func Carry(to, from connectors.Kind) {
	t, ok1 := to.(*Kind)
	f, ok2 := from.(*Kind)
	if !ok1 || !ok2 || t == f {
		return
	}
	f.trustedMu.Lock()
	type kept struct {
		at   time.Time
		ps   []netip.Prefix
		warn error
	}
	good := map[[32]byte]kept{}
	for key, e := range f.trusted {
		e.mu.Lock()
		if !e.at.IsZero() {
			good[key] = kept{e.at, e.ps, e.warn}
		}
		e.mu.Unlock()
	}
	f.trustedMu.Unlock()
	t.trustedMu.Lock()
	defer t.trustedMu.Unlock()
	if t.trusted == nil {
		t.trusted = map[[32]byte]*trustedEntry{}
	}
	for key, e := range good {
		if t.trusted[key] == nil {
			t.trusted[key] = &trustedEntry{at: e.at, ps: e.ps, warn: e.warn}
		}
	}
}

// Trusted asks the connector for the ranges of one of its ingresses, kept a
// day per connection and ingress. A failure is remembered for an hour once
// there is a good list, and that list comes back with it; with none, for
// trustedRetryNoList (trustedRetryDown when the connector
// could not be reached). A bad prefix is a refusal, no
// ranges. A connector's own warning comes back with the ranges it did
// give, as the contract allows.
func (c *Conn) Trusted(ctx context.Context, ingress string) ([]netip.Prefix, error) {
	i := slices.IndexFunc(c.k.ingress, func(t extmanifest.TileIngress) bool { return t.Name == ingress })
	if i < 0 || c.k.ingress[i].Private() { // a private way in has no proxy ranges
		return nil, nil
	}
	key := sha256.Sum256(append([]byte(ingress+"\x00"), c.snapshot()...))
	k := c.k
	k.trustedMu.Lock()
	e := k.trusted[key]
	if e == nil {
		if k.trusted == nil {
			k.trusted = map[[32]byte]*trustedEntry{}
		}
		e = &trustedEntry{}
		k.trusted[key] = e
	}
	k.trustedMu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.at.IsZero() && time.Since(e.at) < trustedKeep {
		return e.ps, e.warn
	}
	retry := trustedRetry
	if e.at.IsZero() {
		retry = trustedRetryNoList
		if e.down {
			retry = min(retry, trustedRetryDown)
		}
	}
	if !e.failAt.IsZero() && time.Since(e.failAt) < retry {
		return e.ps, e.fail
	}
	fctx, cancel := context.WithTimeout(ctx, trustedTimeout)
	defer cancel()
	ps, warn, err := c.fetchTrusted(fctx, ingress)
	if err != nil {
		if ctx.Err() == nil { // a caller that gave up says nothing about the connector
			e.failAt, e.fail, e.down = time.Now(), err, isUnreachable(err)
		}
		return e.ps, err
	}
	e.at, e.ps, e.warn, e.failAt, e.fail, e.down = time.Now(), ps, warn, time.Time{}, nil, false
	return ps, warn
}

func (c *Conn) fetchTrusted(ctx context.Context, ingress string) ([]netip.Prefix, error, error) {
	var a trustedAnswer
	if err := c.k.ask(ctx, false, PathTrusted, request{Settings: c.snapshot(), Ingress: ingress}, &a); err != nil {
		return nil, nil, err
	}
	if len(a.Ranges) > maxTrusted {
		return nil, nil, c.k.malformed("too many address ranges")
	}
	out := make([]netip.Prefix, 0, len(a.Ranges))
	v4 := 0
	for _, s := range a.Ranges {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, nil, c.k.malformed(fmt.Sprintf("%q is not an address range", short(s)))
		}
		if p.Bits() < 12 || (p.Addr().Is6() && p.Bits() < 24) || slices.ContainsFunc(blockedRanges, p.Overlaps) {
			return nil, nil, c.k.malformed(fmt.Sprintf("%q is not a public address range of a sensible size", short(s)))
		}
		if p.Addr().Is4() {
			if v4 += 1 << (32 - p.Bits()); v4 > maxTrustedV4 {
				return nil, nil, c.k.malformed("the address ranges cover too many addresses")
			}
		}
		out = append(out, p.Masked())
	}
	var warn error
	if w := clean(a.Warning); w != "" {
		warn = errs.Refusedf("%s: %s", c.k.label, w)
	}
	return out, warn, nil
}

func cloneMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
