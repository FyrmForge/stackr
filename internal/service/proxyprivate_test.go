package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

// privRig is a tsRig with the install's block recorded and one host, shop.acme.dev,
// that wants tailscale. The install runs on the only node, the controller and
// default ingress, so the listener is the last usable address of the block.
type privRig struct {
	tsRig
	node store.Node
	net  string
}

const privAddr = "10.213.8.6"

func newPrivRig(t *testing.T) privRig {
	t.Helper()
	r := privRig{tsRig: newTSRig(t)}
	ctx := context.Background()
	ns, err := r.env.Store.Nodes.List(ctx)
	if err != nil || len(ns) == 0 {
		t.Fatalf("nodes %v %v", ns, err)
	}
	r.node, r.net = ns[0], worker.ConnectorNetwork(r.install)
	must(t, r.env.Store.ConnectorInstalls.SetSubnet(ctx, r.install, "10.213.8.0/29"))
	r.seed(t, "shop.acme.dev")
	return r
}

// attached says the proxy sits on the install's network at addr ("" = not).
func (r privRig) attached(addr string) {
	d := docker.Detail{Running: true, Networks: map[string]string{}}
	if addr != "" {
		d.Networks[r.net] = addr
	}
	if r.env.Docker.Details == nil {
		r.env.Docker.Details = map[string]docker.Detail{}
	}
	r.env.Docker.Details[service.ProxyContainer] = d
}

func (r privRig) config(t *testing.T) string {
	t.Helper()
	cfgs, err := r.env.Orch.ProxyConfigsForTest(context.Background())
	if err != nil {
		t.Fatalf("proxy config: %v", err)
	}
	return string(cfgs[r.node.ID])
}

func (r privRig) problems(t *testing.T) int {
	t.Helper()
	rows, err := r.env.Store.Settings.ListPrefix(context.Background(), "problem.proxy.private.")
	must(t, err)
	return len(rows)
}

