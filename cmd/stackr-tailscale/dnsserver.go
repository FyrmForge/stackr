package main

import (
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/miekg/dns"
)

// dnsState is one snapshot of what the handler serves: the held hosts, and the
// panel host with whether its private path works right now.
type dnsState struct {
	hosts map[string]bool
	panel string
	ready bool
}

// panelTTL caps every TTL of a public answer for the panel host, so it flips back quickly.
const panelTTL = 30

// DNSHandler answers for the held hosts with our tailnet address, forwards
// names below a held host to public DNS, and refuses the rest. The panel host
// is answered with our address only while its private path is ready, else from
// public DNS, so the panel name never strands.
type DNSHandler struct {
	mu      sync.Mutex
	state   atomic.Pointer[dnsState]
	ip4     netip.Addr
	ip6     netip.Addr
	Upstrm  []string // host:port, tried in order
	timeout time.Duration
}

// SetUpstream replaces the resolvers forwarded to, while queries are served.
func (h *DNSHandler) SetUpstream(ups ...string) {
	h.mu.Lock()
	h.Upstrm = ups
	h.mu.Unlock()
}

func NewDNSHandler(ip4, ip6 netip.Addr) *DNSHandler {
	h := &DNSHandler{ip4: ip4, ip6: ip6, Upstrm: []string{"1.1.1.1:53", "8.8.8.8:53"}, timeout: 3 * time.Second}
	h.SetHosts(nil)
	return h
}

func normHost(x string) string { return strings.ToLower(strings.TrimSuffix(x, ".")) }

