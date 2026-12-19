package service

import (
	"context"
	"slices"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
)

// Proxy states of one ingress node's Caddy config.
const (
	ProxyOK       = "ok"
	ProxyApplying = "applying"
	ProxyBehind   = "behind"
)

// proxyBehindAfter is how long a node may lag before it counts as behind and
// a problem opens.
const proxyBehindAfter = 2 * time.Minute

// NodeProxy is where an ingress node's proxy config stands. Reason is one
// plain line (the log has the raw error).
type NodeProxy struct {
	State  string    `json:"state" enum:"ok,applying,behind"`
	Since  time.Time `json:"since,omitempty"`
	Reason string    `json:"reason,omitempty"`
}

func proxyOf(s domain.NodeState, now time.Time) NodeProxy {
	if s.Applied >= s.Wanted {
		return NodeProxy{State: ProxyOK}
	}
	p := NodeProxy{State: ProxyApplying, Since: s.Since, Reason: "The new proxy config is being sent."}
	if now.Sub(s.Since) >= proxyBehindAfter {
		p.State = ProxyBehind
		p.Reason = "The node has not taken the new proxy config yet."
		if s.Err != nil {
			p.Reason = "The node refused or missed the new proxy config, retrying."
		}
	}
	return p
}

// nodeProxy is the node's proxy state; nil when the node serves no ingress
// (the Syncer has no lane for it).
func (o *Orchestrator) nodeProxy(nodeID string) *NodeProxy {
	for _, s := range o.sync.Nodes() {
		if s.Node == nodeID {
			p := proxyOf(s, time.Now())
			return &p
		}
	}
	return nil
}

func proxyProblemKey(nodeID string) string { return "alert.proxy." + nodeID }

// proxyWatch opens a problem for each node whose proxy config has been
// behind for two minutes and clears it once the node caught up or left.
func (o *Orchestrator) proxyWatch(ctx context.Context, now time.Time) {
	live := map[string]bool{}
	for _, s := range o.sync.Nodes() {
		p := proxyOf(s, now)
		if p.State != ProxyBehind {
			o.clearProblem(ctx, proxyProblemKey(s.Node))
			continue
		}
		live[s.Node] = true
		o.openProblem(ctx, proxyProblemKey(s.Node), SevWarning,
			"Proxy config on "+o.nodeName(ctx, s.Node)+" is behind since "+s.Since.Local().Format("15:04")+".")
	}
	o.sweep(ctx, "proxy.", func(rest string) bool { return live[rest] })
}

// waitProxyLanded waits, up to max, until every node the Syncer hands configs
// to has applied what it was handed when this was called. Best effort: it
// returns early on ctx and never fails, a lane that stays behind is the
// node's problem to report.
func (o *Orchestrator) waitProxyLanded(ctx context.Context, max time.Duration, only ...string) {
	want := map[string]uint64{}
	for _, s := range o.sync.Nodes() {
		if len(only) == 0 || slices.Contains(only, s.Node) {
			want[s.Node] = s.Wanted
		}
	}
	end := time.NewTimer(max)
	defer end.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		behind := false
		for _, s := range o.sync.Nodes() {
			if w, ok := want[s.Node]; ok && s.Applied < w {
				behind = true
			}
		}
		if !behind {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-end.C:
			return
		case <-tick.C:
		}
	}
}
