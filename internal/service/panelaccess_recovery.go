package service

import (
	"context"
	"fmt"
	"os"

	"github.com/FyrmForge/hamr/pkg/db/sqlite"

	appdb "github.com/FyrmForge/stackr/internal/db"
	"github.com/FyrmForge/stackr/internal/paneldb"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/internal/secrets"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

const panelRecoveryAction = "panel.access_recovery"

// RecoverPublicPanel is the controller console's explicit recovery operation.
// It opens the existing database and never boots or migrates the application.
func RecoverPublicPanel(ctx context.Context, cfg Config, confirmedHost string) error {
	if !panelProbeHost(confirmedHost) || confirmedHost != canonHost(confirmedHost) {
		return errs.Invalidf("host", "Confirm the configured panel hostname.")
	}
	path := DBPathOr(cfg.DataDir, cfg.DBPath)
	if err := paneldb.Check(cfg.DataDir, path); err != nil {
		return err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return errs.Conflictf("The panel database is not a regular file.")
	}
	box, err := secrets.New(cfg.SecretsKey)
	if err != nil {
		return err
	}
	db, err := sqlite.ConnectContext(ctx, path)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	_, dirty, err := sqlite.MigrateVersion(db, appdb.MigrateConfig())
	if err != nil {
		return err
	}
	if dirty {
		return errs.Conflictf("Resolve the interrupted database migration before recovering panel access.")
	}
	return store.New(db, box).Tx(ctx, func(tx store.Tx) error {
		host, err := settings.New(tx.Settings, bootSettings(cfg)).Get(ctx, "panel_domain")
		if err != nil {
			return err
		}
		if host != confirmedHost {
			return errs.Conflictf("The confirmation does not match the configured panel hostname.")
		}
		mode, _, err := tx.Settings.Get(ctx, "panel_tailscale")
		if err != nil {
			return err
		}
		if mode != "true" {
			return errs.Conflictf("The panel is already set to Public.")
		}
		if err := tx.Settings.Set(ctx, "panel_tailscale", "false"); err != nil {
			return err
		}
		return audit(tx).Append(ctx, securitylog.Event{
			Action: panelRecoveryAction, TargetKind: "panel", TargetID: host,
			Detail: fmt.Sprintf("source=controller-console panel=%s mode=public", host),
		})
	})
}
