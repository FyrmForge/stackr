package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// jobClaims records the ancestry of resources the legacy lock set names.
// The runner also keeps the original keys for exact locks and job history.
func (o *Orchestrator) jobClaims(ctx context.Context, keys []string) ([]string, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	rows := jobClaimRows{
		tiles:   make(map[string]store.Tile),
		volumes: make(map[string]store.Volume),
		envs:    make(map[string]store.Environment),
		stacks:  make(map[string]store.Stack),
	}
	if err := o.loadJobClaimScopes(ctx, keys, rows); err != nil {
		return nil, err
	}
	claims := make([]job.Resource, 0, len(keys))
	unresolved := false
	for _, key := range keys {
		claim, err := o.resolveJobClaim(ctx, key, rows)
		if errors.Is(err, errs.ErrNotFound) {
			unresolved = true
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("resolve job claim for %q: %w", key, err)
		}
		claims = append(claims, claim)
	}
	encoded := job.ClaimSet(claims...)
	if unresolved {
		encoded = job.LockSet(append(encoded, job.UnresolvedScope)...)
	}
	return encoded, nil
}

type jobClaimRows struct {
	tiles   map[string]store.Tile
	volumes map[string]store.Volume
	envs    map[string]store.Environment
	stacks  map[string]store.Stack
}

func jobClaimKey(key string) (kind, id string) {
	if key == job.All {
		return job.All, key
	}
	if kind, id, ok := strings.Cut(key, ":"); ok {
		return kind, id
	}
	return "tile", key
}

// Whole-scope jobs, such as a promote or stack teardown, already name the
// scope of their tiles. Read those in bulk and use indexed lookups for any
// remaining IDs, including locks that span multiple scopes.
func (o *Orchestrator) loadJobClaimScopes(ctx context.Context, keys []string, rows jobClaimRows) error {
	var envIDs, stackIDs []string
	var tiles, volumes int
	for _, key := range keys {
		kind, id := jobClaimKey(key)
		switch kind {
		case "tile":
			tiles++
		case "volume":
			volumes++
		case "env":
			envIDs = append(envIDs, id)
		case "stack":
			stackIDs = append(stackIDs, id)
		}
	}
	if len(stackIDs) > 0 && len(stackIDs) < tiles {
		for _, id := range stackIDs {
			ts, err := o.tiles.ListByStack(ctx, id)
			if err != nil {
				return fmt.Errorf("load job tiles for stack %q: %w", id, err)
			}
			for _, t := range ts {
				rows.tiles[t.ID] = t
			}
		}
	} else if len(envIDs) > 0 && len(envIDs) < tiles {
		for _, id := range envIDs {
			ts, err := o.tiles.List(ctx, id)
			if err != nil {
				return fmt.Errorf("load job tiles for environment %q: %w", id, err)
			}
			for _, t := range ts {
				rows.tiles[t.ID] = t
			}
		}
	}
	if len(envIDs) > 0 && len(envIDs) < volumes {
		for _, id := range envIDs {
			vs, err := o.volumes.List(ctx, volume.Scope{Kind: "env", ID: id})
			if err != nil {
				return fmt.Errorf("load job volumes for environment %q: %w", id, err)
			}
			for _, v := range vs {
				rows.volumes[v.ID] = v
			}
		}
	}
	return nil
}

func jobClaimRow[T any](ctx context.Context, id string, cache map[string]T, get func(context.Context, string) (T, error)) (T, error) {
	if row, ok := cache[id]; ok {
		return row, nil
	}
	row, err := get(ctx, id)
	if err != nil {
		return row, err
	}
	cache[id] = row
	return row, nil
}

func (o *Orchestrator) resolveJobClaim(ctx context.Context, key string, rows jobClaimRows) (job.Resource, error) {
	if key == job.All {
		return job.Server(), nil
	}
	kind, id := jobClaimKey(key)
	switch kind {
	case "move-archive":
		run, err := o.store.BackupRuns.Get(ctx, id)
		if err != nil {
			return job.Resource{}, err
		}
		if run.MoveDeleteAfter == nil {
			return job.Resource{}, nil
		}
		return moveArchiveResource(run)
	case "org":
		if id == "" {
			return job.Resource{}, errs.ErrNotFound
		}
		return job.Org(id), nil
	case "stack":
		s, err := jobClaimRow(ctx, id, rows.stacks, o.stacks.Get)
		if err != nil {
			return job.Resource{}, err
		}
		return job.Stack(s.OrgID, s.ID), nil
	case "env":
		e, err := jobClaimRow(ctx, id, rows.envs, o.envs.Get)
		if err != nil {
			return job.Resource{}, err
		}
		s, err := jobClaimRow(ctx, e.StackID, rows.stacks, o.stacks.Get)
		if err != nil {
			return job.Resource{}, err
		}
		return job.Environment(s.OrgID, s.ID, e.ID), nil
	case "tile":
		t, err := jobClaimRow(ctx, id, rows.tiles, o.tiles.Get)
		// Bare tile IDs are UUIDs. Named legacy locks such as "panel"
		// keep their exact scope when they do not name an existing tile.
		if errors.Is(err, errs.ErrNotFound) && !strings.Contains(key, ":") && uuid.Validate(id) != nil {
			return job.Resource{}, nil
		}
		if err != nil {
			return job.Resource{}, err
		}
		s, err := jobClaimRow(ctx, t.StackID, rows.stacks, o.stacks.Get)
		if err != nil {
			return job.Resource{}, err
		}
		return job.Tile(s.OrgID, s.ID, t.EnvironmentID, t.ID), nil
	case "volume":
		v, err := jobClaimRow(ctx, id, rows.volumes, o.volumes.Get)
		if err != nil {
			return job.Resource{}, err
		}
		return o.jobVolumeClaim(ctx, v, rows)
	case "node":
		return job.Node(id), nil
	case "connector":
		return job.Connector(id), nil
	}
	return job.Resource{}, nil
}

func (o *Orchestrator) jobVolumeClaim(ctx context.Context, v store.Volume, rows jobClaimRows) (job.Resource, error) {
	if v.OrphanedAt != nil {
		return job.Volume("", "", "", v.ID), nil
	}
	var stackID, envID string
	switch v.ScopeKind {
	case "env":
		e, err := jobClaimRow(ctx, v.ScopeID, rows.envs, o.envs.Get)
		if err != nil {
			return job.Resource{}, err
		}
		stackID, envID = e.StackID, e.ID
	case "stack":
		stackID = v.ScopeID
	case "org":
		return job.Volume(v.ScopeID, "", "", v.ID), nil
	}
	if stackID == "" {
		return job.Volume("", "", "", v.ID), nil
	}
	s, err := jobClaimRow(ctx, stackID, rows.stacks, o.stacks.Get)
	if err != nil {
		return job.Resource{}, err
	}
	return job.Volume(s.OrgID, s.ID, envID, v.ID), nil
}
