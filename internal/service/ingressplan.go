package service

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tileingress"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// ingressplan.go is the one resolver of what every host wants: validation,
// Caddy, public DNS and the connector inventory all read its HostPlan (named
// so because IngressPlan is the node switch plan in ingressswitch.go).
// Runtime readiness is not part of it (tsRuntime holds that).

// HostPolicy is one canonical host: what it wants and what each consumer does now.
type HostPolicy struct {
	Host        string
	Want        string // "direct" | a connector ingress name | "tailscale"
	Source      string // "host" | "tier" | "pr" | "zone" | "default"
	Private     bool   // Want's entry says public_records:false
	Blocked     string // private but not servable: reason; fail closed
	ConnectorID string // connection carrying Want ("" for direct)
	// Consumer flags (here: straight from Want; the cutover state refines them):
	PublicRoute   bool // false = public listeners answer an exact host as an unknown one (404)
	PublicRecords bool // stackr-owned A/AAAA wanted
	PrivateRoute  bool // rendered on the private listener (default ingress node)
	SplitDNS      bool // the connector should hold a split DNS entry now
}

type HostPlan struct {
	Generation string                // hex sha256 of the sorted (host, flags) list + panel
	Complete   bool                  // false when any lookup failed; never drives cleanup
	Unknown    map[string]string     // hosts whose lookup failed, with their org ("" = not known); never public
	Hosts      map[string]HostPolicy // by canonical (lower case, no trailing dot) host
	Panel      *HostPolicy           // non-nil when panel_tailscale is on
}

func canonHost(h string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
}

// policyOf fills the consumer flags of p from its Want.
func policyOf(p HostPolicy) HostPolicy {
	p.PublicRoute = !p.Private
	p.PublicRecords = !p.Private
	p.PrivateRoute = p.Private && p.Blocked == ""
	p.SplitDNS = p.PrivateRoute
	return p
}

// ingressPlan is what every consumer reads: the wanted policy of every host
// (rawHostPlan) with the cutover step of each host in a move laid over its
// flags (cutover.go), so the proxy, public DNS and the inventory agree per
// step. A host whose lookup fails is left out (never guessed direct) and
// marks the plan incomplete.
func (o *Orchestrator) ingressPlan(ctx context.Context) (HostPlan, error) {
	plan, err := o.rawHostPlan(ctx)
	if err != nil {
		return HostPlan{}, err
	}
	f, err := o.cutoverFacts(ctx)
	if err != nil {
		return HostPlan{}, err
	}
	return applyCutovers(plan, f), nil
}

// rawHostPlan is the wanted policy of every host, flags straight from Want.
func (o *Orchestrator) rawHostPlan(ctx context.Context) (HostPlan, error) {
	wants, failed, err := o.hostWants(ctx, hostChange{})
	if err != nil {
		return HostPlan{}, err
	}
	plan := HostPlan{Complete: len(failed) == 0, Unknown: failed, Hosts: make(map[string]HostPolicy, len(wants))}
	for h, w := range wants {
		plan.Hosts[h] = policyOf(HostPolicy{Host: h, Want: w.Want, Source: w.Source, ConnectorID: w.ConnectorID, Private: w.Private, Blocked: w.Blocked})
	}
	if on, err := o.settings.Get(ctx, "panel_tailscale"); err != nil {
		return HostPlan{}, err
	} else if on == "true" {
		host, err := o.settings.Get(ctx, "panel_domain")
		if err != nil {
			return HostPlan{}, err
		}
		if host = canonHost(host); host != "" {
			// The panel keeps its public route and records; the private side
			// is served once the binding, the connector and its connection are
			// there (the name is not tested: the panel has its own certificate).
			offers, err := o.serverOffers(ctx, ingressMemo{})
			if err != nil {
				return HostPlan{}, err
			}
			so, _, why, err := o.tsState(ctx, offers)
			if err != nil {
				return HostPlan{}, err
			}
			p := &HostPolicy{Host: host, Want: tailscaleIngress, Source: tileingress.SrcDefault, Blocked: why, ConnectorID: so.conn.ID, PublicRoute: true, PublicRecords: true}
			// The split entry waits for the connector to have reached the panel
			// through the private listener (verified TLS), not only for a valid target.
			p.PrivateRoute = why == ""
			p.SplitDNS = why == "" && o.tsProbed(ctx, host)
			plan.Panel = p
		}
	}
	plan.Generation = generation(plan)
	return plan, nil
}

