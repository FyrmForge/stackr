package domain

import (
	"errors"
	"net/url"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// rowPlan is one row as the build judged it: its route and guards, or why it
// is held, and the gates a visitor passes to get an answer from it.
type rowPlan struct {
	d    store.Domain // as the build reads it: host lower case, path cleaned
	addr string       // the row as stored, host and path: what a problem names
	// err holds the row (503); noRoute leaves it out altogether (it has no
	// address of its own, or another row has it).
	err     error
	noRoute bool
	junk    bool // the stored path could not be cleaned
	orig    store.Domain
	t       TileRoute
	cand    bool // an open row with a path that cannot be read, see openJunk
	ref     RouteRow
	serve   any
	guards  []route
	// gates are what the row asks of a visitor (a login, a visitor list, a
	// proxy requirement), sorted. A held or raw row has one nobody passes.
	gates []string
	// onSecure: an http-only row that is also placed on :443.
	onSecure bool
}

// normRow is the row as the build reads it. Caddy compares hosts and paths
// without case, and a path only matches as cleaned, so the stored row is
// read that way. A path that cannot be cleaned (junk that got into the store)
// is held as wide as HeldPath says, unless openJunk lets it serve.
func normRow(d store.Domain) (store.Domain, error) {
	d.Host = hostKey(d.Host) // no dot: the dotted form is matched anyway
	c, err := CleanPath(d.Path)
	if err != nil {
		c = HeldPath(d.Path)
	}
	d.Path = c
	return d, err
}

// planRows judges every row of every tile in order and decides which
// http-only rows ride :443. A row of a closed host is left out (the
// closed-host route answers it); with private set only the rows of those
// hosts are judged, the way the private listener serves them.
func planRows(in Install, tiles []TileRoute, expand Expand, tlsOn bool, closed, private map[string]bool) [][]*rowPlan {
	out := make([][]*rowPlan, len(tiles))
	var all []*rowPlan
	for i, t := range tiles {
		for _, orig := range t.Domains {
			if k := hostKey(orig.Host); private != nil && !private[k] || private == nil && closed[k] {
				continue
			}
			d, perr := normRow(orig)
			rp := &rowPlan{d: d, addr: orig.Host + orig.Path, err: perr, ref: RouteRow{ID: orig.ID, Sig: RowSig(orig, t), Host: d.Host, Path: d.Path, Raw: orig.RawCaddy != ""}}
			switch {
			case orig.ID != "" && in.Refused[orig.ID] == rp.ref.Sig:
				why := in.RefusedWhy[orig.ID]
				if why == "" {
					why = "the proxy would not load it"
				}
				rp.err = errs.Invalidf("proxy", "The proxy refused this address: %s. It stays held, change the row to try it again.", why)
			case checkIDNA(d.Host) != nil:
				// No matcher can name it (Caddy refuses a bad punycode name, and
				// takes the whole node's config with it), so the row has no route.
				rp.err, rp.noRoute = errs.Invalidf("host", "%q is not a host name", orig.Host), true
			case private != nil && strings.Contains(d.Host, "*"):
				// SNI names are exact here, so a wildcard is never served: reported, not rendered.
				rp.err, rp.noRoute = errors.New("private host is a wildcard"), true
			case private != nil && d.RawCaddy != "":
				rp.err = errors.New("raw Caddy config cannot be served on the private listener")
			default:
				rp.serve, rp.err = domainRoute(d, t, expand, tlsOn)
				if rp.err == nil {
					rp.guards, rp.err = guardRoutes(d, t, in, expand, private != nil)
				}
				if perr != nil {
					rp.err, rp.junk, rp.orig, rp.t = perr, true, orig, t
				}
			}
			rp.gates = gatesOf(d, t, rp.guards, rp.err)
			out[i] = append(out[i], rp)
			all = append(all, rp)
		}
	}
	openJunk(all, in, expand, tlsOn, private != nil)
	all = sameAddress(all)
	if tlsOn && private == nil {
		markSecure(all)
	}
	return out
}

// openJunk gives an open row whose stored path cannot be cleaned what it got
// before: it serves at the path as stored, which Caddy reads as it always
// did. Held wide would close an address that works today. Only when that
// pattern could also catch a request a protected or held row asks more of
// does it stay held, and then at its own path only, never the host. A
// protected row stays held as wide as normRow says.
func openJunk(all []*rowPlan, in Install, expand Expand, tlsOn, private bool) {
	for _, r := range all {
		if !r.junk || r.noRoute || r.d.RawCaddy != "" || len(r.gates) > 0 || r.ref.ID != "" && in.Refused[r.ref.ID] == r.ref.Sig {
			continue
		}
		d := r.d
		d.Path = strings.TrimSpace(r.orig.Path)
		serve, err := domainRoute(d, r.t, expand, tlsOn)
		var guards []route
		if err == nil {
			guards, err = guardRoutes(d, r.t, in, expand, private)
		}
		if err != nil || len(gatesOf(d, r.t, guards, nil)) > 0 {
			continue
		}
		r.d, r.ref.Path = d, d.Path
		r.serve, r.guards, r.err, r.cand = serve, guards, nil, true
	}
	for _, r := range all {
		if !r.cand {
			continue
		}
		for _, o := range all {
			if o != r && !o.cand && !o.noRoute && len(o.asks()) > 0 && reaches(r.d, o.d) {
				r.err = errs.Invalidf("path", "This path cannot be read as written and could catch a protected address, so it stays held.")
				break
			}
		}
	}
}

// reaches: the pattern of a (as stored, so possibly with marks Caddy reads as
// a glob) can match some request that b covers (b's path, or below it). It
// errs towards yes: a pattern reaches b when it matches b's path or a path
// below it, or when one concrete reading of it (a glob mark replaced by a
// character it allows) is b's path or lies below it, or below the pattern's
// own path is b.
func reaches(a, b store.Domain) bool {
	if !hostsOverlap(a.Host, b.Host) {
		return false
	}
	pa, pb := strings.ToLower(a.Path), strings.ToLower(b.Path)
	if pb == "" {
		return true
	}
	forms := []string{pa}
	if u, err := url.PathUnescape(pa); err == nil && u != pa { // /adm%69n* may be read as /admin*
		forms = append(forms, u)
	}
	for _, pa := range forms {
		if reachesForm(pa, pb) {
			return true
		}
	}
	return false
}

func reachesForm(pa, pb string) bool {
	for _, t := range []string{pb, pb + "/x", pb + "/x/x"} {
		if globMatch(pa, t) || globMatch(pa+"/*", t) {
			return true
		}
	}
	for _, c := range concretes(pa) {
		if c == pb || strings.HasPrefix(c, pb+"/") || strings.HasPrefix(pb, c+"/") {
			return true
		}
	}
	// a glob with more segments than pb that fits each of pb's segments
	// (/*/yyy against /admin: it matches /admin/yyy)
	sa, sb := strings.Split(strings.Trim(pa, "/"), "/"), strings.Split(strings.Trim(pb, "/"), "/")
	if len(sa) > len(sb) {
		for i := range sb {
			if ok, err := path.Match(sa[i], sb[i]); err == nil && !ok {
				return false
			}
		}
		return true
	}
	return false
}

// globMatch is how Caddy reads a path pattern: a single trailing * is a
// prefix, else the glob of path.Match.
func globMatch(pattern, p string) bool {
	if strings.Count(pattern, "*") == 1 && strings.HasSuffix(pattern, "*") {
		return strings.HasPrefix(p, pattern[:len(pattern)-1])
	}
	ok, err := path.Match(pattern, p)
	return err == nil && ok
}

// concretes are two readings of a pattern with its glob marks replaced by
// characters they allow (the first and the last of a [set]).
func concretes(p string) []string {
	var out []string
	for _, last := range []bool{false, true} {
		var sb strings.Builder
		rs := []rune(p)
		for i := 0; i < len(rs); i++ {
			switch rs[i] {
			case '*', '?':
				sb.WriteByte('x')
			case '\\':
				if i+1 < len(rs) {
					i++
					sb.WriteRune(rs[i])
				}
			case '[':
				j := slices.Index(rs[i:], ']')
				if j <= 1 {
					sb.WriteByte('x')
					continue
				}
				set := rs[i+1 : i+j]
				if last {
					sb.WriteRune(set[len(set)-1])
				} else {
					sb.WriteRune(set[0])
				}
				i += j
			default:
				sb.WriteRune(rs[i])
			}
		}
		out = append(out, sb.String())
	}
	return out
}

// sameAddress leaves out all but one of the rows that have the same host and
// path once cleaned and compared without case (the store compares them as
// written, Caddy does not). The most protected wins, never the open one; a
// row that is clean beats one that had to be held; else the first stays. The
// ones left out are held (a problem names them, no route). It returns the
// rows that stay.
func sameAddress(all []*rowPlan) []*rowPlan {
	best := map[string]*rowPlan{}
	for _, r := range all {
		if r.noRoute {
			continue
		}
		k := strings.ToLower(r.d.Host) + "\x00" + strings.ToLower(r.d.Path)
		if b := best[k]; b == nil || r.beats(b) {
			best[k] = r
		}
	}
	var keep []*rowPlan
	for _, r := range all {
		if r.noRoute {
			continue
		}
		if b := best[strings.ToLower(r.d.Host)+"\x00"+strings.ToLower(r.d.Path)]; b != r {
			r.err = errs.Invalidf("path", "another row has this address, and it is the more protected one")
			r.noRoute = true
			continue
		}
		keep = append(keep, r)
	}
	return keep
}

func (r *rowPlan) beats(o *rowPlan) bool {
	if len(r.gates) != len(o.gates) {
		return len(r.gates) > len(o.gates)
	}
	return r.unclean() < o.unclean()
}

func (r *rowPlan) unclean() int {
	if r.junk {
		return 1
	}
	return 0
}

// asks is what a request has to pass on :443 to get an answer from the row:
// its gates, or for a held row a gate nobody passes.
func (r *rowPlan) asks() []string {
	if r.err != nil {
		return []string{"held:" + r.addr}
	}
	return r.gates
}

// gatesOf names what a row asks of a visitor before it serves. guards is
// nil for a row that did not build; its extras then stand in for them.
func gatesOf(d store.Domain, t TileRoute, guards []route, err error) []string {
	var gs []string
	for _, g := range guards {
		if k := guardKey(g); k != "" {
			gs = append(gs, k)
		}
	}
	e, _ := ExtrasOf(d)
	if err != nil && guards == nil && d.RawCaddy == "" {
		if e.Allow != nil {
			gs = append(gs, "visitors:"+strings.Join(e.Allow, ","))
		}
		if e.Through != "" && e.Through != ThroughDirect {
			gs = append(gs, "through")
		}
	}
	switch {
	case d.RawCaddy != "":
		gs = append(gs, "raw:"+d.Host+d.Path) // its own JSON may carry a login we cannot read
	case d.RedirectTo == "":
		a := e.BasicAuth
		if a == nil {
			a = t.Protect
		}
		if a != nil {
			gs = append(gs, "basic:"+a.User+"\x00"+a.Password)
		}
		if e.ForwardAuth != nil {
			gs = append(gs, "fwd:"+e.ForwardAuth.URL)
		}
	}
	slices.Sort(gs)
	return slices.Compact(gs)
}

// guardKey is a 403 guard (guard()) as a gate: its reason and the ranges it
// lets through. "" for the guards that never refuse.
func guardKey(g route) string {
	hs, _ := g["handle"].([]route)
	if len(hs) == 0 || hs[0]["handler"] != "log_append" {
		return ""
	}
	var ranges []string
	ms, _ := g["match"].([]route)
	if len(ms) > 0 {
		nots, _ := ms[0]["not"].([]route)
		for _, n := range nots {
			for _, v := range n {
				rs, _ := v.(route)["ranges"].([]string)
				ranges = append(ranges, rs...)
			}
		}
	}
	slices.Sort(ranges)
	return hs[0]["value"].(string) + ":" + strings.Join(ranges, ",")
}

// markSecure decides which http-only rows with a login also ride :443. A
// request there must never get less than it got without the row, so a row
// that would sit before a protected row of another address it overlaps, and
// does not ask everything that one asks, stays off :443 (the old answer).
// Open rows and redirects stay off it: a 301 there leaks the query without
// the login the row would have wanted.
func markSecure(all []*rowPlan) {
	rides := func(r *rowPlan) bool { return r.d.HTTPS || r.err != nil || r.d.RawCaddy != "" || r.candidate() }
	for _, r := range all {
		if !r.candidate() {
			continue
		}
		r.onSecure = true
		for _, o := range all {
			if o == r || len(o.asks()) == 0 || !rides(o) {
				continue
			}
			if overlap(r.d, o.d) && before(placed{host: r.d.Host, path: r.d.Path}, placed{host: o.d.Host, path: o.d.Path}) && !subset(o.asks(), r.gates) {
				r.onSecure = false
				break
			}
		}
	}
}

// candidate: an http-only row with a login that could ride :443.
func (r *rowPlan) candidate() bool {
	return !r.d.HTTPS && r.err == nil && r.d.RawCaddy == "" && r.d.RedirectTo == "" && len(r.gates) > 0
}

func subset(small, big []string) bool {
	for _, g := range small {
		if !slices.Contains(big, g) {
			return false
		}
	}
	return true
}

// overlap: some request can match both rows.
func overlap(a, b store.Domain) bool {
	if !hostsOverlap(a.Host, b.Host) {
		return false
	}
	pa, pb := strings.ToLower(a.Path), strings.ToLower(b.Path)
	return pa == pb || pa == "" || pb == "" || strings.HasPrefix(pa, pb+"/") || strings.HasPrefix(pb, pa+"/")
}

func hostsOverlap(a, b string) bool {
	ha, hb := strings.ToLower(a), strings.ToLower(b)
	wa, wb := strings.HasPrefix(ha, "*."), strings.HasPrefix(hb, "*.")
	switch {
	case ha == hb:
		return true
	case wa && !wb:
		return oneLabelUnder(hb, ha[2:])
	case wb && !wa:
		return oneLabelUnder(ha, hb[2:])
	}
	return false
}

func oneLabelUnder(host, base string) bool {
	l, ok := strings.CutSuffix(host, "."+base)
	return ok && l != "" && !strings.Contains(l, ".")
}

// before is the order Caddy needs (it takes the first match): the panel first,
// exact hosts before wildcards, longer paths first.
func before(a, b placed) bool {
	if (a.host == "") != (b.host == "") {
		return a.host == ""
	}
	if wa, wb := strings.HasPrefix(a.host, "*."), strings.HasPrefix(b.host, "*."); wa != wb {
		return wb
	}
	if sa, sb := strings.HasPrefix(a.path, semiMark), strings.HasPrefix(b.path, semiMark); sa != sb {
		return sa
	}
	if len(a.path) != len(b.path) {
		return len(a.path) > len(b.path)
	}
	if a.host != b.host {
		return a.host < b.host
	}
	return a.path < b.path
}

func sortPlaced(rs []placed) {
	sort.SliceStable(rs, func(i, j int) bool { return before(rs[i], rs[j]) })
}
