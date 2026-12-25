package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/planfile"
	"github.com/FyrmForge/stackr/internal/service/internal/startguard"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func (o *Orchestrator) backupMovePlan(ctx context.Context, by *Principal, in BackupEnvMoveReview) (plannedBackupMove, error) {
	if by == nil || by.User.ID == "" {
		return plannedBackupMove{}, errs.ErrRefused
	}
	env, err := o.store.Environments.Get(ctx, in.EnvID)
	if err != nil {
		return plannedBackupMove{}, err
	}
	stack, err := o.store.Stacks.Get(ctx, env.StackID)
	if err != nil {
		return plannedBackupMove{}, err
	}
	placement, err := o.offers(ctx, by, stack.OrgID, in.Placement)
	if err != nil {
		return plannedBackupMove{}, err
	}
	return o.planBackupMoveTo(ctx, env, stack, placement, in, "")
}

// mapping is the original placement node for a repoint. The target comes
// from the reviewed request, while the shared placement still points back.
func (o *Orchestrator) planBackupMoveTo(ctx context.Context, env store.Environment, stack store.Stack, placement store.Placement, in BackupEnvMoveReview, mapping string) (plannedBackupMove, error) {
	if env.NodeID == "" || placement.NodeID == "" || env.NodeID == placement.NodeID {
		return plannedBackupMove{}, errs.Invalidf("placement", "Choose a placement on a different available node.")
	}
	if err := o.nodeUp(ctx, env.NodeID); err != nil {
		return plannedBackupMove{}, errs.Conflictf("The source must be available for a planned backup move.")
	}
	checks, err := o.pmChecks(ctx, []string{env.ID}, env.NodeID, placement.NodeID, Needs{},
		pmPlacementNames(env.NodeID, "Source", placement.NodeID, placement.Name), in.sizes)
	if err != nil {
		return plannedBackupMove{}, err
	}
	// Transfer data travels through the backup destination. Both nodes are
	// reached independently by the storage inventory checks.
	checks = slices.DeleteFunc(checks, func(c planfile.Check) bool { return c.Name == "mesh link" })
	if !pmOK(checks) {
		return plannedBackupMove{}, errs.Conflictf("The checks failed: %s", pmFailedChecks(checks))
	}
	for _, id := range []string{env.NodeID, placement.NodeID} {
		if err := o.erroringDiskGate(ctx, id); err != nil {
			return plannedBackupMove{}, err
		}
	}
	tiles, volumes, err := o.moveBackupInventory(ctx, env.ID)
	if err != nil {
		return plannedBackupMove{}, err
	}
	source, err := o.moveSourceInventory(ctx, env.NodeID)
	if err != nil {
		return plannedBackupMove{}, err
	}
	dest, err := o.preflightMoveStorage(ctx, env.ID, env.NodeID, placement.NodeID, in.DestinationID, tiles, volumes, source)
	if err != nil {
		return plannedBackupMove{}, err
	}
	plan := plannedBackupMove{EnvID: env.ID, OrgID: stack.OrgID, StackID: stack.ID, From: env.NodeID,
		FromPlacement: env.PlacementID, To: placement.NodeID, Placement: placement.ID,
		FromName: o.backupPlacementName(ctx, env.PlacementID), ToName: placement.Name,
		PlacementFrom: mapping, StableRevision: true, ScopePin: in.scopePin, ExplicitPin: in.Pin,
		Destination: dest, Release: env.ReleaseID, Volumes: volumes, KeepDNS: in.KeepDNS, Images: map[string]string{},
		SourceStorage: map[string]string{}}
	plan.DestinationRevision, err = o.moveDestinationRevision(ctx, plan)
	if err != nil {
		return plannedBackupMove{}, err
	}
	slices.SortFunc(tiles, func(a, b store.Tile) int { return strings.Compare(a.ID, b.ID) })
	for _, t := range tiles {
		if t.HostNetwork || t.Privileged || t.PublishedPorts != "" || t.Devices != "" || t.SharedNet != "" {
			return plannedBackupMove{}, errs.Refusedf("Tile %s has host access or shared networking this move cannot verify.", t.Slug)
		}
		ref, pinned, err := o.deploy.Current(ctx, t, env)
		if err != nil || !pinned || ref == "" {
			return plannedBackupMove{}, errs.Refusedf("Tile %s needs a pinned release image before it can move.", t.Slug)
		}
		plan.Tiles = append(plan.Tiles, t.ID)
		plan.Images[t.ID] = ref
	}
	for _, c := range source.Containers {
		if slices.Contains(plan.Tiles, c.Labels[tile.LabelTile]) {
			plan.SourceContainers = append(plan.SourceContainers, c.ID)
		}
	}
	slices.Sort(plan.SourceContainers)
	for _, t := range tiles {
		if tile.RunToCompletion(t.Kind) {
			continue
		}
		running, stopped := false, false
		for _, c := range source.Containers {
			if c.Labels[tile.LabelTile] != t.ID || c.Labels[tile.LabelRole] != "replica" {
				continue
			}
			running = running || c.State == "running" || c.State == "restarting" || c.State == "paused"
			stopped = stopped || moveContainerStopped(c)
		}
		if running {
			plan.Running = append(plan.Running, t.ID)
		} else if stopped {
			plan.StoppedReplicas = append(plan.StoppedReplicas, t.ID)
		}
	}
	for _, volume := range volumes {
		i := slices.IndexFunc(source.Volumes, func(v docker.VolumeInfo) bool {
			return v.Name == volume.Name && v.Labels["stackr.volume"] == volume.ID
		})
		if i < 0 {
			return plannedBackupMove{}, errs.Refusedf("Cannot verify the source copy of volume %s.", volume.Slug)
		}
		plan.SourceStorage[volume.ID] = sourceVolumeIdentity(source.Volumes[i])
	}
	target, err := o.docker.List(docker.WithNode(ctx, placement.NodeID), nil)
	if err != nil {
		return plannedBackupMove{}, err
	}
	if slices.ContainsFunc(target, func(c docker.Container) bool { return slices.Contains(plan.Tiles, c.Labels[tile.LabelTile]) }) {
		return plannedBackupMove{}, errs.Conflictf("The destination already has containers for this environment.")
	}
	plan.DNS, err = o.envMoveDNSWith(ctx, env.ID, placement.NodeID, placement.ID, mapping != "")
	if err != nil {
		return plannedBackupMove{}, err
	}
	plan.Revision, err = o.backupMoveConfigRevision(ctx, nil, plan, "", "")
	return plan, err
}

