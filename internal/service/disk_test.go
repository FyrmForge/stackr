package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/hostdisk"
	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/disk"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

// putMesh is a node's worker that only records the registries pushed to it.
type putMesh struct {
	mu   sync.Mutex
	regs [][]worker.DiskReg
}

func (p *putMesh) Facts(context.Context) (worker.Facts, error)       { return worker.Facts{}, nil }
func (p *putMesh) MeshInfo(context.Context) (worker.MeshInfo, error) { return worker.MeshInfo{}, nil }
func (p *putMesh) ApplyMesh(context.Context, worker.MeshSpec) error  { return nil }
func (p *putMesh) PutDisks(_ context.Context, r []worker.DiskReg) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.regs = append(p.regs, r)
	return nil
}

func (p *putMesh) pushes() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.regs)
}

func (p *putMesh) last() []worker.DiskReg {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.regs) == 0 {
		return nil
	}
	return p.regs[len(p.regs)-1]
}

// diskTest is two nodes whose disk commands run in process on a temp root,
// with a mount table the test writes. w1 is the node with the disk.
type diskTest struct {
	*twoNodes
	env    hostdisk.Env
	mounts []string
	put    *putMesh
	reads  int // the clock of the reads watch hands out
}

func newDiskTest(t *testing.T, opts ...Option) *diskTest {
	t.Helper()
	return newDiskTestWith(t, func(*diskTest) []Option { return opts })
}

// newDiskTestWith is newDiskTest for options that need the rig's own env.
func newDiskTestWith(t *testing.T, opts func(*diskTest) []Option) *diskTest {
	t.Helper()
	d := &diskTest{
		env: hostdisk.Env{Root: t.TempDir(), Mountinfo: filepath.Join(t.TempDir(), "mountinfo"), TempMounts: true},
		put: &putMesh{},
	}
	d.table(t)
	d.twoNodes = newTwoNodes(t, append([]Option{WithDiskHost(InProcessDisk(d.env)), withSetup(func(o *Orchestrator) {
		o.diskNodeOf = func(store.Node) (MeshNode, bool) { return d.put, true }
	})}, opts(d)...)...)
	d.facts(t, worker.Facts{DisksRead: true})
	return d
}

// newDiskTestLeaf is a rig whose disk leaf, from the first boot step on, runs
// on host (nil keeps the in-process one) over the row store nodes wraps (nil
// keeps the real one).
func newDiskTestLeaf(t *testing.T, host func(*diskTest) disk.Host, nodes func(store.NodeDiskStore) store.NodeDiskStore) *diskTest {
	t.Helper()
	return newDiskTestWith(t, func(d *diskTest) []Option {
		return []Option{withSetup(func(o *Orchestrator) {
			var h disk.Host = InProcessDisk(d.env)
			if host != nil {
				h = host(d)
			}
			n := o.store.NodeDisks
			if nodes != nil {
				n = nodes(n)
			}
			o.diskLeaf = disk.New(n, o.store.DiskFolders, h)
		})}
	})
}

// switchHost runs on to once on is set, on host before.
type switchHost struct {
	host, to disk.Host
	on       *atomic.Bool
}

func (h switchHost) Disk(ctx context.Context, node string, r hostdisk.Request) (hostdisk.Result, error) {
	if h.on.Load() {
		return h.to.Disk(ctx, node, r)
	}
	return h.host.Disk(ctx, node, r)
}

// diskInstalledPanel makes the panel an installed container (version v), not a source build.
func diskInstalledPanel(v string) Option {
	return withSetup(func(o *Orchestrator) {
		o.cfg.PanelSpec = func(string) ContainerSpec { return ContainerSpec{} }
		o.cfg.Version = v
	})
}

func (d *diskTest) table(t *testing.T) {
	t.Helper()
	tbl := "25 1 4094:1 / / rw - ext4 /dev/sda1 rw\n"
	for i, p := range d.mounts {
		dev, err := hostdisk.DevString(filepath.Join(d.env.Root, p)) // the opened root must be this device
		must(t, err)
		tbl += fmt.Sprintf("%d 25 %s / %s rw - ext4 /dev/sd%c rw\n", 36+i, dev, p, 'b'+i)
	}
	must(t, os.WriteFile(d.env.Mountinfo, []byte(tbl), 0o644))
}

func (d *diskTest) mount(t *testing.T, path string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Join(d.env.Root, path), 0o755))
	d.mounts = append(d.mounts, path)
	d.table(t)
}

func (d *diskTest) unmount(t *testing.T, path string) {
	t.Helper()
	d.mounts = slices.DeleteFunc(d.mounts, func(p string) bool { return p == path })
	d.table(t)
}

// facts sets what w1's worker last said.
func (d *diskTest) facts(t *testing.T, f worker.Facts) {
	t.Helper()
	m := d.orch.mesh
	m.mu.Lock()
	m.facts["w1"] = f
	m.at["w1"] = time.Now()
	m.mu.Unlock()
}

func (d *diskTest) run(t *testing.T, j Job, err error) Job {
	t.Helper()
	must(t, err)
	return d.wait(t, j)
}

// addDisk makes /disk the ready disk of w1.
func (d *diskTest) addDisk(t *testing.T) store.NodeDisk {
	t.Helper()
	d.mount(t, "/disk")
	j, err := d.orch.AddNodeFolder(context.Background(), adminP(), "w1", "/disk")
	if j = d.run(t, j, err); j.State != job.Done {
		t.Fatalf("add disk: %s %s", j.State, j.Error)
	}
	row, ok, err := d.orch.nodeDisk(context.Background(), "w1")
	must(t, err)
	if !ok || row.State != disk.StateReady {
		t.Fatalf("disk row = %+v (has %v)", row, ok)
	}
	return row
}

// folder is where a volume's folder really is.
func (d *diskTest) folder(row store.NodeDisk, name string) string {
	return filepath.Join(d.env.Root, row.MountPath, row.ID, name)
}

// vol declares an env volume of the edge env (on w1).
func (d *diskTest) vol(t *testing.T, slug string) store.Volume {
	t.Helper()
	v, _, err := d.orch.volumes.Declare(context.Background(), volume.Scope{Kind: "env", ID: d.edge.ID}, slug, nil)
	must(t, err)
	return v
}

func (d *diskTest) ensure(t *testing.T, v store.Volume) {
	t.Helper()
	_, err := d.orch.volumes.Ensure(context.Background(), v)
	must(t, err)
}

func setState(t *testing.T, d *diskTest, row store.NodeDisk, state string) {
	t.Helper()
	row.State = state
	must(t, d.st.NodeDisks.Update(context.Background(), row))
}

func volumeCreates(f *dockerfake.Fake) int {
	n := 0
	for _, c := range callNames(f) {
		if strings.HasPrefix(c, "CreateVolume(") {
			n++
		}
	}
	return n
}

