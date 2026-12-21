package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/imagewatch"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/params"
	lrun "github.com/FyrmForge/stackr/internal/service/internal/leaf/run"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func (o *Orchestrator) cancelReviewedJobRun(ctx context.Context, tx store.Tx, j store.Job, reason string) error {
	if jobs.Kind(j.Kind) != kindRun {
		return nil
	}
	var p runJob
	if json.Unmarshal([]byte(j.Payload), &p) != nil {
		return nil
	}
	runs := lrun.New(tx.Runs, o.cfg.DataDir)
	run, err := runs.Get(ctx, p.TileID, p.RunID)
	if errors.Is(err, errs.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if run.JobID != "" && run.JobID != j.ID {
		return nil
	}
	_, err = runs.Finish(ctx, run.ID, nil, lrun.Cancelled, reason)
	return err
}

type queuedJobTarget struct {
	ScopePinMove   bool        `json:"scope_pin_move,omitempty"`
	TileID         string      `json:"tile_id"`
	EnvID          string      `json:"env_id"`
	FromID         string      `json:"from_id"`
	StackID        string      `json:"stack_id"`
	OrgID          string      `json:"org_id"`
	VolumeID       string      `json:"volume_id"`
	SourceVolumeID string      `json:"source_volume_id"`
	TargetVolumeID string      `json:"target_volume_id"`
	DestID         string      `json:"dest_id"`
	ScheduleID     string      `json:"schedule_id"`
	RunID          string      `json:"run_id"`
	ReleaseID      string      `json:"release_id"`
	PlanID         string      `json:"plan_id"`
	HostAccess     *hostAccess `json:"host_access"`
}

type dispatchFacts struct {
	store.Tables
	ctx    context.Context
	job    store.Job
	target queuedJobTarget
	data   *json.Encoder
	seen   map[string]bool
}

// jobDispatchRevision fingerprints local facts only. Runtime placement moves
// with an environment, so the review pins logical targets and configuration
// and lets the handler resolve the current node after the pause.
func (o *Orchestrator) jobDispatchRevision(ctx context.Context, tx *store.Tx, j store.Job) (string, error) {
	tables := o.store.Tables
	if tx != nil {
		tables = tx.Tables
	}
	var target queuedJobTarget
	if j.Payload != "" && json.Unmarshal([]byte(j.Payload), &target) != nil {
		return "", nil
	}
	if jobs.Kind(j.Kind) == kindImageWatch {
		var scope imagewatch.Scope
		if json.Unmarshal([]byte(j.Payload), &scope) != nil {
			return "", nil
		}
		target.StackID, target.TileID = scope.StackID, scope.TileID
	}
	if j.ReleaseID != nil {
		if target.ReleaseID != "" && target.ReleaseID != *j.ReleaseID {
			return "", nil
		}
		target.ReleaseID = *j.ReleaseID
	}
	mac := hmac.New(sha256.New, []byte(o.cfg.SecretsKey))
	facts := dispatchFacts{Tables: tables, ctx: ctx, job: j, target: target, data: json.NewEncoder(mac), seen: map[string]bool{}}
	if err := facts.data.Encode([]string{"dispatch-review-1", j.ID, j.Kind, j.Payload, j.ActorID, j.ActorKeyID}); err != nil {
		return "", err
	}
	if jobs.Kind(j.Kind) == kindWorkerRollout {
		if err := o.reviewWorkerRollout(&facts); err != nil {
			return "", err
		}
		return hex.EncodeToString(mac.Sum(nil)), nil
	}
	if jobs.Kind(j.Kind) == kindMoveArchiveExpiry {
		var expiry moveArchiveExpiryJob
		if err := json.Unmarshal([]byte(j.Payload), &expiry); err != nil || expiry.RunID == "" {
			return "", errs.ErrNotFound
		}
		run, err := tables.BackupRuns.Get(ctx, expiry.RunID)
		if err != nil {
			return "", err
		}
		if run.MoveDeleteAfter == nil || run.MoveDeletedAt != nil ||
			!backup.IsExactMoveArchive(run, run.MoveExpiryPrefix) {
			return "", errs.ErrRefused
		}
		// Bind the exact archive and original environment scope. The worker
		// rechecks the deadline before removing the object.
		if err := facts.data.Encode([]string{run.ID, run.DestID, run.Trigger, run.ObjectKey,
			run.MoveExpiryEnv, run.MoveExpiryScope, run.MoveExpiryPrefix, run.MoveExpiryLocation}); err != nil {
			return "", err
		}
		return hex.EncodeToString(mac.Sum(nil)), nil
	}
	if err := facts.read(); err != nil {
		return "", err
	}
	if len(facts.seen) == 0 && jobs.Kind(j.Kind) != kindServerApply {
		return "", nil
	}
	return hex.EncodeToString(mac.Sum(nil)), nil
}

func (f *dispatchFacts) read() error {
	p := f.target
	switch jobs.Kind(f.job.Kind) {
	case kindDelete, kindDeploy, kindStart, kindStop, kindRestart, kindRun:
		if p.TileID == "" {
			return errs.ErrNotFound
		}
	case kindPromote, kindEnvSync, kindMoveEnv:
		if p.EnvID == "" {
			return errs.ErrNotFound
		}
	case kindPush, kindPR, kindStackTeardown:
		if p.StackID == "" {
			return errs.ErrNotFound
		}
	}
	for _, target := range [][2]string{
		{"tile", p.TileID}, {"env", p.EnvID}, {"env", p.FromID}, {"stack", p.StackID}, {"org", p.OrgID},
		{"volume", p.VolumeID}, {"volume", p.SourceVolumeID}, {"volume", p.TargetVolumeID},
		{"release", p.ReleaseID}, {"backup-schedule", p.ScheduleID}, {"backup-dest", p.DestID},
	} {
		if err := f.resource(target[0], target[1]); err != nil {
			return err
		}
	}
	for _, key := range f.job.LockSet {
		kind, id, prefixed := strings.Cut(key, ":")
		if !prefixed {
			continue
		}
		switch kind {
		case "env", "stack", "org", "volume":
			if err := f.resource(kind, id); err != nil {
				return err
			}
		}
	}
	return f.requestedWork()
}

func (f *dispatchFacts) resource(kind, id string) error {
	key := kind + ":" + id
	if id == "" || f.seen[key] {
		return nil
	}
	f.seen[key] = true
	var row any
	var err error
	switch kind {
	case "tile":
		var t store.Tile
		t, err = f.Tiles.Get(f.ctx, id)
		if err == nil {
			t.UpdatedAt = time.Time{}
			return f.parent(t, "env", t.EnvironmentID)
		}
	case "env":
		var e store.Environment
		e, err = f.Environments.Get(f.ctx, id)
		if err == nil {
			e.NodeID, e.Subnet, e.Network = "", "", ""
			e.Position, e.Color = 0, ""
			if f.target.ScopePinMove {
				e.PinPlacementID = nil
			}
			switch jobs.Kind(f.job.Kind) {
			case kindPromote, kindEnvSync, kindStackTeardown, kindMoveEnv:
				if err := f.environmentTiles(id); err != nil {
					return err
				}
			}
			if e.ReleaseID != nil {
				if err := f.resource("release", *e.ReleaseID); err != nil {
					return err
				}
			}
			if err := f.params(kind, id); err != nil {
				return err
			}
			return f.parent(e, "stack", e.StackID)
		}
	case "stack":
		var s store.Stack
		s, err = f.Stacks.Get(f.ctx, id)
		if err == nil {
			if f.target.ScopePinMove {
				s.PlacementID = nil
			}
			if jobs.Kind(f.job.Kind) == kindStackTeardown {
				envs, err := f.Environments.ListByStack(f.ctx, id)
				if err != nil {
					return err
				}
				slices.SortFunc(envs, func(a, b store.Environment) int { return strings.Compare(a.ID, b.ID) })
				for _, e := range envs {
					if err := f.resource("env", e.ID); err != nil {
						return err
					}
				}
			}
			if err := f.approval(id); err != nil {
				return err
			}
			if err := f.params(kind, id); err != nil {
				return err
			}
			return f.parent(s, "org", s.OrgID)
		}
	case "org":
		row, err = f.Orgs.Get(f.ctx, id)
		if err == nil {
			if err := f.params(kind, id); err != nil {
				return err
			}
			if f.target.ScopePinMove {
				org := row.(store.Org)
				org.PlacementID, org.EnvColors = nil, ""
				row = org
			}
			if err := f.orgTierConfig(id); err != nil {
				return err
			}
			if f.job.ActorID != "" {
				member, err := f.OrgMembers.GetByOrgUser(f.ctx, id, f.job.ActorID)
				if err != nil && !errors.Is(err, errs.ErrNotFound) {
					return err
				}
				if err := f.data.Encode(member); err != nil {
					return err
				}
			}
		}
	case "volume":
		var v store.Volume
		v, err = f.Volumes.Get(f.ctx, id)
		if err == nil {
			if v.OrphanedAt == nil {
				v.NodeID = ""
				return f.parent(v, v.ScopeKind, v.ScopeID)
			}
			row = v
		}
	case "release":
		var rel store.Release
		rel, err = f.Releases.Get(f.ctx, id)
		if err == nil {
			pins, err := f.ReleaseTiles.ListByRelease(f.ctx, id)
			if err != nil {
				return err
			}
			slices.SortFunc(pins, func(a, b store.ReleaseTile) int { return strings.Compare(a.ID, b.ID) })
			return f.data.Encode([]any{rel, rel.CommitSHA, rel.CommitRepo, pins})
		}
	case "backup-schedule":
		row, err = f.BackupSchedules.Get(f.ctx, id)
	case "backup-dest":
		dest, err := f.BackupDests.Get(f.ctx, id)
		if err != nil {
			return err
		}
		return f.data.Encode([]any{dest, dest.AccessKey, dest.SecretKey, dest.ArchiveKey})
	default:
		return nil
	}
	if err != nil {
		return err
	}
	return f.data.Encode(row)
}

func (f *dispatchFacts) orgTierConfig(orgID string) error {
	tiers, err := f.Tiers.ListByOrg(f.ctx, orgID)
	if err != nil {
		return err
	}
	if f.target.ScopePinMove {
		for i := range tiers {
			tiers[i].PlacementID = nil
		}
	}
	if err := f.data.Encode(tiers); err != nil {
		return err
	}
	for _, tier := range tiers {
		if err := f.params("tier", tier.ID); err != nil {
			return err
		}
	}
	return f.params("org_pr", orgID)
}

func (f *dispatchFacts) environmentTiles(id string) error {
	tiles, err := f.Tiles.ListByEnv(f.ctx, id)
	if err != nil {
		return err
	}
	slices.SortFunc(tiles, func(a, b store.Tile) int { return strings.Compare(a.ID, b.ID) })
	for i := range tiles {
		tiles[i].UpdatedAt = time.Time{}
	}
	return f.data.Encode(tiles)
}

func (f *dispatchFacts) parent(row any, kind, id string) error {
	if err := f.data.Encode(row); err != nil {
		return err
	}
	return f.resource(kind, id)
}

func (f *dispatchFacts) params(kind, id string) error {
	awaited := ""
	orgOnly := false
	if f.job.WaitingParam != nil {
		awaited, orgOnly = strings.CutPrefix(*f.job.WaitingParam, "org.")
	}
	for _, paramKind := range []string{params.Param, params.Secret} {
		ps, err := f.Params.ListBlankByKind(f.ctx, kind, id, paramKind)
		if err != nil {
			return err
		}
		// A job already waiting on this entry may resume once it is supplied.
		ps = slices.DeleteFunc(ps, func(p store.Param) bool {
			return (!orgOnly || kind == "org" || kind == "tier" || kind == "org_pr") && p.Collection+"."+p.Name == awaited
		})
		slices.SortFunc(ps, func(a, b store.Param) int { return strings.Compare(a.ID, b.ID) })
		if err := f.data.Encode(ps); err != nil {
			return err
		}
	}
	return nil
}

func (f *dispatchFacts) approval(stackID string) error {
	grant, err := f.HostGrants.GetByStack(f.ctx, stackID)
	if err != nil && !errors.Is(err, errs.ErrNotFound) {
		return err
	}
	have := (hostgrant.Set{Lines: strings.FieldsFunc(grant.Lines, func(r rune) bool { return r == '\n' })}).Norm()
	if requested := f.target.HostAccess; requested != nil && requested.Stack == stackID {
		if ask, ok := hostgrant.Parse(requested.What); ok {
			if f.job.DispatchReview != "" && len(ask.Missing(have)) != 0 {
				return errs.ErrRefused
			}
			have.Lines = slices.DeleteFunc(have.Lines, ask.Has)
		}
	}
	return f.data.Encode(strings.Join(have.Lines, "\n"))
}

func (f *dispatchFacts) requestedWork() error {
	p := f.target
	switch jobs.Kind(f.job.Kind) {
	case kindRun:
		run, err := f.Runs.Get(f.ctx, p.RunID)
		if err != nil {
			return err
		}
		if run.TileID != p.TileID {
			return errs.ErrNotFound
		}
		if err := f.data.Encode([]any{run.ID, run.TileID, run.CreatedAt, run.Trigger, run.ReleaseID}); err != nil {
			return err
		}
		if run.ReleaseID != nil {
			if err := f.resource("release", *run.ReleaseID); err != nil {
				return err
			}
		}
	case kindOrgApply:
		plan, err := f.OrgPlans.Get(f.ctx, p.PlanID)
		if err != nil {
			return err
		}
		if err := f.data.Encode(plan); err != nil {
			return err
		}
	case kindServerApply:
		plan, err := f.ServerPlans.Get(f.ctx, p.PlanID)
		if err != nil {
			return err
		}
		if err := f.data.Encode([]any{plan, plan.File}); err != nil {
			return err
		}
		binding, err := f.Settings.ListPrefix(f.ctx, "server_config_")
		if err != nil {
			return err
		}
		if err := f.data.Encode(binding); err != nil {
			return err
		}
	}
	return f.actor()
}

func (f *dispatchFacts) actor() error {
	if f.job.ActorID != "" {
		u, err := f.Users.Get(f.ctx, f.job.ActorID)
		if err != nil {
			return err
		}
		if !u.Active {
			return errs.ErrRefused
		}
		if err := f.data.Encode([]string{u.ID, u.Role}); err != nil {
			return err
		}
	}
	if f.job.ActorKeyID == "" {
		return nil
	}
	key, err := f.APIKeys.Get(f.ctx, f.job.ActorKeyID)
	if err != nil {
		return err
	}
	if key.UserID != f.job.ActorID || (key.ExpiresAt != nil && !time.Now().Before(*key.ExpiresAt)) {
		return errs.ErrRefused
	}
	return f.data.Encode([]any{key.ID, key.Level, key.OrgID, key.StackID, key.ExpiresAt})
}
