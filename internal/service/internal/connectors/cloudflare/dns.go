package cloudflare

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
)

const (
	permZone = "Zone Read"
	permDNS  = "DNS Edit"
)

// cfRecord is a record as the API reads it.
type cfRecord struct {
	ID       string          `json:"id"`
	Name     string          `json:"name"`
	Type     string          `json:"type"`
	Content  string          `json:"content"`
	TTL      int             `json:"ttl"`
	Proxied  bool            `json:"proxied"`
	Priority *int            `json:"priority"`
	Data     json.RawMessage `json:"data"`
}

// record is r as a libdns record: relative name, automatic TTL as 0, MX and
// CAA in their text form. A proxied one carries proxied=true.
func (r cfRecord) record(zone string) libdns.Record {
	rr := libdns.RR{Name: relative(r.Name, zone), Type: r.Type, Data: r.Content}
	if r.TTL > 1 {
		rr.TTL = time.Duration(r.TTL) * time.Second
	}
	switch r.Type {
	case "MX":
		if r.Priority != nil {
			rr.Data = strconv.Itoa(*r.Priority) + " " + r.Content
		}
	case "TXT":
		rr.Data = unchunk(r.Content)
	case "CAA":
		var d struct {
			Flags int    `json:"flags"`
			Tag   string `json:"tag"`
			Value string `json:"value"`
		}
		if json.Unmarshal(r.Data, &d) == nil && d.Tag != "" {
			rr.Data = fmt.Sprintf("%d %s %q", d.Flags, d.Tag, d.Value)
		}
	}
	if r.Proxied {
		return connectors.OptRecord{Rec: rr, Options: map[string]string{"proxied": "true"}}
	}
	return rr
}

// unchunk is a TXT value read as one or more quoted strings separated by
// spaces (Cloudflare splits long values) joined; anything else as it is.
func unchunk(c string) string {
	var out strings.Builder
	rest := strings.TrimSpace(c)
	for rest != "" {
		q, err := strconv.QuotedPrefix(rest)
		if err != nil {
			return c
		}
		s, err := strconv.Unquote(q)
		if err != nil {
			return c
		}
		out.WriteString(s)
		rest = rest[len(q):]
		t := strings.TrimLeft(rest, " ")
		if t != "" && len(t) == len(rest) {
			return c
		}
		rest = t
	}
	return out.String()
}

func proxied(r libdns.Record) bool {
	o, ok := r.(connectors.OptRecord)
	return ok && o.Options["proxied"] == "true"
}

func relative(name, zone string) string {
	name = normal(name)
	if name == zone {
		return "@"
	}
	return strings.TrimSuffix(name, "."+zone)
}

func fqdn(name, zone string) string {
	if name == "" || name == "@" {
		return zone
	}
	return strings.TrimSuffix(name, ".") + "." + zone
}

// body is r as the API takes it. A proxied record has the automatic TTL.
func body(r libdns.Record, zone string) map[string]any {
	rr := r.RR()
	m := map[string]any{"name": fqdn(rr.Name, zone), "type": rr.Type, "ttl": 1}
	if rr.TTL > 0 {
		m["ttl"] = int(rr.TTL.Seconds())
	}
	if proxied(r) {
		m["proxied"], m["ttl"] = true, 1
	}
	f := strings.Fields(rr.Data)
	switch strings.ToUpper(rr.Type) {
	case "MX":
		if len(f) == 2 {
			p, _ := strconv.Atoi(f[0])
			m["priority"], m["content"] = p, f[1]
			return m
		}
	case "SRV":
		if len(f) == 4 {
			n := make([]int, 3)
			for i := range n {
				n[i], _ = strconv.Atoi(f[i])
			}
			m["data"] = map[string]any{"priority": n[0], "weight": n[1], "port": n[2], "target": f[3]}
			return m
		}
	case "CAA":
		if len(f) >= 3 {
			fl, _ := strconv.Atoi(f[0])
			v, _ := strconv.Unquote(strings.Join(f[2:], " "))
			if v == "" {
				v = strings.Join(f[2:], " ")
			}
			m["data"] = map[string]any{"flags": fl, "tag": f[1], "value": v}
			return m
		}
	}
	m["content"] = rr.Data
	return m
}

