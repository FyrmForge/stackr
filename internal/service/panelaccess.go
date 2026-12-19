package service

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"slices"
	"time"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/errs"
)

func (o *Orchestrator) panelListenerProbe(ctx context.Context) (*ConnectorPanelProbe, string, error) {
	host, err := o.settings.Get(ctx, "panel_domain")
	if err != nil || !panelProbeHost(host) || o.cfg.TLSOff || o.panelPreflightPath == "" {
		return nil, "", err
	}
	target, active, ok, err := o.privateTargetOf(ctx)
	if err != nil || !ok || !active {
		return nil, "", err
	}
	return &ConnectorPanelProbe{Host: host, Path: o.panelPreflightPath, Listener: target.Addr.String()}, target.Install.ID, nil
}

func panelProbeHost(host string) bool {
	return host != "" && host != "localhost" && net.ParseIP(host) == nil
}

func (o *Orchestrator) privatePanelVerified(ctx context.Context) (bool, error) {
	probe, installID, err := o.panelListenerProbe(ctx)
	if err != nil || probe == nil {
		return false, err
	}
	s, ok := o.tsRuntimeOf(installID)
	ip, _ := netip.ParseAddr(s.TailnetIP)
	return ok && s.Ready() && s.DeviceID != "" && cgnat.Contains(ip) &&
		s.PanelPreflight == *probe && time.Since(s.At) < probedFresh && !o.tsBusyNow(installID), nil
}

func (o *Orchestrator) checkPanelAccess(ctx context.Context, vals map[string]string) error {
	const key = "panel_tailscale"
	if vals[key] != "true" && vals[key] != "false" {
		return errs.Invalidf(key, "Choose Public or Tailnet only.")
	}
	was, err := o.settings.Get(ctx, key)
	if err != nil {
		return err
	}
	private := vals[key] == "true"
	if private == (was == "true") {
		return nil
	}
	host, err := o.settings.Get(ctx, "panel_domain")
	if err != nil {
		return err
	}
	for _, setting := range []string{"panel_domain", "panel_address", "root_domain", "proxy_custom"} {
		next, supplied := vals[setting]
		if !supplied {
			continue
		}
		current, err := o.settings.Get(ctx, setting)
		if err != nil {
			return err
		}
		if current != next {
			return errs.Invalidf(key, "Save the other domain and proxy changes before changing panel access.")
		}
	}
	if private && !o.TailscaleConnected(ctx) {
		return errs.Invalidf(key, "Connect Tailscale first.")
	}
	if !installspec.ValidPanelHostname(host) || o.cfg.TLSOff {
		return errs.Invalidf(key, "Panel access needs a panel hostname with HTTPS enabled.")
	}
	if private {
		ready, err := o.privatePanelVerified(ctx)
		if err != nil {
			return err
		}
		if !ready {
			return errs.Invalidf(key, "The tailnet device and private HTTPS listener have not passed the panel check yet.")
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := checkPublicPanelTLS(ctx, host, resolveHost, verifyPanelTLS); err != nil {
		return errs.Invalidf(key, "The public panel name did not pass its HTTPS check. Check the certificate and make sure the controller resolves the name through public DNS.")
	}
	return nil
}

// Check the published addresses without following a private DNS answer or
// an HTTP redirect. The public listener can complete TLS while it denies
// HTTP access to the tailnet-only panel.
func checkPublicPanelTLS(ctx context.Context, host string, resolve func(context.Context, string) ([]string, error), probe func(context.Context, string, string) error) error {
	addresses, err := resolve(ctx, host)
	if err != nil {
		return err
	}
	if len(addresses) == 0 {
		return errors.New("the public hostname has no address")
	}
	for _, value := range slices.Compact(slices.Sorted(slices.Values(addresses))) {
		ip, err := netip.ParseAddr(value)
		if err != nil || !publicUnicast(ip.Unmap()) {
			return errors.New("the hostname has a non-public address")
		}
		if err := probe(ctx, host, net.JoinHostPort(ip.String(), "443")); err != nil {
			return err
		}
	}
	return nil
}

func verifyPanelTLS(ctx context.Context, host, address string) error {
	dialer := tls.Dialer{Config: &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return err
	}
	_ = conn.Close()
	return nil
}
