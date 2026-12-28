package service

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func verdictPut(t *testing.T, w *world, volID string, r volVerdict) volVerdict {
	t.Helper()
	r, err := setVolVerdict(context.Background(), w.st.Settings, volID, r)
	must(t, err)
	return r
}

func verdictPerson() context.Context { return WithActor(context.Background(), "u1", "") }

func verdictHealthy(w *world) {
	w.fake.RunDetail = &docker.Detail{Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.7"}}
}

// verdictRefused wants j failed by the record on volume a, with nothing made.
func verdictRefused(t *testing.T, w *world, j Job) {
	t.Helper()
	got := w.ended(t, j.ID)
	said := strings.Contains(got.Error, "data of a") || strings.Contains(got.Error, "a still waits")
	if got.State != job.Failed || !said {
		t.Errorf("job = %s %q, want refused", got.State, got.Error)
	}
	if n := w.calls("Create"); n != 0 {
		t.Errorf("containers created = %d, want none", n)
	}
}

func TestVerdictDeployPressedWhileTheRestoreIsQueuedStartsNothing(t *testing.T) {
	t.Parallel()
	w, api, a, _, run := restoreWorld(t)
	ctx := context.Background()
	verdictHealthy(w)
	verdictSet(t, w.st, a.ID, volWaiting)
	w.orch.SetUpgradeHeld(true)
	r, err := w.orch.RestoreBackup(ctx, nil, run.ID, a.ID, a.ID)
	must(t, err)
	d, err := w.orch.Deploy(verdictPerson(), api.ID)
	must(t, err)
	local, err := w.orch.localDest(ctx)
	must(t, err)
	must(t, os.Remove(filepath.Join(local.Endpoint, run.ObjectKey))) // the download fails
	w.orch.SetUpgradeHeld(false)
	if got := w.ended(t, r.ID); got.State != job.Failed {
		t.Fatalf("restore = %s %s", got.State, got.Error)
	}
	verdictRefused(t, w, d)
}

func TestVerdictPersonDeploysAfterAFailedRestore(t *testing.T) {
	t.Parallel()
	for state, after := range map[volState]volState{volWaiting: "", volIncomplete: volIncomplete} {
		t.Run(string(state), func(t *testing.T) {
			t.Parallel()
			w, api, a, _, _ := restoreWorld(t)
			verdictHealthy(w)
			verdictSet(t, w.st, a.ID, state)
			d, err := w.orch.Deploy(verdictPerson(), api.ID)
			must(t, err)
			if got := w.ended(t, d.ID); got.State != job.Done {
				t.Fatalf("deploy = %s %q", got.State, got.Error)
			}
			if got := verdictState(t, w.st, a.ID); got != after {
				t.Errorf("record after = %q, want %q", got, after)
			}
		})
	}
}

func TestVerdictDeployQueuedBeforeANewRecordIsRefused(t *testing.T) {
	t.Parallel()
	w, api, a, _, _ := restoreWorld(t)
	verdictHealthy(w)
	verdictSet(t, w.st, a.ID, volWaiting)
	w.orch.SetUpgradeHeld(true)
	d, err := w.orch.Deploy(verdictPerson(), api.ID)
	must(t, err)
	verdictPut(t, w, a.ID, volVerdict{State: volIncomplete}) // the restore after it
	w.orch.SetUpgradeHeld(false)
	verdictRefused(t, w, d)
}

func TestVerdictNobodysJobsAreRefused(t *testing.T) {
	t.Parallel()
	for _, state := range []volState{volWaiting, volIncomplete} {
		for name, queue := range map[string]func(t *testing.T, w *world, api Tile) Job{
			"automatic": func(t *testing.T, w *world, api Tile) Job {
				j, err := w.orch.Deploy(context.Background(), api.ID)
				must(t, err)
				return j
			},
			"cascade": func(t *testing.T, w *world, api Tile) Job {
				j, err := w.orch.Deploy(context.WithValue(verdictPerson(), cascadeKey{}, true), api.ID)
				must(t, err)
				return j
			},
			"rebuild": func(t *testing.T, w *world, api Tile) Job {
				j, err := w.orch.deployAfter(verdictPerson(), api.ID, "", nil)
				must(t, err)
				return j
			},
			"push": func(t *testing.T, w *world, _ Tile) Job {
				return w.startPromote(t, "    api:\n      image: busybox:1\n")
			},
			"cron": func(t *testing.T, w *world, api Tile) Job {
				c, err := w.orch.CreateTile(context.Background(), Tile{
					StackID: w.stack, EnvironmentID: w.env, Name: "nightly",
					Kind: tile.Cron, Schedule: "0 3 * * *", ImageRef: "busybox:1",
				})
				must(t, err)
				vs, err := w.st.Volumes.ListByScope(context.Background(), "env", w.env)
				must(t, err)
				for _, v := range vs {
					if v.Slug == "a" {
						w.mounted(t, c, v)
					}
				}
				j, _, err := w.orch.queueRun(context.Background(), c.ID, "schedule")
				must(t, err)
				return j
			},
		} {
			t.Run(string(state)+" "+name, func(t *testing.T) {
				t.Parallel()
				w, api, a, _, _ := restoreWorld(t)
				verdictHealthy(w)
				verdictSet(t, w.st, a.ID, state)
				verdictRefused(t, w, queue(t, w, api))
			})
		}
	}
}

func TestVerdictWaitingDumpLetsOnlyTheEngineStart(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	pg, m, v := w.pg(t, "pg")
	slice, api := w.tile(t, "ordersdb", false), w.tile(t, "api", true)
	p := store.Provision{
		ID: uuid.NewString(), TileID: slice.ID, InstanceID: m.ID,
		DBName: "shop_dev_orders", DBUser: "shop_dev_orders", CreatedAt: time.Now(),
	}
	must(t, w.st.Provisions.Create(ctx, p))
	must(t, w.st.Bindings.Create(ctx, store.Binding{
		ID: uuid.NewString(), ProvisionID: p.ID, ConsumerTileID: api.ID, Access: "write",
		DBUser: "shop_dev_orders_api", Outputs: "{}", CreatedAt: time.Now(),
	}))
	verdictPut(t, w, v.ID, volVerdict{State: volWaiting, Dump: true})
	jctx := withRanFirst(ctx, time.Now())
	if err := w.orch.runGateTile(jctx, pg.ID); err != nil {
		t.Errorf("engine = %v", err)
	}
	if err := w.orch.runGateTile(jctx, api.ID); err == nil {
		t.Error("the consumer passed the gate")
	}
	if err := w.orch.runGateEnv(jctx, w.env); err == nil {
		t.Error("the env passed the gate")
	}
}

func TestVerdictEnvSyncAcceptsOnlyForAPerson(t *testing.T) {
	t.Parallel()
	w, _, a, _, _ := restoreWorld(t)
	ctx := context.Background()
	verdictHealthy(w)
	verdictSet(t, w.st, a.ID, volIncomplete)
	w.orch.SetUpgradeHeld(true) // run by hand below: a sync of an env onto itself
	for name, c := range map[string]struct {
		ctx  context.Context
		want bool
	}{"nobody": {ctx, true}, "a person": {verdictPerson(), false}} {
		j, err := w.orch.enqueue(c.ctx, kindEnvSync, envSyncJob{EnvID: w.env, FromID: w.env}, w.env)
		must(t, err)
		row, err := w.st.Jobs.Get(ctx, j.ID)
		must(t, err)
		err = w.orch.handlers()[kindEnvSync](ctx, &jobs.Run{Job: row, Log: io.Discard})
		if got := err != nil && strings.Contains(err.Error(), "data of a"); got != c.want {
			t.Errorf("env sync by %s refused = %v (%v), want %v", name, got, err, c.want)
		}
	}
}

func TestVerdictPromoteAcceptsOnlyForAPerson(t *testing.T) {
	t.Parallel()
	w, _, a, _, _ := restoreWorld(t)
	verdictHealthy(w)
	verdictSet(t, w.st, a.ID, volIncomplete)
	refused := func(j Job) bool {
		return strings.Contains(w.ended(t, j.ID).Error, "data of a")
	}
	// last: the file drops the mount
	first := w.startPromote(t, "    api:\n      image: busybox:1\n")
	if !refused(first) {
		t.Error("an automatic promote was not refused")
	}
	var p promoteJob
	must(t, json.Unmarshal([]byte(first.Payload), &p))
	byHand, err := w.orch.Promote(verdictPerson(), nil, w.env, p.ReleaseID)
	must(t, err)
	if refused(byHand) {
		t.Error("a person's promote was refused")
	}
}

func TestVerdictWritingRefusesAPerson(t *testing.T) {
	t.Parallel()
	w, api, a, _, _ := restoreWorld(t)
	verdictHealthy(w)
	verdictSet(t, w.st, a.ID, volWriting)
	d, err := w.orch.Deploy(verdictPerson(), api.ID)
	if err != nil {
		return // refused at the button
	}
	if got := w.ended(t, d.ID); got.State != job.Failed || w.calls("Create") != 0 {
		t.Errorf("deploy = %s %q, %d creates", got.State, got.Error, w.calls("Create"))
	}
}

func TestVerdictAcceptedJobPassesAfterAPanelRestart(t *testing.T) {
	t.Parallel()
	w, api, a, _, _ := restoreWorld(t)
	verdictHealthy(w)
	verdictSet(t, w.st, a.ID, volIncomplete)
	w.orch.SetUpgradeHeld(true)
	d, err := w.orch.Deploy(verdictPerson(), api.ID)
	must(t, err)
	must(t, w.orch.Close())
	dir := w.orch.cfg.DataDir
	o, err := New(Config{DataDir: dir, SecretsKey: testKey, Conntrack: dir + "/nf_conntrack"},
		WithDocker(w.fake), WithVIP(vipStub{}),
		WithProxy(func(context.Context, json.RawMessage) error { return nil }))
	must(t, err)
	t.Cleanup(func() { _ = o.Close() })
	w.orch = o
	if got := w.ended(t, d.ID); got.State != job.Done {
		t.Errorf("deploy = %s %q", got.State, got.Error)
	}
}

func TestVerdictProblemTextOfEachIncompleteKind(t *testing.T) {
	t.Parallel()
	where := "a in acme/shop/dev"
	for name, c := range map[string]struct {
		r    volVerdict
		want string
	}{
		"restore":     {volVerdict{State: volIncomplete}, "The restore of " + where + " failed part way. Its data is incomplete. Restore it again before you start api."},
		"from backup": {volVerdict{State: volIncomplete, FromBackup: true}, where + " was restored from a backup of incomplete data. Restore an older backup before you start api."},
		"wipe":        {volVerdict{State: volIncomplete, Wipe: true}, "The wipe of " + where + " failed part way. Its data is incomplete. Wipe it again, or restore it before you start api."},
		"waiting":     {volVerdict{State: volWaiting}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w, _, a, _, _ := restoreWorld(t)
			verdictPut(t, w, a.ID, c.r)
			w.orch.restoreProblem(context.Background(), a.ID)
			p := restoreProblem(t, w.orch, a)
			if c.want == "" && p != nil || c.want != "" && (p == nil || p.Message != c.want) {
				t.Errorf("problem = %+v, want %q", p, c.want)
			}
		})
	}
}

