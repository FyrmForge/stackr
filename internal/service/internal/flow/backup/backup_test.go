package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	bk "github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
)

var ctx = context.Background()

type vipStub struct{}

func (vipStub) Set(context.Context, string, []string, []string) error {
	return nil
}

func (vipStub) Remove(context.Context, string) error {
	return nil
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type world struct {
	f    *Flow
	fake *dockerfake.Fake
	dest store.BackupDest
	vol  store.Volume
	api  store.Tile
	st   *store.Store
}

// setup: a volume "data" mounted by tile "api" (one running replica "r1"),
// and the install's local destination.
func setup(t *testing.T) *world {
	s := storetest.Store(t)
	fake := dockerfake.New()
	dir := t.TempDir()
	f := &Flow{
		Backups: bk.New(s.BackupDests, s.BackupSchedules, s.BackupRuns),
		Volumes: volume.New(s.Volumes, fake),
		Tiles:   tile.New(s.Tiles, fake, vipStub{}),
		Scratch: filepath.Join(dir, "scratch"),
	}
	dest, err := f.Backups.EnsureLocal(ctx, filepath.Join(dir, "archives"))
	must(t, err)
	v, _, err := f.Volumes.Declare(ctx, volume.Scope{Kind: "env", ID: "e1"}, "data", nil)
	must(t, err)
	api := store.Tile{ID: "t1", Slug: "api"}
	fake.Containers = []docker.Container{{
		ID:     "r1",
		State:  "running",
		Labels: map[string]string{tile.LabelTile: "t1", tile.LabelRole: "replica"},
	}}
	fake.TarOut = tarGz(t, "hello.txt", "hi")
	return &world{
		f:    f,
		fake: fake,
		dest: dest,
		vol:  v,
		api:  api,
		st:   s,
	}
}

func tarGz(t *testing.T, name, body string) []byte {
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	must(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}))
	_, err := tw.Write([]byte(body))
	must(t, err)
	must(t, tw.Close())
	must(t, gz.Close())
	return b.Bytes()
}

func (w *world) spec(keep int) Spec {
	return Spec{
		Dest:    w.dest,
		Prefix:  bk.Prefix("o1", w.vol.ID, "s1"),
		Trigger: "schedule",
		Keep:    keep,
	}
}

func order(f *dockerfake.Fake) []string {
	var out []string
	for _, c := range f.Calls() {
		switch c.Method {
		case "Pause", "Unpause", "Stop", "Start", "TarVolume", "UntarVolume", "ExecStream":
			out = append(out, c.Method)
		}
	}
	return out
}

// Local round trip: pause, tar, thaw; the stored archive is encrypted; the
// restore backs the target up first, verifies, stops, untars, starts.
func TestLocalRoundTripAndRestoreOrder(t *testing.T) {
	w := setup(t)
	sub := Subject{Volume: w.vol, Holders: []store.Tile{w.api}}
	r, err := w.f.Backup(ctx, sub, w.spec(0), io.Discard)
	must(t, err)
	if r.Status != bk.Done || r.ObjectKey == "" {
		t.Fatalf("run = %+v", r)
	}
	if got := order(w.fake); !slices.Equal(got, []string{"Pause", "TarVolume", "Unpause"}) {
		t.Errorf("backup order = %v", got)
	}
	stored, err := os.ReadFile(filepath.Join(w.dest.Endpoint, r.ObjectKey))
	must(t, err)
	if bytes.Contains(stored, []byte("hello.txt")) || bytes.HasPrefix(stored, []byte{0x1f, 0x8b}) {
		t.Error("the archive is stored in the clear")
	}

	before := len(w.fake.Calls())
	must(t, w.f.Restore(ctx, Restore{
		RunID:          r.ID,
		SourceVolumeID: w.vol.ID,
		Target:         sub,
		Pre:            Spec{Dest: w.dest, Prefix: bk.Prefix("o1", w.vol.ID, "")},
	}, io.Discard))
	var got []string
	for _, c := range w.fake.Calls()[before:] {
		switch c.Method {
		case "Pause", "Unpause", "Stop", "Start", "TarVolume", "UntarVolume":
			got = append(got, c.Method)
		}
	}
	if want := []string{"Pause", "TarVolume", "Unpause", "Stop", "UntarVolume", "Start"}; !slices.Equal(got, want) {
		t.Errorf("restore order = %v, want %v", got, want)
	}
	if !bytes.Equal(w.fake.Untarred, w.fake.TarOut) {
		t.Error("the restored bytes are not the archive")
	}
	runs, err := w.f.Backups.Runs(ctx, w.vol.ID)
	must(t, err)
	if len(runs) != 2 || runs[0].Trigger != bk.PreRestore {
		t.Errorf("runs = %+v", runs)
	}
}

