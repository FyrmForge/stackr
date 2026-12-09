package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
)

// waiting polls until the job is parked.
func (w *world) waiting(t *testing.T, id string) Job {
	t.Helper()
	for range 500 {
		j, err := w.orch.GetJob(context.Background(), id)
		must(t, err)
		if j.State == job.Waiting || j.State == job.Done || j.State == job.Failed {
			return j
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job %s never parked", id)
	return Job{}
}

// A deploy with a host line parks with the approval text, approving the
// stack's grant requeues it and it deploys, a redeploy does not park again,
// and a revoke parks the next deploy while approving with nothing waiting
// is refused.
func TestHostAccessParksApprovesRevokes(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	now := time.Now()
	must(t, w.st.Users.Create(ctx, store.User{ID: "adm", Email: "a@b.c", Name: "A", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}))
	w.fake.RunID = "c1"
	w.fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}}}
	tl := w.tile(t, "mon", false)
	_, _, err := w.orch.UpdateTile(ctx, tl.ID, func(t *Tile) error {
		t.Volumes = "host:/var/run/docker.sock:/var/run/docker.sock:ro"
		return nil
	})
	must(t, err)

	const ask = "elevated access: mon host:/var/run/docker.sock:/var/run/docker.sock:ro"
	j, err := w.orch.Deploy(ctx, tl.ID)
	must(t, err)
	if j = w.waiting(t, j.ID); j.State != job.Waiting || j.WaitingParam == nil || askNoSrc(*j.WaitingParam) != ask {
		t.Fatalf("deploy = %s %v %q, want parked on %q", j.State, j.WaitingParam, j.Error, ask)
	}
	if len(w.fake.Specs) != 0 {
		t.Fatal("a container started before approval")
	}
	g, err := w.orch.HostGrant(ctx, w.stack)
	must(t, err)
	if g.Granted || len(g.Pending) != 2 {
		t.Fatalf("grant before approval = %+v", g)
	}

	g, err = w.orch.ApproveHostGrant(ctx, w.stack, "adm", g.Pending, nil)
	must(t, err)
	if !g.Granted || g.ApprovedBy != "adm" || !slices.Equal(noSrc(g.Lines), []string{"mon host:/var/run/docker.sock:/var/run/docker.sock:ro"}) || len(g.Pending) != 0 {
		t.Fatalf("grant after approval = %+v", g)
	}
	if j = w.wait(t, j.ID); j.State != job.Done {
		t.Fatalf("approved deploy = %s %q", j.State, j.Error)
	}

	// The same set again: no park.
	j, err = w.orch.Deploy(ctx, tl.ID)
	must(t, err)
	if j = w.wait(t, j.ID); j.State != job.Done {
		t.Fatalf("redeploy = %s %q", j.State, j.Error)
	}
	if _, err = w.orch.ApproveHostGrant(ctx, w.stack, "adm", g.Pending, nil); err == nil || !strings.Contains(err.Error(), "no job waits") {
		t.Fatalf("approve with nothing waiting = %v", err)
	}

	must(t, w.orch.RevokeHostGrant(ctx, w.stack, "", "adm"))
	j, err = w.orch.Deploy(ctx, tl.ID)
	must(t, err)
	if j = w.waiting(t, j.ID); j.State != job.Waiting {
		t.Fatalf("deploy after revoke = %s %q", j.State, j.Error)
	}
}

// A promote whose stack file holds a host line queues, parks on the approval
// text, and runs on approval: the same release, no new push.
func TestPromoteParksOnHostAccess(t *testing.T) {
	t.Parallel()
	w := newWorld(t, withSetup(func(o *Orchestrator) {
		o.promote.Config = func(context.Context, store.Stack, string, io.Writer) ([]byte, promote.Fetcher, error) {
			return []byte("version: 1\nstack: shop\nladder: [dev]\nhead: main\nbase:\n  tiles:\n" +
				"    mon:\n      image: nginx:1\n      port: 80\n      volumes: [\"host:/var/run/docker.sock:/s:ro\"]\n"), nil, nil
		}
	}))
	ctx := context.Background()
	now := time.Now()
	must(t, w.st.Users.Create(ctx, store.User{ID: "adm", Email: "a@b.c", Name: "A", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}))
	w.fake.RunID = "c1"
	w.fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}}}
	w.fake.Digests = map[string]string{"nginx:1": "sha256:n1"}
	st, err := w.st.Stacks.Get(ctx, w.stack)
	must(t, err)
	st.ConfigRepo, st.ConfigBranch = "https://github.com/acme/shop", "main"
	must(t, w.st.Stacks.Update(ctx, st))
	rel, err := w.orch.releases.Create(ctx, w.stack, "test",
		[]release.Pin{{Slug: release.ConfigSlug, Repo: st.ConfigRepo, CommitSHA: "c1"}})
	must(t, err)

	pp, err := w.orch.PlanPromote(ctx, nil, w.env, rel.ID)
	must(t, err)
	if !pp.CanDeploy || len(pp.Plan.Blockers) != 1 {
		t.Fatalf("plan = %+v, want queueable with the host access blocker", pp)
	}
	j, err := w.orch.Promote(ctx, nil, w.env, rel.ID)
	must(t, err)
	const ask = "elevated access: mon host:/var/run/docker.sock:/s:ro"
	if j = w.waiting(t, j.ID); j.State != job.Waiting || j.WaitingParam == nil || askNoSrc(*j.WaitingParam) != ask {
		t.Fatalf("promote = %s %v %q, want parked on %q", j.State, j.WaitingParam, j.Error, ask)
	}
	pg, err := w.orch.HostGrant(ctx, w.stack)
	must(t, err)
	if _, err = w.orch.ApproveHostGrant(ctx, w.stack, "adm", pg.Pending, nil); err != nil {
		t.Fatal(err)
	}
	if j = w.wait(t, j.ID); j.State != job.Done {
		t.Fatalf("approved promote = %s %q", j.State, j.Error)
	}
	if _, err := w.orch.tiles.GetBySlug(ctx, w.env, "mon"); err != nil {
		t.Errorf("the tile was not made: %v", err)
	}
}

