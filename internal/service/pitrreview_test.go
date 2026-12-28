package service

import (
	"context"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	mflow "github.com/FyrmForge/stackr/internal/service/internal/flow/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func TestRestorableToIgnoresAPartlyShippedBacklog(t *testing.T) {
	t.Parallel()
	now := time.Now()
	for name, c := range map[string]struct {
		st   pitrState
		want time.Time
	}{
		"nothing yet":                {pitrState{}, time.Time{}},
		"shipped but never clean":    {pitrState{LastShippedAt: now}, time.Time{}},
		"clean":                      {pitrState{LastCleanAt: now.Add(-time.Hour)}, now.Add(-time.Hour - walLag)},
		"a later partial ship loses": {pitrState{LastCleanAt: now.Add(-time.Hour), LastShippedAt: now}, now.Add(-time.Hour - walLag)},
	} {
		if got := c.st.restorableTo(); !got.Equal(c.want) {
			t.Errorf("%s: restorableTo = %v, want %v", name, got, c.want)
		}
	}
}

// pitrRig is an archiving instance whose container answers the shipper.
type pitrRig struct {
	*world
	pg   Tile
	m    store.OperatedInstance
	data store.Volume
	root string
	lsOK *bool // false: the container has no archive dir
	s3   *fakeS3
}

func newPITRRig(t *testing.T) *pitrRig {
	t.Helper()
	w := newWorld(t)
	ctx := context.Background()
	s3, srv := newFakeS3(t)
	w.sharedS3(t, srv.URL)
	pg, err := w.orch.CreateOperatedTile(ctx, Tile{EnvironmentID: w.env, Name: "pg"}, "postgres", 0)
	must(t, err)
	m, err := w.orch.operated.GetByTile(ctx, pg.ID)
	must(t, err)
	_, err = w.orch.engines.Container(w.node(t, ctx), pg)
	must(t, err)
	data, err := w.orch.dataVolume(ctx, pg)
	must(t, err)
	w.fake.Containers = []docker.Container{{
		ID: "c-pg", Name: "pg", State: "running",
		Labels: map[string]string{tile.LabelTile: pg.ID, tile.LabelRole: "replica"},
	}}
	w.fake.ExecFn = func(cmd []string) string {
		if slices.Contains(cmd, "pg_stat_archiver") {
			return "0\n"
		}
		return ""
	}
	return &pitrRig{world: w, pg: pg, m: m, data: data, root: backup.PITRRoot(w.org, data.ID), lsOK: new(bool), s3: s3}
}

// noArchive makes the container's `ls` of the archive dir fail, as a
// container started without the archive volume does.
func (r *pitrRig) noArchive(on bool) {
	r.fake.Edit(func() {
		if on {
			r.fake.Err = map[string]error{"ExecStream(c-pg, ls, -1, " + mflow.PGArchiveDir + ")": errors.New("no such directory")}
		} else {
			r.fake.Err = nil
		}
	})
}

func (r *pitrRig) backupJobs(t *testing.T) int {
	t.Helper()
	js, err := r.st.Jobs.ListByState(context.Background())
	must(t, err)
	n := 0
	for _, j := range js {
		if j.Kind == string(kindBackup) {
			n++
		}
	}
	return n
}

// The first base waits for a container that archives: on the old container,
// started before the redeploy, its WAL would never be kept.
func TestPITRFirstBaseWaitsForAnArchivingContainer(t *testing.T) {
	t.Parallel()
	r := newPITRRig(t)
	ctx := context.Background()
	r.noArchive(true)
	r.orch.pitrTick(ctx)
	if n := r.backupJobs(t); n != 0 {
		t.Fatalf("%d base backups queued on a container without the archive", n)
	}
	if st, _ := r.orch.pitrState(ctx, r.m.ID); !st.ArchSince.IsZero() {
		t.Errorf("archiving since %v with no archive dir", st.ArchSince)
	}
	r.noArchive(false)
	r.orch.pitrTick(ctx)
	if n := r.backupJobs(t); n != 1 {
		t.Fatalf("%d base backups queued once it archives, want 1", n)
	}
	if st, _ := r.orch.pitrState(ctx, r.m.ID); st.ArchSince.IsZero() {
		t.Error("archiving start not recorded")
	}
}

