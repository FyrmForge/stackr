package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func removalAccount(t *testing.T, w *connWorld, in store.ConnectorInstall, id, settings string) {
	t.Helper()
	must(t, w.st.Connectors.Create(context.Background(), store.Connector{
		ID: id, OrgID: in.OrgID, Kind: connectorKindPrefix + in.ID, Name: id,
		Host: connectorKindPrefix + in.ID, Settings: settings, CreatedAt: time.Now(),
	}))
}

func removalAccountCall(o *Orchestrator, node, install, token, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.Header.Set("Authorization", "Bearer "+token)
	r = r.WithContext(WithConnectorNetwork(WithConnectorNode(r.Context(), node), install))
	w := httptest.NewRecorder()
	o.ConnectorAPI().ServeHTTP(w, r)
	return w
}

func TestConnectorLifecycleRemovalOwnAccounts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	in := removalInstall(t, w, nil, `  remove:
    permissions: [account_settings]
    steps:
      - id: cleanup
        name: Clean up accounts
        command: [connector, cleanup]
        retry_safe: true
`)
	other := w.install(t, "other-install", in.NodeID)
	removalAccount(t, w, in, "account-b", `{"token":"own-b"}`)
	removalAccount(t, w, in, "account-a", `{"token":"own-a"}`)
	removalAccount(t, w, in, "account-pending", `{"pending":{"nonce":"panel-only","user":"member"},"conn":{}}`)
	removalAccount(t, w, other, "account-other", `{"token":"unrelated"}`)
	m, err := extmanifest.ParseWithLifecycle([]byte(in.Manifest), w.orch.builtinKind)
	must(t, err)
	if err := approvedCovers(m, nil); err == nil {
		t.Fatal("removal account credential access lacked its own approval")
	}
	must(t, approvedCovers(m, []string{connectorRemovalAccountApproval}))
	must(t, w.orch.extconn.SetGrants(ctx, in.ID, grantsOf(in.ID, m)))

	type observation struct {
		list, storage, wrongNetwork *httptest.ResponseRecorder
		token                       string
	}
	seen := make(chan observation, 2)
	next := func() observation {
		t.Helper()
		select {
		case result := <-seen:
			return result
		default:
			t.Fatal("the removal command was not started")
			return observation{}
		}
	}
	w.ctlFake.Locked(func() {
		w.ctlFake.ExitCode = 2
		w.ctlFake.Helper = func(spec docker.ContainerSpec) (string, int, bool) {
			if spec.Name != connectorStepName(in.ID) {
				return "", 0, false
			}
			var token string
			for _, env := range spec.Env {
				if value, ok := strings.CutPrefix(env, "STACKR_TOKEN="); ok {
					token = value
				}
			}
			seen <- observation{
				token:        token,
				list:         removalAccountCall(w.orch, in.NodeID, in.ID, token, connectorRemovalAccountsPath),
				storage:      removalAccountCall(w.orch, in.NodeID, in.ID, token, "/v1/storage/keys"),
				wrongNetwork: removalAccountCall(w.orch, in.NodeID, other.ID, token, connectorRemovalAccountsPath),
			}
			return "", 0, false
		}
	})
	start, err := removeLifecycleForTest(ctx, w, in.ID)
	must(t, err)
	failed := waitConnectorLifecycle(t, w, start.ID, connectorlifecycle.Attention)
	first := next()
	if first.list.Code != http.StatusOK || first.list.Header().Get("Cache-Control") != "no-store" ||
		first.storage.Code != http.StatusForbidden || first.wrongNetwork.Code != http.StatusUnauthorized {
		t.Fatalf("scoped account/storage/foreign network statuses = %d/%d/%d", first.list.Code, first.storage.Code, first.wrongNetwork.Code)
	}
	var page struct {
		Accounts []connectorRemovalAccount `json:"accounts"`
	}
	must(t, json.Unmarshal(first.list.Body.Bytes(), &page))
	if len(page.Accounts) != 2 || page.Accounts[0].ID != "account-a" || page.Accounts[1].ID != "account-b" ||
		string(page.Accounts[0].Settings) != `{"token":"own-a"}` || string(page.Accounts[1].Settings) != `{"token":"own-b"}` {
		t.Fatal("removal did not get only the installed connector's accounts in stable order")
	}
	for _, token := range []string{first.token, in.Token} {
		if code := removalAccountCall(w.orch, in.NodeID, in.ID, token, connectorRemovalAccountsPath).Code; code == http.StatusOK {
			t.Fatal("finished step or active token could still read removal account settings")
		}
	}
	for _, id := range []string{"account-a", "account-b", "account-pending"} {
		_, err := w.st.Connectors.Get(ctx, id)
		must(t, err)
	}
	w.ctlFake.Locked(func() { w.ctlFake.ExitCode = 0 })
	_, err = w.orch.retryConnectorRemoval(ctx, adminP(), nil, in.ID, failed.ID, failed.Generation)
	must(t, err)
	waitConnectorLifecycle(t, w, start.ID, connectorlifecycle.Done)
	second := next()
	if second.list.Code != http.StatusOK || second.list.Body.String() != first.list.Body.String() || second.token == first.token {
		t.Fatal("retry did not issue a new grant for the same frozen accounts")
	}
	for _, id := range []string{"account-a", "account-b", "account-pending"} {
		if _, err := w.st.Connectors.Get(ctx, id); !errors.Is(err, errs.ErrNotFound) {
			t.Errorf("removed account %s still exists: %v", id, err)
		}
	}
	account, err := w.st.Connectors.Get(ctx, "account-other")
	must(t, err)
	if account.Settings != `{"token":"unrelated"}` {
		t.Fatal("removal changed an unrelated account")
	}
}

