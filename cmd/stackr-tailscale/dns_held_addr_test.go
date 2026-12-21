package main

import (
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func publicA(name string) *dns.A {
	return &dns.A{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300}, A: net.ParseIP("203.0.113.9")}
}

// a self-MX (MX target is the held name) comes with the public A of the held name in the additional section.
func TestHeldNameForwardCarriesNoPublicAddress(t *testing.T) {
	up := startDNS(t, dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		m.Answer = append(m.Answer, &dns.MX{Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeMX, Class: dns.ClassINET, Ttl: 300}, Preference: 10, Mx: "wiki.example.com."})
		m.Extra = append(m.Extra, publicA("wiki.example.com."))
		_ = w.WriteMsg(m)
	}))
	h := NewDNSHandler(netip.MustParseAddr("100.64.0.5"), netip.Addr{})
	h.SetUpstream(up)
	h.SetHosts([]string{"wiki.example.com"})
	r, _, err := (&dns.Client{Timeout: 2 * time.Second}).Exchange(new(dns.Msg).SetQuestion("wiki.example.com.", dns.TypeMX), startDNS(t, h))
	if err != nil {
		t.Fatal(err)
	}
	for _, sec := range [][]dns.RR{r.Answer, r.Ns, r.Extra} {
		for _, rr := range sec {
			if a, ok := rr.(*dns.A); ok {
				t.Errorf("public address for the held name leaked: %v", a)
			}
		}
	}
}

// a CNAME chain target's A records in a forwarded answer for a name below a held host that points at the held name.
func TestBelowHeldAliasToHeldNameCarriesNoPublicAddress(t *testing.T) {
	up := startDNS(t, dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		m.Answer = append(m.Answer,
			&dns.CNAME{Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeCNAME, Class: dns.ClassINET, Ttl: 300}, Target: "wiki.example.com."},
			publicA("wiki.example.com."))
		_ = w.WriteMsg(m)
	}))
	h := NewDNSHandler(netip.MustParseAddr("100.64.0.5"), netip.Addr{})
	h.SetUpstream(up)
	h.SetHosts([]string{"wiki.example.com"})
	r, _, err := (&dns.Client{Timeout: 2 * time.Second}).Exchange(new(dns.Msg).SetQuestion("x.wiki.example.com.", dns.TypeA), startDNS(t, h))
	if err != nil {
		t.Fatal(err)
	}
	for _, rr := range r.Answer {
		if a, ok := rr.(*dns.A); ok {
			t.Errorf("public address of the held name leaked: %v", a)
		}
	}
}

// The CNAME to the held name stays below a held host: the client asks the held name next.
func TestBelowHeldAliasKeepsTheCNAME(t *testing.T) {
	up := startDNS(t, dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		m.Answer = append(m.Answer,
			&dns.CNAME{Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeCNAME, Class: dns.ClassINET, Ttl: 300}, Target: "wiki.example.com."},
			publicA("wiki.example.com."))
		_ = w.WriteMsg(m)
	}))
	h := NewDNSHandler(netip.MustParseAddr("100.64.0.5"), netip.Addr{})
	h.SetUpstream(up)
	h.SetHosts([]string{"wiki.example.com"})
	r, _, err := (&dns.Client{Timeout: 2 * time.Second}).Exchange(new(dns.Msg).SetQuestion("x.wiki.example.com.", dns.TypeA), startDNS(t, h))
	if err != nil || len(r.Answer) != 1 || r.Answer[0].Header().Rrtype != dns.TypeCNAME {
		t.Fatalf("%v %v", r, err)
	}
}