// Approve grants what the admin was shown: a second ask parked after the
// admin looked makes the approval a Conflict and nothing is granted; with
// both asks in the body it grants both.
func TestApproveHostGrantRefusesChangedAsk(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	now := time.Now()
	must(t, w.st.Users.Create(ctx, store.User{ID: "adm", Email: "a@b.c", Name: "A", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}))
	w.fake.RunID = "c1"
	w.fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}}}
	park := func(name, vol string) {
		tl := w.tile(t, name, false)
		_, _, err := w.orch.UpdateTile(ctx, tl.ID, func(t *Tile) error { t.Volumes = vol; return nil })
		must(t, err)
		j, err := w.orch.Deploy(ctx, tl.ID)
		must(t, err)
		if j = w.waiting(t, j.ID); j.State != job.Waiting {
			t.Fatalf("%s = %s %q", name, j.State, j.Error)
		}
	}
	park("a", "host:/srv/a:/a")
	g, err := w.orch.HostGrant(ctx, w.stack)
	must(t, err)
	shown := g.Pending
	park("b", "host:/:/h")

	_, err = w.orch.ApproveHostGrant(ctx, w.stack, "adm", shown, nil)
	if !isConflict(err) || !strings.Contains(err.Error(), "the ask changed; review it again") {
		t.Fatalf("approve of the old set = %v", err)
	}
	if g, _ = w.orch.HostGrant(ctx, w.stack); g.Granted || len(g.Pending) != 4 {
		t.Fatalf("a refused approval granted: %+v", g)
	}
	g, err = w.orch.ApproveHostGrant(ctx, w.stack, "adm", g.Pending, nil)
	must(t, err)
	if !slices.Equal(noSrc(g.Lines), []string{"a host:/srv/a:/a", "b host:/:/h"}) {
		t.Fatalf("grant = %+v", g)
	}
}

func isConflict(err error) bool { _, ok := errs.IsConflict(err); return ok }

// A subset approve grants only those lines; the requeued job re-parks on the
// rest.
func TestApproveHostGrantSubset(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	now := time.Now()
	must(t, w.st.Users.Create(ctx, store.User{ID: "adm", Email: "a@b.c", Name: "A", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}))
	w.fake.RunID = "c1"
	w.fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}}}
	tl := w.tile(t, "mon", false)
	_, _, err := w.orch.UpdateTile(ctx, tl.ID, func(t *Tile) error {
		t.Volumes = "host:/srv/a:/a\nhost:/srv/b:/b"
		return nil
	})
	must(t, err)
	j, err := w.orch.Deploy(ctx, tl.ID)
	must(t, err)
	w.waiting(t, j.ID)
	g, err := w.orch.HostGrant(ctx, w.stack)
	must(t, err)
	if len(g.Pending) != 3 {
		t.Fatalf("pending = %v", g.Pending)
	}
	g, err = w.orch.ApproveHostGrant(ctx, w.stack, "adm", g.Pending, []string{"mon host:/srv/a:/a"})
	must(t, err)
	if !slices.Equal(noSrc(g.Lines), []string{"mon host:/srv/a:/a"}) {
		t.Fatalf("grant = %+v", g)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if g, err = w.orch.HostGrant(ctx, w.stack); err == nil && slices.Equal(g.Pending, []string{"mon host:/srv/b:/b"}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job did not re-park on the remainder: %+v %v", g, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(w.fake.Specs) != 0 {
		t.Fatal("a container started on a partial grant")
	}
}

