package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// verdictData is the data volume of postgres instance inst, declared when the
// rig has not made it yet.
func verdictData(t *testing.T, r *branchRig, inst Tile) store.Volume {
	t.Helper()
	ctx := context.Background()
	v, err := r.orch.dataVolume(ctx, inst)
	if errors.Is(err, errs.ErrNotFound) {
		v, _, err = r.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: r.env}, inst.Slug+"-data", nil)
	}
	must(t, err)
	return v
}

func verdictTiles(t *testing.T, r *branchRig) int {
	t.Helper()
	ts, err := r.orch.tiles.List(context.Background(), r.env)
	must(t, err)
	return len(ts)
}

// A slice cannot be branched from its instance's data while the data has a
// record: nothing is made.
func TestVerdictBranchRefusedWhileRecord(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		state volState
		want  string
	}{
		"waiting":    {volWaiting, "still waits for its backup"},
		"incomplete": {volIncomplete, "is incomplete"},
		"writing":    {volWriting, "is being changed"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newBranchRig(t)
			ctx := context.Background()
			verdictSet(t, r.st, verdictData(t, r, r.pg).ID, c.state)
			before := verdictTiles(t, r)
			_, _, err := r.orch.BranchSlice(ctx, roleP(r.org, "member"), r.db.ID, BranchIn{})
			if !errors.Is(err, errs.ErrRefused) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("BranchSlice = %v, want a refusal with %q", err, c.want)
			}
			if got := verdictTiles(t, r); got != before {
				t.Errorf("tiles = %d, want %d: a branch row was made", got, before)
			}
		})
	}
}

// A branch to a point in time reads the archive, so this rule does not stop it.
func TestVerdictBranchAtAPointInTimeNotRefusedHere(t *testing.T) {
	t.Parallel()
	r := newBranchRig(t)
	verdictSet(t, r.st, verdictData(t, r, r.pg).ID, volIncomplete)
	at := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	_, _, err := r.orch.BranchSlice(context.Background(), roleP(r.org, "member"), r.db.ID, BranchIn{At: at})
	if err != nil && strings.Contains(err.Error(), "Restore it first") {
		t.Errorf("a branch at a point in time was refused by the record: %v", err)
	}
}

// A record that appears after the button stops the seed job before the dump
// of the source starts, and the job fails with the reason.
func TestVerdictSeedJobRefusesRecordAfterButton(t *testing.T) {
	t.Parallel()
	r := newBranchRig(t)
	ctx := context.Background()
	r.orch.SetUpgradeHeld(true) // the queue stands still until the record is there
	_, j, err := r.orch.BranchSlice(ctx, roleP(r.org, "member"), r.db.ID, BranchIn{})
	must(t, err)
	verdictSet(t, r.st, verdictData(t, r, r.pg).ID, volIncomplete)
	r.orch.SetUpgradeHeld(false)
	r.orch.jobs.Wake()

	got := r.wait(t, j.ID)
	if got.State != job.Failed || !strings.Contains(got.Error, "is incomplete") {
		t.Fatalf("seed job = %s: %q, want failed with the refusal", got.State, got.Error)
	}
	for _, c := range r.fake.Calls() {
		if c.Method == "ExecStream" && strings.Contains(strings.Join(c.Args, " "), "pg_dump") {
			t.Errorf("pg_dump ran for a refused branch")
		}
	}
}

