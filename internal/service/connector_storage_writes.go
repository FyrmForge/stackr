package service

import (
	"context"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/extconn"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type connectorStorageWriteKey struct{}

type connectorStorageWrite struct {
	history int
	grant   context.Context
}

func (a *connAPI) writeStorage(ctx context.Context, in store.ConnectorInstall, write func(*extconn.Leaf) error) error {
	auth, ok := ctx.Value(connectorStorageWriteKey{}).(connectorStorageWrite)
	if !ok {
		return errConnectorLifecycleActive
	}
	return a.o.store.Tx(ctx, func(tx store.Tx) error {
		if auth.grant != nil {
			if auth.grant.Err() != nil {
				return errConnectorLifecycleActive
			}
		} else {
			if err := connectorWriteAvailable(ctx, tx, in.ID); err != nil {
				return err
			}
			// A connector might have stopped and restarted while this request
			// was still reading its body. The retained runs distinguish that
			// request from a new one even after an old image was restored.
			history, err := tx.ConnectorLifecycleRuns.Count(ctx, in.ID)
			if err != nil {
				return err
			}
			if history != auth.history {
				return errConnectorWriteChanged
			}
			current, err := tx.ConnectorInstalls.Get(ctx, in.ID)
			if err != nil {
				return err
			}
			if current.TokenHash != in.TokenHash || current.NodeID != in.NodeID || current.Digest != in.Digest {
				return errConnectorWriteChanged
			}
		}
		return write(extconn.New(tx.ConnectorInstalls, tx.ConnectorGrants, tx.ConnectorKV))
	})
}
