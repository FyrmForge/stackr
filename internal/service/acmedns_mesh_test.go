package service

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

// An ingress worker's DNS calls reach the controller's DNS handler on the
// mesh listener with its node cert; never without one, nor from a worker
// that is not an ingress node.
func TestMeshDNS(t *testing.T) {
	t.Parallel()
	o, own := renewRig(t)
	leaf, err := x509.ParseCertificate(own.Certificate[0])
	must(t, err)
	body, _ := json.Marshal(worker.DNSRequest{Zone: "acme.dev", Records: []libdns.RR{{Name: "_acme-challenge", Type: "TXT", Data: "x"}}})
	call := func(peer []*x509.Certificate) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, worker.DNSAppendPath, strings.NewReader(string(body)))
		if peer != nil {
			r.TLS = &tls.ConnectionState{PeerCertificates: peer}
		}
		w := httptest.NewRecorder()
		o.meshHandler().ServeHTTP(w, r)
		return w
	}
	if w := call(nil); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "worker cert") {
		t.Errorf("no cert: %d %s", w.Code, w.Body)
	}
	// A worker that is not an ingress node is refused before any DNS call.
	if w := call([]*x509.Certificate{leaf}); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "only an ingress node") {
		t.Errorf("untagged worker: %d %s", w.Code, w.Body)
	}
	n, err := o.store.Nodes.Get(context.Background(), "w1")
	must(t, err)
	n.Tags = `["ingress"]`
	must(t, o.store.Nodes.Update(context.Background(), n))
	// With the cert the call is the DNS handler's: acme.dev is not managed here.
	if w := call([]*x509.Certificate{leaf}); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "not a managed domain") {
		t.Errorf("worker cert: %d %s", w.Code, w.Body)
	}
}

// An ingress worker may answer a challenge only for a host routed to it.
func TestACMEHostsServed(t *testing.T) {
	t.Parallel()
	o, _ := renewRig(t)
	ctx := context.Background()
	n, err := o.store.Nodes.Get(ctx, "w1")
	must(t, err)
	n.Tags = `["ingress"]`
	must(t, o.store.Nodes.Update(ctx, n))
	must(t, o.store.Settings.Set(ctx, settingDefaultIngress, "w1"))
	must(t, o.store.Routes.Create(ctx, store.Route{ID: "r1", Host: "app.acme.dev", Mode: "https", Target: "http://x", CreatedAt: time.Now()}))
	must(t, o.store.Routes.Create(ctx, store.Route{ID: "r2", Host: "*.wild.dev", Mode: "https", Target: "http://x", CreatedAt: time.Now()}))
	// Check generated issuer subjects against the same worker route set
	// used by acmeHostsServed below.
	routes, err := o.externalRoutes(ctx)
	must(t, err)
	var rs []domain.NodeRoute
	for _, r := range routes {
		rs = append(rs, domain.NodeRoute{Route: r})
	}
	cfg, err := domain.BuildNode("w1", domain.Install{AdminListen: ProxyAdmin, DefaultIngress: "w1", ControllerID: "ctl", Managed: []string{"acme.dev", "wild.dev"}}, nil, rs, nil)
	must(t, err)
	if strings.Contains(string(cfg), "*.acme.dev") || !strings.Contains(string(cfg), `"subjects":["*.wild.dev"]`) || !strings.Contains(string(cfg), "app.acme.dev") {
		t.Fatalf("worker: %s", cfg)
	}
	rr := func(name string) []libdns.RR { return []libdns.RR{{Name: name, Type: "TXT", Data: "x"}} }
	for _, c := range []struct {
		zone, name string
		ok         bool
	}{
		{"acme.dev", "_acme-challenge.app", true},
		{"acme.dev", "_acme-challenge.other", false},
		{"acme.dev", "_acme-challenge", true}, // *.acme.dev for app.acme.dev
		{"other.dev", "_acme-challenge", false},
		{"wild.dev", "_acme-challenge", true},
		{"wild.dev", "_acme-challenge.sub", false},
	} {
		if err := o.acmeHostsServed(ctx, "w1", c.zone, rr(c.name)); (err == nil) != c.ok {
			t.Errorf("%s in %s: err = %v, want ok=%v", c.name, c.zone, err, c.ok)
		}
	}
}

