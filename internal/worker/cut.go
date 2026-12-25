package worker

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"

	"github.com/vishvananda/netlink"
)

// Cut names established flows a tightened rule leaves alive (STACKR-FWD
// returns every non-NEW packet before the port and internet drops). Port > 0:
// the flows of Proto to that original destination port, from a source outside
// Keep (none = all), whose original destination is outside NotDst. Port 0:
// the flows from Src to a destination outside Own. Dst set narrows that to the
// flows from Src to the range Dst, on DstPort when set (any protocol, or tcp
// and udp on that port). Own is still sent, so a worker that ignores Dst cuts
// wider, never weaker.
type Cut struct {
	Proto   string   `json:"proto,omitempty"`
	Port    int      `json:"port,omitempty"`
	Keep    []string `json:"keep,omitempty"`
	NotDst  []string `json:"not_dst,omitempty"`
	Src     string   `json:"src,omitempty"`
	Own     []string `json:"own,omitempty"`
	Dst     string   `json:"dst,omitempty"`
	DstPort int      `json:"dst_port,omitempty"`
}

func inAny(a netip.Addr, nets []string) bool {
	for _, n := range nets {
		if p, err := netip.ParsePrefix(n); err == nil && p.Contains(a) {
			return true
		}
	}
	return false
}

// Match is whether a flow with this original tuple is cut.
func (c Cut) Match(src, dst netip.Addr, proto string, dport int) bool {
	if c.Port > 0 {
		return proto == c.Proto && dport == c.Port && !inAny(src, c.Keep) && !inAny(dst, c.NotDst)
	}
	if c.Src == "" || src.String() != c.Src {
		return false
	}
	if c.Dst != "" {
		p, err := netip.ParsePrefix(c.Dst)
		return err == nil && p.Contains(dst) && (c.DstPort == 0 || (dport == c.DstPort && (proto == "tcp" || proto == "udp")))
	}
	return !inAny(dst, c.Own)
}

type cutFilter []Cut

func (f cutFilter) MatchConntrackFlow(fl *netlink.ConntrackFlow) bool {
	src, ok1 := netip.AddrFromSlice(fl.Forward.SrcIP)
	dst, ok2 := netip.AddrFromSlice(fl.Forward.DstIP)
	if !ok1 || !ok2 {
		return false
	}
	proto := ""
	switch fl.Forward.Protocol {
	case 6:
		proto = "tcp"
	case 17:
		proto = "udp"
	}
	for _, c := range f {
		if c.Match(src.Unmap(), dst.Unmap(), proto, int(fl.Forward.DstPort)) {
			return true
		}
	}
	return false
}

// CutConntrack deletes the flows the cuts name, over netlink (the dependency
// the traffic read already uses).
func CutConntrack(cuts []Cut) error {
	if len(cuts) == 0 {
		return nil
	}
	_, err := netlink.ConntrackDeleteFilters(netlink.ConntrackTable, netlink.FAMILY_V4, cutFilter(cuts))
	return err
}

// cut is POST /v1/conntrack-cut: the body is a JSON list of Cut.
func (s *Server) cut(w http.ResponseWriter, r *http.Request) {
	b, ok := readBody(w, r)
	if !ok {
		return
	}
	var cuts []Cut
	if err := json.Unmarshal(b, &cuts); err != nil {
		fail(w, 400, err)
		return
	}
	del := CutConntrack
	if s.cfg.Cut != nil {
		del = s.cfg.Cut
	}
	if err := del(cuts); err != nil {
		fail(w, 500, fmt.Errorf("conntrack cut: %w", err))
		return
	}
	w.WriteHeader(204)
}
