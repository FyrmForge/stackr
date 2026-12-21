package main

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
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Warning names, raised through /v1/warnings/set.
const (
	wOAuth         = "oauth"
	wJoin          = "join"
	wApproval      = "approval"
	wTraffic       = "traffic"
	wSplitDNS      = "split_dns"
	wWithdrawal    = "dns_withdrawal"
	wForeign       = "foreign_entry"
	wListener      = "listener"
	wClientTooOld  = "client_too_old"
	wDNSCache      = "dns_cache"
	wState         = "state"
	wControl       = "control"
	maxStackrReply = 4 << 20
)

// Address is one canonical host of GET /v1/addresses.
type Address struct {
	Host       string `json:"host"`
	Org        string `json:"org,omitempty"`
	Stack      string `json:"stack,omitempty"`
	Env        string `json:"environment,omitempty"`
	Tile       string `json:"tile,omitempty"`
	Node       string `json:"node,omitempty"`
	NodeAddr   string `json:"node_address,omitempty"`
	TileIngr   string `json:"tile_ingress,omitempty"`
	Private    bool   `json:"private"`
	PrivateDNS bool   `json:"private_dns"`
}

type PrivateRecord struct {
	Owner string `json:"owner"`
	Name  string `json:"name"`
	Type  string `json:"type"`
	Value string `json:"value"`
}

// Inventory is the answer of GET /v1/addresses.
type PanelProbe struct {
	Host     string `json:"host"`
	Path     string `json:"path"`
	Listener string `json:"listener"`
}

type Inventory struct {
	Generation               string          `json:"generation"`
	Complete                 bool            `json:"complete"`
	Addresses                []Address       `json:"addresses"`
	PrivateRecords           []PrivateRecord `json:"private_records"`
	PrivateRecordsGeneration string          `json:"private_records_generation"`
	Panel                    *struct {
		Host       string `json:"host"`
		PrivateDNS bool   `json:"private_dns"`
	} `json:"panel"`
	PanelPreflight *PanelProbe `json:"panel_preflight,omitempty"`
}

// Named is every host the inventory names, private or not (the panel's host included): what an
// incomplete list still says something about. A host missing from it is unknown.
func (i Inventory) Named() map[string]bool {
	out := map[string]bool{}
	for _, a := range i.Addresses {
		out[strings.ToLower(strings.TrimSuffix(a.Host, "."))] = true
	}
	if i.Panel != nil {
		out[strings.ToLower(strings.TrimSuffix(i.Panel.Host, "."))] = true
	}
	return out
}

