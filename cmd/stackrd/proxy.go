package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/signal"
	"syscall"

	"github.com/caddyserver/caddy/v2"
	_ "github.com/caddyserver/caddy/v2/modules/caddyhttp/standard"
	_ "github.com/caddyserver/caddy/v2/modules/caddytls"
	_ "github.com/caddyserver/caddy/v2/modules/logging" // the access log filter encoder
	_ "github.com/caddyserver/caddy/v2/modules/metrics" // the admin API's /metrics
	_ "github.com/mholt/caddy-l4"

	"github.com/FyrmForge/stackr/internal/service"
)

// runProxy is `stackrd proxy`: Caddy as a library, a config sink with no
// Docker socket. Caddy's data and config dirs come from XDG_DATA_HOME and
// XDG_CONFIG_HOME, which the installer points at the proxy's named volume,
// so a restart resumes the autosaved routes and keeps its certificates.
// stackrd re-pushes the full config whenever it sees this container start.
func runProxy() error {
	if err := startProxy(service.ProxyAdmin); err != nil {
		return err
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	return caddy.Stop()
}

// startProxy loads the autosaved config. The private (Tailscale) server binds
// on the connector network's address, which a recreated proxy does not have
// until stackrd's next push joins it, so a load that fails is retried without
// that server: the public sites come up (a private address still gets its 404
// from the others) and the private ones stay closed. Only when that fails too,
// or there is no autosave, it comes up with a bare admin listener. The reduced
// and the bare config are loaded with persist off, so they never replace the
// good autosave; stackrd's next push (a normal config) persists again.
func startProxy(admin string) error {
	bare := fmt.Appendf(nil, `{"admin":{"listen":%q,"config":{"persist":false}}}`, admin)
	cfg, err := os.ReadFile(caddy.ConfigAutosavePath)
	if err == nil {
		// An autosave from before the admin socket still names the old
		// listen address; it must never come back.
		var m map[string]json.RawMessage
		if err = json.Unmarshal(cfg, &m); err == nil {
			m["admin"], _ = json.Marshal(map[string]string{"listen": admin})
			if cfg, err = json.Marshal(m); err == nil {
				if err = caddy.Load(cfg, true); err == nil {
					return nil
				}
			}
			if red, ok := withoutPrivate(m, admin); ok {
				slog.Warn("proxy: autosave did not load, left out the private server until the next push", "err", err)
				err2 := caddy.Load(red, true)
				if err2 == nil {
					return nil
				}
				err = errors.Join(err, err2)
			}
		}
	}
	slog.Warn("proxy: autosave not usable, starting with no routes until the next push", "err", err)
	if err2 := caddy.Load(bare, true); err2 != nil {
		return errors.Join(err, err2)
	}
	return nil
}

// withoutPrivate is the autosave m with the private server removed and
// autosaving off, ok false when it has none.
func withoutPrivate(m map[string]json.RawMessage, admin string) ([]byte, bool) {
	var apps map[string]json.RawMessage
	var httpApp map[string]json.RawMessage
	var servers map[string]json.RawMessage
	if json.Unmarshal(m["apps"], &apps) != nil || json.Unmarshal(apps["http"], &httpApp) != nil ||
		json.Unmarshal(httpApp["servers"], &servers) != nil {
		return nil, false
	}
	if _, ok := servers["private"]; !ok {
		return nil, false
	}
	delete(servers, "private")
	out := maps.Clone(m)
	httpApp["servers"], _ = json.Marshal(servers)
	apps["http"], _ = json.Marshal(httpApp)
	out["apps"], _ = json.Marshal(apps)
	out["admin"], _ = json.Marshal(map[string]any{"listen": admin, "config": map[string]bool{"persist": false}})
	b, err := json.Marshal(out)
	return b, err == nil
}