// update swaps in a changed copy of the state.
func (h *DNSHandler) update(f func(s *dnsState)) {
	if h == nil { // a node that does not serve has no handler
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s := dnsState{}
	if old := h.state.Load(); old != nil {
		s = *old
	}
	f(&s)
	h.state.Store(&s)
}

func (h *DNSHandler) SetHosts(hosts []string) {
	m := map[string]bool{}
	for _, x := range hosts {
		m[normHost(x)] = true
	}
	h.update(func(s *dnsState) { s.hosts = m })
}

// SetPanel sets the panel host and whether its private path is ready.
func (h *DNSHandler) SetPanel(host string, ready bool) {
	host = normHost(host)
	h.update(func(s *dnsState) { s.panel, s.ready = host, ready && host != "" })
}

// SeedPanel gives a fresh handler the panel host, not ready, unless it already has one.
func (h *DNSHandler) SeedPanel(host string) {
	host = normHost(host)
	h.update(func(s *dnsState) {
		if s.panel == "" {
			s.panel, s.ready = host, false
		}
	})
}

// PanelNotReady marks the panel's private path as not ready.
func (h *DNSHandler) PanelNotReady() {
	h.update(func(s *dnsState) { s.ready = false })
}

func (h *DNSHandler) ServeDNS(w dns.ResponseWriter, r *dns.Msg) {
	m := new(dns.Msg)
	m.SetReply(r)
	if len(r.Question) != 1 || r.Opcode != dns.OpcodeQuery {
		m.Rcode = dns.RcodeRefused
		_ = w.WriteMsg(m)
		return
	}
	q := r.Question[0]
	name := normHost(q.Name)
	st := *h.state.Load()
	hosts := st.hosts
	switch {
	case st.panel != "" && name == st.panel && !st.ready:
		// the private path is broken: the public answer, short lived, never a refusal
		if resp := h.forward(r); resp != nil {
			resp.Id = r.Id
			for _, sec := range [][]dns.RR{resp.Answer, resp.Ns, resp.Extra} {
				for _, rr := range sec {
					if hd := rr.Header(); hd.Rrtype != dns.TypeOPT && hd.Ttl > panelTTL {
						hd.Ttl = panelTTL
					}
				}
			}
			_ = w.WriteMsg(resp)
			return
		}
		m.Rcode = dns.RcodeServerFailure
	case (hosts[name] || (st.panel != "" && name == st.panel)) && q.Qtype != dns.TypeA && q.Qtype != dns.TypeAAAA && !addressMeaning(q.Qtype):
		// the split entry sends every type of the name here: only the addresses are ours, the rest (MX, TXT, CAA...) is the public answer
		if resp := h.forward(r); resp != nil {
			flattenHeld(resp, q.Name, name)
			dropHeldAddrs(resp, hosts, st.panel)
			resp.Id = r.Id
			_ = w.WriteMsg(resp)
			return
		}
		m.Rcode = dns.RcodeServerFailure
	case hosts[name] || (st.panel != "" && name == st.panel):
		m.Authoritative = true
		hdr := dns.RR_Header{Name: q.Name, Rrtype: q.Qtype, Class: dns.ClassINET, Ttl: 30}
		switch q.Qtype {
		case dns.TypeA:
			if h.ip4.IsValid() {
				m.Answer = append(m.Answer, &dns.A{Hdr: hdr, A: net.IP(h.ip4.AsSlice())})
			}
		case dns.TypeAAAA:
			if h.ip6.IsValid() {
				m.Answer = append(m.Answer, &dns.AAAA{Hdr: hdr, AAAA: net.IP(h.ip6.AsSlice())})
			}
		}
	case h.below(hosts, name) || (st.panel != "" && strings.HasSuffix(name, "."+st.panel)):
		if resp := h.forward(r); resp != nil {
			dropHeldAddrs(resp, hosts, st.panel)
			resp.Id = r.Id
			_ = w.WriteMsg(resp)
			return
		}
		m.Rcode = dns.RcodeServerFailure
	default:
		m.Rcode = dns.RcodeRefused
	}
	_ = w.WriteMsg(m)
}

func (*DNSHandler) below(hosts map[string]bool, name string) bool {
	for h := range hosts {
		if strings.HasSuffix(name, "."+h) {
			return true
		}
	}
	return false
}

// addressMeaning are the types that say where a name is or lead to another name: a held name answers
// them here, empty, and never asks the public resolver (it would learn the name, and a public wildcard
// CNAME or HTTPS record would send a browser away from the tailnet address). MX, TXT, CAA and the rest
// carry no address and are forwarded.
func addressMeaning(t uint16) bool {
	switch t {
	case dns.TypeCNAME, dns.TypeDNAME, dns.TypeHTTPS, dns.TypeSVCB, dns.TypeANY:
		return true
	}
	return false
}

// dropHeldAddrs removes, from every section of a forwarded answer, the A and AAAA records a held name (or
// the panel name) has in public DNS: a client takes them for the name's address. A CNAME that points at a held
// name stays, so the client asks again and gets the private address from here.
func dropHeldAddrs(resp *dns.Msg, hosts map[string]bool, panel string) {
	drop := func(sec []dns.RR) []dns.RR {
		return slices.DeleteFunc(sec, func(rr dns.RR) bool {
			t := rr.Header().Rrtype
			if t != dns.TypeA && t != dns.TypeAAAA {
				return false
			}
			o := normHost(rr.Header().Name)
			return hosts[o] || (panel != "" && o == panel)
		})
	}
	resp.Answer, resp.Ns, resp.Extra = drop(resp.Answer), drop(resp.Ns), drop(resp.Extra)
}

// flattenHeld makes a forwarded public answer safe for a held name: a resolver that keeps the public
// CNAME would send the name's A query public too, and one that keeps an NXDOMAIN would drop the name
// altogether. CNAME and DNAME records are removed, what sits at the names they led to (the real MX,
// TXT, CAA data) is kept and re-owned by the held name, and an NXDOMAIN is an empty NOERROR.
func flattenHeld(resp *dns.Msg, qname, name string) {
	if resp.Rcode == dns.RcodeNameError {
		resp.Rcode, resp.Answer, resp.Ns, resp.Extra = dns.RcodeSuccess, nil, nil, nil
		return
	}
	chain := map[string]bool{name: true}
	for grew := true; grew; {
		grew = false
		for _, rr := range resp.Answer {
			if c, ok := rr.(*dns.CNAME); ok && chain[normHost(c.Hdr.Name)] && !chain[normHost(c.Target)] {
				chain[normHost(c.Target)], grew = true, true
			}
		}
	}
	keep := func(sec []dns.RR, reown bool) []dns.RR {
		var out []dns.RR
		for _, rr := range sec {
			if t := rr.Header().Rrtype; t == dns.TypeCNAME || t == dns.TypeDNAME {
				continue
			}
			if reown && chain[normHost(rr.Header().Name)] {
				rr.Header().Name = qname
			}
			out = append(out, rr)
		}
		return out
	}
	resp.Answer, resp.Ns, resp.Extra = keep(resp.Answer, true), keep(resp.Ns, false), keep(resp.Extra, false)
}

func (h *DNSHandler) forward(r *dns.Msg) *dns.Msg {
	c := &dns.Client{Timeout: h.timeout}
	h.mu.Lock()
	ups := slices.Clone(h.Upstrm)
	h.mu.Unlock()
	for _, up := range ups {
		if resp, _, err := c.Exchange(r, up); err == nil {
			return resp
		}
	}
	return nil
}
