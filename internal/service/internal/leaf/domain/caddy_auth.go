package domain

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// defaultCopyHeaders are what an auth provider hands back when the domain
// names none (the Authelia and Authentik convention).
var defaultCopyHeaders = []string{"Remote-User", "Remote-Groups", "Remote-Name", "Remote-Email"}

// authHandlers are the handlers that gate a request before it reaches the
// tile: basic auth from the domain's extras, else the settings cascade's
// protection, then forward auth (so the provider never sees the credentials
// of a visitor who fails basic auth). Empty when the route is open.
func authHandlers(e Extras, t TileRoute, expand Expand) ([]route, error) {
	var hs []route
	auth := e.BasicAuth
	if auth == nil {
		auth = t.Protect
	}
	if auth != nil {
		user, hash := credentials(*auth, expand)
		hs = append(hs, route{
			"handler": "authentication",
			"providers": route{"http_basic": route{
				"hash":     route{"algorithm": "bcrypt"},
				"accounts": []route{{"username": user, "password": hash}},
			}},
		})
	}
	fa, err := forwardAuth(e.ForwardAuth, t.OrgNames, t.FwdApproved)
	return append(hs, fa...), err
}

// forwardAuth is what the Caddyfile forward_auth directive expands to: a GET
// with no body to the provider, then on 2xx the CopyHeaders ride on the
// request and it continues; anything else is the provider's own answer. The
// URL and names were checked by checkProxyStrings, which domainRoute runs
// first so a bad one leaves the route out; a bad one here yields nothing
// (open), so that check must stay.
//
// A public host is dialled at the address checked here, not by name, so Caddy's
// own lookup cannot see a rebound one; the Host header and the TLS server name
// stay the URL's. A private host is dialled the same way, at the address it
// resolved to, and only when that pin is in approved (what a server admin
// granted the tile); else the route is left out. A same-org tile (orgNames)
// is dialled by its Docker name.
func forwardAuth(fa *ForwardAuth, orgNames, approved []string) ([]route, error) {
	if fa == nil {
		return nil, nil
	}
	u, err := url.Parse(fa.URL)
	if err != nil || u.Host == "" {
		return nil, errors.New("forward auth: the URL has no host")
	}
	ip, pin, err := fwdTarget(fa.URL, orgNames)
	if err != nil {
		return nil, err
	}
	if pin != "" && !slices.Contains(approved, pin) {
		_, at, _ := strings.Cut(pin, "@")
		return nil, fmt.Errorf("forward auth to %s (%s) needs a server admin's approval", at, strings.ToLower(u.Hostname()))
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	names := fa.CopyHeaders
	if len(names) == 0 {
		names = defaultCopyHeaders
	}
	// Like the directive: delete each copy header unconditionally (a client
	// must not smuggle its own), then set it only when the provider sent one
	// (Caddy leaves an unknown placeholder as literal text).
	good := []route{{"handle": []route{{"handler": "vars"}}}}
	var seen []string
	for _, n := range names {
		n = http.CanonicalHeaderKey(n)
		if slices.Contains(seen, n) {
			continue
		}
		seen = append(seen, n)
		ph := "{http.reverse_proxy.header." + n + "}"
		good = append(good,
			route{"handle": []route{{"handler": "headers", "request": route{"delete": []string{n}}}}},
			route{
				"match": []route{{"not": []route{{"vars": route{ph: []string{""}}}}}},
				"handle": []route{{
					"handler": "headers", "request": route{"set": route{n: []string{ph}}},
				}},
			})
	}
	// The URI always carries a query, even an empty one: Caddy keeps the
	// client's own query on a rewrite that names none.
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	dial, host := net.JoinHostPort(u.Hostname(), port), "{http.reverse_proxy.upstream.hostport}"
	pinned := ip.IsValid()
	if pinned {
		dial, host = net.JoinHostPort(ip.String(), port), u.Host
	}
	rp := route{
		"handler":   "reverse_proxy",
		"upstreams": []route{{"dial": dial}},
		// The rewrite to GET drops the request body; the URI is always set
		// so the client's own path and query never reach the provider.
		"rewrite": route{"method": "GET", "uri": path + "?" + u.RawQuery},
		"headers": route{"request": route{
			"delete": []string{"X-Original-Url", "X-Original-Method"},
			"set": route{
				"Host":               []string{host},
				"X-Forwarded-Method": []string{"{http.request.method}"},
				"X-Forwarded-Uri":    []string{"{http.request.uri}"},
				"X-Forwarded-Host":   []string{"{http.request.host}"},
			},
		}},
		"handle_response": []route{
			{"match": route{"status_code": []int{2}}, "routes": good},
			{"routes": []route{{"handle": []route{{"handler": "copy_response"}}}}},
		},
	}
	if u.Scheme == "https" {
		tls := route{}
		if pinned {
			tls["server_name"] = u.Hostname()
		}
		rp["transport"] = route{"protocol": "http", "tls": tls}
	}
	return []route{rp}, nil
}
