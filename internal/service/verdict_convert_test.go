package service

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// convWorld holds the job rows an older panel leaves behind.
type convWorld struct {
	*world
	api  Tile
	vol  store.Volume
	base time.Time
}

func newConvWorld(t *testing.T) *convWorld {
	t.Helper()
	w := newWorld(t)
	w.orch.SetUpgradeHeld(true) // the queued rows stay queued
	return &convWorld{world: w, api: w.tile(t, "api", false), vol: w.plain(t, "a"), base: time.Now().Add(-time.Hour)}
}

func (c *convWorld) at(min int) time.Time { return c.base.Add(time.Duration(min) * time.Minute) }

func (c *convWorld) insert(t *testing.T, kind, state, payload, lock string, min int) string {
	t.Helper()
	id, at := uuid.NewString(), c.at(min)
	j := store.Job{
		ID: id, Kind: kind, State: state, Payload: payload,
		LockSet: store.StringList{lock}, CreatedAt: at, StartedAt: &at,
	}
	if job.Terminal(state) {
		j.FinishedAt = &at
	}
	must(t, c.st.Jobs.Create(context.Background(), j))
	return id
}

// restore is a restore row of v; mark is the half_written value, "" for none.
func (c *convWorld) restore(t *testing.T, v store.Volume, state, mark, runID string, min int) string {
	t.Helper()
	p := `{"target_volume_id":"` + v.ID + `","run_id":"` + runID + `"`
	if mark != "" {
		p += `,"half_written":` + mark
	}
	return c.insert(t, string(kindRestore), state, p+"}", "volume:"+v.ID, min)
}

func (c *convWorld) deploy(t *testing.T, state string, min int, restores ...string) {
	t.Helper()
	p := `{"tile_id":"` + c.api.ID + `"`
	if len(restores) > 0 {
		p += `,"restores":["` + restores[0] + `"]`
	}
	c.insert(t, string(kindDeploy), state, p+"}", c.api.ID, min)
}

// backup is a done backup of the volume made at min.
func (c *convWorld) backup(t *testing.T, min int) string {
	t.Helper()
	r := c.archived(t, c.vol)
	r.ID, r.CreatedAt, r.ObjectKey = uuid.NewString(), c.at(min), r.ObjectKey+uuid.NewString()
	must(t, c.st.BackupRuns.Create(context.Background(), r))
	return r.ID
}

// convert is a first boot: newer code may have set the key already.
func (c *convWorld) convert(t *testing.T) {
	t.Helper()
	must(t, c.st.Settings.Delete(context.Background(), volConvertedKey))
	must(t, c.orch.convertVolVerdicts(context.Background()))
}

func (c *convWorld) record(t *testing.T, v store.Volume) (volVerdict, bool) {
	t.Helper()
	r, ok, err := getVolVerdict(context.Background(), c.st.Settings, v.ID)
	must(t, err)
	return r, ok
}

func (c *convWorld) markedBad(t *testing.T, runID string) bool {
	t.Helper()
	bad, err := isBadBackup(context.Background(), c.st.Settings, runID)
	must(t, err)
	return bad
}