// Pre-restore archives are pruned after a good restore, not before and not
// after a failed one.
func TestPreRestorePrunedAfterRestore(t *testing.T) {
	w := setup(t)
	sub := Subject{Volume: w.vol, Holders: []store.Tile{w.api}}
	r, err := w.f.Backup(ctx, sub, w.spec(0), io.Discard)
	must(t, err)
	pre := Spec{Dest: w.dest, Prefix: bk.Prefix("o1", w.vol.ID, ""), Keep: 1}
	dir := filepath.Join(w.dest.Endpoint, pre.Prefix)
	must(t, os.MkdirAll(dir, 0o755))
	for _, n := range []string{"20200101-000000-old.tar.gz.age", "20200102-000000-old.tar.gz.age"} {
		must(t, os.WriteFile(filepath.Join(dir, n), nil, 0o600))
	}
	must(t, w.f.Restore(ctx, Restore{RunID: r.ID, SourceVolumeID: w.vol.ID, Target: sub, Pre: pre}, io.Discard))
	keys, err := open(w.dest).List(ctx, pre.Prefix+"/")
	must(t, err)
	if len(keys) != 1 || strings.Contains(keys[0], "-old.") {
		t.Errorf("after restore: %v", keys)
	}
}

// The backup taken before repairing a half written volume counts for nothing:
// it must not push good archives out.
func TestNoPreRestorePruneForAHalfWrittenTarget(t *testing.T) {
	w := setup(t)
	sub := Subject{Volume: w.vol, Holders: []store.Tile{w.api}}
	r, err := w.f.Backup(ctx, sub, w.spec(0), io.Discard)
	must(t, err)
	pre := Spec{Dest: w.dest, Prefix: bk.Prefix("o1", w.vol.ID, ""), Keep: 1}
	dir := filepath.Join(w.dest.Endpoint, pre.Prefix)
	must(t, os.MkdirAll(dir, 0o755))
	must(t, os.WriteFile(filepath.Join(dir, "20200101-000000-old.tar.gz.age"), nil, 0o600))
	must(t, w.f.Restore(ctx, Restore{RunID: r.ID, SourceVolumeID: w.vol.ID, Target: sub, Pre: pre, TargetHalf: true}, io.Discard))
	keys, err := open(w.dest).List(ctx, pre.Prefix+"/")
	must(t, err)
	if len(keys) != 2 {
		t.Errorf("after restore: %v", keys)
	}
}

// A corrupt archive fails verification before anything is stopped or wiped.
func TestCorruptArchiveTouchesNothing(t *testing.T) {
	w := setup(t)
	w.fake.TarOut = []byte("not a tarball")
	sub := Subject{Volume: w.vol, Holders: []store.Tile{w.api}}
	r, err := w.f.Backup(ctx, sub, w.spec(0), io.Discard)
	must(t, err)
	w.fake.TarOut = tarGz(t, "x", "y") // the pre-restore backup is fine
	before := len(w.fake.Calls())
	err = w.f.Restore(ctx, Restore{
		RunID:          r.ID,
		SourceVolumeID: w.vol.ID,
		Target:         sub,
		Pre:            Spec{Dest: w.dest, Prefix: bk.Prefix("o1", w.vol.ID, "")},
	}, io.Discard)
	if err == nil {
		t.Fatal("a corrupt archive restored")
	}
	for _, c := range w.fake.Calls()[before:] {
		if c.Method == "Stop" || c.Method == "UntarVolume" {
			t.Errorf("%s ran before the archive was verified", c.Method)
		}
	}
}

func TestDumpRoundTripAndPrune(t *testing.T) {
	w := setup(t)
	w.fake.ExecOut = "CREATE TABLE t();"
	sub := Subject{
		Volume: w.vol,
		Engine: w.api,
		Dump:   []string{"pg_dump"},
		Load:   []string{"psql"},
	}
	_, err := w.f.Backup(ctx, sub, w.spec(1), io.Discard)
	must(t, err)
	r, err := w.f.Backup(ctx, sub, w.spec(1), io.Discard)
	must(t, err)
	keys, err := open(w.dest).List(ctx, w.spec(1).Prefix+"/")
	must(t, err)
	if len(keys) != 1 || keys[0] != r.ObjectKey {
		t.Errorf("after prune: %v", keys)
	}
	must(t, w.f.Restore(ctx, Restore{
		RunID:          r.ID,
		SourceVolumeID: w.vol.ID,
		Target:         sub,
		Pre:            Spec{Dest: w.dest, Prefix: bk.Prefix("o1", w.vol.ID, "")},
	}, io.Discard))
	if string(w.fake.ExecIn) != "CREATE TABLE t();" {
		t.Errorf("psql got %q", w.fake.ExecIn)
	}
	// A dump never restores into a plain volume.
	if err := w.f.Restore(ctx, Restore{
		RunID:          r.ID,
		SourceVolumeID: w.vol.ID,
		Target:         Subject{Volume: w.vol},
		Pre:            w.spec(0),
	}, io.Discard); err == nil {
		t.Error("a dump restored as a tarball")
	}
}

