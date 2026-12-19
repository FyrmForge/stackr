package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/extconn"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

const (
	connectorStepRole            = "connector-step"
	connectorStorageNetworkLabel = "stackr.connector.storage-only"
	connectorStepTokenPrefix     = "stkstep_"
	connectorStepCleanup         = 20 * time.Second
)

var connectorStepDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

type connectorStepResult struct {
	Status string
	Reason string
}

func connectorStepName(id string) string { return "stackr-xconn-step-" + id }

// runConnectorLifecycleStep validates the pinned stage and runs one finite
// command. The caller owns the durable attempt and its fence.
func (o *Orchestrator) runConnectorLifecycleStep(ctx context.Context, in store.ConnectorInstall, m *extmanifest.Manifest, stage, stepID string, versions ...string) connectorStepResult {
	failed := func(reason string) connectorStepResult { return connectorStepResult{"failed", reason} }
	unknown := func(reason string) connectorStepResult { return connectorStepResult{"unknown", reason} }
	if m == nil || m.Contract != extmanifest.LifecycleContract || m.Lifecycle == nil {
		return failed("This attempt has no supported lifecycle manifest.")
	}
	var declared *extmanifest.LifecycleStage
	switch stage {
	case "install":
		declared = m.Lifecycle.Install
	case "upgrade":
		if m.Lifecycle.Upgrade != nil {
			declared = &m.Lifecycle.Upgrade.LifecycleStage
		}
	case "remove":
		declared = m.Lifecycle.Remove
	}
	if declared == nil {
		return failed("This lifecycle stage is missing from the pinned manifest.")
	}
	i := slices.IndexFunc(declared.Steps, func(step extmanifest.LifecycleStep) bool { return step.ID == stepID })
	if i < 0 {
		return failed("This lifecycle step is missing from the pinned manifest.")
	}
	step := declared.Steps[i]
	if len(step.Command) == 0 || step.TimeoutSeconds < 1 || step.TimeoutSeconds > extmanifest.MaxLifecycleTimeoutSeconds {
		return failed("This lifecycle step has an invalid command or timeout.")
	}
	for _, permission := range declared.Permissions {
		switch permission {
		case extmanifest.LifecycleStorage, extmanifest.LifecyclePublicInternet:
		case extmanifest.LifecycleAccountSettings:
			if stage != "remove" {
				return failed("Account settings are available only to removal steps.")
			}
		default:
			return failed("This permission is unavailable to lifecycle steps.")
		}
	}
	public := slices.Contains(declared.Permissions, extmanifest.LifecyclePublicInternet)
	if public {
		if err := o.requireConnectorPublicInternet(ctx, in.ID, stage); err != nil {
			return failed("Public internet access was not verified for this lifecycle step.")
		}
	}
	if !worker.ValidInstallID(in.ID) || in.NodeID == "" ||
		!strings.HasPrefix(in.Image, docker.ClusterPrefix) || !connectorStepDigest.MatchString(in.Digest) {
		return failed("This attempt has no pinned connector image or node.")
	}

	unlock, err := o.xconn.lockInstall(ctx, in.ID)
	if err != nil {
		return failed("The connector runtime could not be locked.")
	}
	defer unlock()
	active, err := o.connectorContainers(ctx, in.ID, in.NodeID)
	if err != nil || len(active) != 0 {
		return failed("The active connector must be stopped before running a lifecycle step.")
	}
	nctx := WithNode(ctx, in.NodeID)
	if err := o.removeConnectorStep(nctx, in.ID); err != nil {
		return unknown("A previous lifecycle container could not be removed.")
	}
	spec := connectorLifecycleSpec(in, stage, step)
	if stage == "upgrade" && len(versions) == 2 {
		spec.Env = append(spec.Env, "STACKR_LIFECYCLE_SOURCE_VERSION="+versions[0], "STACKR_LIFECYCLE_TARGET_VERSION="+versions[1])
	}
	if _, err := o.docker.LocalDigest(nctx, spec.Image); err != nil {
		if err := o.docker.Pull(nctx, spec.Image, "", io.Discard); err != nil {
			return failed("The node could not load the pinned connector image.")
		}
	}

	storage := slices.Contains(declared.Permissions, extmanifest.LifecycleStorage)
	var accounts []connectorRemovalAccount
	if slices.Contains(declared.Permissions, extmanifest.LifecycleAccountSettings) {
		accounts, err = o.removalAccountsForStep(ctx, in)
		if err != nil {
			return failed("Could not verify approved account settings for this removal step.")
		}
	}
	networked := storage || public || accounts != nil
	var gateway netip.Addr
	if networked {
		var err error
		if in, gateway, err = o.connectorLifecycleBridge(nctx, in, public); err != nil {
			return failed("The node could not prepare isolated connector networking.")
		}
		spec.DisableNetwork = false
		spec.Networks = []docker.NetAttach{{Name: worker.ConnectorNetwork(in.ID)}}
		spec.DNS = connectorLifecycleDNS(public)
	}

	var containerID string
	result := func() connectorStepResult {
		runCtx, cancel := context.WithTimeout(nctx, time.Duration(step.TimeoutSeconds)*time.Second)
		defer cancel()
		if storage || accounts != nil {
			token, revoke, err := o.grantConnectorStep(runCtx, in.ID, storage, accounts)
			if err != nil {
				return failed("The temporary connector grant could not be issued.")
			}
			defer revoke()
			spec.Env = append(spec.Env,
				"STACKR_URL=http://"+gateway.String()+":"+strconv.Itoa(extconn.APIPort),
				"STACKR_TOKEN="+token)
		} else {
			spec.Env = append(spec.Env, "STACKR_URL=", "STACKR_TOKEN=")
		}
		id, err := o.docker.Create(runCtx, spec)
		if err != nil {
			return failed("The node could not create the lifecycle container.")
		}
		containerID = id
		if err := o.docker.Start(runCtx, id); err != nil {
			return unknown("The node could not confirm whether the lifecycle command started.")
		}
		code, err := o.docker.Wait(runCtx, id)
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return unknown("The lifecycle command timed out before reporting a result.")
		}
		if runCtx.Err() != nil || err != nil || code < 0 || code >= 128 {
			return unknown("The lifecycle command stopped without a confirmed result.")
		}
		// Only the exit status crosses into durable job state. The command's
		// output can contain credentials or untrusted provider text.
		switch code {
		case 0:
			return connectorStepResult{"succeeded", ""}
		case 3:
			return connectorStepResult{"skipped", "The connector reported that this step did not apply."}
		case 4:
			if stage == "remove" && declaresTailscale(m) {
				return failed("Reconcile the device or Headscale records manually, then confirm the step.")
			}
			return failed("The connector reported that manual provider work is needed.")
		case 5:
			if stage == "remove" && declaresTailscale(m) {
				return unknown("Could not verify ownership of the saved Tailscale records or device. Reconcile them before continuing.")
			}
			return failed("The connector could not verify the objects it was asked to remove.")
		default:
			return failed(fmt.Sprintf("The lifecycle command failed with exit code %d.", code))
		}
	}()

	cleanup, cancel := context.WithTimeout(context.WithoutCancel(nctx), connectorStepCleanup)
	defer cancel()
	var cleanupErr error
	if containerID != "" {
		cleanupErr = o.docker.StopRemove(docker.WithForceRemoval(cleanup), containerID)
	} else {
		// A lost create response does not prove nothing was created.
		cleanupErr = o.removeConnectorStep(cleanup, in.ID)
	}
	if cleanupErr != nil && !errors.Is(cleanupErr, docker.ErrNotFound) {
		return unknown("The lifecycle container could not be removed.")
	}
	if networked {
		if err := o.docker.RemoveNetwork(cleanup, worker.ConnectorNetwork(in.ID)); err != nil && !errors.Is(err, docker.ErrNotFound) {
			return unknown("The isolated lifecycle network could not be removed.")
		}
	}
	return result
}

