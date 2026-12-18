package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
)

// refusedRows is what lets one bad row of a tile not keep everybody else's
// config from landing. Caddy loads a config whole or not at all and names the
// route it chokes on; the rows behind each route of each config built are
// kept (by config), so the offender is found, held, and the push repeated.
// The row is then remembered (held by every later build, a problem names it)
// until it is edited.
type refusedRows struct {
	mu     sync.Mutex
	rows   map[string]string                                  // row id -> the signature Caddy refused
	why    map[string]string                                  // row id -> why, in short plain words
	routes map[[sha256.Size]byte]map[string][]domain.RouteRow // config -> server -> rows of its routes
}

// snapshot is the refused rows as Install.Refused wants them.
func (r *refusedRows) snapshot() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]string, len(r.rows))
	for k, v := range r.rows {
		out[k] = v
	}
	return out
}

// whys is the reason of every refused row as Install.RefusedWhy wants it.
func (r *refusedRows) whys() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]string, len(r.why))
	for k, v := range r.why {
		out[k] = v
	}
	return out
}

// remember keeps the rows behind the routes of cfg.
func (r *refusedRows) remember(cfg json.RawMessage, servers map[string][]domain.RouteRow) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.routes == nil || len(r.routes) > 64 {
		r.routes = map[[sha256.Size]byte]map[string][]domain.RouteRow{}
	}
	r.routes[sha256.Sum256(cfg)] = servers
}

// alias gives to the config made from cfg (its routes replaced one for one)
// the rows of cfg.
func (r *refusedRows) alias(cfg, made json.RawMessage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m, ok := r.routes[sha256.Sum256(cfg)]; ok {
		r.routes[sha256.Sum256(made)] = m
	}
}

func (r *refusedRows) serversOf(cfg json.RawMessage) map[string][]domain.RouteRow {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.routes[sha256.Sum256(cfg)]
}

func (r *refusedRows) rowAt(cfg json.RawMessage, server string, i int) (domain.RouteRow, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rows := r.routes[sha256.Sum256(cfg)][server]
	if i < 0 || i >= len(rows) || rows[i].ID == "" {
		return domain.RouteRow{}, false
	}
	return rows[i], true
}

// add reports whether the row is newly refused. why is Caddy's answer.
func (r *refusedRows) add(row domain.RouteRow, why error) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.rows == nil {
		r.rows, r.why = map[string]string{}, map[string]string{}
	}
	r.why[row.ID] = refusalWhy(why)
	if r.rows[row.ID] == row.Sig {
		return false
	}
	r.rows[row.ID] = row.Sig
	return true
}

var (
	unknownModule = regexp.MustCompile(`unknown module: http\.(handlers|matchers)\.([A-Za-z0-9_.]+)`)
	badHostName   = regexp.MustCompile(`converting hostname '([^']*)' to ASCII`)
	badRange      = regexp.MustCompile(`parsing CIDR expression '([^']*)'`)
)

// refusalWhy is Caddy's refusal in a few plain words, never its own text.
func refusalWhy(err error) string {
	s := err.Error()
	switch m := unknownModule.FindStringSubmatch(s); {
	case m != nil:
		return "the proxy does not know the " + strings.TrimSuffix(m[1], "s") + " " + m[2]
	case badHostName.MatchString(s):
		return "the proxy cannot read the host name " + badHostName.FindStringSubmatch(s)[1]
	case badRange.MatchString(s):
		return badRange.FindStringSubmatch(s)[1] + " is not an address range"
	case strings.Contains(s, "invalid duration"):
		return "a time is too long"
	case strings.Contains(s, "invalid URL escape"):
		return "a path has a broken % escape"
	}
	return "the proxy would not load it"
}

// refusedRoute is the route Caddy's load error names: "server https: setting
// up route handlers: route 3:".
var refusedRoute = regexp.MustCompile(`server (\S+): setting up route (matchers|handlers): route (\d+):`)

// maxRepairs bounds the pushes one config takes to get past bad rows.
const maxRepairs = 8

// repairPush is a PushNode that, when Caddy refuses the config because of a
// route, replaces all routes of that row with its held 503 and pushes again, up to maxRepairs times. The row is
// remembered, so every later build holds it and raises its problem, and a
// sync is asked for now to do that. It sits under the Syncer's inline pushes
// and its worker lanes alike.
func (o *Orchestrator) repairPush(push func(context.Context, string, json.RawMessage) error) func(context.Context, string, json.RawMessage) error {
	return func(ctx context.Context, node string, cfg json.RawMessage) error {
		err := push(ctx, node, cfg)
		fresh := false
		done := map[string]bool{}
		for try := 0; err != nil && try < maxRepairs; try++ {
			fixed, row, ok := o.holdRefused(cfg, err, done)
			if !ok {
				break
			}
			slog.Warn("proxy: the config was refused over one row, which is held now", "node", node, "row", row.ID, "err", err)
			fresh = o.refused.add(row, err) || fresh
			o.refused.alias(cfg, fixed)
			cfg = fixed
			err = push(ctx, node, cfg)
		}
		if fresh {
			// A new run: the Syncer holds its run lock while this push is in
			// it, so the sync waits for it to finish.
			go func() {
				sctx, cancel := context.WithTimeout(context.Background(), domain.Timeout)
				defer cancel()
				_ = o.SyncProxy(sctx)
			}()
		}
		return err
	}
}

