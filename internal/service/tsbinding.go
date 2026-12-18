package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/extconn"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// tsbinding.go ties the reserved ingress name "tailscale" to one install and
// one connection of it. The binding is a singleton in the settings table: one
// install per server, one connection per install.

const (
	// tailscaleIngress is the reserved ingress name of the private way in.
	// Only the bound install may offer it.
	tailscaleIngress = "tailscale"
	// tsBindingKey is the settings key of the binding.
	tsBindingKey = "tailscale.binding"
	// tsStateKeyPrefix is the sealed setting of an install's state key.
	tsStateKeyPrefix = "tailscale.state_key/"
	// PrivatePort is the port of the private listener, on the connector's network.
	PrivatePort = 8443

	tsActive   = "active"
	tsRemoving = "removing"
)

// tsBinding is the binding. Written only by service code.
type tsBinding struct {
	InstallID        string `json:"install_id"`
	ConnectorID      string `json:"connector_id"`
	State            string `json:"state"` // tsActive or tsRemoving
	CleanupError     string `json:"cleanup_error"`
	Detached         bool   `json:"detached"` // removing: the proxy no longer serves privately, so the provider cleanup may start
	HeadscaleApplied string `json:"headscale_applied"`
	// Uninstalling: the install is being removed with its connection. If the panel stops after the connection
	// went and before the install did, the beat finishes the install; a new connection ends it.
	Uninstalling bool `json:"uninstalling,omitempty"`
}

// tsBindingOf is the binding, ok false when there is none.
func (o *Orchestrator) tsBindingOf(ctx context.Context) (tsBinding, bool, error) {
	v, ok, err := o.store.Settings.Get(ctx, tsBindingKey)
	if err != nil || !ok || v == "" {
		return tsBinding{}, false, err
	}
	var b tsBinding
	if err := json.Unmarshal([]byte(v), &b); err != nil {
		return tsBinding{}, false, fmt.Errorf("tailscale binding: %w", err)
	}
	return b, true, nil
}

func (o *Orchestrator) saveTSBinding(ctx context.Context, b tsBinding) error {
	raw, err := json.Marshal(b)
	if err != nil {
		return err
	}
	return o.store.Settings.Set(ctx, tsBindingKey, string(raw))
}

// updateRemovingTSBinding applies mut to the binding only while it is still the
// removing connection (install, connector) it was read for, in one transaction.
// A late status report must not write back a stale copy: after a force uninstall
// freed the binding that would bring a dead connection back. false when it is gone.
func (o *Orchestrator) updateRemovingTSBinding(ctx context.Context, installID, connectorID string, mut func(*tsBinding)) (bool, error) {
	done := false
	err := o.store.Tx(ctx, func(tx store.Tx) error {
		v, ok, err := tx.Settings.Get(ctx, tsBindingKey)
		if err != nil || !ok || v == "" {
			return err
		}
		var cur tsBinding
		if err := json.Unmarshal([]byte(v), &cur); err != nil {
			return fmt.Errorf("tailscale binding: %w", err)
		}
		if cur.InstallID != installID || cur.ConnectorID != connectorID || cur.State != tsRemoving {
			return nil
		}
		mut(&cur)
		raw, err := json.Marshal(cur)
		if err != nil {
			return err
		}
		done = true
		return tx.Settings.Set(ctx, tsBindingKey, string(raw))
	})
	return done && err == nil, err
}

// tsUninstallKey holds the id of an install whose uninstall dropped the binding and is not done: the beat
// finishes it, so a crash or a stop that fails after the drop does not leave the install behind.
const tsUninstallKey = "tailscale.uninstalling"

func (o *Orchestrator) tsUninstallMarked(ctx context.Context, id string) bool {
	v, ok, _ := o.store.Settings.Get(ctx, tsUninstallKey)
	return ok && v == id
}

func (o *Orchestrator) warnTS(what string, err error) {
	if err != nil {
		slog.Warn("tailscale: "+what, "err", err)
	}
}

// dropTSBinding deletes the binding and the bound install's sealed state key.
func (o *Orchestrator) dropTSBinding(ctx context.Context) error {
	b, ok, err := o.tsBindingOf(ctx)
	if err != nil || !ok {
		return err
	}
	if err := o.store.Settings.Delete(ctx, tsStateKeyPrefix+b.InstallID); err != nil {
		return err
	}
	if err := o.store.Settings.Delete(ctx, tsBindingKey); err != nil {
		return err
	}
	// every removal path ends here: with no Tailscale left the panel switch cannot stay on
	if err := o.store.Settings.Set(ctx, "panel_tailscale", "false"); err != nil {
		return err
	}
	o.clearProblem(ctx, panelTSAlert)
	o.clearProblem(ctx, warnKey(b.InstallID, "follow_default"))
	o.clearProblem(ctx, warnKey(b.InstallID, "panel_paused"))
	return o.store.Settings.Delete(ctx, tsPauseKey)
}

// declaresTailscale: the manifest offers the tailscale ingress.
func declaresTailscale(m *extmanifest.Manifest) bool {
	return slices.ContainsFunc(m.TileIngress, func(t extmanifest.TileIngress) bool { return t.Name == tailscaleIngress })
}

// bindable: the manifest is the shape that may be bound, a private tailscale
// ingress with the stackr_proxy ask.
func bindable(m *extmanifest.Manifest) bool {
	_, proxy := m.StackrProxy()
	return proxy && slices.ContainsFunc(m.TileIngress, func(t extmanifest.TileIngress) bool { return t.Name == tailscaleIngress && t.Private() })
}