// Only a base on the active destination that started once the container
// archived counts as the first base.
func TestPITRFirstBaseCountsOnlyThisDestinationAndEpoch(t *testing.T) {
	t.Parallel()
	r := newPITRRig(t)
	ctx := context.Background()
	o := r.orch
	dest, err := o.pitrDest(ctx, r.org, r.data)
	must(t, err)
	run, err := o.backups.StartIn(ctx, backup.KindVolume, &r.data.ID, nil, dest.ID, "schedule", nil)
	must(t, err)
	_, err = o.backups.Finish(ctx, run, r.root+"/base/20261107-000000-data.tar.gz.age", 1, nil)
	must(t, err)
	now := time.Now()
	for name, c := range map[string]struct {
		dest  store.BackupDest
		since time.Time
		want  int
	}{
		"a base of this run":                            {dest, now.Add(-time.Hour), 0},
		"started before archiving began (PITR was off)": {dest, now.Add(time.Hour), 1},
		"another destination":                           {store.BackupDest{ID: "elsewhere"}, now.Add(-time.Hour), 1},
	} {
		before := r.backupJobs(t)
		if err := o.pitrFirstBase(ctx, r.data, c.dest, &pitrState{ArchSince: c.since}, now); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := r.backupJobs(t) - before; got != c.want {
			t.Errorf("%s: %d base backups queued, want %d", name, got, c.want)
		}
	}
}

// Bases from before archiving began, or on another destination, never plan a
// restore: a `latest` restore must not return the data from when PITR was off.
func TestRestoreIgnoresBasesBeforeTheEpochAndOnOtherDestinations(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t)
	ctx := context.Background()
	o := r.orch
	src, err := o.pitrSourceOf(ctx, r.pg.ID)
	must(t, err)
	if _, _, _, err := o.pitrPlan(ctx, src, "latest", false); err != nil {
		t.Fatalf("baseline: %v", err)
	}

	st, _ := o.pitrState(ctx, r.inst.ID)
	st.ArchSince = time.Now().Add(time.Hour) // archiving (re)started after the base was taken
	o.savePITRState(ctx, r.inst.ID, st)
	if _, _, _, err := o.pitrPlan(ctx, src, "latest", false); !isConflict(err) {
		t.Errorf("a base from before the gap planned a restore: %v", err)
	}
	if h, err := o.PITRStatus(ctx, r.pg.ID); err != nil || h.From != nil {
		t.Errorf("status range from %v (%v), want none", h.From, err)
	}

	st.ArchSince = time.Now().Add(-72 * time.Hour)
	o.savePITRState(ctx, r.inst.ID, st)
	runs, err := o.backups.Runs(ctx, r.data.ID)
	must(t, err)
	other, err := o.backups.For(ctx, r.org, runs[0].DestID)
	must(t, err)
	other.ID, other.Name = uuid.NewString(), "elsewhere"
	must(t, r.st.BackupDests.Create(ctx, other))
	for _, run := range runs {
		run.DestID = other.ID
		must(t, r.st.BackupRuns.Update(ctx, run))
	}
	if _, _, _, err := o.pitrPlan(ctx, src, "latest", false); !isConflict(err) {
		t.Errorf("a base on another destination planned a restore: %v", err)
	}
}

