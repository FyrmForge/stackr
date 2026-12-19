package main

import (
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/miekg/dns"
)

// dnsState is one snapshot of what the handler serves: the held hosts, and the
// panel host with whether its private path works right now.
type dnsState struct {
	hosts   map[string]bool
	records map[string][]PrivateRecord
	held    map[string]bool
	panel   string
	ready   bool
}

// DNSHandler answers for the held hosts with our tailnet address, forwards
// names below a held host to public DNS, and refuses the rest. An unavailable
// tailnet-only panel returns an empty answer for its exact name.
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
	h.SetInventory(hosts, nil, nil)
}

func (h *DNSHandler) SetInventory(hosts, held []string, records []PrivateRecord) {
	m := make(map[string]bool, len(hosts))
	for _, host := range hosts {
		m[normHost(host)] = true
	}
	rr := map[string][]PrivateRecord{}
	for _, r := range records {
		owner, name := normHost(r.Owner), normHost(r.Name)
		if m[owner] && (name == owner || strings.HasSuffix(name, "."+owner)) {
			rr[name] = append(rr[name], r)
		}
	}
	private := make(map[string]bool, len(held))
	for _, name := range held {
		private[normHost(name)] = true
	}
	h.update(func(s *dnsState) { s.hosts, s.records, s.held = m, rr, private })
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
		m.Authoritative = true
	case hosts[name] || st.panel != "" && name == st.panel || len(st.records[name]) > 0:
		m.Authoritative = true
		hdr := dns.RR_Header{Name: q.Name, Rrtype: q.Qtype, Class: dns.ClassINET, Ttl: 30}
		if hosts[name] || st.panel != "" && name == st.panel {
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
		}
		for _, r := range st.records[name] {
			typ := dns.StringToType[r.Type]
			if hosts[name] && typ != dns.TypeTXT && typ != dns.TypeMX {
				continue
			}
			if typ == q.Qtype || typ == dns.TypeCNAME && (q.Qtype == dns.TypeA || q.Qtype == dns.TypeAAAA) {
				if answer := privateRR(hdr, typ, r.Value); answer != nil {
					m.Answer = append(m.Answer, answer)
				}
			}
		}
	case st.held[name]:
		m.Authoritative = true
	case h.below(hosts, name) || (st.panel != "" && strings.HasSuffix(name, "."+st.panel)):
		if resp := h.forward(r); resp != nil {
			dropHeldAddrs(resp, st)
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

// dropHeldAddrs removes, from every section of a forwarded answer, the A and AAAA records a held name (or
// the panel name) has in public DNS: a client takes them for the name's address. A CNAME that points at a held
// name stays, so the client asks again and gets the private address from here.
func dropHeldAddrs(resp *dns.Msg, st dnsState) {
	drop := func(sec []dns.RR) []dns.RR {
		return slices.DeleteFunc(sec, func(rr dns.RR) bool {
			t := rr.Header().Rrtype
			if t != dns.TypeA && t != dns.TypeAAAA {
				return false
			}
			o := normHost(rr.Header().Name)
			return st.hosts[o] || st.held[o] || len(st.records[o]) > 0 || st.panel != "" && o == st.panel
		})
	}
	resp.Answer, resp.Ns, resp.Extra = drop(resp.Answer), drop(resp.Ns), drop(resp.Extra)
}

func privateRR(hdr dns.RR_Header, typ uint16, value string) dns.RR {
	hdr.Rrtype = typ
	switch typ {
	case dns.TypeTXT:
		var txt []string
		for len(value) > 255 {
			txt, value = append(txt, value[:255]), value[255:]
		}
		return &dns.TXT{Hdr: hdr, Txt: append(txt, value)}
	case dns.TypeMX:
		prio, host, ok := strings.Cut(value, " ")
		n, err := strconv.ParseUint(prio, 10, 16)
		if ok && err == nil {
			return &dns.MX{Hdr: hdr, Preference: uint16(n), Mx: dns.Fqdn(host)}
		}
	case dns.TypeCNAME:
		return &dns.CNAME{Hdr: hdr, Target: dns.Fqdn(value)}
	case dns.TypeA, dns.TypeAAAA:
		if ip, err := netip.ParseAddr(value); err == nil {
			if typ == dns.TypeA && ip.Is4() {
				return &dns.A{Hdr: hdr, A: net.IP(ip.AsSlice())}
			}
			if typ == dns.TypeAAAA && ip.Is6() && !ip.Is4In6() {
				return &dns.AAAA{Hdr: hdr, AAAA: net.IP(ip.AsSlice())}
			}
		}
	}
	return nil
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
