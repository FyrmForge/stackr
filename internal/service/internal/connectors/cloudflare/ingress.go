package cloudflare

import (
	"context"
	"net/http"
	"net/netip"
	"net/url"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
)

const proxy = "proxy"

func (*Account) Ingresses() []connectors.Ingress {
	return []connectors.Ingress{{
		Name: proxy, Label: "Cloudflare proxy",
		Hint:          "Uploads over 100 MB fail through Cloudflare.",
		NeedsPublicIP: true, MaxDepth: 1,
	}}
}

func (*Account) RecordOptions(ingress string) map[string]string {
	if ingress == proxy {
		return map[string]string{"proxied": "true"}
	}
	return nil
}

// bakedRanges is Cloudflare's published list, for when the fetch fails.
var bakedRanges = []string{
	"173.245.48.0/20", "103.21.244.0/22", "103.22.200.0/22", "103.31.4.0/22",
	"141.101.64.0/18", "108.162.192.0/18", "190.93.240.0/20", "188.114.96.0/20",
	"197.234.240.0/22", "198.41.128.0/17", "162.158.0.0/15", "104.16.0.0/13",
	"104.24.0.0/14", "172.64.0.0/13", "131.0.72.0/22",
	"2400:cb00::/32", "2606:4700::/32", "2803:f800::/32", "2405:b500::/32",
	"2405:8100::/32", "2a06:98c0::/29", "2c0f:f248::/32",
}

var ranges struct {
	sync.Mutex
	at   map[string]time.Time
	have map[string][]netip.Prefix
	bad  map[string]failure
}

type failure struct {
	at  time.Time
	err error
}

const (
	rangesKeep    = 24 * time.Hour
	rangesRetry   = time.Hour
	rangesTimeout = 5 * time.Second
)

func parsePrefixes(ss []string) []netip.Prefix {
	var out []netip.Prefix
	for _, s := range ss {
		if p, err := netip.ParsePrefix(s); err == nil {
			out = append(out, p)
		}
	}
	return out
}

// lastGood is the last list fetched for key, however old, else the baked in
// one: a range Cloudflare has since dropped must not come back. Lock held.
func lastGood(key string) []netip.Prefix {
	if p, ok := ranges.have[key]; ok {
		return p
	}
	return parsePrefixes(bakedRanges)
}

// Trusted is Cloudflare's public ranges, kept a day per endpoint. When the
// fetch fails the last fetched list (the baked in one if none was ever
// fetched) comes back with the error, and a failure is
// remembered for an hour so no call waits on a dead uplink again before then.
func (a *Account) Trusted(ctx context.Context, ingress string) ([]netip.Prefix, error) {
	if ingress != proxy {
		return nil, nil
	}
	key := a.url()
	ranges.Lock()
	defer ranges.Unlock()
	if p, ok := ranges.have[key]; ok && time.Since(ranges.at[key]) < rangesKeep {
		return p, nil
	}
	if f, ok := ranges.bad[key]; ok && time.Since(f.at) < rangesRetry {
		return lastGood(key), f.err
	}
	caller := ctx
	fail := func(err error) ([]netip.Prefix, error) {
		if caller.Err() != nil {
			return lastGood(key), err // the caller left, the uplink may be fine
		}
		if ranges.bad == nil {
			ranges.bad = map[string]failure{}
		}
		ranges.bad[key] = failure{at: time.Now(), err: err}
		return lastGood(key), err
	}
	ctx, cancel := context.WithTimeout(ctx, rangesTimeout)
	defer cancel()
	var r struct {
		V4 []string `json:"ipv4_cidrs"`
		V6 []string `json:"ipv6_cidrs"`
	}
	// the list is public: no token goes with it
	open := &Account{endpoint: a.endpoint}
	if _, err := open.call(ctx, http.MethodGet, "/ips", nil, nil, &r, ""); err != nil {
		return fail(err)
	}
	p := parsePrefixes(append(r.V4, r.V6...))
	if len(p) == 0 {
		return fail(errNoRanges)
	}
	if ranges.have == nil {
		ranges.have, ranges.at = map[string][]netip.Prefix{}, map[string]time.Time{}
	}
	ranges.have[key], ranges.at[key] = p, time.Now()
	delete(ranges.bad, key)
	return p, nil
}

type noRanges struct{}

func (noRanges) Error() string { return "cloudflare: the range list is empty" }

var errNoRanges error = noRanges{}

// DomainFacts reports the zone's SSL mode.
func (a *Account) DomainFacts(ctx context.Context, name string) ([]connectors.Fact, error) {
	z, err := a.zoneOf(ctx, name)
	if err != nil {
		return nil, a.plain(err)
	}
	var s struct {
		Value string `json:"value"`
	}
	_, err = a.call(ctx, http.MethodGet, "/zones/"+z.ID+"/settings/ssl", nil, nil, &s, "Zone Settings Read")
	if ae, ok := err.(*APIError); ok && ae.Status == http.StatusForbidden {
		return []connectors.Fact{{
			Label: "SSL mode", Value: "Unknown",
			Warning: "The token cannot read zone settings. Add the permission Zone Settings Read.",
		}}, nil
	}
	if err != nil {
		return nil, a.plain(err)
	}
	f := connectors.Fact{Label: "SSL mode", Value: sslWords[s.Value]}
	if f.Value == "" {
		f.Value = s.Value
	}
	if s.Value == "flexible" || s.Value == "off" {
		f.Warning = "SSL mode is " + f.Value + ". Set it to Full (strict) in Cloudflare."
		f.LinkLabel, f.LinkURL = "Open Cloudflare SSL settings", "https://dash.cloudflare.com/?to=/:account/"+url.PathEscape(normal(name))+"/ssl-tls"
	}
	return []connectors.Fact{f}, nil
}

var sslWords = map[string]string{"off": "Off", "flexible": "Flexible", "full": "Full", "strict": "Full (strict)"}