// panelSplitKey is the settings key of the last panel split DNS decision,
// kept so a restart (no probe status yet) does not drop the entry. It is
// bound to the install, the connection and the host it was made for.
const panelSplitKey = "ingress.panel_split"

type panelSplit struct {
	InstallID    string `json:"install_id"`
	ConnectionID string `json:"connection_id"`
	Host         string `json:"host"`
	Value        bool   `json:"value"`
}

// PanelSplitHeldBack says the panel is served over the tailnet but its split
// DNS entry waits for the connector's probe.
func (o *Orchestrator) PanelSplitHeldBack(ctx context.Context) (bool, error) {
	plan, err := o.rawHostPlan(ctx)
	if err != nil {
		return false, err
	}
	return plan.Panel != nil && plan.Panel.PrivateRoute && !plan.Panel.SplitDNS, nil
}

// tsProbed says whether the bound connector's last fresh probe reached host
// through the private listener. With no status since boot the last stored
// answer stands, only when it was made for this install, connection and host.
func (o *Orchestrator) tsProbed(ctx context.Context, host string) bool {
	return o.tsProbedAt(ctx, host, time.Now())
}

func (o *Orchestrator) tsProbedAt(ctx context.Context, host string, now time.Time) bool {
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil || !bound || b.State != tsActive {
		return false
	}
	me := panelSplit{InstallID: b.InstallID, ConnectionID: b.ConnectorID, Host: host}
	var last panelSplit
	if raw, _, _ := o.store.Settings.Get(ctx, panelSplitKey); raw != "" {
		_ = json.Unmarshal([]byte(raw), &last)
	}
	s, ok := o.tsRuntimeOf(b.InstallID)
	if m, paused := o.tsPauseOf(ctx); paused && m.InstallID == me.InstallID && m.ConnectionID == me.ConnectionID && m.Host == host {
		// paused (tspanelwatch.go): only a probe posted after the pause brings the entry back,
		// not the stored answer and not a probe that came before
		return m.verifiedSince(s, ok, now)
	}
	if !ok {
		last.Value = last.Value && last.InstallID == me.InstallID && last.ConnectionID == me.ConnectionID && last.Host == me.Host
		return last.Value
	}
	me.Value = s.ProbedOK(host, now)
	if me.Value {
		o.ts.noteProbeOK(me.InstallID, host)
	} else if last.Value && last.InstallID == me.InstallID && last.ConnectionID == me.ConnectionID && last.Host == me.Host {
		// a restart or an update gives a status without a probe, or a failed first probe: keep the
		// entry until no good probe was seen for tsSilence (the connector answers the host itself meanwhile)
		me.Value = o.tsHoldProbe(me.InstallID, host, s, now)
	}
	if me != last {
		if raw, err := json.Marshal(me); err == nil {
			_ = o.store.Settings.Set(ctx, panelSplitKey, string(raw))
		}
	}
	return me.Value
}