// Renaming a tile drops its grant lines (the new name asks again); deleting
// one drops them too and cancels its parked jobs.
func TestTileRenameAndDeleteDropGrant(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	now := time.Now()
	must(t, w.st.Users.Create(ctx, store.User{ID: "adm", Email: "a@b.c", Name: "A", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}))
	w.fake.RunID = "c1"
	w.fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}}}
	tl := w.tile(t, "mon", false)
	_, _, err := w.orch.UpdateTile(ctx, tl.ID, func(t *Tile) error { t.Devices = "/dev/dri"; return nil })
	must(t, err)
	j, err := w.orch.Deploy(ctx, tl.ID)
	must(t, err)
	w.waiting(t, j.ID)
	g, err := w.orch.HostGrant(ctx, w.stack)
	must(t, err)
	_, err = w.orch.ApproveHostGrant(ctx, w.stack, "adm", g.Pending, nil)
	must(t, err)
	w.wait(t, j.ID)

	tl, _, err = w.orch.RenameTile(ctx, tl.ID, "mon2")
	must(t, err)
	if g, _ = w.orch.HostGrant(ctx, w.stack); g.Granted {
		t.Fatalf("lines survived the rename: %v", g.Lines)
	}

	j, err = w.orch.Deploy(ctx, tl.ID) // parks on the new name
	must(t, err)
	if j = w.waiting(t, j.ID); j.State != job.Waiting {
		t.Fatalf("deploy after rename = %s", j.State)
	}
	d, err := w.orch.DeleteTile(ctx, tl.ID)
	must(t, err)
	w.wait(t, d.ID)
	if j, _ = w.orch.GetJob(ctx, j.ID); j.State != job.Cancelled {
		t.Fatalf("parked job = %s, want cancelled", j.State)
	}
	if gs, err := w.orch.ListHostGrants(ctx); err != nil || len(gs) != 0 {
		t.Fatalf("grants after delete = %v %v", gs, err)
	}
}

// A parked job whose stack is gone neither fails the admin list nor counts
// on the badge.
func TestHostGrantListSkipsGoneStack(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	_, err := w.orch.jobRows.Create(ctx, "deploy", nil, `{"host_access":{"stack":"gone","what":"elevated access: x device:/d"}}`, nil, t.TempDir())
	must(t, err)
	j, _ := w.orch.jobRows.List(ctx, job.Queued)
	j[0].State = job.Waiting
	must(t, w.st.Jobs.Update(ctx, j[0]))
	if gs, err := w.orch.ListHostGrants(ctx); err != nil || len(gs) != 0 {
		t.Fatalf("list = %v %v", gs, err)
	}
	if n, err := w.orch.HostGrantsWaiting(ctx); err != nil || n != 0 {
		t.Fatalf("badge = %d %v", n, err)
	}
}

// parkedRaw writes a waiting job row directly (no runner race).
func (w *world) parkedRaw(t *testing.T, kind, payload string, lock ...string) Job {
	t.Helper()
	j := store.Job{
		ID: kind + "-" + strings.Join(lock, "-"), Kind: kind, State: job.Waiting, LockSet: lock,
		Payload: payload, LogPath: t.TempDir() + "/x.log", CreatedAt: time.Now().UTC(),
	}
	must(t, w.st.Jobs.Create(context.Background(), j))
	return j
}

func (w *world) jobState(t *testing.T, id string) string {
	t.Helper()
	j, err := w.orch.GetJob(context.Background(), id)
	must(t, err)
	return j.State
}

// Deleting a tile cancels its own parked jobs, not the parked promote of the
// env it sat in.
func TestDeleteTileKeepsEnvWidePromote(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	a := w.tile(t, "a", false)
	own := w.parkedRaw(t, "deploy", `{"tile_id":"`+a.ID+`"}`, a.ID)
	env := w.parkedRaw(t, "promote", `{"env_id":"`+w.env+`"}`, "env:"+w.env, a.ID)
	d, err := w.orch.DeleteTile(ctx, a.ID)
	must(t, err)
	w.wait(t, d.ID)
	if s := w.jobState(t, own.ID); s != job.Cancelled {
		t.Errorf("tile job = %s, want cancelled", s)
	}
	// not cancelled. A raw waiting row is not one this process parked, so the
	// runner's 3 s unpark tick requeues it, and under load that tick lands
	// before this check: waiting, queued or running all mean it was kept.
	if s := w.jobState(t, env.ID); s == job.Cancelled {
		t.Errorf("env promote = %s, want it kept", s)
	}
}

// Closing a PR cancels the jobs parked on its env.
func TestPRClosedCancelsParkedJobs(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	must(t, w.st.Environments.Create(ctx, store.Environment{
		NodeID: storetest.Controller(t, w.st).ID,
		ID:     "pr7", StackID: w.stack, Name: "pr-7", Slug: "pr-7", Type: "ephemeral", Settings: "{}",
		Network: "n7", FromKind: "branch", FromBranch: "feat", CreatedAt: time.Now(),
	}))
	j := w.parkedRaw(t, "promote", `{"env_id":"pr7"}`, "env:pr7")
	must(t, w.orch.runPR(ctx, &jobs.Run{Log: io.Discard}, prJob{StackID: w.stack, Action: "closed", Number: 7}))
	if s := w.jobState(t, j.ID); s != job.Cancelled {
		t.Fatalf("parked job = %s, want cancelled", s)
	}
}

// A tile asking for host access is not deployed in a PR env, and does not
// park for an admin.
func TestPREnvTileWithHostAccessNotDeployed(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	must(t, w.st.Environments.Create(ctx, store.Environment{
		NodeID: storetest.Controller(t, w.st).ID,
		ID:     "pr7", StackID: w.stack, Name: "pr-7", Slug: "pr-7", Type: "ephemeral", Settings: "{}",
		Network: "n7", FromKind: "branch", FromBranch: "feat", CreatedAt: time.Now(),
	}))
	tl, err := w.orch.CreateTile(ctx, Tile{StackID: w.stack, EnvironmentID: "pr7", Name: "mon", Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80, Devices: "/dev/dri"})
	must(t, err)
	j, err := w.orch.Deploy(ctx, tl.ID)
	must(t, err)
	if j = w.wait(t, j.ID); j.State != job.Failed || !strings.Contains(j.Error, "PR envs never get it") {
		t.Fatalf("deploy = %s %q, want failed, not parked", j.State, j.Error)
	}
}

