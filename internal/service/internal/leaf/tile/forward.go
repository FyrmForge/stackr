package tile

import (
	"context"
	"errors"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
)

// ErrNotRunning: the container is not running.
var ErrNotRunning = errors.New("not running")

// Dial is where a container can be reached: its full id, the node it really
// runs on ("" = the caller's ctx names none) and its address there ("" = it
// is not on the network asked for).
type Dial struct{ ID, Node, IP string }

// Dial resolves id (an id or name) for a connection, the guard as Exec: a
// system container or another tile's is refused. IP is the container's
// address on network, or 127.0.0.1 for a host-network one.
func (l *Leaf) Dial(ctx context.Context, tileID, id, network string) (Dial, error) {
	ctx, err := l.atTile(ctx, tileID, id) // a failed-over primary is not on its env's node
	if err != nil {
		return Dial{}, err
	}
	c, err := l.guarded(ctx, tileID, id, "tunnelled into")
	if err != nil {
		return Dial{}, err
	}
	d, err := l.docker.Inspect(ctx, c.ID) // the id the guard let through, not the name the caller gave: one container for ID and IP
	if err != nil {
		return Dial{}, err
	}
	if !d.Running {
		return Dial{}, ErrNotRunning
	}
	node, _ := docker.NodeFrom(ctx)
	out := Dial{ID: c.ID, Node: node, IP: d.Networks[network]}
	if d.HostNetwork { // the panel shares the host's netns
		out.IP = "127.0.0.1"
	}
	return out, nil
}