func generation(p HostPlan) string {
	var lines []string
	line := func(h HostPolicy) string {
		return fmt.Sprintf("%s|%s|%s|%t%t%t%t|%s", h.Host, h.Want, h.ConnectorID, h.PublicRoute, h.PublicRecords, h.PrivateRoute, h.SplitDNS, h.Blocked)
	}
	for _, h := range p.Hosts {
		lines = append(lines, line(h))
	}
	slices.Sort(lines)
	if p.Panel != nil {
		lines = append(lines, "panel|"+line(*p.Panel))
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}

// hostWant is what one host resolves to.
type hostWant struct {
	Want, Source, ConnectorID string
	Private                   bool
	Blocked                   string
}

// rowFacts is where a domain row sits: its org and its env.
type rowFacts struct {
	org, envID, slug string
	pr               bool
}

func (o *Orchestrator) rowFactsOf(ctx context.Context, tileID string, memo map[string]rowFacts) (rowFacts, error) {
	if f, ok := memo[tileID]; ok {
		return f, nil
	}
	t, err := o.tiles.Get(ctx, tileID)
	if err != nil {
		return rowFacts{}, err
	}
	env, err := o.store.Environments.Get(ctx, t.EnvironmentID)
	if err != nil {
		return rowFacts{}, err
	}
	org, err := o.tileOrg(ctx, t)
	if err != nil {
		return rowFacts{}, err
	}
	f := rowFacts{org: org, envID: env.ID, slug: env.Slug, pr: env.Type == environment.Ephemeral}
	memo[tileID] = f
	return f, nil
}

// hostChange is a hypothetical edit, laid over what is stored.
type hostChange struct {
	OrgID string
	// Tiers: a tier slug to its ingress default under the change; a nil
	// value is a tier that does not exist (deleted, or renamed away).
	Tiers map[string]*string
	PR    *string           // the org's PR default
	Envs  map[string]string // env id to its new slug (a rename)
	Zones map[string]string // managed domain id to its new default ingress ("" = direct)
	// ZoneEdit: a managed domain id to its row after the change (a new scope,
	// a new "available to"); ZoneGone: managed domains the change forgets. A
	// host that falls out of a zone, or whose org may no longer use it, is
	// served direct.
	ZoneEdit map[string]store.DNSDomain
	ZoneGone map[string]bool
	// Quiet is a host the person edits by hand: its own flip to private needs
	// no confirm (a flip to public, or of any other host, still does).
	Quiet string
	Rows  []hostRow // rows a change adds, edits or removes (see hostRow)
	// Cleared: hosts whose stored pick the change clears (a stack file that
	// names none), so the pick no longer quiets the check.
	Cleared map[string]bool
}

// hostRow is a row a change adds (ID ""), edits (ID of the stored row) or
// removes (Remove). Explicit is the ingress it names, "" for none. A new row
// sits in the env EnvSlug of c.OrgID (PR: a PR env) unless TileID names its
// real tile.
type hostRow struct {
	ID, TileID              string
	Host, Explicit, EnvSlug string
	PR, Remove              bool
}

// simulateRows lays c.Rows over ds the way leaf/domain writes them: a row
// that names an ingress (new, changed or moved to another host) is written to
// every row of its host in the same org (alignHost); a new or moved row naming
// none takes its siblings' name (joinHost). Nothing is stored. memo gets the facts of rows with no tile.
func (o *Orchestrator) simulateRows(ctx context.Context, ds []store.Domain, c hostChange, memo map[string]rowFacts) ([]store.Domain, error) {
	if len(c.Rows) == 0 {
		return ds, nil
	}
	out := slices.Clone(ds)
	for i, r := range c.Rows {
		host := canonHost(r.Host)
		row := store.Domain{ID: r.ID, Host: host, TileID: r.TileID, TileIngress: normIngress(r.Explicit)}
		idx := -1
		if r.ID != "" {
			idx = slices.IndexFunc(out, func(d store.Domain) bool { return d.ID == r.ID })
			if idx < 0 {
				continue // already gone
			}
			if r.Remove {
				out = slices.Delete(out, idx, idx+1)
				continue
			}
			row = out[idx]
			row.Host = host
			if r.TileID != "" {
				row.TileID = r.TileID
			}
		} else {
			row.ID = fmt.Sprintf("zz-new-%d", i)
			if row.TileID == "" {
				row.TileID = row.ID
				memo[row.ID] = rowFacts{org: c.OrgID, slug: r.EnvSlug, pr: r.PR}
			}
		}
		f, err := o.rowFactsOf(ctx, row.TileID, memo)
		if err != nil {
			return nil, err
		}
		was, moved := "", false
		if idx >= 0 {
			was, moved = out[idx].TileIngress, canonHost(out[idx].Host) != host
		}
		named := normIngress(r.Explicit)
		// the rows of the host in the row's org, as the write finds them
		var at []int
		var sibs []store.Domain
		for j := range out {
			if j == idx || canonHost(out[j].Host) != host {
				continue
			}
			sf, err := o.rowFactsOf(ctx, out[j].TileID, memo)
			if err != nil {
				return nil, err
			}
			if sf.org == f.org {
				at, sibs = append(at, j), append(sibs, out[j])
			}
		}
		switch {
		case idx < 0 || moved: // joins its host like a new row
			row.TileIngress = named
			row = domain.JoinHost(row, sibs)
			sibs = domain.AlignHost(row, sibs)
		case named != was:
			row.TileIngress = named
			sibs = domain.AlignHost(row, sibs)
		default:
			row.TileIngress = was
		}
		for k, j := range at {
			out[j].TileIngress = sibs[k].TileIngress
		}
		if idx >= 0 {
			out[idx] = row
		} else {
			out = append(out, row)
		}
	}
	return out, nil
}

// hostWants resolves every host under c. complete is false when a host's
// lookup failed; such a host is absent.
func (o *Orchestrator) hostWants(ctx context.Context, c hostChange) (map[string]hostWant, map[string]string, error) {
	ds, err := o.domains.List(ctx)
	if err != nil {
		return nil, nil, err
	}
	memo, m := map[string]rowFacts{}, ingressMemo{}
	if ds, err = o.simulateRows(ctx, ds, c, memo); err != nil {
		return nil, nil, err
	}
	slices.SortFunc(ds, func(a, b store.Domain) int { return cmp.Compare(a.ID, b.ID) })
	hi := domain.HostIngresses(ds)
	out := map[string]hostWant{}
	failed := map[string]string{}
	for _, d := range ds {
		host := canonHost(d.Host)
		if _, bad := failed[host]; bad {
			continue
		}
		w, err := o.wantOf(ctx, d, hi[d.Host], c, memo, m)
		switch {
		case err == nil:
			// Rows of one host that resolve differently (old data, or tiers that
			// disagree) are never settled by row order: a private answer wins,
			// else the first row (lowest id) stands.
			if have, ok := out[host]; !ok || (w.Private && !have.Private) {
				out[host] = w
			}
		case errors.Is(err, errs.ErrNotFound), errors.Is(err, errBrokenConn):
			// never public: the host is left out and named with its org
			f, _ := o.rowFactsOf(ctx, d.TileID, memo)
			failed[host] = f.org
			delete(out, host)
		default:
			return nil, nil, err
		}
	}
	return out, failed, nil
}

var errBrokenConn = errors.New("connection not usable")

// wantOf resolves host d.Host from its first row d.
func (o *Orchestrator) wantOf(ctx context.Context, d store.Domain, explicit string, c hostChange, memo map[string]rowFacts, m ingressMemo) (hostWant, error) {
	f, err := o.rowFactsOf(ctx, d.TileID, memo)
	if err != nil {
		return hostWant{}, err
	}
	slug := f.slug
	if ns, ok := c.Envs[f.envID]; ok {
		slug = ns
	}
	z, ok, err := o.managedZoneWith(ctx, f.org, d.Host, c)
	if _, conflict := errs.IsConflict(err); conflict || (err == nil && !ok) {
		// No managed domain to ask: direct, unless the tailscale name is
		// wanted, which has no public fallback.
		src, name := tileingress.SrcDefault, normIngress(explicit)
		if explicit != "" {
			src = tileingress.SrcHost
		} else {
			td, err := o.envIngressDefault(ctx, f.org, slug, f.pr, c)
			if err != nil {
				return hostWant{}, err
			}
			if name = normIngress(td.Default); name == tailscaleIngress {
				src = td.Source
			}
		}
		if name == tailscaleIngress {
			return hostWant{Want: name, Source: src, Private: true, Blocked: tsNotEligible(nil, d.Host)}, nil
		}
		return hostWant{Want: tileingress.Direct, Source: src}, nil
	}
	if err != nil {
		return hostWant{}, err
	}
	if v, ok := c.Zones[z.ID]; ok {
		z.TileIngress = v
	}
	pk, err := o.pickHostWith(ctx, z, d, explicit, func() (tileingress.Tier, error) {
		return o.envIngressDefault(ctx, f.org, slug, f.pr, c)
	}, m)
	if err != nil {
		return hostWant{}, err
	}
	if pk.kindGone { // a connection that cannot be opened is not "direct"
		return hostWant{}, errBrokenConn
	}
	w := hostWant{Want: pk.Name, Source: pk.Source}
	if pk.Name != tileingress.Direct {
		w.ConnectorID, w.Private, w.Blocked = pk.conn.ID, pk.private, pk.blocked
	}
	return w, nil
}

// CheckHostRow refuses a row of host in org's env envSlug (pr: a PR env)
// that names no ingress (explicit "") when that leaves the host with rows
// whose tiers or PR default give different ingresses. Run before a row is
// saved, from the UI, the API and a stack file. explicit promote.ClearsPick
// is a stack file row that clears the host's stored pick.
func (o *Orchestrator) CheckHostRow(ctx context.Context, orgID, host, explicit, envSlug string, pr bool) error {
	cleared := explicit == promote.ClearsPick
	if !cleared && normIngress(explicit) != "" {
		return nil
	}
	c := hostChange{OrgID: orgID, Rows: []hostRow{{Host: host, EnvSlug: envSlug, PR: pr}}}
	if cleared {
		c.Cleared = map[string]bool{canonHost(host): true}
	}
	return o.checkHostConflicts(ctx, c)
}

// guardTileRow is the guard for a row of tile t: the new row (id "") or the
// edit of row id, naming explicit. It refuses a row that gives its host two
// ingress defaults, and one that flips an address between public and
// private unless confirm is the code it was refused with. A PR env has no one
// to ask: it may not flip an address.
func (o *Orchestrator) guardTileRow(ctx context.Context, t Tile, id, host, explicit, confirm string) error {
	env, err := o.store.Environments.Get(ctx, t.EnvironmentID)
	if err != nil {
		return err
	}
	org, err := o.tileOrg(ctx, t)
	if err != nil {
		return err
	}
	pr := env.Type == environment.Ephemeral
	row := hostRow{ID: id, TileID: t.ID, Host: host, Explicit: explicit, EnvSlug: env.Slug, PR: pr}
	if id == "" && normIngress(explicit) == "" {
		// a new row naming none: only the host's other rows can disagree
		return o.CheckHostRow(ctx, org, host, "", env.Slug, pr)
	}
	if id != "" && normIngress(explicit) == "" {
		// clearing the pick: the rows left, each on its tier's default, must agree
		if d, err := o.domains.Get(ctx, id); err != nil {
			return err
		} else if d.TileIngress != "" {
			ds, err := o.domains.List(ctx)
			if err != nil {
				return err
			}
			ds = slices.DeleteFunc(ds, func(x store.Domain) bool { return canonHost(x.Host) != canonHost(host) })
			if err := o.checkClearedHost(ctx, ds); err != nil {
				return err
			}
		}
	}
	if pr {
		confirm = "" // asked below, refused
	}
	// the address a person edits by hand going private is what they asked for,
	// unless a PR env edits it, or the host also has rows they are not looking at
	quiet := canonHost(host)
	if pr {
		quiet = ""
	} else if all, err := o.domains.List(ctx); err != nil {
		return err
	} else if slices.ContainsFunc(all, func(x store.Domain) bool { return x.ID != id && canonHost(x.Host) == quiet }) {
		quiet = ""
	}
	_, err = o.guard(ctx, hostChange{OrgID: org, Rows: []hostRow{row}, Quiet: quiet}, pinChange{}, confirm)
	if cn := new(ConfirmNeeded); pr && errors.As(err, &cn) {
		return errs.Conflictf("%s is already served another way; a PR env cannot change who can reach it.", cn.Flips[0].Host)
	}
	return err
}

// checkClearedHost refuses an edit that clears a host's explicit ingress when
// the rows left, each on its own tier's default, would not agree: the stored
// pick that kept the check quiet is gone after the edit.
func (o *Orchestrator) checkClearedHost(ctx context.Context, rows []store.Domain) error {
	memo := map[string]rowFacts{}
	defaults := map[string]bool{}
	host := ""
	for _, d := range rows {
		host = canonHost(d.Host)
		f, err := o.rowFactsOf(ctx, d.TileID, memo)
		if err != nil {
			return err
		}
		td, err := o.envIngressDefault(ctx, f.org, f.slug, f.pr, hostChange{})
		if err != nil {
			return err
		}
		defaults[td.Default] = true
	}
	if len(defaults) < 2 {
		return nil
	}
	var vals []string
	for v := range defaults {
		vals = append(vals, cmp.Or(v, "none"))
	}
	slices.Sort(vals)
	return errs.Conflictf("%s would get different ingress defaults (%s). Give it its own ingress first.", host, strings.Join(vals, ", "))
}

// checkHostConflicts refuses c when it leaves the rows of one host, none of
// which names an ingress, with different tier or PR defaults: a host has one
// ingress. Only hosts c touches are looked at; a host with its own pick
// never conflicts.
func (o *Orchestrator) checkHostConflicts(ctx context.Context, c hostChange) error {
	ds, err := o.domains.List(ctx)
	if err != nil {
		return err
	}
	picked := map[string]bool{}
	for h := range domain.HostIngresses(ds) {
		if !c.Cleared[canonHost(h)] {
			picked[canonHost(h)] = true
		}
	}
	type hostSet struct {
		now     map[string]bool
		touched bool
	}
	hosts := map[string]*hostSet{}
	of := func(h string) *hostSet {
		if hosts[h] == nil {
			hosts[h] = &hostSet{now: map[string]bool{}}
		}
		return hosts[h]
	}
	memo := map[string]rowFacts{}
	rowsOnly := len(c.Tiers) == 0 && c.PR == nil && len(c.Envs) == 0
	added := map[string]bool{}
	for _, r := range c.Rows {
		added[canonHost(r.Host)] = true
	}
	for _, d := range ds {
		if rowsOnly && !added[canonHost(d.Host)] { // only the hosts of the added rows can change
			continue
		}
		f, err := o.rowFactsOf(ctx, d.TileID, memo)
		if err != nil {
			return err
		}
		if c.OrgID != "" && f.org != c.OrgID {
			continue
		}
		slug := f.slug
		if ns, ok := c.Envs[f.envID]; ok {
			slug = ns
		}
		base, err := o.envIngressDefault(ctx, f.org, f.slug, f.pr, hostChange{})
		if err != nil {
			return err
		}
		now, err := o.envIngressDefault(ctx, f.org, slug, f.pr, c)
		if err != nil {
			return err
		}
		h := of(canonHost(d.Host))
		h.now[now.Default] = true
		h.touched = h.touched || base.Default != now.Default
	}
	for _, r := range c.Rows {
		h := canonHost(r.Host)
		if r.Explicit != "" {
			picked[h] = true
			continue
		}
		now, err := o.envIngressDefault(ctx, c.OrgID, r.EnvSlug, r.PR, c)
		if err != nil {
			return err
		}
		s := of(h)
		s.now[now.Default] = true
		s.touched = true
	}
	for _, h := range slices.Sorted(maps.Keys(hosts)) {
		s := hosts[h]
		if picked[h] || !s.touched || len(s.now) < 2 {
			continue
		}
		var vals []string
		for v := range s.now {
			vals = append(vals, cmp.Or(v, "none"))
		}
		slices.Sort(vals)
		return errs.Conflictf("%s would get different ingress defaults (%s). Give it its own ingress first.", h, strings.Join(vals, ", "))
	}
	return nil
}

// IngressFlip is a host whose address would move between public and private.
type IngressFlip struct {
	Host      string `json:"host"`
	From      string `json:"from"`
	To        string `json:"to"` // From and To: the ingress before and after
	ToPrivate bool   `json:"to_private"`
}

// planFlips is the hosts whose Private would flip under c, for the plan shown
// before a change. It refuses when a host the change touches could not be
// resolved (one in another org does not matter): a plan must not hide a flip.
func (o *Orchestrator) planFlips(ctx context.Context, c hostChange) ([]IngressFlip, error) {
	return o.flipsBetween(ctx, hostChange{}, c)
}

// flipsBetween is planFlips for a step that starts from the state base makes
// (an org file's tier ingress after the rename of the same file went in).
func (o *Orchestrator) flipsBetween(ctx context.Context, base, c hostChange) ([]IngressFlip, error) {
	before, bad1, err := o.hostWants(ctx, base)
	if err != nil {
		return nil, err
	}
	after, bad2, err := o.hostWants(ctx, c)
	if err != nil {
		return nil, err
	}
	for _, bad := range []map[string]string{bad1, bad2} {
		for h, org := range bad {
			if c.touches(h, org) {
				return nil, errNoCheck
			}
		}
	}
	var out []IngressFlip
	for h, a := range after {
		if b, ok := before[h]; ok && b.Private != a.Private {
			out = append(out, IngressFlip{Host: h, From: b.Want, To: a.Want, ToPrivate: a.Private})
		}
	}
	// a row that moves to another name takes its site along: a private name
	// that leaves for a public one opens the site
	for _, r := range c.Rows {
		if r.ID == "" || r.Remove {
			continue
		}
		d, err := o.domains.Get(ctx, r.ID)
		if errors.Is(err, errs.ErrNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		from, to := canonHost(d.Host), canonHost(r.Host)
		b, a := before[from], after[to]
		_, stays := after[from]
		if from == to || stays || !b.Private || a.Want == "" || a.Private {
			continue
		}
		out = append(out, IngressFlip{Host: to, From: b.Want, To: a.Want})
	}
	sortFlips(out)
	return out, nil
}

// rowFlips is the addresses a stack file row would flip (promote's plan and
// apply ask it before the row is written).
func (o *Orchestrator) rowFlips(ctx context.Context, orgID, envSlug string, pr bool, rowID, host, explicit string) ([]promote.HostFlip, error) {
	fl, err := o.planFlips(ctx, hostChange{OrgID: orgID, Rows: []hostRow{{ID: rowID, Host: host, Explicit: explicit, EnvSlug: envSlug, PR: pr}}})
	out := make([]promote.HostFlip, len(fl))
	for i, f := range fl {
		out[i] = promote.HostFlip{Host: f.Host, ToPrivate: f.ToPrivate}
	}
	return out, err
}