// A promote that removes a tile drops its grant lines.
func TestPromoteRemovingTileDropsGrant(t *testing.T) {
	t.Parallel()
	w := newWorld(t, withSetup(func(o *Orchestrator) {
		o.promote.Config = func(_ context.Context, _ store.Stack, sha string, _ io.Writer) ([]byte, promote.Fetcher, error) {
			tiles := "    web:\n      image: nginx:1\n      port: 80\n"
			if sha == "c1" {
				tiles += "    mon:\n      image: nginx:1\n      port: 80\n      volumes: [\"host:/var/run/docker.sock:/s:ro\"]\n"
			}
			return []byte("version: 1\nstack: shop\nladder: [dev]\nhead: main\nbase:\n  tiles:\n" + tiles), nil, nil
		}
	}))
	ctx := context.Background()
	now := time.Now()
	must(t, w.st.Users.Create(ctx, store.User{ID: "adm", Email: "a@b.c", Name: "A", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}))
	w.fake.RunID = "c1"
	w.fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}}}
	w.fake.Digests = map[string]string{"nginx:1": "sha256:n1"}
	st, err := w.st.Stacks.Get(ctx, w.stack)
	must(t, err)
	st.ConfigRepo, st.ConfigBranch = "https://github.com/acme/shop", "main"
	must(t, w.st.Stacks.Update(ctx, st))
	rel := func(sha string) string {
		r, err := w.orch.releases.Create(ctx, w.stack, "test", []release.Pin{{Slug: release.ConfigSlug, Repo: st.ConfigRepo, CommitSHA: sha}})
		must(t, err)
		return r.ID
	}
	j, err := w.orch.Promote(ctx, nil, w.env, rel("c1"))
	must(t, err)
	w.waiting(t, j.ID)
	pg, err := w.orch.HostGrant(ctx, w.stack)
	must(t, err)
	_, err = w.orch.ApproveHostGrant(ctx, w.stack, "adm", pg.Pending, nil)
	must(t, err)
	if j = w.wait(t, j.ID); j.State != job.Done {
		t.Fatalf("first promote = %s %q", j.State, j.Error)
	}
	j, err = w.orch.Promote(ctx, nil, w.env, rel("c2"))
	must(t, err)
	if j = w.wait(t, j.ID); j.State != job.Done {
		t.Fatalf("second promote = %s %q", j.State, j.Error)
	}
	if gs, err := w.orch.ListHostGrants(ctx); err != nil || len(gs) != 0 {
		t.Fatalf("grants after the tile left = %v %v", gs, err)
	}
}

// failRead is a grant store whose reads fail.
type failRead struct{ store.HostGrantStore }

func (failRead) GetByStack(context.Context, string) (store.HostGrant, error) {
	return store.HostGrant{}, errors.New("read failed")
}

// dropRig is a stack with tile "mon" in dev (w.env) and in a second static
// env, the grant holding the given lines.
func dropRig(t *testing.T, devices string, lines ...string) (*world, Tile, store.HostGrant) {
	t.Helper()
	return dropRigWith(t, nil, devices, lines...)
}

func dropRigWith(t *testing.T, opts []Option, devices string, lines ...string) (*world, Tile, store.HostGrant) {
	t.Helper()
	w := newWorld(t, opts...)
	ctx := context.Background()
	must(t, w.st.Environments.Create(ctx, store.Environment{
		NodeID: storetest.Controller(t, w.st).ID,
		ID:     "prod", StackID: w.stack, Name: "prod", Slug: "prod", Type: "static", Settings: "{}",
		Network: "np", FromKind: "branch", FromBranch: "main", CreatedAt: time.Now(),
	}))
	dev := w.tile(t, "mon", false)
	other := dev
	other.ID, other.EnvironmentID = "mon-prod", "prod"
	other.Devices = devices
	must(t, w.st.Tiles.Create(ctx, other))
	now := time.Now()
	must(t, w.st.Users.Create(ctx, store.User{ID: "adm", Email: "a@b.c", Name: "A", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}))
	row := store.HostGrant{
		ID: "g1", StackID: w.stack, Lines: strings.Join(lines, "\n"), ApprovedBy: "adm",
		CreatedAt: time.Now().Add(-time.Hour).UTC().Truncate(time.Second),
	}
	must(t, w.st.HostGrants.Create(ctx, row))
	return w, dev, row
}

func TestDropTileGrantKeepsLinesSurvivorAsks(t *testing.T) {
	t.Parallel()
	w, dev, row := dropRig(t, "/dev/dri", "mon device:/dev/dri")
	must(t, w.orch.dropTileGrant(context.Background(), dev))
	w.orch.vipAsync.Wait()
	got, err := w.st.HostGrants.GetByStack(context.Background(), w.stack)
	must(t, err)
	if got != row {
		t.Fatalf("row rewritten: %+v, was %+v", got, row)
	}
}

