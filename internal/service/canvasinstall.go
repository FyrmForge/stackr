package service

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/graph"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/canvas"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// startingFor is how long after its install a container that is not up yet
// still reads as starting rather than stopped.
const startingFor = 90 * time.Second

// canvasInstalls is the installed connectors' cards: an org canvas gets the
// org's installs, home the server level ones the viewer may see. An admin
// sees every one and may open it; someone else sees one only when a
// connection of its kind is shared with one of their orgs, and cannot open
// it. Rows only; the container is read only when status asks.
func (o *Orchestrator) canvasInstalls(ctx context.Context, s canvas.Scope, status bool) []graph.Install {
	var rows []store.ConnectorInstall
	var err error
	open := true
	switch s.Kind {
	case canvas.Org:
		rows, err = o.extconn.ListByOrg(ctx, s.ID)
	case canvas.Home:
		if rows, err = o.extconn.ListServer(ctx); err != nil {
			return nil
		}
		if rows, open, err = o.visibleServerInstalls(ctx, s.ID, rows); err != nil {
			return nil
		}
	default:
		return nil
	}
	if err != nil {
		return nil
	}
	out := make([]graph.Install, 0, len(rows))
	for _, in := range rows {
		i := graph.Install{ID: in.ID, Label: in.Label, Detail: o.installLine(ctx, in, open), Open: open}
		if status {
			i.Status = o.installWord(ctx, in)
		}
		out = append(out, i)
	}
	slices.SortFunc(out, func(a, b graph.Install) int {
		if c := strings.Compare(a.Label, b.Label); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// visibleServerInstalls is the server level installs userID sees on home,
// and whether they may open them (an admin only). A member sees an install
// while a connection of its kind is shared with one of their orgs or manages
// a domain one of their orgs may use.
func (o *Orchestrator) visibleServerInstalls(ctx context.Context, userID string, rows []store.ConnectorInstall) ([]store.ConnectorInstall, bool, error) {
	u, err := o.users.Get(ctx, userID)
	if err != nil {
		return nil, false, err
	}
	if u.Admin() {
		return rows, true, nil
	}
	ogs, err := o.orgs.ListForUser(ctx, userID)
	if err != nil {
		return nil, false, err
	}
	shared := map[string]bool{}
	for _, og := range ogs {
		cs, err := o.store.Connectors.ListSharedWith(ctx, og.ID)
		if err != nil {
			return nil, false, err
		}
		for _, c := range cs {
			shared[c.Kind] = true
		}
		// A DNS connection is never shared with an org that way: the domains
		// it manages say who may use them, so an org that may use one sees
		// the card of the connector behind it.
		ds, err := o.dns.Usable(ctx, og.ID)
		if err != nil {
			return nil, false, err
		}
		for _, d := range ds {
			if c, err := o.store.Connectors.Get(ctx, d.ConnectorID); err == nil {
				shared[c.Kind] = true
			}
		}
	}
	return slices.DeleteFunc(slices.Clone(rows), func(in store.ConnectorInstall) bool {
		return !shared[connectorKindPrefix+in.ID]
	}), false, nil
}

// installLine is "<version> · <node name>"; a part that cannot be read is
// left out. The node is only for a viewer who may open the card: a server
// level install's node is not for an org's members to see.
func (o *Orchestrator) installLine(ctx context.Context, in store.ConnectorInstall, showNode bool) string {
	var parts []string
	if m, err := o.parseStored(in); err == nil && m.Version != "" {
		parts = append(parts, m.Version)
	}
	if n, err := o.store.Nodes.Get(ctx, in.NodeID); err == nil && showNode {
		parts = append(parts, n.Name)
	}
	return strings.Join(parts, " · ")
}

// installWord is the card's word of a row: see wordOf.
func (o *Orchestrator) installWord(ctx context.Context, in store.ConnectorInstall) string {
	if run, err := o.connectorLifecycle.Active(ctx, in.ID); err == nil {
		return lifecycleWord(run.Stage, run.Status)
	}
	n := 0
	if rows, err := o.store.Settings.ListPrefix(ctx, "problem.xconn."+in.ID+"."); err == nil {
		n = len(rows)
	}
	up, _, _, _ := o.installState(ctx, in)
	return wordOf(n, up, in.CreatedAt)
}

// wordOf is warning while any problem is open, else running, else starting
// for a young install, else stopped.
func wordOf(problems int, running bool, created time.Time) string {
	switch {
	case problems > 0:
		return "warning"
	case running:
		return "running"
	case time.Since(created) < startingFor:
		return "starting"
	}
	return "stopped"
}

// Word describes the install's runtime or active lifecycle operation.
func (v ConnectorInstallView) Word() string {
	if v.Lifecycle != nil {
		return lifecycleWord(v.Lifecycle.Stage, v.Lifecycle.Status)
	}
	return wordOf(len(v.Problems), v.Running, v.CreatedAt)
}

func lifecycleWord(stage, status string) string {
	if status == connectorlifecycle.Attention {
		return "warning"
	}
	switch stage {
	case connectorlifecycle.Install:
		return "installing"
	case connectorlifecycle.Upgrade:
		return "updating"
	case connectorlifecycle.Remove:
		return "removing"
	}
	return "starting"
}
