// Package adapter is the one kind that stands in for every installed
// connector: it turns each question stackr asks a Kind or Conn into one
// HTTP request to the connector and its answer back, and Serve is the same
// wire from the connector's side, for any Go kind.
//
// The wire, contract 1: JSON over HTTP, one POST per question under /v1/,
// plus GET /healthz. Every request is {"settings": <the connection's
// settings, as the connector gave them>, ...the question's own fields}.
// Everything that comes back is untrusted: capped, decoded strictly,
// checked, and any fault is a refusal naming the connector.
package adapter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
)

// Limits of the wire.
const (
	// MaxBody caps an answer to stackr and a request to a connector.
	MaxBody = 4 << 20
	// MaxSettings is the most a connection's settings may hold: they are read
	// back with every connection list.
	MaxSettings  = 64 << 10
	ReadTimeout  = 10 * time.Second
	WriteTimeout = 30 * time.Second
	maxZones     = 10000
	maxRecords   = 20000
	maxFacts     = 100
	maxText      = 500
	maxData      = 8192
)

// Paths, all POST except Health.
const (
	Health        = "/healthz"
	PathSetup     = "/v1/setup"
	PathValidate  = "/v1/validate"
	PathShow      = "/v1/show"
	PathZones     = "/v1/dns/zones"
	PathGet       = "/v1/dns/get"
	PathAppend    = "/v1/dns/append"
	PathSet       = "/v1/dns/set"
	PathDelete    = "/v1/dns/delete"
	PathReplace   = "/v1/dns/replace"
	PathTakeover  = "/v1/dns/takeover"
	PathTrusted   = "/v1/tile-ingress/trusted"
	PathFacts     = "/v1/domain/facts"
	ContractHdr   = "X-Stackr-Contract"
	ContractValue = "1"
)

// The error kinds of the wire, and the status each travels with.
const (
	kindInvalid = "invalid" // 400: this field is wrong
	kindRefused = "refused" // 403: refused, because
	kindRetry   = "retry"   // 503: try again later
)

type request struct {
	Settings json.RawMessage   `json:"settings,omitempty"`
	Values   map[string]string `json:"values,omitempty"`
	Zone     string            `json:"zone,omitempty"`
	Records  []record          `json:"records,omitempty"`
	Del      []record          `json:"del,omitempty"`
	Put      []record          `json:"put,omitempty"`
	Ingress  string            `json:"ingress,omitempty"`
}

type record struct {
	Name    string            `json:"name"`
	Type    string            `json:"type"`
	TTL     int64             `json:"ttl"` // seconds, 0 = provider default
	Data    string            `json:"data"`
	Options map[string]string `json:"options,omitempty"`
}

type zone struct {
	Name   string `json:"name"`
	OurDNS bool   `json:"our_dns"`
}

type fact struct {
	Label     string `json:"label"`
	Value     string `json:"value"`
	Warning   string `json:"warning,omitempty"`
	LinkLabel string `json:"link_label,omitempty"`
	LinkURL   string `json:"link_url,omitempty"`
}

type fieldErr struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

type errBody struct {
	Error struct {
		Kind    string     `json:"kind"`
		Message string     `json:"message,omitempty"`
		Fields  []fieldErr `json:"fields,omitempty"`
	} `json:"error"`
}

// Answers.
type (
	setupAnswer struct {
		Settings json.RawMessage `json:"settings"`
		Name     string          `json:"name"`
	}
	showAnswer struct {
		Name   string            `json:"name"`
		Values map[string]string `json:"values"`
	}
	zonesAnswer struct {
		Zones []zone `json:"zones"`
	}
	recordsAnswer struct {
		Records []record `json:"records"`
	}
	trustedAnswer struct {
		Ranges  []string `json:"ranges"`
		Warning string   `json:"warning,omitempty"`
	}
	factsAnswer struct {
		Facts []fact `json:"facts"`
	}
	empty struct{}
)

// Retry is a refusal that is worth trying again: the connector said so, did
// not answer, or was too slow. It is an errs.Refused otherwise.
type Retry struct{ errs.Refused }

func (e Retry) Unwrap() error { return e.Refused }

// IsRetry says err is, or wraps, a Retry.
func IsRetry(err error) bool {
	var r Retry
	return errors.As(err, &r)
}

// recordTypes are the types a connector may name; anything else is refused.
var recordTypes = map[string]bool{}

