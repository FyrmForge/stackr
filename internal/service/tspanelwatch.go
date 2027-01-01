package service

import (
	"context"
	"time"
)

const (
	tsSilence     = 3*time.Minute + 20*time.Second
	tsFollowRetry = 2 * time.Minute
)

// tsBusyNow is whether a server-held job runs for install id: an update (with
// the join hold after it), a join or rejoin, or the move of the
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
	return u.Running || (u.Again && time.Since(u.Ended) < tsRejoinMax) || t.join[id].Running || t.mv[id].Running || t.joinHeldLocked(id)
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
	if !o.tsUpdating(ctx, b.InstallID) && o.tsSilent(b.InstallID, time.Now()) {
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
