package service

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/allowlist"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/params"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tier"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/planfile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type (
	ParamScope = params.Scope // Kind org | env | tier | stack_pr | org_pr
	ParamEntry = params.Entry
	Param      = store.Param
)

// ServerParamScope is the server's params (admin only): read by the server
// file's items and by nothing else.
var ServerParamScope = ParamScope(params.ServerScope)

// Params lists a scope's entries. secrets=false never reads a secret row
// (B37): a caller without the right gets params only.
func (o *Orchestrator) Params(ctx context.Context, s ParamScope, secrets bool) ([]Param, error) {
	return o.params.List(ctx, s, secrets)
}

// MaskedParams lists a scope's params and its secrets with the value blank:
// names without reading a secret (B37).
func (o *Orchestrator) MaskedParams(ctx context.Context, s ParamScope) ([]Param, error) {
	return o.params.Masked(ctx, s)
}

// SetParams merges entries into a scope in one transaction: a param over a
// secret is refused before any row moves (B4), a masked secret with no value
// keeps the stored one (B35). Running tiles that read a changed key
// redeploy (B34), and the answer names them.
func (o *Orchestrator) SetParams(ctx context.Context, s ParamScope, es []ParamEntry) ([]Redeploy, error) {
	if err := o.refuseTieredOrg(ctx, s); err != nil {
		return nil, err
	}
	if err := o.checkAllowEdit(ctx, s, es, nil); err != nil {
		return nil, err
	}
	rs, err := o.changeParams(ctx, s, func() error {
		return o.store.Tx(ctx, func(tx store.Tx) error { return params.New(tx.Params).Merge(ctx, s, es) })
	})
	names := make([]string, len(es))
	for i, e := range es {
		names[i] = e.Collection + "/" + e.Name
	}
	return rs, o.noted(ctx, err, securitylog.ParamSet, s.Kind, s.ID, "set "+strings.Join(names, ", "))
}

// CheckParam is an entry's shape (group, name, kind) without writing it,
// so a form can say it beside its own refusals.
func (o *Orchestrator) CheckParam(e ParamEntry) error { return params.Check(e) }

// DeleteParam drops one param or secret; running tiles that read it
// redeploy, and the answer names them.
func (o *Orchestrator) DeleteParam(ctx context.Context, s ParamScope, collection, name string) ([]Redeploy, error) {
	if err := o.refuseTieredOrg(ctx, s); err != nil {
		return nil, err
	}
	if err := o.checkAllowEdit(ctx, s, nil, []string{collection + "." + name}); err != nil {
		return nil, err
	}
	rs, err := o.changeParams(ctx, s, func() error { return o.params.Delete(ctx, s, collection, name) })
	return rs, o.noted(ctx, err, securitylog.ParamDelete, s.Kind, s.ID, "deleted "+collection+"/"+name)
}

// checkAllowEdit is refuseBadAllowValue for the entries a save writes and the
// keys it deletes; an unchanged value is no change.
func (o *Orchestrator) checkAllowEdit(ctx context.Context, s ParamScope, es []ParamEntry, deleted []string) error {
	have, err := o.params.Values(ctx, s, true)
	if err != nil {
		return err
	}
	set, secret, del := map[string]string{}, map[string]bool{}, map[string]bool{}
	for _, k := range deleted {
		del[k] = true
	}
	for _, e := range es {
		k := e.Collection + "." + e.Name
		switch b, ok := have[k]; {
		case e.Kind == params.Secret:
			if !ok || !b.Secret {
				secret[k] = true
			}
		case !ok || b.Secret || b.V != e.Value:
			set[k] = e.Value
		}
	}
	return o.refuseBadAllowValue(ctx, s, set, secret, del)
}

// refuseTieredOrg: a tiered org's org-scope values are read by no env, so a
// write there would be stored and never used.
func (o *Orchestrator) refuseTieredOrg(ctx context.Context, s ParamScope) error {
	if s.Kind != "org" {
		return nil
	}
	ts, err := o.tiers.List(ctx, s.ID)
	if err != nil {
		return err
	}
	if len(ts) > 0 {
		return errs.Conflictf("this org has tiers; use --tier or --pr")
	}
	return nil
}