func TestAddFolderJobMakesRowAndStamp(t *testing.T) {
	ctx := context.Background()
	d := newDiskTest(t)
	row := d.addDisk(t)
	if row.MountPath != "/disk" || row.NodeID != "w1" || row.Kind != "path" {
		t.Errorf("row = %+v", row)
	}
	if _, err := os.Stat(filepath.Join(d.env.Root, "disk", ".stackr-disk")); err != nil {
		t.Errorf("no stamp: %v", err)
	}
	if st, err := os.Stat(filepath.Join(d.env.Root, "disk", row.ID)); err != nil || !st.IsDir() {
		t.Errorf("no disk folder: %v", err)
	}
	if got := d.put.last(); len(got) != 1 || got[0] != (worker.DiskReg{ID: row.ID, Path: "/disk", Owner: "w1"}) {
		t.Errorf("registry pushed = %+v", got)
	}
	evs, err := d.orch.SecurityLog(ctx, SecurityFilter{})
	must(t, err)
	if !slices.ContainsFunc(evs, func(e SecurityEvent) bool { return e.Action == "disk.add" && e.TargetID == "w1" }) {
		t.Errorf("no disk.add in the security log: %+v", evs)
	}
	if v, err := d.orch.NodeDisk(ctx, "w1"); err != nil || !v.Has || v.State != "ready" || v.Path != "/disk" {
		t.Errorf("NodeDisk = %+v, %v", v, err)
	}
	if _, err := d.orch.AddNodeFolder(ctx, adminP(), "w1", "/other"); err == nil {
		t.Error("a second folder was accepted")
	}
	if _, err := d.orch.AddNodeFolder(ctx, ownerP("o"), "w1", "/disk"); err == nil {
		t.Error("a non-admin added a folder")
	}
}

func TestAddRefusedWhileWorkerDoesNotReportDisksRead(t *testing.T) {
	d := newDiskTest(t)
	d.facts(t, worker.Facts{}) // an old worker: it does not say
	d.mount(t, "/disk")
	_, err := d.orch.AddNodeFolder(context.Background(), adminP(), "w1", "/disk")
	if !errors.Is(err, errs.ErrRefused) || !strings.Contains(err.Error(), "too old") {
		t.Fatalf("err = %v, want a refusal that says the worker is too old", err)
	}
	if _, ok, _ := d.orch.nodeDisk(context.Background(), "w1"); ok {
		t.Error("a row was made")
	}
}

// a deploy of a tile that mounts a volume binds the volume to its folder.
func TestDeployOnNodeWithDiskBindsFolder(t *testing.T) {
	ctx := context.Background()
	d := newDiskTest(t)
	row := d.addDisk(t)
	v := d.vol(t, "data")
	tl := d.diskTile(t, "db", "data:/data")
	d.wFake.RunID = "c-db"
	d.wFake.Details = map[string]docker.Detail{"c-db": {Running: true, Networks: map[string]string{d.edge.Network: "10.0.0.2"}}}
	j, err := d.orch.Deploy(ctx, tl.ID)
	if j = d.run(t, j, err); j.State != job.Done {
		t.Fatalf("deploy: %s %s", j.State, j.Error)
	}
	ok, dev, err := d.wFake.VolumeDevice(ctx, v.Name)
	must(t, err)
	if want := "/disk/" + row.ID + "/" + v.Name; !ok || dev != want {
		t.Errorf("volume device = %q (found %v), want %q", dev, ok, want)
	}
	if st, err := os.Stat(d.folder(row, v.Name)); err != nil || !st.IsDir() {
		t.Errorf("no folder: %v", err)
	}
}

func (d *diskTest) diskTile(t *testing.T, name, volumes string) Tile {
	t.Helper()
	tl, err := d.orch.CreateTile(context.Background(), Tile{
		StackID: d.stack, EnvironmentID: d.edge.ID, Name: name, Kind: tile.Image, ImageRef: "nginx:1",
		ContainerPort: 80, Volumes: volumes,
	})
	must(t, err)
	return tl
}

// DL: a stamp that is gone is a missing disk: the deploy fails, the row
// latches, and no Docker volume is made.
func TestDeployWithStampMissingFailsDiskMissingAndCreatesNothing(t *testing.T) {
	ctx := context.Background()
	d := newDiskTest(t)
	row := d.addDisk(t)
	d.vol(t, "data")
	tl := d.diskTile(t, "db", "data:/data")
	must(t, os.Remove(filepath.Join(d.env.Root, "disk", ".stackr-disk")))
	j, err := d.orch.Deploy(ctx, tl.ID)
	if j = d.run(t, j, err); j.State != job.Failed || !strings.Contains(j.Error, "disk is missing") {
		t.Fatalf("deploy: %s %q, want failed with the missing disk", j.State, j.Error)
	}
	if n := volumeCreates(d.wFake); n != 0 {
		t.Errorf("%d volumes created: %v", n, callNames(d.wFake))
	}
	if got, _ := d.st.NodeDisks.Get(ctx, row.ID); got.State != disk.StateMissing {
		t.Errorf("state = %q, want latched missing", got.State)
	}
}

// DL: a disk that is still being added is not "no disk".
func TestDeployWithAddingDiskFailsAndCreatesNothing(t *testing.T) {
	ctx := context.Background()
	d := newDiskTest(t)
	must(t, d.st.NodeDisks.Create(ctx, store.NodeDisk{ID: "d1", NodeID: "w1", Kind: "path", MountPath: "/disk", State: disk.StateAdding, CreatedAt: time.Now()}))
	d.vol(t, "data")
	tl := d.diskTile(t, "db", "data:/data")
	j, err := d.orch.Deploy(ctx, tl.ID)
	if j = d.run(t, j, err); j.State != job.Failed || !strings.Contains(j.Error, "disk is missing") {
		t.Fatalf("deploy: %s %q", j.State, j.Error)
	}
	if n := volumeCreates(d.wFake); n != 0 {
		t.Errorf("%d volumes created: %v", n, callNames(d.wFake))
	}
}

// scratch is a second env on w1, with no tiles, so it can be deleted.
func (d *diskTest) scratch(t *testing.T, slug string) (store.Environment, store.Volume) {
	t.Helper()
	e, err := d.orch.CreateEnv(context.Background(), d.stack, "tmp", EnvSpec{
		NodeID: "w1", Type: environment.Static, FromKind: environment.FromBranch, FromBranch: "main",
	})
	must(t, err)
	v, _, err := d.orch.volumes.Declare(context.Background(), volume.Scope{Kind: "env", ID: e.ID}, slug, nil)
	must(t, err)
	return e, v
}

// orphanOf deletes the scratch env, which leaves its volume an orphan on w1.
func (d *diskTest) orphanOf(t *testing.T, e store.Environment, v store.Volume) {
	t.Helper()
	must(t, d.orch.DeleteEnv(context.Background(), e.ID))
	got, err := d.orch.volumes.Get(context.Background(), v.ID)
	must(t, err)
	if got.OrphanedAt == nil || got.NodeID != "w1" {
		t.Fatalf("volume = orphaned %v on %q", got.OrphanedAt, got.NodeID)
	}
}

func (d *diskTest) orphans(t *testing.T) string {
	t.Helper()
	local, err := d.orch.localDest(context.Background())
	must(t, err)
	var log bytes.Buffer
	_ = d.orch.backup.Orphans(context.Background(), 0, local, &log)
	return log.String()
}