// same: one record by name, type and value (a host without case or trailing dot).
func same(a, b libdns.Record) bool {
	x, y := a.RR(), b.RR()
	if !strings.EqualFold(x.Name, y.Name) || !strings.EqualFold(x.Type, y.Type) {
		return false
	}
	switch strings.ToUpper(x.Type) {
	case "MX", "CNAME", "SRV", "NS", "PTR":
		return strings.EqualFold(strings.TrimSuffix(x.Data, "."), strings.TrimSuffix(y.Data, "."))
	}
	return x.Data == y.Data
}

// zoned is a record list with the ids Cloudflare keeps them by.
type zoned struct {
	id   string
	name string
	recs []cfRecord
}

func (a *Account) load(ctx context.Context, name string) (zoned, error) {
	z, err := a.zoneOf(ctx, name)
	if err != nil {
		return zoned{}, err
	}
	out := zoned{id: z.ID, name: normal(z.Name)}
	err = a.pages(ctx, "/zones/"+z.ID+"/dns_records", url.Values{}, "DNS Read", 100, func(raw json.RawMessage) error {
		var p []cfRecord
		if err := json.Unmarshal(raw, &p); err != nil {
			return err
		}
		out.recs = append(out.recs, p...)
		return nil
	})
	return out, err
}

// batchMax is how many records one batch call may carry: Cloudflare's Free
// plan allows 200 per action (Pro and up 3,500).
const batchMax = 200

// batch runs deletes and posts (Cloudflare does deletes first in a call).
// Work over batchMax goes in several calls; the delete and the post of one
// name always share a call.
func (a *Account) batch(ctx context.Context, z zoned, del []string, post []map[string]any) error {
	type work struct {
		del  []string
		post []map[string]any
	}
	var order []string
	byName := map[string]*work{}
	at := func(name string) *work {
		name = normal(name)
		if byName[name] == nil {
			byName[name] = &work{}
			order = append(order, name)
		}
		return byName[name]
	}
	for _, id := range del {
		name := ""
		for _, c := range z.recs {
			if c.ID == id {
				name = c.Name
			}
		}
		w := at(name)
		w.del = append(w.del, id)
	}
	for _, m := range post {
		name, _ := m["name"].(string)
		w := at(name)
		w.post = append(w.post, m)
	}
	var d []string
	var p []map[string]any
	flush := func() error {
		if len(d) == 0 && len(p) == 0 {
			return nil
		}
		b := map[string]any{}
		if len(d) > 0 {
			ds := make([]map[string]string, len(d))
			for i, id := range d {
				ds[i] = map[string]string{"id": id}
			}
			b["deletes"] = ds
		}
		if len(p) > 0 {
			b["posts"] = p
		}
		d, p = nil, nil
		_, err := a.call(ctx, http.MethodPost, "/zones/"+z.id+"/dns_records/batch", nil, b, nil, permDNS)
		return err
	}
	for _, n := range order {
		w := byName[n]
		if len(d)+len(p)+len(w.del)+len(w.post) > batchMax {
			if err := flush(); err != nil {
				return err
			}
		}
		d, p = append(d, w.del...), append(p, w.post...)
	}
	return flush()
}

func (z zoned) match(rs []libdns.Record, hit func(have, want libdns.Record) bool) (ids []string, gone []libdns.Record) {
	for _, c := range z.recs {
		have := c.record(z.name)
		if slices.ContainsFunc(rs, func(w libdns.Record) bool { return hit(have, w) }) {
			ids, gone = append(ids, c.ID), append(gone, have)
		}
	}
	return
}

// twins are the live records equal to r in name, type and value, split by
// whether they also match its proxied flag.
func (z zoned) twins(r libdns.Record) (exact, other []cfRecord) {
	for _, c := range z.recs {
		if have := c.record(z.name); same(have, r) {
			if proxied(have) == proxied(r) {
				exact = append(exact, c)
			} else {
				other = append(other, c)
			}
		}
	}
	return
}