func TestDropTileGrantCutsOnlyExtraLines(t *testing.T) {
	t.Parallel()
	w, dev, row := dropRig(t, "/dev/dri", "mon device:/dev/dri", "mon device:/dev/kvm", "other lan:1.2.3.4:5")
	must(t, w.orch.dropTileGrant(context.Background(), dev))
	w.orch.vipAsync.Wait()
	got, err := w.st.HostGrants.GetByStack(context.Background(), w.stack)
	must(t, err)
	if got.ID != row.ID || got.ApprovedBy != "adm" || !got.CreatedAt.Equal(row.CreatedAt) ||
		got.Lines != "mon device:/dev/dri\nother lan:1.2.3.4:5" {
		t.Fatalf("row = %+v", got)
	}
}

func TestDropTileGrantReadErrorAborts(t *testing.T) {
	t.Parallel()
	w, dev, row := dropRigWith(t, []Option{withSetup(func(o *Orchestrator) {
		o.hostgrant = hostgrant.New(failRead{o.store.HostGrants})
	})}, "/dev/dri", "mon device:/dev/kvm")
	if err := w.orch.dropTileGrant(context.Background(), dev); err == nil {
		t.Fatal("read error swallowed")
	}
	got, err := w.st.HostGrants.GetByStack(context.Background(), w.stack)
	must(t, err)
	if got != row {
		t.Fatalf("grant touched: %+v", got)
	}
}

// noSrc drops the source lines a grant binds to a tile's image and command.
func noSrc(lines []string) []string {
	return slices.DeleteFunc(slices.Clone(lines), func(l string) bool { return strings.Contains(l, " src:") })
}

// askNoSrc is an approval text without its source items.
func askNoSrc(s string) string {
	rest, ok := strings.CutPrefix(s, "elevated access: ")
	if !ok {
		return s
	}
	return "elevated access: " + strings.Join(noSrc(strings.Split(rest, ", ")), ", ")
}

// widenRig is a world with an admin, a running fake and a tile "mon".
func widenRig(t *testing.T) (*world, Tile) {
	t.Helper()
	w := newWorld(t)
	ctx := context.Background()
	now := time.Now()
	must(t, w.st.Users.Create(ctx, store.User{ID: "adm", Email: "a@b.c", Name: "A", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}))
	w.fake.RunID = "c1"
	w.fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}}}
	return w, w.tile(t, "mon", false)
}

// noInternet reads the rule input the firewall is built from.
func (w *world) noInternet(t *testing.T, tl Tile) bool {
	t.Helper()
	ctx := context.Background()
	tl, err := w.orch.tiles.Get(ctx, tl.ID)
	must(t, err)
	e, err := w.orch.envs.Get(ctx, tl.EnvironmentID)
	must(t, err)
	g, err := w.orch.hostgrant.Of(ctx, tl.StackID)
	must(t, err)
	none, err := w.orch.tileNoInternet(ctx, tl, e, g)
	must(t, err)
	return none
}

// A new tile may not be created open over a none default by a non-admin; an
// admin may.
func TestCreateTileOpenOverNone(t *testing.T) {
	t.Parallel()
	w, tl := widenRig(t)
	ctx := context.Background()
	must(t, w.orch.settings.SetDefaults(ctx, map[string]string{"internet": "none"}))
	n := Tile{StackID: tl.StackID, EnvironmentID: tl.EnvironmentID, Name: "new", Kind: "image", ImageRef: "nginx:1", ContainerPort: 80, Internet: "open"}
	if _, err := w.orch.CreateTile(WithActor(ctx, "", ""), n); !errors.Is(err, errs.ErrRefused) {
		t.Fatalf("non-admin create open = %v, want refused", err)
	}
	if _, err := w.orch.CreateTile(WithActor(ctx, "adm", ""), n); err != nil {
		t.Fatalf("admin create open: %v", err)
	}
}

// A tile open over the server's none parks its deploy on internet:open; the
// approval releases it and lifts the rule, a revoke closes it again at once.
func TestInternetOpenParksApprovesRevokes(t *testing.T) {
	t.Parallel()
	w, tl := widenRig(t)
	ctx := context.Background()
	must(t, w.orch.settings.SetDefaults(ctx, map[string]string{"internet": "none"}))
	tl.Internet = "open"
	must(t, w.st.Tiles.Update(ctx, tl)) // a file or an old row; the panel refuses a non-admin
	if !w.noInternet(t, tl) {
		t.Fatal("open over none is open before approval")
	}

	j, err := w.orch.Deploy(ctx, tl.ID)
	must(t, err)
	if j = w.waiting(t, j.ID); j.State != job.Waiting || j.WaitingParam == nil || *j.WaitingParam != "elevated access: mon internet:open" {
		t.Fatalf("deploy = %s %v %q", j.State, j.WaitingParam, j.Error)
	}
	if len(w.fake.Specs) != 0 {
		t.Fatal("a container started before approval")
	}
	g, err := w.orch.HostGrant(ctx, w.stack)
	must(t, err)
	if _, err = w.orch.ApproveHostGrant(ctx, w.stack, "adm", g.Pending, nil); err != nil {
		t.Fatal(err)
	}
	if j = w.wait(t, j.ID); j.State != job.Done {
		t.Fatalf("approved deploy = %s %q", j.State, j.Error)
	}
	if w.noInternet(t, tl) {
		t.Fatal("approved open is still cut off")
	}
	must(t, w.orch.RevokeHostGrant(ctx, w.stack, "mon", "adm"))
	if !w.noInternet(t, tl) {
		t.Fatal("revoked open is not cut off")
	}
}

