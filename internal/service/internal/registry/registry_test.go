package registry

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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

// The version label is read through an index to the platform's config.
func TestVersionLabel(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/app/manifests/1":
			_, _ = w.Write([]byte(`{"manifests":[{"digest":"sha256:arm","platform":{"os":"linux","architecture":"arm64"}},{"digest":"sha256:amd","platform":{"os":"linux","architecture":"amd64"}}]}`))
		case "/v2/app/manifests/sha256:amd":
			_, _ = w.Write([]byte(`{"config":{"digest":"sha256:cfg"}}`))
		case "/v2/app/blobs/sha256:cfg":
			_, _ = w.Write([]byte(`{"config":{"Labels":{"org.opencontainers.image.version":" 3.4.2 "}}}`))
		case "/v2/long/manifests/1":
			_, _ = w.Write([]byte(`{"config":{"digest":"sha256:long"}}`))
		case "/v2/long/blobs/sha256:long":
			_, _ = w.Write([]byte(`{"config":{"Labels":{"org.opencontainers.image.version":"` + strings.Repeat("é", 100) + `"}}}`))
		case "/v2/bare/manifests/1":
			_, _ = w.Write([]byte(`{"config":{"digest":"sha256:none"}}`))
		case "/v2/bare/blobs/sha256:none":
			_, _ = w.Write([]byte(`{"config":{}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	old := HTTP
	HTTP = srv.Client()
	t.Cleanup(func() { HTTP = old })
	host := strings.TrimPrefix(srv.URL, "https://")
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
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/app/manifests/1": // the tag now points at B
			_, _ = w.Write([]byte(`{"config":{"digest":"sha256:cfgB"}}`))
		case "/v2/app/manifests/sha256:A":
			_, _ = w.Write([]byte(`{"config":{"digest":"sha256:cfgA"}}`))
		case "/v2/app/blobs/sha256:cfgA":
			_, _ = w.Write([]byte(`{"config":{"Labels":{"org.opencontainers.image.version":"A"}}}`))
		case "/v2/app/blobs/sha256:cfgB":
			_, _ = w.Write([]byte(`{"config":{"Labels":{"org.opencontainers.image.version":"B"}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	old := HTTP
	HTTP = srv.Client()
	t.Cleanup(func() { HTTP = old })
	host := strings.TrimPrefix(srv.URL, "https://")
	if v, err := VersionLabel(context.Background(), host+"/app:1@sha256:A", "", "", "amd64"); err != nil || v != "A" {
		t.Fatalf("label = %q, %v", v, err)
	}
}

// Label reads any label, untrimmed, by the same route as VersionLabel.
func TestLabel(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/app/manifests/1":
			_, _ = w.Write([]byte(`{"config":{"digest":"sha256:cfg"}}`))
		case "/v2/app/blobs/sha256:cfg":
			_, _ = w.Write([]byte(`{"config":{"Labels":{"x.y":" a ","org.opencontainers.image.version":" 1 "}}}`))
		case "/v2/huge/manifests/1":
			_, _ = w.Write([]byte(`{"config":{"digest":"sha256:big"}}`))
		case "/v2/huge/blobs/sha256:big":
			_, _ = w.Write([]byte(`{"config":{"Labels":{"x.y":"` + strings.Repeat("a", configBlobMax) + `"}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	old := HTTP
	HTTP = srv.Client()
	t.Cleanup(func() { HTTP = old })
	host := strings.TrimPrefix(srv.URL, "https://")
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
