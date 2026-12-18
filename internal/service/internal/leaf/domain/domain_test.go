package domain_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

var ctx = context.Background()

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// setup seeds two tiles in one env.
func setup(t *testing.T) (*domain.Leaf, *dockerfake.Fake, string, string) {
	st := servicetest.Store(t)
	org, stack, env := uuid.NewString(), uuid.NewString(), uuid.NewString()
	now := time.Now()
	must(t, st.Orgs.Create(ctx, store.Org{
		ID:        org,
		Name:      org,
		Slug:      org[:8],
		EnvColors: "{}",
		Settings:  "{}",
		CreatedAt: now,
	}))
	must(t, st.Stacks.Create(ctx, store.Stack{
		ID:        stack,
		OrgID:     org,
		Name:      "s",
		Slug:      "s",
		Settings:  "{}",
		CreatedAt: now,
	}))
	must(t, st.Environments.Create(ctx, store.Environment{
		ID:         env,
		StackID:    stack,
		Name:       "dev",
		Slug:       "dev",
		Type:       "static",
		Settings:   "{}",
		Network:    "n",
		FromKind:   "branch",
		FromBranch: "main",
		CreatedAt:  now,
	}))
	var ids []string
	for _, s := range []string{"web", "api"} {
		id := uuid.NewString()
		must(t, st.Tiles.Create(ctx, store.Tile{
			ID:            id,
			StackID:       stack,
			EnvironmentID: env,
			Name:          s,
			Slug:          s,
			Kind:          "image",
			UpdatePolicy:  "manual",
			Replicas:      1,
			CreatedAt:     now,
			UpdatedAt:     now,
		}))
		ids = append(ids, id)
	}
	fake := dockerfake.New()
	return domain.New(st.Domains, fake, "stackr-proxy"), fake, ids[0], ids[1]
}

func no() *bool {
	b := false
	return &b
}

// B31: nil means on, on both Attach and Update; an explicit false stays false.
func TestHTTPSNilIsOn(t *testing.T) {
	l, _, web, _ := setup(t)
	d, err := l.Attach(ctx, web, domain.Spec{Host: "App.Example.com", Port: 80}, false, nil)
	if err != nil || !d.HTTPS || !d.ForceHTTPS || d.Host != "app.example.com" {
		t.Fatalf("nil = %+v, %v", d, err)
	}
	d, err = l.Update(ctx, d, domain.Spec{
		Host:       d.Host,
		Port:       80,
		HTTPS:      no(),
		ForceHTTPS: no(),
	}, false)
	if err != nil || d.HTTPS || d.ForceHTTPS {
		t.Fatalf("false = %+v, %v", d, err)
	}
	if got, _ := l.Get(ctx, d.ID); got.HTTPS || got.ForceHTTPS {
		t.Errorf("stored %+v", got)
	}
	d, _ = l.Update(ctx, d, domain.Spec{Host: d.Host, Port: 80}, false)
	if got, _ := l.Get(ctx, d.ID); !got.HTTPS || !got.ForceHTTPS {
		t.Errorf("update with nil = %+v, want on", got)
	}
}

