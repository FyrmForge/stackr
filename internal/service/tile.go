package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/graph"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/imagewatch"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	mflow "github.com/FyrmForge/stackr/internal/service/internal/flow/operated"
	lbackup "github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connector"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/image"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/params"
	lrun "github.com/FyrmForge/stackr/internal/service/internal/leaf/run"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type Image = store.Image

// ImageState is what image watch knows of a tile's image, with the words for
// it: Status is "unknown", "up to date" or "newer image available"; Newer says
// the last digest seen is not the running one.
type ImageState struct {
	Image
	Status string
	Newer  bool
}

// TileStatus is the box's word for a tile plus its newest job (DECIDE 8).
// A cron or function adds its newest run; a cron its next tick and pause.
type TileStatus struct {
	Word     string      `json:"word"` // running | stopped | partial | … (leaf/tile); a cron or function: its card's word, idle before its first run
	Replicas []Container `json:"replicas"`
	// Generation is a container's id -> "old" or "new" while a deploy of the
	// tile overlaps its old and new containers; Replicas is then oldest first.
	Generation map[string]string `json:"generation,omitempty"`
	LastJob    *Job              `json:"last_job"`
	LastRun    *Run              `json:"last_run,omitempty"`
	NextRun    *time.Time        `json:"next_run,omitempty"` // unpaused cron only
	Paused     bool              `json:"paused"`
	// PausedFor is the volume whose running backup holds the tile paused,
	// since PausedSince; "" = none.
	PausedFor   string     `json:"paused_for,omitempty"`
	PausedSince *time.Time `json:"paused_since,omitempty"`
}

func (o *Orchestrator) Tiles(ctx context.Context, envID string) ([]Tile, error) {
	return o.tiles.List(ctx, envID)
}

func (o *Orchestrator) TileStatus(ctx context.Context, id string) (TileStatus, error) {
	t, err := o.tiles.Get(ctx, id)
	if err != nil {
		return TileStatus{}, err
	}
	if ctx, err = o.withEnvIDNode(ctx, t.EnvironmentID); err != nil {
		return TileStatus{}, err
	}
	s, err := o.tiles.State(ctx, t)
	if errors.Is(err, errs.ErrBusy) {
		// its node is offline: the drawer still opens (Failover lives there)
		s.Word, err = "offline", nil
	}
	if err != nil {
		return TileStatus{}, err
	}
	if t.Kind == tile.Operated {
		if s.Word, err = o.engines.Word(ctx, t, s); err != nil {
			return TileStatus{}, err
		}
	}
	out := TileStatus{Word: s.Word, Replicas: s.Replicas}
	if out.Word == "paused" {
		if vol, since, ok := o.PausedFor(ctx, t); ok {
			out.PausedFor, out.PausedSince = vol, &since
		}
	}
	if t.Kind == tile.Slice {
		// No containers of its own: it is up when its instance is.
		if out.Word, err = o.engines.SliceWord(ctx, t); errors.Is(err, errs.ErrBusy) {
			out.Word = "offline"
		} else if err != nil {
			return out, err
		}
	}
	if j, ok, err := o.jobRows.LastShown(ctx, id); err != nil {
		return out, err
	} else if ok {
		out.LastJob = &j
		cs, tags := graph.Generations(out.Replicas, t.Replicas, j, true)
		if tags != nil {
			out.Replicas, out.Generation = cs, map[string]string{}
			for i, c := range cs {
				if tags[i] != "" {
					out.Generation[c.ID] = tags[i]
				}
			}
		}
	}
	if !tile.RunToCompletion(t.Kind) {
		return out, nil
	}
	if r, ok, err := o.runs.Last(ctx, id); err != nil {
		return out, err
	} else if ok {
		out.LastRun = &r
	}
	// No container to read: its runs' word, as its card has it.
	if out.Word, err = o.graph.TileWord(ctx, t); err != nil {
		return out, err
	}
	if out.Word == "none" {
		out.Word = "idle"
	}
	out.Paused = t.Paused
	if t.Kind == tile.Cron && !t.Paused {
		if n, err := lrun.Next(t.Schedule, time.Now()); err == nil {
			out.NextRun = &n
		}
	}
	return out, nil
}

