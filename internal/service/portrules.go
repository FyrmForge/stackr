package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/allowlist"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/params"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/vip"
)

// allowProblemKey is the problem of a tile whose port source list does not
// resolve: its ports drop every source until it does.
func allowProblemKey(tileID string) string { return "alert.allow." + tileID }

// portRules are the port source rules of the tiles placed on node n: one per
// published host port of a tile with a list. A list that does not resolve, or
// has no IPv4 source, closes the ports (drops every source) and opens a
// problem on the tile. The ports are the row's plus those its running
// containers really bind (a port change parked for approval still runs the
// old one), so both stay limited. Any read that fails is an error: a partial
// set would drop restrictions, so the caller keeps the rules in place.
func (o *Orchestrator) portRules(ctx context.Context, n store.Node) ([]vip.PortRule, error) {
	ctx = docker.WithNode(ctx, n.ID)
	envs, err := o.store.Environments.ListByNode(ctx, n.ID)
	if err != nil {
		return nil, fmt.Errorf("port rules: list envs: %w", err)
	}
	var out []vip.PortRule
	for _, e := range envs {
		ts, err := o.store.Tiles.ListByEnv(ctx, e.ID)
		if err != nil {
			return nil, fmt.Errorf("port rules: list tiles: %w", err)
		}
		var snap *params.Snapshot // read once per env, when a list needs it
		for _, t := range ts {
			if t.HostNetwork || len(tile.Lines(t.PublishedPorts)) == 0 {
				continue
			}
			lines := tile.Lines(t.PublishedAllow)
			if len(lines) == 0 {
				o.clearProblem(ctx, allowProblemKey(t.ID))
				continue
			}
			sources, closed, err := o.portSources(ctx, e, t, lines, &snap)
			if err != nil {
				slog.Warn("vip: port sources closed", "tile", t.Slug, "err", err)
				o.openProblem(ctx, allowProblemKey(t.ID), SevWarning,
					fmt.Sprintf("%s: the port sources do not resolve, so its ports are closed to everyone: %s", t.Name, err))
			} else {
				o.clearProblem(ctx, allowProblemKey(t.ID))
			}
			if err == nil && !closed && sources == nil {
				continue // anyone
			}
			ports, err := o.boundPorts(ctx, t)
			if err != nil {
				return nil, fmt.Errorf("port rules: %s: %w", t.Slug, err)
			}
			for _, k := range ports {
				out = append(out, vip.PortRule{Proto: k.proto, Port: k.port, Sources: sources, Closed: closed})
			}
		}
	}
	return out, nil
}

// portSources reads a tile's list: nil sources and no error = anyone. A list
// that fails to resolve, or has no IPv4 source left, is closed.
func (o *Orchestrator) portSources(ctx context.Context, e store.Environment, t store.Tile, lines []string, snap **params.Snapshot) (src []netip.Prefix, closed bool, err error) {
	anyone, prefixes, refs, err := allowlist.Parse(lines)
	if err != nil {
		return nil, true, err
	}
	if anyone {
		return nil, false, nil
	}
	if len(refs) > 0 {
		if *snap == nil {
			st, err := o.stacks.Get(ctx, e.StackID)
			if err != nil {
				return nil, true, err
			}
			s, err := o.deploy.ParamSnapshot(ctx, e, st, false)
			if err != nil {
				return nil, true, err
			}
			*snap = &s
		}
		rr := params.NewResolver(**snap)
		more, err := allowlist.Resolve(refs, func(r string) (string, error) { return rr.Expand(params.InAllowList, r) })
		if err != nil {
			return nil, true, err
		}
		prefixes = append(prefixes, more...)
	}
	for _, p := range prefixes {
		if p.Addr().Is4() { // server ports bind IPv4 only; IPv6 parts are skipped
			src = append(src, p)
		}
	}
	if len(src) == 0 {
		return nil, true, errors.New("no IPv4 source in the list")
	}
	return src, false, nil
}

type boundPort struct {
	proto string
	port  int
}

// boundPorts are the tile's published host ports: the row's, plus every one
// its containers on this node are bound to, running or not: a stopped one may
// still carry an older port and expose it when it starts. A container that
// cannot be read is an error.
func (o *Orchestrator) boundPorts(ctx context.Context, t store.Tile) ([]boundPort, error) {
	var out []boundPort
	add := func(p boundPort) {
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	for _, l := range tile.Lines(t.PublishedPorts) {
		if h, _, proto, err := tile.ParsePort(l); err == nil {
			add(boundPort{proto, h})
		}
	}
	cs, err := o.docker.List(ctx, map[string]string{tile.LabelTile: t.ID})
	if err != nil {
		return nil, err
	}
	for _, c := range cs {
		d, err := o.docker.Inspect(ctx, c.ID)
		if errors.Is(err, errs.ErrNotFound) {
			continue // gone since the list
		}
		if err != nil {
			return nil, err
		}
		for _, p := range slices.Concat(d.Ports, d.Bound) { // "0.0.0.0:5432 -> 5432/tcp"
			bind, cont, ok := strings.Cut(p, " -> ")
			if !ok {
				continue
			}
			i := strings.LastIndexByte(bind, ':')
			h, herr := strconv.Atoi(bind[i+1:])
			_, proto, _ := strings.Cut(cont, "/")
			if herr == nil && i >= 0 && (proto == "tcp" || proto == "udp") {
				add(boundPort{proto, h})
			}
		}
	}
	slices.SortFunc(out, func(a, b boundPort) int {
		if a.port != b.port {
			return a.port - b.port
		}
		return strings.Compare(a.proto, b.proto)
	})
	return out, nil
}

// PortSourcesProblem says why the tile's port source list closes its ports
// ("" = it resolves, or the tile has no list): read live, as AllowProblems is
// for a domain, so the drawer never shows a stale answer.
func (o *Orchestrator) PortSourcesProblem(ctx context.Context, tileID string) string {
	t, err := o.store.Tiles.Get(ctx, tileID)
	if err != nil {
		return ""
	}
	lines := tile.Lines(t.PublishedAllow)
	if len(lines) == 0 {
		return ""
	}
	e, err := o.store.Environments.Get(ctx, t.EnvironmentID)
	if err != nil {
		return ""
	}
	var snap *params.Snapshot
	if _, closed, err := o.portSources(ctx, e, t, lines, &snap); err != nil {
		return err.Error()
	} else if closed {
		return "no source is left"
	}
	return ""
}
