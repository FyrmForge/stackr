package promote

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/address"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domainres"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/params"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/planfile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Change is one line of a plan, planfile's shape. Kind is env | stack |
// param | volume | orphan | create | update | delete | domain | slice |
// operated | image. Values that may be credentials (env, params) never
// appear, only that they moved.
type Change = planfile.Change

// Plan is what a promote would do. Blockers is the one answer to "what
// blocks this promote" (B20): the dry run shows it, the real run refuses
// with it, whoever calls.
type Plan struct {
	Stack    string   `json:"stack"`
	Env      string   `json:"env"`
	Release  int      `json:"release,omitempty"`
	Changes  []Change `json:"changes"`
	Blockers []string `json:"blockers,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	// Opens are the private sites this promote turns public, OpensCode what
	// confirms exactly them: a promote that opens any runs only with that
	// code (WithOpens), and never from a push or an image watch.
	Opens     []string `json:"opens,omitempty"`
	OpensCode string   `json:"opens_code,omitempty"`
	// Unsettled: the env does not run this release in full (its pointer is
	// another release, or a rollout of it stopped), so a plan with no rows
	// still has work: promote moves the pointer or finishes the rollout.
	// Set by the orchestrator on a dry run.
	Unsettled bool `json:"unsettled,omitempty"`
	// Gaps are what the plan can fill in place (an unset secret); they
	// render and never block.
	Gaps []planfile.Gap `json:"gaps,omitempty"`
	// Deployed is the ids of the tiles Apply rolled out, in order (the
	// orchestrator queues on_deploy runs from it). Empty on a dry run.
	Deployed []string `json:"-"`
	// SingleMove is the env pin whose separate approval can unblock this
	// plan. The ordinary promote still refuses every blocker.
	SingleMove  *PlacementWrite `json:"-"`
	moveBlocker int
	// RetainedVolumeChange flags a transfer that would require a separate
	// review of a volume being orphaned or re-adopted.
	RetainedVolumeChange bool `json:"-"`
	// Removed is the ids of the tiles Apply took out (their run logs go).
	Removed []string `json:"-"`
}

func (p *Plan) OnlySingleMove() bool {
	return p.SingleMove != nil && len(p.Blockers) == 1 && p.moveBlocker == 0
}

type fixedReleaseKey struct{}

// WithFixedRelease requires the approved release's image pins and prevents
// rollout from deriving a different release from mutable tags.
func WithFixedRelease(ctx context.Context) context.Context {
	return context.WithValue(ctx, fixedReleaseKey{}, true)
}

type movedStoppedReplicasKey struct{}

// WithMovedStoppedReplicas keeps the no-change release path from starting an
// app just because its old stopped container is retained on the source.
func WithMovedStoppedReplicas(ctx context.Context, ids []string) context.Context {
	return context.WithValue(ctx, movedStoppedReplicasKey{}, ids)
}

// PlacementLive is the placement facts of one stack plan, gathered by the
// orchestrator for the env being planned. Every field is a fact or a lookup;
// the rules live in planfile.
type PlacementLive struct {
	Placements planfile.PlacementFacts
	Stack, Env planfile.Placing // the stack's and the env's own pin, ingress and exits now
	Inherit    string           // the placement the stack's or org's pin gives the env (default when none)
	// Needs is, per env slug of the stack, what the env asks of its node. Read
	// only when the file names a pin, so an export or a pinless file never pays.
	Needs func(ctx context.Context) (map[string]planfile.Needs, error)
	// Moves is, per "stack/env" path, the move pinning scope (stack or env) to
	// placement would cause. except are env slugs the file pins itself, which
	// a stack pin does not move. Nil = moves are not checked.
	Moves func(ctx context.Context, scope, placement string, except []string) (map[string]planfile.MoveFact, error)
	// Set writes one planned change through the service's verbs; a pin that
	// moves envs also moves them. Nil = changes are not applied.
	Set func(ctx context.Context, w PlacementWrite) error
	// FirstPin applies the current empty env's pin before rollout and binds
	// the rollout context to the selected node.
	FirstPin func(ctx context.Context, envID, placement string, need planfile.Needs) (context.Context, error)
	// MayPlace says whoever approves this plan may change pin, ingress and
	// exits (an org owner). False: a plan that changes one is blocked with
	// NeedsOwner, so it waits for an owner to promote it.
	MayPlace bool
	// DNS is the hosts the planned pin and ingress writes send to another
	// ingress node: managed ones as change rows, hand-managed ones as
	// warnings. Neither blocks. Nil = not shown.
	DNS func(ctx context.Context, ws []PlacementWrite) ([]planfile.Change, []string, error)
}

// healthTimings prints the set parts of a health block: "every 30s, 3s, 3 tries, 10s start".
func healthTimings(interval, timeout, retries, start int) string {
	var b []string
	if interval > 0 {
		b = append(b, fmt.Sprintf("every %ds", interval))
	}
	if timeout > 0 {
		b = append(b, fmt.Sprintf("%ds", timeout))
	}
	if retries > 0 {
		b = append(b, fmt.Sprintf("%d tries", retries))
	}
	if start > 0 {
		b = append(b, fmt.Sprintf("%ds start", start))
	}
	if len(b) == 0 {
		return ""
	}
	return " " + strings.Join(b, ", ")
}

// shownValues are the tile keys whose old and new values the plan prints:
// never a credential, and what a reader of a cron, function or setting diff
// needs. Never env, build_args, command or files (they carry secrets), nor
// the health command, so health.exec prints its timings only.
var shownValues = map[string]func(store.Tile) string{
	"limits": func(t store.Tile) string {
		var b []string
		if t.MemLimitMB > 0 {
			b = append(b, strconv.Itoa(t.MemLimitMB)+" MB")
		}
		if t.CPULimit > 0 {
			b = append(b, strconv.FormatFloat(t.CPULimit, 'f', -1, 64)+" cpus")
		}
		if len(b) == 0 {
			return "none"
		}
		return strings.Join(b, ", ")
	},
	"replicas":        func(t store.Tile) string { return strconv.Itoa(t.Replicas) },
	"port":            func(t store.Tile) string { return strconv.Itoa(t.ContainerPort) },
	"published_ports": func(t store.Tile) string { return t.PublishedPorts },
	"published_allow": func(t store.Tile) string { return t.PublishedAllow },
	"lan":             func(t store.Tile) string { return t.Lan },
	"internet":        func(t store.Tile) string { return t.Internet },
	"build_internet":  func(t store.Tile) string { return t.BuildInternet },
	"host_network":    func(t store.Tile) string { return strconv.FormatBool(t.HostNetwork) },
	"update_policy":   func(t store.Tile) string { return t.UpdatePolicy },
	"tag_policy":      func(t store.Tile) string { return t.TagPolicy },
	"restart":         func(t store.Tile) string { return t.RestartPolicy },
	"user":            func(t store.Tile) string { return t.User },
	"shm_size_mb":     func(t store.Tile) string { return strconv.Itoa(t.ShmSizeMB) },
	"health.http": func(t store.Tile) string {
		if t.HealthHTTPPath == "" {
			return "none"
		}
		s := t.HealthHTTPPath
		if t.HealthHTTPStatus != 0 {
			s += " " + HealthStatus(t.HealthHTTPStatus).String()
		}
		return s + healthTimings(t.HealthHTTPIntervalS, t.HealthHTTPTimeoutS, t.HealthHTTPRetries, 0)
	},
	// the command itself is never printed: it can carry a credential
	"health.exec": func(t store.Tile) string {
		if t.HealthExecCmd == "" {
			return "none"
		}
		return "command" + healthTimings(t.HealthExecIntervalS, t.HealthExecTimeoutS, t.HealthExecRetries, t.HealthExecStartPeriodS)
	},
	"watch_paths":     func(t store.Tile) string { return t.WatchPaths },
	"dockerfile":      func(t store.Tile) string { return t.DockerfilePath },
	"build_context":   func(t store.Tile) string { return t.BuildContext },
	"git_url":         func(t store.Tile) string { return t.GitURL },
	"depends_on":      func(t store.Tile) string { return t.DependsOn },
	"schedule":        func(t store.Tile) string { return t.Schedule },
	"trigger":         func(t store.Tile) string { return t.Trigger },
	"timeout_minutes": func(t store.Tile) string { return strconv.Itoa(t.TimeoutMinutes) },
	"provision_from":  func(t store.Tile) string { return deref(t.ProvisionFrom) },
	"default_access":  func(t store.Tile) string { return deref(t.DefaultAccess) },
	"on_remove":       func(t store.Tile) string { return deref(t.OnRemove) },
	"version_days": func(t store.Tile) string {
		if t.VersionDays == nil {
			return "default"
		}
		return strconv.Itoa(*t.VersionDays)
	},
	"quota_gb": func(t store.Tile) string {
		if t.QuotaGB == nil {
			return "none"
		}
		return strconv.Itoa(*t.QuotaGB)
	},
	"cors_origins": func(t store.Tile) string { return strings.Join(t.CORSOrigins, " ") },
	"extensions":   func(t store.Tile) string { return strings.Join(t.Extensions, " ") },
}

func (p *Plan) Blocked() bool { return len(p.Blockers) > 0 }

func (p *Plan) block(format string, a ...any) {
	p.Blockers = append(p.Blockers, fmt.Sprintf(format, a...))
}

func (p *Plan) add(c Change) { p.Changes = append(p.Changes, c) }

// work is everything the real run needs, computed once by plan so the dry
// run and the real run cannot drift apart.
type work struct {
	e      store.Environment
	st     store.Stack
	rel    store.Release
	bottom bool
	re     *ResolvedEnv // nil: a stack with no config repo, live state is desired state

	envEdit   *store.Environment
	envBlob   string
	stackBlob *string
	orgs      []store.Org            // every org, for the squat check
	resCreate []store.DomainResource // the file's new stack resources, ids made here
	resUpdate []store.DomainResource // env flag or ACME email moved
	visible   []store.DomainResource // what auto and apex resolve against, the above included
	isDefault bool                   // the env is the ladder's top rung (DECIDE 192)
	params    []params.Entry
	// paramScope (set by planParams) is where params land: the env's own scope.
	paramScope  params.Scope
	prParams    []params.Entry  // a static env's promote also writes the file's pr block to the stack pr scope
	drops       []paramDrop     // names the file no longer sets
	ticked      []string        // secret removal keys the caller ticked
	opens       map[string]bool // private sites the plan opens to the public
	declare     map[string]VolumeConf
	orphan      []store.Volume
	creates     []store.Tile
	updates     [][2]store.Tile // old, new
	deletes     []store.Tile
	domains     map[string]domainWork          // by tile slug
	wants       map[string][]deploy.DomainWant // the file's domains by tile slug, for the forward auth ask
	hostIngress map[string]string              // the tile_ingress the file names per host, as planned so far
	fileIngress map[string]string              // the same over the whole file, read before any tile is planned
	hosts       []string                       // the file's literal hostnames, for the records checks
	instances   map[string]instanceWork        // operated tiles whose allow or env_pairs moved, by slug
	newStandbys map[string]StandbyDiff         // new instances' standbys, added once the primary runs
	revs        map[string]string              // the operator revision each new operated tile was checked against, by slug
	list        Lister                         // reads the config repo's tree at the pinned commit
	sliced      []string                       // slice tiles created or moved: their consumers redeploy
	cuts        []sliceWant                    // the desired slices, for the slot limit
	base        string                         // a PR env's base env slug; "" on a static env
	redeploy    map[string]bool
	unpin       map[string]bool // image tiles whose tag moved: run the tag, pin again
	sync        bool
	rules       bool           // port sources moved: the nodes' firewall rules are rebuilt
	place       *PlacementLive // the placement facts, when the file names a pin, ingress or exits
	firstPin    string         // a pin to apply before provisioning the empty env
	firstNeeds  planfile.Needs // requirements from the file before its rows exist
	placing     []placeStep    // the pin, ingress and exits changes apply hands to place.Set
	deployed    []string       // tile ids rolled out, filled by apply
	removed     []string       // tile ids actually removed, filled by apply
	owed        []string       // tile ids a parked sync rollout still has to deploy
}

// instanceWork is an operated tile's allow list and env pairs as the file
// says; apply writes both onto its instance row.
type instanceWork struct {
	allow []string
	pairs map[string]string
	pitr  *int // the recovery window, nil = untouched
	// settings are the instance's own settings, nil = untouched.
	settings *map[string]string
	// image, preload and extensions are the instance's image, startup modules
	// and extension list as the file sets them, nil = untouched.
	image               *string
	preload, extensions *[]string
	// pgBuild is the extension list a recipe build applies (PGExtApply), nil =
	// none.
	pgBuild *[]string
	// standbys is the change to the instance's standbys; nil = untouched.
	standbys *StandbyDiff
	// sync is the synchronous replication choice, nil = untouched.
	sync *syncWork
}

type syncWork struct {
	prefer, required bool
	limitMS          int
}

type domainWork struct {
	add    []domain.Spec
	update map[string]domain.Spec // row id → spec
	remove []store.Domain
}

// plan diffs the release against live state for one env.
func (f *Flow) plan(ctx context.Context, envID, releaseID string, log io.Writer) (*Plan, *work, error) {
	d := f.D
	e, err := d.Envs.Get(ctx, envID)
	if err != nil {
		return nil, nil, err
	}
	st, err := d.Stacks.Get(ctx, e.StackID)
	if err != nil {
		return nil, nil, err
	}
	rel, err := d.Releases.Get(ctx, releaseID)
	if err != nil {
		return nil, nil, err
	}
	p := &Plan{
		Stack:   st.Slug,
		Env:     e.Slug,
		Release: rel.Number,
		Changes: []Change{},
	}
	w := &work{
		e:           e,
		st:          st,
		rel:         rel,
		domains:     map[string]domainWork{},
		instances:   map[string]instanceWork{},
		newStandbys: map[string]StandbyDiff{},
		declare:     map[string]VolumeConf{},
		redeploy:    map[string]bool{},
		unpin:       map[string]bool{},
	}
	if rel.StackID != e.StackID {
		p.block("release #%d belongs to another stack", rel.Number)
		return p, w, nil
	}
	if err := f.ladderRule(ctx, p, e, rel); err != nil {
		return nil, nil, err
	}
	if _, err := d.Envs.Below(ctx, e); errors.Is(err, errs.ErrNotFound) {
		w.bottom = e.Type == environment.Static
	} else if err != nil {
		return nil, nil, err
	}

	pins, err := d.Releases.Pins(ctx, rel.ID)
	if err != nil {
		return nil, nil, err
	}
	if cp, ok := pins[release.ConfigSlug]; ok {
		if f.Config == nil {
			return nil, nil, errors.New("promote: no config reader wired")
		}
		data, fetch, err := f.Config(ctx, st, cp.CommitSHA, log)
		if err != nil {
			p.block("read the stack file at %s: %v", short(cp.CommitSHA), err)
			return p, w, nil
		}
		o, err := d.Orgs.Get(ctx, st.OrgID)
		if err != nil {
			return nil, nil, err
		}
		r, err := Load(data, fetch, o.Slug)
		if err != nil {
			p.block("stack file at %s: %v", short(cp.CommitSHA), err)
			return p, w, nil
		}
		w.list = listOf(fetch)
		if e.BaseEnvID != nil {
			if base, err := d.Envs.Get(ctx, *e.BaseEnvID); err == nil {
				w.base = base.Slug
			}
		}
		re, ok := r.EnvFor(e.Slug, w.base)
		if !ok {
			p.block("the stack file at %s has no environment %s", short(cp.CommitSHA), e.Slug)
			return p, w, nil
		}
		w.re = &re
		f.dropGrantTiles(p, w, log)
		if err := f.planConfig(ctx, p, w, r); err != nil {
			return nil, nil, err
		}
	}
	if err := f.planImages(ctx, p, w, pins); err != nil {
		return nil, nil, err
	}
	if fixed, _ := ctx.Value(fixedReleaseKey{}).(bool); fixed {
		if err := f.pinFixedRollout(ctx, p, w, pins); err != nil {
			return nil, nil, err
		}
	}
	p.Opens = slices.Sorted(maps.Keys(w.opens))
	p.OpensCode = opensCode(p.Opens)
	return p, w, nil
}

func (f *Flow) pinFixedRollout(ctx context.Context, p *Plan, w *work, pins map[string]release.Pin) error {
	live, err := f.D.Tiles.List(ctx, w.e.ID)
	if err != nil {
		return err
	}
	desired := make(map[string]store.Tile, len(live)+len(w.creates))
	for _, t := range slices.Concat(live, w.creates) {
		desired[t.Slug] = t
	}
	for _, rows := range w.updates {
		desired[rows[1].Slug] = rows[1]
	}
	for _, t := range w.deletes {
		delete(desired, t.Slug)
	}
	for _, slug := range slices.Sorted(maps.Keys(w.redeploy)) {
		t, ok := desired[slug]
		if !ok || !tile.Pulls(t) {
			continue
		}
		pin := pins[slug]
		if (pin.Digest == "" && pin.ImageID == nil) || w.unpin[slug] && pin.Repo != t.ImageRef {
			p.block("tile %s needs a matching pinned image before moving and promoting release #%d", slug, w.rel.Number)
			continue
		}
		delete(w.unpin, slug)
	}
	return nil
}

// ladderRule is the one rule for what may land in a `from: promote` env,
// rollbacks included (B2): never a release ahead of the env below.
// DECIDE 29: no history lookup; an older release is always allowed.
func (f *Flow) ladderRule(ctx context.Context, p *Plan, e store.Environment, rel store.Release) error {
	if e.FromKind != environment.FromPromote {
		return nil
	}
	below, err := f.D.Envs.Below(ctx, e)
	if errors.Is(err, errs.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if below.ReleaseID == nil {
		p.block("%s promotes from %s, which runs nothing yet", e.Slug, below.Slug)
		return nil
	}
	br, err := f.D.Releases.Get(ctx, *below.ReleaseID)
	if err != nil {
		return err
	}
	if rel.Number > br.Number {
		p.block(
			"release #%d has not reached %s yet (it runs #%d); %s promotes from %s",
			rel.Number,
			below.Slug,
			br.Number,
			e.Slug,
			below.Slug,
		)
	}
	return nil
}

func (f *Flow) planConfig(ctx context.Context, p *Plan, w *work, r *Resolved) error {
	d, e, re := f.D, w.e, w.re

	if f.RepoWarning != nil {
		if w.st.ConfigRepo != "" {
			if m := f.RepoWarning(ctx, w.st, w.st.ConfigRepo, false); m != "" {
				p.Warnings = append(p.Warnings, "stack file: "+m)
			}
		}
		for _, name := range slices.Sorted(maps.Keys(re.Tiles)) {
			if tc := re.Tiles[name]; builds(tc) {
				if repo := or(tc.GitURL, w.st.ConfigRepo); repo != "" {
					if m := f.RepoWarning(ctx, w.st, repo, true); m != "" {
						p.Warnings = append(p.Warnings, "tile "+name+": "+m)
					}
				}
			}
		}
	}

	// The env's own knobs and settings.
	ed := e
	if re.Color != "" && re.Color != e.Color {
		p.add(Change{
			Kind:  "env",
			Field: "color",
			Old:   e.Color,
			New:   re.Color,
		})
		ed.Color = re.Color
	}
	// A PR env's from is its head, set by the pr job; the base's file entry is not its own.
	if e.Type != environment.Ephemeral && re.FromKind != "" && (re.FromKind != e.FromKind || re.FromBranch != e.FromBranch || re.Auto != e.Auto) {
		p.add(Change{
			Kind:  "env",
			Field: "from",
			Old:   fromLabel(e.FromKind, e.FromBranch, e.Auto),
			New:   fromLabel(re.FromKind, re.FromBranch, re.Auto),
		})
		ed.FromKind, ed.FromBranch, ed.Auto = re.FromKind, re.FromBranch, re.Auto
	}
	if ed != e {
		w.envEdit = &ed
	}
	have, _ := settings.Parse(e.Settings)
	planfile.KeepSecretPair(&re.Defaults.ProtectUser, &re.Defaults.ProtectPassword, have.ProtectUser, have.ProtectPassword)
	if blob := defaultsJSON(re.Defaults); blob != canonSettings(e.Settings) {
		p.add(Change{Kind: "env", Field: "defaults"})
		w.envBlob = blob
	}
	orgs, err := d.Orgs.ListAll(ctx)
	if err != nil {
		return err
	}
	w.orgs = orgs
	if err := f.planPlacing(ctx, p, w, r); err != nil {
		return err
	}
	if w.place != nil && w.place.DNS != nil && len(w.placing) > 0 {
		ws := make([]PlacementWrite, len(w.placing))
		for i, s := range w.placing {
			ws[i] = s.PlacementWrite
		}
		cs, notes, err := w.place.DNS(ctx, ws)
		if err != nil {
			return err
		}
		for _, c := range cs {
			p.add(c)
		}
		p.Warnings = append(p.Warnings, notes...)
	}
	// Stack-level keys land with the bottom rung, where new config enters
	// the ladder, so a rollback higher up never rewrites them (DECIDE 31).
	if w.bottom {
		have, _ := settings.Parse(w.st.Settings)
		planfile.KeepSecretPair(&r.Defaults.ProtectUser, &r.Defaults.ProtectPassword, have.ProtectUser, have.ProtectPassword)
		if blob := defaultsJSON(r.Defaults); blob != canonSettings(w.st.Settings) {
			p.add(Change{Kind: "stack", Field: "defaults"})
			w.stackBlob = &blob
		}
		if err := f.planResources(ctx, p, w, r); err != nil {
			return err
		}
	}
	// Auto and apex resolve against the rows this plan writes too, so a
	// file that declares a resource and names tiles under it lands in one
	// promote.
	pending := slices.Concat(w.resCreate, w.resUpdate)
	if w.visible, err = f.Resources.Visible(ctx, w.st.ID, w.st.OrgID, pending...); err != nil {
		return err
	}
	if w.isDefault, err = d.Envs.IsDefault(ctx, e); err != nil {
		return err
	}

	if err := f.planParams(ctx, p, w, r); err != nil {
		return err
	}
	if err := f.planVolumes(ctx, p, w); err != nil {
		return err
	}

	// Tiles.
	live, err := d.Tiles.List(ctx, e.ID)
	if err != nil {
		return err
	}
	byslug := map[string]store.Tile{}
	for _, t := range live {
		byslug[t.Slug] = t
	}
	for _, tc := range re.Tiles {
		for _, dc := range tc.Domains {
			if dc.Host != "" {
				w.hosts = append(w.hosts, strings.ToLower(dc.Host))
			}
		}
	}
	// a create row names its volumes: new ones say so, and the cap the file gives
	haveVol := map[string]bool{}
	if vs, err := d.Volumes.List(ctx, volume.Scope{Kind: "env", ID: e.ID}); err == nil {
		for _, v := range vs {
			haveVol[v.Slug] = true
		}
	}
	var nodeName string
	var onDisk bool
	// The review already names the destination. The source would make these details change after cutover.
	if fixed, _ := ctx.Value(fixedReleaseKey{}).(bool); f.NodeOf != nil && !fixed {
		nodeName, onDisk = f.NodeOf(ctx, e.ID)
	}
	volWord := func(spec string) string {
		slug, _, _ := strings.Cut(spec, ":")
		out := slug
		if !haveVol[slug] {
			out += ", new"
			if onDisk {
				out += ", on the node disk"
			}
		}
		if vc, ok := re.Volumes[slug]; ok && vc.MaxSizeMB != nil && *vc.MaxSizeMB > 0 {
			out += ", " + capWord(int64(*vc.MaxSizeMB))
		}
		if vc, ok := re.Volumes[slug]; ok && vc.Backup != nil {
			out += ", backup " + backupWord(vc.Backup.None, vc.Backup.Schedule, vc.Backup.Keep, 1)
		}
		return out
	}
	if err := f.readFileIngress(ctx, w, re.Tiles); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(re.Tiles)) {
		tc := re.Tiles[name]
		if tc.Type == tile.Operated {
			prev, had := byslug[name]
			why, err := f.engineRefusal(ctx, w, name, tc.Engine, prev, had)
			if err != nil {
				return err
			}
			if why != "" {
				p.block("%s", why)
				continue
			}
			w.planRev(name, tc.Engine)
		}
		row := toRow(name, tc, w.st, e)
		if tc.Type == tile.Operated && deploy.RevisionOf(tc.Engine) != "" {
			if err := deploy.RefuseOverrides(row); err != nil {
				p.block("tile %s: %v", name, err)
				continue
			}
		}
		info, _ := deploy.DescribeEngine(tc.Engine)
		old, exists := byslug[name]
		if exists {
			// paused is the panel's stored intent, never the file's.
			row.ID = old.ID
			row.Name = old.Name
			row.CreatedAt = old.CreatedAt
			row.Paused = old.Paused
			if tc.Image == "" && tc.Type == tile.Operated {
				row.ImageRef = old.ImageRef // the file leaves an instance's pinned image as it is
			}
			if tc.Type == tile.Operated && info.Versioned {
				// the data is of the stored major: the file may not move it
				m, err := f.D.Operated.GetByTile(ctx, old.ID)
				if err != nil && !errors.Is(err, errs.ErrNotFound) {
					return err
				}
				switch {
				case m.Major == 0:
				case tc.Major != 0 && tc.Major != m.Major && pgCustom(old, m):
					p.block("tile %s: runs a custom image; its major cannot change. Make a new instance on postgres %d and branch the slices to it", name, tc.Major)
					continue
				case tc.Major != 0 && tc.Major != m.Major:
					p.block("tile %s: runs postgres %d; major: %d is a major change; run `stkr operated upgrade --to %d` (or use the instance drawer), then set major: to match", name, m.Major, tc.Major, tc.Major)
					continue
				case tc.Image != "" && deploy.ImageMajor(tc.Image) != m.Major && pgCustom(old, m):
					p.block("tile %s: runs a custom image; its major cannot change. Make a new instance on postgres %d and branch the slices to it", name, deploy.ImageMajor(tc.Image))
					continue
				case tc.Image != "" && deploy.ImageMajor(tc.Image) != m.Major:
					p.block("tile %s: runs postgres %d; image %s is not that major; change the major with `stkr operated upgrade --to <major>` (or the instance drawer), then set the image to match", name, m.Major, tc.Image)
					continue
				case tc.Image != "" && tc.Image != old.ImageRef && deploy.PGOfficial(tc.Image) && deploy.PGOfficial(old.ImageRef):
					if old.ImageRef != "" {
						// ponytail: official to official only sets a new instance's image; a minor moves with operated update
						p.block("tile %s: runs %s; image: %s would change its minor; use `stkr operated update` (or the instance drawer), and keep major: in the file", name, old.ImageRef, tc.Image)
						continue
					}
				case tc.Image != "" && tc.Image != old.ImageRef:
					row.ImageRef = old.ImageRef // a custom image moves through the extensions change, not the row
				}
			}
		} else if tc.Type == tile.Operated && info.Versioned {
			var err error
			if row.ImageRef, _, err = deploy.PGPick(tc.Major, tc.Image); err != nil {
				p.block("tile %s: %v", name, err)
				continue
			}
		}
		if err := tile.Validate(&row); err != nil {
			p.block("tile %s: %v", name, err)
			continue
		}
		if !exists {
			p.add(Change{Kind: "create", Tile: name, New: row.Kind, Details: createDetails(tc, row, nodeName, volWord)})
			w.creates = append(w.creates, row)
			w.redeploy[name] = true
			w.unpin[name] = tile.Pulls(row)
		} else if err := f.planUpdate(ctx, p, w, old, row, tc); err != nil {
			return err
		}
		if err := f.planDomains(ctx, p, w, name, tc, old, exists); err != nil {
			return err
		}
		switch row.Kind {
		case tile.Operated:
			if err := f.planInstance(ctx, p, w, name, tc, old, exists); err != nil {
				return err
			}
		case tile.Slice:
			if err := f.planSlice(ctx, p, w, row, old, exists); err != nil {
				return err
			}
		}
	}
	// A slice that is new or moved reaches its consumers through their refs.
	for _, sl := range w.sliced {
		for _, n := range slices.Sorted(maps.Keys(re.Tiles)) {
			if refsTile(re.Tiles[n], sl) {
				w.redeploy[n] = true
			}
		}
	}
	for _, y := range slices.Sorted(maps.Keys(re.Tiles)) {
		if re.Tiles[y].Network != "host" {
			continue
		}
		for _, x := range slices.Sorted(maps.Keys(re.Tiles)) {
			if x != y && refsTile(re.Tiles[x], y) {
				p.Warnings = append(p.Warnings, fmt.Sprintf(
					"tile %s refs %s, which runs on the host network; reach it by the server address and a granted port", x, y))
			}
		}
	}
	if err := f.planDeletes(ctx, p, w, live); err != nil {
		return err
	}
	if err := f.checkSlots(ctx, p, w); err != nil {
		return err
	}
	if err := f.planFiles(ctx, p, w); err != nil {
		return err
	}
	return f.checkHostAccess(ctx, p, w)
}

// refsTile: tc's env or command refs ${{ tile.<slugName>.<output> }}.
func refsTile(tc TileConf, slugName string) bool {
	return deploy.Refs(tc.Env, tc.Command, slugName)
}

func (f *Flow) planUpdate(ctx context.Context, p *Plan, w *work, old, row store.Tile, tc TileConf) error {
	name := old.Slug
	if old.Kind != row.Kind {
		p.block(
			"tile %s changes kind (%s to %s); remove it in one release and add it back in the next",
			name,
			old.Kind,
			row.Kind,
		)
		return nil
	}
	if old.Kind == tile.Operated {
		m, err := f.D.Operated.GetByTile(ctx, old.ID)
		if err != nil && !errors.Is(err, errs.ErrNotFound) {
			return err
		}
		if err == nil && m.Engine != tc.Engine {
			p.block(
				"tile %s changes engine (%s to %s); a new engine is a new instance, add it under another name",
				name,
				m.Engine,
				tc.Engine,
			)
			return nil
		}
	}
	c := tile.Diff(old, row)
	if !c.Any() {
		return nil
	}
	for _, k := range slices.Sorted(maps.Keys(c)) {
		if row.Kind == tile.Slice && (k == "provision_from" || k == "default_access" || k == "url") {
			continue // planSlice's one row says both
		}
		ch := Change{Kind: "update", Tile: name, Field: k}
		if v, ok := shownValues[k]; ok {
			ch.Old, ch.New = v(old), v(row)
			// the command is never printed, so a cmd-only change would read as no change
			if k == "health.exec" && ch.Old != "none" && ch.New != "none" && ch.Old == ch.New && old.HealthExecCmd != row.HealthExecCmd {
				ch.New += " (changed)"
			}
		}
		p.add(ch)
	}
	w.updates = append(w.updates, [2]store.Tile{old, row})
	for _, fx := range tile.Effects(row.Kind, c) {
		switch fx {
		case tile.Redeploy:
			w.redeploy[name] = true
		case tile.Route:
			w.sync = true
		case tile.Rules:
			w.rules = true
		}
	}
	if c["image"] && tile.Pulls(row) {
		w.unpin[name] = true
	}
	return nil
}

// planResources: the file's domains: are the stack's own domain resources.
// A missing one is created, a moved env flag or ACME email updates it, and
// one the file no longer lists stays: the file never deletes a row (it may
// still name tiles, and the drawer adds rows too). Every check Create makes
// is a blocker here, so apply never stops half way.
func (f *Flow) planResources(ctx context.Context, p *Plan, w *work, r *Resolved) error {
	if len(r.Domains) == 0 {
		return nil
	}
	all, err := f.Resources.ListAll(ctx)
	if err != nil {
		return err
	}
	for _, x := range r.Domains {
		spec := domainres.Spec{
			Level:               domainres.Stack,
			OwnerID:             w.st.ID,
			Host:                x.Host,
			IncludeEnvOnDefault: x.IncludeEnvOnDefault,
			ACMEEmail:           x.ACMEEmail,
		}
		row, err := domainres.Prepare(spec, w.st.OrgID, w.orgs)
		if err != nil {
			p.block("domains: %s: %v", x.Host, err)
			continue
		}
		if x.TileIngress != "" {
			p.block("domains: %s is not managed by a DNS connector.", row.Host)
			continue
		}
		i := slices.IndexFunc(all, func(h store.DomainResource) bool { return h.Host == row.Host })
		if i < 0 {
			if f.RouteHeld != nil {
				held, err := f.RouteHeld(ctx, row.Host)
				if err != nil {
					return err
				}
				if held {
					p.block("domains: %s is an external route. Remove it in Server settings, Traffic, to promote", row.Host)
					continue
				}
			}
			p.add(Change{Kind: "stack", Field: "domains", New: row.Host})
			w.resCreate = append(w.resCreate, row)
			w.sync = true // its ACME account
			continue
		}
		have := all[i]
		switch {
		case have.StackID == nil || *have.StackID != w.st.ID:
			p.block("domains: %s is already a domain resource", row.Host)
		case have.IncludeEnvOnDefault != row.IncludeEnvOnDefault || have.ACMEEmail != row.ACMEEmail:
			det, note := resDiff(have, row)
			p.add(Change{
				Kind:    "stack",
				Field:   "domains",
				New:     row.Host,
				Note:    note,
				Details: det,
			})
			have.IncludeEnvOnDefault = row.IncludeEnvOnDefault
			have.ACMEEmail = row.ACMEEmail
			w.resUpdate = append(w.resUpdate, have)
			w.sync = true
		}
	}
	return nil
}

// claimHost is v0's: a literal host expands params. refs (the resolver
// refuses anything else there), apex must name a visible resource, auto is
// AutoHost under the nearest one. Only a literal takes the squat check: an
// auto or apex host derives from a resource that passed it (its first label
// is the tile's slug, which may match another org's). The id is the resource
// that named it, nil for a literal; false means blocked.
func claimHost(p *Plan, w *work, rr *params.Resolver, name string, dc DomainConf) (string, *string, bool) {
	host, resID := "", (*string)(nil)
	switch {
	case dc.Auto:
		if len(w.visible) == 0 {
			p.block(
				"tile %s: auto domain, but no domain resource is visible to this stack; add one at stack, org or server level",
				name,
			)
			return "", nil, false
		}
		res := w.visible[0]
		host = domainres.AutoHost(res, orgSlug(w), w.st.Slug, w.e.Slug, name, w.isDefault)
		resID = &res.ID
	case dc.Apex != "":
		i := slices.IndexFunc(w.visible, func(r store.DomainResource) bool {
			return r.Host == strings.ToLower(strings.TrimSpace(dc.Apex))
		})
		if i < 0 {
			p.block("tile %s: apex %q is not a domain resource visible to this stack", name, dc.Apex)
			return "", nil, false
		}
		host = w.visible[i].Host
		resID = &w.visible[i].ID
	default:
		var err error
		host, err = rr.Expand(params.InDomain, dc.Host)
		var unset errs.Unset
		switch {
		case errors.As(err, &unset):
			p.block("tile %s: domain %s needs params.%s set first", name, dc.Host, unset.Param)
			return "", nil, false
		case err != nil:
			p.block("tile %s: domain %s: %v", name, dc.Host, err)
			return "", nil, false
		}
		host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".") // the form every check and the leaf see
		if domainres.CheckOrgSquat(host, w.st.OrgID, w.orgs) != nil {
			p.block("tile %s: host %q starts with another organization's slug", name, host)
			return "", nil, false
		}
	}
	return host, resID, true
}

func orgSlug(w *work) string {
	i := slices.IndexFunc(w.orgs, func(o store.Org) bool { return o.ID == w.st.OrgID })
	if i < 0 {
		return ""
	}
	return w.orgs[i].Slug
}

// readFileIngress notes the tile_ingress each host of the file names on any
// of its entries, so an entry of that host naming none takes it whatever the
// order. Problems are the planning pass's to report.
func (f *Flow) readFileIngress(ctx context.Context, w *work, tiles map[string]TileConf) error {
	rr, err := f.resolver(ctx, w)
	if err != nil {
		return err
	}
	w.fileIngress = map[string]string{}
	scratch := &Plan{}
	for _, name := range slices.Sorted(maps.Keys(tiles)) {
		tc := tiles[name]
		if tc.Type == tile.Operated || tc.Type == tile.Slice {
			continue
		}
		for _, dc := range tc.Domains {
			v := strings.ToLower(strings.TrimSpace(dc.TileIngress))
			if v == "" {
				continue
			}
			if host, _, ok := claimHost(scratch, w, rr, name, dc); ok {
				if h := strings.ToLower(host); w.fileIngress[h] == "" {
					w.fileIngress[h] = v
				}
			}
		}
	}
	return nil
}

// privateIngress is whether the ingress name keeps addresses private; nil
// hook counts none.
func (f *Flow) privateIngress(ctx context.Context, orgID, name string) bool {
	return f.PrivateIngress != nil && f.PrivateIngress(ctx, orgID, name)
}

// planDomains: the file's domains vs the tile's rows, by host+path.
func (f *Flow) planDomains(
	ctx context.Context,
	p *Plan,
	w *work,
	name string,
	tc TileConf,
	old store.Tile,
	exists bool,
) error {
	if tc.Type == tile.Operated || tc.Type == tile.Slice {
		return nil
	}
	var have []store.Domain
	if exists {
		var err error
		if have, err = f.D.Domains.ListByTile(ctx, old.ID); err != nil {
			return err
		}
	}
	rr, err := f.resolver(ctx, w)
	if err != nil {
		return err
	}
	all, err := f.D.Domains.List(ctx)
	if err != nil {
		return err
	}
	dw := domainWork{update: map[string]domain.Spec{}}
	want := map[string]bool{}
	type added struct { // a new row, to be paired with the row its path left
		change int
		host   string
		path   string
		sp     domain.Spec
	}
	var adds []added
	for _, dc := range tc.Domains {
		host, resID, ok := claimHost(p, w, rr, name, dc)
		if !ok {
			continue
		}
		sp := specOf(dc, host, tc.Port)
		sp.Auto = dc.Auto
		sp.ResourceID = resID
		if sp.TileIngress == "" {
			sp.TileIngress = w.fileIngress[strings.ToLower(host)]
		}
		warnGate(p, rr, name, host, sp.Extras.BasicAuth)
		if err := domain.CheckGuard(sp.Extras, false); err != nil {
			p.block("tile %s: %s: %v", name, host, err)
		}
		if w.wants == nil {
			w.wants = map[string][]deploy.DomainWant{}
		}
		if _, err := domain.CleanPath(dc.Path); err != nil {
			p.block("tile %s: %s: %v", name, host, err)
		}
		dwant := deploy.DomainWant{Host: host, Path: normPath(dc.Path)}
		if sp.Extras.ForwardAuth != nil {
			dwant.FwdURL = sp.Extras.ForwardAuth.URL
			if _, _, err := domain.FwdHost(dwant.FwdURL); err != nil {
				p.block("tile %s: %s: %v", name, host, err)
			}
		}
		w.wants[name] = append(w.wants[name], dwant)
		key := domKey(host, dc.Path)
		want[key] = true
		for _, o := range all {
			if domKey(o.Host, o.Path) == key && o.TileID != old.ID {
				p.block("tile %s: %s is already routed to another tile. Moved in two promotes, it takes the domain's default unless the new row names tile_ingress", name, key)
			}
		}
		row, ok := findDomain(have, key)
		if !ok && f.CheckOtherOrgHost != nil {
			err := f.CheckOtherOrgHost(ctx, old.ID, w.st.OrgID, host)
			if _, conflict := errs.IsConflict(err); conflict {
				p.block("tile %s: %v", name, err)
			} else if err != nil {
				return err
			}
		}
		if sp.TileIngress != "" {
			if w.hostIngress == nil {
				w.hostIngress = map[string]string{}
			}
			h := strings.ToLower(host)
			if prev := w.hostIngress[h]; prev != "" && prev != sp.TileIngress {
				p.block("tile %s: %s names tile_ingress %s and %s on its rows; one host has one", name, host, prev, sp.TileIngress)
			}
			w.hostIngress[h] = sp.TileIngress
		}
		if sp.TileIngress != "" && f.CheckTileIngress != nil {
			err := f.CheckTileIngress(ctx, w.st.OrgID, host, sp.TileIngress)
			_, invalid := errs.IsInvalid(err)
			_, conflict := errs.IsConflict(err)
			switch {
			case invalid || conflict:
				p.block("tile %s: domain %s: %v", name, host, err)
			case err != nil:
				return err
			}
		}
		// a file row that names no ingress keeps the private pick its stored
		// row has; a public pick goes back to the zone default as before
		keep := ok && sp.TileIngress == "" && row.TileIngress != "" && f.privateIngress(ctx, w.st.OrgID, row.TileIngress)
		if f.CheckHostRow != nil {
			explicit := sp.TileIngress
			if explicit == "" && ok && row.TileIngress != "" {
				explicit = ClearsPick
			}
			if keep {
				explicit = row.TileIngress
			}
			err := f.CheckHostRow(ctx, w.st.OrgID, host, explicit, w.e.Slug, w.e.Type == environment.Ephemeral)
			_, conflict := errs.IsConflict(err)
			switch {
			case conflict:
				p.block("tile %s: domain %s: %v", name, host, err)
			case err != nil:
				return err
			}
		}
		if sp.TileIngress != "" && f.CheckIngressLock != nil && (!ok || row.TileIngress != sp.TileIngress) {
			err := f.CheckIngressLock(ctx, w.st.OrgID, host, sp.TileIngress)
			_, conflict := errs.IsConflict(err)
			switch {
			case conflict:
				p.block("tile %s: domain %s: %v", name, host, err)
			case err != nil:
				return err
			}
		}
		if keep {
			sp.TileIngress = row.TileIngress
			if msg := fmt.Sprintf("%s stays private (%s). To open it, write tile_ingress: direct", host, row.TileIngress); !slices.Contains(p.Warnings, msg) {
				p.Warnings = append(p.Warnings, msg)
			}
		}
		rowID := ""
		if ok {
			rowID = row.ID
		}
		// a row the file leaves as it is flips nothing; only the others are worked out
		flipNote := ""
		if !ok || sigOf(sp) != sigRow(row) {
			var err error
			if flipNote, err = f.planFlips(ctx, p, w, name, host, rowID, sp); err != nil {
				return err
			}
		}
		notes, err := f.planRecords(ctx, p, w, name, dc, host, row, &sp)
		if err != nil {
			return err
		}
		if !ok && f.RouteHeld != nil {
			held, err := f.RouteHeld(ctx, host)
			if err != nil {
				return err
			}
			if held {
				p.block("tile %s: %s is an external route. Remove it in Server settings, Traffic, to promote", name, host)
			}
		}
		switch {
		case !ok:
			adds = append(adds, added{len(p.Changes), host, domain.PathKey(dc.Path), sp})
			p.add(Change{Kind: "domain", Tile: name, New: key, Note: notes, Impact: flipNote})
			dw.add = append(dw.add, sp)
		case sigOf(sp) != sigRow(row):
			public, why, err := f.isPublic(ctx, w.st.OrgID, host, row, sp)
			if err != nil {
				return err
			}
			det, what := domainDiffPublic(row, sp, public)
			if what == "" {
				what = "settings change"
			}
			c := Change{
				Kind:    "domain",
				Tile:    name,
				New:     key,
				Note:    strings.TrimSuffix(what+"; "+notes, "; "),
				Details: det,
			}
			if public {
				c.Impact = why
			}
			if flipNote != "" {
				c.Impact = flipNote
			}
			p.add(c)
			dw.update[row.ID] = sp
		}
	}
	for _, row := range have {
		// A generated redirect (a resource rename's old host) is no file row:
		// auto with redirect_to, which the file grammar forbids together.
		if row.Auto && row.RedirectTo != "" {
			continue
		}
		if !want[domKey(row.Host, row.Path)] {
			p.add(Change{Kind: "domain", Tile: name, Old: row.Host + row.Path})
			dw.remove = append(dw.remove, row)
		}
	}
	// A host the file changes is one row out and one in, but the site is the
	// same: where one row left a path and one came for it, the new row takes
	// the old one's place for the flip check (a private name that leaves for
	// a public one opens the site).
	for _, a := range adds {
		var left []store.Domain
		for _, r := range dw.remove {
			if domain.PathKey(r.Path) == a.path {
				left = append(left, r)
			}
		}
		// a split or a merge: every new host takes the place of every row that left the path
		for _, l := range left {
			note, err := f.planFlips(ctx, p, w, name, a.host, l.ID, a.sp)
			if err != nil {
				return err
			}
			if c := &p.Changes[a.change]; note != "" && !strings.Contains(c.Impact, note) {
				c.Impact = strings.Trim(c.Impact+", "+note, ", ")
			}
		}
	}
	if len(dw.add)+len(dw.update)+len(dw.remove) > 0 {
		w.domains[name] = dw
		w.sync = true
	}
	return nil
}

// planRecords: a domain entry's records: and dns: managed through
// CheckDNS, onto sp. A refusal blocks the plan naming the host; the notes
// say how each new record lands ("added (1 other there stays)", "taken
// over").
func (f *Flow) planRecords(ctx context.Context, p *Plan, w *work, name string, dc DomainConf, host string, row store.Domain, sp *domain.Spec) (string, error) {
	var recs []store.CustomRecord
	for _, r := range dc.Records {
		recs = append(recs, store.CustomRecord{Name: r.Name, Type: r.Type, Value: r.Value})
	}
	if f.CheckDNS == nil {
		sp.Records = recs
		return "", nil
	}
	hosts := slices.DeleteFunc(slices.Clone(w.hosts), func(h string) bool { return strings.EqualFold(h, host) })
	out, notes, err := f.CheckDNS(WithIngressEnv(ctx, IngressEnv{Slug: w.e.Slug, PR: w.e.Type == environment.Ephemeral}), w.st.OrgID, host, sp.TileIngress, recs, row.Records, dc.DNS == "managed", hosts)
	_, invalid := errs.IsInvalid(err)
	_, conflict := errs.IsConflict(err)
	if invalid || conflict {
		p.block("tile %s: domain %s: %v", name, host, err)
		return "", nil
	}
	if err != nil {
		return "", err
	}
	sp.Records = out
	return strings.Join(notes, "; "), nil
}

// blockKeptElsewhere blocks the plan when taking v back would be refused:
// its data is on another server.
func (f *Flow) blockKeptElsewhere(ctx context.Context, p *Plan, v store.Volume) (bool, error) {
	err := f.D.Volumes.CheckHere(ctx, v)
	if _, refused := errs.IsConflict(err); !refused {
		return false, err
	}
	p.block("%s", err)
	return true, nil
}

// planInstance: an operated tile's allow list and env pairs against its
// instance row. Either moving is a plan row and a row write on apply,
// never a redeploy: the instance runs the same either way.
func (f *Flow) planInstance(
	ctx context.Context,
	p *Plan,
	w *work,
	name string,
	tc TileConf,
	old store.Tile,
	exists bool,
) error {
	var have store.OperatedInstance
	if exists {
		m, err := f.D.Operated.GetByTile(ctx, old.ID)
		if err != nil && !errors.Is(err, errs.ErrNotFound) {
			return err
		}
		have = m
	} else {
		// a database added again takes its kept data volume back, which the
		// file never names; its volumes stay together, so the first will do
		v, err := f.D.Volumes.BySlug(ctx, volume.Scope{Kind: "env", ID: w.e.ID}, name+"-data")
		if err != nil && !errors.Is(err, errs.ErrNotFound) {
			return err
		}
		if blocked, err := f.blockKeptElsewhere(ctx, p, v); err != nil || blocked {
			return err
		}
	}
	if err := deploy.ExtPlanError(tc.Engine, tc.Preload, tc.Extensions); err != nil {
		p.block("tile %s: %v", name, err)
		return nil
	}
	for _, err := range []error{deploy.CheckPreload(tc.Preload), deploy.CheckExtNames(tc.Extensions)} {
		if err != nil {
			p.block("tile %s: %v", name, err)
			return nil
		}
	}
	var pairsOld, pairsNew []string
	for k, v := range have.EnvPairs {
		pairsOld = append(pairsOld, k+"→"+v)
	}
	for k, v := range tc.EnvPairs {
		pairsNew = append(pairsNew, k+"→"+v)
	}
	moved := false
	for _, x := range []struct {
		field    string
		old, cur []string
	}{
		{"allow", have.Allow, tc.Allow},
		{"env_pairs", pairsOld, pairsNew},
	} {
		if d := signedDiff(x.old, x.cur); d != "" {
			p.add(Change{
				Kind:  "operated",
				Tile:  name,
				Field: x.field,
				New:   d,
			})
			moved = true
		}
	}
	var pitr *int
	if tc.PITRDays != nil && *tc.PITRDays != have.PITRDays {
		p.add(Change{Kind: "operated", Tile: name, Field: "pitr_days", New: strconv.Itoa(*tc.PITRDays)})
		moved, pitr = true, tc.PITRDays
		if exists {
			w.redeploy[name] = true // archiving starts or stops with a restart
			p.Warnings = append(p.Warnings, name+" restarts to change its point-in-time recovery window")
		}
	}
	var settings *map[string]string
	if tc.Settings != nil && !maps.Equal(tc.Settings, have.Settings) {
		var oldS, newS []string
		for k, v := range have.Settings {
			oldS = append(oldS, k+"="+v)
		}
		for k, v := range tc.Settings {
			newS = append(newS, k+"="+v)
		}
		p.add(Change{Kind: "operated", Tile: name, Field: "settings", New: signedDiff(oldS, newS)})
		moved, settings = true, &tc.Settings
		if exists {
			w.redeploy[name] = true // the new container writes the new conf
			p.Warnings = append(p.Warnings, name+" restarts to change its settings")
		}
	}
	pgx, err := f.planPGExt(ctx, p, w, name, tc, old, have, exists)
	if err != nil {
		return err
	}
	moved = moved || pgx.any()
	var syncw *syncWork
	if tc.Sync != nil || tc.SyncLimitMS != nil || tc.SyncRequired != nil {
		sw := syncWork{prefer: have.PreferSync, required: have.SyncRequired, limitMS: cmp.Or(have.SyncLimitMS, 10)}
		if tc.Sync != nil {
			sw.prefer = *tc.Sync
		}
		if tc.SyncRequired != nil {
			sw.required = *tc.SyncRequired
		}
		if tc.SyncLimitMS != nil {
			sw.limitMS = *tc.SyncLimitMS
		}
		if sw.prefer != have.PreferSync {
			p.add(Change{Kind: "operated", Tile: name, Field: "sync", New: strconv.FormatBool(sw.prefer)})
		}
		if sw.required != have.SyncRequired {
			p.add(Change{Kind: "operated", Tile: name, Field: "sync_required", New: strconv.FormatBool(sw.required)})
		}
		if sw.limitMS != cmp.Or(have.SyncLimitMS, 10) {
			p.add(Change{Kind: "operated", Tile: name, Field: "sync_limit_ms", New: strconv.Itoa(sw.limitMS)})
		}
		if sw.prefer != have.PreferSync || sw.required != have.SyncRequired || sw.limitMS != cmp.Or(have.SyncLimitMS, 10) {
			moved, syncw = true, &sw // live at the next sync pass: no restart
		}
	}
	var standbys *StandbyDiff
	if tc.Standbys != nil && f.StandbyPlan != nil {
		at := old
		if !exists {
			at = store.Tile{StackID: w.st.ID, EnvironmentID: w.e.ID} // not created yet: the plan reads its placement
		}
		d, err := f.StandbyPlan(ctx, at, *tc.Standbys)
		if _, invalid := errs.IsInvalid(err); invalid {
			p.block("tile %s: standbys: %v", name, err)
		} else if _, conflict := errs.IsConflict(err); conflict {
			p.block("tile %s: standbys: %v", name, err)
		} else if err != nil {
			return err
		} else if d.Text != "" {
			p.add(Change{Kind: "operated", Tile: name, Field: "standbys", New: d.Text})
			if exists {
				moved, standbys = true, &d
			} else {
				w.newStandbys[name] = d // once the primary runs
			}
		}
	}
	if moved {
		w.instances[name] = instanceWork{allow: tc.Allow, pairs: tc.EnvPairs, pitr: pitr, settings: settings, standbys: standbys, sync: syncw,
			image: pgx.image, preload: pgx.preload, extensions: pgx.exts, pgBuild: pgx.build}
	}
	return nil
}

// pgCustom: the instance runs a custom image or has startup modules, so its
// major cannot move (message 2b).
func pgCustom(old store.Tile, m store.OperatedInstance) bool {
	return !deploy.PGOfficial(old.ImageRef) || len(m.Preload) > 0
}

// pgExtWork is what a file changes in an instance's image, startup modules
// and extension list; nil = untouched.
type pgExtWork struct {
	image         *string
	preload, exts *[]string
	// build is the list a recipe build applies (PGExtPlan said so), nil = none.
	build *[]string
}

func (x pgExtWork) any() bool {
	return x.image != nil || x.preload != nil || x.exts != nil || x.build != nil
}

// planBuiltPGExt is planPGExt for a recipe-built instance: its image and
// startup modules come from its recipes (messages 34, 21), and an extensions
// change is the PGExtPlan hook's plan, run by the apply step.
func (f *Flow) planBuiltPGExt(ctx context.Context, p *Plan, name string, tc TileConf, old store.Tile, have store.OperatedInstance, x *pgExtWork) error {
	if tc.Image != "" && tc.Image != old.ImageRef {
		p.block("tile %s: %s is built from its extensions; its image is not set by hand.", name, name)
	}
	if tc.Preload != nil && signedDiff(have.Preload, tc.Preload) != "" {
		p.block("tile %s: the startup modules of %s come from its recipes; remove preload, or set a custom image.", name, name)
	}
	if tc.Extensions == nil || f.PGExtPlan == nil {
		return nil
	}
	d := signedDiff(have.Extensions, tc.Extensions)
	if d == "" {
		return nil
	}
	lines, _, err := f.PGExtPlan(ctx, old, have, tc.Extensions, io.Discard)
	if _, invalid := errs.IsInvalid(err); invalid {
		p.block("tile %s: %v", name, err)
		return nil
	} else if _, conflict := errs.IsConflict(err); conflict {
		p.block("tile %s: %v", name, err)
		return nil
	} else if err != nil {
		return err
	}
	p.add(Change{Kind: "operated", Tile: name, Field: "extensions", New: d})
	for _, l := range lines {
		p.Warnings = append(p.Warnings, name+": "+l)
	}
	x.build = &tc.Extensions
	return nil
}

// planPGExt diffs the file's image, preload and extensions against the
// instance row, and blocks what the service would refuse.
func (f *Flow) planPGExt(
	ctx context.Context, p *Plan, w *work, name string, tc TileConf, old store.Tile, have store.OperatedInstance, exists bool,
) (pgExtWork, error) {
	var x pgExtWork
	if info, _ := deploy.DescribeEngine(tc.Engine); !info.Extensions {
		return x, nil
	}
	if exists && deploy.RecipeBuilt(have.ExtBuild) {
		return x, f.planBuiltPGExt(ctx, p, name, tc, old, have, &x)
	}
	// official image, list changes, nothing else: names a recipe brings make
	// the first build, the hook's plan (build false = none needed, the plain
	// path). A new instance is planned the same way on the tile it will be: it
	// is built by the apply, before its first rollout.
	at, official := old, deploy.PGOfficial(old.ImageRef) && (tc.Image == "" || tc.Image == old.ImageRef)
	if !exists {
		at = store.Tile{StackID: w.st.ID, EnvironmentID: w.e.ID, Slug: name, ImageRef: tc.Image}
		official = tc.Image == "" || deploy.PGOfficial(tc.Image)
		have = store.OperatedInstance{Engine: tc.Engine, Major: tc.Major}
	}
	if f.PGExtPlan != nil && official && tc.Preload == nil && tc.Extensions != nil && signedDiff(have.Extensions, tc.Extensions) != "" {
		lines, build, err := f.PGExtPlan(ctx, at, have, tc.Extensions, io.Discard)
		if _, invalid := errs.IsInvalid(err); invalid {
			p.block("tile %s: %v", name, err)
			return x, nil
		} else if _, conflict := errs.IsConflict(err); conflict {
			p.block("tile %s: %v", name, err)
			return x, nil
		} else if err != nil {
			return x, err
		}
		if build {
			p.add(Change{Kind: "operated", Tile: name, Field: "extensions", New: signedDiff(have.Extensions, tc.Extensions)})
			for _, l := range lines {
				p.Warnings = append(p.Warnings, name+": "+l)
			}
			x.build = &tc.Extensions
			return x, nil
		}
	}
	restart := false
	// an official image moves with the row (a new instance, or "" to a tag); a custom one here
	if exists && tc.Image != "" && tc.Image != old.ImageRef && (!deploy.PGOfficial(tc.Image) || !deploy.PGOfficial(old.ImageRef)) {
		p.add(Change{Kind: "operated", Tile: name, Field: "image", Old: old.ImageRef, New: tc.Image})
		x.image, restart = &tc.Image, true
	}
	startup := false
	if tc.Preload != nil {
		if d := signedDiff(have.Preload, tc.Preload); d != "" {
			p.add(Change{Kind: "operated", Tile: name, Field: "preload", New: d})
			x.preload, restart, startup = &tc.Preload, true, true
		}
	}
	var removed []string
	if tc.Extensions != nil {
		if d := signedDiff(have.Extensions, tc.Extensions); d != "" {
			p.add(Change{Kind: "operated", Tile: name, Field: "extensions", New: d})
			x.exts = &tc.Extensions
			removed = deploy.ExtMissing(tc.Extensions, have.Extensions)
		}
	}
	if !exists {
		return x, nil
	}
	if len(removed) > 0 {
		if err := f.blockListed(ctx, p, w, name, have, removed); err != nil {
			return x, err
		}
	}
	if x.image != nil || startup {
		standbys := tc.Standbys != nil && len(*tc.Standbys) > 0
		if !standbys && f.StandbyNames != nil {
			cur, err := f.StandbyNames(ctx, old)
			if err != nil {
				return x, err
			}
			standbys = len(cur) > 0
		}
		if standbys {
			p.block("tile %s: %s has a standby. Remove the standby, change the image or the startup modules, then add the standby again.", name, name)
		}
	}
	if startup {
		p.Warnings = append(p.Warnings, fmt.Sprintf(
			"%s restarts. A startup module runs in every database; a crash in it restarts every slice. Slices on it: %s.",
			name, f.sliceSlugs(ctx, have)))
	} else if restart {
		p.Warnings = append(p.Warnings, name+" restarts to change its image")
	}
	return x, nil
}

// sliceSlugs lists the slices cut from the instance, for the restart warning.
func (f *Flow) sliceSlugs(ctx context.Context, m store.OperatedInstance) string {
	var out []string
	ps, _ := f.D.Operated.ByInstance(ctx, m.ID)
	for _, pr := range ps {
		if t, err := f.D.Tiles.Get(ctx, pr.TileID); err == nil {
			out = append(out, t.Slug)
		}
	}
	if len(out) == 0 {
		return "none"
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

// blockListed: a name leaves the instance's list while a slice, in this file
// or live and untouched by it, lists it (message 5).
func (f *Flow) blockListed(ctx context.Context, p *Plan, w *work, name string, m store.OperatedInstance, removed []string) error {
	lists := map[string][]string{}
	ps, err := f.D.Operated.ByInstance(ctx, m.ID)
	if err != nil {
		return err
	}
	for _, pr := range ps {
		t, err := f.D.Tiles.Get(ctx, pr.TileID)
		if errors.Is(err, errs.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if _, inFile := w.re.Tiles[t.Slug]; !inFile {
			lists[t.Slug] = t.Extensions
		}
	}
	here := w.st.Slug + "/" + w.e.Slug + "/" + name
	for sn, stc := range w.re.Tiles {
		if stc.Type != tile.Slice || len(stc.Extensions) == 0 {
			continue
		}
		target, _, ok, err := f.sliceTarget(ctx, &Plan{}, w, toRow(sn, stc, w.st, w.e))
		if err != nil {
			return err
		}
		if ok && target == here {
			lists[sn] = stc.Extensions
		}
	}
	for _, ext := range removed {
		var by []string
		for _, sn := range slices.Sorted(maps.Keys(lists)) {
			if slices.Contains(lists[sn], ext) {
				by = append(by, sn)
			}
		}
		if len(by) == 0 {
			continue
		}
		more := ""
		if len(by) > 1 {
			more = fmt.Sprintf(" and %d more", len(by)-1)
		}
		p.block("tile %s: %s is listed by slice %s%s. Take it off the slice first.", name, ext, by[0], more)
	}
	return nil
}

// signedDiff is "+added −removed", each sorted; "" when the sets match.
func signedDiff(old, cur []string) string {
	var out []string
	for _, v := range slices.Sorted(slices.Values(cur)) {
		if !slices.Contains(old, v) {
			out = append(out, "+"+v)
		}
	}
	for _, v := range slices.Sorted(slices.Values(old)) {
		if !slices.Contains(cur, v) {
			out = append(out, "−"+v)
		}
	}
	return strings.Join(out, " ")
}

// planSlice: a slice tile's target resolves at plan time (DECIDE 194), so a
// slice that cannot reach its instance blocks the promote with the reason
// instead of failing a deploy. A new slice, a moved target or a moved
// default access or url is a row, and every tile that refs the slice redeploys.
// ponytail: an env_pairs edit upstream that moves the target under an
// unchanged provision_from shows no row; the slice's next deploy refuses
// the move (flow/operated Provision). Compare the provision's instance here
// if that surprise needs to come earlier.
func (f *Flow) planSlice(ctx context.Context, p *Plan, w *work, row, old store.Tile, exists bool) error {
	target, inst, ok, err := f.sliceTarget(ctx, p, w, row)
	if err != nil || !ok {
		return err
	}
	p.sliceRefs(w, row, inst)
	want := sliceWant{row: row, target: target, inst: inst, moved: !exists || deref(old.ProvisionFrom) != deref(row.ProvisionFrom)}
	want.row.ID = ""
	if exists {
		want.row.ID = old.ID
	}
	w.cuts = append(w.cuts, want)
	if err := f.checkSliceExt(ctx, p, w, row, target, inst.Engine); err != nil {
		return err
	}
	now := target + " (" + deref(row.DefaultAccess) + sliceURLNote(row) + sliceExtNote(row) + ")"
	c := Change{
		Kind: "slice",
		Tile: row.Slug,
		New:  now,
	}
	if exists {
		sameFrom := deref(old.ProvisionFrom) == deref(row.ProvisionFrom)
		if sameFrom && deref(old.DefaultAccess) == deref(row.DefaultAccess) && tile.URLOf(old) == tile.URLOf(row) &&
			slices.Equal(old.Extensions, row.Extensions) {
			return nil
		}
		if !slices.Equal(old.Extensions, row.Extensions) {
			w.redeploy[row.Slug] = true // the slice's own deploy creates the new extensions
		}
		c.Old = deref(old.ProvisionFrom)
		if sameFrom {
			c.Old = target
		}
		c.Old += " (" + deref(old.DefaultAccess) + sliceURLNote(old) + sliceExtNote(old) + ")"
	}
	p.add(c)
	w.sliced = append(w.sliced, row.Slug)
	return nil
}

// sliceExtNote is ", extensions a b" for a slice that lists some, "" otherwise.
func sliceExtNote(t store.Tile) string {
	if len(t.Extensions) == 0 {
		return ""
	}
	return ", extensions " + strings.Join(t.Extensions, " ")
}

// checkSliceExt refuses a slice's extension list the target cannot serve:
// not a postgres instance (message 31), a bad name (9), or a name the
// instance does not list (3). The instance's list is the file's when the file
// declares it, else its stored row's; neither known: no blocker, the deploy
// refuses.
func (f *Flow) checkSliceExt(ctx context.Context, p *Plan, w *work, row store.Tile, target, engine string) error {
	if len(row.Extensions) == 0 {
		return nil
	}
	if info, _ := deploy.DescribeEngine(engine); engine != "" && !info.Extensions {
		p.block("slice %s: extensions apply to postgres slices only", row.Slug)
		return nil
	}
	if err := deploy.CheckExtNames(row.Extensions); err != nil {
		p.block("slice %s: %v", row.Slug, err)
		return nil
	}
	parts := strings.Split(target, "/")
	if len(parts) != 3 {
		return nil
	}
	var list []string
	if tc, ok := w.re.Tiles[parts[2]]; ok && parts[0] == w.st.Slug && parts[1] == w.e.Slug && tc.Extensions != nil {
		list = tc.Extensions
	} else {
		m, ok, err := f.storedInstance(ctx, w, parts)
		if err != nil || !ok {
			return err
		}
		list = m.Extensions
	}
	for _, n := range deploy.ExtMissing(list, row.Extensions) {
		p.block("slice %s: %s is not enabled on %s. Add it to the instance's extensions first.", row.Slug, n, parts[2])
	}
	return nil
}

// storedInstance reads the instance row at stack/env/tile; false when there is none.
func (f *Flow) storedInstance(ctx context.Context, w *work, parts []string) (store.OperatedInstance, bool, error) {
	st, err := f.D.Stacks.GetBySlug(ctx, w.st.OrgID, parts[0])
	if err == nil {
		var e store.Environment
		if e, err = f.D.Envs.GetBySlug(ctx, st.ID, parts[1]); err == nil {
			var t store.Tile
			if t, err = f.D.Tiles.GetBySlug(ctx, e.ID, parts[2]); err == nil {
				var m store.OperatedInstance
				m, err = f.D.Operated.GetByTile(ctx, t.ID)
				return m, err == nil, ignoreMissing(err)
			}
		}
	}
	return store.OperatedInstance{}, false, ignoreMissing(err)
}

func ignoreMissing(err error) error {
	if errors.Is(err, errs.ErrNotFound) {
		return nil
	}
	return err
}

// sliceURLNote is ", pooled" for a slice that says so, "" for the default.
func sliceURLNote(t store.Tile) string {
	if tile.URLOf(t) == tile.Pooled {
		return ", pooled"
	}
	return ""
}

// sliceTarget resolves row's provision_from to "stack/env/tile" by the
// deploy's own rule (address.Resolve over deploy.Place), with this stack's
// part laid over from the file: its env_pairs, and this env's instance,
// which may land in this very promote. false: a blocker says why.
func (f *Flow) sliceTarget(ctx context.Context, p *Plan, w *work, row store.Tile) (string, store.OperatedInstance, bool, error) {
	name := row.Slug
	o := orgSlug(w)
	block := func(format string, a ...any) (string, store.OperatedInstance, bool, error) {
		p.block("slice %s: "+format, append([]any{name}, a...)...)
		return "", store.OperatedInstance{}, false, nil
	}
	rr, err := f.resolver(ctx, w)
	if err != nil {
		return "", store.OperatedInstance{}, false, err
	}
	raw, err := rr.Expand(params.InProvisionFrom, deref(row.ProvisionFrom))
	var unset errs.Unset
	switch {
	case errors.As(err, &unset):
		return block("provision_from needs params.%s set first", unset.Param)
	case err != nil:
		return block("provision_from: %v", err)
	}
	tg, err := address.ParseTarget(raw)
	if err != nil {
		return block("%v", err)
	}
	st, err := f.D.Stacks.GetBySlug(ctx, w.st.OrgID, tg.Stack)
	if errors.Is(err, errs.ErrNotFound) {
		return block("stack %s not found", tg.Stack)
	}
	if err != nil {
		return "", store.OperatedInstance{}, false, err
	}
	pl, err := f.D.Place(ctx, st, tg.Tile)
	if err != nil {
		return "", store.OperatedInstance{}, false, err
	}
	if st.ID == w.st.ID {
		tc, ok := w.re.Tiles[tg.Tile]
		if ok && tc.Type == tile.Operated {
			pl.Pairs = tc.EnvPairs
		}
		var h *address.Host
		if ok {
			h = &address.Host{
				Operated: tc.Type == tile.Operated,
				Ready:    true,
				Allow:    tc.Allow,
			}
		}
		pl.Envs[w.e.Slug] = h
	}
	me := address.Address{
		Org:   o,
		Stack: w.st.Slug,
		Env:   w.e.Slug,
		Tile:  name,
	}
	env, err := address.Resolve(o, me, w.base, tg, pl)
	if err != nil {
		return block("%v", err)
	}
	written := false
	if w.re != nil {
		_, written = w.re.Tiles[tg.Tile]
	}
	if st.ID != w.st.ID || env != w.e.Slug || !written {
		up, err := f.sourceRunning(ctx, st, env, tg.Tile)
		if err != nil {
			return "", store.OperatedInstance{}, false, err
		}
		if !up {
			return block("%s/%s/%s is not running; start it first", st.Slug, env, tg.Tile)
		}
	}
	inst, err := f.targetEngine(ctx, w, st, env, tg.Tile)
	if err != nil {
		return "", store.OperatedInstance{}, false, err
	}
	return st.Slug + "/" + env + "/" + tg.Tile, inst, true, nil
}

// targetEngine is the instance a slice provisions from: the stored one, else
// what the file's own tile will be made of. Engine is "" when there is none yet
// (the address rules own that).
func (f *Flow) targetEngine(ctx context.Context, w *work, st store.Stack, env, slug string) (store.OperatedInstance, error) {
	var none store.OperatedInstance
	e, err := f.D.Envs.GetBySlug(ctx, st.ID, env)
	if err == nil {
		var t store.Tile
		if t, err = f.D.Tiles.GetBySlug(ctx, e.ID, slug); err == nil {
			var m store.OperatedInstance
			if m, err = f.D.Operated.GetByTile(ctx, t.ID); err == nil {
				return m, nil
			}
		}
	}
	if !errors.Is(err, errs.ErrNotFound) {
		return none, err
	}
	if w.re != nil {
		usable, err := f.usableEngines(ctx, w)
		if err != nil {
			return none, err
		}
		// an engine the org may not use says nothing about itself to its slices
		if tc, ok := w.re.Tiles[slug]; ok && st.ID == w.st.ID && env == w.e.Slug && slices.Contains(usable, tc.Engine) {
			none.Engine = tc.Engine
			if rev := deploy.RevisionOf(tc.Engine); rev != "" {
				none.OperatorRevisionID = &rev
			}
		}
	}
	return none, nil
}

// sliceRefs blocks what the target's engine does not publish: a ref to an
// output it has no such name for, and a url other than direct on an engine
// with no pooler.
func (p *Plan) sliceRefs(w *work, row store.Tile, m store.OperatedInstance) {
	engine := m.Engine
	if engine == "" {
		return
	}
	if info, _ := deploy.DescribeInstance(m); tile.URLOf(row) != tile.Direct && !info.Pooler {
		p.block("slice %s: url %s applies to postgres slices only", row.Slug, tile.URLOf(row))
	}
	if w.re == nil {
		return
	}
	valid := deploy.InstanceOutputNames(m)
	for _, n := range slices.Sorted(maps.Keys(w.re.Tiles)) {
		for _, body := range refBodies(w.re.Tiles[n]) {
			field, ok := strings.CutPrefix(body, "tile."+row.Slug+".")
			if ok && !slices.Contains(valid, field) {
				p.block("environment %s tile %s: refs ${{ %s }}: a %s slice has no output %q; valid: %s",
					w.e.Slug, n, body, engine, field, strings.Join(valid, ", "))
			}
		}
	}
}

// sourceRunning: the instance a slice provisions from has a running replica.
// A missing row counts as running: the address rules own "unreachable".
func (f *Flow) sourceRunning(ctx context.Context, st store.Stack, env, slug string) (bool, error) {
	e, err := f.D.Envs.GetBySlug(ctx, st.ID, env)
	if errors.Is(err, errs.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	t, err := f.D.Tiles.GetBySlug(ctx, e.ID, slug)
	if errors.Is(err, errs.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	cs, err := f.D.Tiles.Replicas(ctx, t)
	if err != nil {
		return false, err
	}
	for _, c := range cs {
		if c.State == "running" {
			return true, nil
		}
	}
	return false, nil
}

// planDeletes: live tiles the file no longer declares. Never destructive:
// volumes are orphaned, not removed; an instance still serving slices
// outside this promote blocks it (there is no force in a promote).
func (f *Flow) planDeletes(ctx context.Context, p *Plan, w *work, live []store.Tile) error {
	gone := map[string]bool{}
	for _, t := range live {
		if _, ok := w.re.Tiles[t.Slug]; !ok {
			gone[t.ID] = true
		}
	}
	for _, t := range live {
		if !gone[t.ID] {
			continue
		}
		c := Change{Kind: "delete", Tile: t.Slug}
		if t.Kind == tile.Operated {
			m, err := f.D.Operated.GetByTile(ctx, t.ID)
			if err != nil && !errors.Is(err, errs.ErrNotFound) {
				return err
			}
			if err == nil {
				ps, err := f.D.Operated.ByInstance(ctx, m.ID)
				if err != nil {
					return err
				}
				for _, pr := range ps {
					if !gone[pr.TileID] {
						p.block("tile %s still holds a slice that stays; remove its slice tile first", t.Slug)
						break
					}
				}
				c.Note = "its data volume is orphaned and kept"
			}
		}
		p.add(c)
		w.deletes = append(w.deletes, t)
		w.sync = true
	}
	return nil
}

// pscope is where this work's params land; a sync with no file never sets it.
func (w *work) pscope() params.Scope {
	if w.paramScope.Kind != "" {
		return w.paramScope
	}
	return params.Scope{Kind: "env", ID: w.e.ID}
}

// paramDrop is a param the file no longer sets: apply deletes it. A secret
// is an optional plan row (key) and goes only when ticked.
type paramDrop struct {
	scope      params.Scope
	coll, name string
	secret     bool
	key        string
}

// planParams diffs the file's block for this env against the env's own scope
// (a PR env too: its copy of the stack's pr block). A static env also diffs
// the file's pr block against the stack's pr scope, the template new PR envs
// copy. Everything in a file-bound scope is managed: a name the block does
// not set is removed (see diffParams).
func (f *Flow) planParams(ctx context.Context, p *Plan, w *work, r *Resolved) error {
	w.paramScope = params.Scope{Kind: "env", ID: w.e.ID}
	if w.e.Type == environment.Ephemeral {
		if err := f.diffParams(ctx, p, w, w.paramScope, r.Params[planfile.PR], true, "", &w.params); err != nil {
			return err
		}
		return f.planLock(ctx, p, w)
	}
	if err := f.diffParams(ctx, p, w, w.paramScope, r.Params[w.e.Slug], false, "", &w.params); err != nil {
		return err
	}
	pr := params.Scope{Kind: "stack_pr", ID: w.st.ID}
	if err := f.diffParams(ctx, p, w, pr, r.Params[planfile.PR], false, planfile.PR, &w.prParams); err != nil {
		return err
	}
	return f.planLock(ctx, p, w)
}

// diffParams diffs block against scope, appending the writes to out. A plain
// value the panel holds differently is drift: the row shows both and applying
// sets the file's. A secret has no value in the file, so it never drifts.
// fromBranch (a PR env): a secret entry only declares, a missing one warns
// and none is ever written; a value never comes from the branch.
// A name the live scope holds and block does not set is a removal: plain
// ones apply with the plan, secrets are optional rows that need a tick.
// label names a non-env scope in the rows ("pr").
func (f *Flow) diffParams(
	ctx context.Context,
	p *Plan,
	w *work,
	scope params.Scope,
	block map[string]planfile.Entry,
	fromBranch bool,
	label string,
	out *[]params.Entry,
) error {
	have, err := f.D.Params.Values(ctx, scope, true)
	if err != nil {
		return err
	}
	where := ""
	if label != "" {
		where = label + "."
	}
	for _, key := range slices.Sorted(maps.Keys(block)) {
		decl := block[key]
		c, n, _ := strings.Cut(key, ".")
		old, ok := have[key]
		switch {
		case !decl.Secret && ok && old.Secret:
			p.block("params.%s%s is a secret; a secret is never turned back into a param", where, key)
		case decl.Secret && fromBranch && !ok:
			p.Warnings = append(p.Warnings, "params."+key+" is declared and not set; tiles that read it wait until it is")
		case decl.Secret && fromBranch:
		case decl.Secret && ok && !old.Secret:
			p.add(Change{Kind: "param", Field: where + key, Note: "becomes a secret"})
			*out = append(*out, params.Entry{Collection: c, Name: n, Kind: params.Secret})
		case decl.Secret && !ok && decl.Generate > 0:
			p.add(Change{Kind: "param", Field: where + key, Note: "generated"})
			*out = append(*out, params.Entry{
				Collection: c, Name: n, Kind: params.Secret, Value: params.Generate(decl.Generate),
			})
		case decl.Secret && !ok:
			// a gap: the plan can ask for the value in place; tiles that read it wait until it is set
			g := planfile.Gap{Kind: "secret", Scope: "env", Env: w.e.Slug, Key: key}
			if label != "" {
				g.Scope, g.Env = "stack", label
			}
			p.Gaps = append(p.Gaps, g)
		case decl.Secret:
		case !ok:
			p.add(Change{Kind: "param", Field: where + key, New: decl.Value})
			*out = append(*out, params.Entry{Collection: c, Name: n, Kind: params.Param, Value: decl.Value})
		case old.V != decl.Value:
			p.add(Change{
				Kind: "param", Field: where + key, Old: old.V, New: decl.Value,
				Note: "panel has " + old.V + ", file says " + decl.Value,
			})
			*out = append(*out, params.Entry{Collection: c, Name: n, Kind: params.Param, Value: decl.Value})
		}
	}
	for _, key := range slices.Sorted(maps.Keys(have)) {
		if _, set := block[key]; set {
			continue
		}
		c, n, _ := strings.Cut(key, ".")
		d := paramDrop{scope: scope, coll: c, name: n, secret: have[key].Secret, key: "param:" + where + key}
		ch := Change{Kind: "param", Field: where + key, Note: "removed: the file no longer sets it"}
		if d.secret {
			ch.Note = "secret removed: the file no longer sets it; a generated value cannot be recovered, tick to delete"
			ch.Optional, ch.Key = true, d.key
		} else {
			ch.Old = have[key].V
		}
		p.add(ch)
		w.drops = append(w.drops, d)
	}
	return nil
}

// planLock: a file lock that differs from the env's is a row that does not
// apply; locking is a member's call, made in the panel (SetEnvLock). A tiered
// env has its tier's lock, so the file's says nothing there.
func (f *Flow) planLock(ctx context.Context, p *Plan, w *work) error {
	if w.re == nil || w.re.Locked == nil || w.e.Type == environment.Ephemeral {
		return nil
	}
	if _, in, err := f.D.Tiers.Of(ctx, w.st.OrgID, w.e.Slug); err != nil {
		return err
	} else if in {
		p.Warnings = append(p.Warnings, "environments."+w.e.Slug+".locked is ignored; "+w.e.Slug+" is in an org tier, which holds the lock")
		return nil
	}
	if *w.re.Locked != w.e.Locked {
		word := func(l bool) string { return map[bool]string{true: "locked", false: "unlocked"}[l] }
		p.add(Change{
			Kind: "lock", Tile: w.e.Slug, Old: word(w.e.Locked), New: word(*w.re.Locked),
			Note: "needs a member to apply in the panel",
		})
	}
	return nil
}

// capOf is a stored cap in MB, 0 for none.
func capOf(mb *int64) int64 {
	if mb == nil {
		return 0
	}
	return *mb
}

func capWord(mb int64) string {
	if mb == 0 {
		return "no cap"
	}
	return fmt.Sprintf("%d MB", mb)
}

// applyVolumes declares the volumes the plan names and sets the caps the
// file gives, and their backup schedule. A cap that already matches is not touched.
func (f *Flow) applyVolumes(ctx context.Context, w *work) error {
	scope := volume.Scope{Kind: "env", ID: w.e.ID}
	for _, n := range slices.Sorted(maps.Keys(w.declare)) {
		v, _, err := f.D.Volumes.Declare(ctx, scope, n, nil)
		if err != nil {
			return err
		}
		if mb := w.declare[n].MaxSizeMB; mb != nil && f.SetVolumeCap != nil && int64(*mb) != capOf(v.MaxSizeMB) {
			var set *int64
			if *mb > 0 {
				set = new(int64)
				*set = int64(*mb)
			}
			if err := f.SetVolumeCap(ctx, v.ID, set); err != nil {
				return fmt.Errorf("volume %s: %w", n, err)
			}
		}
		if b := w.declare[n].Backup; b != nil && f.SetVolumeBackup != nil {
			cron := b.Schedule
			if b.None {
				cron = ""
			}
			if err := f.SetVolumeBackup(ctx, v.ID, cron, b.Keep); err != nil {
				return fmt.Errorf("volume %s: %w", n, err)
			}
		}
	}
	return nil
}

// backupWord names a volume's backup in a plan row: none, "<cron>, keep N"
// (keep 0 = everything), or the count when there are several schedules.
func backupWord(none bool, cron string, keep, n int) string {
	switch {
	case none:
		return "none"
	case n > 1:
		return fmt.Sprintf("%d schedules", n)
	case keep == 0:
		return cron + ", keep all"
	}
	return fmt.Sprintf("%s, keep %d", cron, keep)
}

func (f *Flow) planVolumes(ctx context.Context, p *Plan, w *work) error {
	scope := volume.Scope{Kind: "env", ID: w.e.ID}
	live, err := f.D.Volumes.List(ctx, scope)
	if err != nil {
		return err
	}
	byslug := map[string]store.Volume{}
	for _, v := range live {
		if v.InstanceID == nil {
			byslug[v.Slug] = v
		}
	}
	for _, n := range slices.Sorted(maps.Keys(w.re.Volumes)) {
		vc := w.re.Volumes[n]
		v, ok := byslug[n]
		changed := false
		switch {
		case !ok:
			p.add(Change{Kind: "volume", New: n})
			changed = true
		case v.OrphanedAt != nil:
			if blocked, err := f.blockKeptElsewhere(ctx, p, v); err != nil {
				return err
			} else if blocked {
				continue
			}
			p.RetainedVolumeChange = true
			p.add(Change{Kind: "volume", New: n, Note: "re-adopts the orphaned volume and its data"})
			changed = true
		default:
			if vc.MaxSizeMB != nil && int64(*vc.MaxSizeMB) != capOf(v.MaxSizeMB) {
				p.add(Change{Kind: "volume cap", Tile: n, Old: capWord(capOf(v.MaxSizeMB)), New: capWord(int64(*vc.MaxSizeMB))})
				changed = true
			}
			if vc.Backup != nil && f.VolumeBackup != nil {
				cron, keep, cnt, err := f.VolumeBackup(ctx, v.ID)
				if err != nil {
					return err
				}
				if old, want := backupWord(cnt == 0, cron, keep, cnt), backupWord(vc.Backup.None, vc.Backup.Schedule, vc.Backup.Keep, 1); old != want {
					p.add(Change{Kind: "volume backup", Tile: n, Old: old, New: want})
					changed = true
				}
			}
		}
		if !changed {
			continue
		}
		w.declare[n] = vc
	}
	for _, n := range slices.Sorted(maps.Keys(byslug)) {
		if _, ok := w.re.Volumes[n]; !ok && byslug[n].OrphanedAt == nil {
			p.RetainedVolumeChange = true
			p.add(Change{Kind: "orphan", Old: n, Note: "the volume and its data stay; retention deletes it later"})
			w.orphan = append(w.orphan, byslug[n])
		}
	}
	return nil
}

// planImages: what the env runs now vs what the release pins.
func (f *Flow) planImages(ctx context.Context, p *Plan, w *work, pins map[string]release.Pin) error {
	cur := map[string]release.Pin{}
	if w.e.ReleaseID != nil {
		var err error
		if cur, err = f.D.Releases.Pins(ctx, *w.e.ReleaseID); err != nil {
			return err
		}
	}
	tiles, err := f.desiredTiles(ctx, w)
	if err != nil {
		return err
	}
	// With no stack file a release only moves the pins of tiles the env
	// already has: one with none of them would land nothing.
	if w.re == nil && !slices.ContainsFunc(slices.Collect(maps.Keys(pins)), func(s string) bool {
		_, ok := tiles[s]
		return ok
	}) {
		p.block("%s has none of release #%d's tiles; add them first", w.e.Slug, w.rel.Number)
	}
	for _, c := range release.Diff(cur, pins) {
		if _, ok := tiles[c.Slug]; !ok || c.Slug == release.ConfigSlug {
			continue
		}
		p.add(Change{Kind: "image", Tile: c.Slug, Note: c.Kind})
		w.redeploy[c.Slug] = true
	}
	// A tile added after the env took this release has no diff row but
	// never ran: deploy it. A stopped tile keeps its containers, so it is
	// left alone.
	live, err := f.D.Tiles.List(ctx, w.e.ID)
	if err != nil {
		return err
	}
	for _, t := range live {
		if t.Kind == tile.Function && t.Trigger == tile.OnDeploy && !w.redeploy[t.Slug] {
			// A parked promote already moved the env's release, so its resume
			// sees an empty diff: a function whose pin moved since its last
			// run is deployed now, and its run queued from plan.Deployed.
			moved, err := f.pinMovedSinceRun(ctx, t, pins[t.Slug])
			if err != nil {
				return err
			}
			if moved {
				p.add(Change{Kind: "image", Tile: t.Slug, Note: "changed since its last run"})
				w.redeploy[t.Slug] = true
			}
		}
		if _, ok := pins[t.Slug]; !ok || w.redeploy[t.Slug] || t.Slug == release.ConfigSlug || tile.RunToCompletion(t.Kind) {
			continue
		}
		cs, err := f.D.Tiles.Replicas(ctx, t)
		if err != nil {
			return err
		}
		if len(cs) == 0 {
			stopped, _ := ctx.Value(movedStoppedReplicasKey{}).([]string)
			if slices.Contains(stopped, t.ID) {
				continue
			}
			p.add(Change{Kind: "image", Tile: t.Slug, Note: "not deployed yet"})
			w.redeploy[t.Slug] = true
			continue
		}
		// A promote that parked at deploy time already moved the env's
		// release, so its resume sees an empty diff: a tile still running
		// another image than the release pins is deployed now.
		if f.runsOther(ctx, t, w.e, cs) {
			p.add(Change{Kind: "image", Tile: t.Slug, Note: "runs another image"})
			w.redeploy[t.Slug] = true
		}
	}
	for _, n := range slices.Sorted(maps.Keys(tiles)) {
		if tiles[n] && pins[n].ImageID == nil {
			p.block("tile %s has no build in release #%d; build a commit first", n, w.rel.Number)
		}
	}
	return nil
}

// pinMovedSinceRun reports whether t's newest run was made on another pin
// than cur. No runs, or none that recorded a release, read as not moved.
func (f *Flow) pinMovedSinceRun(ctx context.Context, t store.Tile, cur release.Pin) (bool, error) {
	if f.D.Runs == nil || cur.Slug == "" {
		return false, nil
	}
	r, ok, err := f.D.Runs.Last(ctx, t.ID)
	if err != nil || !ok || r.ReleaseID == nil {
		return false, err
	}
	old, err := f.D.Releases.Pins(ctx, *r.ReleaseID)
	if err != nil {
		return false, err
	}
	o, ok := old[t.Slug]
	if !ok {
		return false, nil
	}
	return len(release.Diff(map[string]release.Pin{t.Slug: o}, map[string]release.Pin{t.Slug: cur})) > 0, nil
}

// runsOther reports whether a running replica of t was started on an image
// other than the one e's release pins for it.
// A replica names the ref it was started for in its stackr.ref label; one
// without it (started before the label) falls back to the image it names.
// ponytail: that fallback cannot compare a tag-started tile with a digest
// pin, so it reads as current; the label is the fix and ages the case out.
func (f *Flow) runsOther(ctx context.Context, t store.Tile, e store.Environment, cs []docker.Container) bool {
	ref, pinned, err := f.D.Current(ctx, t, e)
	if err != nil || !pinned || ref == "" {
		return false
	}
	return slices.ContainsFunc(cs, func(c docker.Container) bool {
		if c.State != "running" {
			return false
		}
		if l := c.Labels[deploy.LabelRef]; l != "" {
			return l != ref
		}
		return c.Image != "" && c.Image != ref &&
			(strings.Contains(c.Image, "@") || !strings.Contains(ref, "@"))
	})
}

// desiredTiles is slug → "builds from git" of what the env will run after
// the promote.
func (f *Flow) desiredTiles(ctx context.Context, w *work) (map[string]bool, error) {
	out := map[string]bool{}
	if w.re != nil {
		for n, tc := range w.re.Tiles {
			out[n] = builds(tc)
		}
		return out, nil
	}
	live, err := f.D.Tiles.List(ctx, w.e.ID)
	for _, t := range live {
		out[t.Slug] = tile.Builds(t)
	}
	return out, err
}

// builds: the file's tile is a git build (a service, or a cron or function
// without an image).
func builds(tc TileConf) bool {
	return tc.Type == tile.Service || (tile.RunToCompletion(tc.Type) && tc.Image == "")
}

func (f *Flow) resolver(ctx context.Context, w *work) (*params.Resolver, error) {
	s, err := f.D.ParamSnapshot(ctx, w.e, w.st, true)
	if err != nil {
		return nil, err
	}
	for _, e := range w.params { // this promote's own values count
		s.EnvParams[e.Collection+"."+e.Name] = params.Value{V: e.Value, Secret: e.Kind == params.Secret}
	}
	for _, d := range w.drops { // and so do its plain removals
		if !d.secret && d.scope == w.pscope() {
			delete(s.EnvParams, d.coll+"."+d.name)
		}
	}
	return params.NewResolver(s), nil
}

// toRow is the tile row the file asks for. A built tile with no git_url
// builds from the config repo, on the config branch unless it names one.
func toRow(name string, tc TileConf, st store.Stack, e store.Environment) store.Tile {
	t := store.Tile{
		StackID:          e.StackID,
		EnvironmentID:    e.ID,
		Name:             name,
		Slug:             name,
		Kind:             tc.Type,
		ImageRef:         tc.Image,
		Entrypoint:       string(tc.Entrypoint),
		Command:          tc.Command,
		ContainerPort:    tc.Port,
		PublishedPorts:   lines(tc.PublishedPorts),
		PublishedAllow:   lines(allowEntries(tc)),
		EndpointProtocol: tc.EndpointProtocol,
		User:             tc.User,
		ShmSizeMB:        tc.ShmSizeMB,
		Privileged:       tc.Privileged,
		Devices:          lines(tc.Devices),
		Lan:              lines(tc.LAN),
		Internet:         tc.Internet,
		BuildInternet:    tc.BuildInternet,
		HostNetwork:      tc.Network == "host",
		RestartPolicy:    tc.Restart,
		DependsOn:        lines(tc.DependsOn),
		Files:            lines(tc.Files),
		Volumes:          lines(tc.Volumes),
		Replicas:         tc.Replicas,
		UpdatePolicy:     tc.UpdatePolicy,
		TagPolicy:        tc.TagPolicy,
		EnvJSON:          jsonMap(tc.Env),
		Schedule:         tc.Schedule,
		Trigger:          tc.Trigger,
		TimeoutMinutes:   tc.TimeoutMinutes,
	}
	if tc.Type == tile.Slice {
		access := cmp.Or(tc.DefaultAccess, tile.Write)
		onRemove := cmp.Or(tc.OnRemove, tile.Keep)
		t.ProvisionFrom = &tc.ProvisionFrom
		t.DefaultAccess = &access
		t.OnRemove = &onRemove
		t.VersionDays, t.QuotaGB, t.CORSOrigins = tc.VersionDays, tc.QuotaGB, tc.CORSOrigins
		t.Extensions = tc.Extensions
		u := cmp.Or(tc.URL, tile.Direct)
		t.SliceURL = &u
	}
	for _, a := range tc.SliceAccess {
		t.SliceAccess = append(t.SliceAccess, store.SliceAccess{
			From:   a.From,
			Access: a.Access,
		})
	}
	if h := tc.Health; h != nil {
		if h.HTTP != nil {
			t.HealthHTTPPath, t.HealthHTTPStatus = strings.TrimSpace(h.HTTP.Path), int(h.HTTP.Status)
			t.HealthHTTPIntervalS, t.HealthHTTPTimeoutS, t.HealthHTTPRetries = h.HTTP.Interval, h.HTTP.Timeout, h.HTTP.Retries
		}
		if h.Exec != nil {
			t.HealthExecCmd, t.HealthExecStartPeriodS = strings.TrimSpace(h.Exec.Cmd), h.Exec.StartPeriod
			t.HealthExecIntervalS, t.HealthExecTimeoutS, t.HealthExecRetries = h.Exec.Interval, h.Exec.Timeout, h.Exec.Retries
		}
	}
	if tc.Limits != nil {
		t.CPULimit = tc.Limits.CPU
		t.MemLimitMB = tc.Limits.MemoryMB
	}
	if builds(tc) {
		t.GitURL = or(tc.GitURL, st.ConfigRepo)
		t.GitBranch = or(tc.Branch, st.ConfigBranch)
		t.BuildArgs = jsonMap(tc.BuildArgs)
		t.WatchPaths = lines(tc.WatchPaths)
		if tc.Build != nil {
			t.BuildContext = tc.Build.Context
			t.DockerfilePath = tc.Build.Dockerfile
		}
	}
	return t
}

func specOf(dc DomainConf, host string, port int) domain.Spec {
	sp := domain.Spec{
		Host:        host,
		Path:        dc.Path,
		Port:        or(dc.Port, port),
		HTTPS:       dc.HTTPS,
		ForceHTTPS:  dc.ForceHTTPS,
		RedirectTo:  dc.RedirectTo,
		TileIngress: strings.ToLower(strings.TrimSpace(dc.TileIngress)),
	}
	if x := dc.Proxy; x != nil {
		sp.Extras = domain.Extras{
			Websockets:  x.Websockets,
			MaxBodyMB:   x.MaxBodyMB,
			Headers:     x.Headers,
			Methods:     x.Methods,
			StripPrefix: x.StripPrefix,
			SecHeaders:  x.SecHeaders,
			Through:     domain.ThroughOf(x.Through),
			Allow:       x.Allow,
		}
		if x.BasicAuth != nil {
			sp.Extras.BasicAuth = &domain.BasicAuth{User: x.BasicAuth.User, Password: x.BasicAuth.Password}
		}
		if x.ForwardAuth != nil {
			sp.Extras.ForwardAuth = &domain.ForwardAuth{URL: x.ForwardAuth.URL, CopyHeaders: x.ForwardAuth.CopyHeaders}
		}
		if x.Timeouts != nil {
			sp.Extras.Timeouts = &domain.Timeouts{Dial: x.Timeouts.Dial, Read: x.Timeouts.Read, Write: x.Timeouts.Write}
		}
	}
	return sp
}

// sigOf and sigRow put a spec and a stored row in one comparable form.
func sigOf(s domain.Spec) string {
	x, _ := json.Marshal(s.Extras)
	return fmt.Sprint(
		s.Port,
		domain.On(s.HTTPS),
		domain.On(s.ForceHTTPS),
		strings.ToLower(s.RedirectTo),
		string(x),
		s.TileIngress,
		s.Auto,
		deref(s.ResourceID),
		sigRecords(s.Records),
	)

}

func sigRow(d store.Domain) string {
	return fmt.Sprint(d.ContainerPort, d.HTTPS, d.ForceHTTPS, d.RedirectTo, d.ProxyJSON, d.TileIngress, d.Auto, deref(d.ResourceID), sigRecords(d.Records))
}

// sigRecords is records in one comparable form: ids aside, order aside.
func sigRecords(rs []store.CustomRecord) string {
	var out []string
	for _, r := range rs {
		out = append(out, strings.ToLower(r.Name+"|"+r.Type)+"|"+r.Value) // a TXT keeps its case
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

func findDomain(ds []store.Domain, key string) (store.Domain, bool) {
	i := slices.IndexFunc(ds, func(d store.Domain) bool { return domKey(d.Host, d.Path) == key })
	if i < 0 {
		return store.Domain{}, false
	}
	return ds[i], true
}

// normPath is a file's path as a row stores it; one that cannot be cleaned
// stays as written (the plan blocks it).
func normPath(p string) string {
	if c, err := domain.CleanPath(p); err == nil {
		return c
	}
	return strings.TrimSpace(p)
}

// domKey is the address of a row as Caddy compares it, no case, path cleaned.
func domKey(host, path string) string { return strings.ToLower(host) + domain.PathKey(path) }

func defaultsJSON(d Defaults) string { return jsonOf(d) }

// canonSettings folds a stored blob to the form defaultsJSON writes.
func canonSettings(blob string) string {
	s, err := settings.Parse(blob)
	if err != nil {
		return blob
	}
	return jsonOf(Defaults(s))
}

func fromLabel(kind, branch string, auto bool) string {
	s := kind
	if kind == environment.FromBranch {
		s = branch
	}
	if auto {
		s += ", auto"
	}
	return s
}

func jsonOf(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func jsonMap(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	return jsonOf(m)
}

// allowEntries is the file's published_allow, nil when the key is missing.
func allowEntries(tc TileConf) []string {
	if tc.PublishedAllow == nil {
		return nil
	}
	return *tc.PublishedAllow
}

func lines(l []string) string { return strings.Join(l, "\n") }

func or[T comparable](a, b T) T {
	var zero T
	if a != zero {
		return a
	}
	return b
}

func short(sha string) string { return sha[:min(7, len(sha))] }

// planFlips is what a row of the file does to who can reach its host. A
// private address it would open to the public is an impact line the approver
// confirms (Plan.Opens); a flip from a PR env is refused, nobody there is
// asked. A private one is the impact line too.
func (f *Flow) planFlips(ctx context.Context, p *Plan, w *work, name, host, rowID string, sp domain.Spec) (string, error) {
	if f.RowFlips == nil {
		return "", nil
	}
	pr := w.e.Type == environment.Ephemeral
	flips, err := f.RowFlips(ctx, w.st.OrgID, w.e.Slug, pr, rowID, host, sp.TileIngress)
	if _, conflict := errs.IsConflict(err); conflict {
		p.block("tile %s: domain %s: %v", name, host, err)
		return "", nil
	} else if err != nil {
		return "", err
	}
	var lines []string
	for _, fl := range flips {
		switch {
		case pr:
			p.block("tile %s: domain %s: a PR env cannot change who can reach %s", name, host, fl.Host)
		case !fl.ToPrivate:
			if w.opens == nil {
				w.opens = map[string]bool{}
			}
			w.opens[fl.Host] = true
			lines = append(lines, opensImpact+": "+fl.Host)
		default:
			lines = append(lines, fl.Host+" becomes private")
		}
	}
	return strings.Join(lines, ", "), nil
}

type opensKey struct{}

// WithOpens carries the code a person confirmed the opening of private sites
// with; Apply runs a plan that opens any only under exactly its code.
func WithOpens(ctx context.Context, code string) context.Context {
	return context.WithValue(ctx, opensKey{}, code)
}

func opensCode(hosts []string) string {
	if len(hosts) == 0 {
		return ""
	}
	h := sha256.Sum256([]byte(strings.Join(hosts, "\n")))
	return hex.EncodeToString(h[:4])
}

// checkOpens refuses a plan that opens private sites unless its code was
// confirmed.
func checkOpens(ctx context.Context, p *Plan) error {
	if len(p.Opens) == 0 {
		return nil
	}
	have, _ := ctx.Value(opensKey{}).(string)
	switch {
	case have == "":
		return errs.Conflictf("%s would become public. Only a person who confirms it can promote this; a push or an image watch never does.", strings.Join(p.Opens, ", "))
	case have != p.OpensCode:
		return errs.Conflictf("The sites that become public changed since the plan (%s). Plan again.", strings.Join(p.Opens, ", "))
	}
	return nil
}