func connectorLifecycleSpec(in store.ConnectorInstall, stage string, step extmanifest.LifecycleStep) docker.ContainerSpec {
	// A non-nil empty Cmd clears the image's default arguments.
	args := append([]string{}, step.Command[1:]...)
	return docker.ContainerSpec{
		Name: connectorStepName(in.ID), Image: installRunRef(in),
		Entrypoint: []string{step.Command[0]}, Cmd: args,
		Env: []string{"STACKR_LIFECYCLE_STAGE=" + stage, "STACKR_LIFECYCLE_STEP=" + step.ID, "PORT="},
		Labels: map[string]string{
			installspec.LabelRole: connectorStepRole, docker.LabelSystem: connectorStepRole,
			worker.LabelConnector: in.ID, worker.LabelConnectorPort: "", "stackr.tile": "", "stackr.member": "",
		},
		DisableNetwork: true, DisableHealthcheck: true, NoNewPrivileges: true, ReadOnlyRoot: true,
		CapDrop: []string{"ALL"}, PidsLimit: connectorPids, MemLimitMB: in.MemoryMB, CPULimit: in.CPULimit,
		Restart: "no", Tmpfs: map[string]string{"/tmp": "size=64m,mode=1777"},
	}
}

func (o *Orchestrator) connectorLifecycleBridge(ctx context.Context, in store.ConnectorInstall, public bool) (store.ConnectorInstall, netip.Addr, error) {
	isolated := docker.WithIPv4Bridge(ctx, !public)
	row, err := o.connectorNet(isolated, in)
	name := worker.ConnectorNetwork(in.ID)
	if errors.Is(err, docker.ErrNetworkIsolation) {
		// Active serving is already stopped. Replace only this install's own
		// bridge, and let Docker refuse removal if anything else is attached.
		if err := o.ownConnectorNet(ctx, in, name, netip.Prefix{}); err != nil {
			return in, netip.Addr{}, err
		}
		if err := o.docker.RemoveNetwork(ctx, name); err != nil && !errors.Is(err, docker.ErrNotFound) {
			return in, netip.Addr{}, err
		}
		row, err = o.connectorNet(isolated, in)
	}
	if err != nil {
		return row, netip.Addr{}, err
	}
	labels := map[string]string{
		docker.LabelManaged: "true", worker.LabelConnector: in.ID, connectorBridgeLabel(public): "true",
	}
	networks, err := o.docker.ListNetworks(ctx, labels)
	if err != nil || !slices.Contains(networks, name) {
		return row, netip.Addr{}, errs.Conflictf("The connector network isolation could not be verified.")
	}
	gateway, err := extconn.Gateway(row.Subnet)
	if err != nil {
		return row, netip.Addr{}, err
	}
	gateways, err := o.docker.Gateways(ctx, labels)
	if err != nil || !slices.Contains(gateways, gateway.String()) {
		return row, netip.Addr{}, errs.Conflictf("The connector gateway could not be verified.")
	}
	if err := o.filterBuildNode(ctx); err != nil {
		return row, netip.Addr{}, err
	}
	o.connectorListen(ctx, row, row.NodeID)
	return row, gateway, nil
}

