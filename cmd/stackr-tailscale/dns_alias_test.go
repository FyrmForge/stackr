package main

import (
	"net/netip"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// A forwarded type (TXT) on a held name may carry the public CNAME chain; a stub that caches it then sends A queries public.
func TestHeldNameForwardedAnswerCarriesNoCNAME(t *testing.T) {
	up := startDNS(t, dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		n := r.Question[0].Name
		m.Answer = append(m.Answer,
			&dns.CNAME{Hdr: dns.RR_Header{Name: n, Rrtype: dns.TypeCNAME, Class: dns.ClassINET, Ttl: 300}, Target: "lb.public.example."},
			&dns.TXT{Hdr: dns.RR_Header{Name: "lb.public.example.", Rrtype: dns.TypeTXT, Class: dns.ClassINET}, Txt: []string{"x"}})
		_ = w.WriteMsg(m)
	}))
	h := NewDNSHandler(netip.MustParseAddr("100.64.0.5"), netip.Addr{})
	h.SetUpstream(up)
	h.SetHosts([]string{"wiki.example.com"})
	addr := startDNS(t, h)
	for _, typ := range []uint16{dns.TypeTXT, dns.TypeMX, dns.TypeNS, dns.TypeSRV} {
		r, _, err := (&dns.Client{Timeout: 2 * time.Second}).Exchange(new(dns.Msg).SetQuestion("wiki.example.com.", typ), addr)
		if err != nil {
			t.Fatal(err)
		}
		for _, rr := range r.Answer {
			if rr.Header().Rrtype == dns.TypeCNAME {
				t.Errorf("type %d: held name leaked public CNAME %v", typ, rr)
			}
		}
	}
}

// A forwarded answer with no alias still passes: the public TXT of a held name is the answer.
func TestHeldNameForwardedPlainAnswerPasses(t *testing.T) {
	up := startDNS(t, dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		m.Answer = append(m.Answer, &dns.TXT{Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeTXT, Class: dns.ClassINET}, Txt: []string{"x"}})
		_ = w.WriteMsg(m)
	}))
	h := NewDNSHandler(netip.MustParseAddr("100.64.0.5"), netip.Addr{})
	h.SetUpstream(up)
	h.SetHosts([]string{"wiki.example.com"})
	r, _, err := (&dns.Client{Timeout: 2 * time.Second}).Exchange(new(dns.Msg).SetQuestion("wiki.example.com.", dns.TypeTXT), startDNS(t, h))
	if err != nil || len(r.Answer) != 1 {
		t.Fatalf("%v %v", r, err)
	}
}

// A held name behind a public alias keeps its real MX data (re-owned, the alias gone); a public NXDOMAIN is an empty NOERROR.
func TestHeldNameForwardKeepsDataAndNeverNXDOMAIN(t *testing.T) {
	up := startDNS(t, dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		n := r.Question[0].Name
		if n == "gone.example.com." {
			m.Rcode = dns.RcodeNameError
			_ = w.WriteMsg(m)
			return
		}
		m.Answer = append(m.Answer,
			&dns.CNAME{Hdr: dns.RR_Header{Name: n, Rrtype: dns.TypeCNAME, Class: dns.ClassINET, Ttl: 300}, Target: "mail.public.example."},
			&dns.MX{Hdr: dns.RR_Header{Name: "mail.public.example.", Rrtype: dns.TypeMX, Class: dns.ClassINET, Ttl: 300}, Preference: 10, Mx: "mx.public.example."})
		_ = w.WriteMsg(m)
	}))
	h := NewDNSHandler(netip.MustParseAddr("100.64.0.5"), netip.Addr{})
	h.SetUpstream(up)
	h.SetHosts([]string{"wiki.example.com", "gone.example.com"})
	addr := startDNS(t, h)
	r, _, err := (&dns.Client{Timeout: 2 * time.Second}).Exchange(new(dns.Msg).SetQuestion("wiki.example.com.", dns.TypeMX), addr)
	if err != nil || len(r.Answer) != 1 || r.Answer[0].Header().Name != "wiki.example.com." || r.Answer[0].Header().Rrtype != dns.TypeMX {
		t.Fatalf("MX: %v %v", r, err)
	}
	r, _, err = (&dns.Client{Timeout: 2 * time.Second}).Exchange(new(dns.Msg).SetQuestion("gone.example.com.", dns.TypeTXT), addr)
	if err != nil || r.Rcode != dns.RcodeSuccess || len(r.Answer) != 0 {
		t.Fatalf("NXDOMAIN: %v %v", r, err)
	}
}
