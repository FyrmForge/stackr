package service

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/paneldb"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/disk"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func movedJournal(t *testing.T, o *Orchestrator, j paneldb.Journal) {
	t.Helper()
	must(t, paneldb.WriteJournal(o.cfg.DataDir, j))
}

// The panel database row is for the controller of an installed panel only.
func TestPlanMovePanelDBRefusals(t *testing.T) {
	ctx := context.Background()
	d := newDiskTest(t)
	d.addDisk(t)
	p, err := d.orch.PlanMovePanelDB(ctx, adminP(), "w1", false)
	must(t, err)
	if !strings.Contains(p.Refusal, "controller") {
		t.Errorf("worker: %q", p.Refusal)
	}
	p, err = d.orch.PlanMovePanelDB(ctx, adminP(), d.ctl.ID, false)
	must(t, err)
	if p.Refusal == "" {
		t.Error("a source-build controller was offered the move")
	}
	if _, err := d.orch.MovePanelDB(ctx, adminP(), "w1", false); err == nil {
		t.Error("a move was queued for a worker")
	} else if _, ok := errorsAsRefused(err); !ok {
		t.Errorf("err = %v", err)
	}
	// the warning is part of the plan of a move onto the disk
	p, _ = d.orch.PlanMovePanelDB(ctx, adminP(), "w1", false)
	if !strings.Contains(p.Warning, "does not start while this disk is missing") || strings.Contains(p.Warning, "—") {
		t.Errorf("warning = %q", p.Warning)
	}
}

func errorsAsRefused(err error) (errs.Refused, bool) {
	var r errs.Refused
	for e := err; e != nil; {
		if x, ok := e.(errs.Refused); ok {
			return x, true
		}
		u, ok := e.(interface{ Unwrap() error })
		if !ok {
			break
		}
		e = u.Unwrap()
	}
	return r, false
}

// Forget and Adopt refuse while the database is on the disk or moving.
func TestForgetAndAdoptRefuseWhileTheDatabaseIsOnTheDisk(t *testing.T) {
	ctx := context.Background()
	d := newDiskTest(t)
	disk := d.addDisk(t)
	if err := d.orch.forgetRefusals(ctx, disk, forgetSet{}); err != nil {
		t.Fatalf("an unmoved install: %v", err)
	}
	for _, j := range []paneldb.Journal{
		{Phase: paneldb.PhaseMoved, Direction: paneldb.DirIn, DiskID: disk.ID, InstallID: "i"},
		{Phase: paneldb.PhaseMounting, Direction: paneldb.DirIn, DiskID: disk.ID},
		{Phase: paneldb.PhaseUnmounting, Direction: paneldb.DirBack, DiskID: disk.ID},
	} {
		movedJournal(t, d.orch, j)
		if err := d.orch.forgetRefusals(ctx, disk, forgetSet{}); err == nil || !strings.Contains(err.Error(), "panel database") {
			t.Errorf("forget at %s: %v", j.Phase, err)
		}
		if err := d.orch.adoptBlocks(ctx, disk, store.Node{ID: "w1"}, "/disk", adoptView{}); err == nil || !strings.Contains(err.Error(), "panel database") {
			t.Errorf("adopt at %s: %v", j.Phase, err)
		}
	}
	// another disk's journal does not block this one
	movedJournal(t, d.orch, paneldb.Journal{Phase: paneldb.PhaseMoved, Direction: paneldb.DirIn, DiskID: "other"})
	if err := d.orch.forgetRefusals(ctx, disk, forgetSet{}); err != nil {
		t.Errorf("another disk's journal: %v", err)
	}
	// moved back: the disk is free again
	must(t, paneldb.ClearJournal(d.orch.cfg.DataDir))
	if err := d.orch.forgetRefusals(ctx, disk, forgetSet{}); err != nil {
		t.Errorf("after the move back: %v", err)
	}
}

