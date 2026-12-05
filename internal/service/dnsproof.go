package service

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/libdns/libdns"
	"golang.org/x/net/publicsuffix"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// dnsproof.go proves a domain is the org's before it is managed through a
// connection whose kind an org installed. A connector's claim "I hold zone
// X" is not proof: a managed zone changes how every org's hosts under it are
// treated. stackr has the connector publish a random TXT record in the zone
// and reads it back through its own resolver, never through the connector.

// proofSeams are the DNS lookup and the waits of the check; zero values
// mean production ones. Tests set them through SetDNSProof.
type proofSeams struct {
	lookup func(ctx context.Context, name string) ([]string, error)
	waits  []time.Duration // the wait before each lookup, a new label after each miss
	limit  time.Duration   // the whole check
	cool   time.Duration   // how long after a failed check the zone may not be checked again
	retry  time.Duration   // how long before a failed delete of the check records is tried again
}

// DNSProofSeams stand in for the server's resolver and the check's timing in
// tests; production never sets them.
type DNSProofSeams struct {
	Lookup func(ctx context.Context, name string) ([]string, error)
	Waits  []time.Duration
	Limit  time.Duration
	Cool   time.Duration // 0 = 30 seconds
}

// SetDNSProof installs s. Call it before the first request.
func (o *Orchestrator) SetDNSProof(s DNSProofSeams) {
	o.proof = proofSeams{lookup: s.Lookup, waits: s.Waits, limit: s.Limit, cool: s.Cool}
}

// ProofTimeout is the longest a proof takes: what a request that may run one
// must be allowed to last.
const ProofTimeout = 60 * time.Second

// DetachedProof is ctx for a manage that runs a proof: kept apart from the
// request's cancel and clock (the panel cuts a request at 30 seconds). rest
// has neither: the request keeps it, so an error page renders on it after the
// handler returns, which a deferred cancel would break. work is what the
// manage runs on, cut at twice the proof's time; the caller defers cancel.
func DetachedProof(ctx context.Context) (rest, work context.Context, cancel context.CancelFunc) {
	rest = context.WithoutCancel(ctx)
	work, cancel = context.WithTimeout(rest, 2*ProofTimeout)
	return rest, work, cancel
}

// proofCooldown is how long a zone whose check failed waits before the next
// one: each failure costs the connector calls and a security log row.
const proofCooldown = 30 * time.Second

// deleteRetry is the wait before the one retry of a failed delete of the check records.
const deleteRetry = 5 * time.Second

var proofWaits = []time.Duration{3 * time.Second, 5 * time.Second, 8 * time.Second, 13 * time.Second, 20 * time.Second}

func lookupTXT(ctx context.Context, name string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := net.DefaultResolver.LookupTXT(ctx, name)
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		return nil, nil
	}
	return out, err
}

// ProofNeeded says whether managing domain through DNS connection id of orgID
// would be checked first, for the screen that shows the wait: the connection
// is of a kind an org installed and the domain is not managed through it yet.
func (o *Orchestrator) ProofNeeded(ctx context.Context, orgID *string, id, domain string) bool {
	c, err := o.conns.Of(ctx, orgID, id)
	if err != nil || !o.needsProof(c.Kind) {
		return false
	}
	rows, err := o.dns.ByConnector(ctx, c.ID)
	return err == nil && !slices.ContainsFunc(rows, func(r store.DNSDomain) bool { return r.Name == dnscap.Normal(domain) })
}

// needsProof says whether a connection of kind is one whose domains are
// proven: an org's install. Built in kinds and the server's installs are
// trusted.
func (o *Orchestrator) needsProof(kind string) bool {
	e, ok := o.kinds.Entry(kind)
	return !ok || e.Owner.Scope == connectors.OrgScope // an unknown kind fails closed
}

// proveDomain is the proof for a new managed domain through c; nil when it
// holds. The caller has checked c needs one. It takes no lock the other
// domains or the DNS sync use: the provider calls take the zone's lock one
// at a time.
func (o *Orchestrator) proveDomain(ctx context.Context, c Connector, p dnscap.Provider, domain string) error {
	zone := dnscap.Normal(domain)
	if _, running := o.proving.LoadOrStore(c.ID, true); running { // one proof per connection: the zone is the caller's choice
		return errs.Conflictf("Another domain check is running on this connection. Try again when it ends.")
	}
	defer o.proving.Delete(c.ID)
	key := c.ID + " " + zone
	cool := cmp.Or(o.proof.cool, proofCooldown)
	if err := o.proofCooling(c, zone); err != nil {
		return err
	}

	label := o.label(c.Kind)
	err := o.proof.run(ctx, o.dns.Locked(c.ID, p), zone, label)
	detail := proofDetail(c.OrgID, label)
	if err != nil {
		o.proofFailed.Range(func(k, at any) bool { // forget the old ones
			if time.Since(at.(time.Time)) >= cool {
				o.proofFailed.Delete(k)
			}
			return true
		})
		o.proofFailed.Store(key, time.Now())
		o.proofFailed.Store(c.ID, time.Now())
		slog.Warn("dns: proof of a zone failed", "zone", zone, "connector", label, "err", err)
		_ = o.noted(ctx, nil, securitylog.DNSProofFail, "dns_domain", zone, detail)
		return err
	}
	_ = o.noted(ctx, nil, securitylog.DNSProofPass, "dns_domain", zone, detail)
	return nil
}