func (d *diskTest) keptRowAndData(t *testing.T, v store.Volume, file string) {
	t.Helper()
	if _, err := d.orch.volumes.Get(context.Background(), v.ID); err != nil {
		t.Errorf("the orphan row is gone: %v", err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Errorf("the data is gone: %v", err)
	}
	if sawCall(d.wFake, "RemoveVolume(") {
		t.Errorf("a volume was removed: %v", callNames(d.wFake))
	}
}

// DL: the orphan job on a disk that is not mounted must keep row and data.
func TestOrphanJobOnUnmountedDiskVolumeKeepsRowAndData(t *testing.T) {
	d := newDiskTest(t)
	row := d.addDisk(t)
	e, v := d.scratch(t, "data")
	d.ensure(t, v)
	file := filepath.Join(d.folder(row, v.Name), "x")
	must(t, os.WriteFile(file, []byte("data"), 0o644))
	d.orphanOf(t, e, v)
	d.unmount(t, "/disk")
	d.orphans(t)
	d.keptRowAndData(t, v, file)
}

// DL: latched missing, and Docker has no object for the volume. Docker's
// zero is not "empty".
func TestOrphanJobOnLatchedDiskWithNoObjectKeepsRowAndData(t *testing.T) {
	ctx := context.Background()
	d := newDiskTest(t)
	row := d.addDisk(t)
	e, v := d.scratch(t, "data")
	must(t, d.st.DiskFolders.Create(ctx, store.DiskFolder{ID: "f1", DiskID: row.ID, Name: v.Name, CreatedAt: time.Now()}))
	must(t, os.MkdirAll(d.folder(row, v.Name), 0o755))
	file := filepath.Join(d.folder(row, v.Name), "x")
	must(t, os.WriteFile(file, []byte("data"), 0o644))
	setState(t, d, row, disk.StateMissing)
	d.orphanOf(t, e, v)
	d.orphans(t)
	d.keptRowAndData(t, v, file)
}

func TestOrphanJobBacksUpThenRemovesFolder(t *testing.T) {
	ctx := context.Background()
	d := newDiskTest(t)
	row := d.addDisk(t)
	e, v := d.scratch(t, "data")
	d.ensure(t, v)
	must(t, os.WriteFile(filepath.Join(d.folder(row, v.Name), "x"), []byte("data"), 0o644))
	d.wFake.TarOut = []byte("tar")
	d.orphanOf(t, e, v)
	d.orphans(t)
	if !sawCall(d.wFake, "TarVolume("+v.Name+")") || !sawCall(d.wFake, "RemoveVolume("+v.Name+")") {
		t.Errorf("backup then remove expected: %v", callNames(d.wFake))
	}
	if _, err := os.Stat(d.folder(row, v.Name)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the folder is still there: %v", err)
	}
	if fs, _ := d.st.DiskFolders.ListByDisk(ctx, row.ID); len(fs) != 0 {
		t.Errorf("folder rows left: %+v", fs)
	}
	if _, err := d.orch.volumes.Get(ctx, v.ID); err == nil {
		t.Error("the orphan row is still there")
	}
}

// checkRig: a latched disk with a database tile that mounts a disk volume
// (stopped) and a web tile that does not (running).
func (d *diskTest) checkRig(t *testing.T) (db, web Tile) {
	t.Helper()
	row := d.addDisk(t)
	v := d.vol(t, "data")
	d.ensure(t, v)
	db = d.diskTile(t, "db", "data:/data")
	web = d.edgeT
	d.wFake.Containers = []docker.Container{
		{ID: "c-db", Name: "db", State: "exited", Labels: map[string]string{tile.LabelTile: db.ID, tile.LabelRole: "replica"}},
		{ID: "c-web", Name: "web", State: "running", Labels: map[string]string{tile.LabelTile: web.ID, tile.LabelRole: "replica"}},
	}
	d.unmount(t, "/disk")
	// a deploy finds the disk gone and latches it
	if got, err := d.orch.diskLeaf.Verify(context.Background(), row); err != nil || got.State != disk.StateMissing {
		t.Fatalf("verify on an unmounted disk = %q, %v; want it latched missing", got.State, err)
	}
	d.mount(t, "/disk") // it comes back; nothing sets ready yet
	return db, web
}

func (d *diskTest) deployJobs(t *testing.T, tl Tile) bool {
	t.Helper()
	j, ok, err := d.orch.jobRows.Last(context.Background(), tl.ID)
	must(t, err)
	return ok && j.Kind == string(kindDeploy)
}

func (d *diskTest) check(t *testing.T) Job {
	t.Helper()
	j, err := d.orch.CheckNodeDisk(context.Background(), adminP(), "w1")
	if j = d.run(t, j, err); j.State != job.Done {
		t.Fatalf("check disk: %s %s", j.State, j.Error)
	}
	return j
}

func TestCheckDiskSetsReadyAndDeploysOnlyTilesWithDiskVolumesThatAreNotRunning(t *testing.T) {
	d := newDiskTest(t)
	db, web := d.checkRig(t)
	if row, _, _ := d.orch.nodeDisk(context.Background(), "w1"); row.State != disk.StateMissing {
		t.Fatalf("state = %q, want missing before the check", row.State)
	}
	d.check(t)
	if row, _, _ := d.orch.nodeDisk(context.Background(), "w1"); row.State != disk.StateReady {
		t.Errorf("state = %q, want ready", row.State)
	}
	if !d.deployJobs(t, db) {
		t.Error("the stopped tile with a disk volume was not deployed")
	}
	if d.deployJobs(t, web) {
		t.Error("the running tile with no disk volume was deployed")
	}
	evs, _ := d.orch.SecurityLog(context.Background(), SecurityFilter{})
	if !slices.ContainsFunc(evs, func(e SecurityEvent) bool { return e.Action == "disk.check" }) {
		t.Error("no disk.check in the security log")
	}
}

func TestCheckDiskLeavesAHealthyTileWithoutDiskVolumesAlone(t *testing.T) {
	d := newDiskTest(t)
	_, web := d.checkRig(t)
	d.check(t)
	if d.deployJobs(t, web) {
		t.Error("a healthy tile with no disk volume was deployed")
	}
}

// A disk that comes back stays missing until Check disk: nothing the
// controller reads or pushes sets ready.
func TestNoAutoReadyWhenDiskReturns(t *testing.T) {
	ctx := context.Background()
	d := newDiskTest(t)
	row := d.addDisk(t)
	setState(t, d, row, disk.StateMissing)
	n, _ := d.st.Nodes.Get(ctx, "w1")
	_ = d.orch.reconcileDisks(ctx, n, worker.Facts{DisksRead: true})
	_, _ = d.orch.NodeDisk(ctx, "w1")
	_, _, _ = d.orch.dataDiskOf(ctx, "w1")
	a := diskAdapter{d.orch}
	if st, err := a.State(ctx, "w1"); err != nil || st != volume.DiskNotReady {
		t.Errorf("state = %v, %v", st, err)
	}
	var me *volume.MissingError
	if _, err := a.Place(ctx, "w1", "x"); !errors.As(err, &me) {
		t.Errorf("Place err = %v, want *volume.MissingError", err)
	}
	if _, err := a.Usage(ctx, "w1", volume.UseEmpty, "x"); !errors.As(err, &me) {
		t.Errorf("Usage err = %v, want *volume.MissingError", err)
	}
	if got, _ := d.st.NodeDisks.Get(ctx, row.ID); got.State != disk.StateMissing {
		t.Errorf("state = %q, want missing", got.State)
	}
	d.check(t)
	if got, _ := d.st.NodeDisks.Get(ctx, row.ID); got.State != disk.StateReady {
		t.Errorf("state = %q after Check disk, want ready", got.State)
	}
}

// removable is a node w2 with a disk row; the disk itself is /disk on the rig.
func (d *diskTest) removable(t *testing.T) (*dockerfake.Fake, store.NodeDisk) {
	t.Helper()
	f, _ := seedRemovable(t, d.twoNodes, "w2")
	d.mount(t, "/disk")
	row, err := d.orch.diskLeaf.AddPath(context.Background(), "w2", "/disk", "inst")
	must(t, err)
	f.TarOut = []byte("tar")
	fakeUninstall(t, nil)
	return f, row
}

func (d *diskTest) removeW2(t *testing.T) {
	t.Helper()
	j, err := d.orch.RemoveNode(context.Background(), adminP(), "w2")
	if j = d.run(t, j, err); j.State != job.Done {
		t.Fatalf("remove: %s %s", j.State, j.Error)
	}
}

func TestRemoveNodeDropsDiskRows(t *testing.T) {
	ctx := context.Background()
	d := newDiskTest(t)
	_, row := d.removable(t)
	_, err := d.orch.diskLeaf.Place(ctx, row, "stackr-vol-folderonly")
	must(t, err)
	d.removeW2(t)
	if _, ok, err := d.orch.nodeDisk(ctx, "w2"); ok || err != nil {
		t.Errorf("disk row after remove: %v, %v", ok, err)
	}
	if fs, _ := d.st.DiskFolders.ListByDisk(ctx, row.ID); len(fs) != 0 {
		t.Errorf("folder rows left: %+v", fs)
	}
	if _, err := os.Stat(d.folder(row, "stackr-vol-folderonly")); err != nil {
		t.Errorf("the folder on the disk was touched: %v", err)
	}
}

func TestRemoveNodeBacksUpAFolderThatHasNoObject(t *testing.T) {
	ctx := context.Background()
	d := newDiskTest(t)
	f, row := d.removable(t)
	_, err := d.orch.diskLeaf.Place(ctx, row, "stackr-vol-folderonly")
	must(t, err)
	d.removeW2(t)
	names := callNames(f)
	mk := slices.Index(names, "CreateVolume(stackr-vol-folderonly)")
	tar := slices.Index(names, "TarVolume(stackr-vol-folderonly)")
	if mk < 0 || tar < mk {
		t.Errorf("want the object made, then tarred: %v", names)
	}
}

func TestRemoveNodeSkipsDiskHelperContainers(t *testing.T) {
	d := newDiskTest(t)
	f, _ := d.removable(t)
	f.Containers = append(f.Containers, docker.Container{
		ID: "dh1", Name: "stackr-disk-abc123", State: "running",
		Labels: map[string]string{docker.LabelManaged: "true", installspec.LabelRole: diskHelperRole},
	})
	d.removeW2(t)
	if sawCall(f, "Stop(dh1)") || !sawCall(f, "Stop(c1)") {
		t.Errorf("want c1 stopped and the disk helper left: %v", callNames(f))
	}
}

func verify() hostdisk.Request {
	return hostdisk.Request{Op: "verify", Kind: "path", Mount: "/disk", DiskID: "d1", Owner: "w1"}
}

func helperTest(t *testing.T) (*twoNodes, *diskHost) {
	t.Helper()
	n := newTwoNodes(t)
	h := n.orch.dh
	h.image = func(context.Context) (string, error) { return "stackr:test", nil }
	return n, h
}

func TestHelperHasADeadlineAndIsRemovedAfterCancel(t *testing.T) {
	t.Run("deadline", func(t *testing.T) {
		n, h := helperTest(t)
		h.short = 50 * time.Millisecond
		n.wFake.WaitBlock, n.wFake.RunID = true, "h1"
		start := time.Now()
		_, err := h.Disk(context.Background(), "w1", verify())
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
			t.Fatalf("err = %v after %v, want the deadline", err, time.Since(start))
		}
		if !sawCall(n.wFake, "StopRemove(h1)") {
			t.Errorf("helper not removed: %v", callNames(n.wFake))
		}
		s := n.wFake.Specs[0]
		if !strings.HasPrefix(s.Name, "stackr-disk-") || s.Labels[installspec.LabelRole] != diskHelperRole || !s.Privileged || s.Cmd[1] != "disk" {
			t.Errorf("spec = %+v", s)
		}
		if _, err := hostdisk.DecodeRequest(s.Cmd[2]); err != nil {
			t.Errorf("the request on the command line: %v", err)
		}
	})
	t.Run("cancel", func(t *testing.T) {
		n, h := helperTest(t)
		n.wFake.WaitBlock, n.wFake.RunID = true, "h2"
		ctx, cancel := context.WithCancel(context.Background())
		go func() { time.Sleep(30 * time.Millisecond); cancel() }()
		if _, err := h.Disk(ctx, "w1", verify()); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want canceled", err)
		}
		if !sawCall(n.wFake, "StopRemove(h2)") {
			t.Errorf("helper not removed after the cancel: %v", callNames(n.wFake))
		}
	})
	t.Run("no result line is a crash", func(t *testing.T) {
		n, h := helperTest(t)
		n.wFake.RunID, n.wFake.LogsOut = "h3", "panic: boom"
		if _, err := h.Disk(context.Background(), "w1", verify()); err == nil || !strings.Contains(err.Error(), "crashed") {
			t.Errorf("err = %v, want a crash", err)
		}
	})
	t.Run("a refusal is a result", func(t *testing.T) {
		n, h := helperTest(t)
		n.wFake.RunID = "h4"
		n.wFake.LogsOut = "noise\n" + hostdisk.EncodeResult(hostdisk.Result{Error: &hostdisk.Error{Code: hostdisk.CodeDiskMissing, Message: "gone"}})
		res, err := h.Disk(context.Background(), "w1", verify())
		if err != nil || res.Error == nil || res.Error.Code != hostdisk.CodeDiskMissing {
			t.Errorf("res = %+v, err = %v", res, err)
		}
	})
}