// checkTailscaleInstall is the refusal of an install or an update (self is
// the install updated, "" for a new one) of manifest m at level org: the
// private ask is for the server level; the tailscale name is for the bound
// install alone, and a server has one.
func (o *Orchestrator) checkTailscaleInstall(ctx context.Context, org *string, self string, m *extmanifest.Manifest) error {
	if org != nil {
		if err := m.ServerOnly(); err != nil {
			return errs.Refusedf("%s", err.Error())
		}
	}
	for _, t := range m.TileIngress {
		if t.Private() && t.Name != tailscaleIngress {
			return errs.Refusedf("%s offers a private ingress called %q. Only %q may be private.", m.Label, t.Name, tailscaleIngress)
		}
	}
	if !declaresTailscale(m) {
		return nil
	}
	if org != nil || !bindable(m) {
		return errs.Refusedf("%s offers the %q ingress, which only a server level install that reaches the private listener may offer.", m.Label, tailscaleIngress)
	}
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil {
		return err
	}
	if bound && b.InstallID != self {
		return errs.Conflictf("A Tailscale connector is already installed. A server has one.")
	}
	if !bound && self != "" {
		return errs.Conflictf("%s was not installed as the Tailscale connector. Install it again.", m.Label)
	}
	return nil
}

// bindTailscale writes the binding of a new install whose manifest is the
// Tailscale shape. Called with the server level install lock held.
func (o *Orchestrator) bindTailscale(ctx context.Context, installID string, m *extmanifest.Manifest) error {
	if !declaresTailscale(m) {
		return nil
	}
	if _, err := o.tsStateKey(ctx, installID); err != nil {
		return err
	}
	return o.saveTSBinding(ctx, tsBinding{InstallID: installID, State: tsActive})
}

// tsGuardAdd refuses a second connection of the bound install's kind (one
// connection per install). Call before saving a connection of kind.
func (o *Orchestrator) tsGuardAdd(ctx context.Context, kind string) error {
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil || !bound || kind != connectorKindPrefix+b.InstallID {
		return err
	}
	if b.State != tsActive || b.Uninstalling {
		return errs.Conflictf("Tailscale is being removed.")
	}
	n, err := o.store.Connectors.CountByKind(ctx, kind)
	if err != nil {
		return err
	}
	if n > 0 || b.ConnectorID != "" {
		return errs.Conflictf("Tailscale is already connected. A server has one Tailscale connector.")
	}
	return nil
}

// tsConnectedKind is the kind name of the bound install while its one
// connection exists, "" otherwise: the add dialog does not offer it then.
func (o *Orchestrator) tsConnectedKind(ctx context.Context) string {
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil || !bound || b.ConnectorID == "" {
		return ""
	}
	return connectorKindPrefix + b.InstallID
}

// IsTailscaleConnection says connection id is the bound Tailscale one.
func (o *Orchestrator) IsTailscaleConnection(ctx context.Context, id string) bool {
	b, bound, err := o.tsBindingOf(ctx)
	return err == nil && bound && b.ConnectorID != "" && b.ConnectorID == id
}

// TailscaleConnected says the bound install has its connection: the only
// state in which the tailscale ingress may be picked or turned on. An
// installed but unconnected install is not connected.
func (o *Orchestrator) TailscaleConnected(ctx context.Context) bool {
	return o.tsConnectedKind(ctx) != ""
}

// errTSNotConnected refuses a pick of the tailscale ingress while no
// connection exists.
func errTSNotConnected(field string) error {
	return errs.Invalidf(field, "Tailscale is not connected. Connect it in Admin > Connectors first.")
}

// tsBindAdded records connection id of kind as the bound connection. Call
// after the connection is saved; a kind that is not the bound one is left.
func (o *Orchestrator) tsBindAdded(ctx context.Context, kind, id string) error {
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil || !bound || kind != connectorKindPrefix+b.InstallID {
		return err
	}
	// the install may have been left behind by a default ingress change made while unbound
	if def, err := o.DefaultIngress(ctx); err != nil {
		return err
	} else if in, err := o.extconn.Get(ctx, b.InstallID); err != nil {
		return err
	} else if in.NodeID != def {
		if _, err := o.moveConnector(ctx, nil, nil, b.InstallID, def); err != nil {
			return err
		}
	}
	b.ConnectorID, b.Uninstalling = id, false
	if err := o.saveTSBinding(ctx, b); err != nil {
		return err
	}
	// a reinstalled connector has a new network: the proxy joins it now, not at the next push
	if err := o.attachProxyPrivate(ctx); err != nil {
		slog.Warn("tailscale: proxy attach on connect", "install", b.InstallID, "err", err)
	}
	return nil
}

// privateListenAddr is where the private listener binds for install in: on a
// bridged controller proxy the last usable address of the install's block
// (docker hands out the low ones), on a host networked worker proxy the
// network's gateway. Zero when the install has no block yet.
func privateListenAddr(in store.ConnectorInstall, hostNet bool) netip.AddrPort {
	p, err := netip.ParsePrefix(in.Subnet)
	if err != nil || !p.Addr().Is4() {
		return netip.AddrPort{}
	}
	if hostNet {
		gw, err := extconn.Gateway(in.Subnet)
		if err != nil {
			return netip.AddrPort{}
		}
		return netip.AddrPortFrom(gw, PrivatePort)
	}
	a := p.Masked().Addr().As4()
	host := 32 - p.Bits()
	last := (uint32(a[0])<<24 | uint32(a[1])<<16 | uint32(a[2])<<8 | uint32(a[3])) | (1<<host - 1)
	last-- // broadcast is not usable
	return netip.AddrPortFrom(netip.AddrFrom4([4]byte{byte(last >> 24), byte(last >> 16), byte(last >> 8), byte(last)}), PrivatePort)
}