// Two ingress workers: each answers only for the hosts it serves. The default
// ingress serves the routes; the other ingress node refuses them. The apex
// sits in its own zone so the wildcard of the other zone cannot cover it.
func TestACMEHostsServedByNode(t *testing.T) {
	t.Parallel()
	o, _ := renewRig(t)
	ctx := context.Background()
	must(t, o.store.Nodes.Create(ctx, store.Node{
		ID: "w2", Name: "w2", Slug: "w2", Role: node.Worker, Tags: `["ingress"]`, RangeCIDR: "10.210.0.0/16",
		WGAddress: "10.207.255.3", WGPublicKey: "wg-w2", Status: node.StatusOnline, CreatedAt: time.Now(),
	}))
	for _, id := range []string{"w1", "w2"} {
		n, err := o.store.Nodes.Get(ctx, id)
		must(t, err)
		n.Tags = `["ingress"]`
		must(t, o.store.Nodes.Update(ctx, n))
	}
	must(t, o.store.Routes.Create(ctx, store.Route{ID: "r1", Host: "app.acme.dev", Mode: "https", Target: "http://x", CreatedAt: time.Now()}))
	must(t, o.store.Routes.Create(ctx, store.Route{ID: "r2", Host: "beta.dev", Mode: "https", Target: "http://x", CreatedAt: time.Now()}))
	rr := func(name string) []libdns.RR { return []libdns.RR{{Name: name, Type: "TXT", Data: "x"}} }
	for _, def := range []string{"w1", "w2"} {
		other := map[string]string{"w1": "w2", "w2": "w1"}[def]
		must(t, o.store.Settings.Set(ctx, settingDefaultIngress, def))
		for _, c := range []struct {
			node, zone, name string
			ok               bool
		}{
			{def, "acme.dev", "_acme-challenge.app", true},
			{def, "beta.dev", "_acme-challenge", true},
			{other, "acme.dev", "_acme-challenge.app", false},
			{other, "beta.dev", "_acme-challenge", false},
		} {
			if err := o.acmeHostsServed(ctx, c.node, c.zone, rr(c.name)); (err == nil) != c.ok {
				t.Errorf("default %s, %s on %s in %s: err = %v, want ok=%v", def, c.name, c.node, c.zone, err, c.ok)
			}
		}
	}
}

// A host can go while its certificate is being issued: the worker may still
// delete the challenge record it made, never append one.
func TestACMEWorkerCleansUpAGoneHost(t *testing.T) {
	t.Parallel()
	r := newOutRig(t)
	ctx := context.WithValue(context.Background(), acmeNode{}, "w1")
	c := r.cfRow(t, nil)
	must(t, r.o.store.DNSDomains.Create(ctx, store.DNSDomain{ID: "z-1", ConnectorID: c.ID, Name: "acme.dev", ShareAll: true, CreatedAt: time.Now()}))
	r.nodeStatus(t, "w1", node.StatusOffline) // the provider is out of reach: its error says the call got that far
	txt := []libdns.RR{{Name: "_acme-challenge.gone", Type: "TXT", Data: "x"}}
	if _, err := r.o.ACMEChallenge(ctx, false, "acme.dev", txt); err == nil || !strings.Contains(err.Error(), "not served by this node") {
		t.Errorf("append: %v", err)
	}
	if _, err := r.o.ACMEChallenge(ctx, true, "acme.dev", txt); err == nil || !strings.Contains(err.Error(), "cannot reach its provider") {
		t.Errorf("delete never reached the provider: %v", err)
	}
}
