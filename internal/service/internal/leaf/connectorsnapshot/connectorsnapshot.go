// Package connectorsnapshot owns the local state held during a connector upgrade.
package connectorsnapshot

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// State records only the affected installation, its grants, connection
// settings and KV. The install's runtime bearer token is omitted by its
// JSON encoding, so rollback keeps the token that is currently issued.
type State struct {
	Install     store.ConnectorInstall    `json:"install"`
	Grants      []store.ConnectorGrant    `json:"grants"`
	Connections []store.ConnectorSettings `json:"connections"`
	KV          []store.ConnectorKV       `json:"kv"`
}

type payload struct {
	Version int   `json:"version"`
	State   State `json:"state"`
}

const version = 1

type Leaf struct {
	snapshots store.ConnectorUpgradeSnapshotStore
}

func New(snapshots store.ConnectorUpgradeSnapshotStore) *Leaf {
	return &Leaf{snapshots: snapshots}
}

// Save captures the original state only once. The orchestrator calls it in
// the transaction that reads the frozen state and confirms run ownership.
func (l *Leaf) Save(ctx context.Context, run store.ConnectorLifecycleRun, state State) error {
	if run.Stage != "upgrade" || run.FinishedAt != nil || run.ID == "" || !sameInstall(run.InstallID, state) {
		return errs.Conflictf("An open upgrade of this installation is required to save a snapshot.")
	}
	data, err := json.Marshal(payload{Version: version, State: state})
	if err != nil {
		return err
	}
	return l.snapshots.Create(ctx, store.ConnectorUpgradeSnapshot{
		RunID: run.ID, InstallID: run.InstallID, RunGeneration: run.Generation, Data: data, CreatedAt: time.Now().UTC(),
	})
}

func (l *Leaf) Load(ctx context.Context, runID, installID string) (State, error) {
	snapshot, err := l.snapshots.Get(ctx, runID, installID)
	if err != nil {
		return State{}, err
	}
	var data payload
	if err := json.Unmarshal(snapshot.Data, &data); err != nil || data.Version != version || !sameInstall(installID, data.State) {
		return State{}, errs.Conflictf("The connector upgrade snapshot is invalid.")
	}
	return data.State, nil
}

func (l *Leaf) Delete(ctx context.Context, runID, installID string) error {
	return l.snapshots.Delete(ctx, runID, installID)
}

func sameInstall(id string, state State) bool {
	return id != "" && state.Install.ID == id &&
		!slices.ContainsFunc(state.Grants, func(g store.ConnectorGrant) bool { return g.InstallID != id }) &&
		!slices.ContainsFunc(state.KV, func(k store.ConnectorKV) bool { return k.InstallID != id })
}