func (o *Orchestrator) moveDestinationRevision(ctx context.Context, p plannedBackupMove) (string, error) {
	if p.Destination == "" {
		return "", nil
	}
	dest, err := o.backups.For(ctx, p.OrgID, p.Destination)
	if err != nil {
		return "", err
	}
	return o.backupDestinationFingerprint(dest), nil
}

func (o *Orchestrator) backupDestinationFingerprint(dest store.BackupDest) string {
	mac := hmac.New(sha256.New, []byte(o.cfg.SecretsKey))
	_ = json.NewEncoder(mac).Encode([]any{"move-destination-1", dest, dest.AccessKey, dest.SecretKey, dest.ArchiveKey})
	return hex.EncodeToString(mac.Sum(nil))
}

func (o *Orchestrator) backupMoveConfigRevision(ctx context.Context, tx *store.Tx, p plannedBackupMove, actor, key string) (string, error) {
	if p.StableRevision {
		actor, key = "", ""
	}
	payload, err := json.Marshal(queuedJobTarget{EnvID: p.EnvID, ScopePinMove: p.ScopePin})
	if err != nil {
		return "", err
	}
	locks := make([]string, 0, len(p.Volumes))
	for _, v := range p.Volumes {
		locks = append(locks, "volume:"+v.ID)
	}
	return o.jobDispatchRevision(ctx, tx, store.Job{ID: p.EnvID, Kind: string(kindMoveEnv), LockSet: locks,
		Payload: string(payload), ActorID: actor, ActorKeyID: key, ReleaseID: p.Release})
}

