// Package registry asks a container registry what is behind a tag and which
// tags exist. Credentials are parameters; which image to ask about, and what
// an answer means, is the caller's. One call per image: the caller dedupes.
package registry

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"golang.org/x/mod/semver"
)

// The full set docker pull negotiates. Anything less and a multi-arch image
// answers with a per-arch digest that never matches what docker recorded
// locally: a permanent phantom "update available". So Digest is the index
// digest, arch-blind (DECIDE 6).
const acceptManifests = "application/vnd.docker.distribution.manifest.list.v2+json, " +
	"application/vnd.oci.image.index.v1+json, " +
	"application/vnd.docker.distribution.manifest.v2+json, " +
	"application/vnd.oci.image.manifest.v1+json"

// HTTP serves every call here; tests swap it. It dials public addresses only,
// checked on the address actually connected to (DNS rebinding, redirects and
// token realms cannot reach the panel's network), except the host a caller
// names with Allowing (the panel's own registry).
var HTTP = newClient()

type allowKey struct{}

// Allowing marks host (no port) as dialable even when private: the panel's
// own registry, which an admin put there.
func Allowing(ctx context.Context, host string) context.Context {
	return context.WithValue(ctx, allowKey{}, strings.ToLower(host))
}

// ErrNotPublic is the guarded dial refusing an address that is not public.
var ErrNotPublic = errors.New("registry: host is not a public address")

var (
	cgnat     = netip.MustParsePrefix("100.64.0.0/10")
	siteLocal = netip.MustParsePrefix("fec0::/10") // deprecated, still routed on some networks
)

func publicIP(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsGlobalUnicast() && !a.IsPrivate() && !cgnat.Contains(a) && !siteLocal.Contains(a)
}

// checkRedirect follows a redirect to an https address only (the one
// exception: a plain http registry that stays on its own host), and never
// carries the login to another host. The blob of an image often sits on a
// CDN host, so another host over https is fine without it.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("registry: too many redirects")
	}
	prev := via[len(via)-1].URL
	same := strings.EqualFold(prev.Host, req.URL.Host)
	if req.URL.Scheme != "https" && (!same || req.URL.Scheme != prev.Scheme) {
		return errors.New("registry: redirected to a plain http address")
	}
	if !same {
		req.Header.Del("Authorization")
	}
	return nil
}

func newClient() *http.Client {
	guarded := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil || !publicIP(ap.Addr()) {
			return ErrNotPublic
		}
		return nil
	}}
	open := &net.Dialer{Timeout: 10 * time.Second}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if h, _, err := net.SplitHostPort(addr); err == nil {
				if a, _ := ctx.Value(allowKey{}).(string); a != "" && strings.EqualFold(h, a) {
					return open.DialContext(ctx, network, addr)
				}
			}
			return guarded.DialContext(ctx, network, addr)
		},
		TLSHandshakeTimeout: 10 * time.Second,
	}
	return &http.Client{Timeout: 15 * time.Second, Transport: tr, CheckRedirect: checkRedirect}
}

// Typed failures, so a caller never reads an error as "no update".
var (
	ErrBadRef       = errors.New("registry: not a watchable image ref")
	ErrUnauthorized = errors.New("registry: unauthorized")
	ErrNotFound     = errors.New("registry: no such repository or tag")
)

// RateLimited is a 429. RetryAfter is zero when the registry did not say.
type RateLimited struct{ RetryAfter time.Duration }

func (e RateLimited) Error() string {
	return "registry: rate limited, retry after " + e.RetryAfter.String()
}

// ParseRef splits an image reference into registry host, repository path and
// tag. Digest-pinned refs (name@sha256:…) return ok=false: nothing to watch.
func ParseRef(ref string) (host, repoPath, tag string, ok bool) {
	if ref == "" || strings.Contains(ref, "@") {
		return "", "", "", false
	}
	host, rest := "registry-1.docker.io", ref
	if i := strings.Index(ref, "/"); i > 0 {
		// a first segment with a dot or colon, or "localhost", is a host
		if first := ref[:i]; strings.ContainsAny(first, ".:") || first == "localhost" {
			host, rest = first, ref[i+1:]
		}
	}
	if host == "docker.io" || host == "index.docker.io" {
		host = "registry-1.docker.io"
	}
	tag = "latest"
	if i := strings.LastIndex(rest, ":"); i >= 0 {
		rest, tag = rest[:i], rest[i+1:]
	}
	if host == "registry-1.docker.io" && !strings.Contains(rest, "/") {
		rest = "library/" + rest
	}
	if rest == "" || tag == "" {
		return "", "", "", false
	}
	return host, rest, tag, true
}

