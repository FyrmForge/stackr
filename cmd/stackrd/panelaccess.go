package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/FyrmForge/hamr/pkg/config"

	"github.com/FyrmForge/stackr/internal/service"
)

func recoverPanelAccess(args []string, out io.Writer) error {
	if os.Geteuid() != 0 {
		return errors.New("panel recovery requires root on the controller")
	}
	fs := flag.NewFlagSet("panel-recovery", flag.ContinueOnError)
	host := fs.String("confirm-public", "", "configured panel hostname to make public")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *host == "" || fs.NArg() != 0 {
		return errors.New("usage: stackrd panel-recovery --confirm-public <configured-hostname>")
	}
	if err := checkPanelDB(); err != nil {
		return err
	}
	key, err := masterKey()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg := service.Config{
		DataDir:     envDataDir,
		DBPath:      envDatabasePath,
		SecretsKey:  key,
		PanelDomain: config.GetEnvOrDefault("PANEL_DOMAIN", ""),
	}
	if err := service.RecoverPublicPanel(ctx, cfg, *host); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(out, "Public panel access saved. Restart the panel container to reload the proxy rules.")
	return nil
}