// A postgres major change is refused at the button for everybody, and the
// dry run too.
func TestVerdictUpgradeRefusedAtTheButton(t *testing.T) {
	t.Parallel()
	r := newPGUpRig(t)
	ctx := context.Background()
	verdictSet(t, r.st, verdictData(t, r.branchRig, r.pg).ID, volIncomplete)
	member := roleP(r.org, "member")
	if _, err := r.orch.ChangePGMajor(ctx, member, r.pg.ID, 18); !errors.Is(err, errs.ErrRefused) || !strings.Contains(err.Error(), "is incomplete") {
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

// The job refuses too: a record that appears after the button stops the
// change before the instance is stopped or anything is swapped.
func TestVerdictUpgradeRefusedInTheJobBeforeAStop(t *testing.T) {
	t.Parallel()
	r := newPGUpRig(t)
	ctx := context.Background()
	r.orch.SetUpgradeHeld(true)
	j, err := r.orch.ChangePGMajor(ctx, roleP(r.org, "member"), r.pg.ID, 18)
	must(t, err)
	verdictSet(t, r.st, verdictData(t, r.branchRig, r.pg).ID, volWaiting)
	r.orch.SetUpgradeHeld(false)
	r.orch.jobs.Wake()

	got := r.wait(t, j.ID)
	if got.State != job.Failed || !strings.Contains(got.Error, "still waits for its backup") {
		t.Fatalf("upgrade job = %s: %q, want failed with the refusal", got.State, got.Error)
	}
	if len(r.steps()) != 0 {
		t.Error("a helper ran for a refused change")
	}
	if stops := r.called("Stop"); len(stops) != 0 {
		t.Errorf("the instance was stopped %d times before the refusal", len(stops))
	}
}

// A change that already swapped its data goes on, whatever record the data
// has since.
func TestVerdictSwappedUpgradeGoesOn(t *testing.T) {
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
	verdictSet(t, r.st, cur.ID, volIncomplete)

	j, err := r.orch.ChangePGMajor(ctx, roleP(r.org, "member"), r.pg.ID, 18)
	if err != nil {
		t.Fatalf("resume after the swap = %v, want it to go on", err)
	}
	if got := r.wait(t, j.ID); got.State != job.Done {
		t.Errorf("resumed upgrade = %s: %s", got.State, got.Error)
	}
}

// A rollback is a way back to good data, so a record does not stop it.
func TestVerdictRollbackGoesOn(t *testing.T) {
	t.Parallel()
	r := newPGUpRig(t)
	ctx, err := r.orch.withTileNode(context.Background(), r.pg.ID)
	must(t, err)
	must(t, r.begin(t, 18).run(ctx))
	cur, err := r.orch.dataVolume(ctx, r.pg)
	must(t, err)
	verdictSet(t, r.st, cur.ID, volIncomplete)

	j, err := r.orch.RollbackPGUpgrade(ctx, roleP(r.org, "member"), r.pg.ID)
	must(t, err)
	if got := r.wait(t, j.ID); got.State != job.Done {
		t.Errorf("rollback = %s: %s", got.State, got.Error)
	}
}

// The daily sweep drops a record or a mark whose row is gone, and keeps the
// ones whose row is there, an orphaned volume's too.
func TestVerdictPruneDropsOnlyGoneRows(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	o := w.orch
	st := w.st
	keep, _, err := o.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: w.env}, "keep-data", nil)
	must(t, err)
	orphan, _, err := o.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: w.env}, "orphan-data", nil)
	must(t, err)
	now := time.Now()
	orphan.OrphanedAt = &now
	must(t, st.Volumes.Update(ctx, orphan))
	must(t, st.BackupDests.Create(ctx, store.BackupDest{ID: "d", Kind: "s3", Name: "d", Endpoint: "e", Bucket: "b", AccessKey: "a", SecretKey: "s", CreatedAt: now}))
	must(t, st.BackupRuns.Create(ctx, store.BackupRun{ID: "run-keep", Kind: "volume", VolumeID: &keep.ID, DestID: "d", Status: "done", ObjectKey: "k.tar.age", CreatedAt: now}))

	for _, id := range []string{"gone-vol", keep.ID, orphan.ID} {
		_, err := setVolVerdict(ctx, st.Settings, id, volVerdict{State: volWaiting})
		must(t, err)
	}
	must(t, markBadBackup(ctx, st.Settings, "run-gone"))
	must(t, markBadBackup(ctx, st.Settings, "run-keep"))

	o.pruneOld(ctx)

	for id, want := range map[string]bool{"gone-vol": false, keep.ID: true, orphan.ID: true} {
		if _, ok, _ := getVolVerdict(ctx, st.Settings, id); ok != want {
			t.Errorf("record of %s kept = %v, want %v", id, ok, want)
		}
	}
	for id, want := range map[string]bool{"run-gone": false, "run-keep": true} {
		if ok, _ := isBadBackup(ctx, st.Settings, id); ok != want {
			t.Errorf("mark of %s kept = %v, want %v", id, ok, want)
		}
	}
}
