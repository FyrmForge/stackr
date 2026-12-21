package main

import (
	"context"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func TestPrivateDNSDeclaredDataAndPublicDescendants(t *testing.T) {
	var calls atomic.Int32
	up := startDNS(t, dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
		calls.Add(1)
		resp := new(dns.Msg).SetReply(req)
		resp.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: req.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET}, A: net.ParseIP("192.0.2.10")}}
		_ = w.WriteMsg(resp)
	}))
	const host = "wiki.example.com"
	h := NewDNSHandler(netip.MustParseAddr("100.64.0.1"), netip.Addr{})
	h.SetUpstream(up)
	h.SetInventory([]string{host}, []string{"held." + host}, []PrivateRecord{
		{host, host, "TXT", "environment=development"},
		{host, host, "MX", "10 mx.example.com"},
		{host, "alias." + host, "CNAME", "backend.wiki.example.com"},
		{host, "backend." + host, "AAAA", "2001:db8::1"},
		{host, "other.example.net", "TXT", "out of scope"},
	})
	addr := startDNS(t, h)
	ask := func(name string, typ uint16) *dns.Msg {
		t.Helper()
		r, _, err := (&dns.Client{Timeout: time.Second}).Exchange(new(dns.Msg).SetQuestion(dns.Fqdn(name), typ), addr)
		must(t, err)
		return r
	}
	for _, tc := range []struct {
		name string
		typ  uint16
		want uint16
	}{
		{"Wiki.Example.COM", dns.TypeTXT, dns.TypeTXT},
		{host, dns.TypeMX, dns.TypeMX},
		{host, dns.TypeA, dns.TypeA},
		{host, dns.TypeAAAA, 0},
		{host, dns.TypeCAA, 0},
		{"alias." + host, dns.TypeA, dns.TypeCNAME},
		{"backend." + host, dns.TypeTXT, 0},
		{"backend." + host, dns.TypeAAAA, dns.TypeAAAA},
		{"held." + host, dns.TypeA, 0},
	} {
		r := ask(tc.name, tc.typ)
		if !r.Authoritative || r.Rcode != dns.RcodeSuccess ||
			(tc.want == 0 && len(r.Answer) != 0) ||
			(tc.want != 0 && (len(r.Answer) != 1 || r.Answer[0].Header().Rrtype != tc.want)) {
			t.Errorf("%s type %d: %v", tc.name, tc.typ, r)
		}
	}
	if r := ask("other.example.net", dns.TypeTXT); r.Rcode != dns.RcodeRefused {
		t.Fatalf("a record outside the configured private owner answered: %v", r)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("exact private names reached upstream %d times", n)
	}
	if r := ask("public-child."+host, dns.TypeA); calls.Load() != 1 || len(r.Answer) != 1 {
		t.Fatalf("unrelated public child was not forwarded: %v", r)
	}
}

func TestPrivateDNSCacheRetainsUnknownOwners(t *testing.T) {
	ctx := context.Background()
	box := newMemBox()
	r := &Runtime{St: &delStack{memBox: box}, Log: quietLog}
	r.updatePrivateInventory(ctx, Inventory{Complete: true, Addresses: []Address{{Host: "old.example.com", Private: true}},
		PrivateRecordsGeneration: "one", PrivateRecords: []PrivateRecord{{"old.example.com", "old.example.com", "TXT", "old"}}})
	restarted := &Runtime{St: r.St, Log: quietLog}
	partial := restarted.updatePrivateInventory(ctx, Inventory{Addresses: []Address{{Host: "new.example.com", Private: true}},
		PrivateRecordsGeneration: "two", PrivateRecords: []PrivateRecord{{"new.example.com", "new.example.com", "TXT", "new"}}})
	if len(partial.Held) != 2 || len(partial.Records) != 2 {
		t.Fatalf("incomplete response lost the previous private record: %+v", partial)
	}
	revoked := restarted.updatePrivateInventory(ctx, Inventory{})
	if len(revoked.Held) != 2 || len(revoked.Records) != 0 {
		t.Fatalf("lost permission did not clear private values: %+v", revoked)
	}
	cleared := restarted.updatePrivateInventory(ctx, Inventory{Complete: true})
	if len(cleared.Held) != 0 || len(cleared.Records) != 0 {
		t.Fatalf("complete response did not clear deleted records: %+v", cleared)
	}
}
