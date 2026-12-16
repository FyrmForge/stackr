package workerclient

import (
	"context"
	"encoding/json"

	"github.com/FyrmForge/stackr/internal/worker"
)

// ApplyMesh pushes the node's whole mesh and exits state (POST /v1/mesh). It
// returns after the node's exit ladders have run their first tick.
func (c *Client) ApplyMesh(ctx context.Context, spec worker.MeshSpec) error {
	b, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	return c.call(ctx, "POST", "/v1/mesh", "application/json", b, nil)
}

// RotateKeys asks the node to make new mesh and exit keys (POST
// /v1/mesh/rotate); it answers at once and hands the new public keys over
// through the recovery path.
func (c *Client) RotateKeys(ctx context.Context) error {
	return c.call(ctx, "POST", worker.RotatePath, "", nil, nil)
}

// MeshInfo is the node's public keys and ladder states (GET /v1/mesh).
func (c *Client) MeshInfo(ctx context.Context) (worker.MeshInfo, error) {
	var i worker.MeshInfo
	err := c.call(ctx, "GET", "/v1/mesh", "", nil, &i)
	return i, err
}

// Probe has the node fetch a port-forward probe URL (POST /v1/probe).
func (c *Client) Probe(ctx context.Context, url string) (worker.ProbeResult, error) {
	return c.ProbeAt(ctx, url, "")
}

// ProbeAt is Probe connecting to addr (443) while url's host stays the name
// asked for. Only an agent whose facts say ProbeAt honours addr.
func (c *Client) ProbeAt(ctx context.Context, url, addr string) (worker.ProbeResult, error) {
	b, err := json.Marshal(worker.Probe{URL: url, Addr: addr})
	if err != nil {
		return worker.ProbeResult{}, err
	}
	var r worker.ProbeResult
	err = c.call(ctx, "POST", "/v1/probe", "application/json", b, &r)
	return r, err
}