// CreateTile is the one tile-create path for image and service tiles (B26);
// operated tiles go through CreateOperatedTile. Nothing runs until Deploy.
func (o *Orchestrator) CreateTile(ctx context.Context, t Tile) (Tile, error) {
	if t.Kind == tile.Operated {
		return Tile{}, errs.Invalidf("kind", "Create an operated tile with its engine.")
	}
	if err := refuseServerRefs(t); err != nil {
		return Tile{}, err
	}
	if err := refuseControlChars(t, true, true); err != nil {
		return Tile{}, err
	}
	if err := o.envBranch(ctx, &t); err != nil {
		return Tile{}, err
	}
	if err := o.checkTileVolumes(ctx, t); err != nil {
		return Tile{}, err
	}
	if err := o.checkTileConnector(ctx, t); err != nil {
		return Tile{}, err
	}
	if t.CPULimit > 0 || t.MemLimitMB > 0 {
		n, err := o.nodeOfEnvID(ctx, t.EnvironmentID)
		if err != nil {
			return Tile{}, err
		}
		if err := o.checkLimits(ctx, n, t.CPULimit, t.MemLimitMB, "limits.cpu", "limits.memory_mb"); err != nil {
			return Tile{}, err
		}
	}
	if err := o.checkTileInternet(ctx, Tile{StackID: t.StackID}, t.Internet); err != nil {
		return Tile{}, err
	}
	if t.Internet == settings.InternetNone {
		if err := o.checkClosable(ctx, []Tile{t}); err != nil {
			return Tile{}, err
		}
	}
	e, err := o.envs.Get(ctx, t.EnvironmentID)
	if err != nil {
		return Tile{}, err
	}
	st, err := o.stacks.Get(ctx, e.StackID)
	if err != nil {
		return Tile{}, err
	}
	return o.createTileIn(ctx, st, t)
}

func (o *Orchestrator) createTileIn(ctx context.Context, st store.Stack, t Tile) (out Tile, err error) {
	err = o.jobs.WithUnpaused(ctx, job.ClaimSet(job.Environment(st.OrgID, st.ID, t.EnvironmentID)), func() error {
		if t.Kind == tile.Slice {
			if err := o.sliceFits(ctx, t); err != nil {
				return err
			}
		}
		out, err = o.tiles.Create(ctx, t)
		return err
	})
	return out, err
}

// checkTileConnector refuses a git tile whose host has no connected
// connector in its org: the deploy would fail on it later.
func (o *Orchestrator) checkTileConnector(ctx context.Context, t Tile) error {
	if o.gitEnv != nil || t.GitURL == "" || !tile.Builds(t) {
		return nil
	}
	org, err := o.scopeOrg(ctx, "env", t.EnvironmentID)
	if err != nil {
		return err
	}
	e, err := o.envs.Get(ctx, t.EnvironmentID)
	if err != nil {
		return err
	}
	st, err := o.stacks.Get(ctx, e.StackID)
	if err != nil {
		return err
	}
	og, cs, ok := o.connectorsOf(ctx, org)
	if !ok {
		return nil
	}
	if _, err := connector.ForTile(cs, og, st, t.GitURL); errors.As(err, &connector.NoConnector{}) {
		return errs.Invalidf("git_url", "No connector for this repository. Name one on the stack, or set the organization's.")
	}
	return nil
}

// envBranch: a building tile in an env built from a branch builds from that
// branch, since only a push to the env's branch builds it. An empty branch
// takes the env's; another one is refused.
func (o *Orchestrator) envBranch(ctx context.Context, t *Tile) error {
	if !tile.Builds(*t) {
		return nil
	}
	e, err := o.envs.Get(ctx, t.EnvironmentID)
	if err != nil {
		return err
	}
	if e.FromKind != environment.FromBranch || e.FromBranch == "" {
		return nil
	}
	if t.GitBranch == "" {
		t.GitBranch = e.FromBranch
	}
	if t.GitBranch != e.FromBranch {
		return errs.Invalidf("git_branch", "This environment builds from branch %s, so its tiles build from it too.", e.FromBranch)
	}
	return nil
}

// refuseServerRefs: a server param ref in a tile's env, volumes or command
// is refused at save, as the deploy would refuse it.
func refuseServerRefs(t Tile) error {
	if err := params.RefuseServerRefs(params.InEnv, t.EnvJSON, t.Volumes); err != nil {
		return errs.Invalidf("env", "%s", err.Error())
	}
	if err := params.RefuseServerRefs(params.InCommand, t.Command); err != nil {
		return errs.Invalidf("command", "%s", err.Error())
	}
	if err := params.RefuseServerRefs(params.InAllowList, t.PublishedAllow); err != nil {
		return errs.Invalidf("published_allow", "%s", err.Error())
	}
	if strings.Contains(t.Entrypoint, "${{") {
		return errs.Invalidf("entrypoint", "Entrypoint takes no ${{ }} refs. Put them in Command or env.")
	}
	if _, err := deploy.SplitCommand(t.Entrypoint); err != nil {
		return errs.Invalidf("entrypoint", "%s", err.Error())
	}
	return nil
}

