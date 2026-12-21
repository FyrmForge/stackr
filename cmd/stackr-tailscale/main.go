// Command stackr-tailscale is the Tailscale connector: it joins a tailnet (or
// Headscale), answers private DNS and forwards tailnet traffic to stackr's private listener.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

type noStackr struct{ Stackr }

func (noStackr) Get(context.Context, string) ([]byte, error) { return nil, errNoStackr }
func (noStackr) Put(context.Context, string, []byte) error   { return errNoStackr }
func (noStackr) Delete(context.Context, string) error        { return errNoStackr }
func (noStackr) Keys(context.Context, string) ([]string, error) {
	return nil, errNoStackr
}
func (noStackr) Handoff(context.Context) (*Handoff, error) { return nil, errNoStackr }
func (noStackr) PostStatus(context.Context, Status) error  { return errNoStackr }
func (noStackr) SetWarning(context.Context, string, string) error {
	return errNoStackr
}
func (noStackr) ClearWarning(context.Context, string) error { return errNoStackr }

var errNoStackr = errors.New("stackr: STACKR_URL or STACKR_TOKEN is not set")

func main() {
	_ = os.Setenv("TS_NO_LOGS_NO_SUPPORT", "true")
	setNetstackKeepalive()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	st := stackrFromEnv()
	if st == nil {
		log.Warn("stackr is not configured")
		st = noStackr{}
	}
	api := NewTSAPI()
	if os.Getenv("STACKR_LIFECYCLE_STAGE") == "remove" {
		client, ok := st.(*stackrClient)
		if !ok || len(os.Args) != 2 {
			os.Exit(removeUnverified)
		}
		accounts, err := client.removalAccounts(ctx)
		if err != nil {
			os.Exit(removeFailed)
		}
		os.Exit(NewRuntime(client, api, log).removeLifecycle(ctx, os.Args[1], accounts))
	}
	rt := NewRuntime(st, api, log)
	go rt.Run(ctx)
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	srv := &http.Server{
		Addr: ":" + port, Handler: (&Server{RT: rt, API: api}).Handler(),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 40 * time.Second,
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Error("stopped", "err", err)
		os.Exit(1) //nolint:gocritic // the defer only frees the signal handler
	}
}

func (noStackr) Addresses(context.Context) (Inventory, error) { return Inventory{}, errNoStackr }
