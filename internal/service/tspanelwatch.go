package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

const (
	tsSilence     = 3*time.Minute + 20*time.Second
	tsFollowRetry = 2 * time.Minute
)

// tsBusyNow is whether a server-held job runs for install id: an update (with
// the join hold after it), a join or rejoin, a removal, or the move of the
// connector to another node.
func (o *Orchestrator) tsBusyNow(id string) bool {
	o.ts.mu.Lock()
	defer o.ts.mu.Unlock()
	return o.tsBusyLocked(id)
}

// tsBusyLocked is tsBusyNow with ts.mu held.
func (o *Orchestrator) tsBusyLocked(id string) bool {
	t := &o.ts
	u := t.upd[id]
	return u.Running || (u.Again && time.Since(u.Ended) < tsRejoinMax) || t.join[id].Running || t.rm[id].Running || t.mv[id].Running || t.joinHeldLocked(id)
}

// tsSilent reports loss of contact. It changes the UI status only.
func (o *Orchestrator) tsSilent(id string, now time.Time) bool {
	t := &o.ts
	t.mu.Lock()
	defer t.mu.Unlock()
	return !o.tsBusyLocked(id) && now.Sub(maxTime(t.born, t.by[id].At, t.contact[id])) >= tsSilence
}

func maxTime(times ...time.Time) time.Time {
	var latest time.Time
	for _, at := range times {
		if at.After(latest) {
			latest = at
		}
	}
	return latest
}

func (o *Orchestrator) TailscalePanelNote(ctx context.Context) string {
	on, err := o.panelTailnetOnly(ctx)
	if err != nil || !on {
		return ""
	}
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil || !bound || b.State != tsActive || b.ConnectorID == "" {
		return "The panel is tailnet-only and its connector is unavailable."
	}
	if o.tsSilent(b.InstallID, time.Now()) {
		return "The panel is tailnet-only and its connector is not answering."
	}
	return ""
}

// TailscalePanelLine is the line under the panel switch on the Admin row: the
// connector status or pending DNS probe. The row and its live
// stream both read it, so a change in either shows at once.
func (o *Orchestrator) TailscalePanelLine(ctx context.Context) (string, error) {
	if n := o.TailscalePanelNote(ctx); n != "" {
		return n, nil
	}
	on, err := o.panelTailnetOnly(ctx)
	if err != nil {
		return "", err
	}
	if !on && o.TailscaleConnected(ctx) {
		ready, err := o.privatePanelVerified(ctx)
		if err != nil {
			return "", err
		}
		if !ready {
			return "Tailnet only is waiting for the private HTTPS check.", nil
		}
		return "Private HTTPS check passed.", nil
	}
	held, err := o.PanelSplitHeldBack(ctx)
	if err != nil || !held {
		return "", err
	}
	return PanelHeldNote, nil
}

// tsLedgerKey is the connector's key of one list (written, pending) of the
// OAuth client's ledger: splitdns/<first 8 bytes of sha256(client) in hex>/<list>.
// The connector keeps one ledger per client, as a client is one tailnet.
func tsLedgerKey(client, list string) string {
	sum := sha256.Sum256([]byte(client))
	return "splitdns/" + hex.EncodeToString(sum[:8]) + "/" + list
}

// tsForceText is the note of a removal without cleanup: the split DNS entries
// that are really left, and the device by name.
func tsForceText(mode, name string, left []string, unknown bool) string {
	if mode != "tailscale" {
		return "Removed without cleanup. Delete node " + name + " in Headscale (headscale nodes delete)."
	}
	if unknown {
		return "Removed without cleanup. Check the split DNS entries in Tailscale by hand, and delete the device " + name + "."
	}
	if len(left) == 0 {
		return "Removed without cleanup. Delete the device " + name + " in Tailscale by hand."
	}
	return "Removed without cleanup. Delete the split DNS entries " + strings.Join(left, ", ") + ", and the device " + name + " in Tailscale, by hand."
}