func verifyBackupMovePlacement(ctx context.Context, tables store.Tables, p plannedBackupMove) error {
	e, err := tables.Environments.Get(ctx, p.EnvID)
	if err != nil {
		return err
	}
	if e.NodeID != p.From || e.PlacementID != p.FromPlacement {
		return errs.Conflictf("The source changed. Review the move again.")
	}
	return verifyBackupMoveMapping(ctx, tables, p)
}

func verifyBackupMoveMapping(ctx context.Context, tables store.Tables, p plannedBackupMove) error {
	placement, err := tables.Placements.Get(ctx, p.Placement)
	if err != nil {
		return err
	}
	if p.ParentID == "" {
		if p.PlacementFrom == "" && placement.NodeID == p.To {
			return nil
		}
	} else {
		pm, err := tables.PlacementMoves.Get(ctx, p.ParentID)
		if err != nil {
			return err
		}
		if pm.State == pmRunning && pm.PinScope != "" && p.ScopePin && placement.NodeID == p.To {
			return nil
		}
		if pm.State == pmRunning && pm.PinScope == "" && pm.PlacementID == p.Placement && p.FromPlacement == p.Placement &&
			pm.FromNode == p.PlacementFrom && placement.NodeID == pm.FromNode && pm.ToNode == p.To {
			var r repointReview
			if err := json.Unmarshal([]byte(pm.Review), &r); err != nil {
				return err
			}
			return verifyRepointInventory(ctx, tables, pm, r)
		}
	}
	return errs.Conflictf("The reviewed placement changed. Review the move again.")
}

func (o *Orchestrator) runBackupMoveStep(ctx context.Context, r *jobs.Run, m EnvMove) error {
	j := r.Job
	if j.Lane != job.System || j.OperationID != m.ID {
		return jobs.ErrPauseChanged
	}
	_, state, err := loadBackupMove(ctx, o.store.Moves, m.ID)
	if err != nil {
		return err
	}
	err = o.mutateBackupMove(ctx, m.ID, j.ID, func(_ context.Context, _ store.Tx, row *EnvMove, current *backupMoveOperation) error {
		if current.State != moveStepQueued {
			return jobs.ErrPauseChanged
		}
		current.State = moveStepRunning
		switch current.Step {
		case backupMoveStop:
			row.Phase = move.Stopping
		case backupMoveArchive:
			row.Phase = move.Copying
		case backupMoveRestore:
			row.Phase = move.Final
		case backupMoveStart:
			row.Phase = move.Starting
		case backupMovePromote:
			row.Phase = move.Starting
		case backupMoveClean:
			row.Phase = move.Cleaning
		default:
			return jobs.ErrPauseChanged
		}
		return nil
	})
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(r.Log, "%s\n", state.Step)
	err = o.executeBackupMoveStep(ctx, m, &state, r)
	if ctx.Err() != nil {
		err = errors.Join(err, ctx.Err())
	}
	// A system move cannot park for a parameter or approval and then rerun
	// the attempt. Its durable pause reserves recovery for an operator.
	if _, waits := errs.IsUnset(err); waits {
		err = errs.Refusedf("%s", err)
	} else if _, waits := errs.IsNeedsApproval(err); waits {
		err = errs.Refusedf("%s", err)
	}
	record, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	writeErr := o.mutateBackupMove(record, m.ID, j.ID, func(_ context.Context, _ store.Tx, row *EnvMove, current *backupMoveOperation) error {
		if current.State != moveStepRunning {
			return jobs.ErrPauseChanged
		}
		current.SourceContainers = state.SourceContainers
		current.Backups, current.Restored, current.Removed = state.Backups, state.Restored, state.Removed
		current.RestoreStorage = state.RestoreStorage
		if err != nil {
			row.Error = oneLine(err.Error())
			current.State = moveNeedsAttention
			markUnknownMoveCleanup(current.Cleanup)
		} else {
			current.State = moveStepSucceeded
			if current.Step == backupMoveStart || current.Step == backupMovePromote || current.Recovery == BackupMoveKeepTarget {
				current.TargetVerified = j.ID
			}
		}
		return nil
	})
	return errors.Join(err, writeErr)
}