// ValidRef: ref is an image reference by Docker's grammar that ParseRef can
// look up (a name and tag, no digest).
func ValidRef(ref string) bool {
	if _, err := name.ParseReference(ref); err != nil {
		return false
	}
	_, _, _, ok := ParseRef(ref)
	return ok
}

// ValidTagPolicy: policy is "" or a tag policy Constraint reads, with an
// optional "semver" in front.
func ValidTagPolicy(policy string) bool {
	_, err := Constraint(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(policy), "semver")))
	return err == nil
}

// Constraint is a tag policy's version rule (DECIDE 32) as a match on
// "v"-prefixed semver: ^1.2, ~1.2, 1 or 1.2 (prefix), * or "" (any).
func Constraint(c string) (func(string) bool, error) {
	if c == "" || c == "*" {
		return func(string) bool { return true }, nil
	}
	op := c[0]
	if op == '^' || op == '~' {
		c = c[1:]
	}
	base := "v" + strings.TrimPrefix(c, "v")
	if !semver.IsValid(base) {
		return nil, fmt.Errorf("tag policy: %q is not a version", c)
	}
	switch op {
	case '^':
		return func(v string) bool { return semver.Major(v) == semver.Major(base) && semver.Compare(v, base) >= 0 }, nil
	case '~':
		return func(v string) bool {
			return semver.MajorMinor(v) == semver.MajorMinor(base) && semver.Compare(v, base) >= 0
		}, nil
	}
	parts := strings.Count(base, ".")
	return func(v string) bool {
		switch parts {
		case 0:
			return semver.Major(v) == base
		case 1:
			return semver.MajorMinor(v) == base
		}
		return semver.Compare(v, base) == 0
	}, nil
}

// Digest returns the registry's current manifest digest for ref, via a HEAD
// that does not count toward Docker Hub pull limits. user/pass may be empty.
func Digest(ctx context.Context, ref, user, pass string) (string, error) {
	host, repoPath, tag, ok := ParseRef(ref)
	if !ok {
		return "", fmt.Errorf("%w: %q", ErrBadRef, ref)
	}
	resp, err := do(ctx, http.MethodHead, "https://"+host+"/v2/"+repoPath+"/manifests/"+tag, repoPath, user, pass)
	if err != nil {
		return "", err
	}
	_ = resp.Body.Close() // HEAD: headers are the payload
	dg := resp.Header.Get("Docker-Content-Digest")
	if dg == "" {
		return "", fmt.Errorf("registry %s: no digest header for %s:%s", host, repoPath, tag)
	}
	return dg, nil
}

