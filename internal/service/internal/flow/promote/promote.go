// Package promote lands a release in an env: the stack file at the
// release's config commit becomes the env's tiles, domains, volumes and
// params, and the release's images become what those tiles run. Plan is the
// dry run; Apply recomputes the same plan and carries it out, so the two
// cannot disagree (B20). The one ladder rule serves promote and rollback (B2).
package promote

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domainres"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/opmember"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/params"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// HostFlip is an address that moves between public and private.
type HostFlip struct {
	Host      string
	ToPrivate bool
}

// ClearsPick is the explicit value CheckHostRow gets for a row whose file
// names no tile_ingress while a stored row of the host has one: applying it
// clears the pick on every row of the host.
const ClearsPick = "\x00clears-pick"

// Flow holds no Docker handle: containers change through D, which runs
// inside the caller's job.
type Flow struct {
	D *deploy.Flow
	// UsableEngines are the engines an org may make an instance of. Nil = all.
	UsableEngines func(ctx context.Context, orgID string) ([]string, error)
	// SetVolumeCap sets or clears (nil) a volume's size cap through the
	// service, which puts it on the host. Nil = the file's caps are ignored.
	SetVolumeCap func(ctx context.Context, volumeID string, mb *int64) error
	// VolumeBackup reads a volume's non-base schedules: the cron and keep of
	// the first, n = how many. Nil = the file's backup: is ignored.
	VolumeBackup func(ctx context.Context, volumeID string) (cron string, keep, n int, err error)
	// SetVolumeBackup makes the volume's non-base schedules exactly one with
	// cron and keep; cron "" = none. Nil = the file's backup: is ignored.
	SetVolumeBackup func(ctx context.Context, volumeID, cron string, keep int) error
	// Tx runs fn in one store transaction: a new instance and its primary row
	// are written together.
	Tx func(ctx context.Context, fn func(store.Tx) error) error
	// Members is leaf/opmember: a new postgres instance gets its primary row.
	Members *opmember.Leaf
	// Resources is leaf/domainres: the stack file's domains: rows and what
	// auto and apex domains resolve against.
	Resources *domainres.Leaf
	// Config reads the stack file (and a fetcher for its includes) at a
	// commit of the stack's config repo.
	Config func(ctx context.Context, st store.Stack, commit string, log io.Writer) ([]byte, Fetcher, error)
	// RepoWarning is the warning for a repo of stack st the connector it
	// clones through does not list ("" = none). tile: the repo is a tile's, not
	// the stack file's. Nil = no warnings.
	RepoWarning func(ctx context.Context, st store.Stack, repo string, tile bool) string
	// FileID is the git object id of a path of the stack's config repo at a
	// commit ("" = no such path); an error when the commit cannot be read.
	// Nil = file changes are not compared.
	FileID func(ctx context.Context, st store.Stack, commit, path string) (string, error)
	// DNS01 reports whether a wildcard host can get its certificate: it
	// is under a managed DNS domain.
	DNS01 func(ctx context.Context, host string) bool
	// Reroute rebuilds every node's firewall rules, off the request (port
	// source changes need no redeploy). Nil = nothing to rebuild.
	Reroute func(ctx context.Context)
	// RouteHeld reports whether an external route holds a host: a stack
	// file domain on it is blocked, as a UI domain is refused.
	RouteHeld func(ctx context.Context, host string) (bool, error)
	// CheckDNS checks a domain entry's records: and dns: managed for a
	// stack of orgID (have: the row's records today; hosts: the file's
	// other hostnames) and returns the records as stored, a note per new
	// one, or the plan error. It also refuses a host a custom record holds.
	// Nil takes the file's records unchecked.
	CheckDNS func(ctx context.Context, orgID, host, ingress string, recs, have []store.CustomRecord, managed bool, hosts []string) ([]store.CustomRecord, []string, error)
	// CheckTileIngress refuses a tile ingress name the host's managed domain
	// does not offer (the error lists the ones it does), or one too deep for
	// it. Nil takes the file's name unchecked.
	CheckTileIngress func(ctx context.Context, orgID, host, name string) error
	// CheckHostRow (explicit ClearsPick: the file clears the host's stored pick) refuses a host row whose tiers' ingress defaults disagree
	// when it names no tile_ingress. Nil takes the row unchecked.
	CheckHostRow func(ctx context.Context, orgID, host, explicit, envSlug string, pr bool) error
	// EffectiveIngress is the ingress an address uses given the name it
	// sets ("" = its managed domain's default): "direct" or the name. Nil
	// judges by the names alone.
	EffectiveIngress func(ctx context.Context, orgID, host, explicit string) (string, error)
	// IngressLock takes the panel's ingress lock; the func it returns frees it.
	IngressLock func() func()
	// RowFlips is the addresses a row (rowID "" = a new one) of the env
	// envSlug in orgID would flip between public and private. Nil sees none.
	RowFlips func(ctx context.Context, orgID, envSlug string, pr bool, rowID, host, explicit string) ([]HostFlip, error)
	// PrivateIngress says whether the ingress name keeps addresses off the
	// public records. Nil counts none as private.
	PrivateIngress func(ctx context.Context, orgID, name string) bool
	// CheckIngressLock refuses a tile ingress name the server lock cannot
	// open. Asked for a new row or a changed name only. Nil takes it unchecked.
	CheckIngressLock func(ctx context.Context, orgID, host, name string) error
	// CheckOtherOrgHost refuses a host another org's tile holds, on any path,
	// wildcards counted; tileID is the tile asking ("" = a new one). Nil
	// takes the file's host unchecked.
	CheckOtherOrgHost func(ctx context.Context, tileID, orgID, host string) error
	// WriteParams runs a params write through the service's change path, so
	// readers in other envs than skipEnv (the env being rolled out) redeploy.
	// Nil runs the write as is.
	WriteParams func(ctx context.Context, s params.Scope, skipEnv string, write func() error) error
	// Build builds one service tile at a commit and returns the image row id.
	Build func(ctx context.Context, st store.Stack, t store.Tile, commit string, log io.Writer) (string, error)
	// NodeOf is the name of the node the env runs on and whether that node
	// has a ready disk, which a new volume then lands on; for a create row's
	// details. Nil = the details name neither.
	NodeOf func(ctx context.Context, envID string) (node string, onDisk bool)
	// Placements gathers the facts the stack file's pin, ingress and exits
	// are checked against, for the env being planned. Nil = no checks.
	Placements func(ctx context.Context, envID string) (PlacementLive, error)
	// Forget runs once a tile's row is deleted: what the service keeps for
	// it outside the store (its build clone) goes. Nil = nothing.
	Forget func(ctx context.Context, t store.Tile)
	// DumpBeforeDrop backs the instance up before an explicit on_remove: drop
	// destroys a slice's data (a branch excepted); an error stops the removal. Nil = no dump.
	DumpBeforeDrop func(ctx context.Context, envID string, p store.Provision, log io.Writer) error
	// PITRChanged runs after an apply moved an instance's recovery window: the
	// weekly base backup follows it, and the shipper's state goes when it is
	// off. The restart that makes postgres archive is the rollout's. Nil = none.
	PITRChanged func(ctx context.Context, t store.Tile, m store.OperatedInstance)
	// PGSettings applies a file's settings to a running postgres instance
	// with the checks the API makes, and stores them (applied true); a refusal
	// fails the apply. A stopped instance is not asked (applied false) and the
	// apply stores them. Nil = stored unasked.
	PGSettings func(ctx context.Context, t store.Tile, m store.OperatedInstance, s map[string]string) (bool, error)
	// PGExt sets a postgres instance's image, startup modules and extension
	// list from a file, nil = the file leaves that field alone. A new or
	// stopped instance only stores them; a running one runs the extensions
	// change inline, with the apply's log. Nil = ignored.
	PGExt func(ctx context.Context, t store.Tile, m store.OperatedInstance, image *string, preload, exts *[]string, log io.Writer) error
	// PGExtPlan says whether a file's extension list for a postgres instance
	// needs a recipe build, with the lines to show. It must be fast and free of
	// side effects (no container, nothing stored): the plan step runs in a
	// request. t may be a tile the apply has not made yet (empty ID). build
	// false = the plain path stores the list. Nil = recipe changes in a file
	// are not planned.
	PGExtPlan func(ctx context.Context, t store.Tile, m store.OperatedInstance, exts []string, log io.Writer) (lines []string, build bool, err error)
	// PGExtApply plans, builds and applies the file's extension list exts for
	// instance tile t, in the apply job (the instance exists by then). Nil =
	// ignored.
	PGExtApply func(ctx context.Context, t store.Tile, exts []string, log io.Writer) error
	// StandbyPlan compares a file's standbys with instance tile t's cluster.
	// The cluster's nodes are the listed ones plus the tile's own placement
	// node, whichever role each plays now; only a node that is in one set and
	// not the other is a change (never the running primary's). t.ID empty =
	// a tile this apply creates. An unknown node is an invalid or conflict
	// error. SetStandbys carries a diff out, once the instance runs. Nil = the
	// file's standbys are ignored.
	// StandbyNames is the export's list: every member node but the tile's own
	// placement node, with a standby's sync mode when it is not auto.
	StandbyPlan  func(ctx context.Context, t store.Tile, want []Standby) (StandbyDiff, error)
	SetStandbys  func(ctx context.Context, t store.Tile, d StandbyDiff) error
	StandbyNames func(ctx context.Context, t store.Tile) ([]Standby, error)
}