// refuseControlChars: a NUL or other control character in the command or
// entrypoint would blur the host-grant fingerprint, which joins them with a
// NUL. Tab and line breaks stay (a script). Only the fields set in check are
// looked at: an edit never trips over the other one's stored value.
func refuseControlChars(t Tile, command, entrypoint bool) error {
	bad := func(r rune) bool { return (r < 0x20 && r != '\t' && r != '\n' && r != '\r') || r == 0x7f }
	if command && strings.IndexFunc(t.Command, bad) >= 0 {
		return errs.Invalidf("command", "Command takes no control characters.")
	}
	if entrypoint && strings.IndexFunc(t.Entrypoint, bad) >= 0 {
		return errs.Invalidf("entrypoint", "Entrypoint takes no control characters.")
	}
	return nil
}

// UpdateTile reads the row, applies edit, and writes the whole row back, so
// a field the caller did not touch is never blanked (B1, B21). What the
// write earns runs: a proxy push, a redeploy job when the tile runs.
func (o *Orchestrator) UpdateTile(ctx context.Context, id string, edit func(*Tile) error) (Tile, *Job, error) {
	old, err := o.tiles.Get(ctx, id)
	if err != nil {
		return old, nil, err
	}
	// An operated tile's edit runs under its instance's lock, on the row read
	// again under it, and is refused while an extensions change is in flight
	// (V1): the change's own writes cannot be overwritten by a whole row from
	// an earlier read. The lock is never held across a job.
	var inst OperatedInstance
	if old.Kind == tile.Operated {
		if inst, err = o.operated.GetByTile(ctx, id); err != nil && !errors.Is(err, errs.ErrNotFound) {
			return old, nil, err
		}
		if inst.ID != "" {
			mu := o.pgLock(inst.ID)
			mu.Lock()
			defer mu.Unlock()
			if old, err = o.tiles.Get(ctx, id); err != nil {
				return old, nil, err
			}
			if inst, err = o.operated.GetByTile(ctx, id); err != nil {
				return old, nil, err
			}
			if err := o.pgExtBusy(ctx, old, inst); err != nil {
				return old, nil, err
			}
		}
	}
	cur := old
	// every refusal at once: an edit's own (a line that does not parse)
	// and each check here come back with the row's Validate, none written
	bad := []error{edit(&cur), refuseServerRefs(cur)}
	// removing every server port takes the list with it: nothing is left to guard
	if strings.TrimSpace(old.PublishedPorts) != "" && strings.TrimSpace(cur.PublishedPorts) == "" {
		cur.PublishedAllow = ""
	}
	// a list is never cleared to nothing while ports remain: "anyone" is the way to open them
	if strings.TrimSpace(old.PublishedAllow) != "" && strings.TrimSpace(cur.PublishedAllow) == "" && strings.TrimSpace(cur.PublishedPorts) != "" {
		bad = append(bad, errs.Invalidf("published_allow", "Add an address, or write anyone."))
	}
	if cmd, ep := cur.Command != old.Command, cur.Entrypoint != old.Entrypoint; cmd || ep { // a stored value never blocks an unrelated edit
		bad = append(bad, refuseControlChars(cur, cmd, ep))
	}
	if cur.GitBranch != old.GitBranch || cur.Kind != old.Kind || cur.GitURL != old.GitURL {
		bad = append(bad, o.envBranch(ctx, &cur))
	}
	if inst.OperatorRevisionID != nil {
		bad = append(bad, deploy.RefuseOverrides(cur))
	}
	if cur.Kind == tile.Operated && cur.ImageRef != old.ImageRef {
		bad = append(bad, o.engines.CheckImage(ctx, cur))
	}
	if cur.DependsOn != old.DependsOn {
		bad = append(bad, o.checkDeps(ctx, cur))
	}
	if cur.Volumes != old.Volumes {
		bad = append(bad, o.checkTileVolumes(ctx, cur))
	}
	if cur.Internet != old.Internet {
		bad = append(bad, o.checkTileInternet(ctx, old, cur.Internet))
		if cur.Internet == settings.InternetNone {
			bad = append(bad, o.checkClosable(ctx, []Tile{cur}))
		}
	}
	for _, err := range bad {
		if _, ok := errs.IsInvalid(err); err != nil && !ok {
			return old, nil, err
		}
	}
	if err := errors.Join(bad...); err != nil {
		v := cur
		return old, nil, errors.Join(err, tile.Validate(&v))
	}
	// A postgres image change that is not official to official is an
	// extensions change: image only, handed to its path (R7).
	if info, _ := DescribeInstance(inst); info.Extensions && cur.ImageRef != old.ImageRef &&
		(!mflow.PGOfficial(old.ImageRef) || !mflow.PGOfficial(cur.ImageRef)) {
		same := cur
		same.ImageRef = old.ImageRef
		if !reflect.DeepEqual(same, old) {
			return old, nil, errs.Invalidf("image_ref", "Change the image on its own.")
		}
		img := cur.ImageRef
		return o.setPGExtLocked(ctx, old, inst, PGExtIn{Image: &img})
	}
	// only a limit this edit changed: a tile already over the host's size
	// can still be renamed or retargeted
	if cur.CPULimit != old.CPULimit || cur.MemLimitMB != old.MemLimitMB {
		cpu, mem := cur.CPULimit, cur.MemLimitMB
		if cur.CPULimit == old.CPULimit {
			cpu = 0
		}
		if cur.MemLimitMB == old.MemLimitMB {
			mem = 0
		}
		n, err := o.nodeOfEnvID(ctx, cur.EnvironmentID)
		if err != nil {
			return old, nil, err
		}
		if err := o.checkLimits(ctx, n, cpu, mem, "limits.cpu", "limits.memory_mb"); err != nil {
			return old, nil, err
		}
	}
	t, effects, err := o.tiles.Update(ctx, old, cur)
	if err != nil {
		return t, nil, err
	}
	if cur.Internet != old.Internet && cur.Internet == settings.InternetOpen {
		if err := o.grantWidened(ctx, hostgrant.InternetOpen, t); err != nil { // a server admin's open is approved with it
			return t, nil, err
		}
	}
	// Every effect runs: the row is saved, so a failed one must not leave the
	// rest unapplied.
	var j *Job
	var failed []error
	for _, e := range effects {
		var err error
		switch e {
		case tile.Route:
			err = o.sync.Sync(ctx)
		case tile.Redeploy:
			j, err = o.redeployIfRunning(ctx, t)
		case tile.CronReload:
			o.sched.Reload(ctx)
		case tile.Rules:
			o.rerouteVIPsAsync(ctx) // new port sources, no redeploy
		}
		failed = append(failed, err)
	}
	if old.Kind == tile.Cron && t.Kind != tile.Cron {
		o.sched.Reload(ctx) // its entry goes
	}
	return t, j, errors.Join(failed...)
}

