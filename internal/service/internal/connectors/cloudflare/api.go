package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// api is Cloudflare's production v4 endpoint.
const api = "https://api.cloudflare.com/client/v4"

var client = &http.Client{Timeout: 30 * time.Second}

func (a *Account) url() string {
	if a.endpoint != "" {
		return strings.TrimSuffix(a.endpoint, "/")
	}
	return api
}

// APIError is a refused call. Perm is the permission the call needs, said
// when Cloudflare answers 403. Text never holds the token.
type APIError struct {
	Status int
	Text   string
	Perm   string
}

func (e *APIError) Error() string { return fmt.Sprintf("cloudflare: HTTP %d: %s", e.Status, e.Text) }

func (e *APIError) perm() string {
	if e.Perm == "" {
		return "the call needs"
	}
	return e.Perm
}

// envelope is the answer every call comes in.
type envelope struct {
	Success bool `json:"success"`
	Errors  []struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
	Result     json.RawMessage `json:"result"`
	ResultInfo struct {
		Page       int `json:"page"`
		TotalPages int `json:"total_pages"`
	} `json:"result_info"`
}

// call runs one request and decodes its result into out (nil = ignore).
// perm names the permission the call needs, for a 403. The token goes in
// the header only, so a transport error cannot print it.
func (a *Account) call(ctx context.Context, method, path string, q url.Values, body, out any, perm string) (envelope, error) {
	var env envelope
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return env, err
		}
		rd = bytes.NewReader(b)
	}
	u := a.url() + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return env, err
	}
	if a.Token != "" {
		req.Header.Set("Authorization", "Bearer "+a.Token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return env, fmt.Errorf("cloudflare: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return env, fmt.Errorf("cloudflare: %w", err)
	}
	jerr := json.Unmarshal(raw, &env)
	if resp.StatusCode != http.StatusOK || (jerr == nil && !env.Success) {
		e := &APIError{Status: resp.StatusCode, Perm: perm}
		if len(env.Errors) > 0 {
			e.Text = env.Errors[0].Message + " (code " + strconv.Itoa(env.Errors[0].Code) + ")"
		}
		return env, e
	}
	if jerr != nil {
		return env, fmt.Errorf("cloudflare: unreadable answer: %w", jerr)
	}
	if out != nil {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return env, fmt.Errorf("cloudflare: unreadable answer: %w", err)
		}
	}
	return env, nil
}

// pages walks a paged list: each page's result goes to add.
func (a *Account) pages(ctx context.Context, path string, q url.Values, perm string, perPage int, add func(json.RawMessage) error) error {
	for page := 1; ; page++ {
		qq := url.Values{}
		for k, v := range q {
			qq[k] = v
		}
		qq.Set("page", strconv.Itoa(page))
		qq.Set("per_page", strconv.Itoa(perPage))
		var raw json.RawMessage
		env, err := a.call(ctx, http.MethodGet, path, qq, nil, &raw, perm)
		if err != nil {
			return err
		}
		if err := add(raw); err != nil {
			return err
		}
		if page >= env.ResultInfo.TotalPages {
			return nil
		}
	}
}

// verify is GET /user/tokens/verify. An account owned token is not served
// there (401/403): the zone list then decides.
func (a *Account) verify(ctx context.Context) error {
	var r struct {
		Status string `json:"status"`
	}
	_, err := a.call(ctx, http.MethodGet, "/user/tokens/verify", nil, nil, &r, "")
	if ae, ok := err.(*APIError); ok && (ae.Status == 401 || ae.Status == 403) {
		return nil
	}
	if err != nil {
		return err
	}
	if r.Status != "active" {
		return &APIError{Status: http.StatusUnauthorized, Text: "token is " + r.Status}
	}
	return nil
}

type zone struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Status      string   `json:"status"`
	NameServers []string `json:"name_servers"`
	Account     struct {
		Name string `json:"name"`
	} `json:"account"`
}

// zoneList is every zone the token reaches, or the one named name.
func (a *Account) zoneList(ctx context.Context, name string) ([]zone, error) {
	var zs []zone
	q := url.Values{}
	if name != "" {
		q.Set("name", name)
	}
	err := a.pages(ctx, "/zones", q, "Zone Read", 50, func(raw json.RawMessage) error {
		var p []zone
		if err := json.Unmarshal(raw, &p); err != nil {
			return err
		}
		zs = append(zs, p...)
		return nil
	})
	return zs, err
}

// zoneOf is the zone called name.
func (a *Account) zoneOf(ctx context.Context, name string) (zone, error) {
	name = normal(name)
	zs, err := a.zoneList(ctx, name)
	if err != nil {
		return zone{}, err
	}
	for _, z := range zs {
		if normal(z.Name) == name {
			return z, nil
		}
	}
	return zone{}, &APIError{Status: http.StatusNotFound, Text: "no zone " + name + " on this token"}
}

func normal(d string) string { return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(d), ".")) }