// StandbyDiff is what a file's standbys change: nodes (names) to add with
// the mode each takes, standbys to remove, existing standbys whose mode
// moves, and Text, the plan row ("" = nothing).
type StandbyDiff struct {
	Add, Mode []Standby
	Remove    []string
	Text      string
}

// Plan is the dry run of promoting releaseID into envID.
func (f *Flow) Plan(ctx context.Context, envID, releaseID string, log io.Writer) (*Plan, error) {
	p, _, err := f.plan(ctx, envID, releaseID, log)
	return p, err
}

// Apply promotes. Blocked: a conflict naming every blocker, the same text
// the dry run shows.
func (f *Flow) Apply(ctx context.Context, envID, releaseID string, log io.Writer, swap func() error) (*Plan, error) {
	return f.ApplyTicked(ctx, envID, releaseID, nil, log, swap)
}

// ApplyTicked is Apply with the secret removal rows (Change.Key) the caller
// ticked; an unticked one stays.
func (f *Flow) ApplyTicked(ctx context.Context, envID, releaseID string, ticked []string, log io.Writer, swap func() error) (*Plan, error) {
	return f.ApplyGuarded(ctx, envID, releaseID, ticked, nil, log, swap)
}

// ApplyGuarded is ApplyTicked that first runs guard on the final plan, right
// before anything is applied; a guard error refuses the promote.
func (f *Flow) ApplyGuarded(ctx context.Context, envID, releaseID string, ticked []string, guard func(*Plan) error, log io.Writer, swap func() error) (*Plan, error) {
	p, w, err := f.plan(ctx, envID, releaseID, log)
	if err != nil {
		return nil, err
	}
	if guard != nil {
		if err := guard(p); err != nil {
			return p, err
		}
	}
	w.ticked = ticked
	if p.Blocked() {
		if err := needsApproval(p, w.st); err != nil {
			return p, err
		}
		return p, errs.Conflictf("%s", strings.Join(p.Blockers, "; "))
	}
	if err := checkOpens(ctx, p); err != nil {
		return p, err
	}
	if len(p.Changes) == 0 {
		logf(log, "plan: nothing to change\n")
	}
	for _, c := range p.Changes {
		logf(log, "plan: %s\n", c.Line())
	}
	late, err := f.swapOrDefer(ctx, w, swap)
	if err != nil {
		return p, err
	}
	err = f.apply(ctx, w, log, late)
	p.Deployed, p.Removed = w.deployed, w.removed
	return p, err
}