func TestConnectorRemovalAccountsPage(t *testing.T) {
	var accounts []connectorRemovalAccount
	for i := range connectorRemovalAccountsPage + 1 {
		accounts = append(accounts, connectorRemovalAccount{
			ID: fmt.Sprintf("account-%02d", i), Settings: json.RawMessage(`{}`),
		})
	}
	get := func(after string, want int) (page struct {
		Accounts  []connectorRemovalAccount `json:"accounts"`
		NextAfter string                    `json:"next_after"`
	}) {
		t.Helper()
		res := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, connectorRemovalAccountsPath+"?after="+after, nil)
		writeConnectorRemovalAccounts(res, req, accounts)
		if res.Code != want {
			t.Fatalf("cursor %q: got %d, want %d", after, res.Code, want)
		}
		must(t, json.Unmarshal(res.Body.Bytes(), &page))
		return page
	}
	first := get("", http.StatusOK)
	if len(first.Accounts) != connectorRemovalAccountsPage || first.NextAfter != accounts[connectorRemovalAccountsPage-1].ID {
		t.Fatal("first page has the wrong boundary")
	}
	second := get(first.NextAfter, http.StatusOK)
	if len(second.Accounts) != 1 || second.Accounts[0].ID != accounts[len(accounts)-1].ID || second.NextAfter != "" {
		t.Fatal("last page repeated or omitted an account")
	}
	get("another-install", http.StatusBadRequest)
}