// Turning PITR off keeps the shipper draining while the running container
// still archives; the bookkeeping goes once the restarted container has no
// archive dir.
func TestSetPITROffKeepsShippingUntilTheContainerStopsArchiving(t *testing.T) {
	t.Parallel()
	r := newPITRRig(t)
	ctx := context.Background()
	o := r.orch
	r.orch.pitrTick(ctx)
	_, _, err := o.SetPITR(ctx, r.pg.ID, 0)
	must(t, err)
	if ss, _ := o.BackupSchedules(ctx, r.data.ID); !slices.Contains(methodsOf(ss), "base") {
		t.Fatalf("schedules dropped before the container stopped archiving: %v", methodsOf(ss))
	}
	if _, ok := o.pitrState(ctx, r.m.ID); !ok {
		t.Fatal("shipper state dropped before the container stopped archiving")
	}
	before := len(r.fake.Calls())
	o.pitrTick(ctx) // the old container still archives
	if len(r.fake.Calls()) == before {
		t.Error("the archive was not looked at while the container still archives")
	}
	if _, ok := o.pitrState(ctx, r.m.ID); !ok {
		t.Fatal("state dropped while archiving")
	}
	if n := r.backupJobs(t); n != 1 { // only the first base of the on-state, none new while off
		t.Errorf("%d base backups, want the 1 from before", n)
	}

	r.noArchive(true) // the redeploy without the archive volume
	o.pitrTick(ctx)
	if _, ok := o.pitrState(ctx, r.m.ID); ok {
		t.Error("state outlived the container's archiving")
	}
	if ss, _ := o.BackupSchedules(ctx, r.data.ID); slices.Contains(methodsOf(ss), "base") {
		t.Errorf("base schedule outlived it: %v", methodsOf(ss))
	}
}

// Off then on before the shipper retired the old state starts a new epoch:
// nothing was archived in between, so the old bases cannot reach now.
func TestSetPITROffThenOnStartsANewEpoch(t *testing.T) {
	t.Parallel()
	r := newPITRRig(t)
	ctx := context.Background()
	o := r.orch
	o.pitrTick(ctx)
	old, _ := o.pitrState(ctx, r.m.ID)
	_, _, err := o.SetPITR(ctx, r.pg.ID, 0)
	must(t, err)
	_, _, err = o.SetPITR(ctx, r.pg.ID, 7)
	must(t, err)
	// the row is gone: the shipper starts the epoch when the archiving container is seen
	if st, ok := o.pitrState(ctx, r.m.ID); ok {
		t.Errorf("archive epoch %v kept across off and on (was %v)", st.ArchSince, old.ArchSince)
	}
}

// A redeploy that cannot be queued leaves the window as it was.
func TestSetPITRRollsBackWhenTheRedeployIsRefused(t *testing.T) {
	t.Parallel()
	r := newPITRRig(t)
	ctx := context.Background()
	o := r.orch
	must(t, r.st.Nodes.Create(ctx, store.Node{
		ID: "w9", Name: "w9", Slug: "w9", Role: node.Worker, Tags: "[]", RangeCIDR: "10.219.0.0/16",
		Status: node.StatusOffline, CreatedAt: time.Now(),
	}))
	must(t, r.st.Environments.SetNode(ctx, r.env, "w9"))

	if _, _, err := o.SetPITR(ctx, r.pg.ID, 0); err == nil {
		t.Fatal("off was queued on a node that is not there")
	}
	if m, _ := o.operated.GetByTile(ctx, r.pg.ID); m.PITRDays != r.m.PITRDays {
		t.Errorf("window %d after a refused off, want %d", m.PITRDays, r.m.PITRDays)
	}

	// enabling from off: window and schedule go back too
	r2 := r.m
	r2.PITRDays = 0
	must(t, r.st.OperatedInstances.Update(ctx, r2))
	for _, s := range mustSchedules(t, o, r.data.ID) {
		must(t, o.DeleteBackupSchedule(ctx, s.ID))
	}
	if _, _, err := o.SetPITR(ctx, r.pg.ID, 7); err == nil {
		t.Fatal("on was queued on a node that is not there")
	}
	if m, _ := o.operated.GetByTile(ctx, r.pg.ID); m.PITRDays != 0 {
		t.Errorf("window %d after a refused on, want 0", m.PITRDays)
	}
	if ss := mustSchedules(t, o, r.data.ID); slices.Contains(methodsOf(ss), "base") {
		t.Errorf("base schedule left after a refused on: %v", methodsOf(ss))
	}
	if _, ok := o.pitrState(ctx, r.m.ID); ok {
		t.Error("shipper state left after a refused on")
	}
}