func TestPanelArchive(t *testing.T) {
	w := setup(t)
	p := Panel{
		MasterKey:   "mk",
		Version:     "v1.2.3",
		RecoveryPub: testRecovery.Recipient().String(),
		RecoveryGen: 2,
		MasterGen:   3,
		InstallID:   "i1",
		Vacuum:      func(_ context.Context, path string) error { return os.WriteFile(path, []byte("sqlite"), 0o600) },
	}
	r, err := w.f.PanelBackup(ctx, p, w.dest, 0, io.Discard)
	must(t, err)
	f, err := os.Open(filepath.Join(w.dest.Endpoint, r.ObjectKey))
	must(t, err)
	defer func() { _ = f.Close() }()
	// Only the recovery key opens it, and the generation is stamped in the
	// archive, on the run and in the object name.
	if _, err := age.Decrypt(f, newTestKey(t)); err == nil {
		t.Error("an unrelated key opened the panel archive")
	}
	if r.RecoveryGen != 2 || !strings.HasSuffix(r.ObjectKey, "-panel-g2.tar.gz.age") {
		t.Errorf("run gen %d, key %s", r.RecoveryGen, r.ObjectKey)
	}
	if got, _ := w.f.Backups.GetRun(ctx, r.ID); r.MasterGen != 3 || got.MasterGen != 3 {
		t.Errorf("master gen on the run = %d, stored %d", r.MasterGen, got.MasterGen)
	}
	_, err = f.Seek(0, io.SeekStart)
	must(t, err)
	dec, err := age.Decrypt(f, testRecovery)
	must(t, err)
	gz, err := gzip.NewReader(dec)
	must(t, err)
	tr := tar.NewReader(gz)
	var names []string
	for h, err := tr.Next(); err == nil; h, err = tr.Next() {
		names = append(names, h.Name)
	}
	if !slices.Equal(names, []string{"stackr.db", "keys/master.key", "VERSION", "RECOVERY", "MASTERGEN", "INSTALLID"}) {
		t.Errorf("members = %v", names)
	}
	p.MasterKey = ""
	if _, err := w.f.PanelBackup(ctx, p, w.dest, 0, io.Discard); err == nil {
		t.Error("a panel backup without the master key succeeded")
	}
}

// The panel archive carries the proxy's volume tree as caddy.tar.gz; a
// scheduled run is marked so; a proxy volume that cannot be read is logged
// and the archive still lands.
func TestPanelArchiveCaddy(t *testing.T) {
	w := setup(t)
	p := Panel{
		MasterKey:   "mk",
		Version:     "v1.2.3",
		RecoveryPub: testRecovery.Recipient().String(),
		RecoveryGen: 1,
		InstallID:   "i1",
		Trigger:     "schedule",
		Vacuum:      func(_ context.Context, path string) error { return os.WriteFile(path, []byte("sqlite"), 0o600) },
		Caddy: func(_ context.Context, out io.Writer) error {
			_, err := out.Write(tarGz(t, "data/certs/a.crt", "pem"))
			return err
		},
	}
	r, err := w.f.PanelBackup(ctx, p, w.dest, 0, io.Discard)
	must(t, err)
	if r.Trigger != "schedule" {
		t.Errorf("trigger = %q", r.Trigger)
	}
	got := panelMembers(t, filepath.Join(w.dest.Endpoint, r.ObjectKey))
	if !slices.Equal(got.names, []string{"stackr.db", "keys/master.key", "VERSION", "RECOVERY", "MASTERGEN", "INSTALLID", "caddy.tar.gz"}) {
		t.Fatalf("members = %v", got.names)
	}
	gz, err := gzip.NewReader(bytes.NewReader(got.bodies["caddy.tar.gz"]))
	must(t, err)
	h, err := tar.NewReader(gz).Next()
	if err != nil || h.Name != "data/certs/a.crt" {
		t.Errorf("caddy tree = %v %v", h, err)
	}

	p.Caddy = func(context.Context, io.Writer) error { return errors.New("no such volume") }
	var log bytes.Buffer
	r, err = w.f.PanelBackup(ctx, p, w.dest, 0, &log)
	must(t, err)
	if got := panelMembers(t, filepath.Join(w.dest.Endpoint, r.ObjectKey)); slices.Contains(got.names, "caddy.tar.gz") {
		t.Errorf("a failed proxy tar was archived: %v", got.names)
	}
	if !strings.Contains(log.String(), "proxy volume not archived") {
		t.Errorf("log = %q", log.String())
	}
}