// A server admin's own open is granted in the same call: the deploy it starts
// does not park. A default that opens tiles grants them too.
func TestAdminOpenIsGrantedOnTheSpot(t *testing.T) {
	t.Parallel()
	w, tl := widenRig(t)
	ctx := WithActor(context.Background(), "adm", "")
	must(t, w.orch.settings.SetDefaults(ctx, map[string]string{"internet": "none"}))
	_, _, err := w.orch.UpdateTile(ctx, tl.ID, func(t *Tile) error { t.Internet = "open"; return nil })
	must(t, err)
	if g, _ := w.orch.HostGrant(ctx, w.stack); !slices.Equal(g.Lines, []string{"mon internet:open"}) || g.ApprovedBy != "adm" {
		t.Fatalf("grant = %+v", g)
	}
	if w.noInternet(t, tl) {
		t.Fatal("the admin's open is cut off")
	}

	// the other way: the server default is none, the stack opens its tiles
	other := w.tile(t, "web", false)
	if !w.noInternet(t, other) {
		t.Fatal("a silent tile under server none is open")
	}
	_, err = w.orch.SetStackSettings(ctx, w.stack, `{"internet":"open"}`)
	must(t, err)
	if w.noInternet(t, other) {
		t.Fatal("a stack default an admin opened is cut off")
	}
	if g, _ := w.orch.HostGrant(ctx, w.stack); !slices.Equal(g.Lines, []string{"mon internet:open", "web internet:open"}) {
		t.Fatalf("grant = %v", g.Lines)
	}
}

// A domain set to direct under the proxy setting parks the deploy on its host
// and path. Until it is approved the proxy builds it as proxy; approved, as
// direct; revoked, as proxy at once. The line follows a rename and goes with a
// removal.
func TestDirectDomainParksApprovesRevokes(t *testing.T) {
	t.Parallel()
	w, tl := widenRig(t)
	ctx := context.Background()
	d, err := w.orch.AttachDomain(ctx, tl.ID, DomainSpec{Host: "ops.acme.dev", Path: "/hooks", Extras: DomainExtras{Through: "direct"}})
	must(t, err) // the server still sends sites direct: no ask
	must(t, w.orch.settings.Set(ctx, "trusted_proxies", "10.0.0.0/8"))
	must(t, w.orch.settings.Set(ctx, "sites_through", "proxy"))
	guarded := func() bool {
		t.Helper()
		must(t, w.orch.SyncProxy(ctx))
		return strings.Contains(w.lastPush(), "remote_ip")
	}
	if !guarded() {
		t.Fatal("an unapproved direct domain is served direct")
	}

	j, err := w.orch.Deploy(ctx, tl.ID)
	must(t, err)
	if j = w.waiting(t, j.ID); j.State != job.Waiting || j.WaitingParam == nil || *j.WaitingParam != "elevated access: mon direct:ops.acme.dev/hooks" {
		t.Fatalf("deploy = %s %v %q", j.State, j.WaitingParam, j.Error)
	}
	g, err := w.orch.HostGrant(ctx, w.stack)
	must(t, err)
	if _, err = w.orch.ApproveHostGrant(ctx, w.stack, "adm", g.Pending, nil); err != nil {
		t.Fatal(err)
	}
	if j = w.wait(t, j.ID); j.State != job.Done {
		t.Fatalf("approved deploy = %s %q", j.State, j.Error)
	}
	if strings.Contains(w.lastPush(), "remote_ip") {
		t.Fatal("approving did not push the proxy")
	}
	if guarded() {
		t.Fatal("an approved direct domain is still guarded")
	}

	// a non-admin's path change drops the line: the new path asks again
	s, err := specOf(d)
	must(t, err)
	s.Path = "/hooks2"
	d, err = w.orch.UpdateDomain(ctx, d.ID, s)
	must(t, err)
	g, _ = w.orch.HostGrant(ctx, w.stack)
	if len(g.Lines) != 0 {
		t.Fatalf("lines after the path change = %v, want the old line dropped", g.Lines)
	}
	if !guarded() {
		t.Fatal("a moved path is served direct without approval")
	}
	j, err = w.orch.Deploy(ctx, tl.ID)
	must(t, err)
	if j = w.waiting(t, j.ID); j.WaitingParam == nil || *j.WaitingParam != "elevated access: mon direct:ops.acme.dev/hooks2" {
		t.Fatalf("the new path does not ask: %s %v", j.State, j.WaitingParam)
	}
	// granted again by a server admin's own save; removing the row drops it
	adm := WithActor(ctx, "adm", "")
	s.Path = "/hooks3"
	d, err = w.orch.UpdateDomain(adm, d.ID, s)
	must(t, err)
	if g, _ = w.orch.HostGrant(ctx, w.stack); !slices.Equal(g.Lines, []string{"mon direct:ops.acme.dev/hooks3"}) || g.ApprovedBy != "adm" {
		t.Fatalf("an admin's save did not grant: %+v", g)
	}
	must(t, w.orch.DetachDomain(ctx, d.ID))
	if g, _ = w.orch.HostGrant(ctx, w.stack); g.Granted {
		t.Fatalf("a removed domain kept its line: %v", g.Lines)
	}
}