func mustSchedules(t *testing.T, o *Orchestrator, vol string) []BackupSchedule {
	t.Helper()
	ss, err := o.BackupSchedules(context.Background(), vol)
	must(t, err)
	return ss
}

// A branch across nodes dumps on the source instance's node and loads on the
// target's.
func TestSeedFromSliceDumpsOnTheSourceNode(t *testing.T) {
	t.Parallel()
	n := newTwoNodes(t)
	ctx := context.Background()
	o := n.orch
	mk := func(env Environment, slug string, fake *dockerfake.Fake) (inst, slice Tile) {
		var err error
		inst, err = o.CreateOperatedTile(ctx, Tile{EnvironmentID: env.ID, Name: "pg-" + slug}, "postgres", 0)
		must(t, err)
		slice, err = o.CreateSliceTile(ctx, env.ID, slug, "shop:"+env.Slug+":"+inst.Slug, "", nil)
		must(t, err)
		m, err := o.operated.GetByTile(ctx, inst.ID)
		must(t, err)
		must(t, n.st.Provisions.Create(ctx, store.Provision{
			ID: uuid.NewString(), TileID: slice.ID, InstanceID: m.ID,
			DBName: "db_" + slug, DBUser: "u_" + slug, DBPassword: "pw", CreatedAt: time.Now(),
		}))
		fake.Containers = append(fake.Containers, docker.Container{
			ID: "c-" + slug, Name: "c-" + slug, State: "running",
			Labels: map[string]string{tile.LabelTile: inst.ID, tile.LabelRole: "replica"},
		})
		fake.ExecOut = "PGDMP"
		return inst, slice
	}
	srcInst, src := mk(n.edge, "src", n.wFake)
	dstInst, dst := mk(n.dev, "dst", n.ctlFake)

	tctx, err := o.withTileNode(ctx, dstInst.ID) // runSeed's context: the target's node
	must(t, err)
	err = o.seedFromSlice(tctx, &jobs.Run{Log: io.Discard}, dst, src, srcInst, seedJob{Format: mflow.DumpCustom, Source: seedSource{Kind: "slice", SliceID: src.ID}})
	must(t, err)
	if !sawCall(n.wFake, "ExecStream(c-src, ") {
		t.Errorf("the dump did not run on the source's node: %v", callNames(n.wFake))
	}
	if sawCall(n.ctlFake, "ExecStream(c-src, ") || sawCall(n.wFake, "ExecStream(c-dst, ") {
		t.Errorf("a call went to the wrong node: ctl %v, w1 %v", callNames(n.ctlFake), callNames(n.wFake))
	}
	if !sawCall(n.ctlFake, "ExecStream(c-dst, ") {
		t.Errorf("the load did not run on the target's node: %v", callNames(n.ctlFake))
	}
}

// branch --at restores the source's whole instance, so the caller needs
// write on the instance's stack as well.
func TestBranchAtNeedsWriteOnTheInstancesStack(t *testing.T) {
	t.Parallel()
	r := newBranchRig(t)
	ctx := context.Background()
	other := uuid.NewString()
	must(t, r.st.Stacks.Create(ctx, store.Stack{ID: other, OrgID: r.org, Name: "ops", Slug: "ops", Settings: "{}", CreatedAt: time.Now()}))
	pg, err := r.st.Tiles.Get(ctx, r.pg.ID)
	must(t, err)
	pg.StackID = other
	must(t, r.st.Tiles.Update(ctx, pg))

	by := roleP(r.org, "owner")
	by.Access.Key, by.Access.KeyStack = true, r.stack // a key for the slice's stack only
	_, _, err = r.orch.BranchSlice(ctx, by, r.db.ID, BranchIn{At: "latest"})
	if !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("branch --at with no write on the instance's stack = %v, want not found", err)
	}
}

