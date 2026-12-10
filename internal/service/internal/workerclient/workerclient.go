// Package workerclient is how the controller talks to a worker node: the
// Docker client settings for the node's proxied Docker API, and a typed
// client for the extras API v1 (internal/worker).
package workerclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/FyrmForge/stackr/internal/worker"
)

// Client talks to one node at addr ("host:port") over mTLS.
type Client struct {
	addr string
	hc   *http.Client
	// Seen, when set, gets the worker's cert after each completed call: the
	// handshake proved the node holds its key.
	Seen func(*x509.Certificate)
}

// New takes the controller's client tls.Config (W4 builds it). HTTP/1.1 only,
// matching the worker: attach and exec hijack the connection.
func New(addr string, tc *tls.Config) *Client {
	tc = tc.Clone()
	tc.NextProtos = []string{"http/1.1"}
	return &Client{addr: addr, hc: &http.Client{
		Timeout: 60 * time.Second,
		// A dial timeout and keepalive probes; no response-header timeout, it
		// would cut docker.Wait and the log streams.
		Transport: &http.Transport{
			TLSClientConfig: tc,
			DialContext:     (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 15 * time.Second}).DialContext,
		},
	}}
}

// DockerOptions are what the docker package needs to dial the node's Docker
// API: client.WithHost(Host), client.WithHTTPClient(HTTPClient). The
// transport carries the TLS config, so the SDK picks https itself. No
// Timeout: log and event streams are long.
type DockerOptions struct {
	Host       string // tcp://addr
	HTTPClient *http.Client
}

func (c *Client) DockerOptions() DockerOptions {
	tr := c.hc.Transport.(*http.Transport).Clone()
	return DockerOptions{Host: "tcp://" + c.addr, HTTPClient: &http.Client{Transport: tr}}
}

func (c *Client) do(ctx context.Context, method, path, ctype string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "https://"+c.addr+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	return c.hc.Do(req)
}

// StatusError is a worker's non-2xx answer.
type StatusError struct {
	Code int
	msg  string
}

func (e *StatusError) Error() string { return e.msg }

// IsNotFound reports a 404 from the worker: an endpoint it is too old to have.
func IsNotFound(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Code == http.StatusNotFound
}

// call runs a request and decodes a JSON reply into out (nil = ignore body).
func (c *Client) call(ctx context.Context, method, path, ctype string, body []byte, out any) error {
	resp, err := c.do(ctx, method, path, ctype, body)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if c.Seen != nil && resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		c.Seen(resp.TLS.PeerCertificates[0])
	}
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return &StatusError{Code: resp.StatusCode, msg: fmt.Sprintf("worker %s %s: %s: %s", method, path, resp.Status, bytes.TrimSpace(b))}
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

func (c *Client) Facts(ctx context.Context) (worker.Facts, error) {
	var f worker.Facts
	err := c.call(ctx, "GET", "/v1/facts", "", nil, &f)
	return f, err
}

// PutLease tells the node which containers its lease binds (see
// worker.Lease). Every call is also the contact that keeps the lease alive.
func (c *Client) PutLease(ctx context.Context, l worker.Lease) error {
	b, _ := json.Marshal(l)
	return c.call(ctx, "PUT", worker.LeasePath, "application/json", b, nil)
}

// Traffic is the node's conntrack lines that touch its own tiles.
func (c *Client) Traffic(ctx context.Context) (worker.Traffic, error) {
	var t worker.Traffic
	err := c.call(ctx, "GET", "/v1/traffic", "", nil, &t)
	return t, err
}

// Metrics is one sample of the node's host and tile container counters.
func (c *Client) Metrics(ctx context.Context) (worker.Metrics, error) {
	var m worker.Metrics
	err := c.call(ctx, "GET", "/v1/metrics", "", nil, &m)
	return m, err
}

// ApplyIPTables sends an iptables-restore payload (applied with --noflush).
func (c *Client) ApplyIPTables(ctx context.Context, payload string) error {
	return c.call(ctx, "POST", "/v1/iptables", "text/plain", []byte(payload), nil)
}

