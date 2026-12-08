package service

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
)

// NetworkUpgrade is what an env's networks need: Networks are the ones still
// on the first address layout, Neighbours the other envs whose tiles share
// one and restart with it.
type NetworkUpgrade struct {
	Needed     bool     `json:"needed"`
	Networks   []string `json:"networks"`
	Neighbours []string `json:"neighbours"`
	Message    string   `json:"message"`
}

type upgradeNet struct {
	name   string
	subnet netip.Prefix
	labels map[string]string
}

type upgradePlan struct {
	nets       []upgradeNet
	tiles      []Tile
	victims    []string
	detach     map[string][]string // network -> containers that are no tile's
	neighbours []string
}

func upgradeMessage(env string, neighbours []string) string {
	s := "Environment " + env + " needs a one-time network upgrade before a tile can run without internet. All its tiles restart once."
	if len(neighbours) > 0 {
		s += " Tiles of " + strings.Join(neighbours, ", ") + " share a network with it and restart too."
	}
	return s
}

// planUpgrade finds the env's networks still on layout 1 (its own, each
// tile's ingress and operated instance networks, and any a replica sits on),
// the containers on them, and the other envs' tiles among those. ctx is on
// the env's node.
func (o *Orchestrator) planUpgrade(ctx context.Context, e Environment) (upgradePlan, error) {
	var p upgradePlan
	ts, err := o.tiles.List(ctx, e.ID)
	if err != nil {
		return p, err
	}
	mine := map[string]bool{}
	cand := []string{e.Network}
	for _, t := range ts {
		mine[t.ID] = true
		cand = append(cand, domain.Ingress(t.ID))
		if inst, err := o.operated.GetByTile(ctx, t.ID); err == nil {
			cand = append(cand, operated.Network(inst.ID))
		} else if !noContainer(err) {
			return p, err
		}
	}
	all, err := o.docker.List(ctx, nil)
	if err != nil {
		return p, err
	}
	for _, c := range all {
		if mine[c.Labels[tile.LabelTile]] {
			for n := range c.Nets {
				cand = append(cand, n)
			}
		}
	}
	managed, err := o.docker.ListNetworks(ctx, map[string]string{docker.LabelManaged: "true"})
	if err != nil {
		return p, err
	}
	l2, err := o.docker.ListNetworks(ctx, map[string]string{docker.LabelLayout: "2"})
	if err != nil {
		return p, err
	}
	slices.Sort(cand)
	for _, n := range slices.Compact(cand) {
		if !slices.Contains(managed, n) || slices.Contains(l2, n) {
			continue
		}
		_, cidr, err := o.docker.MemberAddr(ctx, n, "-")
		if err != nil {
			return p, err
		}
		sub, err := netip.ParsePrefix(cidr)
		if err != nil {
			return p, fmt.Errorf("network %s: %w", n, err)
		}
		labels := map[string]string{"stackr.shared": "true"}
		switch {
		case n == e.Network:
			labels = map[string]string{"stackr.env": e.ID}
		case strings.HasPrefix(n, domain.Ingress("")):
			labels = map[string]string{tile.LabelTile: strings.TrimPrefix(n, domain.Ingress(""))}
		}
		p.nets = append(p.nets, upgradeNet{name: n, subnet: sub, labels: labels})
	}
	if len(p.nets) == 0 {
		return p, nil
	}
	stale := map[string]bool{}
	for _, n := range p.nets {
		stale[n.name] = true
	}
	p.detach = map[string][]string{}
	others := map[string]bool{}
	for _, c := range all {
		id := c.Labels[tile.LabelTile]
		on := ""
		for n := range c.Nets {
			if stale[n] {
				on = n
			}
		}
		switch {
		case mine[id]:
			p.victims = append(p.victims, c.ID)
		case on != "" && id != "":
			p.victims = append(p.victims, c.ID)
			others[id] = true
		case on != "":
			p.detach[on] = append(p.detach[on], c.ID)
		}
	}
	p.tiles = slices.Clone(ts)
	seen := map[string]bool{}
	for id := range others {
		t, err := o.tiles.Get(ctx, id)
		if err != nil {
			if noContainer(err) {
				continue
			}
			return p, err
		}
		p.tiles = append(p.tiles, t)
		ne, err := o.envs.Get(ctx, t.EnvironmentID)
		if err != nil {
			return p, err
		}
		st, err := o.stacks.Get(ctx, ne.StackID)
		if err != nil {
			return p, err
		}
		if path := st.Slug + "/" + ne.Slug; !seen[path] {
			seen[path] = true
			p.neighbours = append(p.neighbours, path)
		}
	}
	slices.Sort(p.neighbours)
	return p, nil
}

// EnvNetwork says whether the env's networks need the one-time upgrade.
func (o *Orchestrator) EnvNetwork(ctx context.Context, envID string) (NetworkUpgrade, error) {
	e, err := o.envs.Get(ctx, envID)
	if err != nil {
		return NetworkUpgrade{}, err
	}
	if ctx, err = o.withEnvNode(ctx, e); err != nil {
		return NetworkUpgrade{}, err
	}
	p, err := o.planUpgrade(ctx, e)
	out := NetworkUpgrade{Needed: len(p.nets) > 0, Networks: []string{}, Neighbours: p.neighbours}
	if out.Neighbours == nil {
		out.Neighbours = []string{}
	}
	for _, n := range p.nets {
		out.Networks = append(out.Networks, n.name)
	}
	if out.Needed {
		out.Message = upgradeMessage(e.Name, p.neighbours)
	}
	return out, err
}