func init() {
	for _, t := range strings.Fields(`A AAAA AFSDB ALIAS CAA CDNSKEY CDS CERT CNAME DNAME DNSKEY DS FRAME
		HINFO HTTPS LOC MX MXE NAPTR NS OPENPGPKEY PTR RP SMIMEA SPF SRV SSHFP SVCB TLSA TXT URI URL URL301`) {
		recordTypes[t] = true
	}
}

var nameRe = regexp.MustCompile(`^[A-Za-z0-9_*@.-]{0,253}$`)

// relativeName is name as a name inside zone: "@", "" or valid labels, or an
// absolute name ending in "."+zone made relative. Empty labels, a trailing
// dot, labels over 63 characters and "*" anywhere but as the whole first
// label are refused. zone "" accepts relative names only.
func relativeName(name, zone string) (string, bool) {
	if zone != "" && len(name) > len(zone)+1 && strings.EqualFold(name[len(name)-len(zone)-1:], "."+zone) {
		name = name[:len(name)-len(zone)-1]
	}
	if name == "" || name == "@" {
		return name, true
	}
	for i, l := range strings.Split(name, ".") {
		if l == "" || len(l) > 63 || (strings.Contains(l, "*") && (l != "*" || i != 0)) || strings.Trim(l, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-*") != "" {
			return "", false
		}
	}
	return name, true
}

func checkRecord(r *record, zone string) error {
	rel, ok := relativeName(r.Name, zone)
	if !ok || len(r.Name) > 253 {
		return fmt.Errorf("record name %q is not a name inside the zone", short(r.Name))
	}
	r.Name = rel
	switch {
	case !recordTypes[r.Type]:
		return fmt.Errorf("record type %q is not one stackr knows", short(r.Type))
	case r.TTL < 0 || r.TTL > 1<<31:
		return fmt.Errorf("record ttl %d is out of range", r.TTL)
	case len(r.Data) > maxData || hasControl(r.Data, true):
		return errors.New("record data is too long or has control characters")
	case len(r.Options) > 16:
		return errors.New("a record has too many options")
	}
	for k, v := range r.Options {
		if len(k) > 64 || len(v) > 256 || hasControl(k, false) || hasControl(v, false) {
			return errors.New("a record option is too long or has control characters")
		}
	}
	return nil
}

func checkZone(name string) error {
	if name == "" || !nameRe.MatchString(name) {
		return fmt.Errorf("zone name %q is not a DNS name", short(name))
	}
	return nil
}

func hasControl(s string, allowSpace bool) bool {
	for _, r := range s {
		if unicode.IsControl(r) || (!allowSpace && r == ' ') {
			return true
		}
	}
	return false
}

func short(s string) string {
	if len(s) > 40 {
		return s[:40] + "..."
	}
	return s
}

func (r record) libdns() libdns.Record {
	rr := libdns.RR{Name: r.Name, Type: r.Type, Data: r.Data, TTL: time.Duration(r.TTL) * time.Second}
	if len(r.Options) == 0 {
		return rr
	}
	return connectors.OptRecord{Rec: rr, Options: r.Options}
}

func fromLibdns(r libdns.Record) record {
	rr := r.RR()
	w := record{Name: rr.Name, Type: rr.Type, Data: rr.Data, TTL: int64(rr.TTL / time.Second)}
	if o, ok := r.(connectors.OptRecord); ok {
		w.Options = o.Options
	}
	return w
}

// decode is data as one JSON value of type T: unknown fields, trailing
// data and an empty answer (when empty is not allowed) are faults.
func decode(data []byte, out any) error {
	if t := bytes.TrimSpace(data); len(t) == 0 || t[0] != '{' { // null would decode into anything
		return errors.New("the answer is not a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("data after the answer")
	}
	return nil
}

// clean is s as one short line of text, "" when s is too long. Control
// characters become spaces; format characters (bidi overrides, zero width
// joiners) and line and paragraph separators are dropped.

func clean(s string) string {
	if len(s) > maxText {
		return ""
	}
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r):
			return ' '
		case unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp):
			return -1
		}
		return r
	}, strings.TrimSpace(s))
}

func isObject(b json.RawMessage) bool {
	t := bytes.TrimSpace(b)
	return len(t) > 0 && t[0] == '{' && json.Valid(t)
}
