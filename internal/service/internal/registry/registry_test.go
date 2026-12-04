package registry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseRef(t *testing.T) {
	for _, c := range []struct {
		ref, host, repo, tag string
		ok                   bool
	}{
		{"nginx", "registry-1.docker.io", "library/nginx", "latest", true},
		{"docker.io/nginx", "registry-1.docker.io", "library/nginx", "latest", true},
		{"nginx:1.27", "registry-1.docker.io", "library/nginx", "1.27", true},
		{"ghcr.io/acme/api:v2", "ghcr.io", "acme/api", "v2", true},
		{"localhost:5000/app", "localhost:5000", "app", "latest", true},
		{"x@sha256:abc", "", "", "", false},
		{"", "", "", "", false},
	} {
		host, repo, tag, ok := ParseRef(c.ref)
		if host != c.host || repo != c.repo || tag != c.tag || ok != c.ok {
			t.Errorf("ParseRef(%q) = %q %q %q %v", c.ref, host, repo, tag, ok)
		}
	}
}

func TestParseChallenge(t *testing.T) {
	s, p := parseChallenge(`Bearer realm="https://auth.docker.io/token",service="registry.docker.io"`)
	if s != "bearer" || p["realm"] != "https://auth.docker.io/token" || p["service"] != "registry.docker.io" {
		t.Errorf("bearer: %q %v", s, p)
	}
	if s, _ := parseChallenge(`Basic realm="x"`); s != "basic" {
		t.Errorf("basic: %q", s)
	}
}

// fakeRegistry answers like Docker Hub does (recorded shapes): anonymous
// manifest requests get a bearer challenge, the token endpoint hands out a
// token, and "priv" wants basic auth.
func fakeRegistry(t *testing.T) string {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			if r.URL.Query().Get("scope") != "repository:app:pull" {
				http.Error(w, "bad scope", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"token":"tok","expires_in":300}`))
			return
		case strings.HasPrefix(r.URL.Path, "/v2/priv/"):
			if u, p, ok := r.BasicAuth(); !ok || u != "u" || p != "p" {
				w.Header().Set("Www-Authenticate", `Basic realm="reg"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		case r.URL.Path == "/v2/limited/manifests/1":
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		case r.Header.Get("Authorization") != "Bearer tok":
			w.Header().Set("Www-Authenticate", `Bearer realm="`+srv.URL+`/token",service="fake"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v2/app/manifests/1", "/v2/priv/manifests/1":
			if !strings.Contains(r.Header.Get("Accept"), "image.index") {
				http.Error(w, "index not accepted", http.StatusBadRequest)
				return
			}
			w.Header().Set("Docker-Content-Digest", "sha256:index")
		case "/v2/app/tags/list":
			if r.URL.Query().Get("last") == "" {
				w.Header().Set("Link", `</v2/app/tags/list?last=b&n=2>; rel="next"`)
				_, _ = w.Write([]byte(`{"name":"app","tags":["a","b"]}`))
			} else {
				_, _ = w.Write([]byte(`{"name":"app","tags":["c"]}`))
			}
		default:
			http.Error(w, `{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	old := HTTP
	HTTP = srv.Client()
	t.Cleanup(func() { HTTP = old })
	return strings.TrimPrefix(srv.URL, "https://")
}

func TestDigestAndTags(t *testing.T) {
	host := fakeRegistry(t)
	ctx := context.Background()

	if dg, err := Digest(ctx, host+"/app:1", "", ""); err != nil || dg != "sha256:index" {
		t.Fatalf("bearer digest: %q %v", dg, err)
	}
	if dg, err := Digest(ctx, host+"/priv:1", "u", "p"); err != nil || dg != "sha256:index" {
		t.Fatalf("basic digest: %q %v", dg, err)
	}
	if _, err := Digest(ctx, host+"/priv:1", "", ""); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("basic without creds: %v", err)
	}
	if _, err := Digest(ctx, host+"/app:gone", "", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing tag: %v", err)
	}
	var rl RateLimited
	if _, err := Digest(ctx, host+"/limited:1", "", ""); !errors.As(err, &rl) || rl.RetryAfter != 7*time.Second {
		t.Fatalf("rate limit: %v", err)
	}
	if _, err := Digest(ctx, "x@sha256:1", "", ""); !errors.Is(err, ErrBadRef) {
		t.Fatalf("pinned ref: %v", err)
	}
	tags, err := Tags(ctx, host+"/app", "", "")
	if err != nil || !slices.Equal(tags, []string{"a", "b", "c"}) {
		t.Fatalf("tags: %v %v", tags, err)
	}
}

// A registry on a private or loopback address that speaks plain http is
// watched like imports reach it; a public host is never tried over http.
func TestPlainHTTPPrivateRegistry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/app/manifests/1":
			w.Header().Set("Docker-Content-Digest", "sha256:plain")
		case "/v2/app/tags/list":
			if r.URL.Query().Get("last") == "" {
				w.Header().Set("Link", `</v2/app/tags/list?last=a>; rel="next"`)
				_, _ = w.Write([]byte(`{"tags":["a"]}`))
			} else {
				_, _ = w.Write([]byte(`{"tags":["b"]}`))
			}
		}
	}))
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	if d, err := Digest(Allowing(context.Background(), "127.0.0.1"), host+"/app:1", "", ""); err != nil || d != "sha256:plain" {
		t.Errorf("digest = %q, %v", d, err)
	}
	if tags, err := Tags(Allowing(context.Background(), "127.0.0.1"), host+"/app:1", "", ""); err != nil || strings.Join(tags, ",") != "a,b" {
		t.Errorf("tags = %v, %v", tags, err)
	}
	if plainOK("https://ghcr.io/v2/x/manifests/1") || !plainOK("https://192.168.1.5:5000/v2/x/manifests/1") {
		t.Error("plainOK: public must be https only, private may fall back")
	}
}

