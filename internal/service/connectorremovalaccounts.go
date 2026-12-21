package service

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connector"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

const (
	connectorRemovalAccountApproval = "lifecycle.remove.account_settings"
	connectorRemovalAccountsPath    = "/v1/removal/accounts"
	connectorRemovalAccountsPage    = 8 // bounded even if every settings object needs JSON escaping
)

type connectorRemovalRunKey struct{}

type connectorRemovalAccount struct {
	ID       string          `json:"id"`
	Settings json.RawMessage `json:"settings"`
}

func withConnectorRemovalRun(ctx context.Context, run store.ConnectorLifecycleRun) context.Context {
	return context.WithValue(ctx, connectorRemovalRunKey{}, run)
}

func connectorRemovalAccountPermission() ConnectorPermission {
	return ConnectorPermission{
		Name: connectorRemovalAccountApproval, Dangerous: true,
		Words:  "Can read saved settings for this installation's accounts during removal",
		Reason: "Account settings may include provider credentials needed to clean up external resources.",
	}
}

func asksConnectorRemovalAccounts(m *extmanifest.Manifest) bool {
	return m.Lifecycle != nil && m.Lifecycle.Remove != nil &&
		slices.Contains(m.Lifecycle.Remove.Permissions, extmanifest.LifecycleAccountSettings)
}

func removalAccountRows(ctx context.Context, tables store.Tables, in store.ConnectorInstall) ([]store.ConnectorSettings, error) {
	rows, err := tables.Connectors.SettingsByKind(ctx, connectorKindPrefix+in.ID)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if in.OrgID != nil && (row.OrgID == nil || *row.OrgID != *in.OrgID) {
			return nil, errs.Conflictf("A connection has a different owner from its installation.")
		}
	}
	slices.SortFunc(rows, func(a, b store.ConnectorSettings) int { return strings.Compare(a.ID, b.ID) })
	return rows, nil
}

func connectorRemovalRevision(in store.ConnectorInstall, rows []store.ConnectorSettings) string {
	if len(rows) == 0 {
		return connectorRuntimeRevision(in)
	}
	return connectorUpgradeRevision(in, rows)
}

func (o *Orchestrator) checkConnectorRemovalRuntime(ctx context.Context, in store.ConnectorInstall, run store.ConnectorLifecycleRun) error {
	_, err := checkedConnectorRemovalAccounts(ctx, o.store.Tables, in, run)
	return err
}

func checkedConnectorRemovalAccounts(ctx context.Context, tables store.Tables, in store.ConnectorInstall, run store.ConnectorLifecycleRun) ([]store.ConnectorSettings, error) {
	if run.Stage != connectorlifecycle.Remove || run.InstallID != in.ID || run.Image != in.Image ||
		run.ImageDigest != in.Digest || run.Manifest != in.Manifest {
		return nil, connectorlifecycle.ErrChanged
	}
	rows, err := removalAccountRows(ctx, tables, in)
	if err != nil {
		return nil, err
	}
	if !hmac.Equal([]byte(run.SettingsRevision), []byte(connectorRemovalRevision(in, rows))) {
		return nil, errs.Conflictf("The connector's runtime or account settings changed after removal was requested.")
	}
	if err := checkConnectorRemovalDependencies(ctx, tables, rows); err != nil {
		return nil, err
	}
	return rows, nil
}

func checkConnectorRemovalAccounts(ctx context.Context, tx store.Tx, run store.ConnectorLifecycleRun) error {
	in, err := tx.ConnectorInstalls.Get(ctx, run.InstallID)
	if err != nil {
		return err
	}
	_, err = checkedConnectorRemovalAccounts(ctx, tx.Tables, in, run)
	return err
}

func deleteConnectorRemovalAccounts(ctx context.Context, tx store.Tx, run store.ConnectorLifecycleRun) error {
	in, err := tx.ConnectorInstalls.Get(ctx, run.InstallID)
	if err != nil {
		return err
	}
	rows, err := checkedConnectorRemovalAccounts(ctx, tx.Tables, in, run)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := tx.Connectors.Delete(ctx, row.ID); err != nil {
			return err
		}
	}
	return nil
}

