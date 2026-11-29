package service

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/disk"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
)

// EnvVolume is one volume the env declares, as its Settings row lists it.
type EnvVolume struct {
	Volume
	SizeBytes int64    // -1 = Docker cannot tell (never deployed, node away)
	MountedBy []string // the tiles whose volumes lines name it
	OwnedBy   string   // the operated tile that owns it; "" = the env's own
}

// EnvVolumes is the env's volumes. Managed: a stack file declares them, so
// the panel only reads.
type EnvVolumes struct {
	Volumes []EnvVolume
	Managed bool
}

// ListEnvVolumes is the env's live volumes (orphans are gone from it).
func (o *Orchestrator) ListEnvVolumes(ctx context.Context, envID string) (EnvVolumes, error) {
	var out EnvVolumes
	e, err := o.envs.Get(ctx, envID)
	if err != nil {
		return out, err
	}
	st, err := o.stacks.Get(ctx, e.StackID)
	if err != nil {
		return out, err
	}
	out.Managed = st.ConfigRepo != ""
	vs, err := o.volumes.List(ctx, VolumeScope{Kind: "env", ID: envID})
	if err != nil {
		return out, err
	}
	ts, err := o.tiles.List(ctx, envID)
	if err != nil {
		return out, err
	}
	owners := map[string]string{}
	for _, t := range ts {
		if t.Kind != tile.Operated {
			continue
		}
		m, err := o.operated.GetByTile(ctx, t.ID)
		if errors.Is(err, errs.ErrNotFound) {
			continue
		}
		if err != nil {
			return out, err
		}
		owners[m.ID] = t.Slug
	}
	vs = slices.DeleteFunc(vs, func(v Volume) bool { return v.OrphanedAt != nil })
	sizes := o.volumes.Sizes(ctx, vs)
	for _, v := range vs {
		ev := EnvVolume{Volume: v, SizeBytes: sizes[v.ID], MountedBy: mountedBy(ts, v.Slug)}
		if v.InstanceID != nil {
			ev.OwnedBy = cmp.Or(owners[*v.InstanceID], "an operated instance")
		}
		out.Volumes = append(out.Volumes, ev)
	}
	slices.SortFunc(out.Volumes, func(a, b EnvVolume) int { return strings.Compare(a.Slug, b.Slug) })
	return out, nil
}

// DeclareEnvVolume adds a volume to the env. An orphan of the same name is
// re-adopted, data and all (adopted says so); a live one is refused, so an
// instance's volume is never taken over.
func (o *Orchestrator) DeclareEnvVolume(ctx context.Context, envID, name string) (v Volume, adopted bool, err error) {
	if err := o.envVolumesWritable(ctx, envID); err != nil {
		return v, false, err
	}
	sc := VolumeScope{Kind: "env", ID: envID}
	name = strings.TrimSpace(name)
	if cur, err := o.volumes.BySlug(ctx, sc, name); err == nil && cur.OrphanedAt == nil {
		return cur, false, errs.Invalidf("volume", "This environment already has a volume named %s.", name)
	} else if err != nil && !errors.Is(err, errs.ErrNotFound) {
		return v, false, err
	}
	return o.volumes.Declare(ctx, sc, name, nil)
}

// EnvVolumeSpec is a new env volume: its name, an optional size cap in MB and
// an optional backup schedule (Cron "" = none).
type EnvVolumeSpec struct {
	Name  string
	CapMB *int64
	Cron  string
	Keep  int
}

// CreateEnvVolume declares a volume (DeclareEnvVolume) and sets its cap and
// backup schedule. The cap and the cron line are checked first, so a refusal
// creates nothing.
func (o *Orchestrator) CreateEnvVolume(ctx context.Context, envID string, sp EnvVolumeSpec) (v Volume, adopted bool, err error) {
	if err := CheckVolumeCap(sp.CapMB); err != nil {
		return v, false, err
	}
	if _, ok := backup.NormCron(sp.Cron); sp.Cron != "" && !ok {
		return v, false, errs.Invalidf("schedule", "%q is not a cron line", sp.Cron)
	}
	if sp.Keep < 0 {
		return v, false, errs.Invalidf("keep", "Keep must not be negative.")
	}
	if v, adopted, err = o.DeclareEnvVolume(ctx, envID, sp.Name); err != nil {
		return v, adopted, err
	}
	if sp.CapMB != nil {
		if err = o.SetVolumeCap(ctx, v.ID, sp.CapMB); err != nil {
			if !disk.Ambiguous(err) { // an unconfirmed cap is saved: the volume stands
				o.undeclare(ctx, v, adopted)
			}
			return v, adopted, err
		}
	}
	if sp.Cron != "" {
		if err = o.setVolumeBackup(ctx, v.ID, sp.Cron, sp.Keep); err != nil {
			o.undeclare(ctx, v, adopted)
		}
	}
	return v, adopted, err
}

