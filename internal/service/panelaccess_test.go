package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"
)

func TestPanelAccessNeedsAPassingPrivateHTTPSCheck(t *testing.T) {
	w := newTSWorld(t)
	w.connect(t)
	ctx := t.Context()
	const host = "panel.example.com"
	must(t, w.orch.store.Settings.Set(ctx, "panel_domain", host))
	if err := w.orch.SetSetting(ctx, "panel_tailscale", "true"); err == nil {
		t.Fatal("a saved account alone passed the private preflight")
	}
	probe, id, err := w.orch.panelListenerProbe(ctx)
	must(t, err)
	if probe == nil || id != w.in.ID {
		t.Fatalf("missing scoped probe: %+v, %s", probe, id)
	}
	get := w.call("GET", "/v1/addresses", "")
	var inv ConnectorInventory
	if get.Code != http.StatusOK || json.Unmarshal(get.Body.Bytes(), &inv) != nil || inv.Panel != nil || inv.PanelPreflight == nil || *inv.PanelPreflight != *probe {
		t.Fatalf("public mode inventory = %d %s", get.Code, get.Body)
	}
	report := func(p ConnectorPanelProbe) {
		t.Helper()
		body, err := json.Marshal(tsStatusBody{Phase: "joined", TailnetIP: "100.64.0.7", ListenerOK: true, DeviceID: "device-1", PanelPreflight: p})
		must(t, err)
		w.status(t, string(body))
	}
	wrong := *probe
	wrong.Listener = "127.0.0.1:4443"
	report(wrong)
	if err := w.orch.SetSetting(ctx, "panel_tailscale", "true"); err == nil {
		t.Fatal("a probe of a different listener passed")
	}
	report(*probe)
	st, _ := w.orch.tsRuntimeOf(w.in.ID)
	st.At = time.Now().Add(-3 * time.Minute)
	w.orch.ts.set(w.in.ID, st)
	if err := w.orch.SetSetting(ctx, "panel_tailscale", "true"); err == nil {
		t.Fatal("an expired probe passed")
	}
	report(*probe)
	must(t, w.orch.SetSetting(ctx, "panel_tailscale", "true"))
	on, err := w.orch.panelTailnetOnly(ctx)
	must(t, err)
	if !on {
		t.Fatal("the verified mode was not saved")
	}
	if err := w.orch.SetSetting(ctx, "panel_tailscale", ""); err == nil {
		t.Fatal("an empty value exposed the panel")
	}
}

func TestPublicPanelTLSRequiresPublicAddressesAndVerifiedPeers(t *testing.T) {
	ctx := t.Context()
	for _, c := range []struct {
		name      string
		addresses []string
		badPeer   string
		dials     []string
		ok        bool
	}{
		{"tailnet address", []string{"100.64.0.7"}, "", nil, false},
		{"private address", []string{"10.1.2.3"}, "", nil, false},
		{"no answer", nil, "", nil, false},
		{"cert refused", []string{"203.0.113.2"}, "203.0.113.2:443", []string{"203.0.113.2:443"}, false},
		{"both families", []string{"203.0.113.2", "2001:db8::2"}, "", []string{"[2001:db8::2]:443", "203.0.113.2:443"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var dials []string
			err := checkPublicPanelTLS(ctx, "panel.example.com", func(context.Context, string) ([]string, error) {
				return c.addresses, nil
			}, func(_ context.Context, host, address string) error {
				if host != "panel.example.com" {
					t.Fatalf("TLS name = %s", host)
				}
				dials = append(dials, address)
				if address == c.badPeer {
					return errors.New("certificate verification failed")
				}
				return nil
			})
			if (err == nil) != c.ok || !slices.Equal(dials, c.dials) {
				t.Fatalf("preflight = %v, dials %v", err, dials)
			}
		})
	}
}

func TestPanelConsoleRecoveryRequiresExactHostAndAudits(t *testing.T) {
	w := newTSWorld(t)
	ctx := t.Context()
	const host = "panel.example.com"
	must(t, w.orch.store.Settings.Set(ctx, "panel_domain", host))
	must(t, w.orch.store.Settings.Set(ctx, "panel_tailscale", "true"))
	must(t, w.orch.store.Settings.Delete(ctx, tsBindingKey))
	const ledger = "recovery-keeps-the-private-dns-ledger"
	must(t, w.orch.store.Settings.Set(ctx, panelSplitKey, ledger))
	if err := RecoverPublicPanel(ctx, w.orch.cfg, "wrong.example.com"); err == nil {
		t.Fatal("incorrect host confirmed recovery")
	}
	on, err := w.orch.panelTailnetOnly(ctx)
	must(t, err)
	if !on {
		t.Fatal("failed confirmation changed the access mode")
	}
	must(t, RecoverPublicPanel(ctx, w.orch.cfg, host))
	on, err = w.orch.panelTailnetOnly(ctx)
	must(t, err)
	if on {
		t.Fatal("correct confirmation did not make the panel public")
	}
	if err := RecoverPublicPanel(ctx, w.orch.cfg, host); err == nil {
		t.Fatal("recovery ran again for a public panel")
	}
	left, _, err := w.orch.store.Settings.Get(ctx, panelSplitKey)
	must(t, err)
	if left != ledger {
		t.Fatalf("recovery changed the DNS ledger to %q", left)
	}
	events, err := w.orch.SecurityLog(ctx, SecurityFilter{Action: panelRecoveryAction, TargetID: host})
	must(t, err)
	if len(events) != 1 {
		t.Fatalf("expected one recovery audit event, got %d", len(events))
	}
}

func TestPanelConsoleRecoveryMatchesEffectivePanelHostname(t *testing.T) {
	const installed = "panel.stackr.test"
	const override = "override.stackr.test"
	const base = "tunnel.stackr.test"
	for _, tc := range []struct {
		name, boot, row, confirm string
		set, wantPublic          bool
	}{
		{name: "installer default", boot: installed, confirm: installed, wantPublic: true},
		{name: "stored hostname", boot: installed, row: override, set: true, confirm: override, wantPublic: true},
		{name: "stored hostname overrides installer", boot: installed, row: override, set: true, confirm: installed},
		{name: "explicit empty row overrides installer", boot: installed, set: true, confirm: installed},
		{name: "base URL alone gives no hostname", confirm: base},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newTSWorld(t)
			ctx := t.Context()
			cfg := w.orch.cfg
			cfg.PanelDomain = tc.boot
			cfg.BaseURL = "https://" + base
			if tc.set {
				must(t, w.orch.store.Settings.Set(ctx, "panel_domain", tc.row))
			} else {
				must(t, w.orch.store.Settings.Delete(ctx, "panel_domain"))
			}
			must(t, w.orch.store.Settings.Set(ctx, "panel_tailscale", "true"))
			err := RecoverPublicPanel(ctx, cfg, tc.confirm)
			if (err == nil) != tc.wantPublic {
				t.Fatalf("recover = %v, want public = %t", err, tc.wantPublic)
			}
			private, err := w.orch.panelTailnetOnly(ctx)
			must(t, err)
			if private == tc.wantPublic {
				t.Fatalf("private mode = %t, want %t", private, !tc.wantPublic)
			}
			events, err := w.orch.SecurityLog(ctx, SecurityFilter{Action: panelRecoveryAction})
			must(t, err)
			if tc.wantPublic {
				if len(events) != 1 || events[0].TargetID != tc.confirm {
					t.Fatalf("recovery audit does not identify %q: %+v", tc.confirm, events)
				}
			} else if len(events) != 0 {
				t.Fatalf("failed confirmation wrote a recovery audit: %+v", events)
			}
		})
	}
}