// With every optional member present the archive holds exactly
// installspec.PanelState, in order, with the key files' bytes; with the
// optional files absent it holds the required ones. stackr-install's
// TestUnpackPanelState reads the same list, so the sides cannot drift.
func TestPanelArchiveState(t *testing.T) {
	w := setup(t)
	data := t.TempDir()
	caddy := func(_ context.Context, out io.Writer) error {
		_, err := out.Write(tarGz(t, "data/a", "x"))
		return err
	}
	p := Panel{
		MasterKey: "mk", Version: "v1.2.3", RecoveryPub: testRecovery.Recipient().String(), RecoveryGen: 1, InstallID: "i1", DataDir: data,
		Vacuum: func(_ context.Context, path string) error { return os.WriteFile(path, []byte("sqlite"), 0o600) },
	}
	var req, all []string
	for _, m := range installspec.PanelState {
		all = append(all, m.Name)
		if !m.Optional || m.Name == installspec.InstallIDMember { // p has an install id
			req = append(req, m.Name)
		}
	}
	r, err := w.f.PanelBackup(ctx, p, w.dest, 0, io.Discard)
	must(t, err)
	if got := panelMembers(t, filepath.Join(w.dest.Endpoint, r.ObjectKey)); !slices.Equal(got.names, req) {
		t.Errorf("bare members = %v, want %v", got.names, req)
	}

	for _, m := range installspec.PanelState {
		if m.OnDisk && m.Name != installspec.DBFile && m.Name != installspec.KeyFile {
			must(t, os.MkdirAll(filepath.Dir(filepath.Join(data, m.Name)), 0o700))
			must(t, os.WriteFile(filepath.Join(data, m.Name), []byte("body-"+m.Name), 0o600))
		}
	}
	p.Caddy = caddy
	r, err = w.f.PanelBackup(ctx, p, w.dest, 0, io.Discard)
	must(t, err)
	got := panelMembers(t, filepath.Join(w.dest.Endpoint, r.ObjectKey))
	if !slices.Equal(got.names, all) {
		t.Fatalf("members = %v, want %v", got.names, all)
	}
	for _, k := range []string{installspec.ClusterCAKeyFile, installspec.ClusterCACertFile, installspec.WGKeyFile, installspec.ControllerKeyFile, installspec.ControllerCertFile} {
		if string(got.bodies[k]) != "body-"+k {
			t.Errorf("%s = %q", k, got.bodies[k])
		}
	}
}

type members struct {
	names  []string
	bodies map[string][]byte
}

// testRecovery is the recovery key every panel test encrypts to; the tests
// hold the private half, the flow only ever sees the public one.
var testRecovery = func() *age.X25519Identity {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		panic(err)
	}
	return id
}()

func panelMembers(t *testing.T, path string) members {
	t.Helper()
	f, err := os.Open(path)
	must(t, err)
	defer func() { _ = f.Close() }()
	dec, err := age.Decrypt(f, testRecovery)
	must(t, err)
	gz, err := gzip.NewReader(dec)
	must(t, err)
	m := members{bodies: map[string][]byte{}}
	tr := tar.NewReader(gz)
	for h, err := tr.Next(); err == nil; h, err = tr.Next() {
		m.names = append(m.names, h.Name)
		m.bodies[h.Name], _ = io.ReadAll(tr)
	}
	return m
}

// The orphan job archives an expired orphan that holds data, then deletes it.
func TestOrphans(t *testing.T) {
	w := setup(t)
	w.fake.Volumes = []docker.VolumeInfo{{Name: w.vol.Name, SizeBytes: 10}}
	_, err := w.f.Volumes.Orphan(ctx, w.vol)
	must(t, err)
	must(t, w.f.Orphans(ctx, 0, w.dest, io.Discard))
	keys, err := open(w.dest).List(ctx, bk.OrphanPrefix(w.vol.ID)+"/")
	must(t, err)
	if len(keys) != 1 {
		t.Errorf("orphan archives = %v", keys)
	}
	if _, err := w.f.Volumes.Get(ctx, w.vol.ID); err == nil {
		t.Error("the orphan survived")
	}
}

// A Restore during the final backup keeps the volume: the job re-reads the row.
func TestOrphansSkipsRestored(t *testing.T) {
	w := setup(t)
	w.fake.Volumes = []docker.VolumeInfo{{Name: w.vol.Name, SizeBytes: 10}}
	o, err := w.f.Volumes.Orphan(ctx, w.vol)
	must(t, err)
	w.fake.OnTar = func(string) {
		_, err := w.f.Volumes.Restore(ctx, o)
		must(t, err)
	}
	must(t, w.f.Orphans(ctx, 0, w.dest, io.Discard))
	if _, err := w.f.Volumes.Get(ctx, w.vol.ID); err != nil {
		t.Errorf("restored volume was deleted: %v", err)
	}
}

// A Restore landing after the job's snapshot but before the delete keeps the
// row and the data: the delete is conditional on the orphan still standing.
func TestDeleteOrphanKeepsRestored(t *testing.T) {
	w := setup(t)
	snap, err := w.f.Volumes.Orphan(ctx, w.vol)
	must(t, err)
	_, err = w.f.Volumes.Restore(ctx, snap)
	must(t, err)
	n := len(w.fake.Calls())
	ok, err := w.f.Volumes.DeleteOrphan(ctx, snap)
	must(t, err)
	if ok {
		t.Fatal("deleted a restored volume")
	}
	if _, err := w.f.Volumes.Get(ctx, w.vol.ID); err != nil {
		t.Errorf("row gone: %v", err)
	}
	for _, c := range w.fake.Calls()[n:] {
		if c.Method == "RemoveVolume" {
			t.Errorf("data removed: %+v", c)
		}
	}
}