func (o *Orchestrator) executeBackupMoveStep(ctx context.Context, m EnvMove, state *backupMoveOperation, r *jobs.Run) error {
	p := state.Plan
	if err := verifyBackupMoveMapping(ctx, o.store.Tables, p); err != nil {
		return err
	}
	if p.ParentID != "" && state.Recovery == "" && state.Step != backupMoveStop {
		by, err := o.movePromotePrincipal(ctx, *state)
		if err != nil {
			return err
		}
		if p.ScopePin {
			if ok, err := o.mayPlace(ctx, by, p.EnvID); err != nil || !ok {
				return errors.Join(err, errs.ErrRefused)
			}
		} else if authz.Can(by.Access, "node.manage", authz.Resource{}) != nil {
			return errs.ErrRefused
		}
	}
	if p.ScopePin {
		e, err := o.store.Environments.Get(ctx, p.EnvID)
		if err != nil {
			return err
		}
		placement, err := o.resolveWith(ctx, envLikeOf(e), nil)
		if err != nil || placement.ID != p.Placement {
			return errors.Join(err, errs.Conflictf("The environment no longer inherits the approved pin. Review a fresh plan."))
		}
	}
	out := r.Log
	if state.Recovery == BackupMoveRepair {
		return o.runBackupMoveRepair(ctx, r, m, state)
	}
	if state.Recovery == BackupMoveKeepTarget {
		return o.verifyBackupMoveKeepTarget(ctx, m, state)
	}
	if state.Step == backupMoveStop && state.Recovery == "" {
		return o.stopBackupMoveSource(ctx, m, state)
	}
	if state.Step == backupMoveArchive || state.Step == backupMoveRestore {
		revision, err := o.backupMoveConfigRevision(ctx, nil, p, state.ActorID, state.KeyID)
		if err != nil || revision != p.Revision {
			return errors.Join(err, errs.Conflictf("The approved configuration changed. Review a fresh plan."))
		}
	}
	destRevision, err := o.moveDestinationRevision(ctx, p)
	if err != nil {
		return err
	}
	if destRevision != p.DestinationRevision {
		return errs.Conflictf("The reviewed backup destination changed.")
	}
	tiles, volumes, err := o.moveSourceApprovalInventory(ctx, state)
	if err != nil {
		return err
	}
	if !slices.EqualFunc(p.Volumes, volumes, func(a, b store.Volume) bool {
		return a.ID == b.ID && a.Name == b.Name && a.ScopeID == b.ScopeID
	}) {
		return errs.Conflictf("The environment's source volume inventory changed.")
	}
	source, err := o.moveSourceInventory(ctx, p.From)
	if err != nil {
		return err
	}
	if err := move.CheckSourceStopped(tiles, volumes, source); err != nil {
		return err
	}
	for _, v := range volumes {
		i := slices.IndexFunc(source.Volumes, func(info docker.VolumeInfo) bool { return info.Name == v.Name })
		if i < 0 || p.SourceStorage[v.ID] != sourceVolumeIdentity(source.Volumes[i]) {
			return errs.Conflictf("The original copy of volume %s changed.", v.Slug)
		}
	}
	if state.Recovery == BackupMoveResume {
		if err := o.verifyBackupMoveResume(ctx, m, state, source); err != nil || state.Step == backupMoveStop {
			return err
		}
	}
	switch state.Step {
	case backupMoveArchive:
		if err := verifyBackupMovePlacement(ctx, o.store.Tables, p); err != nil {
			return err
		}
		if runID := state.Backups[state.VolumeID]; runID != "" {
			return o.verifyMoveBackup(ctx, m.ID, state.VolumeID, runID, p.Destination)
		}
		run, err := o.backupMoveVolume(ctx, m.ID, p.EnvID, p.From, state.VolumeID, p.Destination, out)
		if err == nil {
			state.Backups[state.VolumeID] = run.ID
		}
		return err
	case backupMoveRestore:
		if err := verifyBackupMovePlacement(ctx, o.store.Tables, p); err != nil {
			return err
		}
		if err := move.CheckBackupSet(volumes, state.Backups); err != nil {
			return err
		}
		if state.Restored[state.VolumeID] {
			return nil // recovery verified the recorded archive and destination
		}
		i := slices.IndexFunc(volumes, func(v store.Volume) bool { return v.ID == state.VolumeID })
		if i < 0 {
			return jobs.ErrPauseChanged
		}
		v := volumes[i]
		beforeWrite := func(ctx context.Context) error {
			return o.mutateBackupMove(ctx, m.ID, state.JobID, func(_ context.Context, _ store.Tx, _ *EnvMove, row *backupMoveOperation) error {
				if row.State != moveStepRunning || !row.RestoreReady {
					return jobs.ErrPauseChanged
				}
				row.RestoreReady = false
				return nil
			})
		}
		if err := o.restoreMoveVolume(ctx, m.ID, p.EnvID, p.To, state.VolumeID, state.Backups[state.VolumeID], p.Destination, out, beforeWrite); err != nil {
			return err
		}
		info, err := o.docker.InspectVolume(docker.WithNode(ctx, p.To), v.Name)
		if err != nil || !moveRestoredVolumeMatches(m.ID, v, info) || len(info.UsedBy)+len(info.HeldBy) != 0 {
			return errs.Conflictf("The restored target volume %s could not be verified.", v.Slug)
		}
		if state.RestoreStorage == nil {
			state.RestoreStorage = make(map[string]string)
		}
		state.Restored[v.ID], state.RestoreStorage[v.ID] = true, sourceVolumeIdentity(info)
		return nil
	case backupMoveStart:
		return o.startBackupMoveTarget(ctx, m, state, tiles, out)
	case backupMovePromote:
		return o.runBackupMovePromotion(ctx, r, m, state)
	case backupMoveClean:
		return o.cleanBackupMoveSource(ctx, m, state, source, out)
	default:
		return jobs.ErrPauseChanged
	}
}

