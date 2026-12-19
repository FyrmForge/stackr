package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connector"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func TestConnectorRemovalRetainsDNSAndBindings(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	w := newConnWorld(t)
	in := removalInstall(t, w, nil, "")
	now := time.Now().UTC()
	st, err := w.st.Stacks.Get(ctx, w.stack)
	must(t, err)
	og, err := w.st.Orgs.Get(ctx, st.OrgID)
	must(t, err)
	const id, broad, zone, host = "retiring-account", "broader-account", "sub.example.com", "app.sub.example.com"
	for _, account := range []store.Connector{
		{ID: id, Name: "Original", Kind: connectorKindPrefix + in.ID, Host: "git.example.org", Capabilities: store.StringList{CapDNS, CapGit}, Settings: `{"secret":"retain until cleanup"}`, CreatedAt: now},
		{ID: broad, Name: "Broader", Kind: "broader", Host: "git.example.org", Capabilities: store.StringList{CapDNS, CapGit}, Settings: `{}`, CreatedAt: now},
	} {
		must(t, w.st.Connectors.Create(ctx, account))
		must(t, w.st.Connectors.SetShares(ctx, account.ID, []string{og.ID}))
	}
	for _, z := range []store.DNSDomain{
		{ID: "narrow-zone", ConnectorID: id, Name: zone, ShareAll: true, CreatedAt: now,
			Records: store.CustomRecords{{ID: "declared", Name: "@", Type: "TXT", Value: "preserved"}}},
		{ID: "broader-zone", ConnectorID: broad, Name: "example.com", ShareAll: true, CreatedAt: now},
	} {
		must(t, w.st.DNSDomains.Create(ctx, z))
	}
	zoneID := "narrow-zone"
	must(t, w.st.DNSRecords.Create(ctx, store.DNSRecord{ID: "owned", DNSDomainID: &zoneID, Zone: zone, Name: "@", Type: "TXT", Value: "preserved", Kind: store.RecordCustom, CreatedAt: now}))
	must(t, w.st.Domains.Create(ctx, store.Domain{ID: "private", TileID: w.devT.ID, Host: host, Path: "/", HTTPS: true, ProxyJSON: "{}", TileIngress: tailscaleIngress, CreatedAt: now}))
	must(t, w.st.Domains.Create(ctx, store.Domain{ID: "public", TileID: w.edgeT.ID, Host: "public." + zone, Path: "/", HTTPS: true, ProxyJSON: "{}", CreatedAt: now}))
	st.ConfigConnectorID, st.ConfigRepo, st.ConfigBranch = id, "https://git.example.org/acme/shop", "main"
	must(t, w.st.Stacks.Update(ctx, st))
	og.ConfigConnectorID, og.ConfigRepo = id, "https://git.example.org/acme/config"
	must(t, w.st.Orgs.Update(ctx, og))
	must(t, w.st.Settings.Set(ctx, "server_config_connector", id))
	must(t, w.st.Settings.Set(ctx, "server_config_repo", "https://git.example.org/acme/server"))

	plan, err := w.orch.PlanConnectorRemoval(ctx, adminP(), nil, in.ID)
	must(t, err)
	if len(plan.Warnings) == 0 || !strings.Contains(strings.Join(plan.Warnings, " "), "will be kept") {
		t.Fatalf("missing saved-dependency warning: %+v", plan.Warnings)
	}
	st.ConfigBranch = "review-changed"
	must(t, w.st.Stacks.Update(ctx, st))
	if _, err := w.orch.StartConnectorRemoval(ctx, adminP(), nil, in.ID, ConnectorRemovalIn{Revision: plan.Revision}); !isConflict(err) {
		t.Fatalf("stale review = %v", err)
	}
	before, err := w.st.Connectors.Get(ctx, id)
	must(t, err)
	if before.RemovalState != "" || before.Settings == "" {
		t.Fatalf("stale review changed account removal state or credentials")
	}
	started, err := removeLifecycleForTest(ctx, w, in.ID)
	must(t, err)
	waitConnectorLifecycle(t, w, started.ID, connectorlifecycle.Done)
	account, err := w.st.Connectors.Get(ctx, id)
	must(t, err)
	if account.RemovalState != store.ConnectorRemoved || account.Settings != "" || account.Name != "Original" || account.Host != "git.example.org" {
		t.Fatalf("retained account lost identity or kept credentials")
	}
	shares, err := w.st.Connectors.ShareOrgs(ctx, id)
	must(t, err)
	if !slices.Equal(shares, []string{og.ID}) {
		t.Fatalf("shares = %v", shares)
	}
	for _, name := range []string{host, "public." + zone} {
		z, ok, err := w.orch.managedZone(ctx, og.ID, name)
		must(t, err)
		if !ok || z.ID != zoneID || len(z.Records) != 1 {
			t.Fatalf("%s no longer resolves to the retained DNS zone", name)
		}
	}
	ledger, err := w.st.DNSRecords.List(ctx)
	must(t, err)
	if len(ledger) != 1 || ledger[0].DNSDomainID == nil || *ledger[0].DNSDomainID != zoneID {
		t.Fatalf("DNS record lost its ownership link: %+v", ledger)
	}
	ingress, err := w.orch.ingressPlan(ctx)
	must(t, err)
	for _, name := range []string{host, "public." + zone} {
		p, ok := ingress.Hosts[name]
		if !ok || !p.Unavailable || p.ConnectorID != id || p.PublicRecords || p.PublicRoute || p.PrivateRoute || p.SplitDNS {
			t.Fatalf("%s gained an ingress fallback: %+v", name, p)
		}
	}
	if !ingress.Hosts[host].Private {
		t.Fatal("the private app lost its private intent")
	}
	if _, err := w.orch.ACMEChallenge(ctx, false, "example.com", []libdns.RR{{Name: "_acme-challenge.app.sub", Type: "TXT", Data: "challenge"}}); !errors.Is(err, errs.ErrRefused) {
		t.Fatalf("broader DNS challenge fell through the removed zone: %v", err)
	}
	b, err := w.orch.ServerConfigBinding(ctx)
	must(t, err)
	if b.ConnectorID != id {
		t.Fatalf("server binding = %+v", b)
	}
	goOrg, err := w.st.Orgs.Get(ctx, og.ID)
	must(t, err)
	goStack, err := w.st.Stacks.Get(ctx, st.ID)
	must(t, err)
	if goOrg.ConfigConnectorID != id || goStack.ConfigConnectorID != id || goStack.ConfigBranch != st.ConfigBranch {
		t.Fatal("saved org or stack bindings were changed")
	}
	for _, export := range []func() ([]byte, error){
		func() ([]byte, error) { return w.orch.ExportOrgConfig(ctx, og.ID) },
		func() ([]byte, error) { return w.orch.ExportServerConfig(ctx) },
	} {
		data, err := export()
		must(t, err)
		if !strings.Contains(string(data), "Original") || strings.Contains(string(data), "retain until cleanup") {
			t.Fatalf("export lost the connection name or exposed credentials")
		}
	}
	if _, err := w.orch.SetConfigRepo(ctx, st.ID, id, st.ConfigRepo, "other", ""); !isConflict(err) {
		t.Fatalf("new explicit stack binding to removed connection = %v", err)
	}
	if _, err := w.orch.BindServerConfig(ctx, id, b.Repo, "other", "", false); !isConflict(err) {
		t.Fatalf("new server binding to removed connection = %v", err)
	}
	if _, err := w.orch.AddDNSDomainRecord(ctx, nil, id, zone, CustomRecordIn{Type: "TXT", Value: "new"}); !isConflict(err) {
		t.Fatalf("new DNS record on removed connection = %v", err)
	}
	if err := w.orch.DeleteServerConnector(ctx, id); !isConflict(err) {
		t.Fatalf("deleting a retained identity with dependencies = %v", err)
	}
	connections, err := w.orch.conns.ListForBinding(ctx, og.ID)
	must(t, err)
	if _, err := connector.Pick(connections, "git.example.org", "", id, broad); err == nil {
		t.Fatal("the inherited same-host connection silently took over")
	}

	must(t, w.st.Domains.Delete(ctx, "private"))
	must(t, w.st.Domains.Delete(ctx, "public"))
	must(t, w.orch.UnmanageDNSDomain(ctx, nil, id, zone))
	_, err = w.orch.SetConfigRepo(ctx, st.ID, "", "", "", "")
	must(t, err)
	_, err = w.orch.SetOrgConnector(ctx, og.ID, "")
	must(t, err)
	_, err = w.orch.BindServerConfig(ctx, "", "", "", "", false)
	must(t, err)
	must(t, w.orch.DeleteServerConnector(ctx, id))
	if _, err := w.st.Connectors.Get(ctx, id); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("unreferenced retained identity was not removed: %v", err)
	}
}