// applyParams writes the work's params: the env's own scope and, for a static
// env, the stack's pr scope. Plain removals go with the plan, a secret only
// when ticked. Each scope is one write through WriteParams, so readers in
// other envs redeploy and a changed pr secret reaches the open PR envs.
func (f *Flow) applyParams(ctx context.Context, w *work) error {
	for _, g := range []struct {
		scope params.Scope
		es    []params.Entry
	}{{w.pscope(), w.params}, {params.Scope{Kind: "stack_pr", ID: w.st.ID}, w.prParams}} {
		var drops []paramDrop
		for _, d := range w.drops {
			if d.scope == g.scope && (!d.secret || slices.Contains(w.ticked, d.key)) {
				drops = append(drops, d)
			}
		}
		if len(g.es) == 0 && len(drops) == 0 {
			continue
		}
		write := func() error {
			if len(g.es) > 0 {
				if err := f.D.Params.Merge(ctx, g.scope, g.es); err != nil {
					return err
				}
			}
			for _, d := range drops {
				if err := f.D.Params.Delete(ctx, g.scope, d.coll, d.name); err != nil && !errors.Is(err, errs.ErrNotFound) {
					return err
				}
			}
			return nil
		}
		if f.WriteParams == nil {
			if err := write(); err != nil {
				return err
			}
		} else if err := f.WriteParams(ctx, g.scope, w.e.ID, write); err != nil {
			return err
		}
	}
	return nil
}