// holdRefused reads Caddy's answer err for cfg and returns cfg with every
// route of the row it names (the login, the guards, the 405, in every server)
// replaced at once by the row's held 503, the route the next build would
// emit. A row whose held route is refused too (its host cannot be named)
// becomes inert, and nothing can reach it by that host anyway. done is the
// rows already held in this repair. ok is false when the answer names no
// route of ours.
func (o *Orchestrator) holdRefused(cfg json.RawMessage, err error, done map[string]bool) (fixed json.RawMessage, row domain.RouteRow, ok bool) {
	m := refusedRoute.FindStringSubmatch(err.Error())
	if m == nil {
		return nil, row, false
	}
	i, _ := strconv.Atoi(m[3])
	row, ok = o.refused.rowAt(cfg, m[1], i)
	if !ok {
		return nil, row, false
	}
	dec := json.NewDecoder(bytes.NewReader(cfg))
	dec.UseNumber()
	var all map[string]any
	if dec.Decode(&all) != nil {
		return nil, row, false
	}
	// each route of the row becomes a held 503: a ; and \ copy (it matches by
	// path_regexp) its held copy, the first of the others the plain held route,
	// any further one nothing to match, nothing to do
	var plain, semi any = map[string]any{}, map[string]any{}
	semiRe := "" // the pattern of the row's own ; and \ copies: a raw row's regexp is not one
	if !done[row.ID] {
		b, _ := json.Marshal(domain.HeldRoute(row.Host, row.Path))
		_ = json.Unmarshal(b, &plain)
		if sm, ok := domain.HeldSemiRoute(row.Host, row.Path); ok {
			b, _ = json.Marshal(sm)
			_ = json.Unmarshal(b, &semi)
			semiRe = semiPattern(semi)
		}
	}
	done[row.ID] = true
	for server, rows := range o.refused.serversOf(cfg) {
		routes := routesIn(all, server)
		gotPlain := false
		// A raw row (its handlers may be a login) has no copy of its own: it holds
		// the ; and \ spellings in the same slot, one route with two matcher sets.
		// An ordinary row without a copy has no gate, so nothing to hold there.
		own := plain
		if semiRe != "" && row.Raw {
			hasCopy := false
			for j, x := range rows {
				hasCopy = hasCopy || x.ID == row.ID && j < len(routes) && semiPattern(routes[j]) == semiRe
			}
			if !hasCopy {
				own = withSemiSet(plain, semi)
			}
		}
		for j, x := range rows {
			if x.ID != row.ID || j >= len(routes) {
				continue
			}
			switch {
			case semiRe != "" && semiPattern(routes[j]) == semiRe:
				routes[j] = semi
			case !gotPlain:
				routes[j], gotPlain = own, true
			default:
				routes[j] = map[string]any{}
			}
		}
	}
	out, merr := json.Marshal(all)
	if merr != nil {
		return nil, row, false
	}
	return out, row, true
}

// withSemiSet is the plain hold with the matcher set of the ; and \ copy added
// to its match list, so one route holds both spellings.
func withSemiSet(plain, semi any) any {
	p, _ := plain.(map[string]any)
	s, _ := semi.(map[string]any)
	pm, _ := p["match"].([]any)
	sm, _ := s["match"].([]any)
	if p == nil || len(pm) == 0 || len(sm) == 0 {
		return plain
	}
	out := map[string]any{}
	for k, v := range p {
		out[k] = v
	}
	out["match"] = append(slices.Clone(pm), sm...)
	return out
}

// semiPattern is the path_regexp pattern of a route that matches by one
// (a ; and \ copy of a row, see domain.withSemis), else "".
func semiPattern(r any) string {
	m, _ := r.(map[string]any)
	ms, _ := m["match"].([]any)
	if len(ms) != 1 {
		return ""
	}
	mm, _ := ms[0].(map[string]any)
	// a copy always excludes the plain paths: a raw regexp that only has the same text is none
	nots, _ := mm["not"].([]any)
	if !slices.ContainsFunc(nots, func(n any) bool {
		nm, _ := n.(map[string]any)
		re, _ := nm["path_regexp"].(map[string]any)
		return re["pattern"] == domain.NoSyntax
	}) {
		return ""
	}
	re, _ := mm["path_regexp"].(map[string]any)
	p, _ := re["pattern"].(string)
	return p
}

func routesIn(all map[string]any, server string) []any {
	apps, _ := all["apps"].(map[string]any)
	h, _ := apps["http"].(map[string]any)
	ss, _ := h["servers"].(map[string]any)
	s, _ := ss[server].(map[string]any)
	rs, _ := s["routes"].([]any)
	return rs
}