// undeclare takes back a volume CreateEnvVolume just declared, whose cap or
// schedule was refused: a new one goes, a re-adopted orphan is orphaned again
// with its data, so a refused create leaves the env as it was.
func (o *Orchestrator) undeclare(ctx context.Context, v Volume, adopted bool) {
	ctx = context.WithoutCancel(ctx)
	if adopted {
		_, _ = o.volumes.Orphan(ctx, v)
		return
	}
	_ = o.deleteVolumeNow(ctx, v, nil, false)
}

// UpdateTileNewVolumes is UpdateTile for a save that also asks for new env
// volumes (the "+ New volume" mount): the edit is checked first, then each
// volume is declared (a live one of that name is fine, an orphan is
// re-adopted), then the tile is saved. A refused save takes back what it
// declared, so a retry meets the same state.
func (o *Orchestrator) UpdateTileNewVolumes(ctx context.Context, id string, names []string, edit func(*Tile) error) (Tile, *Job, error) {
	old, err := o.tiles.Get(ctx, id)
	if err != nil {
		return old, nil, err
	}
	cur := old
	bad := []error{edit(&cur), refuseServerRefs(cur)}
	v := cur
	if err := errors.Join(errors.Join(bad...), tile.Validate(&v)); err != nil {
		return old, nil, err
	}
	type made struct {
		v       Volume
		adopted bool
	}
	var did []made
	undo := func() {
		for _, m := range did {
			o.undeclare(ctx, m.v, m.adopted)
		}
	}
	sc := VolumeScope{Kind: "env", ID: old.EnvironmentID}
	for _, name := range names {
		name = strings.TrimSpace(name)
		if cur, err := o.volumes.BySlug(ctx, sc, name); err == nil && cur.OrphanedAt == nil {
			continue
		}
		dv, adopted, err := o.DeclareEnvVolume(ctx, old.EnvironmentID, name)
		if err != nil {
			undo()
			if inv, ok := errs.IsInvalid(err); ok {
				return old, nil, errs.Invalidf("volumes", "New volume %s: %s", name, inv.Msg)
			}
			return old, nil, err
		}
		did = append(did, made{dv, adopted})
	}
	t, j, err := o.UpdateTile(ctx, id, edit)
	if err != nil {
		undo()
	}
	return t, j, err
}

// MountVolume appends "<volume>:<path>[:ro]" to a tile's volumes, as a
// settings save would (a running tile redeploys). The volume must be a live
// env volume of the tile's env that no operated instance owns; the tile a
// service, image, cron or function.
func (o *Orchestrator) MountVolume(ctx context.Context, volumeID, tileID, path string, ro bool) (Tile, *Job, error) {
	v, err := o.volumes.Get(ctx, volumeID)
	if err != nil {
		return Tile{}, nil, err
	}
	if v.ScopeKind != "env" || v.OrphanedAt != nil || v.InstanceID != nil {
		return Tile{}, nil, errs.Invalidf("tile", "This volume cannot be mounted.")
	}
	if err := o.envVolumesWritable(ctx, v.ScopeID); err != nil {
		return Tile{}, nil, err
	}
	t, err := o.tiles.Get(ctx, tileID)
	if err != nil {
		return t, nil, err
	}
	if t.EnvironmentID != v.ScopeID {
		return t, nil, errs.ErrNotFound
	}
	switch t.Kind {
	case tile.Service, tile.Image, tile.Cron, tile.Function:
	default:
		return t, nil, errs.Invalidf("tile", "This tile cannot mount a volume.")
	}
	path = strings.TrimSpace(path)
	line := v.Slug + ":" + path
	if ro {
		line += ":ro"
	}
	if _, err := tile.ParseMount(line); err != nil {
		return t, nil, errs.Invalidf("path", "%s.", err)
	}
	return o.UpdateTile(ctx, tileID, func(t *Tile) error {
		t.Volumes = strings.Join(append(tile.Lines(t.Volumes), line), "\n")
		return nil
	})
}

