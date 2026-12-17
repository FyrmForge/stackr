package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// TSAPI is the part of Tailscale's v2 API the connector uses. Assumed from the
// public docs: token at POST /api/v2/oauth/token (form grant_type=client_credentials),
// keys at POST /api/v2/tailnet/-/keys, split DNS at GET and PATCH
// /api/v2/tailnet/-/dns/split-dns (a name maps to its resolver list, null removes it).
type TSAPI struct {
	Base string
	HC   *http.Client

	mu  sync.Mutex
	tok map[string]cachedTok
}

type cachedTok struct {
	v     string
	scope string
	exp   time.Time
}

func NewTSAPI() *TSAPI {
	base := os.Getenv("TS_API_BASE")
	if base == "" {
		base = "https://api.tailscale.com"
	}
	// No kept-alive connections: a call is rare, and a connection that went stale while the
	// container was paused (or a NAT forgot it) would hang every later call for the whole timeout.
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DisableKeepAlives = true
	return &TSAPI{Base: strings.TrimRight(base, "/"), HC: &http.Client{Timeout: 10 * time.Second, Transport: tr}, tok: map[string]cachedTok{}}
}

// APIError is a non-2xx answer.
type APIError struct {
	Status int
	Msg    string
}

func (e *APIError) Error() string { return fmt.Sprintf("tailscale answered %d: %s", e.Status, e.Msg) }

func (a *TSAPI) call(ctx context.Context, method, path string, tok string, ct string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, a.Base+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	res, err := a.HC.Do(req)
	if err != nil {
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
		msg := cleanMsg(firstNonEmpty(e.Message, e.Desc, e.Error, string(b)))
		slog.Warn("tailscale api refused", "method", method, "path", path, "status", res.StatusCode, "msg", msg)
		return &APIError{Status: res.StatusCode, Msg: msg}
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			return errors.New("Tailscale answered with something that is not JSON") //nolint:staticcheck // shown as is
		}
	}
	return nil
}

var secretRe = regexp.MustCompile(`tskey-[A-Za-z0-9_-]+|[A-Za-z0-9+/_=-]{32,}`)

// maskSecrets blanks tskey- keys and any long token-like string (a Headscale pre-auth key is 48 hex).
func maskSecrets(s string) string { return secretRe.ReplaceAllString(s, "[redacted]") }

// cleanMsg makes an API message safe to log and show: one line, keys and long
// token-like strings blanked, at most 200 chars.
func cleanMsg(s string) string {
	s = maskSecrets(strings.Join(strings.Fields(s), " "))
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200])
	}
	return s
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

// Token is a bearer token for the OAuth client, cached until a minute before it ends.
func (a *TSAPI) Token(ctx context.Context, id, secret string) (string, error) {
	tok, _, err := a.TokenScope(ctx, id, secret)
	return tok, err
}

// TokenScope is Token plus the token's space-separated scope, empty when Tailscale did not say.
func (a *TSAPI) TokenScope(ctx context.Context, id, secret string) (string, string, error) {
	a.mu.Lock()
	c, ok := a.tok[id+"\x00"+secret]
	a.mu.Unlock()
	if ok && time.Now().Before(c.exp) {
		return c.v, c.scope, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {id}, "client_secret": {secret}}
	var out struct {
		Token   string `json:"access_token"`
		Expires int    `json:"expires_in"`
		Scope   string `json:"scope"`
	}
	if err := a.call(ctx, http.MethodPost, "/api/v2/oauth/token", "", "application/x-www-form-urlencoded", []byte(form.Encode()), &out); err != nil {
		return "", "", err
	}
	if out.Token == "" {
		return "", "", errors.New("Tailscale gave no token") //nolint:staticcheck // shown as is
	}
	exp := time.Duration(out.Expires) * time.Second
	if exp <= time.Minute {
		exp = 5 * time.Minute
	}
	a.mu.Lock()
	a.tok[id+"\x00"+secret] = cachedTok{out.Token, out.Scope, time.Now().Add(exp - time.Minute)}
	a.mu.Unlock()
	return out.Token, out.Scope, nil
}

// MintKey is a single-use, tagged, non-ephemeral, preauthorized auth key.
func (a *TSAPI) MintKey(ctx context.Context, tok, tag string) (string, error) {
	body := map[string]any{
		"capabilities": map[string]any{"devices": map[string]any{"create": map[string]any{
			"reusable": false, "ephemeral": false, "preauthorized": true, "tags": []string{tag},
		}}},
		"expirySeconds": 600,
		"description":   "stackr connector",
	}
	b, _ := json.Marshal(body)
	var out struct {
		Key string `json:"key"`
	}
	if err := a.call(ctx, http.MethodPost, "/api/v2/tailnet/-/keys", tok, "application/json", b, &out); err != nil {
		return "", err
	}
	if out.Key == "" {
		return "", errors.New("Tailscale gave no key") //nolint:staticcheck // shown as is
	}
	return out.Key, nil
}

// GetSplit is the tailnet's split DNS: name to resolvers.
func (a *TSAPI) GetSplit(ctx context.Context, tok string) (map[string][]string, error) {
	out := map[string][]string{}
	if err := a.call(ctx, http.MethodGet, "/api/v2/tailnet/-/dns/split-dns", tok, "", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// PatchSplit sets the names in set and removes the names in del.
func (a *TSAPI) PatchSplit(ctx context.Context, tok string, set map[string][]string, del []string) error {
	m := map[string]any{}
	for n, r := range set {
		m[n] = r
	}
	for _, n := range del {
		m[n] = nil
	}
	b, _ := json.Marshal(m)
	return a.call(ctx, http.MethodPatch, "/api/v2/tailnet/-/dns/split-dns", tok, "application/json", b, nil)
}

// GetDevice reads one device: nil when the token's tailnet holds it, an *APIError otherwise
// (404: not in this tailnet or gone, 403: no devices scope). The read is the proof that a
// device and the token belong to one tailnet.
func (a *TSAPI) GetDevice(ctx context.Context, tok, id string) error {
	var d struct {
		External bool `json:"isExternal"`
	}
	if err := a.call(ctx, http.MethodGet, "/api/v2/device/"+url.PathEscape(id), tok, "", nil, &d); err != nil {
		return err
	}
	if d.External { // shared into this tailnet from another: it is visible here, and says nothing about whose it is
		return &APIError{Status: 404, Msg: "the device is shared into this tailnet"}
	}
	return nil
}

// DeleteDevice removes a machine from the tailnet. Needs the devices:core write scope.
func (a *TSAPI) DeleteDevice(ctx context.Context, tok, id string) error {
	return a.call(ctx, http.MethodDelete, "/api/v2/device/"+url.PathEscape(id), tok, "", nil, nil)
}