// A promote's reset opens a new epoch (set, so the base queued after it counts),
// waits out a shipper tick in flight, and with PITR off just clears the state.
func TestPITRResetStartsAnEpochUnderTheShipperLock(t *testing.T) {
	t.Parallel()
	r := newPITRRig(t)
	ctx := context.Background()
	o := r.orch
	o.savePITRState(ctx, r.m.ID, pitrState{Since: time.Now().Add(-time.Hour), ArchSince: time.Now().Add(-time.Hour), Guarded: true, LastSegment: "x"})
	mu := o.pitrLock(r.m.ID)
	mu.Lock() // a tick in flight
	done := make(chan struct{})
	go func() { _ = o.pitrReset(ctx, r.m); close(done) }()
	select {
	case <-done:
		t.Fatal("the reset ran while a tick held the lock")
	case <-time.After(50 * time.Millisecond):
	}
	mu.Unlock()
	<-done
	st, _ := o.pitrState(ctx, r.m.ID)
	if st.Guarded || st.LastSegment != "" || time.Since(st.ArchSince) > time.Minute || !st.Since.Equal(st.ArchSince) {
		t.Errorf("state after the reset = %+v", st)
	}
	off := r.m
	off.PITRDays = 0
	must(t, o.pitrReset(ctx, off))
	if _, ok := o.pitrState(ctx, r.m.ID); ok {
		t.Error("state kept with PITR off")
	}
}

// A base destination change starts a new archive epoch, and a state row the
// shipper cannot read is left alone: the tick saves nothing.
func TestPITRShipNewEpochOnDestinationChangeAndKeepsAnUnreadableRow(t *testing.T) {
	t.Parallel()
	r := newPITRRig(t)
	ctx := context.Background()
	o := r.orch
	o.pitrTick(ctx)
	st, ok := o.pitrState(ctx, r.m.ID)
	if !ok || st.DestID == "" {
		t.Fatalf("no state after a tick: %+v", st)
	}
	old := time.Now().Add(-48 * time.Hour)
	st.DestID, st.ArchSince = "elsewhere", old
	o.savePITRState(ctx, r.m.ID, st)
	o.pitrTick(ctx)
	if st, _ = o.pitrState(ctx, r.m.ID); !st.ArchSince.After(old.Add(time.Hour)) {
		t.Errorf("ArchSince = %v after the destination changed; want a new epoch", st.ArchSince)
	}

	must(t, o.store.Settings.Set(ctx, pitrKey(r.m.ID), "{not json"))
	o.pitrTick(ctx)
	if v, _, _ := o.store.Settings.Get(ctx, pitrKey(r.m.ID)); v != "{not json" {
		t.Errorf("an unreadable row was overwritten: %q", v)
	}
}

