package workerclient

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/FyrmForge/stackr/internal/worker"
)

// PublicIP asks the node to run the outside lookup (POST /v1/public-ip) and
// returns the address, "" when its providers disagree or do not answer. A
// 404 (IsNotFound) is an agent too old to have the route.
func (c *Client) PublicIP(ctx context.Context) (string, error) {
	var out worker.PublicIP
	err := c.call(ctx, "POST", worker.PublicIPRoute, "", nil, &out)
	return out.IP, err
}

// DialThrough opens a TCP connection to addr ("host:port") out of the node:
// its own mTLS connection to the agent, then CONNECT. The returned conn is
// the raw stream to addr; the caller does TLS with the target on top, so the
// node sees only ciphertext. ctx cancels and bounds the whole setup. Errors:
// ErrAgentTooOld, ErrTunnelRefused (the node's allow list), else
// ErrNodeUnreachable (the node or the target did not answer).
func (c *Client) DialThrough(ctx context.Context, network, addr string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, fmt.Errorf("workerclient: tunnel network %q", network)
	}
	tc := c.hc.Transport.(*http.Transport).TLSClientConfig
	d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 15 * time.Second}, Config: tc}
	raw, err := d.DialContext(ctx, "tcp", c.addr)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNodeUnreachable, err)
	}
	conn := raw.(*tls.Conn)
	if c.Seen != nil {
		if pc := conn.ConnectionState().PeerCertificates; len(pc) > 0 {
			c.Seen(pc[0])
		}
	}
	// ctx ends the setup: its cancel or deadline breaks the blocked I/O. No
	// conn deadline of its own, so a timeout is always ctx's error.
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	br, err := c.connectOutbound(conn, addr)
	if !stop() || err != nil { // the AfterFunc ran: ctx ended first
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return &bufConn{Conn: conn, r: br}, nil
}

// connectOutbound is connect for a provider host. An agent with only the
// container tunnel refuses any host with 403, so only worker.OutboundHeader
// proves it can make outbound calls.
func (c *Client) connectOutbound(conn net.Conn, addr string) (*bufio.Reader, error) {
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Host: addr}, Host: addr, Header: http.Header{}}
	if err := req.Write(conn); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNodeUnreachable, err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNodeUnreachable, err)
	}
	switch {
	case resp.Header.Get(worker.TunnelHeader) == "", resp.Header.Get(worker.OutboundHeader) == "":
		return nil, ErrAgentTooOld
	case resp.StatusCode == http.StatusOK:
		return br, nil
	case resp.StatusCode == http.StatusForbidden:
		return nil, ErrTunnelRefused
	}
	return nil, fmt.Errorf("%w: the node answered %d", ErrNodeUnreachable, resp.StatusCode)
}

// Tunnel's refusals. An agent without the route would pass the CONNECT to
// the Docker socket, so only the tunnel header proves the route is there.
var (
	// ErrAgentTooOld: the answer lacks worker.TunnelHeader.
	ErrAgentTooOld = errors.New("the node's agent is too old for tunnels")
	// ErrTunnelRefused: the node refused the target (not a tile container).
	ErrTunnelRefused = errors.New("the node refused the tunnel")
	// ErrContainerNotRunning: the node has no such container, or it is not running.
	ErrContainerNotRunning = errors.New("the container is not running on the node")
	// ErrContainerUnreachable: the container runs, but its port was not dialled.
	ErrContainerUnreachable = errors.New("the node could not reach the container")
	// ErrAgentFailed: the node's agent answered, but could not open the connection.
	ErrAgentFailed = errors.New("the node's agent could not open the connection")
	// ErrNodeUnreachable: the node itself did not answer.
	ErrNodeUnreachable = errors.New("the node is unreachable")
)

// DialContainer opens a TCP connection to a port of a tile container on the
// node: its own mTLS connection to the agent, then CONNECT <container>:<port>.
// ctx bounds and cancels only the setup; once the conn is returned it no
// longer touches it. The conn has CloseWrite.
func (c *Client) DialContainer(ctx context.Context, container string, port int) (net.Conn, error) {
	tc := c.hc.Transport.(*http.Transport).TLSClientConfig
	d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 15 * time.Second}, Config: tc}
	raw, err := d.DialContext(ctx, "tcp", c.addr)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNodeUnreachable, err)
	}
	conn := raw.(*tls.Conn)
	// ctx ends the setup: its cancel or deadline breaks the blocked I/O.
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	if c.Seen != nil {
		if pc := conn.ConnectionState().PeerCertificates; len(pc) > 0 {
			c.Seen(pc[0])
		}
	}
	br, err := c.connect(conn, net.JoinHostPort(container, strconv.Itoa(port)))
	if !stop() || err != nil { // the AfterFunc ran: ctx ended first
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return &bufConn{Conn: conn, r: br}, nil
}

func (c *Client) connect(conn net.Conn, addr string) (*bufio.Reader, error) {
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Host: addr}, Host: addr, Header: http.Header{}}
	if err := req.Write(conn); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNodeUnreachable, err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNodeUnreachable, err)
	}
	switch {
	case resp.Header.Get(worker.TunnelHeader) == "":
		return nil, ErrAgentTooOld
	case resp.StatusCode == http.StatusOK:
		return br, nil
	case resp.StatusCode == http.StatusForbidden:
		return nil, ErrTunnelRefused
	case resp.StatusCode == http.StatusNotFound:
		return nil, ErrContainerNotRunning
	case resp.StatusCode == http.StatusBadGateway:
		return nil, ErrContainerUnreachable
	}
	// The tunnel header says a live agent answered: the node is reachable.
	return nil, fmt.Errorf("%w: the node answered %d", ErrAgentFailed, resp.StatusCode)
}

// bufConn reads what the answer's reader already took off the wire first.
type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufConn) Read(p []byte) (int, error) { return b.r.Read(p) }

// closeUserTimeout is how long the kernel keeps a closed conn's unsent data
// when the node does not take it (0 = no limit set). A conn closed with data
// queued behind a full window would otherwise keep probing the node for
// minutes, and the node cannot tell the panel left. Set at Close only: a
// paused container with a living panel is never cut by it, and a container
// that drains reopens the window, which restarts the clock. Measured on
// loopback, a client that leaves a stuck 8 MB upload was noticed by the node
// after 48 s with this option and after 5 min 53 s without it.
var closeUserTimeout = 30 * time.Second

// Close gives the kernel its limit for what is still queued, then closes.
func (b *bufConn) Close() error {
	if closeUserTimeout > 0 {
		setUserTimeout(b.Conn.(*tls.Conn), closeUserTimeout)
	}
	return b.Conn.Close()
}

// CloseWrite sends the TLS close_notify: the container sees EOF and can still answer.
func (b *bufConn) CloseWrite() error { return b.Conn.(*tls.Conn).CloseWrite() }
