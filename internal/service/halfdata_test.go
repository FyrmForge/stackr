package service

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// halfData is the data volume of postgres instance inst, declared when the
// rig has not made it yet.
func halfData(t *testing.T, r *branchRig, inst Tile) store.Volume {
	t.Helper()
	ctx := context.Background()
	v, err := r.orch.dataVolume(ctx, inst)
	if errors.Is(err, errs.ErrNotFound) {
		v, _, err = r.orch.DeclareEnvVolume(ctx, r.env, inst.Slug+"-data")
	}
	must(t, err)
	return v
}

// halfRow writes a restore of v that ended in state with its volume left
// half written: a failed one, or a done one that put bad data back.
func halfRow(t *testing.T, r *branchRig, v store.Volume, state string, at time.Time) {
	t.Helper()
	must(t, r.st.Jobs.Create(context.Background(), store.Job{
		ID: uuid.NewString(), Kind: string(kindRestore), State: state, Payload: halfWritten,
		LockSet: store.StringList{"volume:" + v.ID}, CreatedAt: at, StartedAt: &at, FinishedAt: &at,
	}))
}

func halfTiles(t *testing.T, r *branchRig) int {
	t.Helper()
	ts, err := r.orch.tiles.List(context.Background(), r.env)
	must(t, err)
	return len(ts)
}

// A copy of the live data is refused while its volume is half written. Nothing
// is made: no tile is added.
func TestHalfDataBranchRefused(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		state, want string
	}{
		"failed": {job.Failed, "failed part way"},
		"done":   {job.Done, "Restore an older backup first."},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newBranchRig(t)
			ctx := context.Background()
			halfRow(t, r, halfData(t, r, r.pg), c.state, time.Now())
			before := halfTiles(t, r)
			_, _, err := r.orch.BranchSlice(ctx, roleP(r.org, "member"), r.db.ID, BranchIn{})
			if !errors.Is(err, errs.ErrRefused) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("BranchSlice = %v, want a refusal with %q", err, c.want)
			}
			if got := halfTiles(t, r); got != before {
				t.Errorf("tiles = %d, want %d: a branch row was made", got, before)
			}
		})
	}
}

// No data volume refuses nothing.
func TestHalfDataNoVolumeNoRefusal(t *testing.T) {
	t.Parallel()
	r := newBranchRig(t)
	_, _, err := r.orch.BranchSlice(context.Background(), roleP(r.org, "member"), r.db.ID, BranchIn{})
	must(t, err)
}

// A branch to a point in time reads the archive, so this rule does not stop it.
func TestHalfDataPointInTimeBranchNotRefused(t *testing.T) {
	t.Parallel()
	r := newBranchRig(t)
	halfRow(t, r, halfData(t, r, r.pg), job.Failed, time.Now())
	at := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	_, _, err := r.orch.BranchSlice(context.Background(), roleP(r.org, "member"), r.db.ID, BranchIn{At: at})
	if err != nil && strings.Contains(err.Error(), "part way") {
		t.Errorf("a branch at a point in time was refused by the half written data: %v", err)
	}
}

// A restore that fails after the seed button stops the seed job before the
// dump of the source starts.
func TestHalfDataSeedJobRefusedAfterButton(t *testing.T) {
	t.Parallel()
	r := newBranchRig(t)
	ctx := context.Background()
	r.orch.SetUpgradeHeld(true) // the queue stands still until the restore is there
	_, j, err := r.orch.BranchSlice(ctx, roleP(r.org, "member"), r.db.ID, BranchIn{})
	must(t, err)
	halfRow(t, r, halfData(t, r, r.pg), job.Failed, time.Now())
	r.orch.SetUpgradeHeld(false)
	r.orch.jobs.Wake()

	got := r.wait(t, j.ID)
	if got.State != job.Failed || !strings.Contains(got.Error, "failed part way") {
		t.Fatalf("seed job = %s: %q, want failed with the refusal", got.State, got.Error)
	}
	for _, c := range r.fake.Calls() {
		if c.Method == "ExecStream" && strings.Contains(strings.Join(c.Args, " "), "pg_dump") {
			t.Errorf("pg_dump ran for a refused branch")
		}
		if strings.Contains(strings.Join(c.Args, " "), "CREATE DATABASE") {
			t.Errorf("a database was made on the instance with incomplete data")
		}
	}
}

// A postgres major change is refused at the button, and its dry run too.
func TestHalfDataUpgradeRefusedAtTheButton(t *testing.T) {
	t.Parallel()
	r := newPGUpRig(t)
	ctx := context.Background()
	halfRow(t, r.branchRig, halfData(t, r.branchRig, r.pg), job.Failed, time.Now())
	member := roleP(r.org, "member")
	if _, err := r.orch.ChangePGMajor(ctx, member, r.pg.ID, 18); !errors.Is(err, errs.ErrRefused) || !strings.Contains(err.Error(), "failed part way") {
		t.Errorf("ChangePGMajor = %v, want a refusal", err)
	}
	if _, err := r.orch.CheckPGUpgrade(ctx, member, r.pg.ID, 18); !errors.Is(err, errs.ErrRefused) {
		t.Errorf("CheckPGUpgrade = %v, want a refusal", err)
	}
	if _, ok := r.orch.pgupOf(ctx, r.inst.ID); ok {
		t.Error("a change state was kept for a refused change")
	}
	if len(r.steps()) != 0 {
		t.Error("a helper ran for a refused change")
	}
}