func TestAttachRules(t *testing.T) {
	l, _, web, api := setup(t)
	if _, err := l.Attach(ctx, web, domain.Spec{Host: "a.example.com", Path: "/", Port: 80}, false, nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		tile  string
		s     domain.Spec
		dns01 bool
		field string // "" = conflict
	}{
		{"bad host", api, domain.Spec{Host: "a b", Port: 80}, false, "host"},
		{"wildcard without dns-01", api, domain.Spec{Host: "*.example.com", Port: 80}, false, "host"},
		{"no port", api, domain.Spec{Host: "b.example.com"}, false, "port"},
		{"bad path", api, domain.Spec{Host: "b.example.com", Path: "api", Port: 80}, false, "path"},
		{"bad method", api, domain.Spec{
			Host:   "b.example.com",
			Port:   80,
			Extras: domain.Extras{Methods: []string{"propfind"}},
		}, false, "proxy.methods"},
		{"auth without user", api, domain.Spec{
			Host:   "b.example.com",
			Port:   80,
			Extras: domain.Extras{BasicAuth: &domain.BasicAuth{}},
		}, false, "proxy.basic_auth.user"},
		{"forward auth without a scheme", api, domain.Spec{
			Host:   "b.example.com",
			Port:   80,
			Extras: domain.Extras{ForwardAuth: &domain.ForwardAuth{URL: "auth.example.com/check"}},
		}, false, "proxy.forward_auth.url"},
		{"forward auth on ftp", api, domain.Spec{
			Host:   "b.example.com",
			Port:   80,
			Extras: domain.Extras{ForwardAuth: &domain.ForwardAuth{URL: "ftp://auth.example.com"}},
		}, false, "proxy.forward_auth.url"},
		{"forward auth without a host", api, domain.Spec{
			Host:   "b.example.com",
			Port:   80,
			Extras: domain.Extras{ForwardAuth: &domain.ForwardAuth{URL: "https:///check"}},
		}, false, "proxy.forward_auth.url"},
		{"raw not json", api, domain.Spec{Host: "b.example.com", Port: 80, RawCaddy: "{"}, false, "raw_caddy"},
		{"taken host", api, domain.Spec{Host: "A.example.com", Port: 80}, false, ""},
	} {
		_, err := l.Attach(ctx, c.tile, c.s, c.dns01, nil)
		inv, isInv := errs.IsInvalid(err)
		_, isConf := errs.IsConflict(err)
		if c.field == "" && !isConf || c.field != "" && (!isInv || inv.Field != c.field) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	for _, s := range []domain.Spec{
		{Host: "*.example.com", Port: 80, HTTPS: no()},         // no certificate needed
		{Host: "a.example.com", Path: "/api", Port: 80},        // same host, other path
		{Host: "old.example.com", RedirectTo: "a.example.com"}, // a redirect needs no port
	} {
		if _, err := l.Attach(ctx, api, s, false, nil); err != nil {
			t.Errorf("%+v: %v", s, err)
		}
	}
	if _, err := l.Attach(ctx, api, domain.Spec{Host: "*.x.io", Port: 80}, true, nil); err != nil {
		t.Errorf("wildcard with dns-01: %v", err)
	}
}

// The first domain opens the ingress network (proxy + running replicas),
// the last one disconnects every member and removes it.
// A recreated proxy rejoins every tile's ingress network once, whatever the
// number of domain rows the tile has.
// through and allow are checked at write: a value outside the three, an
// empty or bad list, and either field on a raw Caddy row are refused.
func TestGuardFieldRules(t *testing.T) {
	l, _, web, _ := setup(t)
	for _, c := range []struct {
		name string
		e    domain.Extras
		raw  string
		want string // "" = accepted
	}{
		{"proxy and list", domain.Extras{Through: "proxy", Allow: []string{"10.0.0.0/8", "${{ params.net.office }}"}}, "", ""},
		{"server is the default", domain.Extras{Through: "server"}, "", ""},
		{"anyone", domain.Extras{Allow: []string{"anyone"}}, "", ""},
		{"bad through", domain.Extras{Through: "both"}, "", "proxy.through"},
		{"empty list", domain.Extras{Allow: []string{}}, "", "proxy.allow"},
		{"bad entry", domain.Extras{Allow: []string{"nope"}}, "", "proxy.allow"},
		{"half ref", domain.Extras{Allow: []string{"10.${{ params.a.b }}"}}, "", "proxy.allow"},
		{"raw with through", domain.Extras{Through: "proxy"}, `{"handle":[]}`, "proxy.through"},
		{"raw with allow", domain.Extras{Allow: []string{"10.0.0.1"}}, `{"handle":[]}`, "proxy.through"},
	} {
		_, err := l.Attach(ctx, web, domain.Spec{Host: strings.ReplaceAll(c.name, " ", "-") + ".example.com", Port: 80, Extras: c.e, RawCaddy: c.raw}, false, nil)
		inv, isInv := errs.IsInvalid(err)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.want != "" && (!isInv || inv.Field != c.want):
			t.Errorf("%s: %v, want a refusal on %s", c.name, err, c.want)
		}
	}
	d, err := l.Attach(ctx, web, domain.Spec{Host: "norm.example.com", Port: 80, Extras: domain.Extras{Through: "server"}}, false, nil)
	must(t, err)
	if strings.Contains(d.ProxyJSON, "through") {
		t.Errorf("server stored as written: %s", d.ProxyJSON)
	}
}

