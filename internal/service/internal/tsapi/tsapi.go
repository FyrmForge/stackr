// Package tsapi is the small part of Tailscale's v2 API the panel itself
// uses: an OAuth token and the tailnet's split DNS. It mirrors the connector's
// own client (cmd/stackr-tailscale/tsapi.go, a separate module). Nothing it
// returns holds the client id, the secret or a token.
package tsapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// DefaultBase is Tailscale's API.
const DefaultBase = "https://api.tailscale.com"

// Client talks to base; a zero HC gets a 10 second timeout.
type Client struct {
	Base string
	HC   *http.Client
}

// New is a client of base ("" = DefaultBase).
func New(base string) *Client {
	if base == "" {
		base = DefaultBase
	}
	return &Client{Base: strings.TrimRight(base, "/"), HC: &http.Client{Timeout: 10 * time.Second}}
}

// APIError is a non-2xx answer, its text cleaned.
type APIError struct {
	Status int
	Msg    string
}

func (e *APIError) Error() string { return fmt.Sprintf("tailscale answered %d: %s", e.Status, e.Msg) }

var tokenLike = regexp.MustCompile(`tskey-[A-Za-z0-9_-]+|[A-Za-z0-9+/_=-]{32,}`)

// Clean is s as one line of at most 200 characters, with each of secrets and
// anything token-like blanked.
func Clean(s string, secrets ...string) string {
	for _, x := range secrets {
		if x != "" {
			s = strings.ReplaceAll(s, x, "[redacted]")
		}
	}
	s = tokenLike.ReplaceAllString(strings.Join(strings.Fields(s), " "), "[redacted]")
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200])
	}
	return s
}

// call does one request; secrets are what must not come back in an error.
func (c *Client) call(ctx context.Context, method, path, tok, ct string, body []byte, out any, secrets ...string) error {
	req, err := http.NewRequestWithContext(ctx, method, c.Base+path, bytes.NewReader(body))
	if err != nil {
		return errors.New("Tailscale could not be reached") //nolint:staticcheck // shown as is
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	hc := c.HC
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	res, err := hc.Do(req)
	if err != nil { // a URL error would carry the address, not worth showing
		return errors.New("Tailscale could not be reached") //nolint:staticcheck // shown as is
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if res.StatusCode/100 != 2 {
		var e struct {
			Message string `json:"message"`
			Error   string `json:"error"`
			Desc    string `json:"error_description"`
		}
		_ = json.Unmarshal(b, &e)
		msg := e.Message
		if msg == "" {
			msg = e.Desc
		}
		if msg == "" {
			msg = e.Error
		}
		if msg == "" {
			msg = string(b)
		}
		return &APIError{Status: res.StatusCode, Msg: Clean(msg, secrets...)}
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			return errors.New("Tailscale answered with something that is not JSON") //nolint:staticcheck // shown as is
		}
	}
	return nil
}

// Token is a bearer token for the OAuth client.
func (c *Client) Token(ctx context.Context, id, secret string) (string, error) {
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {id}, "client_secret": {secret}}
	var out struct {
		Token string `json:"access_token"`
	}
	if err := c.call(ctx, http.MethodPost, "/api/v2/oauth/token", "", "application/x-www-form-urlencoded", []byte(form.Encode()), &out, id, secret); err != nil {
		return "", err
	}
	if out.Token == "" {
		return "", errors.New("Tailscale gave no token") //nolint:staticcheck // shown as is
	}
	return out.Token, nil
}

// GetSplit is the tailnet's split DNS: name to resolvers.
func (c *Client) GetSplit(ctx context.Context, tok string) (map[string][]string, error) {
	out := map[string][]string{}
	if err := c.call(ctx, http.MethodGet, "/api/v2/tailnet/-/dns/split-dns", tok, "", nil, &out, tok); err != nil {
		return nil, err
	}
	return out, nil
}

// DeleteSplit removes exactly the named domains with one PATCH that sets each
// to null. It never replaces the whole list.
func (c *Client) DeleteSplit(ctx context.Context, tok string, names []string) error {
	m := make(map[string]any, len(names))
	for _, n := range names {
		m[n] = nil
	}
	b, _ := json.Marshal(m)
	return c.call(ctx, http.MethodPatch, "/api/v2/tailnet/-/dns/split-dns", tok, "application/json", b, nil, tok)
}