func TestVerdictConvertRecords(t *testing.T) {
	t.Parallel()
	// failedRebuild: the restore ended without writing and its deploy was refused
	failedRebuild := func(t *testing.T, c *convWorld, state string) {
		c.deploy(t, state, 2, c.restore(t, c.vol, job.Failed, "", "", 1))
	}
	for name, tc := range map[string]struct {
		rows       func(t *testing.T, c *convWorld)
		want       volState
		fromBackup bool
		since      int // minute, 0 = not checked
	}{
		"failed rebuild": {rows: func(t *testing.T, c *convWorld) { failedRebuild(t, c, job.Failed) }, want: volWaiting, since: 1},
		"deploy queued":  {rows: func(t *testing.T, c *convWorld) { failedRebuild(t, c, job.Queued) }, want: volWaiting},
		"deploy cancelled": {
			rows: func(t *testing.T, c *convWorld) { failedRebuild(t, c, job.Cancelled) }, want: volWaiting,
		},
		"restore still queued": {rows: func(t *testing.T, c *convWorld) {
			c.deploy(t, job.Queued, 2, c.restore(t, c.vol, job.Queued, "", "", 1))
		}, want: volWaiting},
		"deploy replaced": {rows: func(t *testing.T, c *convWorld) { failedRebuild(t, c, job.Superseded) }},
		"deployed since": {rows: func(t *testing.T, c *convWorld) {
			failedRebuild(t, c, job.Failed)
			c.deploy(t, job.Done, 3)
		}},
		"promoted since": {rows: func(t *testing.T, c *convWorld) {
			failedRebuild(t, c, job.Failed)
			c.insert(t, string(kindPromote), job.Done, "{}", c.api.ID, 3)
		}},
		"refused promote, deployed since": {rows: func(t *testing.T, c *convWorld) {
			p := `{"restores":["` + c.restore(t, c.vol, job.Failed, "", "", 1) + `"]}`
			id := c.insert(t, string(kindPromote), job.Failed, p, c.api.ID, 2)
			_, err := c.st.DB().Exec(`UPDATE jobs SET lock_set = ? WHERE id = ?`,
				`["env:`+c.env+`","`+c.api.ID+`"]`, id)
			must(t, err)
			c.deploy(t, job.Done, 3)
		}},
		"payload keys are not columns": {rows: func(t *testing.T, c *convWorld) {
			p := `{"state":"done","kind":"run","restores":["` + c.restore(t, c.vol, job.Failed, "", "", 1) + `"]}`
			c.insert(t, string(kindDeploy), job.Failed, p, c.api.ID, 2)
		}, want: volWaiting},
		"deployed before only": {rows: func(t *testing.T, c *convWorld) {
			c.deploy(t, job.Done, 0)
			failedRebuild(t, c, job.Failed)
		}, want: volWaiting},
		"good restore since": {rows: func(t *testing.T, c *convWorld) {
			failedRebuild(t, c, job.Failed)
			c.restore(t, c.vol, job.Done, "false", "", 3)
		}},
		"good restore, then an untouched failure": {rows: func(t *testing.T, c *convWorld) {
			failedRebuild(t, c, job.Failed)
			c.restore(t, c.vol, job.Done, "false", "", 3)
			c.restore(t, c.vol, job.Failed, "", "", 4)
		}},
		"data in place, app down": {rows: func(t *testing.T, c *convWorld) {
			c.deploy(t, job.Failed, 2, c.restore(t, c.vol, job.Failed, "false", "", 1))
		}},
		"wiped, then an untouched failure": {rows: func(t *testing.T, c *convWorld) {
			c.restore(t, c.vol, job.Failed, `"`+c.at(0).Format(time.RFC3339Nano)+`"`, "", -1)
			failedRebuild(t, c, job.Failed)
		}, want: volWaiting},
		"half written": {rows: func(t *testing.T, c *convWorld) {
			c.restore(t, c.vol, job.Failed, "true", "", 1)
		}, want: volIncomplete, since: 1},
		"cut while running": {rows: func(t *testing.T, c *convWorld) {
			c.restore(t, c.vol, job.Running, "true", "", 1)
		}, want: volIncomplete},
		"restored a bad backup": {rows: func(t *testing.T, c *convWorld) {
			c.restore(t, c.vol, job.Done, "true", "", 1)
		}, want: volIncomplete, fromBackup: true},
		"good after half written": {rows: func(t *testing.T, c *convWorld) {
			c.restore(t, c.vol, job.Failed, "true", "", 1)
			c.restore(t, c.vol, job.Done, "false", "", 2)
		}},
		"incomplete wins over waiting": {rows: func(t *testing.T, c *convWorld) {
			c.restore(t, c.vol, job.Failed, "true", "", 0)
			failedRebuild(t, c, job.Failed)
		}, want: volIncomplete},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newConvWorld(t)
			tc.rows(t, c)
			c.convert(t)
			r, ok := c.record(t, c.vol)
			if ok != (tc.want != "") || r.State != tc.want || r.FromBackup != tc.fromBackup || r.Dump {
				t.Fatalf("record = %v %+v, want %q from backup %v", ok, r, tc.want, tc.fromBackup)
			}
			if tc.since != 0 && r.Since.Sub(c.at(tc.since)).Abs() > time.Second {
				t.Errorf("since = %v, want %v", r.Since, c.at(tc.since))
			}
		})
	}
}

func TestVerdictConvertWaitingForADump(t *testing.T) {
	t.Parallel()
	c := newConvWorld(t)
	_, _, v := c.pg(t, "pg")
	run := c.dumpOf(t, v)
	c.deploy(t, job.Failed, 2, c.restore(t, v, job.Failed, "", run.ID, 1))
	c.convert(t)
	if r, _ := c.record(t, v); r.State != volWaiting || !r.Dump {
		t.Errorf("record = %+v, want waiting with a dump", r)
	}
}