func TestOldDiskHelpersAreSwept(t *testing.T) {
	n, h := helperTest(t)
	role := func(deadline string) map[string]string {
		return map[string]string{installspec.LabelRole: diskHelperRole, labelDiskDeadline: deadline}
	}
	n.wFake.Containers = []docker.Container{
		{ID: "old", Name: "stackr-disk-old", State: "running", Labels: role("1")},
		{ID: "live", Name: "stackr-disk-live", State: "running", Labels: role(fmt.Sprint(time.Now().Add(time.Hour).Unix()))},
	}
	n.wFake.RunID = "h5"
	n.wFake.LogsOut = hostdisk.EncodeResult(hostdisk.Result{Disk: &hostdisk.Fact{}})
	if _, err := h.Disk(context.Background(), "w1", verify()); err != nil {
		t.Fatal(err)
	}
	if !sawCall(n.wFake, "StopRemove(old)") || sawCall(n.wFake, "StopRemove(live)") {
		t.Errorf("want only the old helper swept: %v", callNames(n.wFake))
	}
}

func TestInProcessHostOnlyForTheControllerNode(t *testing.T) {
	ctx := context.Background()
	n := newTwoNodes(t)
	h := n.orch.dh
	if !h.inProcess(ctx, n.ctl.ID) || h.inProcess(ctx, "w1") {
		t.Error("a source-build panel runs the controller in process and a worker never")
	}
	n = newTwoNodes(t, diskInstalledPanel("v1.2.3"))
	h = n.orch.dh
	if h.inProcess(ctx, n.ctl.ID) || h.inProcess(ctx, "w1") {
		t.Error("an installed panel uses the helper everywhere")
	}
	n = newTwoNodes(t, diskInstalledPanel("v1.2.3"), withSetup(func(o *Orchestrator) { o.cfg.FakeHost = "fake" }))
	h = n.orch.dh
	if !h.inProcess(ctx, n.ctl.ID) {
		t.Error("a fake host runs the controller in process")
	}
}

