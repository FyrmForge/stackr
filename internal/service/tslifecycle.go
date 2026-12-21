package service

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/extconn"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

const tsLifecycleIdentityKey = "identity/state_key"

func tsBindingIn(ctx context.Context, tx store.Tables) (tsBinding, bool, error) {
	raw, ok, err := tx.Settings.Get(ctx, tsBindingKey)
	if err != nil || !ok {
		return tsBinding{}, false, err
	}
	var b tsBinding
	err = json.Unmarshal([]byte(raw), &b)
	return b, err == nil, err
}

func bindTSLifecycle(ctx context.Context, tx store.Tx, id string) error {
	if err := checkLegacyTSUninstall(ctx, tx.Settings); err != nil {
		return err
	}
	if _, bound, err := tsBindingIn(ctx, tx.Tables); err != nil {
		return err
	} else if bound {
		return errs.Conflictf("A Tailscale connector is already installed.")
	}
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return err
	}
	installs := extconn.New(tx.ConnectorInstalls, tx.ConnectorGrants, tx.ConnectorKV)
	if err := installs.KVPut(ctx, id, tsLifecycleIdentityKey, []byte(base64.StdEncoding.EncodeToString(key[:]))); err != nil {
		return err
	}
	return setTSBindingIn(ctx, tx, tsBinding{InstallID: id, State: tsActive})
}

func setTSBindingIn(ctx context.Context, tx store.Tx, b tsBinding) error {
	raw, err := json.Marshal(b)
	if err != nil {
		return err
	}
	return tx.Settings.Set(ctx, tsBindingKey, string(raw))
}

func checkLegacyTSUninstall(ctx context.Context, settings store.SettingStore) error {
	if id, ok, err := settings.Get(ctx, tsUninstallKey); err != nil {
		return err
	} else if ok && id != "" {
		return errs.Conflictf("Resolve the previous Tailscale uninstall before continuing.")
	}
	return nil
}

func migrateTSLifecycle(ctx context.Context, tx store.Tx, id string) error {
	b, bound, err := tsBindingIn(ctx, tx.Tables)
	if err != nil {
		return err
	}
	if !bound || b.InstallID != id || b.State != tsActive || b.Uninstalling || b.Detached {
		return errs.Conflictf("Resolve the previous Tailscale removal before upgrading.")
	}
	if err := checkLegacyTSUninstall(ctx, tx.Settings); err != nil {
		return err
	}
	key, err := tx.Settings.GetSealed(ctx, tsStateKeyPrefix+id)
	if err != nil {
		return err
	}
	decoded, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(decoded) != 32 {
		return errs.Conflictf("The original Tailscale device key is missing or unreadable. Reconcile its identity before upgrading.")
	}
	return extconn.New(tx.ConnectorInstalls, tx.ConnectorGrants, tx.ConnectorKV).KVPut(ctx, id, tsLifecycleIdentityKey, []byte(key))
}

func reviewedTSBinding(ctx context.Context, tables store.Tables, id string) (tsBinding, error) {
	b, bound, err := tsBindingIn(ctx, tables)
	if err != nil {
		return tsBinding{}, err
	}
	if !bound || b.InstallID != id {
		return tsBinding{}, errs.Conflictf("The Tailscale installation has no matching binding. Reconcile it before removal.")
	}
	return b, nil
}

func prepareTSRemoval(ctx context.Context, tx store.Tx, id string, reviewedPanelMode bool) error {
	b, err := reviewedTSBinding(ctx, tx.Tables, id)
	if err != nil {
		return err
	}
	mode, _, err := tx.Settings.Get(ctx, "panel_tailscale")
	if err != nil {
		return err
	}
	if (mode == "true") != reviewedPanelMode {
		return errs.Conflictf("Panel access changed. Review the connector removal again.")
	}
	rows, err := tx.Connectors.SettingsByKind(ctx, connectorKindPrefix+id)
	if err != nil {
		return err
	}
	if len(rows) != 0 && (len(rows) != 1 || rows[0].ID != b.ConnectorID || rows[0].OrgID != nil) ||
		len(rows) == 0 && b.ConnectorID != "" {
		return errs.Conflictf("The saved Tailscale account does not match this installation's binding.")
	}
	b.State, b.CleanupError, b.Detached = tsRemoving, "", false
	return setTSBindingIn(ctx, tx, b)
}

func finishTSRemoval(ctx context.Context, tx store.Tx, id string) (bool, error) {
	b, bound, err := tsBindingIn(ctx, tx.Tables)
	if err != nil || !bound || b.InstallID != id {
		return false, err
	}
	if err := tx.Settings.Delete(ctx, tsBindingKey); err != nil {
		return false, err
	}
	if err := tx.Settings.Delete(ctx, tsStateKeyPrefix+id); err != nil {
		return false, err
	}
	return true, nil
}

func (o *Orchestrator) lifecycleTSIdentity(ctx context.Context, in store.ConnectorInstall) (string, error) {
	key, err := o.extconn.KVGet(ctx, in.ID, tsLifecycleIdentityKey)
	if errors.Is(err, errs.ErrNotFound) {
		return "", errs.Conflictf("The Tailscale device key is missing. Reconcile its identity before continuing.")
	}
	return string(key), err
}

// The old key remains available for rollback until the new runtime has
// reported a joined device. Retire only the verified duplicate.
func (o *Orchestrator) retireLegacyTSIdentity(ctx context.Context, installID string) {
	err := o.store.Tx(ctx, func(tx store.Tx) error {
		if _, err := connectorlifecycle.New(tx.ConnectorLifecycleRuns).Active(ctx, installID); err == nil {
			return nil
		} else if !errors.Is(err, errs.ErrNotFound) {
			return err
		}
		old, err := tx.Settings.GetSealed(ctx, tsStateKeyPrefix+installID)
		if err != nil || old == "" {
			return err
		}
		current, err := extconn.New(tx.ConnectorInstalls, tx.ConnectorGrants, tx.ConnectorKV).KVGet(ctx, installID, tsLifecycleIdentityKey)
		if err != nil || string(current) != old {
			return err
		}
		return tx.Settings.Delete(ctx, tsStateKeyPrefix+installID)
	})
	o.warnTS("old state key not retired", err)
}
