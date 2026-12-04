package example

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// The stackr connector API this example calls (Authorization: Bearer
// token, errors are {"error":"text"}).
const (
	pathStorage   = "/v1/storage"   // ?key=K: GET reads raw bytes (404 = none), PUT writes them
	pathAddresses = "/v1/addresses" // GET: {"addresses":[{"host":"app.example.com"}]}, needs addresses.read
)

// Stackr is what the example asks of stackr: its storage box and one call.
type Stackr interface {
	// Get is the box's value for key, nil when there is none.
	Get(ctx context.Context, key string) ([]byte, error)
	Put(ctx context.Context, key string, value []byte) error
	// Addresses is the hosts stackr says need DNS records.
	Addresses(ctx context.Context) ([]string, error)
}

const maxAnswer = 1 << 20

type client struct {
	base, token string
	hc          *http.Client
}

// FromEnv is the client for STACKR_URL and STACKR_TOKEN, nil when either
// is not set: the connector then keeps everything in memory.
func FromEnv() Stackr {
	base, token := strings.TrimRight(os.Getenv("STACKR_URL"), "/"), os.Getenv("STACKR_TOKEN")
	if base == "" || token == "" {
		return nil
	}
	return &client{base: base, token: token, hc: &http.Client{Timeout: 10 * time.Second}}
}

// do sends one request with the bearer token. No error text holds the token.
func (c *client) do(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, errors.New("stackr: bad request")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := c.hc.Do(req)
	if err != nil {
		return 0, nil, errors.New("stackr: could not be reached")
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	return res.StatusCode, b, err
}

func (c *client) Get(ctx context.Context, key string) ([]byte, error) {
	s, b, err := c.do(ctx, http.MethodGet, pathStorage+"?key="+url.QueryEscape(key), nil)
	switch {
	case err != nil:
		return nil, err
	case s == http.StatusNotFound:
		return nil, nil
	case s != http.StatusOK:
		return nil, fmt.Errorf("stackr: the box answered %d", s)
	}
	return b, nil
}

func (c *client) Put(ctx context.Context, key string, value []byte) error {
	s, _, err := c.do(ctx, http.MethodPut, pathStorage+"?key="+url.QueryEscape(key), value)
	if err == nil && s/100 != 2 {
		err = fmt.Errorf("stackr: the box answered %d", s)
	}
	return err
}

func (c *client) Addresses(ctx context.Context) ([]string, error) {
	s, b, err := c.do(ctx, http.MethodGet, pathAddresses, nil)
	if err != nil {
		return nil, err
	}
	if s != http.StatusOK {
		return nil, fmt.Errorf("stackr: addresses answered %d", s)
	}
	var a struct {
		Addresses []struct {
			Host string `json:"host"`
		} `json:"addresses"`
	}
	if err := json.Unmarshal(b, &a); err != nil {
		return nil, errors.New("stackr: addresses answer is not JSON")
	}
	out := make([]string, len(a.Addresses))
	for i, x := range a.Addresses {
		out[i] = x.Host
	}
	return out, nil
}