func hasServer(t *testing.T, cfg, name string) bool {
	t.Helper()
	var c struct {
		Apps struct {
			HTTP struct {
				Servers map[string]json.RawMessage `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	must(t, json.Unmarshal([]byte(cfg), &c))
	_, ok := c.Apps.HTTP.Servers[name]
	return ok
}

// With the address confirmed the config carries the listener and the host
// is served on it only; the public listeners answer as for an unknown host (404).
func TestPrivateListenerRenderedOnceAttached(t *testing.T) {
	t.Parallel()
	r := newPrivRig(t)
	r.attached(privAddr)
	cfg := r.config(t)
	if !hasServer(t, cfg, "private") || !strings.Contains(cfg, "tcp/"+privAddr+":8443") || !strings.Contains(cfg, `"fallback_policy":"require"`) {
		t.Fatalf("no private listener: %s", cfg)
	}
	if !strings.Contains(cfg, `"value":"private"`) || r.problems(t) != 0 {
		t.Errorf("closed route missing or a problem raised: %d", r.problems(t))
	}
	if ls := r.env.Orch.PrivateListenersForTest(context.Background(), r.node); len(ls) != 1 || ls[0].Addr.String() != privAddr || ls[0].HostNet {
		t.Errorf("filter listeners %+v", ls)
	}
}

// A missing address builds without the listener, raises the problem, and the
// host stays closed (404 as an unknown host), never served on a public listener. The problem
// clears once the address is there.
func TestPrivateAddressMissingBuildsWithout(t *testing.T) {
	t.Parallel()
	r := newPrivRig(t)
	r.attached("")
	cfg := r.config(t)
	if hasServer(t, cfg, "private") {
		t.Fatal("a private listener without its address")
	}
	if !strings.Contains(cfg, `"value":"private"`) {
		t.Errorf("host not closed: %s", cfg)
	}
	if r.problems(t) != 1 {
		t.Errorf("problems = %d, want 1", r.problems(t))
	}
	r.attached(privAddr)
	if !hasServer(t, r.config(t), "private") || r.problems(t) != 0 {
		t.Errorf("did not recover: %d problems", r.problems(t))
	}
}

// A binding that is not active renders no listener, and the host is closed.
func TestPrivateRemovingRendersWithout(t *testing.T) {
	t.Parallel()
	r := newPrivRig(t)
	r.attached(privAddr)
	r.binding(t, "removing", r.conn)
	cfg := r.config(t)
	if hasServer(t, cfg, "private") || !strings.Contains(cfg, `"value":"private"`) {
		t.Fatalf("removing binding: %s", cfg)
	}
	// the filter keeps its rules until the proxy has left the network
	if ls := r.env.Orch.PrivateListenersForTest(context.Background(), r.node); len(ls) != 1 {
		t.Errorf("filter listeners %+v", ls)
	}
}

// A recreated proxy is put back on the install's network, on the fixed
// address, by the rejoin that runs before its first push; the uninstall path
// pushes without the listener first and then leaves the network.
func TestRejoinProxyReattachesAndDetachLeaves(t *testing.T) {
	t.Parallel()
	r := newPrivRig(t)
	ctx := context.Background()
	r.attached("")
	_ = r.env.Orch.RejoinProxyForTest(ctx)
	var connect, disconnect int
	for _, c := range r.env.Docker.Calls() {
		switch c.Method {
		case "Connect":
			if len(c.Args) == 4 && c.Args[0] == r.net && c.Args[1] == service.ProxyContainer && c.Args[3] == privAddr {
				connect++
			}
		case "Disconnect":
			disconnect++
		}
	}
	if connect == 0 || disconnect != 0 {
		t.Fatalf("connect %d disconnect %d: %v", connect, disconnect, r.env.Docker.Calls())
	}
	r.binding(t, "removing", r.conn)
	must(t, r.env.Orch.DetachProxyPrivateForTest(ctx, r.install))
	var left bool
	for _, c := range r.env.Docker.Calls() {
		left = left || c.Method == "Disconnect" && len(c.Args) == 2 && c.Args[0] == r.net && c.Args[1] == service.ProxyContainer
	}
	if !left {
		t.Error("the proxy did not leave the install's network")
	}
}

// A pass-through route over a private host is refused: layer4 would answer
// before the closed-host answer.
func TestPassthroughOverPrivateHostRefused(t *testing.T) {
	t.Parallel()
	r := newPrivRig(t)
	for _, host := range []string{"shop.acme.dev", "*.acme.dev"} {
		_, err := r.env.Orch.CreateExternalRoute(context.Background(), service.ExternalRouteSpec{Host: host, Mode: "passthrough", Target: "10.0.0.5:443"})
		if _, ok := errs.IsConflict(err); !ok {
			t.Errorf("%s: err = %v, want a conflict", host, err)
		}
	}
}

// The DNS-01 challenge for a private host is accepted from the default
// ingress node and refused from a node that serves nothing.
func TestACMEHostsServedPrivate(t *testing.T) {
	t.Parallel()
	r := newPrivRig(t)
	ctx := context.Background()
	// a row with HTTPS off is no certificate host of the old rules: only the
	// closed list brings it in
	must(t, r.env.Store.Domains.Create(ctx, store.Domain{ID: "plain", TileID: r.dev.ID, Host: "plain.acme.dev", Path: "/", ProxyJSON: "{}", TileIngress: "tailscale", CreatedAt: time.Now()}))
	rr := []libdns.RR{{Name: "_acme-challenge.plain", Type: "TXT", Data: "x", TTL: time.Minute}}
	if err := r.env.Orch.ACMEHostsServedForTest(ctx, r.node.ID, "acme.dev", rr); err != nil {
		t.Errorf("default node: %v", err)
	}
	if err := r.env.Orch.ACMEHostsServedForTest(ctx, "w9", "acme.dev", rr); err == nil {
		t.Error("a node that serves nothing was accepted")
	}
}

// A host can go while its certificate is being issued: the node that appended
// the challenge record may still delete it, that exact record only, once.
func TestACMEWorkerCleansUpAGoneHost(t *testing.T) {
	t.Parallel()
	r := newPrivRig(t)
	ctx := context.Background()
	own, other := service.ACMENodeForTest(ctx, r.node.ID), service.ACMENodeForTest(ctx, "w9")
	must(t, r.env.Store.Domains.Create(ctx, store.Domain{ID: "gone", TileID: r.dev.ID, Host: "gone.acme.dev", Path: "/", ProxyJSON: "{}", HTTPS: true, CreatedAt: time.Now()}))
	txt := func(value string) []libdns.RR {
		return []libdns.RR{{Name: "_acme-challenge.gone", Type: "TXT", Data: value, TTL: time.Minute}}
	}
	if _, err := r.env.Orch.ACMEChallenge(own, false, "acme.dev", txt("mine")); err != nil {
		t.Fatalf("append for a served host: %v", err)
	}
	r.env.DNS.Put("acme.dev", txt("theirs")...)
	must(t, r.env.Store.Domains.Delete(ctx, "gone"))
	for _, c := range []struct {
		name string
		ctx  context.Context
		del  bool
		val  string
		ok   bool
	}{
		{"append for a gone host", own, false, "again", false},
		{"delete a record it never appended", own, true, "theirs", false},
		{"delete another node's record", other, true, "mine", false},
		{"delete its own record", own, true, "mine", true},
		{"delete it a second time", own, true, "mine", false},
	} {
		_, err := r.env.Orch.ACMEChallenge(c.ctx, c.del, "acme.dev", txt(c.val))
		if c.ok && err != nil || !c.ok && !errors.Is(err, errs.ErrRefused) {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
	var left []string
	for _, x := range r.env.DNS.Zone("acme.dev") {
		if x.Name == "_acme-challenge.gone" {
			left = append(left, x.Data)
		}
	}
	if strings.Join(left, ",") != "theirs" {
		t.Errorf("records left = %v, want only the one it did not make", left)
	}
}