// RemoveEnvVolume deletes a volume of the env at once (DeleteVolume): data,
// row and schedules go, its backup archives stay. Refused while a tile mounts
// it or an operated instance owns it. backupFirst makes it a job that backs
// up first; a failed backup deletes nothing.
func (o *Orchestrator) RemoveEnvVolume(ctx context.Context, envID, volumeID string, backupFirst bool) (Job, error) {
	if err := o.envVolumesWritable(ctx, envID); err != nil {
		return Job{}, err
	}
	v, err := o.volumes.Get(ctx, volumeID)
	if err != nil {
		return Job{}, err
	}
	if v.ScopeKind != "env" || v.ScopeID != envID || v.OrphanedAt != nil {
		return Job{}, errs.ErrNotFound
	}
	if by, _, err := o.deleteChecks(ctx, v); err != nil {
		if len(by) > 0 {
			return Job{}, errs.Conflictf("%s is mounted by %s; take it out of their Volumes & mounts first", v.Slug, strings.Join(by, ", "))
		}
		return Job{}, err
	}
	return o.deleteVolume(ctx, v, backupFirst)
}

// envVolumesWritable refuses a config-managed stack: its file declares
// the env's volumes, and a sync would orphan one added here.
func (o *Orchestrator) envVolumesWritable(ctx context.Context, envID string) error {
	st, err := o.envStack(ctx, envID)
	if err != nil {
		return err
	}
	if st.ConfigRepo != "" {
		return errs.Conflictf("stack %s is config-managed; declare volumes in its stack file", st.Slug)
	}
	return nil
}

func (o *Orchestrator) envStack(ctx context.Context, envID string) (Stack, error) {
	e, err := o.envs.Get(ctx, envID)
	if err != nil {
		return Stack{}, err
	}
	return o.stacks.Get(ctx, e.StackID)
}

// checkTileVolumes refuses a volumes line naming a volume the env does not
// declare (or has orphaned), or a share the org does not have: deploy would
// refuse it later, less helpfully. Each refusal carries its line.
func (o *Orchestrator) checkTileVolumes(ctx context.Context, t Tile) error {
	vs, err := o.volumes.List(ctx, VolumeScope{Kind: "env", ID: t.EnvironmentID})
	if err != nil {
		return err
	}
	var shares []Share
	sharesRead := false
	var bad []error
	for i, l := range tile.Lines(t.Volumes) {
		m, err := tile.ParseMount(l)
		switch {
		case err != nil:
		case m.Kind == tile.MountVolume && !slices.ContainsFunc(vs, func(v Volume) bool { return v.Slug == m.Volume && v.OrphanedAt == nil }):
			bad = append(bad, errs.Invalid{Field: "volumes", Line: i + 1, Msg: "This environment does not declare " + m.Volume + ". Declare it in env Settings first."})
		case m.Kind == tile.MountShare:
			if !sharesRead {
				st, err := o.stacks.Get(ctx, t.StackID)
				if err != nil {
					return err
				}
				if shares, err = o.volumes.Shares(ctx, st.OrgID); err != nil {
					return err
				}
				sharesRead = true
			}
			if !slices.ContainsFunc(shares, func(s Share) bool { return s.Slug == m.Share }) {
				bad = append(bad, errs.Invalid{Field: "volumes", Line: i + 1, Msg: "This organization has no share " + m.Share + ". Add it in org Settings first."})
			}
		}
	}
	return errors.Join(bad...)
}

// mountedBy are the slugs of the tiles in ts whose volumes lines name sl.
func mountedBy(ts []Tile, sl string) []string {
	var out []string
	for _, t := range ts {
		for _, l := range tile.Lines(t.Volumes) {
			if s, _, ok := MountedVolume(l); ok && s == sl {
				out = append(out, t.Slug)
				break
			}
		}
	}
	return out
}

// MountableVolumes are the names a tile of the env may mount: its live
// volumes an operated instance does not own.
func (o *Orchestrator) MountableVolumes(ctx context.Context, envID string) ([]string, error) {
	vs, err := o.volumes.List(ctx, VolumeScope{Kind: "env", ID: envID})
	var out []string
	for _, v := range vs {
		if v.OrphanedAt == nil && v.InstanceID == nil {
			out = append(out, v.Slug)
		}
	}
	slices.Sort(out)
	return out, err
}