func TestVerdictConvertBadBackups(t *testing.T) {
	t.Parallel()
	c := newConvWorld(t)
	before, during, after := c.backup(t, 0), c.backup(t, 2), c.backup(t, 4)
	c.restore(t, c.vol, job.Failed, "true", "", 1)
	c.restore(t, c.vol, job.Done, "false", "", 3)
	c.convert(t)
	for id, want := range map[string]bool{before: false, during: true, after: false} {
		if got := c.markedBad(t, id); got != want {
			t.Errorf("marked = %v, want %v (before %v during %v)", got, want, id == before, id == during)
		}
	}
}

func TestVerdictConvertWipedVolumeKeepsItsBadBackup(t *testing.T) {
	t.Parallel()
	c := newConvWorld(t)
	old := c.backup(t, 2)
	c.restore(t, c.vol, job.Failed, `"`+c.at(3).Format(time.RFC3339Nano)+`"`, "", 1)
	c.convert(t)
	if r, ok := c.record(t, c.vol); ok {
		t.Errorf("record = %+v, want none", r)
	}
	if !c.markedBad(t, old) {
		t.Error("the backup from before the wipe is not marked")
	}
}

func TestVerdictConvertKeepsAnExistingRecord(t *testing.T) {
	t.Parallel()
	c := newConvWorld(t)
	ctx := context.Background()
	had, err := setVolVerdict(ctx, c.st.Settings, c.vol.ID, volVerdict{State: volWriting})
	must(t, err)
	c.restore(t, c.vol, job.Failed, "true", "", 1)
	c.convert(t)
	if r, _ := c.record(t, c.vol); r.Rev != had.Rev || r.State != volWriting {
		t.Errorf("record = %+v, want the one that was there", r)
	}
}

// A broken record refuses its volume already: it must not stop the boot.
func TestVerdictConvertLeavesABrokenRecord(t *testing.T) {
	t.Parallel()
	c := newConvWorld(t)
	ctx := context.Background()
	other := c.plain(t, "b")
	must(t, c.st.Settings.Set(ctx, volVerdictKey+c.vol.ID, "{"))
	c.restore(t, c.vol, job.Failed, "true", "", 1)
	c.restore(t, other, job.Failed, "true", "", 1)
	c.convert(t)
	if v, _, err := c.st.Settings.Get(ctx, volVerdictKey+c.vol.ID); err != nil || v != "{" {
		t.Errorf("broken row = %q %v", v, err)
	}
	if r, _ := c.record(t, other); r.State != volIncomplete {
		t.Errorf("the other volume = %+v", r)
	}
}

func TestVerdictConvertNothingWritesOnlyTheKey(t *testing.T) {
	t.Parallel()
	c := newConvWorld(t)
	ctx := context.Background()
	c.backup(t, 0)
	must(t, c.st.Settings.Delete(ctx, volConvertedKey))
	before, err := c.st.Settings.All(ctx)
	must(t, err)
	must(t, c.orch.convertVolVerdicts(ctx))
	after, err := c.st.Settings.All(ctx)
	must(t, err)
	if _, ok := after[volConvertedKey]; !ok || len(after) != len(before)+1 {
		t.Errorf("settings rows %d -> %d, key %v", len(before), len(after), ok)
	}
}

func TestVerdictConvertRunsOnce(t *testing.T) {
	t.Parallel()
	c := newConvWorld(t)
	ctx := context.Background()
	c.restore(t, c.vol, job.Failed, "true", "", 1)
	c.convert(t)
	must(t, clearVolVerdict(ctx, c.st.Settings, c.vol.ID))
	must(t, c.orch.convertVolVerdicts(ctx))
	if r, ok := c.record(t, c.vol); ok {
		t.Errorf("the cleared record came back: %+v", r)
	}
}

// The key is written last: when it fails, nothing before it stays.
func TestVerdictConvertFailedWriteLeavesNothing(t *testing.T) {
	t.Parallel()
	c := newConvWorld(t)
	ctx := context.Background()
	run := c.backup(t, 2)
	c.restore(t, c.vol, job.Failed, "true", "", 1)
	must(t, c.st.Settings.Delete(ctx, volConvertedKey))
	_, err := c.st.DB().ExecContext(ctx, `CREATE TRIGGER no_key BEFORE INSERT ON settings
		WHEN NEW.key = '`+volConvertedKey+`' BEGIN SELECT RAISE(ABORT, 'no'); END`)
	must(t, err)
	if err := c.orch.convertVolVerdicts(ctx); err == nil {
		t.Fatal("no error")
	}
	if r, ok := c.record(t, c.vol); ok {
		t.Errorf("record stayed: %+v", r)
	}
	if c.markedBad(t, run) {
		t.Error("bad mark stayed")
	}
	if _, ok, err := c.st.Settings.Get(ctx, volConvertedKey); ok || err != nil {
		t.Errorf("key = %v %v", ok, err)
	}
}