func (f *Flow) apply(ctx context.Context, w *work, log io.Writer, swap func() error) error {
	d, e := f.D, w.e
	var err error
	if w.firstPin != "" {
		if w.place.FirstPin == nil {
			return errs.Conflictf("The first placement cannot be applied before deployment.")
		}
		if ctx, err = w.place.FirstPin(ctx, e.ID, w.firstPin, w.firstNeeds); err != nil {
			return err
		}
		if e, err = d.Envs.Get(ctx, e.ID); err != nil {
			return err
		}
	}
	if w.envEdit != nil {
		if w.envEdit.Color != e.Color {
			if e, err = d.Envs.SetColor(ctx, e, w.envEdit.Color); err != nil {
				return err
			}
		}
		if w.envEdit.FromKind != e.FromKind || w.envEdit.FromBranch != e.FromBranch || w.envEdit.Auto != e.Auto {
			if e, err = d.Envs.SetFrom(ctx, e, w.envEdit.FromKind, w.envEdit.FromBranch, w.envEdit.Auto); err != nil {
				return err
			}
		}
	}
	if w.envBlob != "" {
		if e, err = d.Envs.SetSettings(ctx, e, w.envBlob); err != nil {
			return err
		}
	}
	st := w.st
	if w.stackBlob != nil {
		if st, err = d.Stacks.SetSettings(ctx, st, *w.stackBlob); err != nil {
			return err
		}
	}
	// Resources before the tile domains that name them.
	for _, r := range w.resCreate {
		spec := domainres.Spec{
			ID:                  r.ID,
			Level:               domainres.Stack,
			OwnerID:             st.ID,
			Host:                r.Host,
			IncludeEnvOnDefault: r.IncludeEnvOnDefault,
			ACMEEmail:           r.ACMEEmail,
		}
		if _, err := f.Resources.Create(ctx, spec, st.OrgID, w.orgs); err != nil {
			return fmt.Errorf("domains: %s: %w", r.Host, err)
		}
	}
	for _, r := range w.resUpdate {
		if _, err := f.Resources.Update(ctx, r, r.IncludeEnvOnDefault, r.ACMEEmail); err != nil {
			return fmt.Errorf("domains: %s: %w", r.Host, err)
		}
	}
	if err := f.applyParams(ctx, w); err != nil {
		return err
	}
	if err := f.applyVolumes(ctx, w); err != nil {
		return err
	}
	for _, v := range w.orphan {
		if _, err := d.Volumes.Orphan(ctx, v); err != nil {
			return err
		}
	}

	if err := f.stillUsable(ctx, w); err != nil {
		return err
	}
	for _, row := range w.creates {
		t, err := d.Tiles.Create(ctx, row)
		if err != nil {
			return fmt.Errorf("create %s: %w", row.Slug, err)
		}
		logf(log, "created %s\n", t.Slug) // lockLog takes the new tile into the job's lock on this line
		if t.Kind == tile.Operated {
			if err := f.createInstance(ctx, t, w.re.Tiles[t.Slug].Engine, w.revs[t.Slug]); err != nil {
				return err
			}
		}
	}
	for _, u := range w.updates {
		if _, _, err := d.Tiles.Update(ctx, u[0], u[1]); err != nil {
			return fmt.Errorf("update %s: %w", u[0].Slug, err)
		}
	}
	if err := f.applyInstances(ctx, w, e, log); err != nil {
		return err
	}
	dns01 := func(host string) bool { return f.DNS01 != nil && f.DNS01(ctx, host) }
	reroute := false
	for _, name := range slices.Sorted(maps.Keys(w.domains)) {
		t, err := d.Tiles.GetBySlug(ctx, e.ID, name)
		if err != nil {
			return err
		}
		dw := w.domains[name]
		for id, sp := range dw.update {
			row, err := d.Domains.Get(ctx, id)
			if err != nil {
				return err
			}
			unlock := f.hold()
			if err := f.noOpening(ctx, w, e, id, sp); err != nil {
				unlock()
				return err
			}
			_, err = d.Domains.Update(ctx, row, sp, dns01(sp.Host))
			unlock()
			if err != nil {
				return err
			}
		}
		cs, err := d.Tiles.Replicas(ctx, t)
		if err != nil {
			return err
		}
		var reps []string
		for _, c := range cs {
			if !c.HostNetwork { // on the host's network: no ingress network to join
				reps = append(reps, c.ID)
			}
		}
		for _, sp := range dw.add {
			unlock := f.hold()
			if err := f.noOpening(ctx, w, e, "", sp); err != nil {
				unlock()
				return err
			}
			_, err := d.Domains.Attach(ctx, t.ID, sp, dns01(sp.Host), reps)
			unlock()
			if err != nil {
				return fmt.Errorf("%s: domain %s: %w", name, sp.Host, err)
			}
			// the replicas joined an ingress network after they started: the
			// rules of a tile with no internet must name that address now
			reroute = reroute || len(reps) > 0
		}
	}
	// The removals come after every addition: a stop before them leaves each
	// old route in place, and a new row without a name has taken the private
	// pick of the host from the rows still there.
	for _, name := range slices.Sorted(maps.Keys(w.domains)) {
		for _, row := range w.domains[name].remove {
			if err := d.Domains.Detach(ctx, row); err != nil {
				return err
			}
		}
	}
	if err := f.deleteTiles(ctx, w, e, log); err != nil {
		return err
	}

	if e, err = d.Envs.SetRelease(ctx, e, w.rel.ID); err != nil {
		return err
	}
	if w.sync && d.Sync != nil {
		if err := d.Sync(ctx); err != nil {
			return err
		}
	}
	if (w.rules || reroute) && f.Reroute != nil {
		f.Reroute(ctx)
	}
	journal := rolloutJournalOf(ctx)
	if journal.Before != nil {
		for _, place := range w.placing {
			if place.Scope != "env" || place.ScopeID != e.ID || place.Field != "pin" {
				return errs.Conflictf("Review other placement changes separately before moving and promoting.")
			}
		}
		// Move-and-promote already approved the environment's own pin on
		// its current node. Land it before journaling finished metadata.
		if err := f.applyPlacing(ctx, w, log); err != nil {
			return err
		}
	}
	if err := f.rollout(ctx, w, e, log, swap); err != nil {
		return err
	}
	// a new instance's standbys follow its primary, which runs now
	if err := f.applyNewStandbys(ctx, w, e); err != nil {
		return err
	}
	if journal.Before != nil {
		return nil
	}
	return f.applyPlacing(ctx, w, log)
}

// applyNewStandbys adds the standbys of the instances this apply created,
// once their primaries run (a standby copies a running primary).
func (f *Flow) applyNewStandbys(ctx context.Context, w *work, e store.Environment) error {
	if f.SetStandbys == nil {
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(w.newStandbys)) {
		t, err := f.D.Tiles.GetBySlug(ctx, e.ID, name)
		if err != nil {
			return err
		}
		if err := f.SetStandbys(ctx, t, w.newStandbys[name]); err != nil {
			return fmt.Errorf("%s: standbys: %w", name, err)
		}
	}
	return nil
}

