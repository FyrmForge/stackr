package domain

import (
	"context"
	"net/netip"
)

// Requested is how many Sync calls have registered, for the coalescing test.
func (s *Syncer) Requested() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.want
}

// SetLookupAddrs swaps the forward-auth resolver; the returned func puts the
// old one back.
func SetLookupAddrs(f func(context.Context, string) []netip.Addr) func() {
	old := lookupAddrs
	lookupAddrs = f
	return func() { lookupAddrs = old }
}