type startHook struct {
	*dockerfake.Fake
	on *func()
}

func (s startHook) Start(ctx context.Context, id string) error {
	if *s.on != nil {
		(*s.on)()
	}
	return s.Fake.Start(ctx, id)
}

func TestVerdictStartClearsOnlyTheRevItAccepted(t *testing.T) {
	t.Parallel()
	for name, rewrite := range map[string]bool{"same record": false, "a new one while it ran": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			on := new(func())
			d := startHook{Fake: dockerfake.New(), on: on}
			d.Details = map[string]docker.Detail{installspec.ProxyName: {}}
			w := newWorld(t, WithDocker(d))
			w.fake = d.Fake
			api := w.tile(t, "api", true)
			a := w.plain(t, "a")
			w.mounted(t, api, a)
			w.fake.Locked(func() { w.fake.Containers[len(w.fake.Containers)-1].State = "exited" })
			verdictSet(t, w.st, a.ID, volWaiting)
			want := volState("")
			if rewrite {
				want = volWaiting
				*on = func() { verdictSet(t, w.st, a.ID, volWaiting) }
			}
			j, err := w.orch.StartTile(verdictPerson(), api.ID)
			must(t, err)
			if got := w.ended(t, j.ID); got.State != job.Done {
				t.Fatalf("start = %s %q", got.State, got.Error)
			}
			if got := verdictState(t, w.st, a.ID); got != want {
				t.Errorf("record = %q, want %q", got, want)
			}
		})
	}
}

// A manual run clears nothing, and a job run by the queue keeps the revs.
func TestVerdictManualRunClearsNothing(t *testing.T) {
	t.Parallel()
	w, api, a, _, _ := restoreWorld(t)
	verdictSet(t, w.st, a.ID, volWaiting)
	b, err := json.Marshal(runJob{TileID: api.ID})
	must(t, err)
	j := store.Job{Payload: string(b), CreatedAt: time.Now().Add(time.Hour), ActorID: "u1"}
	_ = w.orch.handlers()[kindRun](context.Background(), &jobs.Run{Job: j, Log: io.Discard})
	if got := verdictState(t, w.st, a.ID); got != volWaiting {
		t.Errorf("record = %q", got)
	}
}