// The default client refuses a private address, a registry host or a token
// realm alike, unless the caller allowed that host; a realm must be https.
func TestGuard(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Docker-Content-Digest", "sha256:x")
	}))
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://") // 127.0.0.1:port
	old := HTTP
	HTTP = newClient()
	t.Cleanup(func() { HTTP = old })
	ctx := context.Background()
	if _, err := Digest(ctx, host+"/app:1", "", ""); err == nil {
		t.Fatal("private registry dialled")
	}
	if d, err := Digest(Allowing(ctx, "127.0.0.1"), host+"/app:1", "", ""); err != nil || d != "sha256:x" {
		t.Fatalf("allowed host: %q %v", d, err)
	}
	if _, err := token(ctx, map[string]string{"realm": srv.URL + "/token"}, "app", "u", "p"); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("http realm: %v", err)
	}
	if _, err := token(ctx, map[string]string{"realm": "https://127.0.0.1:1/token"}, "app", "u", "p"); err == nil {
		t.Fatal("private realm dialled")
	}
}

// sum is the sha256 digest of body.
func sum(body string) string {
	h := sha256.Sum256([]byte(body))
	return "sha256:" + hex.EncodeToString(h[:])
}

// fakeFiles serves the given bodies at their paths (TLS) and returns its host.
func fakeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(b))
	}))
	t.Cleanup(srv.Close)
	old := HTTP
	HTTP = srv.Client()
	t.Cleanup(func() { HTTP = old })
	return strings.TrimPrefix(srv.URL, "https://")
}

// imageFiles is an image of one config: the files of its config blob and
// manifest, and the manifest's digest.
func imageFiles(repo, cfg string) (files map[string]string, manifestDigest string) {
	c := sum(cfg)
	m := `{"config":{"digest":"` + c + `"}}`
	return map[string]string{"/v2/" + repo + "/blobs/" + c: cfg, "/v2/" + repo + "/manifests/" + sum(m): m, "/v2/" + repo + "/manifests/1": m}, sum(m)
}