// ApplyWG sends a wg config in whatever shape wgapply on the node reads.
func (c *Client) ApplyWG(ctx context.Context, config []byte) error {
	return c.call(ctx, "POST", "/v1/wg", "application/json", config, nil)
}

func (c *Client) PutState(ctx context.Context, st worker.State) error {
	b, _ := json.Marshal(st)
	return c.call(ctx, "PUT", "/v1/state", "application/json", b, nil)
}

// PutDisks replaces the node's registered disks (PUT /v1/disks).
func (c *Client) PutDisks(ctx context.Context, regs []worker.DiskReg) error {
	b, _ := json.Marshal(regs)
	return c.call(ctx, "PUT", "/v1/disks", "application/json", b, nil)
}

func (c *Client) GetState(ctx context.Context) (worker.State, error) {
	var st worker.State
	err := c.call(ctx, "GET", "/v1/state", "", nil, &st)
	return st, err
}

func (c *Client) Replay(ctx context.Context) error {
	return c.call(ctx, "POST", "/v1/replay", "", nil, nil)
}

// Caddy passes a request to the node's Caddy admin API. The caller closes
// the response body.
func (c *Client) Caddy(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	return c.do(ctx, method, "/v1/caddy"+path, "application/json", body)
}

// ErrConnectorRoute is a worker without the connector route: its answer
// lacks worker.ConnectorHeader.
var ErrConnectorRoute = errors.New("worker has no connector route")

// ErrConnectorUnreachable is the node's own 404 (it does not run the
// connector) or 502 (the call failed): the connector gave no answer.
var ErrConnectorUnreachable = errors.New("node could not reach the connector")

// ConnectorListen asks the node to listen for an install's network now and
// says whether it does. A worker that does not know the route is
// ErrConnectorRoute.
func (c *Client) ConnectorListen(ctx context.Context, installID string) (bool, error) {
	if !worker.ValidInstallID(installID) {
		return false, errors.New("not an install id")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+c.addr+worker.ConnectorListenRoute+installID, nil)
	if err != nil {
		return false, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if c.Seen != nil && resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		c.Seen(resp.TLS.PeerCertificates[0])
	}
	if resp.Header.Get(worker.ConnectorHeader) == "" {
		return false, ErrConnectorRoute
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("the node answered %d", resp.StatusCode)
	}
	var out struct{ Listening bool }
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<10)).Decode(&out); err != nil {
		return false, err
	}
	return out.Listening, nil
}

// Connector sends one request to an installed connector through the node
// that hosts it and returns its status and answer (at most
// worker.ConnectorMaxBody bytes). A worker that does not know the route is
// ErrConnectorRoute.
func (c *Client) Connector(ctx context.Context, installID, method, path string, body []byte) (int, []byte, error) {
	if !worker.ValidInstallID(installID) || !worker.ValidConnectorPath(path) {
		return 0, nil, errors.New("connector path is not allowed")
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://"+c.addr+worker.ConnectorRoute+installID+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	// A redirect is never followed: a 307 keeps the method and body, and
	// would carry them to a route that is not this one.
	hc := *c.hc
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if c.Seen != nil && resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		c.Seen(resp.TLS.PeerCertificates[0])
	}
	if resp.Header.Get(worker.ConnectorHeader) == "" {
		return 0, nil, ErrConnectorRoute
	}
	if resp.Header.Get(worker.ConnectorAnswerHeader) == "" && (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusBadGateway) {
		return resp.StatusCode, nil, ErrConnectorUnreachable
	}
	out, err := io.ReadAll(io.LimitReader(resp.Body, worker.ConnectorMaxBody+1))
	if err != nil {
		return 0, nil, err
	}
	if len(out) > worker.ConnectorMaxBody {
		return 0, nil, worker.ErrConnectorAnswerTooLarge
	}
	return resp.StatusCode, out, nil
}
