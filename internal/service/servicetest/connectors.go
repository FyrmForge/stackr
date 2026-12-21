package servicetest

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	"github.com/FyrmForge/stackr/internal/service/internal/imgcopy"
	lregistry "github.com/FyrmForge/stackr/internal/service/internal/registry"
)

// Connectors is the outside registry the install screens read from, and the
// example connector standing in for a started container.
type Connectors struct {
	mu        sync.Mutex
	manifests map[string][]byte // digest -> manifest text
	tags      map[string]string // image name with tag -> digest
	logins    []string          // user:password of every read and copy
	copies    int
	private   map[string]bool // image name with tag -> the login is refused
	sick      func(image string) bool
	onDial    func()
	onCopy    func()
}

// Connectors makes the fake outside world and wires the orchestrator to it.
func (e *Env) Connectors(t *testing.T) *Connectors {
	t.Helper()
	x := &Connectors{manifests: map[string][]byte{}, tags: map[string]string{}, private: map[string]bool{}}
	e.Docker.StrictNets, e.Docker.ListRuns, e.Docker.NetAddrs = true, true, true
	for i := 1; i <= 40; i++ {
		e.Docker.RunIDs = append(e.Docker.RunIDs, fmt.Sprintf("c%d", i))
	}
	answer := service.ExampleConnectorDial()
	e.Orch.SetConnectorSeams(service.ConnectorSeams{
		Wait: 300 * time.Millisecond, Poll: 5 * time.Millisecond,
		Resolve: func(_ context.Context, ref, user, pass string) (string, error) {
			x.mu.Lock()
			defer x.mu.Unlock()
			x.logins = append(x.logins, user+":"+pass)
			if x.private[ref] {
				return "", lregistry.ErrUnauthorized
			}
			d, ok := x.tags[ref]
			if !ok {
				return "", lregistry.ErrNotFound
			}
			return d, nil
		},
		Read: func(_ context.Context, ref, user, pass, arch string, builtin func(string) bool) (*extmanifest.Manifest, error) {
			x.mu.Lock()
			defer x.mu.Unlock()
			x.logins = append(x.logins, user+":"+pass)
			_, d, _ := strings.Cut(ref, "@")
			b, ok := x.manifests[d]
			if !ok {
				return nil, lregistry.ErrNotFound
			}
			return extmanifest.ParseWithLifecycle(b, builtin)
		},
		Copy: func(_ context.Context, src, _ string, auth authn.Authenticator, _ http.RoundTripper, p []string) (imgcopy.Result, error) {
			x.mu.Lock()
			on := x.onCopy
			x.mu.Unlock()
			if on != nil {
				on()
			}
			x.mu.Lock()
			defer x.mu.Unlock()
			x.copies++
			if auth != nil {
				if c, err := auth.Authorization(); err == nil {
					x.logins = append(x.logins, c.Username+":"+c.Password)
				}
			}
			_, d, _ := strings.Cut(src, "@")
			return imgcopy.Result{Digest: d, Platforms: p, Size: 5}, nil
		},
		Dial: func(_ context.Context, _ string, _ int, method, path string, body []byte) (int, string, []byte, error) {
			x.mu.Lock()
			sick, on := x.sick, x.onDial
			x.mu.Unlock()
			if on != nil {
				on()
			}
			if specs := e.Docker.Specs; sick != nil && len(specs) > 0 && sick(specs[len(specs)-1].Image) {
				return 503, "", nil, nil
			}
			return answer(context.Background(), "", 0, method, path, body)
		},
	})
	return x
}

// Digest is a made up image digest from one character.
func Digest(c string) string { return "sha256:" + strings.Repeat(c, 64) }

// Manifest is the example connector's manifest at a version, asking for
// exactly these permissions.
func Manifest(version string, perms ...string) []byte {
	s := string(service.ExampleConnectorManifest())
	s = strings.Replace(s, "version: 1.0.0", "version: "+version, 1)
	i, j := strings.Index(s, "permissions:\n"), strings.Index(s, "network:\n")
	var b strings.Builder
	b.WriteString("permissions:\n")
	for _, p := range perms {
		fmt.Fprintf(&b, "  - name: %s\n    reason: Because of %s.\n", p, p)
	}
	return []byte(s[:i] + b.String() + s[j:])
}

// OrgManifest is Manifest without the dns job: for an org level install that
// needs nothing more than the panel.
func OrgManifest(version string, perms ...string) []byte {
	s := string(Manifest(version, perms...))
	i, j := strings.Index(s, "jobs:\n"), strings.Index(s, "permissions:\n")
	return []byte(s[:i] + "jobs:\n  - panel_ui\n" + s[j:])
}

// Release makes name (with its tag) a published image with this manifest.
func (x *Connectors) Release(name, digest string, manifest []byte) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.tags[name] = digest
	x.manifests[digest] = manifest
}

// Logins is every registry login the fake saw, as user:password.
func (x *Connectors) Logins() []string {
	x.mu.Lock()
	defer x.mu.Unlock()
	return append([]string(nil), x.logins...)
}

// Copies is how many images were copied into the cluster registry.
func (x *Connectors) Copies() int {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.copies
}

// Private makes the registry refuse the login for name (with its tag).
func (x *Connectors) Private(name string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.private[name] = true
}

// Sick makes a started connector whose image the func accepts never answer
// its health check.
func (x *Connectors) Sick(f func(image string) bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.sick = f
}

// OnDial runs f at every call to a started connector, such as a health check:
// a test cuts the request there.
func (x *Connectors) OnDial(f func()) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.onDial = f
}

// OnCopy runs f at every image copy into the cluster registry: a test holds
// an install or update there.
func (x *Connectors) OnCopy(f func()) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.onCopy = f
}