// The version label is read through an index to the platform's config.
func TestVersionLabel(t *testing.T) {
	cfg := `{"config":{"Labels":{"org.opencontainers.image.version":" 3.4.2 "}}}`
	amd := `{"config":{"digest":"` + sum(cfg) + `"}}`
	idx := `{"manifests":[{"digest":"sha256:arm","platform":{"os":"linux","architecture":"arm64"}},{"digest":"` + sum(amd) + `","platform":{"os":"linux","architecture":"amd64"}}]}`
	files := map[string]string{
		"/v2/app/manifests/1": idx, "/v2/app/manifests/" + sum(amd): amd, "/v2/app/blobs/" + sum(cfg): cfg,
	}
	for k, v := range func() map[string]string {
		f, _ := imageFiles("long", `{"config":{"Labels":{"org.opencontainers.image.version":"`+strings.Repeat("é", 100)+`"}}}`)
		return f
	}() {
		files[k] = v
	}
	bare, _ := imageFiles("bare", `{"config":{}}`)
	for k, v := range bare {
		files[k] = v
	}
	host := fakeFiles(t, files)
	ctx := context.Background()
	if v, err := VersionLabel(ctx, host+"/app:1", "", "", "amd64"); err != nil || v != "3.4.2" {
		t.Fatalf("label = %q, %v", v, err)
	}
	if v, err := VersionLabel(ctx, host+"/long:1", "", "", "amd64"); err != nil || v != strings.Repeat("é", 64) {
		t.Fatalf("long label = %q, %v", v, err)
	}
	if v, err := VersionLabel(ctx, host+"/bare:1", "", "", "amd64"); err != nil || v != "" {
		t.Fatalf("no label = %q, %v", v, err)
	}
	if _, err := VersionLabel(ctx, host+"/app:1", "", "", "riscv64"); err == nil {
		t.Fatal("a platform the index lacks must fail")
	}
}

// With a digest the label is read from it, not from the tag, which may have
// moved to another image since the digest was resolved.
func TestVersionLabelByDigest(t *testing.T) {
	filesA, digA := imageFiles("app", `{"config":{"Labels":{"org.opencontainers.image.version":"A"}}}`)
	filesB, _ := imageFiles("app", `{"config":{"Labels":{"org.opencontainers.image.version":"B"}}}`)
	files := filesB // the tag now points at B
	for k, v := range filesA {
		if !strings.HasSuffix(k, "/manifests/1") {
			files[k] = v
		}
	}
	host := fakeFiles(t, files)
	if v, err := VersionLabel(context.Background(), host+"/app:1@"+digA, "", "", "amd64"); err != nil || v != "A" {
		t.Fatalf("label = %q, %v", v, err)
	}
}

// Label refuses content that is not what its digest says, at the manifest
// asked by digest, at the platform manifest of an index and at the config.
func TestLabelChecksDigests(t *testing.T) {
	cfg := `{"config":{"Labels":{"x.y":"good"}}}`
	evil := `{"config":{"Labels":{"x.y":"evil"}}}`
	man := `{"config":{"digest":"` + sum(cfg) + `"}}`
	evilMan := `{"config":{"digest":"` + sum(evil) + `"}}`
	idx := `{"manifests":[{"digest":"` + sum(man) + `","platform":{"os":"linux","architecture":"amd64"}}]}`
	ctx := context.Background()
	good := map[string]string{
		"/v2/app/manifests/" + sum(man): man, "/v2/app/blobs/" + sum(cfg): cfg,
		"/v2/app/manifests/" + sum(idx): idx, "/v2/app/manifests/idx": idx,
	}
	host := fakeFiles(t, good)
	for _, ref := range []string{"/app:1@" + sum(man), "/app:1@" + sum(idx), "/app:idx"} {
		if v, err := Label(ctx, host+ref, "x.y", "", "", "amd64"); err != nil || v != "good" {
			t.Errorf("%s: %q %v", ref, v, err)
		}
	}
	for name, c := range map[string]struct {
		change map[string]string
		ref    string
	}{
		"top manifest by digest": {map[string]string{"/v2/app/manifests/" + sum(man): evilMan, "/v2/app/blobs/" + sum(evil): evil}, "/app:1@" + sum(man)},
		"index by digest":        {map[string]string{"/v2/app/manifests/" + sum(idx): strings.Replace(idx, "amd64", "amd64 ", 1)}, "/app:1@" + sum(idx)},
		"platform manifest":      {map[string]string{"/v2/app/manifests/" + sum(man): evilMan, "/v2/app/blobs/" + sum(evil): evil}, "/app:idx"},
		"config blob":            {map[string]string{"/v2/app/blobs/" + sum(cfg): evil}, "/app:1@" + sum(man)},
	} {
		bad := map[string]string{}
		for k, v := range good {
			bad[k] = v
		}
		for k, v := range c.change {
			bad[k] = v
		}
		host := fakeFiles(t, bad)
		if v, err := Label(ctx, host+c.ref, "x.y", "", "", "amd64"); !errors.Is(err, ErrDigestMismatch) || v != "" {
			t.Errorf("%s: %q %v", name, v, err)
		}
	}
}

