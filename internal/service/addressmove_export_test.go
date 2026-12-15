package service

import (
	"context"
	"time"
)

// AddChangeForTest records "old is gone, new is the new one" as the watch
// does and judges it (trusted: the evidence passes the foreign records).
func (o *Orchestrator) AddChangeForTest(ctx context.Context, old, new string, nodes []string, trusted bool) error {
	return o.editAddressRow(ctx, func(r *addressRow) error {
		now := time.Now().UTC()
		addChange(r, old, new, nodes, AddressTrust{Local: trusted}, false, now)
		o.judgeAddressRow(ctx, r, now)
		return nil
	})
}

// KickDNSForTest runs the background records sync.
func (o *Orchestrator) KickDNSForTest() { o.dnsKick.Kick() }

// RetryDNSForTest is the 30 s tick's retry; aged says the last sync ended
// and failed long enough ago to be retried.
func (o *Orchestrator) RetryDNSForTest(aged bool) {
	if aged {
		o.dnsSync.back(2 * dnsRetryEvery)
	}
	o.retryDNS()
}

// back makes the last sync look d older (the retry waits minutes).
func (s *dnsState) back(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.at, s.end = s.at.Add(-d), s.end.Add(-d)
}

// RewriteTileRowForTest is the typed rewrite's write step on one tile domain.
func (o *Orchestrator) RewriteTileRowForTest(ctx context.Context, id, old, new, zone string) error {
	zones, err := o.dns.All(ctx)
	if err != nil {
		return err
	}
	cs := []AddressChange{{Old: old, New: new, Zones: []string{zone}}}
	return o.rewriteTileRow(ctx, cs, zones, id, map[string]tileSrc{}, func(AddressChange, string) {})
}

// HoldDNSKicks stops background records syncs from starting: kicks wait.
// The returned release runs one sync if a kick came in meanwhile.
func (o *Orchestrator) HoldDNSKicks() (release func()) {
	k := o.dnsKick
	k.mu.Lock()
	k.busy = true
	k.mu.Unlock()
	return func() {
		k.mu.Lock()
		if k.again && !k.closed {
			k.again = false
			k.wg.Add(1)
			k.mu.Unlock()
			go k.loop()
			return
		}
		k.busy = false
		k.mu.Unlock()
	}
}
