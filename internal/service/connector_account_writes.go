package service

import (
	"context"
	"errors"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connector"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// The connector leaf uses this store for ordinary account mutations. A
// lifecycle hold and an account write serialize on the same SQLite write
// transaction. Lifecycle-owned recovery uses its own transaction directly.
type connectorAccountWrites struct {
	store.ConnectorStore
	tx func(context.Context, func(store.Tx) error) error
}

type connectorAccountRevisionKey struct{}

type connectorAccountRevision struct {
	installID string
	history   int
}

var errConnectorWriteChanged = errs.Conflictf("The connector changed while this request was running.")

// Remember which lifecycle the request saw before a provider call. The
// eventual write rechecks it even if an upgrade has already settled.
func (o *Orchestrator) connectorAccountWriteContext(ctx context.Context, kind string) (context.Context, error) {
	installID, installed := strings.CutPrefix(kind, connectorKindPrefix)
	if !installed {
		return ctx, nil
	}
	history, err := o.store.ConnectorLifecycleRuns.Count(ctx, installID)
	if err != nil {
		return nil, err
	}
	if err := o.connectorLifecycleAvailable(ctx, installID); err != nil {
		return nil, err
	}
	return context.WithValue(ctx, connectorAccountRevisionKey{}, connectorAccountRevision{installID, history}), nil
}

func connectorWriteAvailable(ctx context.Context, tx store.Tx, installID string) error {
	_, err := tx.ConnectorLifecycleRuns.GetOpen(ctx, installID)
	switch {
	case errors.Is(err, errs.ErrNotFound):
		return nil
	case err != nil:
		return err
	default:
		return errConnectorLifecycleActive
	}
}

func checkConnectorAccountWrite(ctx context.Context, tx store.Tx, kind string) error {
	installID, installed := strings.CutPrefix(kind, connectorKindPrefix)
	if !installed {
		return nil
	}
	if err := connectorWriteAvailable(ctx, tx, installID); err != nil {
		return err
	}
	seen, ok := ctx.Value(connectorAccountRevisionKey{}).(connectorAccountRevision)
	if !ok || seen.installID != installID {
		return nil
	}
	history, err := tx.ConnectorLifecycleRuns.Count(ctx, installID)
	if err != nil {
		return err
	}
	if history != seen.history {
		return errConnectorWriteChanged
	}
	return nil
}

func (s connectorAccountWrites) write(ctx context.Context, id, nextKind string, fn func(store.ConnectorStore) error) error {
	var currentKind string
	if id != "" {
		var err error
		currentKind, err = s.Kind(ctx, id)
		if err != nil {
			return err
		}
	}
	if !strings.HasPrefix(currentKind, connectorKindPrefix) && !strings.HasPrefix(nextKind, connectorKindPrefix) {
		return fn(s.ConnectorStore)
	}
	return s.tx(ctx, func(tx store.Tx) error {
		if id != "" {
			current, err := tx.Connectors.Get(ctx, id)
			if err != nil {
				return err
			}
			if err := connector.Available(current); err != nil {
				return err
			}
			currentKind = current.Kind
		}
		for _, kind := range []string{currentKind, nextKind} {
			if err := checkConnectorAccountWrite(ctx, tx, kind); err != nil {
				return err
			}
		}
		return fn(tx.Connectors)
	})
}

func (s connectorAccountWrites) Create(ctx context.Context, c store.Connector) error {
	return s.write(ctx, "", c.Kind, func(t store.ConnectorStore) error { return t.Create(ctx, c) })
}

func (s connectorAccountWrites) Update(ctx context.Context, c store.Connector) error {
	return s.write(ctx, c.ID, c.Kind, func(t store.ConnectorStore) error { return t.Update(ctx, c) })
}

func (s connectorAccountWrites) Delete(ctx context.Context, id string) error {
	return s.write(ctx, id, "", func(t store.ConnectorStore) error { return t.Delete(ctx, id) })
}

func (s connectorAccountWrites) MakeServer(ctx context.Context, id, orgID string) error {
	return s.write(ctx, id, "", func(t store.ConnectorStore) error { return t.MakeServer(ctx, id, orgID) })
}

func (s connectorAccountWrites) SetShares(ctx context.Context, id string, orgIDs []string) error {
	return s.write(ctx, id, "", func(t store.ConnectorStore) error { return t.SetShares(ctx, id, orgIDs) })
}

func (s connectorAccountWrites) SetShareAll(ctx context.Context, id string, all bool) error {
	return s.write(ctx, id, "", func(t store.ConnectorStore) error { return t.SetShareAll(ctx, id, all) })
}

func (s connectorAccountWrites) SetName(ctx context.Context, id, name string) error {
	return s.write(ctx, id, "", func(t store.ConnectorStore) error { return t.SetName(ctx, id, name) })
}

func (s connectorAccountWrites) SetApp(ctx context.Context, id, name, settings string) error {
	return s.write(ctx, id, "", func(t store.ConnectorStore) error { return t.SetApp(ctx, id, name, settings) })
}

func (s connectorAccountWrites) SetSettings(ctx context.Context, id, settings string) error {
	return s.write(ctx, id, "", func(t store.ConnectorStore) error { return t.SetSettings(ctx, id, settings) })
}