// Tags lists every tag of ref's repository (ref's own tag is ignored),
// following Link pagination.
// ponytail: no page cap; add one if a registry ever loops its Link header.
func Tags(ctx context.Context, ref, user, pass string) ([]string, error) {
	host, repoPath, _, ok := ParseRef(ref)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrBadRef, ref)
	}
	next, _ := url.Parse("https://" + host + "/v2/" + repoPath + "/tags/list?n=1000")
	var tags []string
	for next != nil {
		resp, err := do(ctx, http.MethodGet, next.String(), repoPath, user, pass)
		if err != nil {
			return nil, err
		}
		var body struct {
			Tags []string `json:"tags"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&body)
		_ = resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("registry %s: tag list: %w", host, err)
		}
		tags = append(tags, body.Tags...)
		link := nextLink(resp.Header.Get("Link"))
		if link == "" {
			break
		}
		if next, err = resp.Request.URL.Parse(link); err != nil { // keeps a plain http fallback
			return nil, err
		}
	}
	return tags, nil
}

// nextLink pulls the target out of `<url>; rel="next"`.
func nextLink(h string) string {
	for _, part := range strings.Split(h, ",") {
		target, params, ok := strings.Cut(part, ";")
		if ok && strings.Contains(params, `rel="next"`) {
			return strings.Trim(strings.TrimSpace(target), "<>")
		}
	}
	return ""
}

// do sends one request, answering a 401 challenge (bearer token exchange or
// basic) once, and maps the status to a typed error. The caller closes the
// body of a returned response.
func do(ctx context.Context, method, rawURL, repoPath, user, pass string) (*http.Response, error) {
	send := func(authz string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", acceptManifests)
		if authz != "" {
			req.Header.Set("Authorization", authz)
		}
		return HTTP.Do(req)
	}
	resp, err := send("")
	if err != nil && ctx.Err() == nil && plainOK(rawURL) {
		rawURL = "http" + strings.TrimPrefix(rawURL, "https")
		resp, err = send("")
	}
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		_ = resp.Body.Close()
		scheme, params := parseChallenge(resp.Header.Get("Www-Authenticate"))
		var authz string
		switch {
		case scheme == "bearer":
			tok, err := token(ctx, params, repoPath, user, pass)
			if err != nil {
				return nil, err
			}
			authz = "Bearer " + tok
		case scheme == "basic" && user != "":
			authz = "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
		default:
			return nil, ErrUnauthorized
		}
		if resp, err = send(authz); err != nil {
			return nil, err
		}
	}
	if err := statusErr(resp); err != nil {
		_ = resp.Body.Close()
		return nil, err
	}
	return resp, nil
}

// plainOK is the scheme rule imports follow (go-containerregistry's): a
// registry on localhost, a loopback or private address, or a .local name may
// answer plain http once https fails. Any other registry is https only.
func plainOK(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" {
		return false
	}
	r, err := name.NewRegistry(u.Host)
	return err == nil && r.Scheme() == "http"
}

func statusErr(resp *http.Response) error {
	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return ErrUnauthorized
	case http.StatusNotFound:
		return ErrNotFound
	case http.StatusTooManyRequests:
		secs, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		return RateLimited{RetryAfter: time.Duration(secs) * time.Second}
	}
	return fmt.Errorf("registry %s: %s", resp.Request.URL.Host, resp.Status)
}

// token runs the bearer-challenge flow: GET realm?service=&scope= with
// optional basic auth (anonymous works for public Hub/ghcr images).
func token(ctx context.Context, params map[string]string, repoPath, user, pass string) (string, error) {
	realm := params["realm"]
	if realm == "" {
		return "", fmt.Errorf("bearer challenge without realm")
	}
	// The realm gets the org's credentials: https only (the dial guard keeps
	// it public), unless it is the allowed panel host.
	ru, perr := url.Parse(realm)
	if perr != nil || ru.Hostname() == "" {
		return "", fmt.Errorf("bearer challenge: bad realm")
	}
	if a, _ := ctx.Value(allowKey{}).(string); ru.Scheme != "https" && (a == "" || !strings.EqualFold(ru.Hostname(), a)) {
		return "", fmt.Errorf("bearer challenge: realm must be https")
	}
	q := url.Values{}
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	scope := params["scope"]
	if scope == "" {
		scope = "repository:" + repoPath + ":pull"
	}
	q.Set("scope", scope)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm+"?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	if user != "" {
		req.SetBasicAuth(user, pass)
	}
	resp, err := HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := statusErr(resp); err != nil {
		return "", err
	}
	var body struct {
		Token       string `json:"token"`        // Hub
		AccessToken string `json:"access_token"` // ghcr and friends
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return "", err
	}
	switch {
	case body.Token != "":
		return body.Token, nil
	case body.AccessToken != "":
		return body.AccessToken, nil
	}
	return "", fmt.Errorf("token endpoint %s: empty token", realm)
}

// parseChallenge splits `Bearer realm="…",service="…"` into scheme + params.
func parseChallenge(h string) (string, map[string]string) {
	scheme, rest, _ := strings.Cut(strings.TrimSpace(h), " ")
	params := map[string]string{}
	for _, part := range strings.Split(rest, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		params[strings.ToLower(k)] = strings.Trim(v, `"`)
	}
	return strings.ToLower(scheme), params
}

