package service

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"

	"github.com/FyrmForge/stackr/internal/service/internal/connectors/adapter"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/example"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	"github.com/FyrmForge/stackr/internal/service/internal/imgcopy"
)

// ConnectorSeams stand in for what an install reaches outside stackr: the
// outside registry (its tag lookup, its manifest and the image copy) and the
// connector's own answers. They are for tests of the screens
// (servicetest.Connectors); production never sets them.
type ConnectorSeams struct {
	Resolve func(ctx context.Context, ref, user, pass string) (string, error)
	Read    func(ctx context.Context, ref, user, pass, arch string, builtin func(string) bool) (*extmanifest.Manifest, error)
	Copy    func(ctx context.Context, src, dst string, auth authn.Authenticator, rt http.RoundTripper, platforms []string) (imgcopy.Result, error)
	Dial    func(ctx context.Context, ip string, port int, method, path string, body []byte) (int, string, []byte, error)
	Wait    time.Duration
	Poll    time.Duration
}

// SetConnectorSeams installs s. Call it before the first request.
func (o *Orchestrator) SetConnectorSeams(s ConnectorSeams) {
	o.xinst.resolve, o.xinst.read = s.Resolve, s.Read
	o.xinst.wait, o.xinst.poll = s.Wait, s.Poll
	o.xconn.dial = s.Dial
	o.xconn.api = nil // no real listener to wait for in a test
	if s.Copy != nil {
		o.regs.WithBase("http://127.0.0.1:1").WithCopier(s.Copy)
	}
}

// ExampleConnectorManifest is the manifest text of the example connector.
func ExampleConnectorManifest() []byte { return example.Manifest }

// ExampleConnectorDial answers a started connector's calls with the example
// connector, in process.
func ExampleConnectorDial() func(ctx context.Context, ip string, port int, method, path string, body []byte) (int, string, []byte, error) {
	h := adapter.Serve(example.New(nil))
	return func(_ context.Context, _ string, _ int, method, path string, body []byte) (int, string, []byte, error) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, path, bytes.NewReader(body)))
		return rec.Code, "", rec.Body.Bytes(), nil
	}
}