// proofCooling is a refusal while a failed check of zone (30 s) or of any
// zone on c (a third of it) is too recent.
func (o *Orchestrator) proofCooling(c Connector, zone string) error {
	cool := cmp.Or(o.proof.cool, proofCooldown)
	for k, wait := range map[string]time.Duration{c.ID + " " + zone: cool, c.ID: cool / 3} {
		if at, ok := o.proofFailed.Load(k); ok && time.Since(at.(time.Time)) < wait {
			return errs.Conflictf("The last check for %s failed a moment ago. Try again shortly.", zone)
		}
	}
	return nil
}

// proofDetail is the security log detail of a proof: the org first, since
// the label is the connector's own text and may say anything, even " org=".
func proofDetail(orgID *string, label string) string {
	org := "server"
	if orgID != nil {
		org = *orgID
	}
	return "org=" + org + " connector=" + connectors.PlainText(label)
}

func (s proofSeams) run(ctx context.Context, p dnscap.Provider, zone, label string) error {
	waits, limit, lookup := s.waits, s.limit, s.lookup
	if waits == nil {
		waits = proofWaits
	}
	if limit == 0 {
		limit = ProofTimeout
	}
	if lookup == nil {
		lookup = lookupTXT
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	var made []libdns.Record
	defer func() {
		if len(made) == 0 {
			return
		}
		dctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer stop()
		_, err := p.Delete(dctx, zone, made)
		if err != nil { // once more after a moment
			select {
			case <-time.After(cmp.Or(s.retry, deleteRetry)):
			case <-dctx.Done():
			}
			_, err = p.Delete(dctx, zone, made)
		}
		if err != nil {
			slog.Warn("dns: check records not deleted", "zone", zone, "connector", label, "err", err)
		}
	}()
	for _, wait := range waits {
		code, name := randHex(16), dnscap.CheckPrefix+randHex(4)
		rec := libdns.RR{Name: name, Type: "TXT", Data: code, TTL: 60 * time.Second}
		made = append(made, rec)
		if _, err := p.Append(ctx, zone, []libdns.Record{rec}); err != nil {
			if ctx.Err() != nil {
				break
			}
			return errs.Refusedf("%s refused the check record for %s.", label, zone)
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		// a name with the final dot is absolute: the resolver never tries the
		// host's search domains on a miss
		got, err := lookup(ctx, name+"."+zone+".")
		if err == nil && slices.Contains(got, code) {
			// a wildcard answers every name: one never written must not
			other, err := lookup(ctx, dnscap.CheckPrefix+randHex(4)+"."+zone+".")
			if err != nil || slices.Contains(other, code) {
				break
			}
			return nil
		}
	}
	return errs.Refusedf("stackr could not find its check record for %s in DNS. A domain can only be managed through a connector that really serves it.", zone)
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// dnsOverlap refuses names (a candidate's zone and its managed name) when
// any is the same as, inside or above the name or the managed name of a row
// managed for someone else: it would change how that owner's hosts are
// treated (the longest match decides a host's zone), and a provider call on
// it would work on their zone. Domains of one owner nest freely.
func (o *Orchestrator) dnsOverlap(ctx context.Context, orgID *string, names ...string) error {
	rows, err := o.dns.All(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if sameOwner(r.OrgID, orgID) {
			continue
		}
		for _, name := range names {
			for _, u := range []string{r.Name, dnscap.Under(r)} {
				if name == u || strings.HasSuffix(name, "."+u) || strings.HasSuffix(u, "."+name) {
					if orgID != nil { // an org is not told whose domain it is
						return errs.Refusedf(dnscap.NotAvailable)
					}
					return errs.Refusedf("%s overlaps a domain that is managed for someone else, so stackr will not manage it here.", name)
				}
			}
		}
	}
	return nil
}

// touchesOthers is dnsOverlap for a connection whose domains are proven,
// asked before any provider call on zone (managed at scope): nil for a
// connection that is trusted.
func (o *Orchestrator) touchesOthers(ctx context.Context, c Connector, zone, scope string) error {
	if !o.needsProof(c.Kind) {
		return nil
	}
	return o.dnsOverlap(ctx, c.OrgID, zone, cmp.Or(scope, zone))
}

func sameOwner(a, b *string) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// proveNew is the check before a NEW managed domain through a connection of
// an org's kind (the only way a managed row is made is Manage, called from
// ManageDNSDomainAdopting): the overlap rule, then the proof when the zone
// is on the account and served by its DNS (else the refusals Manage gives).
// The caller reads the overlap rule again with the insert, since the proof
// takes a while.
func (o *Orchestrator) proveNew(ctx context.Context, c Connector, p dnscap.Provider, domain, under string) error {
	name, under := dnscap.Normal(domain), dnscap.Normal(under)
	if suffix, _ := publicsuffix.PublicSuffix(name); suffix == name {
		return errs.Refusedf("%s is not a domain that can be managed here.", name)
	}
	if err := o.dnsOverlap(ctx, c.OrgID, name, under); err != nil {
		return err
	}
	if err := o.proofCooling(c, name); err != nil {
		return err // before any call to the connector
	}
	if err := o.dns.ZoneServed(ctx, p, name); err != nil {
		return err // never on to Manage without a proof: it asks the connector again
	}
	return o.proveDomain(ctx, c, p, name)
}