// plan is what a batch needs to make r live: nothing when it is there
// as asked; else its twin of the other flag goes (once) and r is posted.
type plan struct {
	z    zoned
	del  []string
	post []map[string]any
}

func (p *plan) drop(id string) {
	if !slices.Contains(p.del, id) {
		p.del = append(p.del, id)
	}
}

func (p *plan) add(r libdns.Record, gone []string) {
	exact, other := p.z.twins(r)
	if slices.ContainsFunc(exact, func(c cfRecord) bool { return !slices.Contains(gone, c.ID) }) {
		return
	}
	for _, c := range other {
		p.drop(c.ID)
	}
	p.post = append(p.post, body(r, p.z.name))
}

func (a *Account) Zones(ctx context.Context) ([]connectors.Zone, error) {
	zs, err := a.zoneList(ctx, "")
	if err != nil {
		return nil, a.explain(err)
	}
	out := make([]connectors.Zone, len(zs))
	for i, z := range zs {
		out[i] = connectors.Zone{Name: normal(z.Name), OurDNS: z.Status == "active"}
	}
	return out, nil
}

func (a *Account) Get(ctx context.Context, zone string) ([]libdns.Record, error) {
	z, err := a.load(ctx, zone)
	if err != nil {
		return nil, a.plain(err)
	}
	out := make([]libdns.Record, len(z.recs))
	for i, c := range z.recs {
		out[i] = c.record(z.name)
	}
	return out, nil
}

// Append adds rs; a record already there (name, type, value) stays one.
func (a *Account) Append(ctx context.Context, zone string, rs []libdns.Record) ([]libdns.Record, error) {
	z, err := a.load(ctx, zone)
	if err != nil {
		return nil, a.plain(err)
	}
	p := plan{z: z}
	for _, r := range rs {
		p.add(r, nil)
	}
	return rs, a.plain(a.batch(ctx, z, p.del, p.post))
}

// Set makes rs the only records of their names and types.
func (a *Account) Set(ctx context.Context, zone string, rs []libdns.Record) ([]libdns.Record, error) {
	z, err := a.load(ctx, zone)
	if err != nil {
		return nil, a.plain(err)
	}
	ids, _ := z.match(rs, func(have, want libdns.Record) bool {
		h, w := have.RR(), want.RR()
		return strings.EqualFold(h.Name, w.Name) && strings.EqualFold(h.Type, w.Type)
	})
	post := make([]map[string]any, len(rs))
	for i, r := range rs {
		post[i] = body(r, z.name)
	}
	return rs, a.plain(a.batch(ctx, z, ids, post))
}

// Delete removes the records matching rs by name, type and value.
func (a *Account) Delete(ctx context.Context, zone string, rs []libdns.Record) ([]libdns.Record, error) {
	z, err := a.load(ctx, zone)
	if err != nil {
		return nil, a.plain(err)
	}
	ids, gone := z.match(rs, same)
	return gone, a.plain(a.batch(ctx, z, ids, nil))
}

// Replace is connectors.ReplaceDNS: one read, one batch.
func (a *Account) Replace(ctx context.Context, zone string, del, put []libdns.Record) error {
	z, err := a.load(ctx, zone)
	if err != nil {
		return a.plain(err)
	}
	ids, _ := z.match(del, same)
	p := plan{z: z, del: ids}
	for _, r := range put {
		p.add(r, ids)
	}
	return a.plain(a.batch(ctx, z, p.del, p.post))
}

// TakeOver cannot move name servers: the user sets them at the registrar.
func (a *Account) TakeOver(ctx context.Context, zone string) error {
	z, err := a.zoneOf(ctx, zone)
	if err != nil {
		return a.plain(err)
	}
	return errsNS(z)
}

func errsNS(z zone) error {
	if len(z.NameServers) == 0 {
		return errs.Refusedf("Cloudflare does not say which name servers %s needs. Check the zone in Cloudflare.", z.Name)
	}
	return errs.Refusedf("Cloudflare cannot move name servers. At your registrar, set the name servers of %s to %s.", z.Name, strings.Join(z.NameServers, " and "))
}
