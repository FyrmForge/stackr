package move

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
)

// A copy that cannot connect ends in well under two minutes: the client
// gives up on a silent connect (--contimeout), retries only until a deadline, and on a silent link (--timeout), and the move rolls back with an
// error that says which node could not be reached.
func TestCopyBoundsItsConnectAndNamesTheUnreachableNode(t *testing.T) {
	for _, code := range []int{10, 35} { // refused, no answer within --contimeout
		r := newRig(t)
		r.src.ExitCode = code
		m := r.begin(t, true)
		got, err := r.f.Run(context.Background(), m.ID, nil)
		if got.Phase != RolledBack || err == nil || !strings.Contains(err.Error(), "new node could not be reached") {
			t.Fatalf("exit %d: move = %+v err = %v", code, got, err)
		}
		checkBounds(t, r.src.Specs[0].Cmd[2])
	}
}

func checkBounds(t *testing.T, script string) {
	t.Helper()
	for _, w := range []string{"--contimeout=", "--timeout="} {
		if !strings.Contains(script, w) {
			t.Errorf("client script lacks %s: %s", w, script)
		}
	}
	if strings.Contains(script, "-ge 60") {
		t.Errorf("the retry still counts 60 tries, not a deadline: %s", script)
	}
}

// A user's cancel ends the move: before the target started it rolls back and
// the env runs on the old node, a new move can begin, and nothing is left.
func TestCancelBeforeTheTargetStartedRollsBack(t *testing.T) {
	for _, phase := range []string{Queued, Syncing, Stopping, Copying, Final} {
		t.Run(phase, func(t *testing.T) {
			r := newRig(t)
			m := r.begin(t, true)
			m.Phase = phase
			if err := r.moves.Update(context.Background(), m); err != nil {
				t.Fatal(err)
			}
			got, _ := r.f.Cancelled(context.Background(), m.ID, nil, nil)
			if got.Phase != RolledBack {
				t.Fatalf("phase = %s", got.Phase)
			}
			if slices.Contains(r.env.log, "start b") {
				t.Fatalf("the target was started: %v", r.env.log)
			}
			if reachedStop(m) && !slices.Contains(r.env.log, "start a") {
				t.Fatalf("a stopped env was not started on the old node: %v", r.env.log)
			}
			if _, err := r.f.Begin(context.Background(), Request{EnvID: "e1", From: "a", To: "b", Live: true}); err != nil {
				t.Fatalf("a new move after the cancel: %v", err)
			}
		})
	}
}

// Cancelled while the target is starting, with data written there: a copy
// back, the same as a failed start.
func TestCancelAfterTheTargetRanCopiesBack(t *testing.T) {
	r := newRig(t)
	r.env.wrote = true
	r.dst.Volumes = []docker.VolumeInfo{{Name: "stackr-vol-v1"}} // the data the target wrote
	m := r.begin(t, true)
	m.Phase = Starting
	if err := r.moves.Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	got, _ := r.f.Cancelled(context.Background(), m.ID, nil, nil)
	if got.Phase != RolledBack {
		t.Fatalf("phase = %s", got.Phase)
	}
	if _, err := r.moves.Get(context.Background(), BackID(m.ID)); err != nil {
		t.Fatalf("no copy back row: %v", err)
	}
}

// In cleaning the move has landed: a cancel lets it finish.
func TestCancelInCleaningFinishes(t *testing.T) {
	r := newRig(t)
	m := r.begin(t, true)
	m.Phase = Cleaning
	if err := r.moves.Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	got, err := r.f.Cancelled(context.Background(), m.ID, nil, nil)
	if err != nil || got.Phase != Done || !slices.Contains(r.env.log, "remove a") {
		t.Fatalf("move = %+v err = %v log = %v", got, err, r.env.log)
	}
}

// A copy back that is cancelled never starts the old copy: the row stays at
// its phase, the env stays held, and a later Run is the way out.
func TestCancelOfACopyBackStaysStopped(t *testing.T) {
	r := newRig(t)
	r.env.wrote = true
	m := r.begin(t, true)
	m.Phase = Starting
	if err := r.moves.Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	r.src.ExitCode = 1 // the copy back fails: the row stays at its phase
	_, _ = r.f.Rollback(context.Background(), m, context.Canceled, nil)
	back, err := r.moves.Get(context.Background(), BackID(m.ID))
	if err != nil {
		t.Fatalf("no copy back row: %v", err)
	}
	before := slices.Clone(r.env.log)
	for _, id := range []string{back.ID, m.ID} {
		_, _ = r.f.Cancelled(context.Background(), id, nil, nil)
	}
	if now, _ := r.moves.Get(context.Background(), back.ID); ended(now.Phase) || now.Phase != back.Phase {
		t.Fatalf("a cancelled copy back moved: %s -> %s", back.Phase, now.Phase)
	}
	if !slices.Equal(before, r.env.log) {
		t.Fatalf("the cancel touched the env: %v -> %v", before, r.env.log)
	}
	if !Holding(back) {
		t.Fatalf("the env is not held any more: %+v", back)
	}
}

// A move that fails the same way after a resume ends instead of looping.
func TestResumeThatFailsAgainEnds(t *testing.T) {
	r := newRig(t)
	m := r.begin(t, true)
	m.Phase = Final
	if err := r.moves.Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	r.src.ExitCode = 23
	for i := 0; i < 2; i++ { // the first run rolls back; a second one has nothing to resume
		got, _ := r.f.Run(context.Background(), m.ID, nil)
		if got.Phase != RolledBack {
			t.Fatalf("run %d: phase = %s", i, got.Phase)
		}
	}
	if un, _ := r.f.Unfinished(context.Background()); len(un) != 0 {
		t.Fatalf("still unfinished: %+v", un)
	}
}

// folderOnly is a node whose volume is only a disk folder: Kept is true, but
// Docker has no object for it.
type folderOnly struct{ *cnode }

func (f folderOnly) InspectVolume(context.Context, string) (docker.VolumeInfo, error) {
	return docker.VolumeInfo{}, docker.ErrNotFound
}

type folderNodes struct{ *world }

func (b folderNodes) Docker(id string) (Docker, error) {
	n, _ := b.world.Docker(id)
	if id == "b" {
		return folderOnly{n.(*cnode)}, nil
	}
	return n, nil
}

// The target holds data only as a disk folder: the source has none, so the
// copy is refused instead of mirroring an empty volume over the folder.
func TestMissingSourceWithDataOnlyInADiskFolderOnTheTargetIsRefused(t *testing.T) {
	r := newBackRig(t)
	delete(r.w.nodes["a"].vols, "vol1")
	r.w.nodes["b"].vols["vol1"] = map[string]string{"precious.txt": "data on b's disk folder"}
	r.f.Nodes = folderNodes{r.w}
	m := r.begin(t, false)
	_, err := r.f.Run(context.Background(), m.ID, nil)
	if !isMissing(err) {
		t.Fatalf("err = %v", err)
	}
	if len(r.vol("b")) == 0 {
		t.Fatal("data lost on the target")
	}
}