// RenameTile moves name and slug, the tile's auto domains, and every slice
// target and allow entry that names it (carrySlug). warn names the
// references a stack file holds.
func (o *Orchestrator) RenameTile(ctx context.Context, id, name string) (Tile, []string, error) {
	t, err := o.tiles.Get(ctx, id)
	if err != nil {
		return t, nil, err
	}
	old := t
	e, err := o.envs.Get(ctx, t.EnvironmentID)
	if err != nil {
		return t, nil, err
	}
	st, err := o.stacks.Get(ctx, t.StackID)
	if err != nil {
		return t, nil, err
	}
	og, err := o.orgs.Get(ctx, st.OrgID)
	if err != nil {
		return t, nil, err
	}
	// an operated tile's slices and allow entries follow its slug
	warn, err := o.renameCarrying(ctx, og.ID, 3, []string{og.Slug, st.Slug, e.Slug}, old.Slug, func(tx store.Tx) (string, error) {
		var err error
		t, err = tile.New(tx.Tiles, o.docker, o.vip).Rename(ctx, old, name)
		return t.Slug, err
	})
	if err != nil {
		return t, nil, err
	}
	if t.Slug != old.Slug { // the new name asks the admin again
		if err := o.dropTileGrant(ctx, old); err != nil {
			return t, warn, err
		}
		// The lines stay when another env's tile of the old slug holds them; the
		// renamed one lost its forward auth approval all the same, so the proxy
		// is told either way.
		ds, err := o.domains.ListByTile(ctx, id)
		if err != nil {
			return t, warn, err
		}
		if slices.ContainsFunc(deploy.DomainWants(ds), func(w deploy.DomainWant) bool { return w.FwdURL != "" }) {
			_ = o.grantTook(ctx) // logged; the next sync repairs a failed push
		}
		o.cancelWaitingTile(ctx, id)
	}
	held, err := o.refreshAutoHosts(ctx, []Tile{t})
	return t, append(warn, held...), err
}

// DeleteTile queues the tile's removal: containers, ingress, slices, row.
// A slice's data is kept or dropped as On remove says now: the job refuses when
// that has changed by the time it runs.
func (o *Orchestrator) DeleteTile(ctx context.Context, id string) (Job, error) {
	return o.DeleteTileAs(ctx, id, "")
}

