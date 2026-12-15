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

// Tunnel's refusals. An agent without the route would pass the CONNECT to
// the Docker socket, so only the tunnel header proves the route is there.
var (
	// ErrAgentTooOld: the answer lacks worker.TunnelHeader.
	ErrAgentTooOld = errors.New("the node's agent is too old for tunnels")
	// ErrTunnelRefused: the node refused the target (its allow list).
	ErrTunnelRefused = errors.New("the node refused the tunnel")
	// ErrNodeUnreachable: the node did not answer, or could not reach the target.
	ErrNodeUnreachable = errors.New("the node is unreachable")
)

// DialThrough opens a TCP connection to addr ("host:port") out of the node:
// its own mTLS connection to the agent, then CONNECT. The returned conn is
// the raw stream to addr; the caller does TLS with the target on top, so the
// node sees only ciphertext. ctx cancels and bounds the whole setup.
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
	// ctx ends the setup: a deadline bounds it, a cancel breaks the blocked I/O.
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	br, err := c.connect(conn, addr)
	if !stop() || err != nil { // the AfterFunc ran: ctx ended first
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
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
	}
	return nil, fmt.Errorf("%w: the node answered %d", ErrNodeUnreachable, resp.StatusCode)
}

// bufConn reads what the answer's reader already took off the wire first.
type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufConn) Read(p []byte) (int, error) { return b.r.Read(p) }
