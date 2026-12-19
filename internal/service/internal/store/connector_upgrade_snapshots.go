package store

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/secrets"
)

type ConnectorUpgradeSnapshot struct {
	RunID     string    `db:"run_id"`
	InstallID string    `db:"install_id"`
	Data      []byte    `db:"data" json:"-"`
	CreatedAt time.Time `db:"created_at"`
	// RunGeneration fences creation against the current open run. It is
	// supplied on write and does not change the saved payload.
	RunGeneration int64 `db:"-" json:"-"`
}

type ConnectorUpgradeSnapshotStore interface {
	Create(ctx context.Context, snapshot ConnectorUpgradeSnapshot) error
	Get(ctx context.Context, runID, installID string) (ConnectorUpgradeSnapshot, error)
	Delete(ctx context.Context, runID, installID string) error
}

type connectorUpgradeSnapshots struct {
	q   querier
	box *secrets.Box
}

func upgradeSnapshotLabel(runID, installID string) string {
	return "connector_upgrade_snapshot:" + strconv.Itoa(len(runID)) + ":" + runID + installID
}

func (s connectorUpgradeSnapshots) Create(ctx context.Context, snapshot ConnectorUpgradeSnapshot) error {
	data, err := s.box.EncryptBytes(snapshot.Data, upgradeSnapshotLabel(snapshot.RunID, snapshot.InstallID))
	if err != nil {
		return err
	}
	return affected(s.q.ExecContext(ctx, `INSERT INTO connector_upgrade_snapshots (run_id, install_id, data, created_at)
		SELECT id, install_id, ?, ? FROM connector_lifecycle_runs
		WHERE id = ? AND install_id = ? AND generation = ? AND finished_at IS NULL`,
		data, snapshot.CreatedAt, snapshot.RunID, snapshot.InstallID, snapshot.RunGeneration))
}

func (s connectorUpgradeSnapshots) Get(ctx context.Context, runID, installID string) (ConnectorUpgradeSnapshot, error) {
	var snapshot ConnectorUpgradeSnapshot
	if err := s.q.GetContext(ctx, &snapshot, `SELECT run_id, install_id, data, created_at FROM connector_upgrade_snapshots
		WHERE run_id = ? AND install_id = ?`, runID, installID); err != nil {
		return ConnectorUpgradeSnapshot{}, mapErr(err)
	}
	data, err := s.box.DecryptBytes(snapshot.Data, upgradeSnapshotLabel(snapshot.RunID, snapshot.InstallID))
	if err != nil {
		return ConnectorUpgradeSnapshot{}, fmt.Errorf("connector upgrade snapshot: %w", err)
	}
	snapshot.Data = data
	return snapshot, nil
}

func (s connectorUpgradeSnapshots) Delete(ctx context.Context, runID, installID string) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM connector_upgrade_snapshots WHERE run_id = ? AND install_id = ?`, runID, installID)
	return mapErr(err)
}

func resealConnectorUpgradeSnapshots(ctx context.Context, q querier, old, next *secrets.Box) error {
	var ids []struct {
		RunID     string `db:"run_id"`
		InstallID string `db:"install_id"`
	}
	if err := q.SelectContext(ctx, &ids, `SELECT run_id, install_id FROM connector_upgrade_snapshots`); err != nil {
		return mapErr(err)
	}
	for _, id := range ids {
		snapshot, err := (connectorUpgradeSnapshots{q, old}).Get(ctx, id.RunID, id.InstallID)
		if err != nil {
			return err
		}
		data, err := next.EncryptBytes(snapshot.Data, upgradeSnapshotLabel(id.RunID, id.InstallID))
		if err != nil {
			return err
		}
		if err := affected(q.ExecContext(ctx, `UPDATE connector_upgrade_snapshots SET data = ? WHERE run_id = ? AND install_id = ?`,
			data, id.RunID, id.InstallID)); err != nil {
			return err
		}
	}
	return nil
}