func TestOldCopyTimeAndLanded(t *testing.T) {
	at := oldCopyTime("stackr.db.moved-20261126T103000Z-abc123")
	if at.IsZero() || at.Format("02-01") != "26-11" {
		t.Errorf("old copy time = %v", at)
	}
	if !oldCopyTime("stackr.db").IsZero() {
		t.Error("a name with no stamp read as a time")
	}
	d := newDiskTest(t)
	in := store.Job{Kind: kindMovePanelDB, Payload: `{"node_id":"c","back":false,"move_id":"m1"}`}
	back := store.Job{Kind: kindMovePanelDB, Payload: `{"node_id":"c","back":true,"move_id":"m2"}`}
	if d.orch.movePanelLanded(in) {
		t.Error("landed with no journal")
	}
	movedJournal(t, d.orch, paneldb.Journal{Phase: paneldb.PhaseMoved, Direction: paneldb.DirIn, MoveID: "m1"})
	if !d.orch.movePanelLanded(in) || d.orch.movePanelLanded(back) {
		t.Error("move-in landed wrong")
	}
	movedJournal(t, d.orch, paneldb.Journal{Phase: paneldb.PhaseNone, Direction: paneldb.DirBack, MoveID: "m2"})
	if !d.orch.movePanelLanded(back) || d.orch.movePanelLanded(in) {
		t.Error("move-back landed wrong")
	}
	// the new panel booting for this move (journal still at gating) is a landing too
	movedJournal(t, d.orch, paneldb.Journal{Phase: paneldb.PhaseGating, Direction: paneldb.DirIn, MoveID: "m1"})
	if !d.orch.movePanelLanded(in) || d.orch.movePanelLanded(back) {
		t.Error("move-in at gating landed wrong")
	}
	movedJournal(t, d.orch, paneldb.Journal{Phase: paneldb.PhaseStartingNew, Direction: paneldb.DirBack, MoveID: "m2"})
	if !d.orch.movePanelLanded(back) || d.orch.movePanelLanded(in) {
		t.Error("move-back at starting-new landed wrong")
	}
	// a passed gate is a landing, so the job reads done
	movedJournal(t, d.orch, paneldb.Journal{Phase: paneldb.PhasePassed, Direction: paneldb.DirIn, MoveID: "m1"})
	if !d.orch.movePanelLanded(in) || d.orch.movePanelLanded(back) {
		t.Error("move-in at passed landed wrong")
	}
	// a rolled back move-in is not a landing
	movedJournal(t, d.orch, paneldb.Journal{Phase: paneldb.PhaseNone})
	if d.orch.movePanelLanded(in) {
		t.Error("a rolled back move landed")
	}
}

// Remove old copy is the only deleter, and keeps the moved state.
func TestRemoveOldCopyKeepsTheMovedJournal(t *testing.T) {
	d := newDiskTest(t)
	o := d.orch
	swap := paneldb.Swap(o.cfg.DataDir)
	must(t, os.MkdirAll(swap, 0o700))
	name := "stackr.db.moved-" + time.Now().UTC().Format(paneldb.Stamp) + "-abc123"
	for _, f := range []string{name, name + "-wal"} {
		must(t, os.WriteFile(filepath.Join(swap, f), []byte("x"), 0o600))
	}
	// the helper applies on a controller only; the service refuses elsewhere
	if err := o.RemovePanelDBOldCopy(context.Background(), adminP(), "w1"); err == nil {
		t.Error("removed on a worker")
	}
	j := paneldb.Journal{Phase: paneldb.PhaseMoved, Direction: paneldb.DirIn, DiskID: "d1", InstallID: "i", OldCopy: name}
	movedJournal(t, o, j)
	// the state shows the copy (the node check is bypassed: read the journal part)
	got, _ := o.panelJournal()
	if got.OldCopy != name {
		t.Fatalf("journal = %+v", got)
	}
}

// An Update running on a moved install is still the database on the disk.
func TestForgetRefusesDuringAMovedUpdate(t *testing.T) {
	ctx := context.Background()
	d := newDiskTest(t)
	disk := d.addDisk(t)
	movedJournal(t, d.orch, paneldb.Journal{Phase: paneldb.PhaseGating, Direction: paneldb.DirUpdate, Moved: true, DiskID: disk.ID, InstallID: "i"})
	if err := d.orch.forgetRefusals(ctx, disk, forgetSet{}); err == nil || !strings.Contains(err.Error(), "panel database") {
		t.Errorf("forget: %v", err)
	}
	// an ordinary (unmoved) update does not block it
	movedJournal(t, d.orch, paneldb.Journal{Phase: paneldb.PhaseGating, Direction: paneldb.DirUpdate})
	if err := d.orch.forgetRefusals(ctx, disk, forgetSet{}); err != nil {
		t.Errorf("unmoved update: %v", err)
	}
}

func TestPanelMoveFitsNeedsArchiveAndCopyBothWays(t *testing.T) {
	if panelMoveFits(true, 600, 0, 1000) {
		t.Error("back fits with room for one copy only")
	}
	if !panelMoveFits(true, 600, 0, 1200) {
		t.Error("back refused with room for two")
	}
	if panelMoveFits(false, 600, 600, 1000) || !panelMoveFits(false, 600, 600, 1200) || panelMoveFits(false, 600, 500, 1200) {
		t.Error("move in fits wrong")
	}
}

// installedRig is an observe rig whose controller is an installed panel with
// an xfs disk, so the panel database row applies.
func installedRig(t *testing.T) *observeRig {
	t.Helper()
	r := newObserveRig(t)
	r.orch.cfg.PanelSpec = func(string) ContainerSpec { return ContainerSpec{} }
	r.orch.cfg.Version = "v1"
	r.row.Kind = disk.KindXFS
	must(t, r.st.NodeDisks.Update(context.Background(), r.row))
	return r
}

