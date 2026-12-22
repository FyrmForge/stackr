// Package pubip finds this machine's public IPv4 address by asking two
// independent HTTPS services and accepting only an answer both give. The
// controller and the worker agent both use it.
package pubip

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// The two endpoints. The first answers Cloudflare's trace text (an ip=
// line), the second the bare address; both are read by the same parser.
var defaultURLs = [2]string{"https://1.1.1.1/cdn-cgi/trace", "https://api.ipify.org"}

var (
	// ErrNoAnswer: an endpoint did not answer, or answered something that
	// is not a public IPv4.
	ErrNoAnswer = errors.New("no public address answer")
	// ErrDisagree: both answered, with different addresses.
	ErrDisagree = errors.New("the providers disagree on the public address")
)

// Finder is the lookup with its endpoints. The zero value is the real one;
// tests and dev.env point URLs and Client elsewhere.
type Finder struct {
	URLs   [2]string
	Client *http.Client
}

// Lookup is the real lookup.
func Lookup(ctx context.Context) (netip.Addr, error) { return Finder{}.Lookup(ctx) }

// client is IPv4 only, never follows a redirect and never reads the
// environment's proxy, so the answer comes from the endpoint named.
func client() *http.Client {
	return &http.Client{
		Timeout: 8 * time.Second,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp4", addr)
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Lookup asks both endpoints at once. It returns the address only when both
// give the same public unicast IPv4.
func (f Finder) Lookup(ctx context.Context) (netip.Addr, error) {
	urls, hc := f.URLs, f.Client
	for i := range urls {
		if urls[i] == "" {
			urls[i] = defaultURLs[i]
		}
	}
	if hc == nil {
		hc = client()
	}
	var got [2]netip.Addr
	var errs [2]error
	var wg sync.WaitGroup
	for i := range urls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], errs[i] = ask(ctx, hc, urls[i])
		}()
	}
	wg.Wait()
	if err := errors.Join(errs[0], errs[1]); err != nil {
		return netip.Addr{}, fmt.Errorf("%w: %w", ErrNoAnswer, err)
	}
	if got[0] != got[1] {
		return netip.Addr{}, ErrDisagree
	}
	return got[0], nil
}

func ask(ctx context.Context, hc *http.Client, url string) (netip.Addr, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return netip.Addr{}, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return netip.Addr{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return netip.Addr{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	sc := bufio.NewScanner(io.LimitReader(resp.Body, 4<<10))
	var text string
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if v, ok := strings.CutPrefix(line, "ip="); ok {
			text = v
			break
		}
		if text == "" {
			text = line
		}
	}
	ip, err := netip.ParseAddr(strings.TrimSpace(text))
	if err != nil || !ip.Is4() || !Public(ip) {
		return netip.Addr{}, errors.New("not a public IPv4 address")
	}
	return ip, nil
}

// reserved are the ranges IsGlobalUnicast and IsPrivate let through that no
// outside host has.
var reserved = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // CGNAT
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("fec0::/10"),
}

// Public is true for a global unicast address that is not private, loopback,
// link local, CGNAT or another reserved range. A mapped v6 is judged as its v4.
func Public(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, p := range reserved {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}