// UpgradeEnvNetworks rebuilds the env's layout 1 networks as layout 2 on the
// same subnets and redeploys what ran on them: the env's tiles and the other
// envs' tiles that share one. Deploy puts the pinned VIPs and member
// addresses back. An env with nothing to upgrade is left alone.
func (o *Orchestrator) UpgradeEnvNetworks(ctx context.Context, envID string) ([]Redeploy, error) {
	e, err := o.envs.Get(ctx, envID)
	if err != nil {
		return nil, err
	}
	if ctx, err = o.withEnvNode(ctx, e); err != nil {
		return nil, err
	}
	p, err := o.planUpgrade(ctx, e)
	if err != nil || len(p.nets) == 0 {
		return []Redeploy{}, err
	}
	if err := o.membersStay(ctx, p); err != nil {
		return nil, err
	}
	var again []Tile
	for _, t := range p.tiles {
		if ok, err := o.reachedByRedeploy(ctx, t); err != nil {
			return nil, err
		} else if ok {
			again = append(again, t)
		}
	}
	// From here on the env is half taken apart: whatever fails, the deploys
	// still go out so nothing stays down, and the first error comes back.
	var first error
	keep := func(err error) {
		if first == nil {
			first = err
		}
	}
	for _, id := range p.victims {
		if err := o.docker.StopRemove(ctx, id); err != nil && !noContainer(err) {
			keep(err)
		}
	}
	for _, n := range p.nets {
		for _, id := range p.detach[n.name] {
			if err := o.docker.Disconnect(ctx, n.name, id); err != nil && !noContainer(err) {
				keep(err)
			}
		}
		if err := o.docker.RemoveNetwork(ctx, n.name); err != nil {
			keep(err)
			continue
		}
		keep(o.docker.EnsureNetwork(ctx, n.name, n.subnet, n.labels))
	}
	keep(o.rejoinProxy(ctx))
	names := make([]string, len(p.nets))
	for i, n := range p.nets {
		names[i] = n.name
	}
	keep(o.noted(ctx, nil, securitylog.EnvNetworkUpgrade, "environment", e.ID, "slug="+e.Slug+" networks="+strings.Join(names, ",")))
	ctx = context.WithValue(ctx, cascadeKey{}, true)
	out := []Redeploy{}
	for _, t := range again {
		j, err := o.Deploy(ctx, t.ID)
		if err != nil {
			keep(err)
			continue
		}
		te, err := o.envs.Get(ctx, t.EnvironmentID)
		if err != nil {
			keep(err)
			continue
		}
		st, err := o.stacks.Get(ctx, t.StackID)
		if err != nil {
			keep(err)
			continue
		}
		out = append(out, Redeploy{Stack: st.Slug, Env: te.Slug, Tile: t.Slug, Job: j.ID})
		noteRedeploy(ctx, out[len(out)-1])
	}
	// standbys on this node are made again by the members tick; run it now
	o.startMembers(ctx)
	o.syncStandbyPoolers(ctx)
	return out, first
}

// membersStay refuses the upgrade while an operated instance of the env has a
// member on another node: that member's network is on its own node, which the
// upgrade does not reach, and it would be made again on a layout 1 network.
func (o *Orchestrator) membersStay(ctx context.Context, p upgradePlan) error {
	here, _ := docker.NodeFrom(ctx)
	for _, t := range p.tiles {
		inst, err := o.operated.GetByTile(ctx, t.ID)
		if noContainer(err) {
			continue
		}
		if err != nil {
			return err
		}
		ms, err := o.members.List(ctx, inst.ID)
		if err != nil {
			return err
		}
		for _, m := range ms {
			if m.NodeID != "" && m.NodeID != here {
				return errs.Conflictf("%s has a member on another node. Remove that standby, upgrade the network, then add it again.", t.Slug)
			}
		}
	}
	return nil
}

// friendlyUpgrade turns the router's ErrNetworkUpgrade into the message a
// pre-check gives, for a tile the pre-check could not see before.
func (o *Orchestrator) friendlyUpgrade(ctx context.Context, envID string, err error) error {
	if !errors.Is(err, ErrNetworkUpgrade) {
		return err
	}
	if cerr := o.checkLayout(ctx, envID); cerr != nil {
		return cerr
	}
	return err
}

// checkLayout stops a deploy of an env with a tile that runs without
// internet while one of its networks is still on layout 1, before anything
// is changed.
func (o *Orchestrator) checkLayout(ctx context.Context, envID string) error {
	ts, err := o.tiles.List(ctx, envID)
	if err != nil {
		return err
	}
	closed := false
	for _, t := range ts {
		if closed, err = o.tileClosed(ctx, t.ID); err != nil || closed {
			break
		}
	}
	if err != nil || !closed {
		return err
	}
	e, err := o.envs.Get(ctx, envID)
	if err != nil {
		return err
	}
	p, err := o.planUpgrade(ctx, e)
	if err != nil || len(p.nets) == 0 {
		return err
	}
	return errs.Conflictf("%s", upgradeMessage(e.Name, p.neighbours))
}

func (o *Orchestrator) checkTileLayout(ctx context.Context, tileID string) error {
	t, err := o.tiles.Get(ctx, tileID)
	if err != nil {
		return nil // gone: the job's own lookup says so
	}
	return o.checkLayout(ctx, t.EnvironmentID)
}

func (o *Orchestrator) tileEnvID(ctx context.Context, tileID string) string {
	t, err := o.tiles.Get(ctx, tileID)
	if err != nil {
		return ""
	}
	return t.EnvironmentID
}