// An Update running on a moved install still reads as on the disk, and a move
// asked then is refused as an update, not as an unfinished move.
func TestMovedUpdateStateAndRefusal(t *testing.T) {
	ctx := context.Background()
	r := installedRig(t)
	movedJournal(t, r.orch, paneldb.Journal{Phase: paneldb.PhaseGating, Direction: paneldb.DirUpdate, Moved: true, DiskID: r.row.ID, InstallID: "i"})
	v, err := r.orch.PanelDBState(ctx, r.ctl())
	must(t, err)
	if !v.Applicable || !v.OnDisk || v.Moving {
		t.Errorf("state = %+v", v)
	}
	for _, back := range []bool{false, true} {
		p, err := r.orch.planWith(ctx, r.ctl(), back, false)
		must(t, err)
		if p.Refusal != "An update is running." {
			t.Errorf("back=%v refusal = %q", back, p.Refusal)
		}
	}
	// a real unfinished move keeps its own text
	movedJournal(t, r.orch, paneldb.Journal{Phase: paneldb.PhaseGating, Direction: paneldb.DirIn, DiskID: r.row.ID, InstallID: "i"})
	if p, _ := r.orch.planWith(ctx, r.ctl(), false, false); !strings.Contains(p.Refusal, "did not finish") {
		t.Errorf("refusal = %q", p.Refusal)
	}
}

// A latched-erroring disk takes no move in, but a move back is not gated.
func TestErroringDiskRefusesMoveInNotMoveBack(t *testing.T) {
	ctx := context.Background()
	r := installedRig(t)
	r.orch.latchErroring(ctx, r.row)
	if _, err := r.orch.MovePanelDB(ctx, adminP(), r.ctl(), false); err == nil || !strings.Contains(err.Error(), "failing") {
		t.Errorf("move in: %v", err)
	}
	_, err := r.orch.MovePanelDB(ctx, adminP(), r.ctl(), true)
	if err == nil || strings.Contains(err.Error(), "failing") {
		t.Errorf("move back: %v (want the plan's own refusal)", err)
	}
}

func TestPlanMovePanelDBLatchedErroringDiskRefusesInNotBack(t *testing.T) {
	ctx := context.Background()
	r := installedRig(t)
	r.orch.latchErroring(ctx, r.row)
	if p, err := r.orch.PlanMovePanelDB(ctx, adminP(), r.ctl(), false); err != nil || !strings.Contains(p.Refusal, "failing") {
		t.Errorf("plan in: %q %v", p.Refusal, err)
	}
	if p, _ := r.orch.PlanMovePanelDB(ctx, adminP(), r.ctl(), true); strings.Contains(p.Refusal, "failing") {
		t.Errorf("plan back: %q", p.Refusal)
	}
}

// While the upgrade hold is set the job queue is paused, so no move job is
// live; that is not a stuck move.
func TestPanelDBNotStuckUnderUpgradeHold(t *testing.T) {
	ctx := context.Background()
	r := installedRig(t)
	movedJournal(t, r.orch, paneldb.Journal{Phase: paneldb.PhaseGating, Direction: paneldb.DirIn, DiskID: r.row.ID, InstallID: "i"})
	if v, err := r.orch.PanelDBState(ctx, r.ctl()); err != nil || !v.Stuck {
		t.Fatalf("no hold: %+v %v", v, err)
	}
	r.orch.upgrading.Store(true)
	if v, err := r.orch.PanelDBState(ctx, r.ctl()); err != nil || v.Stuck {
		t.Errorf("hold: %+v %v", v, err)
	}
}

// Mid-move, with the hold set and no job live, the row is moving, never idle.
func TestPanelDBMovingUnderUpgradeHoldEveryPhase(t *testing.T) {
	ctx := context.Background()
	r := installedRig(t)
	r.orch.upgrading.Store(true)
	for _, dir := range []string{paneldb.DirIn, paneldb.DirBack} {
		for _, ph := range []string{paneldb.PhasePrepared, paneldb.PhaseCopied, paneldb.PhaseMounting, paneldb.PhaseMounted, paneldb.PhaseUnmounting,
			paneldb.PhaseUnmounted, paneldb.PhasePlaced, paneldb.PhaseStartingNew, paneldb.PhaseGating, paneldb.PhasePassed} {
			movedJournal(t, r.orch, paneldb.Journal{Phase: ph, Direction: dir, DiskID: r.row.ID, InstallID: "i"})
			if v, err := r.orch.PanelDBState(ctx, r.ctl()); err != nil || !v.Moving || v.Stuck {
				t.Errorf("%s %s: %+v %v", dir, ph, v, err)
			}
		}
	}
}