// Hosts are the hosts the connector holds in DNS: private_dns addresses and the panel when it asks.
func (i Inventory) Hosts() []string {
	seen := map[string]bool{}
	var out []string
	add := func(h string) {
		h = strings.ToLower(strings.TrimSuffix(h, "."))
		if h != "" && !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	for _, a := range i.Addresses {
		if a.PrivateDNS {
			add(a.Host)
		}
	}
	if i.Panel != nil && i.Panel.PrivateDNS {
		add(i.Panel.Host)
	}
	return out
}

// ProbeHosts are the hosts the connector verifies end to end: every private
// address, and the panel host when the panel is in the inventory.
func (i Inventory) ProbeHosts() []string {
	seen := map[string]bool{}
	out := []string{}
	add := func(h string) {
		h = strings.ToLower(strings.TrimSuffix(h, "."))
		if h != "" && !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	for _, a := range i.Addresses {
		if a.Private {
			add(a.Host)
		}
	}
	if i.Panel != nil {
		add(i.Panel.Host)
	}
	sort.Strings(out)
	return out
}

// Handoff is GET /v1/handoff.
type Handoff struct {
	State            string          `json:"state"` // run | cleanup
	ConnectionID     string          `json:"connection_id"`
	Settings         json.RawMessage `json:"settings"`
	Listener         string          `json:"listener"`
	StateKey         string          `json:"state_key"`
	HeadscaleApplied string          `json:"headscale_applied"`
}

// Status is POST /v1/status.
type Status struct {
	Phase         string `json:"phase"` // joining | joined | failed
	TailnetIP     string `json:"tailnet_ip"`
	ListenerOK    bool   `json:"listener_ok"`
	DNSGeneration string `json:"dns_generation"`
	// DNSForeign are hosts whose split DNS entry is someone else's, left alone: DNSGeneration
	// still says every other host of that generation is applied.
	DNSForeign     []string `json:"dns_foreign,omitempty"`
	DNSWithdrawals []string `json:"dns_withdrawals,omitempty"`
	// Probed are the hosts whose visitor-path probe passed on the last tick,
	// against the inventory generation ProbedGeneration. Panel DNS publication gates on them.
	Probed           []string `json:"probed"`
	ProbedGeneration string   `json:"probed_generation"`
	// ProbeFailed says why a probed host failed, in plain words ("the site answers 502").
	ProbeFailed   map[string]string `json:"probe_failed,omitempty"`
	Cleanup       string            `json:"cleanup"` // none | done | failed
	LoggedOut     bool              `json:"logged_out"`
	DeviceDeleted bool              `json:"device_deleted"` // the cleanup deleted the machine through the API
	DeviceName    string            `json:"device_name"`    // the name the tailnet gave the device
	DeviceID      string            `json:"device_id"`      // its stable id: a new join shows as another id
	Error         string            `json:"error"`
	// Retired* say a replaced device was taken off the tailnet (sent until stackr has them):
	// its name, the mode it joined in, whether it logged out and whether it was deleted.
	RetiredName      string `json:"retired_name,omitempty"`
	RetiredMode      string `json:"retired_mode,omitempty"`
	RetiredLoggedOut bool   `json:"retired_logged_out,omitempty"`
	RetiredDeleted   bool   `json:"retired_deleted,omitempty"`
	// RetiredNote is what a replaced connection left that stackr cannot remove (split DNS entries,
	// Headscale record lines), in words for the owner.
	RetiredNote    string      `json:"retired_note,omitempty"`
	PanelPreflight *PanelProbe `json:"panel_preflight,omitempty"`
}

// Stackr is what the connector asks of stackr.
type Stackr interface {
	Get(ctx context.Context, key string) ([]byte, error) // nil, nil when absent
	Put(ctx context.Context, key string, v []byte) error
	Delete(ctx context.Context, key string) error
	Keys(ctx context.Context, prefix string) ([]string, error)
	Addresses(ctx context.Context) (Inventory, error)
	Handoff(ctx context.Context) (*Handoff, error) // nil, nil when stackr has no bound install
	PostStatus(ctx context.Context, s Status) error
	SetWarning(ctx context.Context, name, msg string) error
	ClearWarning(ctx context.Context, name string) error
}

type stackrClient struct {
	base, token string
	hc          *http.Client
}

// stackrFromEnv is nil when STACKR_URL or STACKR_TOKEN is missing.
func stackrFromEnv() Stackr {
	base, token := strings.TrimRight(os.Getenv("STACKR_URL"), "/"), os.Getenv("STACKR_TOKEN")
	if base == "" || token == "" {
		return nil
	}
	return newStackr(base, token)
}

func newStackr(base, token string) Stackr {
	return &stackrClient{base: base, token: token, hc: &http.Client{Timeout: 10 * time.Second}}
}

// retries429 is how often a call that stackr's per-install rate limit refused is tried again.
const retries429 = 5

// retryWait is how long to wait for a 429: Retry-After when stackr sends it, else a short beat; never over 3 s.
func retryWait(h http.Header) time.Duration {
	if n, err := strconv.Atoi(h.Get("Retry-After")); err == nil && n >= 0 {
		return min(time.Duration(n)*time.Second, 3*time.Second)
	}
	return 500 * time.Millisecond
}

// do never puts the token in an error. A 429 (the rate limit, which a burst of
// state writes can hit) is waited out and tried again, within ctx.
func (c *stackrClient) do(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	for try := 0; ; try++ {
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
		b, err := io.ReadAll(io.LimitReader(res.Body, maxStackrReply))
		_ = res.Body.Close()
		if res.StatusCode != http.StatusTooManyRequests || try >= retries429 {
			return res.StatusCode, b, err
		}
		select {
		case <-ctx.Done():
			return res.StatusCode, b, err
		case <-time.After(retryWait(res.Header)):
		}
	}
}

func (c *stackrClient) ok(method, path string, body []byte, ctx context.Context) error {
	s, _, err := c.do(ctx, method, path, body)
	if err == nil && s/100 != 2 {
		err = fmt.Errorf("stackr: %s answered %d", path, s)
	}
	return err
}

func (c *stackrClient) Get(ctx context.Context, key string) ([]byte, error) {
	s, b, err := c.do(ctx, http.MethodGet, "/v1/storage?key="+url.QueryEscape(key), nil)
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

func (c *stackrClient) Put(ctx context.Context, key string, v []byte) error {
	return c.ok(http.MethodPut, "/v1/storage?key="+url.QueryEscape(key), v, ctx)
}

func (c *stackrClient) Delete(ctx context.Context, key string) error {
	return c.ok(http.MethodDelete, "/v1/storage?key="+url.QueryEscape(key), nil, ctx)
}

func (c *stackrClient) Keys(ctx context.Context, prefix string) ([]string, error) {
	s, b, err := c.do(ctx, http.MethodGet, "/v1/storage/keys?prefix="+url.QueryEscape(prefix), nil)
	if err != nil {
		return nil, err
	}
	if s != http.StatusOK {
		return nil, fmt.Errorf("stackr: keys answered %d", s)
	}
	var out struct {
		Keys []string `json:"keys"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, errors.New("stackr: keys answer is not JSON")
	}
	return out.Keys, nil
}

func (c *stackrClient) Addresses(ctx context.Context) (Inventory, error) {
	var inv Inventory
	s, b, err := c.do(ctx, http.MethodGet, "/v1/addresses", nil)
	if err != nil {
		return inv, err
	}
	if s != http.StatusOK {
		return inv, fmt.Errorf("stackr: addresses answered %d", s)
	}
	if err := json.Unmarshal(b, &inv); err != nil {
		return inv, errors.New("stackr: addresses answer is not JSON")
	}
	return inv, nil
}

func (c *stackrClient) Handoff(ctx context.Context) (*Handoff, error) {
	s, b, err := c.do(ctx, http.MethodGet, "/v1/handoff", nil)
	if err != nil {
		return nil, err
	}
	if s == http.StatusNotFound {
		return nil, nil
	}
	if s != http.StatusOK {
		return nil, fmt.Errorf("stackr: handoff answered %d", s)
	}
	var h Handoff
	if err := json.Unmarshal(b, &h); err != nil {
		return nil, errors.New("stackr: handoff answer is not JSON")
	}
	return &h, nil
}

func (c *stackrClient) PostStatus(ctx context.Context, st Status) error {
	b, _ := json.Marshal(st)
	return c.ok(http.MethodPost, "/v1/status", b, ctx)
}

func (c *stackrClient) SetWarning(ctx context.Context, name, msg string) error {
	b, _ := json.Marshal(map[string]string{"name": name, "message": msg})
	return c.ok(http.MethodPost, "/v1/warnings/set", b, ctx)
}

func (c *stackrClient) ClearWarning(ctx context.Context, name string) error {
	b, _ := json.Marshal(map[string]string{"name": name})
	return c.ok(http.MethodPost, "/v1/warnings/clear", b, ctx)
}

// warner keeps stackr's warnings equal to the wanted set; it only calls on a change.
type warner struct {
	mu   sync.Mutex
	st   Stackr
	have map[string]string
	// names whose state at stackr is known: set or cleared by this process
	synced map[string]bool
}

var allWarnings = []string{wOAuth, wJoin, wApproval, wTraffic, wSplitDNS, wWithdrawal, wForeign, wListener, wClientTooOld, wState, wDNSCache, wControl}

func newWarner(st Stackr) *warner {
	return &warner{st: st, have: map[string]string{}, synced: map[string]bool{}}
}

func (w *warner) apply(ctx context.Context, want map[string]string) {
	w.applyRun(ctx, want, true)
}

// Only a usable inventory can confirm that a previous cache failure is resolved.
func (w *warner) applyRun(ctx context.Context, want map[string]string, cacheKnown bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, n := range allWarnings {
		msg, on := want[n]
		if n == wDNSCache && !cacheKnown && !on {
			continue
		}
		if len(msg) > 500 {
			msg = msg[:500]
		}
		switch had, was := w.have[n]; {
		case on && (!was || had != msg):
			if w.st.SetWarning(ctx, n, msg) == nil {
				w.have[n], w.synced[n] = msg, true
			}
		case !on && (was || !w.synced[n]):
			// first sight of a name: a warning left by an older process is cleared too
			if w.st.ClearWarning(ctx, n) == nil {
				delete(w.have, n)
				w.synced[n] = true
			}
		}
	}
}