// With no disk row the Docker calls are today's: no inspect before a create
// or a tar, one inspect for HoldsData.
func TestNodeWithoutDiskUnchanged(t *testing.T) {
	ctx := context.Background()
	n := newTwoNodes(t)
	v, _, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: n.edge.ID}, "data", nil)
	must(t, err)
	step := func(f func()) []string {
		before := len(callNames(n.wFake))
		f()
		return callNames(n.wFake)[before:]
	}
	got := step(func() { _, err = n.orch.volumes.Ensure(ctx, v); must(t, err) })
	if !slices.Equal(got, []string{"CreateVolume(" + v.Name + ")"}) {
		t.Errorf("ensure: %v", got)
	}
	got = step(func() { must(t, n.orch.volumes.Tar(ctx, v, &bytes.Buffer{}, false)) })
	if !slices.Equal(got, []string{"TarVolume(" + v.Name + ")"}) {
		t.Errorf("tar: %v", got)
	}
	got = step(func() { n.orch.volumes.HoldsData(ctx, v) })
	if !slices.Equal(got, []string{"InspectVolume(" + v.Name + ")"}) {
		t.Errorf("holds data: %v", got)
	}
}

// failDisks fails the row lookup once on is set.
type failDisks struct {
	store.NodeDiskStore
	on *atomic.Bool
}

func (f failDisks) GetByNode(ctx context.Context, id string) (store.NodeDisk, error) {
	if f.on.Load() {
		return store.NodeDisk{}, errors.New("db gone")
	}
	return f.NodeDiskStore.GetByNode(ctx, id)
}

// DL: a failed lookup of the row is a failure, never "no disk": nothing falls
// back to the Docker disk or to a plain volume.
func TestStateLookupErrorFailsClosed(t *testing.T) {
	ctx := context.Background()
	fail := &atomic.Bool{}
	d := newDiskTestLeaf(t, nil, func(s store.NodeDiskStore) store.NodeDiskStore { return failDisks{s, fail} })
	d.addDisk(t)
	v := d.vol(t, "data")
	tl := d.diskTile(t, "db", "data:/data")
	fail.Store(true)
	if _, _, err := d.orch.dataDiskOf(ctx, "w1"); err == nil || !strings.Contains(err.Error(), "db gone") {
		t.Errorf("dataDiskOf err = %v", err)
	}
	if _, _, err := d.orch.nodeDisk(ctx, "w1"); err == nil {
		t.Error("nodeDisk hid the error")
	}
	if _, err := d.orch.volumes.Ensure(ctx, v); err == nil {
		t.Error("ensure went on")
	}
	if !d.orch.volumes.HoldsData(ctx, v) || d.orch.volumes.SizeBytes(ctx, v) != -1 {
		t.Error("holds data must be true and the size unknown")
	}
	// the gate now returns the lookup error at once; a failed job is as good
	j, err := d.orch.Deploy(ctx, tl.ID)
	switch {
	case err != nil:
		if !strings.Contains(err.Error(), "db gone") {
			t.Errorf("deploy err = %v", err)
		}
	default:
		if j = d.wait(t, j); j.State != job.Failed || !strings.Contains(j.Error, "db gone") {
			t.Errorf("deploy: %s %q", j.State, j.Error)
		}
	}
	if n := volumeCreates(d.wFake); n != 0 {
		t.Errorf("%d volumes created", n)
	}
}

func TestDataDiskOf(t *testing.T) {
	ctx := context.Background()
	d := newDiskTest(t)
	if f, tot, err := d.orch.dataDiskOf(ctx, "w1"); err != nil || f != 0 || tot != 0 {
		t.Errorf("no row = %d, %d, %v; want the Docker disk (none reported here)", f, tot, err)
	}
	row := d.addDisk(t)
	if _, _, err := d.orch.dataDiskOf(ctx, "w1"); !errors.Is(err, errs.ErrRefused) { // a user-facing refusal, not a bare error
		t.Error("a disk nobody read has no numbers")
	}
	d.facts(t, worker.Facts{DisksRead: true, Disks: []hostdisk.Fact{{Path: "/disk", Free: 7, Total: 10}, {Path: "/x", Free: 1, Total: 2}}})
	if f, tot, err := d.orch.dataDiskOf(ctx, "w1"); err != nil || f != 7 || tot != 10 {
		t.Errorf("ready = %d, %d, %v", f, tot, err)
	}
	setState(t, d, row, disk.StateMissing)
	var me *disk.MissingError
	if _, _, err := d.orch.dataDiskOf(ctx, "w1"); !errors.As(err, &me) {
		t.Errorf("latched err = %v, want *disk.MissingError, never the Docker disk", err)
	}
}

func TestReconcileDisksPushesOnlyOnMismatch(t *testing.T) {
	ctx := context.Background()
	d := newDiskTest(t)
	n, _ := d.st.Nodes.Get(ctx, "w1")
	reg := func(r ...worker.DiskReg) worker.Facts { return worker.Facts{DisksRead: true, DiskRegs: r} }

	// no disk, nothing echoed: nothing to say
	must(t, d.orch.reconcileDisks(ctx, n, reg()))
	if d.put.pushes() != 0 {
		t.Fatalf("pushed with no disks: %d", d.put.pushes())
	}
	row := d.addDisk(t)
	base := d.put.pushes() // the add pushed once
	want := worker.DiskReg{ID: row.ID, Path: "/disk", Owner: "w1"}
	must(t, d.orch.reconcileDisks(ctx, n, reg(want)))
	if d.put.pushes() != base {
		t.Errorf("pushed although the worker holds the registry")
	}
	must(t, d.orch.reconcileDisks(ctx, n, reg())) // a worker that restarted empty
	if d.put.pushes() != base+1 || d.put.last()[0] != want {
		t.Errorf("empty worker: pushes %d, last %+v", d.put.pushes(), d.put.last())
	}
	must(t, d.orch.reconcileDisks(ctx, n, reg(worker.DiskReg{ID: "old", Path: "/old", Owner: "w1"}))) // a stale one
	if d.put.pushes() != base+2 {
		t.Errorf("stale registry not replaced")
	}
	must(t, d.orch.reconcileDisks(ctx, n, worker.Facts{})) // too old to say
	if d.put.pushes() != base+2 {
		t.Errorf("pushed to a worker that does not report disks")
	}
	// the last row of a node is gone: the worker is told to drop it
	must(t, d.st.NodeDisks.Delete(ctx, row.ID))
	must(t, d.orch.reconcileDisks(ctx, n, reg(want)))
	if got := d.put.last(); d.put.pushes() != base+3 || len(got) != 0 {
		t.Errorf("clear: pushes %d, last %+v", d.put.pushes(), got)
	}
}

// cached sizes never run a helper from the read: a miss answers unknown and
// starts one walk, whatever the number of reads.
type countHost struct {
	disk.Host
	mu sync.Mutex
	n  map[string]int
}