func TestReopenIngress(t *testing.T) {
	l, fake, web, _ := setup(t)
	net := domain.Ingress(web)
	_, err := l.Attach(ctx, web, domain.Spec{Host: "a.io", Port: 80}, false, nil)
	must(t, err)
	_, err = l.Attach(ctx, web, domain.Spec{Host: "b.io", Port: 80}, false, nil)
	must(t, err)
	n := len(fake.Calls())
	must(t, l.ReopenIngress(ctx))
	var got []string
	for _, c := range fake.Calls()[n:] {
		got = append(got, c.String())
	}
	want := []string{
		"EnsureNetwork(" + net + ")",
		"Connect(" + net + ", stackr-proxy, )",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestIngressLifecycle(t *testing.T) {
	l, fake, web, _ := setup(t)
	net := domain.Ingress(web)
	a, err := l.Attach(ctx, web, domain.Spec{Host: "a.io", Port: 80}, false, []string{"web-r1"})
	must(t, err)
	b, err := l.Attach(ctx, web, domain.Spec{Host: "b.io", Port: 80}, false, []string{"web-r1"})
	must(t, err)
	if b.Position != 1 {
		t.Errorf("position = %d", b.Position)
	}
	must(t, l.Detach(ctx, a))
	fake.Members = map[string][]string{net: {"stackr-proxy", "web-r1"}}
	must(t, l.Detach(ctx, b))

	var got []string
	for _, c := range fake.Calls() {
		got = append(got, c.String())
	}
	want := []string{
		"EnsureNetwork(" + net + ")",
		"Connect(" + net + ", stackr-proxy, )",
		"Connect(" + net + ", web-r1, )",
		"NetworkMembers(" + net + ")",
		"Disconnect(" + net + ", stackr-proxy)",
		"Disconnect(" + net + ", web-r1)",
		"RemoveNetwork(" + net + ")",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	fake.Err = map[string]error{"EnsureNetwork": errors.New("daemon down")}
	if _, err := l.Attach(ctx, web, domain.Spec{Host: "c.io", Port: 80}, false, nil); err == nil {
		t.Error("attach kept the row without its network")
	}
	if ds, _ := l.ListByTile(ctx, web); len(ds) != 0 {
		t.Errorf("rows = %v", ds)
	}
}

// ProxyOn is what stackr.PROXY_IP/PROXY_CIDR read: nothing for a tile with
// no domain, else the proxy's address on the tile's ingress network, which
// it opens first.
func TestProxyOn(t *testing.T) {
	l, fake, web, api := setup(t)
	fake.Details = map[string]docker.Detail{"stackr-proxy": {ID: "p1"}}
	fake.Addrs = map[string][2]string{domain.Ingress(web): {"10.213.9.2", "10.213.9.0/24"}}
	if ip, cidr, err := l.ProxyOn(ctx, api); err != nil || ip != "" || cidr != "" {
		t.Fatalf("no domain: %q %q %v", ip, cidr, err)
	}
	_, err := l.Attach(ctx, web, domain.Spec{Host: "a.io", Port: 80}, false, nil)
	must(t, err)
	n := len(fake.Calls())
	ip, cidr, err := l.ProxyOn(ctx, web)
	must(t, err)
	if ip != "10.213.9.2" || cidr != "10.213.9.0/24" {
		t.Errorf("got %q %q", ip, cidr)
	}
	if got := fake.Calls()[n].String(); got != "EnsureNetwork("+domain.Ingress(web)+")" {
		t.Errorf("first call %s, want the network opened", got)
	}
}

// A raw Caddy route is decoded as Caddy does: a key it does not know or one of
// the wrong type fails the whole config of the node, so it is refused at save.
func TestRawCaddyRowsAreStrict(t *testing.T) {
	l, _, web, _ := setup(t)
	for i, c := range []struct {
		raw string
		ok  bool
	}{
		{`{"match":[{"host":["x.example.com"]}],"handle":[{"handler":"static_response"}],"terminal":true}`, true},
		{`{"group":"g","handle":[{"handler":"static_response"}]}`, true},
		{`{"match":[{"host":["x.example.com"]}],"handle":[{"handler":"static_response"}],"terminl":true}`, false},
		{`{"handle":[{"handler":"static_response"}],"terminal":"yes"}`, false},
		{`{"handle":[{"handler":"static_response"}],"group":5}`, false},
		{`{"handle":[{"handler":"static_response"}]} }`, false},
		{`{"handle":[{"handler":"static_response"}]}{"handle":[]}`, false},
	} {
		_, err := l.Attach(ctx, web, domain.Spec{Host: fmt.Sprintf("raw%d.example.com", i), Port: 80, RawCaddy: c.raw}, false, nil)
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok = %v", c.raw, err, c.ok)
		}
	}
}
