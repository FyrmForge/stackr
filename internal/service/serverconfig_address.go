package service

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/serverconfig"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// serverconfig_address.go is the server file's connectors[].through_node:
// reading it off a connector and setting it through UpdateConnector.

// nodeNames is every node's name by id.
func (o *Orchestrator) nodeNames(ctx context.Context) (map[string]string, error) {
	ns, err := o.store.Nodes.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(ns))
	for _, n := range ns {
		out[n.ID] = n.Name
	}
	return out, nil
}

// dnsConnectorsLive is the server's DNS connectors with their through_node
// (the file's connectors list only knows git ones).
func (o *Orchestrator) dnsConnectorsLive(ctx context.Context) ([]serverconfig.ConnectorLive, error) {
	cs, err := o.conns.ListOf(ctx, nil, CapDNS, false)
	if err != nil {
		return nil, err
	}
	names, err := o.nodeNames(ctx)
	if err != nil {
		return nil, err
	}
	var out []serverconfig.ConnectorLive
	for _, c := range cs {
		full, err := o.conns.Server(ctx, c.ID)
		if err != nil {
			return nil, err
		}
		cl := serverconfig.ConnectorLive{Connector: full}
		cl.CanThrough, cl.ThroughOff, cl.Through = o.connectorThroughNow(full, names)
		out = append(out, cl)
	}
	return out, nil
}

// connectorThroughNow says whether connector c's kind has the through_node
// setting, whether it is shown now (a kind may gate it on another field,
// Namecheap on "Can change"; a hidden value is dropped on save) and which
// node, by name, the connector's calls leave through ("" = this server).
func (o *Orchestrator) connectorThroughNow(c store.Connector, names map[string]string) (can, off bool, through string) {
	k, conn, err := o.open(c)
	if err != nil || c.Pending {
		return false, false, ""
	}
	i := slices.IndexFunc(credFields(k), func(f connectors.Field) bool { return f.Name == throughField })
	v, ok := connectors.ValuerOf(conn)
	if i < 0 || !ok {
		return false, false, ""
	}
	vals := v.Values()
	if !credFields(k)[i].When.On(vals) {
		return false, true, ""
	}
	return true, false, names[vals[throughField]] // none, or a node that is gone: this server
}

// through sets each connector's through_node the file declares. The save is
// the connector's own update with every stored value kept, a secret too.
func (w *serverWalk) through() error {
	for _, c := range w.pick("connector-through") {
		w.say(c)
		i := slices.IndexFunc(w.live.DNSConnectors, func(x serverconfig.ConnectorLive) bool { return x.Connector.Name == c.Tile })
		if i < 0 {
			return fmt.Errorf("no DNS connector named %s", c.Tile)
		}
		id := w.live.DNSConnectors[i].Connector.ID
		node := ""
		if c.New != serverconfig.ThisServer {
			nid, err := w.nodeID(c.New)
			if err != nil {
				return err
			}
			node = nid
		}
		cur, err := w.o.conns.Server(w.ctx, id)
		if err != nil {
			return err
		}
		_, conn, err := w.o.open(cur)
		if err != nil {
			return err
		}
		v, ok := connectors.ValuerOf(conn)
		if !ok {
			return fmt.Errorf("connector %s has no settings to update", c.Tile)
		}
		vals := maps.Clone(v.Values())
		vals[throughField] = node
		if _, err := w.o.UpdateConnector(w.ctx, nil, id, vals); err != nil {
			return fmt.Errorf("connector %s: %w", c.Tile, err)
		}
	}
	return nil
}
