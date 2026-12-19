package service

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func TestJobClaims(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	web := w.tile(t, "web", false)
	worker := w.tile(t, "worker", false)
	now := time.Now()
	for _, v := range []store.Volume{
		{ID: "app", ScopeKind: "env", ScopeID: w.env},
		{ID: "logs", ScopeKind: "env", ScopeID: w.env},
		{ID: "build", ScopeKind: "stack", ScopeID: w.stack},
		{ID: "shared", ScopeKind: "org", ScopeID: w.org},
		{ID: "orphan", ScopeKind: "env", ScopeID: "removed", OrphanedAt: &now},
	} {
		v.Slug, v.Name, v.CreatedAt = v.ID, v.ID, now
		must(t, w.st.Volumes.Create(ctx, v))
	}
	for _, tt := range []struct {
		name string
		keys []string
		want []job.Resource
	}{
		{"bare tile", []string{web.ID}, []job.Resource{job.Tile(w.org, w.stack, w.env, web.ID)}},
		{"promote and volumes",
			[]string{"env:" + w.env, web.ID, "tile:" + worker.ID, "volume:app", "volume:logs", "volume:build"},
			[]job.Resource{job.Environment(w.org, w.stack, w.env), job.Tile(w.org, w.stack, w.env, web.ID),
				job.Tile(w.org, w.stack, w.env, worker.ID), job.Volume(w.org, w.stack, w.env, "app"),
				job.Volume(w.org, w.stack, w.env, "logs"), job.Volume(w.org, w.stack, "", "build")},
		},
		{"stack teardown",
			[]string{"stack:" + w.stack, "env:" + w.env, web.ID, worker.ID},
			[]job.Resource{job.Stack(w.org, w.stack), job.Environment(w.org, w.stack, w.env),
				job.Tile(w.org, w.stack, w.env, web.ID), job.Tile(w.org, w.stack, w.env, worker.ID)},
		},
		{"shared resources",
			[]string{"org:" + w.org, "volume:shared", "volume:orphan", "node:west", "connector:github", job.All},
			[]job.Resource{job.Org(w.org), job.Volume(w.org, "", "", "shared"), job.Volume("", "", "", "orphan"),
				job.Node("west"), job.Connector("github"), job.Server()},
		},
		{"narrow legacy keys",
			[]string{"panel", "push:" + w.stack, "orgconfig:" + w.org, "backup:manual", "disk:abc", "*:invalid"}, nil},
		{"empty", nil, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := w.orch.jobClaims(ctx, tt.keys)
			must(t, err)
			if want := job.ClaimSet(tt.want...); !slices.Equal(got, want) {
				t.Errorf("claims = %q, want %q", got, want)
			}
		})
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := w.orch.jobClaims(cancelled, []string{web.ID}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled lookup error = %v, want context.Canceled", err)
	}
}

func TestMissingJobClaimHoldsQueuedJob(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	web := w.tile(t, "web", false)
	must(t, w.st.Volumes.Create(ctx, store.Volume{ID: "lost", ScopeKind: "env", ScopeID: "missing",
		Name: "lost", Slug: "lost", CreatedAt: time.Now()}))
	for _, missing := range []string{uuid.NewString(), "tile:missing", "volume:missing", "volume:lost", "stack:missing", "env:missing"} {
		t.Run(missing, func(t *testing.T) {
			keys := job.LockSet(web.ID, missing)
			got, err := w.orch.jobClaims(ctx, keys)
			must(t, err)
			want := job.LockSet(append(job.ClaimSet(job.Tile(w.org, w.stack, w.env, web.ID)), job.UnresolvedScope)...)
			if !slices.Equal(got, want) {
				t.Errorf("claims = %q, want %q", got, want)
			}
		})
	}
	queued, err := w.orch.jobs.Enqueue(ctx, "unknown-scope-test", []string{uuid.NewString()}, "{}", nil)
	must(t, err)
	other, err := w.orch.jobs.Enqueue(ctx, "independent-job-test", []string{"panel"}, "{}", nil)
	must(t, err)
	w.wait(t, other.ID)
	held, err := w.orch.GetJob(ctx, queued.ID)
	must(t, err)
	if held.State != job.Queued || held.Waits == "" {
		t.Errorf("job with unresolved scope = %q, wait reason = %q", held.State, held.Waits)
	}
	_, err = w.orch.jobs.EnqueueStep(ctx, jobs.Step{OperationID: "bad-step", Phase: "move", Resources: []string{"env:" + w.env},
		Kind: "unknown-scope-test", Locks: []string{"tile:missing"}, Payload: "{}"})
	if err == nil {
		t.Fatal("system step with unverified resource scope was admitted")
	}
	pauses, err := w.orch.jobs.Pauses(ctx)
	must(t, err)
	if len(pauses) != 0 {
		t.Errorf("rejected step left pauses: %+v", pauses)
	}
}

func TestJobClaimsContainment(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	web := w.tile(t, "web", false)
	worker := w.tile(t, "worker", false)
	reply := func(key string) []string {
		t.Helper()
		claims, err := w.orch.jobClaims(ctx, []string{key})
		must(t, err)
		return claims
	}
	webClaims := reply(web.ID)
	if job.Overlaps(webClaims, reply(worker.ID)) {
		t.Error("sibling tiles conflict")
	}
	if !job.Overlaps(webClaims, reply("env:"+w.env)) {
		t.Error("environment fails to cover its tile")
	}
	if job.Overlaps(webClaims, reply("node:controller")) {
		t.Error("tile claims its node")
	}
}