// envTier is the tier a static env is in; a PR env is in none.
func (o *Orchestrator) envTier(ctx context.Context, e Environment) (Tier, bool, error) {
	if e.Type != environment.Static {
		return Tier{}, false, nil
	}
	st, err := o.stacks.Get(ctx, e.StackID)
	if err != nil {
		return Tier{}, false, err
	}
	return o.tiers.Of(ctx, st.OrgID, e.Slug)
}

// changeParams runs write and redeploys the scope's tiles that read a key
// whose value or kind it moved. An unchanged value restarts nothing.
func (o *Orchestrator) changeParams(ctx context.Context, s ParamScope, write func() error) ([]Redeploy, error) {
	return o.changeParamsFrom(ctx, s, "", write)
}

// changeParamsFrom is changeParams for a write made inside a job that rolls
// out env skipEnv itself (a promote or sync): that env's tiles are left to
// it and only readers elsewhere redeploy ("" = none skipped).
func (o *Orchestrator) changeParamsFrom(ctx context.Context, s ParamScope, skipEnv string, write func() error) ([]Redeploy, error) {
	ts, err := o.stageParams(ctx, s, skipEnv, write)
	if err != nil {
		return nil, err
	}
	return o.redeploy(ctx, ts)
}

// stageParams runs write and returns the tiles that read a key it moved,
// without redeploying them. A stack_pr write also copies its secrets into the
// open PR envs first, so a failed redeploy never leaves a PR env's copy stale.
func (o *Orchestrator) stageParams(ctx context.Context, s ParamScope, skipEnv string, write func() error) ([]Tile, error) {
	before, err := o.params.Values(ctx, s, true)
	if err != nil {
		return nil, err
	}
	if err := write(); err != nil {
		return nil, err
	}
	after, err := o.params.Values(ctx, s, true)
	if err != nil {
		return nil, err
	}
	keys := map[string]bool{}
	for k, v := range after {
		if b, ok := before[k]; !ok || b != v {
			keys[k] = true
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			keys[k] = true
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	ts, err := o.scopeTiles(ctx, s)
	if err != nil {
		return nil, err
	}
	all := ts
	if skipEnv != "" {
		ts = slices.DeleteFunc(ts, func(t Tile) bool { return t.EnvironmentID == skipEnv })
	}
	if ts, err = o.readers(ctx, s, ts, keys, false); err != nil {
		return nil, err
	}
	if s.Kind != "stack_pr" {
		o.syncGateReaders(ctx, s, all, keys)
		return ts, nil
	}
	more, err := o.pushPRSecrets(ctx, s, before, after, keys)
	o.syncGateReaders(ctx, s, all, keys)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, t := range ts {
		seen[t.ID] = true
	}
	for _, t := range more {
		if !seen[t.ID] {
			seen[t.ID] = true
			ts = append(ts, t)
		}
	}
	return ts, nil
}

// syncGateReaders rebuilds the proxy rules when a domain's basic-auth login
// reads a key that moved: the hash lives in the proxy config, no container
// restarts. It reuses readers by showing it each tile with only its gates'
// refs as env. It runs after the value is stored and the readers are known,
// and a failure is logged, never returned: the save stands and the readers
// still redeploy.
func (o *Orchestrator) syncGateReaders(ctx context.Context, s ParamScope, ts []Tile, keys map[string]bool) {
	if err := o.syncGates(ctx, s, ts, keys); err != nil {
		slog.Warn("gate sync after a param change", "scope", s.Kind, "id", s.ID, "err", err)
	}
}

func (o *Orchestrator) syncGates(ctx context.Context, s ParamScope, ts []Tile, keys map[string]bool) error {
	hit, err := o.gateHits(ctx, s, ts, keys)
	if err != nil {
		return err
	}
	ports, err := o.portHits(ctx, s, ts, keys)
	if err != nil {
		return err
	}
	if len(ports) > 0 {
		o.rerouteVIPsAsync(ctx) // the port rules read the new value; nothing restarts
	}
	if len(hit) == 0 {
		return nil
	}
	return o.sync.Sync(ctx)
}

// gateHits is the hosts, sorted, of the domains of ts whose basic-auth login
// or allow list reads a key of keys.
func (o *Orchestrator) gateHits(ctx context.Context, s ParamScope, ts []Tile, keys map[string]bool) ([]string, error) {
	ds, err := o.domains.List(ctx)
	if err != nil {
		return nil, err
	}
	byTile := map[string]Tile{}
	for _, t := range ts {
		byTile[t.ID] = t
	}
	hosts := map[string]string{} // domain id -> host
	var fakes []Tile
	for _, d := range ds {
		t, ok := byTile[d.TileID]
		x, err := domain.ExtrasOf(d)
		if !ok || err != nil {
			continue
		}
		var refs []string
		if x.BasicAuth != nil {
			refs = append(refs, x.BasicAuth.User, x.BasicAuth.Password)
		}
		refs = append(refs, x.Allow...)
		if len(refs) > 0 {
			hosts[d.ID] = d.Host
			fakes = append(fakes, Tile{ID: d.ID, EnvironmentID: t.EnvironmentID, StackID: t.StackID, EnvJSON: strings.Join(refs, "\n")})
		}
	}
	hit, err := o.readers(ctx, s, fakes, keys, false)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, t := range hit {
		out = append(out, hosts[t.ID])
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// portHits is the tiles of ts whose published_allow list reads a key of keys.
func (o *Orchestrator) portHits(ctx context.Context, s ParamScope, ts []Tile, keys map[string]bool) ([]Tile, error) {
	var fakes []Tile
	byID := map[string]Tile{}
	for _, t := range ts {
		if refs := allowRefs(t.PublishedAllow); len(refs) > 0 {
			byID[t.ID] = t
			fakes = append(fakes, Tile{ID: t.ID, EnvironmentID: t.EnvironmentID, StackID: t.StackID, EnvJSON: strings.Join(refs, "\n")})
		}
	}
	hit, err := o.readers(ctx, s, fakes, keys, false)
	out := make([]Tile, len(hit))
	for i, h := range hit {
		out[i] = byID[h.ID]
	}
	return out, err
}

// allowRefs is the whole-ref entries of a published_allow column.
func allowRefs(col string) []string {
	var out []string
	for _, l := range tile.Lines(col) {
		if planfile.IsRef(strings.TrimSpace(l)) {
			out = append(out, l)
		}
	}
	return out
}

// resyncAllows rebuilds what the allow lists of the tiles in scope s read,
// after a lock, rename or tier change moved what their refs resolve to: the
// proxy for a domain list, the port rules for a port list. Failures are
// logged; the change stands.
func (o *Orchestrator) resyncAllows(ctx context.Context, s ParamScope) {
	ts, err := o.scopeTiles(ctx, s)
	if err == nil {
		var ds []Domain
		if ds, err = o.domains.List(ctx); err == nil {
			err = o.resyncAllowsOf(ctx, ts, ds)
		}
	}
	if err != nil {
		slog.Warn("allow list sync", "scope", s.Kind, "id", s.ID, "err", err)
	}
}

func (o *Orchestrator) resyncAllowsOf(ctx context.Context, ts []Tile, ds []Domain) error {
	byTile := map[string]bool{}
	var ports bool
	for _, t := range ts {
		byTile[t.ID] = true
		ports = ports || len(allowRefs(t.PublishedAllow)) > 0
	}
	if ports {
		o.rerouteVIPsAsync(ctx)
	}
	for _, d := range ds {
		if x, err := domain.ExtrasOf(d); err == nil && byTile[d.TileID] && len(allowRefs(strings.Join(x.Allow, "\n"))) > 0 {
			return o.sync.Sync(ctx)
		}
	}
	return nil
}

// refuseBadAllowValue refuses a write that would leave an allow list reading
// something it cannot resolve: a changed param whose new value is not an
// address list (per allowlist.Resolve), a param turned secret, or a delete.
// It names the lists, in every env and tier the ref resolves in. del are the
// keys deleted; set the new values of plain params.
func (o *Orchestrator) refuseBadAllowValue(ctx context.Context, s ParamScope, set map[string]string, secret map[string]bool, del map[string]bool) error {
	keys := map[string]bool{}
	for k := range set {
		keys[k] = true
	}
	for k := range secret {
		keys[k] = true
	}
	for k := range del {
		keys[k] = true
	}
	if len(keys) == 0 {
		return nil
	}
	ts, err := o.scopeTiles(ctx, s)
	if err != nil {
		return err
	}
	ds, err := o.domains.List(ctx)
	if err != nil {
		return err
	}
	byTile := map[string]Tile{}
	for _, t := range ts {
		byTile[t.ID] = t
	}
	type owner struct{ name, ref string }
	var owners []owner
	var fakes []Tile
	add := func(name string, t Tile, ref string) {
		fakes = append(fakes, Tile{ID: strconv.Itoa(len(owners)), EnvironmentID: t.EnvironmentID, StackID: t.StackID, EnvJSON: ref})
		owners = append(owners, owner{name, ref})
	}
	for _, t := range ts {
		for _, r := range allowRefs(t.PublishedAllow) {
			add(t.Name+" (port sources)", t, r)
		}
	}
	for _, d := range ds {
		if t, ok := byTile[d.TileID]; ok {
			if x, err := domain.ExtrasOf(d); err == nil {
				for _, r := range allowRefs(strings.Join(x.Allow, "\n")) {
					add(d.Host+" (allow list)", t, r)
				}
			}
		}
	}
	if len(fakes) == 0 {
		return nil
	}
	var bad []string
	for k := range keys {
		hit, err := o.readers(ctx, s, fakes, map[string]bool{k: true}, false)
		if err != nil {
			return err
		}
		for _, h := range hit {
			i, _ := strconv.Atoi(h.ID)
			var why string
			switch v, isSet := set[k]; {
			case del[k]:
				why = "it is deleted"
			case secret[k]:
				why = "a secret cannot be read by a list"
			case isSet:
				if _, err := allowlist.Resolve([]string{owners[i].ref}, func(string) (string, error) { return v, nil }); err != nil {
					why = err.Error()
				}
			}
			if why != "" {
				bad = append(bad, owners[i].name+" reads "+k+": "+why)
			}
		}
	}
	if len(bad) == 0 {
		return nil
	}
	slices.Sort(bad)
	return errs.Conflictf("not an address list for %s", strings.Join(slices.Compact(bad), "; "))
}

// pushPRSecrets copies a changed secret of the stack's pr block into every
// open PR env's own scope (a deleted one is deleted there) and returns their
// readers. A plain change never reaches a PR env: it took its copy at creation.
// The copies are one transaction: all PR envs take the change or none does.
func (o *Orchestrator) pushPRSecrets(ctx context.Context, s ParamScope, before, after map[string]params.Value, keys map[string]bool) ([]Tile, error) {
	es, err := o.envs.List(ctx, s.ID)
	if err != nil {
		return nil, err
	}
	var scopes []ParamScope
	var olds []map[string]params.Value
	for _, e := range es {
		if e.Type != environment.Ephemeral {
			continue
		}
		sc := ParamScope{Kind: "env", ID: e.ID}
		old, err := o.params.Values(ctx, sc, true)
		if err != nil {
			return nil, err
		}
		scopes, olds = append(scopes, sc), append(olds, old)
	}
	err = o.store.Tx(ctx, func(tx store.Tx) error {
		pl := params.New(tx.Params)
		for _, sc := range scopes {
			for _, k := range slices.Sorted(maps.Keys(keys)) {
				c, n, _ := strings.Cut(k, ".")
				switch v, ok := after[k]; {
				case ok && v.Secret:
					if err := pl.Merge(ctx, sc, []params.Entry{{Collection: c, Name: n, Kind: params.Secret, Value: v.V}}); err != nil {
						return err
					}
				case !ok && before[k].Secret:
					if err := pl.Delete(ctx, sc, c, n); err != nil && !errors.Is(err, errs.ErrNotFound) {
						return err
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var out []Tile
	for i, sc := range scopes {
		now, err := o.params.Values(ctx, sc, true)
		if err != nil {
			return nil, err
		}
		moved := map[string]bool{}
		for k, v := range now {
			if b, ok := olds[i][k]; !ok || b != v {
				moved[k] = true
			}
		}
		for k := range olds[i] {
			if _, ok := now[k]; !ok {
				moved[k] = true
			}
		}
		if len(moved) == 0 {
			continue
		}
		ts, err := o.scopeTiles(ctx, sc)
		if err != nil {
			return nil, err
		}
		all := ts
		if ts, err = o.readers(ctx, sc, ts, moved, false); err != nil {
			return nil, err
		}
		o.syncGateReaders(ctx, sc, all, moved)
		out = append(out, ts...)
	}
	return out, nil
}

// seedPREnv gives a new PR env its own copy of the stack's pr block, secrets
// included.
func (o *Orchestrator) seedPREnv(ctx context.Context, e Environment) error {
	have, err := o.params.Values(ctx, ParamScope{Kind: "stack_pr", ID: e.StackID}, true)
	if err != nil {
		return err
	}
	var es []params.Entry
	for _, k := range slices.Sorted(maps.Keys(have)) {
		c, n, _ := strings.Cut(k, ".")
		kind := params.Param
		if have[k].Secret {
			kind = params.Secret
		}
		es = append(es, params.Entry{Collection: c, Name: n, Kind: kind, Value: have[k].V})
	}
	return o.store.Tx(ctx, func(tx store.Tx) error {
		return params.New(tx.Params).Merge(ctx, ParamScope{Kind: "env", ID: e.ID}, es)
	})
}

// writeParams is the hook a promote or sync writes its params through, so
// readers in other envs redeploy.
func (o *Orchestrator) writeParams(ctx context.Context, s ParamScope, skipEnv string, write func() error) error {
	_, err := o.changeParamsFrom(ctx, s, skipEnv, write)
	return err
}

// reach is what a change in a scope hits: the ref kind that reads it, the
// [x] qualifier that names it from elsewhere ("" = none), which envs read it
// with no qualifier, and whether its block is locked against [x] readers.
func (o *Orchestrator) reach(ctx context.Context, s ParamScope) (kind params.Kind, qual string, plain func(Environment) bool, locked bool, err error) {
	switch s.Kind {
	case "env":
		e, err := o.envs.Get(ctx, s.ID)
		if err != nil {
			return kind, qual, plain, false, err
		}
		locked = e.Locked
		if t, in, err := o.envTier(ctx, e); err != nil {
			return kind, qual, plain, false, err
		} else if in {
			locked = t.Locked
		}
		return params.KindParam, e.Slug, func(x Environment) bool { return x.ID == e.ID }, locked, nil
	case "tier":
		t, err := o.tiers.Get(ctx, s.ID)
		return params.KindOrgParam, t.Slug, func(x Environment) bool { return x.Slug == t.Slug && x.Type != environment.Ephemeral }, t.Locked, err
	case "stack_pr":
		// a PR env keeps its own copy; only a [pr] ref reads this block
		return params.KindParam, tier.PR, func(Environment) bool { return false }, false, nil
	case "org_pr":
		return params.KindOrgParam, tier.PR, func(x Environment) bool { return x.Type == environment.Ephemeral }, false, nil
	}
	ts, err := o.tiers.List(ctx, s.ID)
	return params.KindOrgParam, "", func(x Environment) bool { return len(ts) == 0 && x.Type != environment.Ephemeral }, false, err
}

// readers keeps the tiles that read one of keys ("collection.name" in s): a
// ref in env values, volume lines or the command, a mounted share's login,
// or a slice ref whose provision_from reads it. A ref reads s plain from an
// env that s is the implicit block of (see reach), or qualified [x] from any
// tile. A :template files line is read from the config repo at deploy, so
// such a tile reads every key, when s is readable from its env (its own
// block, or an unlocked one). nil keys = every key (a lock or tier change
// moves the whole view); qualOnly drops the plain readers (a lock moves
// only what [x] refs see, and a template counts unless s is its own block).
func (o *Orchestrator) readers(ctx context.Context, s ParamScope, ts []Tile, keys map[string]bool, qualOnly bool) ([]Tile, error) {
	kind, qual, plain, locked, err := o.reach(ctx, s)
	if err != nil {
		return nil, err
	}
	envs := map[string]Environment{}
	for _, t := range ts {
		if _, ok := envs[t.EnvironmentID]; ok {
			continue
		}
		if envs[t.EnvironmentID], err = o.envs.Get(ctx, t.EnvironmentID); err != nil {
			return nil, err
		}
	}
	reads := func(t Tile, v string) bool {
		for _, b := range params.Refs(v) {
			r, err := params.Parse(b)
			if err != nil || r.Kind != kind || keys != nil && !keys[r.Slug+"."+r.Name] {
				continue
			}
			if r.Env == "" && !qualOnly && plain(envs[t.EnvironmentID]) || r.Env != "" && r.Env == qual {
				return true
			}
		}
		return false
	}
	viaSlice := map[string]bool{} // env id + slug of a slice whose provision_from reads a key
	for _, t := range ts {
		if t.Kind == tile.Slice && t.ProvisionFrom != nil && reads(t, *t.ProvisionFrom) {
			viaSlice[t.EnvironmentID+"/"+t.Slug] = true
		}
	}
	var out []Tile
	for _, t := range ts {
		own := plain(envs[t.EnvironmentID])
		tmpl := !qualOnly && (own || !locked) || qualOnly && !own
		ok, err := o.tileReads(ctx, t, func(v string) bool { return reads(t, v) }, viaSlice, tmpl)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, t)
		}
	}
	return out, nil
}

func (o *Orchestrator) tileReads(ctx context.Context, t Tile, reads func(string) bool, viaSlice map[string]bool, tmpl bool) (bool, error) {
	if reads(t.EnvJSON) || reads(t.Volumes) || reads(t.Command) {
		return true, nil
	}
	for _, l := range tile.Lines(t.Files) {
		if tmpl && strings.HasSuffix(l, ":template") {
			return true, nil
		}
	}
	for _, b := range params.Refs(t.EnvJSON + "\n" + t.Volumes + "\n" + t.Command) {
		if r, err := params.Parse(b); err == nil && r.Kind == params.KindTile && viaSlice[t.EnvironmentID+"/"+r.Slug] {
			return true, nil
		}
	}
	for _, l := range tile.Lines(t.Volumes) {
		m, err := tile.ParseMount(l)
		if err != nil || m.Kind != tile.MountShare {
			continue
		}
		st, err := o.stacks.Get(ctx, t.StackID)
		if err != nil {
			return false, err
		}
		sh, err := o.volumes.ShareBySlug(ctx, st.OrgID, m.Share)
		if errors.Is(err, errs.ErrNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		if reads(sh.User) || reads(sh.PasswordRef) {
			return true, nil
		}
	}
	return false, nil
}

// ExpandServerRefs resolves the ${{ server.params.<collection>.<name> }} refs
// in one item of the server file (a backup dest key, later a connector
// token). A missing value is errs.Unset naming server.params.<collection>.<name>;
// any other ref form is refused. It is the only reader of the server scope.
func (o *Orchestrator) ExpandServerRefs(ctx context.Context, s string) (string, error) {
	if !params.HasRef(s) {
		return s, nil
	}
	vals, err := o.params.Values(ctx, params.ServerScope, true)
	if err != nil {
		return "", err
	}
	return params.NewResolver(params.Snapshot{ServerParams: vals}).Expand(params.InServerFile, s)
}

// redeployScope redeploys the running tiles a scope's params reach.
func (o *Orchestrator) redeployScope(ctx context.Context, s ParamScope) error {
	ts, err := o.scopeTiles(ctx, s)
	if err != nil {
		return err
	}
	return o.redeployRunning(ctx, ts)
}

// scopeTiles is every tile a scope's params may reach: an env's change
// reaches its whole stack (another env reads it as params.c[x]), a stack_pr's
// likewise; a tier, org_pr or org change reaches the whole org.
func (o *Orchestrator) scopeTiles(ctx context.Context, s ParamScope) ([]Tile, error) {
	orgID := s.ID
	switch s.Kind {
	case "stack_pr":
		return o.tiles.ListByStack(ctx, s.ID)
	case "env":
		e, err := o.envs.Get(ctx, s.ID)
		if err != nil {
			return nil, err
		}
		return o.tiles.ListByStack(ctx, e.StackID)
	case "tier":
		t, err := o.tiers.Get(ctx, s.ID)
		if err != nil {
			return nil, err
		}
		orgID = t.OrgID
	case "org", "org_pr":
	default:
		return nil, nil
	}
	sts, err := o.stacks.List(ctx, orgID)
	if err != nil {
		return nil, err
	}
	var ts []Tile
	for _, st := range sts {
		more, err := o.tiles.ListByStack(ctx, st.ID)
		if err != nil {
			return nil, err
		}
		ts = append(ts, more...)
	}
	return ts, nil
}

// readersOf is the tiles whose view of scope s may have moved, every key
// (see readers).
func (o *Orchestrator) readersOf(ctx context.Context, s ParamScope, qualOnly bool) ([]Tile, error) {
	ts, err := o.scopeTiles(ctx, s)
	if err != nil {
		return nil, err
	}
	return o.readers(ctx, s, ts, nil, qualOnly)
}

// redeployUnion redeploys the running tiles of several lists, each once.
func (o *Orchestrator) redeployUnion(ctx context.Context, lists ...[]Tile) error {
	seen := map[string]bool{}
	var ts []Tile
	for _, l := range lists {
		for _, t := range l {
			if !seen[t.ID] {
				seen[t.ID] = true
				ts = append(ts, t)
			}
		}
	}
	return o.redeployRunning(ctx, ts)
}