// A failed data removal leaves the row alone: its schedules and the link of
// its backup history stay, and the next run retries.
func TestDeleteOrphanFailedRemovalKeepsRow(t *testing.T) {
	w := setup(t)
	sch := store.BackupSchedule{ID: "s1", VolumeID: w.vol.ID, Method: "stop", Cron: "0 3 * * *", Keep: 3, Mode: "full", CreatedAt: time.Now().UTC()}
	must(t, w.st.BackupSchedules.Create(ctx, sch))
	run := store.BackupRun{ID: "r1", Kind: "volume", VolumeID: &w.vol.ID, DestID: w.dest.ID, Trigger: "manual", Status: "done", CreatedAt: time.Now().UTC()}
	must(t, w.st.BackupRuns.Create(ctx, run))
	snap, err := w.f.Volumes.Orphan(ctx, w.vol)
	must(t, err)
	w.fake.Edit(func() { w.fake.Err = map[string]error{"RemoveVolume": errors.New("busy")} })
	if _, err := w.f.Volumes.DeleteOrphan(ctx, snap); err == nil {
		t.Fatal("a failed removal reported success")
	}
	if _, err := w.f.Volumes.Get(ctx, w.vol.ID); err != nil {
		t.Errorf("row gone: %v", err)
	}
	if ss, _ := w.st.BackupSchedules.ListByVolume(ctx, w.vol.ID); len(ss) != 1 {
		t.Errorf("schedules = %d, want 1", len(ss))
	}
	got, err := w.st.BackupRuns.Get(ctx, "r1")
	must(t, err)
	if got.VolumeID == nil || *got.VolumeID != w.vol.ID {
		t.Errorf("run lost its volume link: %v", got.VolumeID)
	}
	w.fake.Edit(func() { w.fake.Err = nil })
	ok, err := w.f.Volumes.DeleteOrphan(ctx, snap)
	must(t, err)
	if !ok {
		t.Error("retry did not delete")
	}
}

func newTestKey(t *testing.T) *age.X25519Identity {
	t.Helper()
	id, err := age.GenerateX25519Identity()
	must(t, err)
	return id
}

func panelFor(trigger string) Panel {
	return Panel{
		MasterKey:   "mk",
		Version:     "v1",
		RecoveryPub: testRecovery.Recipient().String(),
		RecoveryGen: 1,
		InstallID:   "i1",
		Trigger:     trigger,
		Vacuum:      func(_ context.Context, path string) error { return os.WriteFile(path, []byte("sqlite"), 0o600) },
	}
}