// Flipping sites_through to proxy as an admin grants the rows already set to
// direct, in the admin's name.
func TestSitesThroughProxyGrantsDirectRows(t *testing.T) {
	t.Parallel()
	w, tl := widenRig(t)
	ctx := WithActor(context.Background(), "adm", "")
	_, err := w.orch.AttachDomain(ctx, tl.ID, DomainSpec{Host: "ops.acme.dev", Extras: DomainExtras{Through: "direct"}})
	must(t, err)
	must(t, w.orch.SetSettings(ctx, map[string]string{"trusted_proxies": "10.0.0.0/8", "sites_through": "proxy"}))
	if g, _ := w.orch.HostGrant(ctx, w.stack); !slices.Equal(g.Lines, []string{"mon direct:ops.acme.dev"}) || g.ApprovedBy != "adm" {
		t.Fatalf("grant = %+v", g)
	}
	if strings.Contains(w.lastPush(), "remote_ip") {
		t.Fatal("the granted row is guarded after the flip")
	}
}

// A PR env asks for nothing and runs with the tighter value: a tile open over
// the server's none stays cut off even when the stack's grant holds the line.
func TestPREnvInternetStaysTight(t *testing.T) {
	t.Parallel()
	w, _ := widenRig(t)
	ctx := context.Background()
	w.fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy", Networks: map[string]string{"n7": "10.0.0.6"}}}
	must(t, w.orch.settings.SetDefaults(ctx, map[string]string{"internet": "none"}))
	must(t, w.st.Environments.Create(ctx, store.Environment{
		NodeID: storetest.Controller(t, w.st).ID,
		ID:     "pr7", StackID: w.stack, Name: "pr-7", Slug: "pr-7", Type: "ephemeral", Settings: "{}",
		Network: "n7", FromKind: "branch", FromBranch: "feat", CreatedAt: time.Now(),
	}))
	tl, err := w.orch.CreateTile(ctx, Tile{StackID: w.stack, EnvironmentID: "pr7", Name: "mon", Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80})
	must(t, err)
	tl.Internet = "open"
	must(t, w.st.Tiles.Update(ctx, tl))
	_, err = w.orch.hostgrant.Approve(ctx, w.stack, "adm", hostgrant.Set{Lines: []string{"mon internet:open"}})
	must(t, err)
	if !w.noInternet(t, tl) {
		t.Fatal("a PR env tile runs open on the stack's grant")
	}
	j, err := w.orch.Deploy(ctx, tl.ID)
	must(t, err)
	if j = w.wait(t, j.ID); j.State != job.Done {
		t.Fatalf("a PR env deploy = %s %q, want it to run, not park or fail", j.State, j.Error)
	}
}

// A server file that sets sites_through=proxy, applied on an admin's approval,
// grants the rows already set to direct, as the panel save does.
func TestServerFileSitesThroughProxyGrantsDirectRows(t *testing.T) {
	t.Parallel()
	w, tl := widenRig(t)
	ctx := WithActor(context.Background(), "adm", "")
	_, err := w.orch.AttachDomain(ctx, tl.ID, DomainSpec{Host: "ops.acme.dev", Extras: DomainExtras{Through: "direct"}})
	must(t, err)
	pl, err := w.orch.PlanServerFile(ctx, []byte("version: 1\nsettings:\n  trusted_proxies: 10.0.0.0/8\n  sites_through: proxy\n"))
	must(t, err)
	j, err := w.orch.ApproveServerPlan(ctx, pl.ID, ApproveOpts{ApproverID: "adm", Confirm: true})
	must(t, err)
	if j = w.wait(t, j.ID); j.State != job.Done {
		t.Fatalf("apply = %s %q", j.State, j.Error)
	}
	if g, _ := w.orch.HostGrant(ctx, w.stack); !slices.Equal(g.Lines, []string{"mon direct:ops.acme.dev"}) || g.ApprovedBy != "adm" {
		t.Fatalf("grant = %+v", g)
	}
}