func sourceVolumeIdentity(v docker.VolumeInfo) string {
	return v.Created + "\n" + v.Driver + "\n" + v.Mountpoint
}

func (o *Orchestrator) stopBackupMoveSource(ctx context.Context, m EnvMove, state *backupMoveOperation) error {
	p := state.Plan
	if err := verifyBackupMovePlacement(ctx, o.store.Tables, p); err != nil {
		return err
	}
	placement, err := o.store.Placements.Get(ctx, p.Placement)
	if err != nil {
		return err
	}
	by, err := o.movePromotePrincipal(ctx, *state)
	if err != nil {
		return err
	}
	in := BackupEnvMoveReview{EnvID: p.EnvID, Placement: placement.Name, DestinationID: p.Destination, KeepDNS: p.KeepDNS, Pin: p.ExplicitPin, scopePin: p.ScopePin}
	var live plannedBackupMove
	if p.ParentID != "" && !p.ScopePin {
		if authz.Can(by.Access, "node.manage", authz.Resource{}) != nil {
			return errs.ErrRefused
		}
		live, err = o.planRepointEnv(ctx, placement, p.To, p.EnvID, nil)
		live.ParentID = p.ParentID
	} else {
		// The dispatch revision also binds the accepted actor's authority.
		if ok, err := o.mayPlace(ctx, by, p.EnvID); err != nil || !ok {
			return errors.Join(err, errs.ErrRefused)
		}
		live, err = o.backupMovePlan(ctx, by, in)
		live.ParentID = p.ParentID
	}
	if err == nil && !p.StableRevision {
		// A job queued before this revision format used an actor-bound
		// configuration digest and did not record container identities.
		live.StableRevision, live.SourceContainers = false, nil
		live.Revision, err = o.backupMoveConfigRevision(ctx, nil, live, state.ActorID, state.KeyID)
	}
	if err != nil {
		return err
	}
	if o.backupMoveRevision(p, state.ActorID, state.KeyID) != o.backupMoveRevision(live, state.ActorID, state.KeyID) {
		return errs.Conflictf("The environment move plan changed while waiting. Review it again.")
	}
	if err := o.verifyMovePromoteAtSource(ctx, *state); err != nil {
		return err
	}
	if len(p.Volumes) != 0 {
		for _, nodeID := range []string{p.From, p.To} {
			if err := o.docker.EnsureTool(docker.WithNode(ctx, nodeID)); err != nil {
				return errs.Refusedf("A move node could not prepare the backup and restore helper.")
			}
		}
	}
	source, err := o.moveSourceInventory(ctx, p.From)
	if err != nil {
		return err
	}
	for _, c := range source.Containers {
		if slices.Contains(p.Tiles, c.Labels[tile.LabelTile]) {
			state.SourceContainers = append(state.SourceContainers, c.ID)
			if c.ImageID != "" {
				state.SourceImages = append(state.SourceImages, c.ImageID)
			}
		}
	}
	slices.Sort(state.SourceContainers)
	if p.StableRevision && !slices.Equal(p.SourceContainers, state.SourceContainers) {
		return errs.Conflictf("The source containers changed before stopping the source. Review the move again.")
	}
	slices.Sort(state.SourceImages)
	state.SourceImages = slices.Compact(state.SourceImages)
	if err := o.mutateBackupMove(ctx, m.ID, state.JobID, func(ctx context.Context, tx store.Tx, _ *EnvMove, current *backupMoveOperation) error {
		if err := verifyBackupMovePlacement(ctx, tx.Tables, p); err != nil {
			return err
		}
		revision, err := o.backupMoveConfigRevision(ctx, &tx, p, state.ActorID, state.KeyID)
		if err != nil || revision != p.Revision {
			return errors.Join(err, errs.Conflictf("The reviewed configuration changed before stopping the source."))
		}
		if err := o.checkMovePromoteRevision(ctx, &tx, *current, false); err != nil {
			return err
		}
		if p.Destination != "" {
			dest, err := tx.BackupDests.Get(ctx, p.Destination)
			if err != nil || p.DestinationRevision != o.backupDestinationFingerprint(dest) {
				return errors.Join(err, errs.Conflictf("The reviewed backup destination changed."))
			}
		}
		current.SourceTouched, current.SourceContainers = true, state.SourceContainers
		current.SourceImages = state.SourceImages
		return nil
	}); err != nil {
		return err
	}
	nctx := docker.WithNode(ctx, p.From)
	for _, c := range source.Containers {
		if !slices.Contains(state.SourceContainers, c.ID) {
			continue
		}
		if err := o.docker.UpdateRestart(nctx, c.ID, "no"); err != nil {
			return fmt.Errorf("disable restart for %s: %w", c.Name, err)
		}
		switch c.State {
		case "created", "exited", "dead":
		default:
			if err := o.docker.Stop(nctx, c.ID); err != nil {
				return fmt.Errorf("stop %s: %w", c.Name, err)
			}
		}
	}
	tiles, volumes, err := o.moveBackupInventory(ctx, p.EnvID)
	if err != nil {
		return err
	}
	stopped, err := o.moveSourceInventory(ctx, p.From)
	if err != nil {
		return err
	}
	return move.CheckSourceStopped(tiles, volumes, stopped)
}

