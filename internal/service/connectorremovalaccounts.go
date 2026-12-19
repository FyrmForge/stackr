package service

import (
	"cmp"
	"context"
	"crypto/hmac"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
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

func finishConnectorRemovalAccounts(ctx context.Context, tx store.Tx, run store.ConnectorLifecycleRun) error {
	in, err := tx.ConnectorInstalls.Get(ctx, run.InstallID)
	if err != nil {
		return err
	}
	rows, err := checkedConnectorRemovalAccounts(ctx, tx.Tables, in, run)
	if err != nil {
		return err
	}
	deps, err := connectorRemovalDependencies(ctx, tx.Tables, rows)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if !slices.ContainsFunc(deps, func(d connectorRemovalDependency) bool { return d.Account == row.ID }) {
			if err := tx.Connectors.Delete(ctx, row.ID); err != nil {
				return err
			}
			continue
		}
		if err := tx.Connectors.SetSettings(ctx, row.ID, ""); err != nil {
			return err
		}
		if err := tx.Connectors.SetRemovalState(ctx, row.ID, store.ConnectorRemoved); err != nil {
			return err
		}
	}
	return nil
}

type connectorRemovalDependency struct {
	Account, Kind, ID string
	Review            []string
}

// Compare references, including the scope of each one, rather than counting
// them. Replacing a reviewed binding with a different one invalidates approval.
func connectorRemovalDependencies(ctx context.Context, tables store.Tables, rows []store.ConnectorSettings) ([]connectorRemovalDependency, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	var out []connectorRemovalDependency
	ids := make(map[string]bool, len(rows))
	add := func(id, kind, ref string, review ...string) {
		out = append(out, connectorRemovalDependency{id, kind, ref, review})
	}
	for _, row := range rows {
		ids[row.ID] = true
		c, err := tables.Connectors.Get(ctx, row.ID)
		if err != nil {
			return nil, err
		}
		orgs, err := tables.Connectors.ShareOrgs(ctx, row.ID)
		if err != nil {
			return nil, err
		}
		if c.ShareAll || len(orgs) != 0 {
			add(row.ID, "shares", row.ID, append([]string{strconv.FormatBool(c.ShareAll)}, orgs...)...)
		}
		zones, err := tables.DNSDomains.ListByConnector(ctx, row.ID)
		if err != nil {
			return nil, err
		}
		for _, z := range zones {
			review := []string{z.Name, z.Scope, z.TileIngress, strconv.FormatBool(z.ShareAll)}
			add(row.ID, "zone", z.ID, append(review, slices.Sorted(slices.Values(z.OrgIDs))...)...)
		}
	}
	serverID, _, err := tables.Settings.Get(ctx, "server_config_connector")
	if err != nil {
		return nil, err
	}
	if ids[serverID] {
		var binding []string
		for _, key := range []string{"server_config_repo", "server_config_branch", "server_config_path", "server_config_auto"} {
			v, _, err := tables.Settings.Get(ctx, key)
			if err != nil {
				return nil, err
			}
			binding = append(binding, v)
		}
		add(serverID, "server config", "server", binding...)
	}
	orgs, err := tables.Orgs.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, org := range orgs {
		if ids[org.ConfigConnectorID] {
			add(org.ConfigConnectorID, "organization config", org.ID, org.ConfigRepo, org.ConfigBranch, org.ConfigPath, strconv.FormatBool(org.ConfigAuto))
		}
		stacks, err := tables.Stacks.ListByOrg(ctx, org.ID)
		if err != nil {
			return nil, err
		}
		for _, stack := range stacks {
			if ids[stack.ConfigConnectorID] {
				add(stack.ConfigConnectorID, "stack config", stack.ID, stack.ConfigRepo, stack.ConfigBranch, stack.ConfigPath)
			}
		}
	}
	slices.SortFunc(out, func(a, b connectorRemovalDependency) int {
		return cmp.Or(strings.Compare(a.Account, b.Account), strings.Compare(a.Kind, b.Kind), strings.Compare(a.ID, b.ID))
	})
	return out, nil
}

func prepareConnectorRemovalAccounts(ctx context.Context, tx store.Tx, run store.ConnectorLifecycleRun, reviewed []connectorRemovalDependency) error {
	in, err := tx.ConnectorInstalls.Get(ctx, run.InstallID)
	if err != nil {
		return err
	}
	rows, err := checkedConnectorRemovalAccounts(ctx, tx.Tables, in, run)
	if err != nil {
		return err
	}
	deps, err := connectorRemovalDependencies(ctx, tx.Tables, rows)
	if err != nil {
		return err
	}
	if !slices.EqualFunc(reviewed, deps, func(a, b connectorRemovalDependency) bool {
		return a.Account == b.Account && a.Kind == b.Kind && a.ID == b.ID && slices.Equal(a.Review, b.Review)
	}) {
		return errs.Conflictf("The connector's saved dependencies changed. Review the removal again.")
	}
	for _, row := range rows {
		if err := tx.Connectors.SetRemovalState(ctx, row.ID, store.ConnectorRemoving); err != nil {
			return err
		}
	}
	return nil
}

// Explicit account removal can release a retained identity after its zone
// and config references have been cleared. Its remaining shares are metadata.
func (o *Orchestrator) deleteRemovedConnector(ctx context.Context, id string) error {
	return o.store.Tx(ctx, func(tx store.Tx) error {
		c, err := tx.Connectors.Get(ctx, id)
		if err != nil {
			return err
		}
		if c.RemovalState != store.ConnectorRemoved {
			return errs.Conflictf("This connection's removal state changed.")
		}
		deps, err := connectorRemovalDependencies(ctx, tx.Tables, []store.ConnectorSettings{{ID: id}})
		if err != nil {
			return err
		}
		if slices.ContainsFunc(deps, func(d connectorRemovalDependency) bool { return d.Kind != "shares" }) {
			return errs.Conflictf("Clear this removed connection's saved DNS domains and configuration bindings before removing its identity.")
		}
		return tx.Connectors.Delete(ctx, id)
	})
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
