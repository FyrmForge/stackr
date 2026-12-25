package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// keptVolume is a volume the env no longer declares: its row and data stay.
func keptVolume(t *testing.T, st *store.Store, envID, slug string) store.Volume {
	t.Helper()
	now := time.Now().UTC()
	v := store.Volume{ID: "kept-" + slug, ScopeKind: "env", ScopeID: envID, Slug: slug, Name: "kept-" + slug, CreatedAt: now, OrphanedAt: &now}
	must(t, st.Volumes.Create(context.Background(), v))
	return v
}

func nodeOfVolume(t *testing.T, st *store.Store, id string) string {
	t.Helper()
	v, err := st.Volumes.Get(context.Background(), id)
	must(t, err)
	return v.NodeID
}

func TestKeptVolumeStaysOnTheSourceAfterAMove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n, req := backupMoveFixture(t, false)
	scope := volume.Scope{Kind: "env", ID: req.EnvID}
	live, _, err := n.orch.volumes.Declare(ctx, scope, "unmounted", nil)
	must(t, err)
	kept := keptVolume(t, n.st, req.EnvID, "old")
	backupMoveTestStorage(t, n, live)

	plan, err := n.orch.PlanBackupEnvMove(ctx, n.admin, req)
	must(t, err)
	raw, err := json.Marshal(plan)
	must(t, err)
	var shown struct {
		Stays []string `json:"stays"`
	}
	must(t, json.Unmarshal(raw, &shown))
	if !slices.Equal(shown.Stays, []string{"old"}) {
		t.Errorf("stays = %v in %s", shown.Stays, raw)
	}

	// the review taken with a kept volume in the env still starts the move
	j, err := n.orch.StartBackupEnvMove(ctx, n.admin, plan.BackupEnvMoveReview)
	must(t, err)
	_, state := waitBackupMove(t, n, j.OperationID, func(m EnvMove, state backupMoveOperation) bool {
		return m.FinishedAt != nil || state.State == moveNeedsAttention
	})
	if state.State == moveNeedsAttention {
		t.Fatalf("move needs attention: %+v", state)
	}
	if got := nodeOfVolume(t, n.st, kept.ID); got != n.ctl.ID {
		t.Errorf("kept volume on %q, want the source %q", got, n.ctl.ID)
	}
	if _, _, err := n.orch.volumes.Declare(ctx, scope, "old", nil); err == nil || !strings.Contains(err.Error(), "is kept on server") {
		t.Fatalf("declare on the new server = %v", err)
	}

	// back on the source the volume is taken again, and follows the env from then on
	must(t, n.st.Environments.SetNode(ctx, req.EnvID, n.ctl.ID))
	v, adopted, err := n.orch.volumes.Declare(ctx, scope, "old", nil)
	must(t, err)
	if !adopted || v.ID != kept.ID || nodeOfVolume(t, n.st, kept.ID) != "" {
		t.Errorf("taken back = %+v adopted %v", v, adopted)
	}
}

func TestKeptVolumeStaysOnTheLostServerAfterAPlacementRestore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	must(t, n.st.ForgottenNodes.Create(ctx, store.ForgottenNode{ID: "gone", Name: "h3", ForgottenAt: time.Now()}))
	lost := n.placement(t, "lost", "gone")
	must(t, n.st.Environments.SetNode(ctx, n.edge.ID, "gone"))
	must(t, n.st.Environments.SetPlacement(ctx, n.edge.ID, lost.ID))
	kept := keptVolume(t, n.st, n.edge.ID, "old")

	_, err := n.orch.MovePlacement(ctx, n.admin, "lost", "w1", "lost", false)
	must(t, err)
	if got := nodeOfVolume(t, n.st, kept.ID); got != "gone" {
		t.Errorf("kept volume on %q, want the lost server", got)
	}
	_, _, err = n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: n.edge.ID}, "old", nil)
	if err == nil || !strings.Contains(err.Error(), "Server h3 is gone. Delete the kept volume.") {
		t.Fatalf("declare = %v", err)
	}
}

func TestAdoptKeptVolumesOnTheDiskFollowItAndOthersStay(t *testing.T) {
	ctx := context.Background()
	w := newAdoptWorld(t)
	on := keptVolume(t, w.st, w.edge.ID, "ondisk")
	must(t, os.MkdirAll(filepath.Join(w.env.Root, "disk", w.row.ID, on.Name), 0o755))
	must(t, w.st.DiskFolders.Create(ctx, store.DiskFolder{ID: "f-on", DiskID: w.row.ID, Name: on.Name, CreatedAt: time.Now()}))
	off := keptVolume(t, w.st, w.edge.ID, "offdisk")
	pinned := keptVolume(t, w.st, w.edge.ID, "pinned")
	pinned.NodeID = "old"
	must(t, w.st.Volumes.Update(ctx, pinned))

	w.done(t)

	if got := nodeOfVolume(t, w.st, on.ID); got != "" && got != "w1" {
		t.Errorf("kept volume on the disk is on %q, want it with the env", got)
	}
	for _, id := range []string{off.ID, pinned.ID} {
		if got := nodeOfVolume(t, w.st, id); got != "old" {
			t.Errorf("%s is on %q, want the old server", id, got)
		}
	}
}

// The signed review is a digest of this struct: a new or renamed field, on it
// or on a volume row, would refuse every review opened before an upgrade.
func TestKeptVolumeReviewedPlanShapeIsUnchanged(t *testing.T) {
	raw, err := json.Marshal(plannedBackupMove{EnvID: "e", Volumes: []store.Volume{{ID: "v"}}})
	must(t, err)
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != "7cd62e7deb9793b64844dc018863f636db8b861083763755ca83347c65ac2101" {
		t.Errorf("reviewed plan digest = %s\n%s", got, raw)
	}
}

// A move does not carry a kept volume, so one taken back while it runs would
// come up empty on the other server.
func TestKeptVolumeNotTakenBackDuringAMove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	kept := keptVolume(t, w.st, w.env, "old")
	m := store.EnvMove{ID: "mv1", EnvID: w.env, Format: store.EnvMoveLegacy, Phase: "starting", StartedAt: time.Now().UTC()}
	must(t, w.st.Moves.Create(ctx, m))
	scope := volume.Scope{Kind: "env", ID: w.env}
	if _, _, err := w.orch.volumes.Declare(ctx, scope, "old", nil); err == nil || !strings.Contains(err.Error(), "while the environment moves") {
		t.Fatalf("declare during the move = %v", err)
	}
	if v, err := w.st.Volumes.Get(ctx, kept.ID); err != nil || v.OrphanedAt == nil {
		t.Fatalf("volume = %+v, %v; want it still kept", v, err)
	}
	m.Phase = "done"
	must(t, w.st.Moves.Update(ctx, m))
	if _, adopted, err := w.orch.volumes.Declare(ctx, scope, "old", nil); err != nil || !adopted {
		t.Fatalf("after the move: adopted %v, %v", adopted, err)
	}
}

func TestDeleteKeptVolumeSaysWhyItFailed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	kept := keptVolume(t, w.st, w.env, "old")
	for want, cause := range map[string]error{
		"A container still uses old.":        cerrdefs.ErrConflict,
		"The server of old does not answer.": docker.ErrUnreachable,
	} {
		w.fake.Err = map[string]error{"RemoveVolume": cause}
		if _, err := w.orch.DeleteVolume(ctx, kept.ID, false); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("delete = %v, want %q", err, want)
		}
		if _, err := w.st.Volumes.Get(ctx, kept.ID); err != nil {
			t.Errorf("row after a failed delete: %v", err)
		}
	}
}
