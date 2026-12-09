// Package example is a whole connector in one sitting: a DNS provider that
// keeps its zones in memory, one tile ingress, one domain fact and one
// warning. adapter.Serve puts it on the connector wire; cmd/ runs it.
//
// Settings come from the manifest's setup fields. Serve builds one Conn
// per request from the stored settings, so the records live in the Kind.
package example

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
)

// Manifest is the file the image label carries (extmanifest.LabelKey).
//
//go:embed manifest.yml
var Manifest []byte

const boxKey = "records"

var label = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Kind is the connector: the records of every account, by zone.
type Kind struct {
	box  Stackr // the storage box, nil = memory only
	mu   sync.Mutex
	recs map[string][]libdns.RR
}

// New is the connector. box may be nil.
func New(box Stackr) *Kind { return &Kind{box: box, recs: map[string][]libdns.RR{}} }

// Load restores the records the box holds.
func (k *Kind) Load(ctx context.Context) error {
	if k.box == nil {
		return nil
	}
	b, err := k.box.Get(ctx, boxKey)
	if err != nil || b == nil {
		return err
	}
	var in map[string][]stored
	if err := json.Unmarshal(b, &in); err != nil {
		return err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.recs = map[string][]libdns.RR{}
	for z, rs := range in {
		for _, r := range rs {
			k.recs[z] = append(k.recs[z], r.rr())
		}
	}
	return nil
}

// stored is a record as the box keeps it: the TTL in seconds.
type stored struct {
	Name string `json:"name"`
	Type string `json:"type"`
	TTL  int64  `json:"ttl"`
	Data string `json:"data"`
}

// rr reads a stored record; a TTL of a billion or more is an old value kept
// as a Go duration in nanoseconds.
func (s stored) rr() libdns.RR {
	ttl := time.Duration(s.TTL) * time.Second
	if s.TTL >= int64(time.Second) {
		ttl = time.Duration(s.TTL)
	}
	return libdns.RR{Name: s.Name, Type: s.Type, TTL: ttl, Data: s.Data}
}

// LoadWithin is Load, tried again every pause until it works or total is up.
// The first call after the container starts can be refused for a few seconds.
func (k *Kind) LoadWithin(ctx context.Context, total, pause time.Duration) error {
	end := time.Now().Add(total)
	for {
		err := k.Load(ctx)
		if err == nil || !time.Now().Add(pause).Before(end) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(pause):
		}
	}
}