func (c *countHost) Disk(ctx context.Context, node string, r hostdisk.Request) (hostdisk.Result, error) {
	c.mu.Lock()
	c.n[r.Op]++
	c.mu.Unlock()
	return c.Host.Disk(ctx, node, r)
}

func (c *countHost) count(op string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[op]
}

func TestCachedSizesStartOneBackgroundWalk(t *testing.T) {
	ctx := context.Background()
	ch := &countHost{n: map[string]int{}}
	d := newDiskTestLeaf(t, func(d *diskTest) disk.Host { ch.Host = InProcessDisk(d.env); return ch }, nil)
	d.addDisk(t)
	v := d.vol(t, "data")
	d.ensure(t, v)
	row, _, _ := d.orch.nodeDisk(ctx, "w1")
	must(t, os.WriteFile(filepath.Join(d.folder(row, v.Name), "x"), make([]byte, 100), 0o644))
	a := diskAdapter{d.orch}
	before := ch.count("usage")
	first, err := a.Usage(ctx, "w1", volume.UseCached, v.Name)
	if err != nil || len(first) != 0 {
		t.Fatalf("first read = %+v, %v; want unknown, no wait", first, err)
	}
	for range 5 {
		_, _ = a.Usage(ctx, "w1", volume.UseCached, v.Name)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if u, _ := a.Usage(ctx, "w1", volume.UseCached, v.Name); u[v.Name].Bytes == 100 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	u, _ := a.Usage(ctx, "w1", volume.UseCached, v.Name)
	if u[v.Name].Bytes != 100 {
		t.Errorf("walked size = %+v, want 100 bytes", u)
	}
	if got := ch.count("usage") - before; got != 1 {
		t.Errorf("%d usage walks, want 1", got)
	}
}

func TestCheckDiskSkipsATileTheUserStopped(t *testing.T) {
	ctx := context.Background()
	d := newDiskTest(t)
	db, _ := d.checkRig(t)
	j, err := d.orch.StopTile(ctx, db.ID)
	if j = d.run(t, j, err); j.State != job.Done {
		t.Fatalf("stop: %s %s", j.State, j.Error)
	}
	d.check(t)
	if d.deployJobs(t, db) {
		t.Error("a tile the user stopped was deployed")
	}
}

// V2: the controller of an installed panel cannot see the host's folders.
func TestFolderDiskRefusedOnTheControllerOfAnInstalledPanel(t *testing.T) {
	ctx := context.Background()
	d := newDiskTest(t, diskInstalledPanel("1.2.3"))
	d.mount(t, "/disk")
	_, err := d.orch.ProbeNodeFolder(ctx, adminP(), d.ctl.ID, "/disk")
	if !errors.Is(err, errs.ErrRefused) || !strings.Contains(err.Error(), "Add the disk on a worker node") {
		t.Fatalf("probe on the controller: %v", err)
	}
	if _, err := d.orch.AddNodeFolder(ctx, adminP(), d.ctl.ID, "/disk"); !errors.Is(err, errs.ErrRefused) {
		t.Fatalf("add on the controller: %v", err)
	}
	if p, err := d.orch.ProbeNodeFolder(ctx, adminP(), "w1", "/disk"); err != nil || p.Code != "" {
		t.Fatalf("a worker stays allowed: %+v %v", p, err)
	}
	d = newDiskTest(t) // a source build keeps working
	d.mount(t, "/disk")
	if _, err := d.orch.ProbeNodeFolder(ctx, adminP(), d.ctl.ID, "/disk"); errors.Is(err, errs.ErrRefused) {
		t.Fatalf("a source build was refused: %v", err)
	}
}

// V3: the controller's tick puts its local worker's registry right, like the
// facts poll does for a worker node.
func TestControllerTickPushesTheLocalWorkersRegistry(t *testing.T) {
	ctx := context.Background()
	w := worker.New(worker.Config{StateDir: t.TempDir(), HostRoot: t.TempDir(), DockerSock: "/nonexistent"})
	t.Cleanup(w.Stop)
	d := newDiskTest(t, withoutHostBoot(), withSetup(func(o *Orchestrator) { o.localWorker = w }))
	must(t, d.st.NodeDisks.Create(ctx, store.NodeDisk{ID: "cd1", NodeID: d.ctl.ID, Kind: "path", MountPath: "/cdisk", State: disk.StateReady}))
	before := d.put.pushes()
	d.orch.controllerDiskAlert(ctx)
	if d.put.pushes() != before+1 || len(d.put.last()) != 1 || d.put.last()[0].ID != "cd1" {
		t.Fatalf("pushes %d -> %d, last %+v", before, d.put.pushes(), d.put.last())
	}
}

// V5: a slow first pull is not a dead mount, and a node that lost the image is pulled again once.
func TestHelperImagePullIsOutsideTheDeadlineAndRetriedOnce(t *testing.T) {
	t.Run("slow pull", func(t *testing.T) {
		n, h := helperTest(t)
		h.short = 50 * time.Millisecond
		n.wFake.PullFor = 300 * time.Millisecond
		n.wFake.RunID = "h6"
		n.wFake.LogsOut = hostdisk.EncodeResult(hostdisk.Result{Disk: &hostdisk.Fact{}})
		if _, err := h.Disk(context.Background(), "w1", verify()); err != nil {
			t.Fatalf("a slow pull hit the op deadline: %v", err)
		}
	})
	t.Run("hung pull", func(t *testing.T) { // R12: the pull has its own deadline
		n, h := helperTest(t)
		h.pullWait = 50 * time.Millisecond
		n.wFake.PullFor = time.Hour
		start := time.Now()
		if _, err := h.Disk(context.Background(), "w1", verify()); err == nil || time.Since(start) > 10*time.Second {
			t.Fatalf("a hung pull ran %v and returned %v", time.Since(start), err)
		}
	})
	t.Run("hung image resolution", func(t *testing.T) { // Q9: the deadline covers the ref lookup too
		_, h := helperTest(t)
		h.pullWait = 50 * time.Millisecond
		h.image = func(ctx context.Context) (string, error) { <-ctx.Done(); return "", ctx.Err() }
		start := time.Now()
		if _, err := h.Disk(context.Background(), "w1", verify()); err == nil || time.Since(start) > 10*time.Second {
			t.Fatalf("a hung image lookup ran %v and returned %v", time.Since(start), err)
		}
	})
	t.Run("image gone", func(t *testing.T) {
		n, h := helperTest(t)
		n.wFake.Err = map[string]error{"Run": docker.ErrNotFound}
		if _, err := h.Disk(context.Background(), "w1", verify()); !errors.Is(err, docker.ErrNotFound) {
			t.Fatalf("err = %v", err)
		}
		pulls, runs := 0, 0
		for _, c := range callNames(n.wFake) {
			switch {
			case strings.HasPrefix(c, "Pull("):
				pulls++
			case strings.HasPrefix(c, "Run("):
				runs++
			}
		}
		if pulls != 2 || runs != 2 {
			t.Errorf("pulls %d runs %d, want the image pulled again and one retry: %v", pulls, runs, callNames(n.wFake))
		}
	})
}

// V7: the deploy gate fails closed when the disk row cannot be read.
func TestDiskCheckFailsClosedOnARowLookupError(t *testing.T) {
	ctx := context.Background()
	fail := &atomic.Bool{}
	d := newDiskTestLeaf(t, nil, func(s store.NodeDiskStore) store.NodeDiskStore { return failDisks{s, fail} })
	d.addDisk(t)
	fail.Store(true)
	if _, err := d.orch.diskCheck(ctx, "w1"); err == nil || !strings.Contains(err.Error(), "db gone") {
		t.Fatalf("diskCheck err = %v, want the lookup error", err)
	}
}

// V8: a placement plan measures a disk volume now. The cache is cold here, and
// its unknown (-1) would skip the room check.
func TestPlacementPlanMeasuresADiskVolumeFresh(t *testing.T) {
	ctx := context.Background()
	d := newDiskTest(t)
	row := d.addDisk(t)
	v := d.vol(t, "data")
	_, err0 := d.orch.volumes.Ensure(ctx, v)
	must(t, err0)
	must(t, os.WriteFile(filepath.Join(d.folder(row, v.Name), "f"), make([]byte, 10), 0o644))
	l, err := d.orch.pmLine(ctx, d.edge, false, nil)
	must(t, err)
	if l.Bytes != 10 {
		t.Fatalf("plan line bytes = %d, want 10", l.Bytes)
	}
}

// V8: the pg-upgrade and restore room checks measure a disk volume now. The
// cache is cold here, and its unknown (-1) would pass any amount of free space.
func TestRoomChecksMeasureADiskVolumeFresh(t *testing.T) {
	ctx := context.Background()
	d := newDiskTest(t)
	row := d.addDisk(t)
	v := d.vol(t, "data")
	_, err := d.orch.volumes.Ensure(ctx, v)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(d.folder(row, v.Name), "f"), make([]byte, 10), 0o644))
	d.facts(t, worker.Facts{DisksRead: true, Disks: []hostdisk.Fact{{Path: "/disk", Free: 5, Total: 100}}})
	if err := d.orch.pgupRoom(ctx, pgChange{sv: v}); err == nil {
		t.Errorf("pg-upgrade room with 5 free for 10 bytes: %v", err)
	}
	if err := d.orch.restoreRoom(ctx, pitrSource{vol: v}, backup.Plan{}); err == nil {
		t.Error("restore room with 5 free for 10 bytes passed")
	}
}