// With PITR on, the base schedule cannot be deleted and a tar restore cannot
// land on the data volume; off, both are allowed. A dump restore is always fine.
func TestPITRGuardsTheBaseScheduleAndVolumeRestores(t *testing.T) {
	t.Parallel()
	r := newPITRRig(t)
	ctx := context.Background()
	o := r.orch
	var base BackupSchedule
	for _, s := range mustSchedules(t, o, r.data.ID) {
		if s.Method == "base" {
			base = s
		}
	}
	if base.ID == "" {
		t.Fatal("no base schedule on a PITR instance")
	}
	if err := o.DeleteBackupSchedule(ctx, base.ID); !errors.Is(err, errs.ErrRefused) {
		t.Errorf("deleting the base schedule with PITR on = %v; want a refusal", err)
	}
	dest, err := o.pitrDest(ctx, r.org, r.data)
	must(t, err)
	tar, err := o.backups.StartIn(ctx, backup.KindVolume, &r.data.ID, nil, dest.ID, "manual", nil)
	must(t, err)
	tar, err = o.backups.Finish(ctx, tar, "k/20261107-000000-data.tar.gz.age", 1, nil)
	must(t, err)
	dump, err := o.backups.StartIn(ctx, backup.KindVolume, &r.data.ID, nil, dest.ID, "manual", nil)
	must(t, err)
	dump, err = o.backups.Finish(ctx, dump, "k/20261107-000000-data.sql.gz.age", 1, nil)
	must(t, err)
	if err := o.pitrVolumeRestoreOK(ctx, tar.ID, r.data); !errors.Is(err, errs.ErrRefused) {
		t.Errorf("tar restore onto a PITR volume = %v; want a refusal", err)
	}
	if err := o.pitrVolumeRestoreOK(ctx, dump.ID, r.data); err != nil {
		t.Errorf("dump restore refused: %v", err)
	}

	off := r.m
	off.PITRDays = 0
	must(t, r.st.OperatedInstances.Update(ctx, off))
	if err := o.pitrVolumeRestoreOK(ctx, tar.ID, r.data); err != nil {
		t.Errorf("tar restore refused with PITR off: %v", err)
	}
	if err := o.DeleteBackupSchedule(ctx, base.ID); err != nil {
		t.Errorf("deleting the base schedule with PITR off: %v", err)
	}
}

// A failing archive_command freezes the restorable range: an empty archive
// dir is not a current archive while segments pile up in pg_wal.
func TestPITRShipperHoldsTheRangeWhileTheArchiverFails(t *testing.T) {
	t.Parallel()
	r := newPITRRig(t)
	ctx := context.Background()
	failed := 0
	r.fake.ExecFn = func(cmd []string) string {
		if slices.ContainsFunc(cmd, func(a string) bool { return strings.Contains(a, "pg_stat_archiver") }) {
			return strconv.Itoa(failed) + "\n"
		}
		return ""
	}
	r.orch.pitrTick(ctx)
	before, _ := r.orch.pitrState(ctx, r.m.ID)
	if before.LastCleanAt.IsZero() {
		t.Fatal("a quiet tick did not move the range")
	}
	failed = 3
	time.Sleep(10 * time.Millisecond)
	r.orch.pitrTick(ctx)
	st, _ := r.orch.pitrState(ctx, r.m.ID)
	if !st.Failing || !st.LastCleanAt.Equal(before.LastCleanAt) || st.Error == "" {
		t.Errorf("failing=%v clean %v (was %v) error %q", st.Failing, st.LastCleanAt, before.LastCleanAt, st.Error)
	}
	r.orch.pitrTick(ctx) // no new failures: it moves again
	if st, _ = r.orch.pitrState(ctx, r.m.ID); st.Failing || !st.LastCleanAt.After(before.LastCleanAt) || st.Error != "" {
		t.Errorf("recovered tick: failing=%v clean %v error %q", st.Failing, st.LastCleanAt, st.Error)
	}
}

// A shipper tick holding an older instance row never retires an instance
// whose current row has PITR on, and a state it cannot parse raises a problem.
func TestPITRRetireReadsTheCurrentRowAndCorruptStateAlerts(t *testing.T) {
	t.Parallel()
	r := newPITRRig(t)
	ctx := context.Background()
	o := r.orch
	o.pitrTick(ctx)
	stale := r.m
	stale.PITRDays = 0
	o.retireIfOff(ctx, r.pg, stale)
	if _, ok := o.pitrState(ctx, r.m.ID); !ok {
		t.Error("state retired under a row with PITR on")
	}
	if ss, _ := o.BackupSchedules(ctx, r.data.ID); !slices.Contains(methodsOf(ss), "base") {
		t.Error("base schedule retired under a row with PITR on")
	}
	must(t, o.store.Settings.Set(ctx, pitrKey(r.m.ID), "{not json"))
	o.pitrTick(ctx)
	if !o.hasProblem(ctx, "alert.pitr.lag."+r.m.ID) {
		t.Error("an unreadable state raised no problem")
	}
}