// The job refuses too, before the stop: a restore that ended before the job
// was queued and was not seen at the button.
func TestHalfDataUpgradeJobRefusedBeforeAStop(t *testing.T) {
	t.Parallel()
	r := newPGUpRig(t)
	ctx := context.Background()
	u := r.begin(t, 18)
	queued := time.Now().Add(-time.Hour)
	halfRow(t, r.branchRig, u.sv, job.Failed, queued.Add(-time.Minute))
	err := r.orch.runPGUpgrade(ctx, &jobs.Run{Job: store.Job{CreatedAt: queued}, Log: io.Discard}, pgUpgradeJob{TileID: r.pg.ID, To: 18})
	if !errors.Is(err, errs.ErrRefused) || !strings.Contains(err.Error(), "failed part way") {
		t.Fatalf("err = %v, want the refusal", err)
	}
	if steps := r.steps(); len(steps) != 0 {
		t.Error("a helper ran for a refused change")
	}
	if stops := r.called("Stop"); len(stops) != 0 {
		t.Errorf("the instance was stopped %d times before the refusal", len(stops))
	}
}

// A change that stopped before the swap is not picked up again on data a
// restore left part way.
func TestHalfDataUnfinishedUpgradeRefused(t *testing.T) {
	t.Parallel()
	r := newPGUpRig(t)
	ctx, err := r.orch.withTileNode(context.Background(), r.pg.ID)
	must(t, err)
	u := r.begin(t, 18)
	u.after = func(string) error { return context.Canceled } // after the stop
	if err := u.run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	halfRow(t, r.branchRig, u.sv, job.Failed, time.Now())
	if _, err := r.orch.ChangePGMajor(ctx, roleP(r.org, "member"), r.pg.ID, 18); !errors.Is(err, errs.ErrRefused) {
		t.Errorf("resume = %v, want a refusal", err)
	}
	// the jobs too: the one a panel restart queues, and a dry run queued before the restore failed
	ran := len(r.steps())
	for name, p := range map[string]pgUpgradeJob{"change": {TileID: r.pg.ID, To: 18}, "dry run": {TileID: r.pg.ID, To: 18, Check: true}} {
		err := r.orch.runPGUpgrade(ctx, &jobs.Run{Job: store.Job{CreatedAt: time.Now().Add(time.Hour)}, Log: io.Discard}, p)
		if !errors.Is(err, errs.ErrRefused) || len(r.steps()) != ran {
			t.Errorf("%s = %v, want a refusal and no helper", name, err)
		}
	}
}

// A change that already swapped its data goes on, whatever the data has since.
func TestHalfDataSwappedUpgradeGoesOn(t *testing.T) {
	t.Parallel()
	r := newPGUpRig(t)
	ctx, err := r.orch.withTileNode(context.Background(), r.pg.ID)
	must(t, err)
	u := r.begin(t, 18)
	u.after = func(step string) error {
		if step == "swap in the new data" {
			return context.Canceled
		}
		return nil
	}
	if err := u.run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	cur, err := r.orch.dataVolume(ctx, r.pg)
	must(t, err)
	halfRow(t, r.branchRig, cur, job.Failed, time.Now())

	j, err := r.orch.ChangePGMajor(ctx, roleP(r.org, "member"), r.pg.ID, 18)
	if err != nil {
		t.Fatalf("resume after the swap = %v, want it to go on", err)
	}
	if got := r.wait(t, j.ID); got.State != job.Done {
		t.Errorf("resumed upgrade = %s: %s", got.State, got.Error)
	}
}

// A rollback is a way back to good data, so a half written volume does not stop it.
func TestHalfDataRollbackGoesOn(t *testing.T) {
	t.Parallel()
	r := newPGUpRig(t)
	ctx, err := r.orch.withTileNode(context.Background(), r.pg.ID)
	must(t, err)
	must(t, r.begin(t, 18).run(ctx))
	cur, err := r.orch.dataVolume(ctx, r.pg)
	must(t, err)
	halfRow(t, r.branchRig, cur, job.Failed, time.Now())

	j, err := r.orch.RollbackPGUpgrade(ctx, roleP(r.org, "member"), r.pg.ID)
	must(t, err)
	if got := r.wait(t, j.ID); got.State != job.Done {
		t.Errorf("rollback = %s: %s", got.State, got.Error)
	}
}

// A good restore after the half written one lifts the refusal, and so does a
// wipe of the volume.
func TestHalfDataLiftedByGoodRestoreOrWipe(t *testing.T) {
	t.Parallel()
	now := time.Now()
	cases := map[string]func(t *testing.T, r *branchRig, v store.Volume){
		"good restore": func(t *testing.T, r *branchRig, v store.Volume) {
			r.restored(t, v, job.Done, now.Add(time.Minute))
		},
		"wipe": func(t *testing.T, r *branchRig, v store.Volume) {
			must(t, r.orch.wipedRestores(context.Background(), v.ID))
		},
	}
	for name, lift := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newBranchRig(t)
			v := halfData(t, r, r.pg)
			halfRow(t, r, v, job.Failed, now)
			if _, _, err := r.orch.BranchSlice(context.Background(), roleP(r.org, "member"), r.db.ID, BranchIn{}); !errors.Is(err, errs.ErrRefused) {
				t.Fatalf("before the lift = %v, want a refusal", err)
			}
			lift(t, r, v)
			_, _, err := r.orch.BranchSlice(context.Background(), roleP(r.org, "member"), r.db.ID, BranchIn{})
			must(t, err)
		})
	}
}
