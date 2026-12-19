package service

import (
	"context"
	"slices"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
)

const connectorPublicNetworkLabel = "stackr.connector.public-internet"

// Explicit approval keys prevent a previous host-list review, or approval
// for a different stage, from granting unrestricted public destinations.
func connectorPublicApproval(stage string) string {
	return "lifecycle." + stage + ".public_internet"
}

func connectorPublicPermissions(m *extmanifest.Manifest) []ConnectorPermission {
	l := m.Lifecycle
	if l == nil {
		return nil
	}
	var out []ConnectorPermission
	add := func(stage string, perms []string) {
		if slices.Contains(perms, extmanifest.LifecyclePublicInternet) {
			out = append(out, connectorPublicPermission(stage))
		}
	}
	if l.Install != nil {
		add("install", l.Install.Permissions)
	}
	add("active", l.Active.Permissions)
	if l.Upgrade != nil {
		add("upgrade", l.Upgrade.Permissions)
	}
	if l.Remove != nil {
		add("remove", l.Remove.Permissions)
	}
	return out
}

func connectorPublicPermission(stage string) ConnectorPermission {
	return ConnectorPermission{
		Name: connectorPublicApproval(stage), Dangerous: true,
		Words:  "Can reach any public internet destination during " + stage,
		Reason: "Public access is unrestricted by hostname. Local and private networks remain blocked.",
	}
}

func (o *Orchestrator) requireConnectorPublicInternet(ctx context.Context, installID, stage string) error {
	ok, err := o.extconn.HasGrant(ctx, installID, connectorPublicApproval(stage))
	if err != nil {
		return err
	}
	if !ok {
		return errs.Refusedf("Public internet access was not approved for the connector's %s stage.", stage)
	}
	return nil
}

func connectorBridgeLabel(public bool) string {
	if public {
		return connectorPublicNetworkLabel
	}
	return connectorStorageNetworkLabel
}

func connectorLifecycleDNS(public bool) []string {
	if public {
		// A host resolver may live on the LAN or return private split DNS
		// answers. Use public resolvers from the routed namespace instead.
		return []string{"1.1.1.1", "8.8.8.8"}
	}
	return []string{closedDNS}
}