func TestConnectorForceRemovalRetainsReferencedIdentity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	in, _, req := needsConnectorRemovalRecovery(t, w, true)
	// A share was preserved independently of the runtime's cleanup outcome.
	// This fixture adds it directly to model an on-disk dependency from before
	// removal checks were enabled.
	must(t, w.st.Connectors.SetShareAll(ctx, "managed-account", true))
	if err := w.orch.RemoveConnector(ctx, nil, "managed-account"); !isConflict(err) {
		t.Fatalf("ordinary delete bypassed removal recovery: %v", err)
	}
	forced, err := w.orch.forceConnectorRemoval(ctx, adminP(), nil, in.ID, req)
	must(t, err)
	waitConnectorLifecycle(t, w, forced.ID, connectorlifecycle.Abandoned)
	c, err := w.st.Connectors.Get(ctx, "managed-account")
	must(t, err)
	if c.RemovalState != store.ConnectorRemoved || c.Settings != "" || !c.ShareAll {
		t.Fatal("forced removal failed to preserve the credential-free shared identity")
	}
}

func TestConnectorRemovalCancelledBeforeDispatchStaysDisabled(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	w := newConnWorld(t)
	w.orch.jobs.Close()
	in := removalInstall(t, w, nil, "")
	removalAccount(t, w, in, "pending-removal-account", `{"pending":{"nonce":"private","user":"member"},"conn":{}}`)
	started, err := removeLifecycleForTest(ctx, w, in.ID)
	must(t, err)
	must(t, w.orch.CancelJob(ctx, started.Attempts[0].JobID))
	cancelled := waitConnectorLifecycle(t, w, started.ID, connectorlifecycle.Attention)
	if a := cancelled.Attempts[0]; a.Status != connectorlifecycle.Cancelled || a.StartedAt != nil {
		t.Fatalf("the removal had dispatched: %+v", a)
	}
	swept, err := w.orch.SweepPendingConnectors(ctx, time.Now().Add(2*time.Hour))
	must(t, err)
	if swept != 0 {
		t.Fatal("the setup sweep removed the connection held for recovery")
	}
	c, err := w.st.Connectors.Get(ctx, "pending-removal-account")
	must(t, err)
	if c.RemovalState != store.ConnectorRemoving || c.Settings == "" {
		t.Fatal("cancelled removal reopened the account or discarded its recovery settings")
	}
	if _, _, _, err := w.orch.conns.Pending(ctx, c.ID); err == nil {
		t.Fatal("the normal setup path exposed a retiring account")
	}
}