func TestConnectorLifecycleRemovalProtectsManagedDNS(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	in := removalInstall(t, w, nil, "")
	removalAccount(t, w, in, "account", `{}`)
	must(t, w.st.DNSDomains.Create(ctx, store.DNSDomain{
		ID: "managed", ConnectorID: "account", Name: "example.org", CreatedAt: time.Now(),
	}))
	var conflict errs.Conflict
	if _, err := removeLifecycleForTest(ctx, w, in.ID); !errors.As(err, &conflict) {
		t.Fatalf("removal with managed DNS: %v", err)
	}
	if _, err := w.st.Connectors.Get(ctx, "account"); err != nil {
		t.Fatalf("account deleted despite refusal: %v", err)
	}
	if _, err := w.st.DNSDomains.Get(ctx, "managed"); err != nil {
		t.Fatalf("managed DNS deleted despite refusal: %v", err)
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
	if err != nil && !errors.Is(err, errConnectorLifecycleActive) {
		t.Fatal(err)
	}
	if swept != 0 {
		t.Fatal("the setup sweep removed the connection held for recovery")
	}
	c, err := w.st.Connectors.Get(ctx, "pending-removal-account")
	must(t, err)
	if c.Settings == "" {
		t.Fatal("cancelled removal reopened the account or discarded its recovery settings")
	}
	if err := w.orch.connectorBindingWrite(ctx, c.ID, func(store.Tx) error { t.Fatal("new binding during removal"); return nil }); !errors.Is(err, errConnectorLifecycleActive) {
		t.Fatalf("binding during removal: %v", err)
	}
}

func TestConnectorRemovalReportsAllBlockersAndRechecksReview(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	w := newConnWorld(t)
	in := removalInstall(t, w, nil, "")
	removalAccount(t, w, in, "account", `{"token":"never-include-this"}`)
	plan, err := w.orch.PlanConnectorRemoval(ctx, adminP(), nil, in.ID)
	must(t, err)
	st, err := w.st.Stacks.Get(ctx, w.stack)
	must(t, err)
	org, err := w.st.Orgs.Get(ctx, st.OrgID)
	must(t, err)
	must(t, w.st.Connectors.SetShares(ctx, "account", []string{org.ID}))
	org.ConfigConnectorID = "account"
	must(t, w.st.Orgs.Update(ctx, org))
	st.ConfigConnectorID = "account"
	must(t, w.st.Stacks.Update(ctx, st))
	must(t, w.st.Settings.Set(ctx, "server_config_connector", "account"))
	must(t, w.st.DNSDomains.Create(ctx, store.DNSDomain{ID: "zone", ConnectorID: "account", Name: "site.example.org", CreatedAt: time.Now()}))
	_, err = w.orch.StartConnectorRemoval(ctx, adminP(), nil, in.ID, ConnectorRemovalIn{Revision: plan.Revision})
	var conflict errs.Conflict
	if !errors.As(err, &conflict) {
		t.Fatalf("expected dependencies conflict, got %v", err)
	}
	for _, want := range []string{"site.example.org", "shares for account", "organization " + org.Slug, "stack " + org.Slug + "/" + st.Slug, "server configuration"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "never-include-this") {
		t.Fatal("settings leaked into removal blockers")
	}
	if _, err := w.st.ConnectorLifecycleRuns.GetOpen(ctx, in.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("unexpected open removal: %v", err)
	}
}

func TestConnectorUpgradeWithManagedDNS(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	w := newConnWorld(t)
	old, req, _ := lifecycleUpgradeInput(t, w, false)
	removalAccount(t, w, old, "dns-account", `{}`)
	now := time.Now().UTC()
	must(t, w.st.DNSDomains.Create(ctx, store.DNSDomain{ID: "zone", ConnectorID: "dns-account", Name: "example.org", ShareAll: true, CreatedAt: now}))
	must(t, w.st.Domains.Create(ctx, store.Domain{ID: "public", TileID: w.edgeT.ID, Host: "public.example.org", Path: "/", HTTPS: true, ProxyJSON: "{}", CreatedAt: now}))
	plan, err := w.orch.PlanConnectorUpdate(ctx, adminP(), nil, old.ID, ConnectorPlanIn{Image: req.Image, SupportsLifecycle: true})
	must(t, err)
	req.SettingsRevision = plan.SettingsRevision
	view, err := w.orch.UpdateConnectorInstall(ctx, adminP(), nil, old.ID, req)
	must(t, err)
	waitConnectorLifecycle(t, w, view.Lifecycle.RunID, connectorlifecycle.Done)
}

func TestConnectorForceRemovalRechecksDependenciesBeforeStopping(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	w := newConnWorld(t)
	in, run, req := needsConnectorRemovalRecovery(t, w, true)
	must(t, w.st.DNSDomains.Create(ctx, store.DNSDomain{ID: "late-zone", ConnectorID: "managed-account", Name: "late.example.org", CreatedAt: time.Now()}))
	forced, err := w.orch.forceConnectorRemoval(ctx, adminP(), nil, in.ID, req)
	must(t, err)
	w.wait(t, Job{ID: forced.Attempts[len(forced.Attempts)-1].JobID})
	after := waitConnectorLifecycle(t, w, run.ID, connectorlifecycle.Attention)
	if a := after.Attempts[len(after.Attempts)-1]; a.Status != connectorlifecycle.Failed {
		t.Fatalf("force result: %+v", a)
	}
	_, err = w.st.DNSDomains.Get(ctx, "late-zone")
	must(t, err)
}
