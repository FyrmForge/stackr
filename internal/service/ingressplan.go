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
	wants, complete, err := o.hostWants(ctx, hostChange{})
	if err != nil {
		return HostPlan{}, err
	}
	plan := HostPlan{Complete: complete, Hosts: make(map[string]HostPolicy, len(wants))}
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
	Rows  []hostRow         // rows an import adds
	// Cleared: hosts whose stored pick the change clears (a stack file that
	// names none), so the pick no longer quiets the check.
	Cleared map[string]bool
}

// hostRow is a row added by a change.
type hostRow struct {
	Host, Explicit, EnvSlug string
	PR                      bool
}

// hostWants resolves every host under c. complete is false when a host's
// lookup failed; such a host is absent.
func (o *Orchestrator) hostWants(ctx context.Context, c hostChange) (map[string]hostWant, bool, error) {
	ds, err := o.domains.List(ctx)
	if err != nil {
		return nil, false, err
	}
	slices.SortFunc(ds, func(a, b store.Domain) int { return cmp.Compare(a.ID, b.ID) })
	hi := domain.HostIngresses(ds)
	memo, m := map[string]rowFacts{}, ingressMemo{}
	out := map[string]hostWant{}
	complete := true
	failed := map[string]bool{}
	for _, d := range ds {
		host := canonHost(d.Host)
		if failed[host] {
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
			complete = false
			failed[host] = true
			delete(out, host)
		default:
			return nil, false, err
		}
	}
	return out, complete, nil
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
	z, ok, err := o.managedZone(ctx, f.org, d.Host)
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

// checkTileHostRow is CheckHostRow for a row of tile t.
func (o *Orchestrator) checkTileHostRow(ctx context.Context, t Tile, host, explicit string) error {
	if normIngress(explicit) != "" {
		return nil
	}
	env, err := o.store.Environments.Get(ctx, t.EnvironmentID)
	if err != nil {
		return err
	}
	org, err := o.tileOrg(ctx, t)
	if err != nil {
		return err
	}
	return o.CheckHostRow(ctx, org, host, "", env.Slug, env.Type == environment.Ephemeral)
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
	Host      string
	From, To  string // the ingress before and after
	ToPrivate bool
}

// planFlips is the hosts whose Private would flip under c, for the plan shown
// before a tier or env change. It refuses when a host could not be resolved:
// a plan must not hide a flip.
func (o *Orchestrator) planFlips(ctx context.Context, c hostChange) ([]IngressFlip, error) {
	before, ok1, err := o.hostWants(ctx, hostChange{})
	if err != nil {
		return nil, err
	}
	after, ok2, err := o.hostWants(ctx, c)
	if err != nil {
		return nil, err
	}
	if !ok1 || !ok2 {
		return nil, errs.Conflictf("Some addresses could not be checked. Try again once their connections are healthy.")
	}
	var out []IngressFlip
	for h, a := range after {
		if b := before[h]; b.Private != a.Private {
			out = append(out, IngressFlip{Host: h, From: b.Want, To: a.Want, ToPrivate: a.Private})
		}
	}
	slices.SortFunc(out, func(a, b IngressFlip) int { return cmp.Compare(a.Host, b.Host) })
	return out, nil
}