// Archives go under a prefix per trigger: a scheduled run pruned to 1 leaves
// the pre-upgrade archive alone, and the new archive survives its own prune
// even when older-dated ones fill the prefix.
func TestPanelPruneByTrigger(t *testing.T) {
	w := setup(t)
	up, err := w.f.PanelBackup(ctx, panelFor("upgrade"), w.dest, 14, io.Discard)
	must(t, err)
	sched := bk.PanelPrefix("i1", "schedule")
	future := time.Date(2999, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 2 { // dated ahead: sort after anything written now
		k := bk.ObjectKey(sched, "panel.tar.gz.age", future.AddDate(0, 0, i))
		must(t, open(w.dest).Put(ctx, k, strings.NewReader("old")))
	}
	r, err := w.f.PanelBackup(ctx, panelFor("schedule"), w.dest, 2, io.Discard)
	must(t, err)
	keys, err := open(w.dest).List(ctx, sched+"/")
	must(t, err)
	if !slices.Contains(keys, r.ObjectKey) {
		t.Errorf("the archive just written was pruned: %v", keys)
	}
	if !strings.HasPrefix(r.ObjectKey, sched+"/") || strings.HasPrefix(up.ObjectKey, sched+"/") {
		t.Errorf("keys not split by trigger: %s, %s", r.ObjectKey, up.ObjectKey)
	}
	if left, _ := open(w.dest).List(ctx, bk.PanelPrefix("i1", "upgrade")+"/"); len(left) != 1 {
		t.Errorf("upgrade archive after a scheduled prune: %v", left)
	}
}

const marker = "-- test dump format: cluster"

// failNthStream makes the nth ExecStream fail, every other call passes.
type failNthStream struct {
	tile.Docker
	n, at int
}

func (d *failNthStream) ExecStream(
	ctx context.Context,
	id string,
	cmd []string,
	in io.Reader,
) (io.Reader, func() error, error) {
	d.n++
	if d.n == d.at {
		return nil, nil, errors.New("load died")
	}
	return d.Docker.ExecStream(ctx, id, cmd, in)
}

// dumpWorld: engine tile "db" (container r2) with consumer "api" (r1), and a
// cluster dump of it taken. at > 0 makes that ExecStream call fail.
func dumpWorld(t *testing.T, at int) (*world, Subject, store.BackupRun) {
	w := setup(t)
	if at > 0 {
		s := storetest.Store(t)
		w.f.Tiles = tile.New(s.Tiles, &failNthStream{Docker: w.fake, at: at}, vipStub{})
	}
	db := store.Tile{ID: "t2", Slug: "db"}
	w.fake.Containers = append(w.fake.Containers, docker.Container{
		ID:     "r2",
		State:  "running",
		Labels: map[string]string{tile.LabelTile: "t2", tile.LabelRole: "replica"},
	})
	w.fake.ExecOut = marker + "\nSELECT 1;\n"
	sub := Subject{
		Volume:    w.vol,
		Engine:    db,
		Dump:      []string{"pg_dumpall"},
		Load:      []string{"psql"},
		Consumers: []store.Tile{w.api},
		Marker:    marker,
	}
	r, err := w.f.Backup(ctx, sub, w.spec(0), io.Discard)
	must(t, err)
	return w, sub, r
}

func (w *world) restore(sub Subject, r store.BackupRun, cluster func(context.Context) error) error {
	return w.f.Restore(ctx, Restore{
		RunID:          r.ID,
		SourceVolumeID: w.vol.ID,
		Target:         sub,
		Pre:            Spec{Dest: w.dest, Prefix: bk.Prefix("o1", w.vol.ID, "")},
		Cluster:        cluster,
	}, io.Discard)
}

// Apps writing during the load break a restore after the wipe (duplicate
// keys, a PK never built): the consumers are stopped first and started after.
func TestClusterRestoreStopsConsumers(t *testing.T) {
	w, sub, r := dumpWorld(t, 0)
	before := len(w.fake.Calls())
	must(t, w.restore(sub, r, nil))
	var got []string
	for _, c := range w.fake.Calls()[before:] {
		switch c.Method {
		case "Stop", "Start", "ExecStream":
			got = append(got, c.Method+" "+c.Args[0])
		}
	}
	want := []string{"ExecStream r2", "Stop r1", "ExecStream r2", "Start r1"}
	if !slices.Equal(got, want) {
		t.Errorf("restore order = %v, want %v (pre-restore dump, stop consumers, load, start)", got, want)
	}
}

// A load that dies still brings the consumers back, rolls the pre-restore
// dump back in (a fourth stream) and the error names the pre-restore run.
func TestClusterRestoreFailureStartsConsumersAndNamesTheBackup(t *testing.T) {
	w, sub, r := dumpWorld(t, 3) // backup, pre-restore dump, load
	before := len(w.fake.Calls())
	err := w.restore(sub, r, nil)
	if err == nil {
		t.Fatal("a dead load restored")
	}
	runs, rerr := w.f.Backups.Runs(ctx, w.vol.ID)
	must(t, rerr)
	var pre string
	for _, x := range runs {
		if x.Trigger == bk.PreRestore {
			pre = x.ID
		}
	}
	if pre == "" || !strings.Contains(err.Error(), pre) {
		t.Errorf("error %q does not name the pre-restore run %q", err, pre)
	}
	started, loads := false, 0
	for _, c := range w.fake.Calls()[before:] {
		started = started || c.Method == "Start" && c.Args[0] == "r1"
		if c.Method == "ExecStream" && c.Args[0] == "r2" {
			loads++
		}
	}
	if !started {
		t.Error("the consumers were left stopped")
	}
	if !strings.Contains(err.Error(), "rolled back") || loads < 2 {
		t.Errorf("no rollback: err %q, %d streams", err, loads)
	}
}

// The cluster check runs before the pre-restore backup and before any stop;
// an old admin-only dump (no marker) skips it.
func TestClusterRestoreIsVettedFirst(t *testing.T) {
	w, sub, r := dumpWorld(t, 0)
	before := len(w.fake.Calls())
	err := w.restore(sub, r, func(context.Context) error { return errs.Refusedf("not here") })
	if err == nil || !strings.Contains(err.Error(), "not here") {
		t.Fatalf("err = %v", err)
	}
	if n := len(w.fake.Calls()) - before; n != 0 {
		t.Errorf("%d docker calls before the refusal: %v", n, w.fake.Calls()[before:])
	}

	w.fake.ExecOut = "SELECT 1;\n"
	old, err := w.f.Backup(ctx, sub, w.spec(0), io.Discard)
	must(t, err)
	called := false
	must(t, w.restore(sub, old, func(context.Context) error { called = true; return nil }))
	if called {
		t.Error("an admin-only dump was vetted as a cluster dump")
	}
}

func TestRestoreSwapsBeforeTheWipe(t *testing.T) {
	w := setup(t)
	sub := Subject{Volume: w.vol, Holders: []store.Tile{w.api}}
	r, err := w.f.Backup(ctx, sub, w.spec(0), io.Discard)
	must(t, err)
	in := Restore{RunID: r.ID, SourceVolumeID: w.vol.ID, Target: sub,
		Pre: Spec{Dest: w.dest, Prefix: bk.Prefix("o1", w.vol.ID, "")}}
	calls := 0
	in.Swap = func() error { calls++; return errors.New("superseded") }
	before := len(w.fake.Calls())
	if err := w.f.Restore(ctx, in, io.Discard); err == nil || calls != 1 {
		t.Fatalf("err = %v, swaps = %d", err, calls)
	}
	for _, c := range w.fake.Calls()[before:] {
		if c.Method == "Stop" || c.Method == "UntarVolume" {
			t.Errorf("%s ran after a refused swap", c.Method)
		}
	}
}

// A backup whose unpause fails keeps its archive: the run is done and
// restorable, and the job still ends with an error naming the paused tile.
func TestBackupFailedUnpauseKeepsArchive(t *testing.T) {
	w := setup(t)
	w.fake.Edit(func() { w.fake.Err = map[string]error{"Unpause": errors.New("daemon down")} })
	sub := Subject{Volume: w.vol, Holders: []store.Tile{w.api}}
	r, err := w.f.Backup(ctx, sub, w.spec(0), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "the backup is saved, but api may still be paused") {
		t.Fatalf("err = %v", err)
	}
	if r.Status != bk.Done || r.ObjectKey == "" {
		t.Fatalf("run = %+v, want done with its key", r)
	}
	var saved *SavedPausedError
	if !errors.As(err, &saved) || !slices.Equal(saved.Names, []string{"api"}) {
		t.Errorf("the error is not the typed saved-but-paused one: %v", err)
	}
	if _, err := w.f.Backups.Restorable(ctx, r.ID, w.vol.ID); err != nil {
		t.Fatalf("run not restorable: %v", err)
	}
}

// A tar that fails while the unpause fails too reports both: the job must not
// lose the news that the app is paused.
func TestBackupTarAndUnpauseBothFail(t *testing.T) {
	w := setup(t)
	w.fake.Edit(func() {
		w.fake.Err = map[string]error{"TarVolume": errors.New("tar broke"), "Unpause": errors.New("daemon down")}
	})
	sub := Subject{Volume: w.vol, Holders: []store.Tile{w.api}}
	r, err := w.f.Backup(ctx, sub, w.spec(0), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "tar broke") || !strings.Contains(err.Error(), "api may still be paused") {
		t.Fatalf("err = %v", err)
	}
	if r.Status != bk.Failed {
		t.Fatalf("run = %+v", r)
	}
	var saved *SavedPausedError
	if errors.As(err, &saved) {
		t.Error("a failed run reads as saved")
	}
}

// A restore's pre-restore backup that leaves the app paused stops the restore
// before anything is wiped.
func TestRestoreStopsWhenPreBackupLeavesAppPaused(t *testing.T) {
	w := setup(t)
	sub := Subject{Volume: w.vol, Holders: []store.Tile{w.api}}
	r, err := w.f.Backup(ctx, sub, w.spec(0), io.Discard)
	must(t, err)
	w.fake.Edit(func() { w.fake.Err = map[string]error{"Unpause": errors.New("daemon down")} })
	err = w.f.Restore(ctx, Restore{
		RunID: r.ID, SourceVolumeID: w.vol.ID, Target: sub,
		Pre: Spec{Dest: w.dest, Prefix: bk.Prefix("o1", w.vol.ID, "")},
	}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "may still be paused") {
		t.Fatalf("err = %v", err)
	}
	if w.fake.Untarred != nil {
		t.Error("the volume was wiped after a failed unpause")
	}
}

// after are the container calls of a restore from call `from` on.
func after(f *dockerfake.Fake, from int) []string {
	var out []string
	for _, c := range f.Calls()[from:] {
		switch c.Method {
		case "Stop", "Start", "UntarVolume":
			out = append(out, c.Method)
		}
	}
	return out
}

// A crash looping app holds the volume: it is stopped like a running one, for
// a stop mode backup and for a restore.
func TestRestoreAndStopBackupStopARestartingHolder(t *testing.T) {
	w := setup(t)
	sub := Subject{Volume: w.vol, Holders: []store.Tile{w.api}}
	w.fake.Containers[0].State = "restarting"
	sp := w.spec(0)
	sp.Mode = bk.Stop
	r, err := w.f.Backup(ctx, sub, sp, io.Discard)
	must(t, err)
	if got := after(w.fake, 0); !slices.Equal(got, []string{"Stop", "Start"}) {
		t.Errorf("stop backup = %v", got)
	}
	before := len(w.fake.Calls())
	must(t, w.f.Restore(ctx, Restore{
		RunID: r.ID, SourceVolumeID: w.vol.ID, Target: sub,
		Pre: Spec{Dest: w.dest, Prefix: bk.Prefix("o1", w.vol.ID, "")},
	}, io.Discard))
	if got := after(w.fake, before); !slices.Equal(got, []string{"Stop", "UntarVolume", "Start"}) {
		t.Errorf("restore = %v", got)
	}
}

// preRestore is the id of the volume's pre-restore run.
func (w *world) preRestore(t *testing.T) string {
	runs, err := w.f.Backups.Runs(ctx, w.vol.ID)
	must(t, err)
	for _, r := range runs {
		if r.Trigger == bk.PreRestore {
			return r.ID
		}
	}
	t.Fatal("no pre-restore run")
	return ""
}

// A half unpacked volume: the app stays stopped and the error and the log
// name the way back, on a cancelled job too.
func TestRestoreFailedUnpackLeavesHoldersStopped(t *testing.T) {
	for name, cancelled := range map[string]bool{"unpack error": false, "cancelled": true} {
		t.Run(name, func(t *testing.T) {
			w := setup(t)
			sub := Subject{Volume: w.vol, Holders: []store.Tile{w.api}}
			r, err := w.f.Backup(ctx, sub, w.spec(0), io.Discard)
			must(t, err)
			cctx, cancel := context.WithCancel(ctx)
			defer cancel()
			fail := errors.New("disk full")
			if cancelled {
				fail = context.Canceled
				w.fake.OnUntar = func(string) { cancel() }
			}
			w.fake.Edit(func() { w.fake.Err = map[string]error{"UntarVolume": fail} })
			var log strings.Builder
			before := len(w.fake.Calls())
			err = w.f.Restore(cctx, Restore{
				RunID: r.ID, SourceVolumeID: w.vol.ID, Target: sub,
				Pre: Spec{Dest: w.dest, Prefix: bk.Prefix("o1", w.vol.ID, "")},
			}, &log)
			if got := after(w.fake, before); !slices.Equal(got, []string{"Stop", "UntarVolume"}) {
				t.Errorf("calls = %v, want no start", got)
			}
			want := "api stays stopped. The restore failed part way. Restore again from run " + w.preRestore(t) + ", then start api."
			if !errors.Is(err, fail) || !strings.Contains(err.Error(), want) || !strings.Contains(log.String(), want) {
				t.Errorf("err = %v, log = %q", err, log.String())
			}
		})
	}
}

// A good unpack whose app does not start is not a failed restore.
func TestRestoreGoodUnpackFailedStart(t *testing.T) {
	w := setup(t)
	sub := Subject{Volume: w.vol, Holders: []store.Tile{w.api}}
	r, err := w.f.Backup(ctx, sub, w.spec(0), io.Discard)
	must(t, err)
	w.fake.Edit(func() { w.fake.Err = map[string]error{"Start": errors.New("daemon down")} })
	before := len(w.fake.Calls())
	err = w.f.Restore(ctx, Restore{
		RunID: r.ID, SourceVolumeID: w.vol.ID, Target: sub,
		Pre: Spec{Dest: w.dest, Prefix: bk.Prefix("o1", w.vol.ID, "")},
	}, io.Discard)
	var failed interface{ NotStarted() []string }
	if !errors.As(err, &failed) || !slices.Equal(failed.NotStarted(), []string{"api"}) ||
		!strings.Contains(err.Error(), "the data is restored") {
		t.Fatalf("err = %v, want api named as not started", err)
	}
	if got := after(w.fake, before); !slices.Equal(got, []string{"Stop", "UntarVolume", "Start"}) {
		t.Errorf("calls = %v", got)
	}
}

// The users of a database stay stopped from before the load until the
// rollback ended.
func TestRestoreUsersStayStoppedThroughRollback(t *testing.T) {
	w, sub, r := dumpWorld(t, 3) // backup, pre-restore dump, load
	before := len(w.fake.Calls())
	if err := w.restore(sub, r, nil); err == nil {
		t.Fatal("a dead load restored")
	}
	var got []string
	for _, c := range w.fake.Calls()[before:] {
		switch c.Method {
		case "Stop", "Start", "ExecStream":
			got = append(got, c.Method+" "+c.Args[0])
		}
	}
	want := []string{"ExecStream r2", "Stop r1", "ExecStream r2", "Start r1"}
	if !slices.Equal(got, want) {
		t.Errorf("restore = %v, want %v", got, want)
	}
}

// failFromStream makes every ExecStream from the nth on fail.
type failFromStream struct {
	tile.Docker
	n, from int
}

func (d *failFromStream) ExecStream(
	ctx context.Context,
	id string,
	cmd []string,
	in io.Reader,
) (io.Reader, func() error, error) {
	if d.n++; d.n >= d.from {
		return nil, nil, errors.New("engine gone")
	}
	return d.Docker.ExecStream(ctx, id, cmd, in)
}

func TestRestoreFailedRollbackLeavesUsersStopped(t *testing.T) {
	w, sub, r := dumpWorld(t, 0)
	s := storetest.Store(t)
	w.f.Tiles = tile.New(s.Tiles, &failFromStream{Docker: w.fake, from: 2}, vipStub{}) // the load and the rollback
	before := len(w.fake.Calls())
	err := w.restore(sub, r, nil)
	want := "api stays stopped. The restore failed part way. Restore again from run " + w.preRestore(t) + ", then start api."
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v", err)
	}
	if got := after(w.fake, before); !slices.Equal(got, []string{"Stop"}) {
		t.Errorf("calls = %v, want the users left stopped", got)
	}
}

// A paused holder refuses the restore before anything is wiped.
func TestRestoreRefusesAPausedHolder(t *testing.T) {
	w := setup(t)
	sub := Subject{Volume: w.vol, Holders: []store.Tile{w.api}}
	r, err := w.f.Backup(ctx, sub, w.spec(0), io.Discard)
	must(t, err)
	w.fake.Containers[0].State = "paused"
	err = w.f.Restore(ctx, Restore{
		RunID: r.ID, SourceVolumeID: w.vol.ID, Target: sub,
		Pre: Spec{Dest: w.dest, Prefix: bk.Prefix("o1", w.vol.ID, "")},
	}, io.Discard)
	var conflict errs.Conflict
	if !errors.As(err, &conflict) || w.fake.Untarred != nil {
		t.Errorf("err = %v, unpacked = %v; want a conflict and nothing unpacked", err, w.fake.Untarred != nil)
	}
}