func (o *Orchestrator) startBackupMoveTarget(ctx context.Context, m EnvMove, state *backupMoveOperation, tiles []store.Tile, out io.Writer) error {
	p := state.Plan
	if err := move.CheckBackupSet(p.Volumes, state.Backups); err != nil {
		return err
	}
	targetStorage := make(map[string]string, len(p.Volumes))
	for _, v := range p.Volumes {
		if !state.Restored[v.ID] {
			return errs.Refusedf("Volume %s has no verified restore.", v.Slug)
		}
		if err := o.verifyMoveBackup(ctx, m.ID, v.ID, state.Backups[v.ID], p.Destination); err != nil {
			return err
		}
		info, err := o.docker.InspectVolume(docker.WithNode(ctx, p.To), v.Name)
		if err != nil || !moveRestoredVolumeMatches(m.ID, v, info) ||
			(state.RestoreStorage[v.ID] != "" && state.RestoreStorage[v.ID] != sourceVolumeIdentity(info)) ||
			len(info.UsedBy)+len(info.HeldBy) != 0 {
			return errs.Refusedf("The restored target volume %s could not be verified.", v.Slug)
		}
		targetStorage[v.ID] = sourceVolumeIdentity(info)
	}
	target, err := o.docker.List(docker.WithNode(ctx, p.To), nil)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(target, func(c docker.Container) bool { return slices.Contains(p.Tiles, c.Labels[tile.LabelTile]) }) {
		return errs.Conflictf("The destination already has containers for this environment.")
	}
	if err := o.mutateBackupMove(ctx, m.ID, state.JobID, func(_ context.Context, _ store.Tx, _ *EnvMove, row *backupMoveOperation) error {
		if row.State != moveStepRunning || !row.StartReady {
			return jobs.ErrPauseChanged
		}
		row.StartReady = false
		return nil
	}); err != nil {
		return err
	}
	if p.KeepDNS {
		if err := o.keepManaged(KeepDNS(ctx), p.DNS); err != nil {
			return err
		}
	}
	if err := o.mutateBackupMove(ctx, m.ID, state.JobID, func(ctx context.Context, tx store.Tx, _ *EnvMove, state *backupMoveOperation) error {
		if err := verifyBackupMovePlacement(ctx, tx.Tables, p); err != nil {
			return err
		}
		revision, err := o.backupMoveConfigRevision(ctx, &tx, p, state.ActorID, state.KeyID)
		if err != nil || revision != p.Revision {
			return errors.Join(err, errs.Conflictf("The reviewed configuration changed before target startup."))
		}
		if err := o.checkMovePromoteRevision(ctx, &tx, *state, false); err != nil {
			return err
		}
		if err := tx.Environments.SetPlacement(ctx, m.EnvID, p.Placement); err != nil {
			return err
		}
		// kept volumes do not move: note where their data stays
		if err := tx.Volumes.PinKept(ctx, m.EnvID, p.From); err != nil {
			return err
		}
		if err := tx.Environments.SetNode(ctx, m.EnvID, p.To); err != nil {
			return err
		}
		if p.ExplicitPin {
			if err := o.setEnvPin(ctx, tx, m.EnvID, &p.Placement); err != nil {
				return err
			}
		}
		state.TargetRevision, err = o.backupMoveConfigRevision(ctx, &tx, p, state.ActorID, state.KeyID)
		if err != nil {
			return err
		}
		state.TargetMayWrite = true
		state.TargetStorage = targetStorage
		if a := state.Promote; a != nil {
			a.TargetRevision, err = o.movePromoteReleaseRevision(ctx, &tx, p, a.ReleaseID, state.ActorID, state.KeyID)
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	ctx = startguard.With(docker.WithNode(withBackupMove(ctx, m.ID), p.To), func() error {
		return o.runGateEnv(withBackupMove(ctx, m.ID), m.EnvID)
	})
	for _, t := range deployOrder(tiles) {
		if !slices.Contains(p.Running, t.ID) {
			continue
		}
		ref := p.Images[t.ID]
		if ref == "" {
			return jobs.ErrPauseChanged
		}
		_, _ = fmt.Fprintf(out, "deploying %s\n", t.Slug)
		if _, err := o.deploy.Run(ctx, t, ref, out, nil); err != nil {
			return fmt.Errorf("start %s on target: %w", t.Slug, err)
		}
		o.clearProblem(ctx, downAlertKey(t.ID))
	}
	o.sched.Reload(ctx)
	if err := o.sync.Sync(ctx); err != nil {
		return err
	}
	if err := o.rebuildVIPs(ctx); err != nil {
		return err
	}
	o.waitProxyLanded(ctx, 15*time.Second)
	return o.verifyBackupMoveTarget(ctx, p, tiles)
}

func (o *Orchestrator) verifyBackupMoveTarget(ctx context.Context, p plannedBackupMove, tiles []store.Tile) error {
	for _, s := range o.sync.Nodes() {
		if s.Applied < s.Wanted {
			return errs.Conflictf("The move's proxy configuration is still waiting for a node.")
		}
	}
	return o.verifyBackupMoveWorkloads(ctx, p, tiles)
}

func (o *Orchestrator) verifyBackupMoveWorkloads(ctx context.Context, p plannedBackupMove, tiles []store.Tile) error {
	if err := o.nodeUp(ctx, p.To); err != nil {
		return err
	}
	env, err := o.store.Environments.Get(ctx, p.EnvID)
	if err != nil || env.NodeID != p.To || env.PlacementID != p.Placement || !sameMoveRelease(env.ReleaseID, p.Release) {
		return errs.Conflictf("The environment no longer belongs to the move's target.")
	}
	if err := verifyBackupMoveMapping(ctx, o.store.Tables, p); err != nil {
		return err
	}
	nctx := docker.WithNode(ctx, p.To)
	for _, t := range tiles {
		if !slices.Contains(p.Running, t.ID) {
			continue
		}
		replicas, err := o.docker.List(nctx, map[string]string{tile.LabelTile: t.ID, tile.LabelRole: "replica"})
		if err != nil {
			return err
		}
		running := 0
		for _, c := range replicas {
			if c.State == "running" && (c.Health == "" || c.Health == "healthy") {
				ref := p.Images[t.ID]
				if ref == "" || (c.Labels[deploy.LabelRef] != ref && c.Image != ref) {
					return errs.Conflictf("The destination replica for %s does not match the approved release image.", t.Slug)
				}
				running++
			}
		}
		if running < max(1, t.Replicas) {
			return errs.Conflictf("The target did not confirm readiness for %s.", t.Slug)
		}
	}
	return nil
}

func sameMoveRelease(a, b *string) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

type backupMoveIDKey struct{}

func withBackupMove(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, backupMoveIDKey{}, id)
}

func (o *Orchestrator) guardBackupMove(ctx context.Context, envID string) error {
	id, _ := ctx.Value(backupMoveIDKey{}).(string)
	rows, err := o.store.Moves.ListByEnv(ctx, envID)
	if err != nil {
		return err
	}
	for _, m := range rows {
		if m.Format != store.EnvMoveBackup || m.FinishedAt != nil || m.ID == id {
			continue
		}
		var state backupMoveOperation
		if json.Unmarshal([]byte(m.Operation), &state) != nil || state.SourceTouched || state.State == moveNeedsAttention {
			return jobs.ErrPaused
		}
	}
	return nil
}