// DeleteTileAs is DeleteTile for a caller that showed On remove as onRemove (a
// slice drawer's Delete). It is refused when the tile's mode is another now,
// and the queued job refuses the same way if it changes before the job runs.
// "" reads the mode now.
func (o *Orchestrator) DeleteTileAs(ctx context.Context, id, onRemove string) (Job, error) {
	t, err := o.tiles.Get(ctx, id)
	if err != nil {
		return Job{}, err
	}
	e, err := o.envs.Get(ctx, t.EnvironmentID)
	if err != nil {
		return Job{}, err
	}
	mode := cmp.Or(deref(t.OnRemove), tile.Keep)
	if onRemove != "" && onRemove != mode && e.Type != environment.Ephemeral {
		return Job{}, onRemoveMoved(mode)
	}
	// a database still holding slices is refused here, where the drawer
	// shows it; the job would fail on it out of sight
	if m, err := o.operated.GetByTile(ctx, id); err == nil {
		aimed, err := o.slicesAimedAt(ctx, id)
		if err != nil {
			return Job{}, err
		}
		if err := o.operated.Deletable(ctx, m, aimed); err != nil {
			return Job{}, err
		}
	}
	return o.enqueue(ctx, kindDelete, tileJob{TileID: id, OnRemove: mode}, id)
}

// onRemoveMoved refuses a delete whose drawer showed another On remove.
func onRemoveMoved(mode string) error {
	return errs.Conflictf("On remove is %s now. Look again before you delete it.", mode)
}

// slicesAimedAt counts the slice tiles not cut anywhere yet whose target a
// deploy would resolve to tile id now. A target that resolves nowhere
// (a missing env, an unset param) aims at nothing.
func (o *Orchestrator) slicesAimedAt(ctx context.Context, id string) (int, error) {
	ss, err := o.tiles.ListByKind(ctx, tile.Slice)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, s := range ss {
		_, cut, err := o.operated.ProvisionOf(ctx, s.ID)
		if err != nil {
			return 0, err
		}
		if cut {
			continue // counted by the instance's own provisions
		}
		it, err := o.deploy.Target(ctx, s)
		_, conflict := errs.IsConflict(err)
		_, unset := errs.IsUnset(err)
		_, invalid := errs.IsInvalid(err)
		switch {
		case conflict || unset || invalid || errors.Is(err, errs.ErrNotFound):
		case err != nil:
			return 0, err
		case it.ID == id:
			n++
		}
	}
	return n, nil
}

// Deploy queues a (re)deploy on the image the env's release pins (B34); a
// newer deploy of the tile supersedes a queued one. One gate for deploy and
// redeploy (B29).
func (o *Orchestrator) Deploy(ctx context.Context, id string) (Job, error) {
	return o.deployNoted(ctx, id, "")
}

// deployNoted is Deploy with a note the job log opens with.
func (o *Orchestrator) deployNoted(ctx context.Context, id, note string) (Job, error) {
	return o.deployAfter(ctx, id, note, nil)
}

// deployAfter is deployNoted for a deploy queued behind restores: it starts
// only if each of restores ended done (see restoresRefused).
func (o *Orchestrator) deployAfter(ctx context.Context, id, note string, restores []string) (Job, error) {
	if err := o.gateTile(ctx, id, true); err != nil {
		return Job{}, err
	}
	_, cascade := ctx.Value(cascadeKey{}).(bool)
	return o.enqueue(ctx, kindDeploy, tileJob{TileID: id, Note: note, Cascade: cascade, Restores: restores}, id)
}

// RebuildTile queues a build of the commit the env runs, without the build
// cache, as a new image in a new release, then a deploy of it. Only a git
// tile has one.
func (o *Orchestrator) RebuildTile(ctx context.Context, id string) (Job, error) {
	t, err := o.tiles.Get(ctx, id)
	if err != nil {
		return Job{}, err
	}
	e, err := o.envs.Get(ctx, t.EnvironmentID)
	if err != nil {
		return Job{}, err
	}
	if _, _, err := o.deploy.BuiltPin(ctx, t, e); err != nil {
		return Job{}, err
	}
	if err := o.gateTile(ctx, id, true); err != nil {
		return Job{}, err
	}
	return o.enqueue(ctx, kindDeploy, tileJob{TileID: id, Rebuild: true}, id)
}

// Rebuildable: the tile builds from git, so RebuildTile takes it.
func Rebuildable(t Tile) bool { return t.GitURL != "" && !tile.Pulls(t) }

// RestartTile and StartTile: a cron or function has runs, not replicas;
// refused (tilelifecycle.md wording).
func (o *Orchestrator) RestartTile(ctx context.Context, id string) (Job, error) {
	return o.replicaVerb(ctx, id, "restart", kindRestart)
}

func (o *Orchestrator) StartTile(ctx context.Context, id string) (Job, error) {
	return o.replicaVerb(ctx, id, "start", kindStart)
}

func (o *Orchestrator) replicaVerb(ctx context.Context, id, verb string, kind jobs.Kind) (Job, error) {
	t, err := o.tiles.Get(ctx, id)
	if err != nil {
		return Job{}, err
	}
	switch {
	case t.Kind == tile.Slice:
		return Job{}, errs.Invalidf("kind", "a slice has no containers")
	case tile.RunToCompletion(t.Kind):
		return Job{}, errs.Invalidf("kind", "a %s has no long-running container to %s; use run instead", t.Kind, verb)
	}
	if err := o.gateTile(ctx, id, false); err != nil {
		return Job{}, err
	}
	if err := o.runGateTile(ctx, id); err != nil {
		return Job{}, err
	}
	return o.enqueue(ctx, kind, tileJob{TileID: id}, id)
}