// A stack-file apply that renames or removes a domain takes its direct line
// with it in the same apply.
func TestPromoteDomainChangeTrimsDirectLine(t *testing.T) {
	t.Parallel()
	w := newWorld(t, withSetup(func(o *Orchestrator) {
		o.promote.Config = func(_ context.Context, _ store.Stack, sha string, _ io.Writer) ([]byte, promote.Fetcher, error) {
			dom := map[string]string{
				"c1": "      domains:\n        - host: a.acme.dev\n          proxy:\n            through: direct\n",
				"c2": "      domains:\n        - host: b.acme.dev\n          proxy:\n            through: direct\n",
				"c3": "",
			}[sha]
			return []byte("version: 1\nstack: shop\nladder: [dev]\nhead: main\nbase:\n  tiles:\n    mon:\n      image: nginx:1\n      port: 80\n" + dom), nil, nil
		}
	}))
	ctx := context.Background()
	now := time.Now()
	must(t, w.st.Users.Create(ctx, store.User{ID: "adm", Email: "a@b.c", Name: "A", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}))
	w.fake.RunID = "c1"
	w.fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}}}
	w.fake.Digests = map[string]string{"nginx:1": "sha256:n1"}
	must(t, w.orch.settings.Set(ctx, "trusted_proxies", "10.0.0.0/8"))
	must(t, w.orch.settings.Set(ctx, "sites_through", "proxy"))
	st, err := w.st.Stacks.Get(ctx, w.stack)
	must(t, err)
	st.ConfigRepo, st.ConfigBranch = "https://github.com/acme/shop", "main"
	must(t, w.st.Stacks.Update(ctx, st))
	run := func(sha string) {
		t.Helper()
		r, err := w.orch.releases.Create(ctx, w.stack, "test", []release.Pin{{Slug: release.ConfigSlug, Repo: st.ConfigRepo, CommitSHA: sha}})
		must(t, err)
		j, err := w.orch.Promote(ctx, nil, w.env, r.ID)
		must(t, err)
		if j = w.waiting(t, j.ID); j.State == job.Waiting {
			pg, err := w.orch.HostGrant(ctx, w.stack)
			must(t, err)
			_, err = w.orch.ApproveHostGrant(ctx, w.stack, "adm", pg.Pending, nil)
			must(t, err)
		}
		if j = w.wait(t, j.ID); j.State != job.Done {
			t.Fatalf("promote %s = %s %q", sha, j.State, j.Error)
		}
	}
	lines := func() []string {
		g, err := w.orch.HostGrant(ctx, w.stack)
		must(t, err)
		return g.Lines
	}
	run("c1")
	if l := lines(); !slices.Equal(l, []string{"mon direct:a.acme.dev"}) {
		t.Fatalf("after c1 = %v", l)
	}
	run("c2")
	if l := lines(); !slices.Equal(l, []string{"mon direct:b.acme.dev"}) {
		t.Fatalf("after the rename = %v", l)
	}
	run("c3")
	if l := lines(); len(l) != 0 {
		t.Fatalf("after the removal = %v", l)
	}
}

// A revoke whose proxy push fails says so: the grant is gone, but the proxy
// may still serve the old direct rule until the next sync repairs it.
func TestRevokeReportsProxySyncFailure(t *testing.T) {
	t.Parallel()
	var fail atomic.Bool
	w := newWorld(t, WithProxy(func(context.Context, json.RawMessage) error {
		if fail.Load() {
			return errors.New("proxy down")
		}
		return nil
	}))
	ctx := context.Background()
	now := time.Now()
	must(t, w.st.Users.Create(ctx, store.User{ID: "adm", Email: "a@b.c", Name: "A", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}))
	tl := w.tile(t, "mon", false)
	_, err := w.orch.AttachDomain(ctx, tl.ID, DomainSpec{Host: "ops.acme.dev", Path: "/hooks", Extras: DomainExtras{Through: "direct"}})
	must(t, err)
	must(t, w.orch.grantLines(ctx, w.stack, "adm", hostgrant.Set{Lines: []string{"mon direct:ops.acme.dev/hooks"}}))
	fail.Store(true)
	err = w.orch.RevokeHostGrant(ctx, w.stack, "mon", "adm")
	if err == nil || !strings.Contains(err.Error(), "proxy down") {
		t.Fatalf("revoke = %v, want the proxy failure", err)
	}
	if g, _ := w.orch.HostGrant(ctx, w.stack); len(g.Lines) != 0 {
		t.Errorf("the grant stayed: %v", g.Lines)
	}
}

// An admin's rename of an auto host carries the direct approval to the new
// host: nothing is left pending.
func TestAutoHostRenameKeepsDirectGrant(t *testing.T) {
	t.Parallel()
	w, tl := widenRig(t)
	ctx := context.Background()
	must(t, w.orch.domainres.SeedInstance(ctx, "example.com"))
	d, err := w.orch.AttachDomain(ctx, tl.ID, DomainSpec{Auto: true, Extras: DomainExtras{Through: "direct"}})
	must(t, err)
	must(t, w.orch.settings.Set(ctx, "trusted_proxies", "10.0.0.0/8"))
	must(t, w.orch.settings.Set(ctx, "sites_through", "proxy"))
	_, err = w.orch.hostgrant.Approve(ctx, w.stack, "adm", hostgrant.Set{Lines: []string{"mon direct:" + d.Host}})
	must(t, err)
	_, _, err = w.orch.RenameStack(ctx, w.stack, "store")
	must(t, err)
	nd, err := w.orch.domains.Get(ctx, d.ID)
	must(t, err)
	if nd.Host == d.Host {
		t.Fatalf("host did not move: %s", nd.Host)
	}
	g, err := w.orch.HostGrant(ctx, w.stack)
	must(t, err)
	if !slices.Equal(g.Lines, []string{"mon direct:" + nd.Host}) || len(g.Pending) != 0 {
		t.Fatalf("grant = %v pending %v, want the line on %s", g.Lines, g.Pending, nd.Host)
	}
}