// swapOrDefer marks the job swapping before the first write, unless a tile of
// the rollout waits on a dependency: the wait must stay cancellable, so the
// swap is handed on (late) and comes per tile, once its wait is over.
// ponytail: with a wait in the env the row writes are cancellable too; a
// re-run re-plans from whatever landed.
func (f *Flow) swapOrDefer(ctx context.Context, w *work, swap func() error) (late func() error, err error) {
	if swap == nil {
		return nil, nil
	}
	live, err := f.D.Tiles.List(ctx, w.e.ID)
	if err != nil {
		return nil, err
	}
	rows := append(slices.Clone(live), w.creates...)
	for _, u := range w.updates {
		rows = append(rows, u[1])
	}
	if slices.ContainsFunc(rows, deploy.Waits) {
		return swap, nil
	}
	return nil, swap()
}

// Stopped is a rollout that failed at Tile: Pending are the tiles after it
// that never ran. The service keeps both on the failed job for the canvas.
type Stopped struct {
	Tile    string
	Pending []string
	Err     error
}

func (s *Stopped) Error() string { return s.Err.Error() }
func (s *Stopped) Unwrap() error { return s.Err }

// partly is a tile's rollout failure once the env already points at the new
// release: some tiles run it and some do not. A park keeps its own text. The
// cause is the last line, which is the one a tile card shows.
func partly(slug string, pending []string, err error) error {
	_, unset := errs.IsUnset(err)
	_, approval := errs.IsNeedsApproval(err)
	if unset || approval {
		return &Stopped{slug, pending, fmt.Errorf("deploy %s: %w", slug, err)}
	}
	return &Stopped{slug, pending, fmt.Errorf("the environment is partly rolled out on the new release, promote again to finish it\ndeploy %s: %w", slug, err)}
}

