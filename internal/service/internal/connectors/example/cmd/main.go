// Command connector-example runs the example connector. PORT is where it
// listens (default 8080); STACKR_URL and STACKR_TOKEN, when both are set,
// give it stackr's storage box.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/connectors/adapter"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/example"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	box := example.FromEnv()
	k := example.New(box)
	if err := k.LoadWithin(ctx, 30*time.Second, time.Second); err != nil {
		log.Error("the storage box could not be read", "err", err)
		stop()
		os.Exit(1)
	}
	if box != nil {
		if a, err := box.Addresses(ctx); err == nil {
			log.Info("stackr addresses", "count", len(a))
		}
	}
	if err := example.Run(ctx, ":"+port, adapter.Serve(k)); err != nil {
		log.Error("stopped", "err", err)
		os.Exit(1)
	}
}