// A base schedule cannot become another method while PITR is on; a missing
// method keeps the schedule's own.
func TestUpdateBackupScheduleKeepsTheBaseMethodWhilePITRIsOn(t *testing.T) {
	t.Parallel()
	r := newPITRRig(t)
	ctx := context.Background()
	o := r.orch
	var base BackupSchedule
	for _, s := range mustSchedules(t, o, r.data.ID) {
		if s.Method == "base" {
			base = s
		}
	}
	if base.ID == "" {
		t.Fatal("no base schedule on a PITR instance")
	}
	if _, err := o.UpdateBackupSchedule(ctx, base.ID, ScheduleSpec{Method: "dump", Cron: "@daily"}); !errors.Is(err, errs.ErrRefused) {
		t.Errorf("base to dump = %v; want a refusal", err)
	}
	b, err := o.UpdateBackupSchedule(ctx, base.ID, ScheduleSpec{Cron: "@daily"})
	if err != nil || b.Method != "base" {
		t.Errorf("no method = %q, %v; want base kept", b.Method, err)
	}
}

// Old archive epochs (a major change or rollback started a new one) are kept
// while a rollback is possible, then dropped, remote objects and the epoch's
// directory on the box; the current epoch is never touched.
func TestOldArchiveEpochsDropAfterTheRollbackWindow(t *testing.T) {
	t.Parallel()
	r := newPITRRig(t)
	ctx := context.Background()
	o := r.orch
	m := r.m
	m.ArchiveEpoch = 2
	must(t, r.st.OperatedInstances.Update(ctx, m))
	roots := map[int]string{}
	for e := 0; e <= 2; e++ {
		roots[e] = backup.PITREpochRoot(r.org, r.data.ID, e)
		r.s3.mu.Lock()
		r.s3.objs[roots[e]+"/wal/000000010000000000000001-000000010000000000000002.tar.gz.age"] = []byte("x")
		r.s3.mu.Unlock()
	}
	st := pgUp{Done: true, At: time.Now().Add(-time.Hour)} // a rollback is possible
	must(t, o.setPGUp(ctx, m.ID, st))
	o.sweepArchiveEpochs(ctx)
	for e := 0; e <= 2; e++ {
		if len(r.s3.keys(roots[e])) == 0 {
			t.Errorf("epoch %d dropped while a rollback is possible", e)
		}
	}
	st.At = time.Now().Add(-pgupKeep - time.Hour)
	must(t, o.setPGUp(ctx, m.ID, st))
	o.sweepArchiveEpochs(ctx)
	for e := 0; e <= 1; e++ {
		if len(r.s3.keys(roots[e]+"/")) != 0 {
			t.Errorf("old epoch %d is still there", e)
		}
	}
	if len(r.s3.keys(roots[2]+"/")) == 0 {
		t.Error("the current epoch was dropped")
	}
	if !slices.ContainsFunc(r.fake.Calls(), func(c dockerfake.Call) bool {
		return strings.Contains(c.String(), "rm, -rf, --, "+mflow.ArchiveDirOf(1)) && !strings.Contains(c.String(), "e2")
	}) {
		t.Errorf("epoch 1's directory was not removed; calls: %v", r.fake.Calls())
	}
	if v, _, _ := o.store.Settings.Get(ctx, epochKey+m.ID); v != "2" {
		t.Errorf("dropped through %q, want 2", v)
	}
}
