package service

import (
	"context"
	"errors"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connector"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Check the account in the same write transaction as its new reference.
// The lifecycle transaction either sees this binding or closes the account first.
func checkConnectorBinding(ctx context.Context, tx store.Tx, id string) error {
	if id == "" {
		return nil
	}
	c, err := tx.Connectors.Get(ctx, id)
	if err != nil {
		return err
	}
	if err := connector.Available(c); err != nil {
		return err
	}
	return checkConnectorNotRemoving(ctx, tx, c)
}

func checkConnectorNotRemoving(ctx context.Context, tx store.Tx, c store.Connector) error {
	if c.RemovalState == store.ConnectorRemoving {
		return connector.Available(c)
	}
	installID, installed := strings.CutPrefix(c.Kind, connectorKindPrefix)
	if !installed {
		return nil
	}
	// Removals that began before the state column also close the account.
	run, err := tx.ConnectorLifecycleRuns.GetOpen(ctx, installID)
	if errors.Is(err, errs.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if run.Stage == connectorlifecycle.Remove {
		return errConnectorLifecycleActive
	}
	return nil
}

func (o *Orchestrator) connectorBindingWrite(ctx context.Context, id string, write func(store.Tx) error) error {
	return o.store.Tx(ctx, func(tx store.Tx) error {
		if err := checkConnectorBinding(ctx, tx, id); err != nil {
			return err
		}
		return write(tx)
	})
}

// DNS domain changes run through the same check whether entered by the API,
// the panel, or a configuration file. Removing a saved zone is explicit and
// still goes through the usual dependent-host checks in the service.
type connectorDNSWrites struct {
	store.DNSDomainStore
	tx func(context.Context, func(store.Tx) error) error
}

func (s connectorDNSWrites) Create(ctx context.Context, d store.DNSDomain) error {
	return s.tx(ctx, func(tx store.Tx) error {
		if err := checkConnectorBinding(ctx, tx, d.ConnectorID); err != nil {
			return err
		}
		return tx.DNSDomains.Create(ctx, d)
	})
}

func (s connectorDNSWrites) Update(ctx context.Context, d store.DNSDomain) error {
	return s.tx(ctx, func(tx store.Tx) error {
		if err := checkConnectorBinding(ctx, tx, d.ConnectorID); err != nil {
			return err
		}
		return tx.DNSDomains.Update(ctx, d)
	})
}

func (s connectorDNSWrites) SetTileIngress(ctx context.Context, id, ingress string) error {
	return s.tx(ctx, func(tx store.Tx) error {
		d, err := tx.DNSDomains.Get(ctx, id)
		if err != nil {
			return err
		}
		if err := checkConnectorBinding(ctx, tx, d.ConnectorID); err != nil {
			return err
		}
		return tx.DNSDomains.SetTileIngress(ctx, id, ingress)
	})
}
