package main

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
)

func TestDevSettings(t *testing.T) {
	t.Setenv("SSL_CERT_DIR", "")
	dir := t.TempDir()
	var cfg service.Config
	devSettings(slog.Default(), dir, &cfg) // no file: untouched
	if cfg.ACMECA != "" || cfg.ACMECARoot != "" || len(cfg.KindOptions) != 0 {
		t.Fatalf("missing file changed config: %+v", cfg)
	}
	if got := os.Getenv("SSL_CERT_DIR"); got != "" {
		t.Fatalf("missing file set SSL_CERT_DIR=%q", got)
	}
	body := "# comment\n\nACME_CA=https://ca/dir\nACME_CA_ROOT=root.pem\nNAMECHEAP_API = http://nc/xml.response\nBOGUS=1\nNAMECHEAP_API=\nGITHUB_URL=https://gh:8443\nGITHUB_CA=/ca/gh.pem\nEXTRA_CA_DIR=/x/ca\nTAILSCALE_IMAGE=reg/ts@sha256:abc\nTAILSCALE_API=http://ts:8082\nCATALOG_URL=https://lists/c.yml\n"
	if err := os.WriteFile(filepath.Join(dir, "dev.env"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	devSettings(slog.Default(), dir, &cfg)
	if cfg.ACMECA != "https://ca/dir" || cfg.ACMECARoot != "/run/stackr-admin/root.pem" || cfg.KindOptions["namecheap"]["api"] != "http://nc/xml.response" ||
		cfg.KindOptions["github"]["url"] != "https://gh:8443" || cfg.KindOptions["github"]["ca"] != "/ca/gh.pem" {
		t.Errorf("got %+v", cfg)
	}
	if cfg.CatalogURL != "https://lists/c.yml" {
		t.Errorf("CatalogURL = %q", cfg.CatalogURL)
	}
	if cfg.TailscaleAPI != "http://ts:8082" {
		t.Errorf("TailscaleAPI = %q", cfg.TailscaleAPI)
	}
	if cfg.TailscaleImage != "reg/ts@sha256:abc" {
		t.Errorf("TailscaleImage = %q", cfg.TailscaleImage)
	}
	if got := os.Getenv("SSL_CERT_DIR"); got != "/etc/ssl/certs:/x/ca" {
		t.Errorf("SSL_CERT_DIR = %q", got)
	}
}

// Developer mode comes from dev.env alone: with no file, the same names in
// the process environment do nothing; with the file, the two keys set it.
func TestDevConnectorKeysOnlyFromDevEnv(t *testing.T) {
	t.Setenv("DEV_CONNECTOR_MANIFEST", "/m.yml")
	t.Setenv("DEV_CONNECTOR_URL", "http://x:8080")
	dir := t.TempDir()
	var cfg service.Config
	devSettings(slog.Default(), dir, &cfg)
	if cfg.DevConnector != (service.DevConnector{}) {
		t.Fatalf("a production config switched developer mode on: %+v", cfg.DevConnector)
	}
	body := "DEV_CONNECTOR_MANIFEST=/m.yml\nDEV_CONNECTOR_URL=http://x:8080\n"
	if err := os.WriteFile(filepath.Join(dir, "dev.env"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	devSettings(slog.Default(), dir, &cfg)
	if cfg.DevConnector != (service.DevConnector{Manifest: "/m.yml", URL: "http://x:8080"}) {
		t.Fatalf("got %+v", cfg.DevConnector)
	}
}

func TestDevAddressKeys(t *testing.T) {
	dir := t.TempDir()
	var cfg service.Config
	devSettings(slog.Default(), dir, &cfg)
	if cfg.AddressEvery != 0 || cfg.AddressLookup != [2]string{} {
		t.Fatalf("missing file changed config: %+v", cfg)
	}
	write := func(body string) {
		if err := os.WriteFile(filepath.Join(dir, "dev.env"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("ADDRESS_LOOKUP=http://a/trace\nADDRESS_EVERY=soon\n")
	devSettings(slog.Default(), dir, &cfg)
	if cfg.AddressEvery != 0 || cfg.AddressLookup != [2]string{} {
		t.Fatalf("bad values applied: %+v", cfg)
	}
	write("ADDRESS_LOOKUP=http://a/trace http://a/ip\nADDRESS_EVERY=20s\n")
	devSettings(slog.Default(), dir, &cfg)
	if cfg.AddressEvery != 20*time.Second || cfg.AddressLookup != [2]string{"http://a/trace", "http://a/ip"} {
		t.Errorf("got %+v", cfg)
	}
}
