package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// redeploys is how a plan apply finds out what became of the deploys its
// cascade change queued: the apply puts a collector on its ctx, o.redeploy
// notes each queued job in it, and the apply waits for them at the end.
type redeploys struct {
	mu   sync.Mutex
	list []Redeploy
}

type redeploysKey struct{}

func withRedeploys(ctx context.Context) (context.Context, *redeploys) {
	q := &redeploys{}
	return context.WithValue(ctx, redeploysKey{}, q), q
}

func noteRedeploy(ctx context.Context, r Redeploy) {
	if q, ok := ctx.Value(redeploysKey{}).(*redeploys); ok {
		q.mu.Lock()
		q.list = append(q.list, r)
		q.mu.Unlock()
	}
}

// redeployPoll is how often an apply looks at the deploys it queued.
var redeployPoll = 100 * time.Millisecond

// await waits for the redeploys the apply queued and fails when any failed,
// naming them, so an apply never reads done over failed deploys. A parked
// deploy (waiting on a param) is not waited for.
// It waits idle (jobs.Idle): its worker slot is free for the deploys it
// waits on, so two applies waiting at once do not starve them.
func (q *redeploys) await(ctx context.Context, o *Orchestrator, log io.Writer) error {
	q.mu.Lock()
	list := q.list
	q.mu.Unlock()
	if len(list) == 0 {
		return nil
	}
	_, _ = fmt.Fprintf(log, "waiting for %s\n", plural(len(list), "redeploy"))
	defer jobs.Idle(ctx)()
	var failed []string
	for _, rd := range list {
		j, err := o.jobRows.Get(ctx, rd.Job)
		for ; err == nil && (j.State == job.Queued || j.State == job.Running); j, err = o.jobRows.Get(ctx, rd.Job) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(redeployPoll):
			}
		}
		if err != nil {
			return err
		}
		if j.State == job.Failed {
			failed = append(failed, fmt.Sprintf("%s/%s: %s", rd.Env, rd.Tile, j.Error))
			_, _ = fmt.Fprintf(log, "redeploy %s/%s failed: %s\n", rd.Env, rd.Tile, j.Error)
		}
	}
	if len(failed) == 0 {
		return nil
	}
	return fmt.Errorf("%s failed: %s", plural(len(failed), "redeploy"), strings.Join(failed, "; "))
}

// reachedByRedeploy says whether a cascade or param change redeploys t: it
// has containers, or a deploy that worked was followed by one that failed
// and left it with none. A tile that never ran, a run-to-completion tile
// and a slice are not redeployed, nor is a tile whose env's node is
// forgotten: nothing of it runs, and only a repoint brings it back. Nor is
// one a failed restore left stopped: a person starts that one.
func (o *Orchestrator) reachedByRedeploy(ctx context.Context, t Tile) (bool, error) {
	if o.envForgotten(ctx, t.EnvironmentID) {
		return false, nil
	}
	cs, err := o.tiles.Replicas(ctx, t)
	if err != nil {
		return false, err
	}
	up := slices.ContainsFunc(cs, func(c docker.Container) bool {
		return c.State == "running" || c.State == "restarting" || c.State == "paused"
	})
	if !up {
		if left, err := o.leftByRestore(ctx, t.ID); left || err != nil {
			return false, err
		}
	}
	if len(cs) > 0 {
		return true, nil
	}
	if t.Kind == tile.Slice || tile.RunToCompletion(t.Kind) {
		return false, nil
	}
	j, ok, err := o.jobRows.Last(ctx, t.ID)
	if err != nil || !ok || j.Kind != string(kindDeploy) || j.State != job.Failed {
		return false, err
	}
	_, ok, err = o.jobRows.LastDone(ctx, t.ID, string(kindDeploy))
	return ok, err
}

// leftByRestore: since the last job that ran the tile and worked, a restore
// touching it left a volume half written, or the last failed deploy waited for
// a restore that did not end done.
func (o *Orchestrator) leftByRestore(ctx context.Context, tileID string) (bool, error) {
	js, err := o.jobRows.History(ctx, []string{tileID}, 50)
	if err != nil {
		return false, err
	}
	var sawDeploy bool
	for _, j := range js { // newest first
		switch jobs.Kind(j.Kind) {
		case kindDeploy, kindStart, kindRestart, kindPromote, kindEnvSync:
			if j.State == job.Done {
				return false, nil
			}
			if j.Kind != string(kindDeploy) || j.State != job.Failed || sawDeploy {
				continue
			}
			sawDeploy = true
			var p tileJob
			if err := json.Unmarshal([]byte(j.Payload), &p); err != nil {
				return false, err
			}
			if vols, _ := o.notRestored(ctx, p.Restores); len(vols) > 0 {
				return true, nil
			}
		case kindRestore:
			if !job.HalfWritten(j) {
				continue
			}
			for _, k := range j.LockSet {
				v, ok := strings.CutPrefix(k, "volume:")
				if !ok {
					continue
				}
				rs, err := o.jobRows.Restores(ctx, v)
				if err != nil {
					return false, err
				}
				if slices.ContainsFunc(rs, func(r store.Job) bool { return r.ID == j.ID }) {
					return true, nil // no later restore cleared it
				}
			}
		}
	}
	return false, nil
}

// CollectRedeploys puts a collector on ctx: after the call, the returned func
// lists the deploys the change queued.
func CollectRedeploys(ctx context.Context) (context.Context, func() []Redeploy) {
	ctx, q := withRedeploys(ctx)
	return ctx, func() []Redeploy {
		q.mu.Lock()
		defer q.mu.Unlock()
		return slices.Clone(q.list)
	}
}
