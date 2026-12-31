package main

import (
	"bufio"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service"
)

// kindOptionKeys maps a dev.env key to a connector kind's option. A new
// kind's dev endpoint is one row. GITHUB_CA is a full path inside the panel
// container.
var kindOptionKeys = map[string]struct{ kind, option string }{
	"NAMECHEAP_API":  {"namecheap", "api"},
	"GITHUB_URL":     {"github", "url"},
	"GITHUB_CA":      {"github", "ca"},
	"CLOUDFLARE_API": {"cloudflare", "api"},
}

// devSettings reads <dataDir>/dev.env once at start: KEY=VALUE lines, #
// comments and blank lines ignored. A missing file changes nothing. It is
// the playground's way to point stackrd at a private ACME CA, a fake
// Namecheap and a fake GitHub; production has no such file. Keys: ACME_CA,
// ACME_CA_ROOT, GITHUB_AVATARS, TAILSCALE_IMAGE, TAILSCALE_API, EXTRA_CA_DIR, ADDRESS_LOOKUP, ADDRESS_EVERY, the two DEV_CONNECTOR_ keys (developer mode) and the keys in kindOptionKeys.
func devSettings(log *slog.Logger, dataDir string, cfg *service.Config) {
	f, err := os.Open(filepath.Join(dataDir, "dev.env"))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Warn("dev.env unreadable", "err", err)
		}
		return
	}
	defer func() { _ = f.Close() }()
	var active []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, _ := strings.Cut(line, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if o, ok := kindOptionKeys[k]; ok {
			if cfg.KindOptions == nil {
				cfg.KindOptions = map[string]map[string]string{}
			}
			if cfg.KindOptions[o.kind] == nil {
				cfg.KindOptions[o.kind] = map[string]string{}
			}
			cfg.KindOptions[o.kind][o.option] = v
			active = append(active, k)
			continue
		}
		switch k {
		case "DEV_CONNECTOR_MANIFEST": // a manifest file path inside the panel container
			cfg.DevConnector.Manifest = v
		case "DEV_CONNECTOR_URL": // where the developer's own connector listens
			cfg.DevConnector.URL = v
		case "ADDRESS_LOOKUP": // two URLs separated by a space
			u := strings.Fields(v)
			if len(u) != 2 {
				log.Warn("dev.env: ADDRESS_LOOKUP needs two URLs, ignored")
				continue
			}
			cfg.AddressLookup = [2]string{u[0], u[1]}
		case "ADDRESS_EVERY": // a Go duration
			d, err := time.ParseDuration(v)
			if err != nil || d <= 0 {
				log.Warn("dev.env: ADDRESS_EVERY is not a positive duration, ignored", "value", v)
				continue
			}
			cfg.AddressEvery = d
		case "TAILSCALE_IMAGE": // the same as STACKR_TAILSCALE_IMAGE: overrides the connector list
			cfg.TailscaleImage = v
		case "CATALOG_URL": // the built-in connector list's address
			cfg.CatalogURL = v
		case "TAILSCALE_API": // the Tailscale API the panel's own split DNS calls use
			cfg.TailscaleAPI = v
		case "ACME_CA":
			cfg.ACMECA = v
		case "ACME_CA_ROOT": // a file name in the proxy admin dir, same on every node
			cfg.ACMECARoot = path.Join(installspec.ProxyAdminDir, v)
		case "GITHUB_AVATARS":
			cfg.GitHubAvatars = v
		case "EXTRA_CA_DIR": // a dir of PEM roots inside the panel container, read once by Go at first TLS use
			if err := os.Setenv("SSL_CERT_DIR", "/etc/ssl/certs:"+v); err != nil {
				log.Warn("dev.env: EXTRA_CA_DIR not applied", "err", err)
				continue
			}
		default:
			log.Warn("dev.env: unknown key ignored", "key", k)
			continue
		}
		active = append(active, k)
	}
	if len(active) > 0 {
		log.Info("dev.env active", "keys", strings.Join(active, ","))
	}
}