// applyInstances writes the file's allow list and env pairs onto each
// operated tile's instance row whose either moved; nothing redeploys. A
// moved image, startup list or extension list goes through PGExt, for a new
// instance too (the service stores it, or runs the change inline).
func (f *Flow) applyInstances(ctx context.Context, w *work, e store.Environment, log io.Writer) error {
	d := f.D
	o, err := d.Orgs.Get(ctx, w.st.OrgID)
	if err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(w.instances)) {
		iw := w.instances[name]
		t, err := d.Tiles.GetBySlug(ctx, e.ID, name)
		if err != nil {
			return err
		}
		m, err := d.Operated.GetByTile(ctx, t.ID)
		if err != nil {
			return err
		}
		if m, err = d.Operated.SetAllow(ctx, m, o.Slug, iw.allow); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if m, err = d.Operated.SetEnvPairs(ctx, m, iw.pairs); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if (iw.image != nil || iw.preload != nil || iw.extensions != nil) && f.PGExt != nil {
			// before the settings: an extension's settings need its module loaded
			if err := f.PGExt(ctx, t, m, iw.image, iw.preload, iw.extensions, log); err != nil {
				return fmt.Errorf("%s: extensions: %w", name, err)
			}
			if m, err = d.Operated.GetByTile(ctx, t.ID); err != nil { // the hook stored them
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		if iw.pgBuild != nil && f.PGExtApply != nil {
			// the recipe build the plan step announced, resolved and run here
			if err := f.PGExtApply(ctx, t, *iw.pgBuild, log); err != nil {
				return fmt.Errorf("%s: extensions: %w", name, err)
			}
			if m, err = d.Operated.GetByTile(ctx, t.ID); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		if iw.settings != nil {
			applied := false
			if f.PGSettings != nil {
				if applied, err = f.PGSettings(ctx, t, m, *iw.settings); err != nil {
					return fmt.Errorf("%s: settings: %w", name, err)
				}
				if m, err = d.Operated.GetByTile(ctx, t.ID); err != nil { // the hook stored them
					return fmt.Errorf("%s: %w", name, err)
				}
			}
			if !applied {
				if m, err = d.Operated.SetSettings(ctx, m, *iw.settings); err != nil {
					return fmt.Errorf("%s: %w", name, err)
				}
			}
		}
		if iw.standbys != nil && f.SetStandbys != nil {
			if err := f.SetStandbys(ctx, t, *iw.standbys); err != nil {
				return fmt.Errorf("%s: standbys: %w", name, err)
			}
		}
		if iw.sync != nil {
			if m, err = d.Operated.SetSync(ctx, m, iw.sync.prefer, iw.sync.limitMS, iw.sync.required); err != nil {
				return fmt.Errorf("%s: sync: %w", name, err)
			}
		}
		if iw.pitr != nil {
			if m, err = d.Operated.SetPITR(ctx, m, *iw.pitr); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			if f.PITRChanged != nil {
				f.PITRChanged(ctx, t, m)
			}
		}
	}
	return nil
}

// createInstance is the instance row of a new operated tile. An engine with
// standbys gets its primary member row; a versioned one records the major its
// image names, which its data path and flags follow.
func (f *Flow) createInstance(ctx context.Context, t store.Tile, engine, revision string) error {
	return f.Tx(ctx, func(tx store.Tx) error {
		ml := operated.New(tx.OperatedInstances, tx.Provisions, tx.Bindings, tx.KeptSlices, tx.OperatedSlots)
		m, err := ml.CreateFromRevision(ctx, t.ID, engine, "stackr", "", revision)
		if err != nil {
			return err
		}
		info, _ := deploy.DescribeEngine(engine)
		if info.Replicas {
			if _, err = opmember.New(tx.OperatedMembers).CreatePrimary(ctx, m.ID); err != nil {
				return err
			}
		}
		if !info.Versioned {
			return nil
		}
		if major := deploy.ImageMajor(cmp.Or(t.ImageRef, deploy.EngineImage(engine))); major > 0 {
			_, err = ml.SetMajor(ctx, m, major)
		}
		return err
	})
}

// goingInstances are the instances that leave in this same call: the tile is
// in ts and so is every slice on it, so nothing keeps the instance.
func (f *Flow) goingInstances(ctx context.Context, ts []store.Tile) (map[string]bool, error) {
	in := map[string]bool{}
	for _, t := range ts {
		in[t.ID] = true
	}
	going := map[string]bool{}
	for _, t := range ts {
		if t.Kind != tile.Operated {
			continue
		}
		m, err := f.D.Operated.GetByTile(ctx, t.ID)
		if errors.Is(err, errs.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		ps, err := f.D.Operated.ByInstance(ctx, m.ID)
		if err != nil {
			return nil, err
		}
		going[m.ID] = !slices.ContainsFunc(ps, func(p store.Provision) bool { return !in[p.TileID] })
	}
	return going, nil
}

// unbindGuarded removes consumer t's logins on imported engines. One on a
// going instance does not hold t back.
func (f *Flow) unbindGuarded(ctx context.Context, t store.Tile, going map[string]bool, log io.Writer) error {
	d := f.D
	bound, err := d.Operated.Bound(ctx, t.ID)
	if err != nil {
		return err
	}
	for _, id := range slices.Sorted(maps.Keys(bound)) {
		guarded, err := d.Engines.Guarded(ctx, bound[id])
		if err != nil {
			return err
		}
		if !guarded {
			continue
		}
		p, err := d.Operated.GetProvision(ctx, bound[id].ProvisionID)
		if err != nil {
			return err
		}
		if going[p.InstanceID] {
			if err := d.Engines.Forsake(ctx, bound[id], log); err != nil {
				return err
			}
			continue
		}
		if err := d.Engines.Unbind(ctx, bound[id]); err != nil {
			return fmt.Errorf("%s stays, its login cannot be removed: %w", t.Slug, err)
		}
	}
	return nil
}

// deleteTiles: consumers first, so an instance goes after its slices.
func (f *Flow) deleteTiles(ctx context.Context, w *work, e store.Environment, log io.Writer) error {
	var err error
	w.removed, err = f.Remove(ctx, e, w.deletes, log)
	return err
}

// Remove takes tiles of env e off the box and out of the store: containers,
// ingress, a consumer's bindings, a slice tile's provision (its data dropped
// or kept by on_remove), an operated tile's instance (volumes orphaned, its
// network last). Consumers go first, then slices, then operated tiles, so
// nothing goes while something in this env still binds it. An engine
// failure on a binding is logged, not fatal: its row goes with the tile.
// It returns the ids of the tiles it removed, also on an error.
func (f *Flow) Remove(ctx context.Context, e store.Environment, ts []store.Tile, log io.Writer) (removed []string, err error) {
	d := f.D
	order := slices.Clone(ts)
	slices.SortStableFunc(order, func(a, b store.Tile) int {
		return removeRank(a) - removeRank(b)
	})
	going, err := f.goingInstances(ctx, ts)
	if err != nil {
		return removed, err
	}
	for _, t := range order {
		net := ""
		if t.Kind == tile.Operated {
			m, err := d.Operated.GetByTile(ctx, t.ID)
			switch {
			case err == nil:
				// Refused before anything moves: an instance still holding
				// slices keeps its volumes, container and rows.
				// ponytail: refuse, never drain; removing the slice tiles first
				// (or a forced Engines.Teardown) is the way out, a UI verb for
				// the forced drop when someone needs it.
				if _, err := d.Operated.Teardown(ctx, m, false); err != nil {
					return removed, err
				}
				if err := f.orphan(ctx, e, m); err != nil {
					return removed, err
				}
				// Before the container, so the engine can still reach it.
				if err := d.Engines.Teardown(ctx, t, false, log); err != nil {
					return removed, err
				}
				net = operated.Network(m.ID)
			case !errors.Is(err, errs.ErrNotFound):
				return removed, err
			}
		}
		// An app whose login on an imported engine cannot be removed stays: its
		// row would go by cascade and leave a live login behind.
		if t.Kind != tile.Slice && t.Kind != tile.Operated && d.Engines != nil {
			if err := f.unbindGuarded(ctx, t, going, log); err != nil {
				return removed, err
			}
		}
		if err := d.Tiles.Teardown(ctx, t, e.Network); err != nil {
			return removed, err
		}
		if err := d.Domains.CloseIngress(ctx, t.ID); err != nil {
			return removed, err
		}
		switch {
		case net != "":
			if err := d.Envs.DropShared(ctx, net); err != nil {
				logf(log, "warning: network %s stays: %v\n", net, err)
			}
		case d.Engines == nil:
		case t.Kind == tile.Slice:
			p, ok, err := d.Operated.ProvisionOf(ctx, t.ID)
			if err != nil {
				return removed, err
			}
			if ok {
				drop := deref(t.OnRemove) == tile.Drop || e.Type == environment.Ephemeral
				if deref(t.OnRemove) == tile.Drop && t.BranchOf == nil && f.DumpBeforeDrop != nil { // a branch is a throwaway copy
					// a big database outlasts the job's cap: own 12 h budget (the kind is not in dataCaps)
					dctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 12*time.Hour)
					err := f.DumpBeforeDrop(dctx, e.ID, p, log)
					stop()
					if err != nil {
						return removed, fmt.Errorf("backup before dropping %s: %w", p.DBName, err)
					}
					// the backup can outlast a switch to keep: read the mode again
					cur, err := d.Tiles.Get(ctx, t.ID)
					if err != nil {
						return removed, err
					}
					if mode := cmp.Or(deref(cur.OnRemove), tile.Keep); mode != tile.Drop && e.Type != environment.Ephemeral {
						return removed, errs.Conflictf("On remove is %s now. Nothing was dropped.", mode)
					}
				}
				dropSlice := d.Engines.Drop
				if going[p.InstanceID] {
					dropSlice = d.Engines.Abandon
				}
				if err := dropSlice(ctx, p, drop, log); err != nil {
					return removed, err
				}
			}
		default:
			bound, err := d.Operated.Bound(ctx, t.ID)
			if err != nil {
				return removed, err
			}
			for _, id := range slices.Sorted(maps.Keys(bound)) {
				if err := d.Engines.Unbind(ctx, bound[id]); err != nil {
					logf(log, "warning: unbind %s: %v\n", bound[id].DBUser, err)
				}
			}
		}
		if t.Kind == tile.Slice {
			if err := f.forgetSlice(ctx, e, t.Slug); err != nil {
				return removed, err
			}
		}
		if err := d.Tiles.Delete(ctx, t.ID); err != nil {
			return removed, err
		}
		if f.Forget != nil {
			f.Forget(ctx, t)
		}
		removed = append(removed, t.ID)
		logf(log, "removed %s\n", t.Slug)
	}
	if len(removed) > 0 {
		// Share volumes have no row; the ones no remaining tile row names go.
		st, err := d.Stacks.Get(ctx, e.StackID)
		if err != nil {
			return removed, err
		}
		uses, err := f.shareUses(ctx, st.OrgID)
		if err != nil {
			return removed, err
		}
		held, err := d.Volumes.SweepShares(ctx, st.OrgID, uses)
		if err != nil {
			return removed, err
		}
		if len(held) > 0 {
			logf(log, "warning: %d share volumes stay: a container holds them\n", len(held))
		}
	}
	return removed, nil
}

// shareUses is every share line of every tile row in the org: the keep set
// of a share sweep.
func (f *Flow) shareUses(ctx context.Context, orgID string) ([]volume.ShareUse, error) {
	d := f.D
	sts, err := d.Stacks.List(ctx, orgID)
	if err != nil {
		return nil, err
	}
	var uses []volume.ShareUse
	for _, st := range sts {
		ts, err := d.Tiles.ListByStack(ctx, st.ID)
		if err != nil {
			return nil, err
		}
		for _, t := range ts {
			for _, l := range tile.Lines(t.Volumes) {
				if m, err := tile.ParseMount(l); err == nil && m.Kind == tile.MountShare {
					uses = append(uses, volume.ShareUse{Share: m.Share, Sub: m.Sub})
				}
			}
		}
	}
	return uses, nil
}

// forgetSlice drops every slice_access entry naming slice slug from the
// other tiles of env e, so no consumer keeps naming a slice that is gone.
func (f *Flow) forgetSlice(ctx context.Context, e store.Environment, slug string) error {
	ts, err := f.D.Tiles.List(ctx, e.ID)
	if err != nil {
		return err
	}
	for _, t := range ts {
		cur := t
		cur.SliceAccess = slices.DeleteFunc(slices.Clone(t.SliceAccess), func(a store.SliceAccess) bool {
			return a.From == slug
		})
		if len(cur.SliceAccess) == len(t.SliceAccess) {
			continue
		}
		if _, _, err := f.D.Tiles.Update(ctx, t, cur); err != nil {
			return err
		}
	}
	return nil
}

// removeRank: consumers, then slices, then operated tiles.
func removeRank(t store.Tile) int {
	switch t.Kind {
	case tile.Slice:
		return 1
	case tile.Operated:
		return 2
	}
	return 0
}

// orphan marks the instance's data volumes orphaned: kept, and reclaimed
// only after retention.
func (f *Flow) orphan(ctx context.Context, e store.Environment, m store.OperatedInstance) error {
	vs, err := f.D.Volumes.List(ctx, volume.Scope{Kind: "env", ID: e.ID})
	if err != nil {
		return err
	}
	for _, v := range vs {
		if v.InstanceID == nil || *v.InstanceID != m.ID {
			continue
		}
		if _, err := f.D.Volumes.Orphan(ctx, v); err != nil {
			return err
		}
	}
	return nil
}

// rollout runs every tile the plan touched: operated tiles, then slice tiles
// (their provision needs the instance up), then the rest, each pass in
// depends_on order. Image tiles whose tag moved run the tag and are pinned
// again in one derived release.
func (f *Flow) rollout(ctx context.Context, w *work, e store.Environment, log io.Writer, swap func() error) error {
	d := f.D
	live, err := d.Tiles.List(ctx, e.ID)
	if err != nil {
		return err
	}
	bySlug := map[string]store.Tile{}
	var slugs []string
	for _, t := range live {
		bySlug[t.Slug] = t
		slugs = append(slugs, t.Slug)
	}
	order := topo(slugs, depsOf(live))
	if order == nil {
		return errors.New("depends_on has a cycle")
	}
	var run []string
	for pass := range 3 {
		for _, s := range order {
			if w.redeploy[s] && rolloutPass(bySlug[s]) == pass {
				run = append(run, s)
			}
		}
	}
	pins, err := d.Releases.Pins(ctx, w.rel.ID)
	if err != nil {
		return err
	}
	journal := rolloutJournalOf(ctx)
	var track bool
	if journal.Before != nil {
		planned := make([]store.Tile, 0, len(run))
		for _, slug := range run {
			planned = append(planned, bySlug[slug])
		}
		track, err = journal.Before(ctx, planned)
		if err != nil {
			return err
		}
	}
	var repin []release.Pin
	for i, s := range run {
		t := bySlug[s]
		ref, pinned := t.ImageRef, false
		if !w.unpin[s] {
			if ref, pinned, err = d.Current(ctx, t, e); err != nil {
				return err
			}
		}
		// A tile whose tag was edited outside the stack file takes the
		// pinned tag back, so a later redeploy stays on what the release
		// runs (DECIDE 140). A bare-repo pin names no tag to take.
		if p := pins[s]; pinned && tile.Pulls(t) && p.Repo != t.ImageRef && deploy.RepoOf(p.Repo) != p.Repo {
			cur := t
			cur.ImageRef = p.Repo
			if t, _, err = d.Tiles.Update(ctx, t, cur); err != nil {
				return err
			}
		}
		logf(log, "deploying %s\n", s)
		markSwap := swap
		if track {
			markSwap = func() error {
				if err := journal.Starting(ctx, t); err != nil {
					return err
				}
				if swap != nil {
					return swap()
				}
				return nil
			}
		}
		digest, err := d.Run(ctx, t, ref, log, markSwap)
		if err != nil {
			return partly(s, run[i+1:], err)
		}
		w.deployed = append(w.deployed, t.ID)
		if track {
			if err := journal.Finished(ctx, t); err != nil {
				return err
			}
		}
		if tile.Pulls(t) && !pinned && digest != "" {
			repin = append(repin, release.Pin{Slug: s, Repo: t.ImageRef, Digest: digest})
		}
	}
	if len(repin) == 0 {
		return nil
	}
	r, err := d.Releases.Derive(ctx, e.StackID, w.rel.ID, "promote", release.EnvLine(e.ID), repin...)
	if err != nil {
		return err
	}
	if _, err = d.Envs.SetRelease(ctx, e, r.ID); err != nil {
		return err
	}
	return d.Releases.Carry(ctx, e.StackID, w.rel.ID, r.ID, release.Lines(e)...)
}

// rolloutPass: operated tiles, then slices, then everything else.
func rolloutPass(t store.Tile) int {
	switch t.Kind {
	case tile.Operated:
		return 0
	case tile.Slice:
		return 1
	}
	return 2
}

func replicaIDs(ctx context.Context, d *deploy.Flow, t store.Tile) ([]string, error) {
	cs, err := d.Tiles.Replicas(ctx, t)
	var ids []string
	for _, c := range cs {
		ids = append(ids, c.ID)
	}
	return ids, err
}

func depsOf(ts []store.Tile) map[string]TileConf {
	out := map[string]TileConf{}
	for _, t := range ts {
		out[t.Slug] = TileConf{DependsOn: tile.Lines(t.DependsOn)}
	}
	return out
}

func logf(w io.Writer, format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }

// hold takes the panel's one ingress lock around a row's check and write, so
// no other change lands between them; the returned func releases it.
func (f *Flow) hold() func() {
	if f.IngressLock == nil {
		return func() {}
	}
	return f.IngressLock()
}

// noOpening refuses a row write that would open a private address to the
// public unless the plan named it (and checkOpens had it confirmed): one
// found now means the org changed since the plan (plan again).
func (f *Flow) noOpening(ctx context.Context, w *work, e store.Environment, rowID string, sp domain.Spec) error {
	if f.RowFlips == nil {
		return nil
	}
	st, err := f.D.Stacks.Get(ctx, e.StackID)
	if err != nil {
		return err
	}
	flips, err := f.RowFlips(ctx, st.OrgID, e.Slug, e.Type == environment.Ephemeral, rowID, sp.Host, sp.TileIngress)
	if err != nil {
		return err
	}
	for _, fl := range flips {
		if (!fl.ToPrivate && !w.opens[fl.Host]) || e.Type == environment.Ephemeral {
			return errs.Conflictf("%s would become public; it changed since the plan. Plan again.", fl.Host)
		}
	}
	return nil
}