// Preserve dependent configuration. Managed zones currently cascade with
// account deletion, and bindings name the account directly.
func checkConnectorRemovalDependencies(ctx context.Context, tables store.Tables, rows []store.ConnectorSettings) error {
	if len(rows) == 0 {
		return nil
	}
	var blockers []string
	ids := make(map[string]bool, len(rows))
	for _, row := range rows {
		ids[row.ID] = true
		zones, err := tables.DNSDomains.ListByConnector(ctx, row.ID)
		if err != nil {
			return err
		}
		for _, zone := range zones {
			blockers = append(blockers, "DNS zone "+zone.Name)
		}
		if row.OrgID == nil {
			account, err := tables.Connectors.Get(ctx, row.ID)
			if err != nil {
				return err
			}
			shares, err := tables.Connectors.ShareOrgs(ctx, row.ID)
			if err != nil {
				return err
			}
			if account.ShareAll || len(shares) > 0 {
				blockers = append(blockers, "shares for "+account.Name)
			}
		}
	}
	serverID, _, err := tables.Settings.Get(ctx, "server_config_connector")
	if err != nil {
		return err
	}
	if ids[serverID] {
		blockers = append(blockers, "server configuration")
	}
	orgs, err := tables.Orgs.List(ctx)
	if err != nil {
		return err
	}
	for _, org := range orgs {
		if ids[org.ConfigConnectorID] {
			blockers = append(blockers, "organization "+org.Slug)
		}
		stacks, err := tables.Stacks.ListByOrg(ctx, org.ID)
		if err != nil {
			return err
		}
		for _, stack := range stacks {
			if ids[stack.ConfigConnectorID] {
				blockers = append(blockers, "stack "+org.Slug+"/"+stack.Slug)
			}
		}
	}
	if len(blockers) > 0 {
		slices.Sort(blockers)
		return errs.Conflictf("Clear these dependencies before removing the connector: %s.", strings.Join(blockers, ", "))
	}
	return nil
}

func (o *Orchestrator) removalAccountsForStep(ctx context.Context, in store.ConnectorInstall) ([]connectorRemovalAccount, error) {
	run, ok := ctx.Value(connectorRemovalRunKey{}).(store.ConnectorLifecycleRun)
	if !ok {
		return nil, connectorlifecycle.ErrChanged
	}
	current, err := o.connectorLifecycle.Get(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	if current.InstallID != run.InstallID || current.Generation != run.Generation ||
		current.Stage != connectorlifecycle.Remove || current.Status != connectorlifecycle.Running {
		return nil, connectorlifecycle.ErrChanged
	}
	approved, err := o.extconn.HasGrant(ctx, in.ID, connectorRemovalAccountApproval)
	if err != nil {
		return nil, err
	}
	if !approved {
		return nil, errs.Refusedf("Removal access to account settings was not approved.")
	}
	rows, err := checkedConnectorRemovalAccounts(ctx, o.store.Tables, in, run)
	if err != nil {
		return nil, err
	}
	accounts := make([]connectorRemovalAccount, 0, len(rows))
	for _, row := range rows {
		if !connector.Connected(store.Connector{Settings: row.Settings}) {
			continue // pending setup state is for the panel, not a provider account
		}
		settings := strings.TrimSpace(row.Settings)
		if settings == "" {
			settings = "{}"
		}
		if settings[0] != '{' || len(settings) > 64<<10 || !json.Valid([]byte(settings)) {
			return nil, errs.Conflictf("A connector account has invalid saved settings.")
		}
		accounts = append(accounts, connectorRemovalAccount{ID: row.ID, Settings: json.RawMessage(settings)})
	}
	return accounts, nil
}

func writeConnectorRemovalAccounts(w http.ResponseWriter, r *http.Request, accounts []connectorRemovalAccount) {
	w.Header().Set("Cache-Control", "no-store")
	result := struct {
		Accounts  []connectorRemovalAccount `json:"accounts"`
		NextAfter string                    `json:"next_after,omitempty"`
	}{}
	start := 0
	if after := r.URL.Query().Get("after"); after != "" {
		index, ok := slices.BinarySearchFunc(accounts, after, func(account connectorRemovalAccount, id string) int {
			return strings.Compare(account.ID, id)
		})
		if !ok {
			apiErr(w, http.StatusBadRequest, "The account cursor is invalid.")
			return
		}
		start = index + 1
	}
	end := min(start+connectorRemovalAccountsPage, len(accounts))
	result.Accounts = accounts[start:end]
	if end < len(accounts) {
		result.NextAfter = accounts[end-1].ID
	}
	apiJSON(w, http.StatusOK, result)
}
