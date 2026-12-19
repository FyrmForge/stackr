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
	started, err := removeLifecycleForTest(ctx, w, in.ID)
	must(t, err)
	waitConnectorLifecycle(t, w, started.ID, connectorlifecycle.Done)
	account, err := w.st.Connectors.Get(ctx, "account")
	must(t, err)
	if account.RemovalState != store.ConnectorRemoved || account.Settings != "" {
		t.Fatal("managed DNS did not retain the credential-free account identity")
	}
	if _, err := w.st.DNSDomains.Get(ctx, "managed"); err != nil {
		t.Fatalf("managed DNS was deleted: %v", err)
	}
}