// save writes the records to the box; the caller holds mu.
func (k *Kind) save(ctx context.Context) error {
	if k.box == nil {
		return nil
	}
	out := make(map[string][]stored, len(k.recs))
	for z, rs := range k.recs {
		for _, r := range rs {
			out[z] = append(out[z], stored{r.Name, r.Type, int64(r.TTL / time.Second), r.Data})
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return err
	}
	return k.box.Put(ctx, boxKey, b)
}

func (*Kind) Name() string  { return "example-dns" }
func (*Kind) Label() string { return "Example DNS" }
func (*Kind) Hint() string  { return "Manages zones held in a small in memory provider." }

// Steps are the manifest's own, which stackr draws; the wire never asks.
func (*Kind) Steps() []connectors.Step {
	m, err := extmanifest.Parse(Manifest, nil)
	if err != nil {
		return nil
	}
	var out []connectors.Step
	for _, s := range m.Setup {
		st := connectors.Step{Title: s.Title, Intro: s.Hint}
		for _, f := range s.Fields {
			st.Fields = append(st.Fields, connectors.Field{Name: f.Name, Label: f.Label, Help: f.Hint, Optional: !f.Required, Secret: f.Type == extmanifest.TypeSecret})
		}
		out = append(out, st)
	}
	return out
}

func (k *Kind) New() connectors.Conn { return &Conn{k: k} }

// Conn is one account: its settings are its JSON.
type Conn struct {
	k        *Kind
	Token    string `json:"token"`
	Account  string `json:"account,omitempty"`
	PageSize int    `json:"page_size,omitempty"`
	Sandbox  bool   `json:"sandbox,omitempty"`
	Region   string `json:"region,omitempty"`
}

// Setup checks the values of the manifest's fields, every bad one named.
func (c *Conn) Setup(v map[string]string) error {
	c.Token, c.Account, c.Region = v["token"], strings.ToLower(strings.TrimSpace(v["account"])), v["region"]
	c.Sandbox = v["sandbox"] == "true" || v["sandbox"] == "on"
	var bad []error
	if c.Token == "" {
		bad = append(bad, errs.Invalidf("token", "Enter the API token"))
	}
	if c.Account != "" && !label.MatchString(c.Account) {
		bad = append(bad, errs.Invalidf("account", "Use letters, digits and hyphens"))
	}
	if s := v["page_size"]; s != "" {
		if n, err := strconv.Atoi(s); err != nil || n < 10 || n > 500 {
			bad = append(bad, errs.Invalidf("page_size", "Use a number from 10 to 500"))
		} else {
			c.PageSize = n
		}
	}
	return errors.Join(bad...)
}

func (c *Conn) Name() string {
	if c.Account == "" {
		return "Example DNS"
	}
	return "Example DNS " + c.Account
}

// Values is every setup value, the secret too, so a form can start from it.
func (c *Conn) Values() map[string]string {
	v := map[string]string{"token": c.Token, "account": c.Account, "region": c.Region, "sandbox": strconv.FormatBool(c.Sandbox)}
	if c.PageSize > 0 {
		v["page_size"] = strconv.Itoa(c.PageSize)
	}
	return v
}

// zones are example.com and example.org, and a third named for the account.
func (c *Conn) zones() []string {
	z := []string{"example.com", "example.org"}
	if c.Account != "" {
		z = append(z, c.Account+".example")
	}
	return z
}

func (c *Conn) zone(name string) error {
	if !slices.Contains(c.zones(), strings.ToLower(name)) {
		return errs.Invalidf("zone", "this account has no zone %s", name)
	}
	return nil
}

func (c *Conn) auth() error {
	if c.Token == "" {
		return errs.Refusedf("the account has no token")
	}
	return nil
}

func (c *Conn) Zones(context.Context) ([]connectors.Zone, error) {
	if err := c.auth(); err != nil {
		return nil, err
	}
	var out []connectors.Zone
	for _, z := range c.zones() {
		out = append(out, connectors.Zone{Name: z, OurDNS: true})
	}
	return out, nil
}

func rr(r libdns.Record) libdns.RR { return r.RR() }

func same(a, b libdns.RR) bool {
	return a.Name == b.Name && strings.EqualFold(a.Type, b.Type) && a.Data == b.Data
}

// edit runs f on the zone's records under the lock and saves what it left.
func (c *Conn) edit(ctx context.Context, zone string, f func([]libdns.RR) ([]libdns.RR, []libdns.Record)) ([]libdns.Record, error) {
	if err := c.auth(); err != nil {
		return nil, err
	}
	if err := c.zone(zone); err != nil {
		return nil, err
	}
	c.k.mu.Lock()
	defer c.k.mu.Unlock()
	kept, out := f(c.k.recs[zone])
	c.k.recs[zone] = kept
	if err := c.k.save(ctx); err != nil {
		return nil, errs.Refusedf("the records could not be saved: %v", err)
	}
	return out, nil
}

func (c *Conn) Get(ctx context.Context, zone string) ([]libdns.Record, error) {
	return c.edit(ctx, zone, func(have []libdns.RR) ([]libdns.RR, []libdns.Record) {
		return have, toRecords(have)
	})
}

// Append adds the records not already there.
func (c *Conn) Append(ctx context.Context, zone string, rs []libdns.Record) ([]libdns.Record, error) {
	return c.edit(ctx, zone, func(have []libdns.RR) ([]libdns.RR, []libdns.Record) {
		var added []libdns.RR
		for _, r := range rs {
			if x := rr(r); !slices.ContainsFunc(have, func(h libdns.RR) bool { return same(h, x) }) {
				have, added = append(have, x), append(added, x)
			}
		}
		return have, toRecords(added)
	})
}

// Set makes each name and type hold exactly the given records.
func (c *Conn) Set(ctx context.Context, zone string, rs []libdns.Record) ([]libdns.Record, error) {
	return c.edit(ctx, zone, func(have []libdns.RR) ([]libdns.RR, []libdns.Record) {
		for _, r := range rs {
			x := rr(r)
			have = slices.DeleteFunc(have, func(h libdns.RR) bool { return h.Name == x.Name && strings.EqualFold(h.Type, x.Type) })
		}
		for _, r := range rs {
			have = append(have, rr(r))
		}
		return have, toRecords(slices.Clone(have))
	})
}

// Delete removes the records that match on name, type and data.
func (c *Conn) Delete(ctx context.Context, zone string, rs []libdns.Record) ([]libdns.Record, error) {
	return c.edit(ctx, zone, func(have []libdns.RR) ([]libdns.RR, []libdns.Record) {
		var gone []libdns.RR
		have = slices.DeleteFunc(have, func(h libdns.RR) bool {
			hit := slices.ContainsFunc(rs, func(r libdns.Record) bool { return same(h, rr(r)) })
			if hit {
				gone = append(gone, h)
			}
			return hit
		})
		return have, toRecords(gone)
	})
}

// TakeOver has nothing to do: every zone here is already served here.
func (c *Conn) TakeOver(_ context.Context, zone string) error { return c.zone(zone) }

func toRecords(rs []libdns.RR) []libdns.Record {
	out := make([]libdns.Record, len(rs))
	for i, r := range rs {
		out[i] = r
	}
	return out
}

// Ingresses are the manifest's tile ingress, in code form.
func (*Conn) Ingresses() []connectors.Ingress {
	return []connectors.Ingress{{Name: "proxy", Label: "Example proxy", Hint: "Sends visitors through the example network first.", NeedsPublicIP: true, MaxDepth: 1}}
}

func (*Conn) RecordOptions(ingress string) map[string]string {
	if ingress != "proxy" {
		return nil
	}
	return map[string]string{"proxied": "true"}
}

// Trusted is the range the proxy's requests come from: a documentation
// range, so the example never trusts a real network.
func (*Conn) Trusted(_ context.Context, ingress string) ([]netip.Prefix, error) {
	if ingress != "proxy" {
		return nil, errs.Invalidf("ingress", "no ingress %s", ingress)
	}
	return []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")}, nil
}

// DomainFacts is one fact, and a warning when the apex has no address.
func (c *Conn) DomainFacts(ctx context.Context, zone string) ([]connectors.Fact, error) {
	rs, err := c.Get(ctx, zone)
	if err != nil {
		return nil, err
	}
	facts := []connectors.Fact{{Label: "Records", Value: fmt.Sprint(len(rs))}}
	if !slices.ContainsFunc(rs, func(r libdns.Record) bool {
		x := rr(r)
		return (x.Name == "@" || x.Name == "") && (x.Type == "A" || x.Type == "AAAA")
	}) {
		facts = append(facts, connectors.Fact{Label: "Apex address", Value: "none", Warning: "The zone has no address record at its apex."})
	}
	return facts, nil
}
