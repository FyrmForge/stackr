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
			if e, ok := operated.Engines[m.Engine]; ok {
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
	if errors.Is(err, tile.ErrNotRunning) {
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
		return conn, nil
	}
	cl, err := o.nodeExtras(d.Node)
	if err != nil {
		return nil, err
	}
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := cl.DialContainer(sctx, d.ID, port)
	switch {
	case err == nil:
		return conn, nil
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case errors.Is(err, workerclient.ErrAgentTooOld):
		slog.Debug("tunnel: agent too old", "node", d.Node, "err", err)
		return nil, errs.Conflictf("worker %s is too old for this; upgrade it from the Update tab", o.nodeDown(ctx, d.Node).Name)
	case errors.Is(err, workerclient.ErrContainerNotRunning):
		slog.Debug("tunnel: not running", "tile", t.Slug, "err", err)
		return nil, errs.Conflictf("%s is not running", t.Slug)
	case errors.Is(err, workerclient.ErrNodeUnreachable), errors.Is(err, context.DeadlineExceeded):
		slog.Debug("tunnel: node did not answer", "node", d.Node, "err", err)
		return nil, o.nodeDown(ctx, d.Node)
	}
	return nil, o.cannotReach(ctx, t, port, err)
}

// cannotReach is the refusal for a port that was not dialled; the cause stays in the log.
func (o *Orchestrator) cannotReach(ctx context.Context, t store.Tile, port int, cause error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	slog.Debug("dial failed", "tile", t.Slug, "port", port, "err", cause)
	return retryable{errs.Conflictf("cannot reach %s:%d", t.Slug, port)}
}

// retryable marks a refusal worth another try (S3 retries a port that did
// not answer); it still unwraps to the errs.Conflict.
type retryable struct{ error }

func (e retryable) Unwrap() error        { return e.error }
func (e retryable) RetryableError() bool { return true }

// s3Admin is the flow's S3 client: the row's own endpoint is dialled plainly;
// without one, the instance tile t is reached by dialReplica, every new
// connection looking its replica up again (one client per Admin, so a long
// restore reuses its tunnel).
func (o *Orchestrator) s3Admin(t store.Tile, endpoint, access, secret string) operated.S3Admin {
	b := s3.Bucket{Endpoint: endpoint, AccessKey: access, SecretKey: secret}
	if endpoint == "" {
		port := operated.Engines["s3"].Definition().Port
		b.Endpoint = "http://" + net.JoinHostPort(t.Slug, strconv.Itoa(port))
		b.HTTP = s3.NewDialClient(func(ctx context.Context) (net.Conn, error) { return o.dialReplica(ctx, t, "", port) })
	}
	return s3.Admin(b)
}