func (o *Orchestrator) removeConnectorStep(ctx context.Context, installID string) error {
	steps, err := o.docker.List(ctx, map[string]string{
		docker.LabelManaged: "true", installspec.LabelRole: connectorStepRole, worker.LabelConnector: installID,
	})
	if err != nil {
		return err
	}
	for _, c := range steps {
		if c.Name == connectorStepName(installID) {
			if err := o.docker.StopRemove(docker.WithForceRemoval(ctx), c.ID); err != nil && !errors.Is(err, docker.ErrNotFound) {
				return err
			}
		}
	}
	return nil
}

// stopConnectorServing also cleans any abandoned step container. It keeps the
// install's storage network available for the queued cleanup steps.
func (o *Orchestrator) stopConnectorServing(ctx context.Context, installID, nodeID string) error {
	unlock, err := o.xconn.lockInstall(ctx, installID)
	if err != nil {
		return err
	}
	defer unlock()
	nctx := WithNode(ctx, nodeID)
	cs, err := o.connectorContainers(nctx, installID, nodeID)
	if err != nil {
		return err
	}
	for _, c := range cs {
		if err := o.docker.StopRemove(nctx, c.ID); err != nil && !errors.Is(err, docker.ErrNotFound) {
			return err
		}
	}
	return o.removeConnectorStep(nctx, installID)
}

type connectorStepGrant struct {
	ctx       context.Context
	installID string
	storage   bool
	accounts  []connectorRemovalAccount
}

func (o *Orchestrator) grantConnectorStep(ctx context.Context, installID string, storage bool, accounts []connectorRemovalAccount) (string, func(), error) {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return "", nil, err
	}
	token := connectorStepTokenPrefix + hex.EncodeToString(key[:])
	hash := extconn.Hash(token)
	a := o.ConnectorAPI().(*connAPI)
	ctx, cancel := context.WithCancel(ctx)
	a.stepGrants.Store(hash, connectorStepGrant{ctx: ctx, installID: installID, storage: storage, accounts: accounts})
	return token, func() {
		cancel()
		a.stepGrants.Delete(hash)
	}, nil
}

func (a *connAPI) connectorStepGrant(token string) (connectorStepGrant, bool) {
	if !strings.HasPrefix(token, connectorStepTokenPrefix) || len(token) != len(connectorStepTokenPrefix)+64 {
		return connectorStepGrant{}, false
	}
	item, ok := a.stepGrants.Load(extconn.Hash(token))
	if !ok {
		return connectorStepGrant{}, false
	}
	grant := item.(connectorStepGrant)
	return grant, grant.ctx.Err() == nil
}