func TestConnectorRemovalWaitsForSoftIngress(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	var rig atomic.Pointer[connWorld]
	var unreachable atomic.Bool
	w := newConnWorld(t, withSetup(func(o *Orchestrator) {
		o.sync = &domain.Syncer{
			BuildAll: func(context.Context) (map[string]json.RawMessage, error) {
				w := rig.Load()
				if w == nil {
					return nil, nil
				}
				return map[string]json.RawMessage{w.ctl.ID: json.RawMessage(`{}`), "w1": json.RawMessage(`{}`)}, nil
			},
			Soft: func(node string) bool { return node == "w1" },
			PushNode: func(_ context.Context, node string, _ json.RawMessage) error {
				if node == "w1" && unreachable.Load() {
					return errors.New("ingress is offline")
				}
				return nil
			},
		}
	}))
	rig.Store(w)
	worker, err := w.st.Nodes.Get(ctx, "w1")
	must(t, err)
	worker.Tags = `["ingress"]`
	must(t, w.st.Nodes.Update(ctx, worker))
	in := removalInstall(t, w, nil, "")
	removalAccount(t, w, in, "route-account", `{}`)
	must(t, w.st.Connectors.SetRemovalState(ctx, "route-account", store.ConnectorRemoving))
	must(t, w.st.DNSDomains.Create(ctx, store.DNSDomain{ID: "route-zone", ConnectorID: "route-account", Name: "example.org", ShareAll: true, CreatedAt: time.Now()}))
	must(t, w.st.Domains.Create(ctx, store.Domain{ID: "route-host", TileID: w.devT.ID, Host: "app.example.org", Path: "/", HTTPS: true, ProxyJSON: "{}", CreatedAt: time.Now()}))
	unreachable.Store(true)
	wait, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	err = w.orch.closeConnectorRoutes(wait, in)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("route closure acknowledged with a soft ingress offline: %v", err)
	}
	unreachable.Store(false)
	must(t, w.orch.closeConnectorRoutes(ctx, in))
}
