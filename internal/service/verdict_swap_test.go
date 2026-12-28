package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// verdictSet puts a record of state on volume id; "" clears it.
func verdictSet(t *testing.T, st *store.Store, id string, state volState) {
	t.Helper()
	ctx := context.Background()
	if state == "" {
		must(t, clearVolVerdict(ctx, st.Settings, id))
		return
	}
	_, err := setVolVerdict(ctx, st.Settings, id, volVerdict{State: state})
	must(t, err)
}

// verdictState is the state of the record on volume id, "" when there is none.
func verdictState(t *testing.T, st *store.Store, id string) volState {
	t.Helper()
	r, ok, err := getVolVerdict(context.Background(), st.Settings, id)
	must(t, err)
	if !ok {
		return ""
	}
	return r.State
}

// verdictCandidate is a second data volume row, the one a swap exchanges with.
func verdictCandidate(t *testing.T, o *Orchestrator, env, slug string) store.Volume {
	t.Helper()
	v, _, err := o.volumes.Declare(context.Background(), volume.Scope{Kind: "env", ID: env}, slug, nil)
	must(t, err)
	return v
}

// verdictCases puts a record on the source row, the candidate row, both, or neither.
var verdictCases = []struct {
	name     string
	src, cnd volState
}{
	{"neither", "", ""},
	{"source only", volWaiting, ""},
	{"candidate only", "", volIncomplete},
	{"both", volWaiting, volIncomplete},
}

func TestVerdictSwapDataExchangesRecords(t *testing.T) {
	t.Parallel()
	for _, c := range verdictCases {
		t.Run(c.name, func(t *testing.T) {
			r := newRestoreRig(t)
			cv := verdictCandidate(t, r.orch, r.env, "verdict-data")
			verdictSet(t, r.st, r.data.ID, c.src)
			verdictSet(t, r.st, cv.ID, c.cnd)
			must(t, r.orch.swapData(context.Background(), r.data, cv))
			if got := verdictState(t, r.st, r.data.ID); got != c.cnd {
				t.Errorf("source row has %q, want the candidate's %q", got, c.cnd)
			}
			if got := verdictState(t, r.st, cv.ID); got != c.src {
				t.Errorf("candidate row has %q, want the source's %q", got, c.src)
			}
		})
	}
}

// The wipe after a swap clears only the old half written mark: the record
// the swap left on the row stays.
func TestVerdictSwapSurvivesWipedRestores(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t)
	ctx := context.Background()
	cv := verdictCandidate(t, r.orch, r.env, "verdict-wiped")
	verdictSet(t, r.st, r.data.ID, volWaiting)
	verdictSet(t, r.st, cv.ID, volIncomplete)
	r.restored(t, r.data, job.Failed, time.Now())
	must(t, r.orch.swapData(ctx, r.data, cv))
	must(t, r.orch.wipedRestores(ctx, r.data.ID))
	if got := verdictState(t, r.st, r.data.ID); got != volIncomplete {
		t.Errorf("row has %q after the wipe, want the swapped-in %q", got, volIncomplete)
	}
}

func TestVerdictSwapMajorExchangesRecords(t *testing.T) {
	t.Parallel()
	for _, c := range verdictCases {
		t.Run(c.name, func(t *testing.T) {
			r := newPGUpRig(t)
			ctx := context.Background()
			sv, err := r.orch.dataVolume(ctx, r.pg)
			must(t, err)
			cv := verdictCandidate(t, r.orch, r.env, "verdict-major")
			verdictSet(t, r.st, sv.ID, c.src)
			verdictSet(t, r.st, cv.ID, c.cnd)
			must(t, r.orch.swapMajor(ctx, sv, cv, r.pg.ID, r.inst.ID, "postgres:16.4", 16, nil))
			if got := verdictState(t, r.st, sv.ID); got != c.cnd {
				t.Errorf("source row has %q, want the candidate's %q", got, c.cnd)
			}
			if got := verdictState(t, r.st, cv.ID); got != c.src {
				t.Errorf("candidate row has %q, want the source's %q", got, c.src)
			}
		})
	}
}

// When the rest of the swap fails, both rows keep their records.
func TestVerdictSwapMajorErrorKeepsBothRecords(t *testing.T) {
	t.Parallel()
	r := newPGUpRig(t)
	ctx := context.Background()
	sv, err := r.orch.dataVolume(ctx, r.pg)
	must(t, err)
	cv := verdictCandidate(t, r.orch, r.env, "verdict-major-err")
	verdictSet(t, r.st, sv.ID, volWaiting)
	verdictSet(t, r.st, cv.ID, volIncomplete)
	boom := errors.New("boom")
	err = r.orch.swapMajor(ctx, sv, cv, r.pg.ID, r.inst.ID, "postgres:16.4", 16, func(store.Tx) error { return boom })
	if !errors.Is(err, boom) {
		t.Fatalf("swapMajor = %v, want the extra's error", err)
	}
	if got := verdictState(t, r.st, sv.ID); got != volWaiting {
		t.Errorf("source row has %q, want %q", got, volWaiting)
	}
	if got := verdictState(t, r.st, cv.ID); got != volIncomplete {
		t.Errorf("candidate row has %q, want %q", got, volIncomplete)
	}
}

// The live row keeps its record through a disk move; the orphan that holds
// the old copy gets a copy of it in the same transaction.
func TestVerdictDiskMoveCopiesRecordToOrphan(t *testing.T) {
	t.Parallel()
	r := newMoveRig(t)
	verdictSet(t, r.st, r.v.ID, volIncomplete)
	j, err := r.orch.MoveVolumeToDisk(context.Background(), adminP(), r.v.ID)
	if j = r.run(t, j, err); j.State != job.Done {
		t.Fatalf("move: %s %q", j.State, j.Error)
	}
	orphan, ok := r.orphanNamed(t, r.v.Name)
	if !ok {
		t.Fatal("no orphan row for the old copy")
	}
	if got := verdictState(t, r.st, orphan.ID); got != volIncomplete {
		t.Errorf("orphan row has %q, want a copy of %q", got, volIncomplete)
	}
	if got := verdictState(t, r.st, r.v.ID); got != volIncomplete {
		t.Errorf("live row has %q, want its own %q", got, volIncomplete)
	}
}

// A failover changes the row's name and node, not its ID: the record stays.
// Driven through adoptPrimary, the step that does that row change.
func TestVerdictFailoverKeepsRecordOnRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newFailRig(t, false)
	o := r.n.orch
	oldVol, err := o.dataVolume(ctx, r.tile())
	must(t, err)
	verdictSet(t, r.n.st, oldVol.ID, volWaiting)
	_, err = doSwitchover(o, ctx, adminP(), r.inst.TileID, "w1")
	must(t, err)
	must(t, r.n.st.Environments.SetNode(ctx, r.n.dev.ID, "w1"))
	must(t, o.adoptPrimary(ctx, r.tile()))
	v, err := o.dataVolume(ctx, r.tile())
	must(t, err)
	if v.ID != oldVol.ID || v.Name == oldVol.Name {
		t.Fatalf("row %s names %q, want the same row with the member's volume", v.ID, v.Name)
	}
	if got := verdictState(t, r.n.st, v.ID); got != volWaiting {
		t.Errorf("row has %q after the failover, want %q", got, volWaiting)
	}
}
