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
// problem on the tile. A port a container binds that the row does not list
// (a change parked for approval still runs the old one) follows the row's
// policy like a listed port; when the row lists no port at all (all removed,
// the list cleared with them) it is closed until the container is gone. A tile
// with no listed port is only read when the node list shows it publishing or
// holding a container that is not running (restart backoff, exited: Docker
// brings it back on its old binding). Any read that fails is an error: a partial
// set would drop restrictions, so the caller keeps the rules in place.
func (o *Orchestrator) portRules(ctx context.Context, n store.Node, rows []docker.Container) ([]vip.PortRule, error) {
	ctx = docker.WithNode(ctx, n.ID)
	if rows == nil { // the rebuild passes its own list: no second one
		var err error
		if rows, err = o.docker.List(ctx, nil); err != nil {
			return nil, fmt.Errorf("port rules: list containers: %w", err)
		}
	}
	published := map[string]bool{} // tiles with a running container publishing a host port
	stopped := map[string]bool{}   // tiles with a container that is not running (restart backoff keeps its old binding)
	for _, c := range rows {
		if c.Published {
			published[c.Labels[tile.LabelTile]] = true
		}
		if c.State != "running" {
			stopped[c.Labels[tile.LabelTile]] = true
		}
	}
	envs, err := o.store.Environments.ListByNode(ctx, n.ID)
	if err != nil {
		return nil, fmt.Errorf("port rules: list envs: %w", err)
	}
	var out []vip.PortRule
	type strayRule struct {
		i    int
		tile string
	} // out[i] is a stray port of tile
	var strays []strayRule
	owner := map[boundPort]string{} // listed host port -> the tile that lists it
	for _, e := range envs {
		ts, err := o.store.Tiles.ListByEnv(ctx, e.ID)
		if err != nil {
			return nil, fmt.Errorf("port rules: list tiles: %w", err)
		}
		var snap *params.Snapshot // read once per env, when a list needs it
		for _, t := range ts {
			if len(tile.Lines(t.PublishedPorts)) == 0 && !published[t.ID] && !stopped[t.ID] {
				continue // nothing listed, nothing published or stopped: no Inspect
			}
			listed, stray, err := o.boundPorts(ctx, t)
			if err != nil {
				return nil, fmt.Errorf("port rules: %s: %w", t.Slug, err)
			}
			for _, k := range listed {
				owner[k] = t.ID
			}
			if len(listed) == 0 {
				// every port was removed (and the list with it): what a
				// container still binds is closed until it is gone
				for _, k := range stray {
					strays = append(strays, strayRule{len(out), t.ID})
					out = append(out, vip.PortRule{Proto: k.proto, Port: k.port, Closed: true})
				}
				continue
			}
			nl := len(listed)
			listed = append(listed, stray...) // a parked port change still runs the old port: same policy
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
			for j, k := range listed {
				if j >= nl {
					strays = append(strays, strayRule{len(out), t.ID})
				}
				out = append(out, vip.PortRule{Proto: k.proto, Port: k.port, Sources: sources, Closed: closed})
			}
		}
	}
	// A stopped container's old port may now belong to another tile: that
	// tile's policy owns it, the stale rule must not drop its traffic.
	drop := map[int]bool{}
	for _, sr := range strays {
		r := out[sr.i]
		if o, ok := owner[boundPort{r.Proto, r.Port}]; ok && o != sr.tile {
			drop[sr.i] = true
		}
	}
	if len(drop) > 0 {
		kept := out[:0:0]
		for i, r := range out {
			if !drop[i] {
				kept = append(kept, r)
			}
		}
		out = kept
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

// boundPorts are the tile's published host ports: the row's (listed), and
// the ones its containers on this node are bound to that the row no longer
// lists (stray), running or not: a stopped one may still expose its older port
// when it starts. A container that cannot be read is an error.
func (o *Orchestrator) boundPorts(ctx context.Context, t store.Tile) (listed, stray []boundPort, err error) {
	for _, l := range tile.Lines(t.PublishedPorts) {
		if h, _, proto, err := tile.ParsePort(l); err == nil {
			if p := (boundPort{proto, h}); !slices.Contains(listed, p) {
				listed = append(listed, p)
			}
		}
	}
	add := func(p boundPort) {
		if !slices.Contains(listed, p) && !slices.Contains(stray, p) {
			stray = append(stray, p)
		}
	}
	cs, err := o.docker.List(ctx, map[string]string{tile.LabelTile: t.ID})
	if err != nil {
		return nil, nil, err
	}
	for _, c := range cs {
		d, err := o.docker.Inspect(ctx, c.ID)
		if noContainer(err) {
			continue // gone since the list
		}
		if err != nil {
			return nil, nil, err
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
	cmp := func(a, b boundPort) int {
		if a.port != b.port {
			return a.port - b.port
		}
		return strings.Compare(a.proto, b.proto)
	}
	slices.SortFunc(listed, cmp)
	slices.SortFunc(stray, cmp)
	return listed, stray, nil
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