// VersionLabelKey is the OCI label an image names its version in.
const VersionLabelKey = "org.opencontainers.image.version"

// VersionLabel reads the version label of what ref points at, "" when the
// image has none, trimmed and cut to 64 runes. See Label for how it reads.
func VersionLabel(ctx context.Context, ref, user, pass, arch string) (string, error) {
	v, err := Label(ctx, ref, VersionLabelKey, user, pass, arch)
	if err != nil {
		return "", err
	}
	v = strings.TrimSpace(v)
	if r := []rune(v); len(r) > 64 {
		v = string(r[:64])
	}
	return v, nil
}

// labelTimeout bounds one whole Label read, the token round trip included.
const labelTimeout = 30 * time.Second

// configBlobMax caps the image config blob Label reads.
const configBlobMax = 8 << 20

// Label reads one label of what ref points at, "" when the image has none.
// Only the manifest and the config blob are fetched, over HTTP, nothing is
// pulled or run. A ref "repo:tag@sha256:..." is read by that digest, never by
// the tag, so a tag that moved cannot give another image's label. A multi-arch index is read at its linux/arch entry.
// The value is returned as the image holds it: the caller caps and checks it.
// ponytail: the caller passes the arch (the panel's own); a tile pinned to
// another node's platform reads the panel's, whose label rarely differs.
// ErrDigestMismatch is content a registry sent that is not what its digest says.
var ErrDigestMismatch = errors.New("the registry sent content that does not match its digest")

// Label is one label of the image config at ref ("" when it has none).
func Label(ctx context.Context, ref, key, user, pass, arch string) (string, error) {
	l, err := Labels(ctx, ref, user, pass, arch)
	return l[key], err
}

// Labels are all the labels of the image config at ref, for one platform.
func Labels(ctx context.Context, ref, user, pass, arch string) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, labelTimeout)
	defer cancel()
	ref, dig, _ := strings.Cut(ref, "@")
	host, repoPath, tag, ok := ParseRef(ref)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrBadRef, ref)
	}
	if dig != "" {
		tag = dig
	}
	base := "https://" + host + "/v2/" + repoPath
	// want is the digest the body must have ("" = none to check)
	get := func(kind, id, want string, v any) error {
		resp, err := do(ctx, http.MethodGet, base+"/"+kind+"/"+id, repoPath, user, pass)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(io.LimitReader(resp.Body, configBlobMax+1))
		if err != nil {
			return err
		}
		if len(body) > configBlobMax {
			return fmt.Errorf("registry %s: %s %s is too large", host, kind, id)
		}
		if want != "" {
			if sum := sha256.Sum256(body); want != "sha256:"+hex.EncodeToString(sum[:]) {
				return ErrDigestMismatch
			}
		}
		return json.Unmarshal(body, v)
	}
	type manifest struct {
		Manifests []struct {
			Digest   string `json:"digest"`
			Platform struct {
				OS   string `json:"os"`
				Arch string `json:"architecture"`
			} `json:"platform"`
		} `json:"manifests"`
		Config struct {
			Digest string `json:"digest"`
		} `json:"config"`
	}
	var m manifest
	if err := get("manifests", tag, dig, &m); err != nil {
		return nil, err
	}
	if len(m.Manifests) > 0 { // an index: the entry of this platform
		pick := ""
		for _, e := range m.Manifests {
			if e.Platform.OS == "linux" && e.Platform.Arch == arch {
				pick = e.Digest
				break
			}
		}
		if pick == "" {
			return nil, fmt.Errorf("registry %s: %s:%s has no linux/%s image", host, repoPath, tag, arch)
		}
		m = manifest{}
		if err := get("manifests", pick, pick, &m); err != nil {
			return nil, err
		}
	}
	if m.Config.Digest == "" {
		return nil, fmt.Errorf("registry %s: %s:%s has no config", host, repoPath, tag)
	}
	var cfg struct {
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"config"`
	}
	if err := get("blobs", m.Config.Digest, m.Config.Digest, &cfg); err != nil {
		return nil, err
	}
	return cfg.Config.Labels, nil
}
