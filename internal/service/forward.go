package service

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"strconv"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/s3"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/workerclient"
)

// DialTile opens a TCP connection to a port inside one replica ("" = a
// running one), and returns it with the port used: port, else the tile's
// declared one, else an operated engine's own. See dialReplica for how it
// gets there.
func (o *Orchestrator) DialTile(ctx context.Context, tileID, container string, port int) (net.Conn, int, error) {
	t, err := o.tiles.Get(ctx, tileID)
	if err != nil {
		return nil, 0, err
	}
	if port < 0 || port > 65535 {
		return nil, 0, errs.Invalidf("port", "invalid port")
	}
	if port == 0 {
		port = t.ContainerPort
	}
	if port == 0 && t.Kind == tile.Operated {
		if m, err := o.operated.GetByTile(ctx, t.ID); err == nil {
			if e, err := operated.EngineOf(m); err == nil {
				port = e.Definition().Port
			}
		}
	}
	if port == 0 {
		return nil, 0, errs.Invalidf("port", "tile declares no port; pass --port")
	}
	conn, err := o.dialReplica(ctx, t, container, port)
	if err != nil {
		return nil, 0, err
	}
	return conn, port, nil
}

// dialReplica opens a TCP connection to a port of a replica of t ("" = a
// running one). A tile on the controller is dialled directly: the panel
// shares the host's network, which reaches every env bridge. A tile on a
// worker goes through that worker's agent, which dials it on its own host;
// no address leaves the panel. A redeploy changes the replica, so every
// call looks it up again. ctx bounds only the setup.
func (o *Orchestrator) dialReplica(ctx context.Context, t store.Tile, container string, port int) (net.Conn, error) {
	env, err := o.envs.Get(ctx, t.EnvironmentID)
	if err != nil {
		return nil, err
	}
	if ctx, err = o.withEnvNode(ctx, env); err != nil {
		return nil, err
	}
	id, err := o.replica(ctx, t.ID, container)
	if errors.Is(err, errNoContainer) {
		return nil, errs.Conflictf("%s is not running", t.Slug)
	}
	if err != nil {
		return nil, err
	}
	d, err := o.tiles.Dial(ctx, t.ID, id, env.Network)
	// No container named and the replica is gone between the lookup and the
	// check: it was just replaced. A named one stays not found.
	if errors.Is(err, tile.ErrNotRunning) || (container == "" && errors.Is(err, errs.ErrNotFound)) {
		return nil, errs.Conflictf("%s is not running", t.Slug)
	}
	if err != nil {
		return nil, err
	}
	if d.Node == "" || o.cluster == nil || !o.isWorker(d.Node) {
		if d.IP == "" { // security guard: JoinHostPort("", port) dials the panel's own loopback
			return nil, errs.Conflictf("%s is not running", t.Slug)
		}
		conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort(d.IP, strconv.Itoa(port)))
		if err != nil {
			return nil, o.cannotReach(ctx, t, port, err)
		}
		// The address may have been given to another container since the
		// lookup: keep the conn only if it is still this container's.
		if again, err := o.tiles.Dial(ctx, t.ID, d.ID, env.Network); err != nil || again.ID != d.ID || again.IP != d.IP {
			_ = conn.Close()
			return nil, errs.Conflictf("%s is not running", t.Slug)
		}
		return conn, nil
	}
	cl, err := o.nodeExtras(d.Node)
	if err != nil {
		return nil, err
	}
	// The worker inspects, dials (5s) and inspects again: more than the 10s a
	// dead node needs to answer, which the tls dial keeps.
	sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	conn, err := cl.DialContainer(sctx, d.ID, port)
	if err == nil {
		return conn, nil
	}
	return nil, o.tunnelErr(ctx, t, d.Node, port, err)
}

// tunnelErr is the refusal for a DialContainer failure, one plain sentence
// each; the cause stays in the log. A failure that repeating cannot fix says
// RetryableError false (S3 retries the rest).
func (o *Orchestrator) tunnelErr(ctx context.Context, t store.Tile, node string, port int, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	slog.Debug("tunnel failed", "node", node, "tile", t.Slug, "port", port, "err", err)
	switch {
	case errors.Is(err, workerclient.ErrAgentTooOld):
		return &NodeOldError{Name: o.nodeDown(ctx, node).Name}
	case errors.Is(err, workerclient.ErrTunnelRefused):
		return final{errs.Conflictf("the node refused the connection to %s", t.Slug)}
	case errors.Is(err, workerclient.ErrContainerNotRunning):
		return errs.Conflictf("%s is not running", t.Slug)
	case errors.Is(err, workerclient.ErrAgentFailed):
		return errs.Conflictf("the node could not open the connection to %s, try again", t.Slug)
	case errors.Is(err, workerclient.ErrNodeUnreachable), errors.Is(err, context.DeadlineExceeded):
		return o.nodeDown(ctx, node) // our own setup limit ran out: the node did not answer
	}
	return o.cannotReach(ctx, t, port, err)
}

// final marks a refusal that waiting does not fix: S3 does not retry it.
type final struct{ error }

func (e final) Unwrap() error      { return e.error }
func (final) RetryableError() bool { return false }

// cannotReach is the refusal for a port that was not dialled; the cause stays in the log.
func (o *Orchestrator) cannotReach(ctx context.Context, t store.Tile, port int, cause error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	slog.Debug("dial failed", "tile", t.Slug, "port", port, "err", cause)
	return errs.Conflictf("cannot reach %s:%d", t.Slug, port)
}

// s3Admin is the flow's S3 client: the row's own endpoint is dialled plainly;
// without one, the instance tile t is reached by dialReplica, every new
// connection looking its replica up again (one client per Admin, so a long
// restore reuses its tunnel).
func (o *Orchestrator) s3Admin(t store.Tile, endpoint, access, secret string) operated.S3Admin {
	b := s3.Bucket{Endpoint: endpoint, AccessKey: access, SecretKey: secret}
	if endpoint == "" {
		port := operated.Engines["s3"].Definition().Port
		b.Endpoint = "http://" + net.JoinHostPort(t.Slug, strconv.Itoa(port))
		b.HTTP = s3.NewDialClient(func(ctx context.Context) (net.Conn, error) {
			c, err := o.dialReplica(ctx, t, "", port)
			// Any dial is worth repeating (a restart, a node coming back),
			// except what a retry cannot change.
			if _, bad := errs.IsInvalid(err); bad || errors.Is(err, errs.ErrNotFound) || errors.Is(err, errs.ErrRefused) {
				err = final{err}
			}
			return c, err
		})
	}
	return s3.Admin(b)
}