// StopTile: a cron parks (paused, no job: the zero Job comes back); a
// function has nothing to stop (StopRun stops a run).
func (o *Orchestrator) StopTile(ctx context.Context, id string) (Job, error) {
	t, err := o.tiles.Get(ctx, id)
	if err != nil {
		return Job{}, err
	}
	switch t.Kind {
	case tile.Cron:
		_, err = o.PauseTile(ctx, id, true)
		return Job{}, err
	case tile.Function:
		return Job{}, errs.Invalidf("kind", "nothing to stop")
	case tile.Slice:
		return Job{}, errs.Invalidf("kind", "a slice has no containers")
	}
	if err := o.gateTile(ctx, id, false); err != nil {
		return Job{}, err
	}
	return o.enqueue(ctx, kindStop, tileJob{TileID: id}, id)
}

// Logs is the tail of one replica's log ("" = a running replica first);
// FollowLogs streams it. A tile with no container answers the tail of its
// last job's log: a replica that failed its start left its output there.
func (o *Orchestrator) Logs(ctx context.Context, tileID, containerID string, tail int) (string, error) {
	ctx, err := o.withTileNode(ctx, tileID)
	if err != nil {
		return "", err
	}
	id, err := o.replica(ctx, tileID, containerID)
	if !errors.Is(err, errNoContainer) {
		if err != nil {
			return "", err
		}
		return o.tiles.Logs(ctx, tileID, id, tail)
	}
	// The newest job that starts containers: a restart refused since then
	// must not hide the crash.
	// ponytail: scans the newest 20; more refused verbs than that since the
	// last deploy reads as never deployed.
	js, err := o.jobRows.History(ctx, []string{tileID}, 20)
	if err != nil {
		return "", err
	}
	i := slices.IndexFunc(js, func(j Job) bool {
		return j.Kind == string(kindDeploy) || j.Kind == string(kindPromote) ||
			j.Kind == string(kindEnvSync)
	})
	if i < 0 {
		return "", errs.Conflictf("the tile has no container and no deploy yet; deploy it first")
	}
	j := js[i]
	var b []byte
	for off := int64(0); ; {
		_, l, err := o.jobRows.Poll(ctx, j.ID, off)
		if err != nil {
			return "", err
		}
		if len(l.Chunk) == 0 {
			break
		}
		b, off = append(b[max(0, len(b)-job.MaxChunk):], l.Chunk...), l.Next
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if tail > 0 && len(lines) > tail {
		lines = lines[len(lines)-tail:]
	}
	head := fmt.Sprintf("no container; the log of its last job (%s %s):\n", j.Kind, j.State)
	return head + strings.Join(lines, "\n") + "\n", nil
}

func (o *Orchestrator) FollowLogs(
	ctx context.Context,
	tileID, containerID string,
	tail int,
) (<-chan string, func(), error) {
	return o.FollowLogsSince(ctx, tileID, containerID, tail, nil)
}

// FollowLogsSince is FollowLogs for a viewer coming back: since is asked for
// the replica that gets followed, and a time it answers is where to read from,
// with the last resumeTail lines from there at most.
func (o *Orchestrator) FollowLogsSince(
	ctx context.Context,
	tileID, containerID string,
	tail int,
	since func(replica string) time.Time,
) (<-chan string, func(), error) {
	ctx, err := o.withTileNode(ctx, tileID)
	if err != nil {
		return nil, nil, err
	}
	id, err := o.replica(ctx, tileID, containerID)
	if errors.Is(err, errNoContainer) {
		return nil, nil, errs.Conflictf("the tile has no container to follow; stkr logs shows its last job's log")
	}
	if err != nil {
		return nil, nil, err
	}
	ctx, tail = logsSince(ctx, id, tail, since)
	return o.tiles.Follow(ctx, tileID, id, tail)
}

// resumeTail bounds a resume: the time comes from the viewer, and one far in
// the past would replay the whole log.
const resumeTail = 5000

func logsSince(ctx context.Context, replica string, tail int, since func(string) time.Time) (context.Context, int) {
	if since != nil {
		if t := since(replica); !t.IsZero() {
			return docker.WithLogsSince(ctx, t), resumeTail
		}
	}
	return ctx, tail
}

var errNoContainer = errors.New("no container")

// replica is id, or for "" the tile's first running replica, else its
// first of any state; errNoContainer when it has none.
func (o *Orchestrator) replica(ctx context.Context, tileID, id string) (string, error) {
	if id != "" {
		return id, nil
	}
	t, err := o.tiles.Get(ctx, tileID)
	if err != nil {
		return "", err
	}
	if ctx, err = o.withEnvIDNode(ctx, t.EnvironmentID); err != nil {
		return "", err
	}
	cs, err := o.tiles.Replicas(ctx, t)
	if err != nil || len(cs) == 0 {
		return "", cmp.Or(err, errNoContainer)
	}
	i := slices.IndexFunc(cs, func(c docker.Container) bool { return c.State == "running" })
	return cs[max(i, 0)].ID, nil
}

// Terminal is an interactive exec in one replica.
func (o *Orchestrator) Terminal(
	ctx context.Context,
	tileID, containerID string,
	cmd []string,
	stdin io.Reader,
) (io.Reader, func() error, error) {
	ctx, err := o.withTileNode(ctx, tileID)
	if err != nil {
		return nil, nil, err
	}
	return o.tiles.Terminal(ctx, tileID, containerID, cmd, stdin)
}

// shellArgv is the default shell: bash when the image has it, else sh.
var shellArgv = []string{"sh", "-c", "command -v bash >/dev/null && exec bash || exec sh"}

// Shell opens an interactive TTY in a replica (containerID "" = a running
// one; shell "" = bash, else sh). Everything that can fail does so here, so
// the caller can still answer with a status. The returned finish closes the
// stream, logs the session and why it ended, and gives the shell's exit code.
// It may be called twice: the first call wins.
func (o *Orchestrator) Shell(ctx context.Context, user, tileID, containerID, shell string) (
	conn io.ReadWriteCloser, resize func(cols, rows uint) error, finish func(reason string) int, err error,
) {
	ctx, err = o.withTileNode(ctx, tileID)
	if err != nil {
		return nil, nil, nil, err
	}
	id, err := o.replica(ctx, tileID, containerID)
	if errors.Is(err, errNoContainer) {
		return nil, nil, nil, errs.Conflictf("the tile has no container to open a terminal in")
	}
	if err != nil {
		return nil, nil, nil, err
	}
	cmd := shellArgv
	if shell != "" {
		cmd = []string{shell}
	}
	conn, resize, exit, err := o.tiles.TTY(ctx, tileID, id, cmd)
	if err != nil {
		return nil, nil, nil, err
	}
	start := time.Now()
	slog.Info("terminal opened", "user", user, "tile", tileID, "container", id, "shell", cmd[len(cmd)-1])
	var (
		once sync.Once
		code int
	)
	return conn, resize, func(reason string) int {
		once.Do(func() {
			_ = conn.Close()
			n, err := exit()
			if err != nil {
				n = 1
			}
			code = n
			slog.Info("terminal closed", "user", user, "tile", tileID, "container", id,
				"duration", time.Since(start).Round(time.Second), "exit", code, "reason", reason)
		})
		return code
	}, nil
}

// ExitCode is the command's non-zero exit when a Terminal wait reports one.
func ExitCode(err error) (int, bool) {
	e, ok := docker.IsExit(err)
	return e.Code, ok
}

// CheckImages queues an image-watch check of one stack or tile ("" = all).
func (o *Orchestrator) CheckImages(ctx context.Context, stackID, tileID string) (Job, error) {
	return o.enqueue(ctx, kindImageWatch, imagewatch.Scope{StackID: stackID, TileID: tileID},
		"imagewatch", "imagewatch:"+stackID+"/"+tileID)
}

// Images is every image row with its watch cache.
func (o *Orchestrator) Images(ctx context.Context) ([]Image, error) { return o.images.List(ctx) }

// redeployIfRunning queues a deploy for a tile with replicas, or one a
// failed deploy left with none (reachedByRedeploy); nil job = not running.
func (o *Orchestrator) redeployIfRunning(ctx context.Context, t Tile) (*Job, error) {
	if ok, err := o.reachedByRedeploy(ctx, t); err != nil || !ok {
		return nil, err
	}
	j, err := o.Deploy(ctx, t.ID)
	return &j, err
}

// Redeploy names one tile a change queued a deploy for.
type Redeploy struct {
	Stack string `json:"stack"`
	Env   string `json:"env"`
	Tile  string `json:"tile"`
	Job   string `json:"job"`
}

// Path is stack/env/tile, unambiguous across stacks.
func (r Redeploy) Path() string { return r.Stack + "/" + r.Env + "/" + r.Tile }

// cascadeKey marks a ctx whose deploys are side effects of another change.
type cascadeKey struct{}

// redeployRunning: a param or settings change reaches every running tile
// it may touch, on the image its env's release pins (B34).
func (o *Orchestrator) redeployRunning(ctx context.Context, ts []Tile) error {
	_, err := o.redeploy(ctx, ts)
	return err
}

// redeploy is redeployRunning that names what it queued.
func (o *Orchestrator) redeploy(ctx context.Context, ts []Tile) ([]Redeploy, error) {
	return o.redeployVia(ctx, ts, o.redeployIfRunning)
}

// redeployVia is redeploy with its own pick of what to queue per tile (nil job = none).
func (o *Orchestrator) redeployVia(ctx context.Context, ts []Tile, queue func(context.Context, Tile) (*Job, error)) ([]Redeploy, error) {
	ctx = context.WithValue(ctx, cascadeKey{}, true)
	out := []Redeploy{}
	for _, t := range ts {
		j, err := queue(ctx, t)
		if err != nil {
			return out, err
		}
		if j == nil {
			continue
		}
		e, err := o.envs.Get(ctx, t.EnvironmentID)
		if err != nil {
			return out, err
		}
		st, err := o.stacks.Get(ctx, t.StackID)
		if err != nil {
			return out, err
		}
		out = append(out, Redeploy{Stack: st.Slug, Env: e.Slug, Tile: t.Slug, Job: j.ID})
		noteRedeploy(ctx, out[len(out)-1])
	}
	return out, nil
}

// TileImage is what image watch knows of the tile's image ref; zero when it
// was never built, pulled or checked.
func (o *Orchestrator) TileImage(ctx context.Context, tileID string) (ImageState, error) {
	i, err := o.tileImage(ctx, tileID)
	return ImageState{Image: i, Status: image.Status(i), Newer: i.Newer()}, err
}

func (o *Orchestrator) tileImage(ctx context.Context, tileID string) (Image, error) {
	t, err := o.tiles.Get(ctx, tileID)
	if err != nil || t.ImageRef == "" {
		return Image{}, err
	}
	i, err := o.images.GetByRef(ctx, t.ImageRef)
	if errors.Is(err, errs.ErrNotFound) {
		i, err = Image{Ref: t.ImageRef}, nil
	}
	if err != nil || !tile.Pulls(t) {
		return i, err
	}
	e, err := o.envs.Get(ctx, t.EnvironmentID)
	if err != nil {
		return i, err
	}
	i.Digest, err = o.releases.Digest(ctx, e.ReleaseID, t.Slug) // what runs is the pin
	return i, err
}

// checkDeps refuses a depends_on line naming no tile of the env: the deploy
// would wait on nothing. A line that does not parse is Validate's to say.
func (o *Orchestrator) checkDeps(ctx context.Context, t Tile) error {
	ts, err := o.tiles.List(ctx, t.EnvironmentID)
	if err != nil {
		return err
	}
	for _, l := range tile.Lines(t.DependsOn) {
		name, _, err := tile.ParseDep(l)
		if err == nil && !slices.ContainsFunc(ts, func(x Tile) bool { return x.Slug == name && x.ID != t.ID }) {
			return errs.Invalidf("depends_on", "No other tile in this environment is called %s.", name)
		}
	}
	return nil
}

// TileExposed is the EXPOSE ports of the tile's running image ("9200/tcp");
// nil = none known. The Container port field offers them.
func (o *Orchestrator) TileExposed(ctx context.Context, t store.Tile) []string {
	return o.tiles.Exposed(ctx, t)
}

// PausedFor is the volume of t whose running backup holds t paused, and
// when that backup started. ok=false: no backup of its volumes runs.
// ponytail: reads every running job per call; fine while few run at once.
func (o *Orchestrator) PausedFor(ctx context.Context, t store.Tile) (volume string, since time.Time, ok bool) {
	js, err := o.jobRows.List(ctx, job.Running)
	if err != nil {
		return "", time.Time{}, false
	}
	mounted := map[string]bool{}
	for l := range strings.SplitSeq(t.Volumes, "\n") {
		if m, err := tile.ParseMount(strings.TrimSpace(l)); err == nil && m.Kind == tile.MountVolume {
			mounted[m.Volume] = true
		}
	}
	for _, j := range js {
		var p backupJob
		if j.Kind != string(kindBackup) || json.Unmarshal([]byte(j.Payload), &p) != nil {
			continue
		}
		// only a pause backup pauses; a scheduled run's mode is its schedule's
		mode := p.Mode
		if p.ScheduleID != "" {
			if sc, err := o.backups.GetSchedule(ctx, p.ScheduleID); err == nil {
				mode = sc.Mode
			}
		}
		if mode == lbackup.Live || mode == lbackup.Stop {
			continue
		}
		v, err := o.volumes.Get(ctx, p.VolumeID)
		if err != nil || !mounted[v.Slug] || v.ScopeID != t.EnvironmentID {
			continue
		}
		since = j.CreatedAt
		if j.StartedAt != nil {
			since = *j.StartedAt
		}
		return v.Slug, since, true
	}
	return "", time.Time{}, false
}