// Q10: a forgotten placement node only skips the envs on it; any other env is
// still measured, and a volume lookup error is returned, not swallowed.
func TestPlanSizesSkipOnlyTheForgottenNodeAndReturnLookupErrors(t *testing.T) {
	ctx := context.Background()
	d := newDiskTest(t)
	row := d.addDisk(t)
	v := d.vol(t, "data")
	d.ensure(t, v)
	must(t, os.WriteFile(filepath.Join(d.folder(row, v.Name), "f"), make([]byte, 10), 0o644))
	es := []store.Environment{d.edge}
	sizes, err := d.orch.pmSizes(ctx, es, "some-other-node")
	must(t, err)
	if sizes[v.ID] != 10 {
		t.Fatalf("sizes = %v, want the env measured although another node is forgotten", sizes)
	}
	if sizes, err = d.orch.pmSizes(ctx, es, d.edge.NodeID); err != nil || len(sizes) != 0 {
		t.Fatalf("restored env sizes = %v %v, want none", sizes, err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := d.orch.pmSizes(cctx, es, ""); err == nil {
		t.Fatal("a volume lookup error was swallowed")
	}
}

// R11: a placement plan measures its volumes once, fresh: one helper run for
// the node, not one per volume per reader.
func TestPlacementPlanMeasuresOncePerNode(t *testing.T) {
	ctx := context.Background()
	ch := &countHost{n: map[string]int{}}
	d := newDiskTestLeaf(t, func(d *diskTest) disk.Host { ch.Host = InProcessDisk(d.env); return ch }, nil)
	d.addDisk(t)
	row, _, _ := d.orch.nodeDisk(ctx, "w1")
	for _, slug := range []string{"data", "more"} {
		v := d.vol(t, slug)
		d.ensure(t, v)
		must(t, os.WriteFile(filepath.Join(d.folder(row, v.Name), "f"), make([]byte, 10), 0o644))
	}
	pl := store.Placement{ID: "pl1", Name: "pl", NodeID: "w1", OpenToAll: true, CreatedAt: time.Now().UTC()}
	must(t, d.st.Placements.Create(ctx, pl))
	must(t, d.st.Environments.SetPlacement(ctx, d.edge.ID, pl.ID))
	before := ch.count("usage")
	plan, err := d.orch.PlanPlacementMove(ctx, "pl", d.ctl.Name)
	must(t, err)
	if len(plan.Envs) != 1 || plan.Envs[0].Bytes != 20 {
		t.Fatalf("plan envs = %+v, want 20 bytes", plan.Envs)
	}
	if got := ch.count("usage") - before; got != 1 {
		t.Errorf("%d usage runs for the plan, want 1", got)
	}
}

// The controller of an installed panel refuses a whole disk unless its own
// mount table shows the disks bind; the folder refusal only shows as the
// drawer's reason when no whole disk can be added either. A host whose mounts
// would allow the bind is told to upgrade or rerun the installer instead.
func TestDeviceDiskNeedsTheBindOnTheControllerOfAnInstalledPanel(t *testing.T) {
	ctx := context.Background()
	mi := filepath.Join(t.TempDir(), "mountinfo")
	host := t.TempDir()
	d := newDiskTest(t, diskInstalledPanel("1.2.3"), withSetup(func(o *Orchestrator) {
		o.cfg.SelfMountinfo = mi
		o.cfg.HostRoot = host
	}))
	must(t, os.MkdirAll(filepath.Join(host, "proc/1"), 0o755))
	hostTable := func(opt string) {
		must(t, os.WriteFile(filepath.Join(host, "proc/1/mountinfo"), []byte("1 0 8:1 / / rw "+opt+" - ext4 /dev/sda1 rw\n"), 0o600))
	}
	must(t, os.WriteFile(mi, []byte("1 0 8:1 / / rw - ext4 /dev/sda1 rw\n"), 0o600))
	pick := hostdisk.Device{ID: "x", Path: "/dev/sdb"}
	hostTable("") // private: nothing to upgrade to
	cannot := "This server cannot show the panel a disk added later. Add the disk on a worker node."
	if _, err := d.orch.NodeDevices(ctx, adminP(), d.ctl.ID); !errors.Is(err, errs.ErrRefused) || !strings.Contains(err.Error(), cannot) {
		t.Fatalf("devices without the bind: %v", err)
	}
	if _, err := d.orch.AddNodeDevice(ctx, adminP(), d.ctl.ID, pick, "sdb", false); !errors.Is(err, errs.ErrRefused) || !strings.Contains(err.Error(), cannot) {
		t.Fatalf("add without the bind: %v", err)
	}
	if p, err := d.orch.NodeDiskPanel(ctx, d.ctl.ID); err != nil || p.Refusal == "" {
		t.Fatalf("panel refusal without the bind: %+v %v", p, err)
	}
	hostTable("shared:1") // the host would allow it: the panel just lacks it
	if _, err := d.orch.NodeDevices(ctx, adminP(), d.ctl.ID); !errors.Is(err, errs.ErrRefused) || !strings.Contains(err.Error(), "Upgrade the panel once more, or rerun the installer, to let it see this server's disks.") {
		t.Fatalf("devices on an upgradable host: %v", err)
	}
	// the bind is there but cut off from the host (not a slave): refused
	must(t, os.WriteFile(mi, []byte("1 0 8:1 / / rw - ext4 /dev/sda1 rw\n2 1 8:1 /x /host/var/lib/stackr-disks ro - ext4 /dev/sda1 rw\n"), 0o600))
	if err := d.orch.deviceDiskOK(ctx, d.ctl); !errors.Is(err, errs.ErrRefused) {
		t.Fatalf("a bind host mounts no longer reach: %v", err)
	}
	must(t, os.WriteFile(mi, []byte("1 0 8:1 / / rw - ext4 /dev/sda1 rw\n2 1 8:1 /x /host/var/lib/stackr-disks ro master:1 - ext4 /dev/sda1 rw\n"), 0o600))
	if err := d.orch.deviceDiskOK(ctx, d.ctl); err != nil {
		t.Fatalf("with the bind: %v", err)
	}
	if p, err := d.orch.NodeDiskPanel(ctx, d.ctl.ID); err != nil || p.Refusal != "" {
		t.Fatalf("a whole disk is possible, no drawer refusal: %+v %v", p, err)
	}
	if err := d.orch.deviceDiskOK(ctx, store.Node{ID: "w1"}); err != nil {
		t.Fatalf("a worker stays allowed: %v", err)
	}
}

// A node that is itself a container refuses the picker and the add from the
// helper's list, before anything is queued.
func TestDeviceDiskRefusedOnAContainerNode(t *testing.T) {
	ctx := context.Background()
	x := newXFSTest(t)
	pick := x.pick(t)
	must(t, os.MkdirAll(filepath.Join(x.env.Root, "run/systemd"), 0o755))
	must(t, os.WriteFile(filepath.Join(x.env.Root, "run/systemd/container"), []byte("lxc\n"), 0o644))
	want := "This node is a container and cannot mount a disk. Use a folder disk."
	var he *hostdisk.Error
	if _, err := x.orch.NodeDevices(ctx, adminP(), "w1"); !errors.As(err, &he) || he.Message != want || !errors.Is(err, errs.ErrRefused) || err.Error() != want {
		t.Fatalf("devices on a container: %v", err)
	}
	if _, err := x.orch.AddNodeDevice(ctx, adminP(), "w1", pick, "sdb", false); !errors.Is(err, errs.ErrRefused) || !strings.Contains(err.Error(), want) {
		t.Fatalf("add on a container: %v", err)
	}
}

// An xfs adopt already under way resumes on the controller even when the
// panel lacks the bind; a fresh one is refused.
func TestXFSAdoptResumeSkipsTheBindCheck(t *testing.T) {
	ctx := context.Background()
	mi := filepath.Join(t.TempDir(), "mountinfo")
	d := newDiskTest(t, diskInstalledPanel("1.2.3"), withSetup(func(o *Orchestrator) { o.cfg.SelfMountinfo = mi }))
	must(t, os.WriteFile(mi, []byte("1 0 8:1 / / rw - ext4 /dev/sda1 rw\n"), 0o600))
	row := store.NodeDisk{ID: "xd1", NodeID: "old", Kind: disk.KindXFS, MountPath: hostdisk.MountPoint("xd1"), State: disk.StateReady}
	must(t, d.st.NodeDisks.Create(ctx, row))
	cannot := "This server cannot show the panel a disk added later"
	if _, err := d.orch.AdoptDisk(ctx, adminP(), d.ctl.ID, "xd1", row.MountPath, d.ctl.Name); err == nil || !strings.Contains(err.Error(), cannot) {
		t.Fatalf("a fresh adopt: %v", err)
	}
	row.State = disk.StateAdopting
	must(t, d.st.NodeDisks.Update(ctx, row))
	if _, err := d.orch.AdoptDisk(ctx, adminP(), d.ctl.ID, "xd1", row.MountPath, ""); err != nil && strings.Contains(err.Error(), cannot) {
		t.Fatalf("an adopt under way was refused: %v", err)
	}
}

type ioHost struct{}

func (ioHost) Disk(context.Context, string, hostdisk.Request) (hostdisk.Result, error) {
	return hostdisk.Result{Error: &hostdisk.Error{Code: hostdisk.CodeIO, Message: "read the stamp: read /host/var/lib/stackr-disks/d1/.stackr-disk: input/output error"}}, nil
}

// Check disk on a disk that still gives I/O errors says so in one sentence;
// the raw error goes to the job log.
func TestDiskCheckIOErrorIsReadable(t *testing.T) {
	ctx := context.Background()
	broken := &atomic.Bool{}
	d := newDiskTestLeaf(t, func(d *diskTest) disk.Host { return switchHost{InProcessDisk(d.env), ioHost{}, broken} }, nil)
	d.addDisk(t)
	broken.Store(true)
	var log strings.Builder
	err := d.orch.runDiskCheck(ctx, &jobs.Run{Log: &log}, diskJob{NodeID: "w1"})
	if err == nil || err.Error() != "The disk still gives I/O errors. Fix it, then check again." {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(log.String(), "input/output error") {
		t.Errorf("log = %q, want the raw error", log.String())
	}
}

type mountRefuseHost struct{}

func (mountRefuseHost) Disk(_ context.Context, _ string, r hostdisk.Request) (hostdisk.Result, error) {
	if r.Op == "list" {
		return hostdisk.Result{Devices: []hostdisk.Device{{ID: "dev1", FSUUID: "uuid-1"}}}, nil
	}
	return hostdisk.Result{Error: &hostdisk.Error{Code: hostdisk.CodeBusy, Message: "mount /x: busy"}}, nil
}

// Check disk on a missing xfs disk mounts it first; a refused mount shows the
// refusal and the raw error goes to the job log.
func TestDiskCheckMissingXFSMountsFirst(t *testing.T) {
	ctx := context.Background()
	refuse := &atomic.Bool{}
	d := newDiskTestLeaf(t, func(d *diskTest) disk.Host { return switchHost{InProcessDisk(d.env), mountRefuseHost{}, refuse} }, nil)
	row := d.addDisk(t)
	row.Kind, row.FSUUID, row.State = disk.KindXFS, "uuid-1", disk.StateMissing
	must(t, d.st.NodeDisks.Update(ctx, row))
	refuse.Store(true)
	var log strings.Builder
	err := d.orch.runDiskCheck(ctx, &jobs.Run{Log: &log}, diskJob{NodeID: "w1"})
	if err == nil || err.Error() != "The mount point or the disk is in use by something else." {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(log.String(), "mount /x: busy") {
		t.Errorf("log = %q, want the raw error", log.String())
	}
}

// The drawer's last check time is the newer of the erroring latch and the
// failed check job.
func TestLastCheckAtIsTheNewerOfLatchAndFailedCheck(t *testing.T) {
	ctx := context.Background()
	d := newDiskTest(t)
	row := d.addDisk(t)
	failed := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	must(t, d.st.Jobs.Create(ctx, store.Job{
		ID: "chk1", Kind: string(kindDiskCheck), State: job.Failed, Error: "still bad",
		Payload: `{"node_id":"w1"}`, CreatedAt: failed, FinishedAt: &failed,
	}))
	d.orch.latchErroring(ctx, row)
	p, err := d.orch.NodeDiskPanel(ctx, "w1")
	must(t, err)
	if p.LastCheckErr != "still bad" || !p.LastCheckAt.After(failed) {
		t.Errorf("LastCheckAt = %v (err %q), want the latch time after %v", p.LastCheckAt, p.LastCheckErr, failed)
	}
}
