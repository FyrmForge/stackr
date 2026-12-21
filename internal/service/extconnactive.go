package service

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"time"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type connectorActivationKey struct{}

func connectorActivating(ctx context.Context, id string) bool {
	active, _ := ctx.Value(connectorActivationKey{}).(string)
	return active == id
}

func (o *Orchestrator) connectorServingAvailable(ctx context.Context, id string, lifecycle bool) error {
	if err := o.connectorLifecycleAvailable(ctx, id); err != nil {
		return err
	}
	if !lifecycle {
		return nil
	}
	activated, err := o.connectorLifecycle.Activated(ctx, id)
	if err != nil {
		return err
	}
	if !activated {
		return errConnectorLifecycleActive
	}
	return nil
}

func (o *Orchestrator) connectorActiveStage(in store.ConnectorInstall) (*extmanifest.LifecycleActive, error) {
	if !extmanifest.DeclaresLifecycle([]byte(in.Manifest)) {
		return nil, nil
	}
	m, err := extmanifest.ParseWithLifecycle([]byte(in.Manifest), o.builtinKind)
	if err != nil {
		return nil, err
	}
	return &m.Lifecycle.Active, nil
}

func lifecycleActiveSpec(in store.ConnectorInstall, gw netip.Addr, stage *extmanifest.LifecycleActive) docker.ContainerSpec {
	spec := connectorSpec(in, gw)
	spec.Entrypoint = []string{stage.Command[0]}
	spec.Cmd = append([]string{}, stage.Command[1:]...)
	spec.Env = append(spec.Env, "STACKR_LIFECYCLE_STAGE=active")
	spec.DisableHealthcheck = true // readiness uses the connector's HTTP endpoint
	spec.DNS = connectorLifecycleDNS(slices.Contains(stage.Permissions, extmanifest.LifecyclePublicInternet))
	// The service can recreate an active container from its durable row. Do
	// not let Docker restart a candidate that had not passed activation.
	spec.Restart = "no"
	spec.Labels[installspec.LabelSpec] = connectorStamp(spec, in.TokenHash)
	return spec
}

func (o *Orchestrator) activateConnectorRuntime(ctx context.Context, in store.ConnectorInstall) connectorStepResult {
	stage, err := o.connectorActiveStage(in)
	if err != nil || stage == nil && !o.IsTailscaleInstall(ctx, in.ID) {
		return connectorStepResult{Status: connectorlifecycle.Failed, Reason: "Could not read the connector's active-stage command."}
	}
	activate, cancel := context.WithCancel(context.WithValue(ctx, connectorActivationKey{}, in.ID))
	defer cancel()
	if stage != nil && slices.Contains(stage.Permissions, extmanifest.LifecycleStorage) {
		o.xconn.activating.Store(in.ID, activate)
		defer o.xconn.activating.Delete(in.ID)
	}
	err = func() error {
		unlock, err := o.xconn.lockInstall(activate, in.ID)
		if err != nil {
			return err
		}
		defer unlock()
		if _, err := o.ensureConnector(activate, in); err != nil {
			return err
		}
		return o.waitHealthy(activate, in.ID)
	}()
	if err == nil {
		return connectorStepResult{Status: connectorlifecycle.Succeeded}
	}
	cancel()
	cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer stop()
	if err := o.stopConnectorServing(cleanup, in.ID, in.NodeID); err != nil || ctx.Err() != nil {
		return connectorStepResult{Status: connectorlifecycle.Unknown, Reason: "Could not confirm the outcome of starting the connector."}
	}
	return connectorStepResult{Status: connectorlifecycle.Failed, Reason: "The connector's active process did not pass its health check."}
}

func isConnectorStorageCall(path string) bool {
	return path == "/v1/storage" || path == "/v1/storage/keys"
}

func (o *Orchestrator) connectorActiveCall(ctx context.Context, in store.ConnectorInstall, method, path string) error {
	if connectorActivating(ctx, in.ID) && method == "GET" && path == "/healthz" {
		return nil
	}
	if err := o.connectorServingAvailable(ctx, in.ID, extmanifest.DeclaresLifecycle([]byte(in.Manifest))); err != nil {
		return err
	}
	stage, err := o.connectorActiveStage(in)
	if err != nil || stage == nil || (method == "GET" && path == "/healthz") {
		return err
	}
	if !slices.Contains(stage.Permissions, extmanifest.LifecyclePrivateListener) {
		return errs.Refusedf("This connector has no active private listener permission.")
	}
	return nil
}

func (o *Orchestrator) connectorActiveAPI(ctx context.Context, in store.ConnectorInstall, path string) (context.Context, error) {
	if err := o.connectorServingAvailable(ctx, in.ID, extmanifest.DeclaresLifecycle([]byte(in.Manifest))); err != nil {
		if grant, ok := o.xconn.activating.Load(in.ID); errors.Is(err, errConnectorLifecycleActive) && ok && isConnectorStorageCall(path) {
			activation := grant.(context.Context)
			if activation.Err() == nil {
				return activation, nil
			}
		}
		return nil, err
	}
	stage, err := o.connectorActiveStage(in)
	if err != nil {
		return nil, err
	}
	if stage != nil && isConnectorStorageCall(path) && !slices.Contains(stage.Permissions, extmanifest.LifecycleStorage) {
		return nil, errs.Refusedf("This connector has no active storage permission.")
	}
	if stage != nil && path == "/v1/refresh" && !slices.Contains(stage.Permissions, extmanifest.LifecyclePrivateListener) {
		return nil, errs.Refusedf("This connector has no active private listener permission.")
	}
	return nil, nil
}
