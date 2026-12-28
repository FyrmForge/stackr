package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// bootRestoreJob queues a restore job of volume vid in state, as the archive
// would have left it.
func bootRestoreJob(t *testing.T, st *store.Store, vid, state string) {
	t.Helper()
	ctx := context.Background()
	p, err := json.Marshal(restoreJob{RunID: uuid.NewString(), TargetVolumeID: vid})
	must(t, err)
	now := time.Now()
	must(t, st.Jobs.Create(ctx, store.Job{
		ID: uuid.NewString(), Kind: string(kindRestore), State: state, Payload: string(p),
		LockSet: store.StringList{"volume:" + vid}, CreatedAt: now, StartedAt: &now,
	}))
}

// bootMarker puts the panel restore marker in the data dir.
func bootMarker(t *testing.T, o *Orchestrator) {
	t.Helper()
	must(t, os.WriteFile(filepath.Join(o.cfg.DataDir, installspec.RestoredMarker), nil, 0o600))
}

func TestVerdictBootWritingBecomesIncompleteKeepsWipe(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t)
	ctx := context.Background()
	old := time.Now().Add(-time.Hour).UTC()
	_, err := setVolVerdict(ctx, r.st.Settings, r.data.ID, volVerdict{State: volWriting, Wipe: true, Since: old})
	must(t, err)
	before, _, err := getVolVerdict(ctx, r.st.Settings, r.data.ID)
	must(t, err)
	must(t, r.orch.bootVolVerdicts(ctx))
	got, ok, err := getVolVerdict(ctx, r.st.Settings, r.data.ID)
	must(t, err)
	if !ok || got.State != volIncomplete {
		t.Fatalf("record = %v %q, want incomplete", ok, got.State)
	}
	if !got.Wipe || got.FromBackup {
		t.Errorf("wipe = %v from_backup = %v, want wipe kept and no from_backup", got.Wipe, got.FromBackup)
	}
	if !got.Since.After(old) {
		t.Errorf("since = %v, want a new since after %v", got.Since, old)
	}
	if got.Rev == before.Rev {
		t.Errorf("rev did not change")
	}
}

func TestVerdictBootWaitingAndIncompleteStayAsTheyAre(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t)
	ctx := context.Background()
	cv := verdictCandidate(t, r.orch, r.env, "verdict-boot-keep")
	for _, c := range []struct {
		id    string
		state volState
	}{{r.data.ID, volWaiting}, {cv.ID, volIncomplete}} {
		verdictSet(t, r.st, c.id, c.state)
	}
	revs := map[string]string{}
	for _, id := range []string{r.data.ID, cv.ID} {
		v, _, err := getVolVerdict(ctx, r.st.Settings, id)
		must(t, err)
		revs[id] = v.Rev
	}
	must(t, r.orch.bootVolVerdicts(ctx))
	for _, id := range []string{r.data.ID, cv.ID} {
		v, _, err := getVolVerdict(ctx, r.st.Settings, id)
		must(t, err)
		if v.Rev != revs[id] {
			t.Errorf("volume %s rev changed to %s", id, v.Rev)
		}
	}
	if got := verdictState(t, r.st, r.data.ID); got != volWaiting {
		t.Errorf("waiting became %q", got)
	}
	if got := verdictState(t, r.st, cv.ID); got != volIncomplete {
		t.Errorf("incomplete became %q", got)
	}
}

func TestVerdictBootMarkerMarksRestoresUnfinishedInArchive(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t)
	ctx := context.Background()
	queued := r.data
	waiting := verdictCandidate(t, r.orch, r.env, "verdict-boot-waiting")
	running := verdictCandidate(t, r.orch, r.env, "verdict-boot-running")
	finished := verdictCandidate(t, r.orch, r.env, "verdict-boot-done")
	bootRestoreJob(t, r.st, queued.ID, job.Queued)
	bootRestoreJob(t, r.st, waiting.ID, job.Waiting)
	bootRestoreJob(t, r.st, running.ID, job.Running)
	bootRestoreJob(t, r.st, finished.ID, job.Done)
	bootMarker(t, r.orch)
	must(t, r.orch.bootVolVerdicts(ctx))
	for _, id := range []string{queued.ID, waiting.ID, running.ID} {
		if got := verdictState(t, r.st, id); got != volIncomplete {
			t.Errorf("volume %s = %q, want incomplete", id, got)
		}
	}
	if got := verdictState(t, r.st, finished.ID); got != "" {
		t.Errorf("finished restore left %q, want no record", got)
	}
}

func TestVerdictBootWithoutMarkerLeavesRestoresAlone(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t)
	ctx := context.Background()
	bootRestoreJob(t, r.st, r.data.ID, job.Queued)
	must(t, r.orch.bootVolVerdicts(ctx))
	if got := verdictState(t, r.st, r.data.ID); got != "" {
		t.Errorf("queued restore without a marker left %q, want no record", got)
	}
}

func TestVerdictBootBrokenRecordStaysAndDoesNotFail(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t)
	ctx := context.Background()
	cv := verdictCandidate(t, r.orch, r.env, "verdict-boot-broken")
	must(t, r.st.Settings.Set(ctx, volVerdictKey+r.data.ID, "{not json"))
	verdictSet(t, r.st, cv.ID, volWriting)
	must(t, r.orch.bootVolVerdicts(ctx))
	if got, _, err := r.st.Settings.Get(ctx, volVerdictKey+r.data.ID); err != nil || got != "{not json" {
		t.Errorf("broken record = %q, %v; want it left as it was", got, err)
	}
	if got := verdictState(t, r.st, cv.ID); got != volIncomplete {
		t.Errorf("record after the broken one = %q, want incomplete", got)
	}
}

func TestVerdictBootSecondCallChangesNothing(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t)
	ctx := context.Background()
	verdictSet(t, r.st, r.data.ID, volWriting)
	must(t, r.orch.bootVolVerdicts(ctx))
	first, _, err := getVolVerdict(ctx, r.st.Settings, r.data.ID)
	must(t, err)
	must(t, r.orch.bootVolVerdicts(ctx))
	second, _, err := getVolVerdict(ctx, r.st.Settings, r.data.ID)
	must(t, err)
	if second != first {
		t.Errorf("second call changed the record: %+v, want %+v", second, first)
	}
}