// Label reads any label, untrimmed, by the same route as VersionLabel.
func TestLabel(t *testing.T) {
	files, _ := imageFiles("app", `{"config":{"Labels":{"x.y":" a ","org.opencontainers.image.version":" 1 "}}}`)
	huge, _ := imageFiles("huge", `{"config":{"Labels":{"x.y":"`+strings.Repeat("a", configBlobMax)+`"}}}`)
	for k, v := range huge {
		files[k] = v
	}
	host := fakeFiles(t, files)
	ctx := context.Background()
	if v, err := Label(ctx, host+"/app:1", "x.y", "", "", "amd64"); err != nil || v != " a " {
		t.Fatalf("label = %q, %v", v, err)
	}
	if v, err := Label(ctx, host+"/app:1", "none", "", "", "amd64"); err != nil || v != "" {
		t.Fatalf("missing label = %q, %v", v, err)
	}
	if _, err := Label(ctx, host+"/huge:1", "x.y", "", "", "amd64"); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("huge config: %v", err)
	}
}

func TestCheckRedirect(t *testing.T) {
	mk := func(u string) *http.Request {
		r, _ := http.NewRequest(http.MethodGet, u, nil)
		r.Header.Set("Authorization", "Basic x")
		return r
	}
	for name, c := range map[string]struct {
		from, to string
		ok, auth bool
	}{
		"https to http, same host":  {"https://reg.example/token", "http://reg.example/token", false, false},
		"https to http, other host": {"https://reg.example/v2", "http://cdn.example/blob", false, false},
		"https to https, same host": {"https://reg.example/a", "https://reg.example/b", true, true},
		"https to https, CDN host":  {"https://reg.example/blob", "https://cdn.example/blob", true, false},
		"plain private, same host":  {"http://10.0.0.5:5000/a", "http://10.0.0.5:5000/b", true, true},
		"plain private, other host": {"http://10.0.0.5:5000/a", "http://10.0.0.6/b", false, false},
		"plain private to https":    {"http://10.0.0.5:5000/a", "https://reg.example/b", true, false},
	} {
		to := mk(c.to)
		err := checkRedirect(to, []*http.Request{mk(c.from)})
		if (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
		if err == nil && (to.Header.Get("Authorization") != "") != c.auth {
			t.Errorf("%s: authorization kept = %v", name, !c.auth)
		}
	}
	if err := checkRedirect(mk("https://a/"), make([]*http.Request, 10)); err == nil {
		t.Error("ten redirects followed")
	}
}

func TestPublicIPExcludesSiteLocal(t *testing.T) {
	for a, want := range map[string]bool{"fec0::1": false, "feff::1": false, "2606:4700::1": true, "8.8.8.8": true, "100.64.0.1": false, "10.0.0.1": false} {
		if got := publicIP(netip.MustParseAddr(a)); got != want {
			t.Errorf("%s = %v", a, got)
		}
	}
}
