package domain_test

import (
	"context"
	"errors"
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

// holdRig wires Hold/Unhold on a leaf whose tile has one running replica,
// web-r1. pick says what Hold returns per call; ev records the order.
func holdRig(t *testing.T, pick []string) (*domain.Leaf, *dockerfake.Fake, string, *[]string) {
	l, fake, web, _ := setup(t)
	fake.Details = map[string]docker.Detail{"web-r1": {Name: "web-r1", Networks: map[string]string{}}}
	var ev []string
	l.Hold = func(_ context.Context, _, name string, nets []docker.NetAttach) ([]docker.NetAttach, error) {
		if len(ev) == 0 && len(connects(fake)) > 0 { // the first hold comes before any connect
			t.Errorf("Hold ran after a replica connect: %v", connects(fake))
		}
		ip := ""
		if len(pick) > 0 {
			ip, pick = pick[0], pick[1:]
		}
		ev = append(ev, "hold "+name+" "+ip)
		if ip == "err" {
			return nil, errors.New("no rules")
		}
		if ip == "" {
			return nets, nil
		}
		return []docker.NetAttach{{Name: nets[0].Name, IPv4: ip}}, nil
	}
	l.Unhold = func(_ context.Context, _, name, net string) {
		if net != domain.Ingress(web) {
			t.Errorf("unhold net = %q", net)
		}
		ev = append(ev, "unhold "+name)
	}
	return l, fake, web, &ev
}

func connects(f *dockerfake.Fake) (out []string) {
	for _, c := range f.Calls() {
		if c.Method == "Connect" && c.Args[1] == "web-r1" {
			out = append(out, c.String())
		}
	}
	return out
}

func TestIngressPinsHeldAddressOnRunningReplica(t *testing.T) {
	l, fake, web, ev := holdRig(t, []string{"10.0.0.250"})
	_, err := l.Attach(ctx, web, domain.Spec{Host: "a.io", Port: 80}, false, []string{"web-r1"})
	must(t, err)
	if got := connects(fake); len(got) != 1 || !strings.HasSuffix(got[0], ", 10.0.0.250)") {
		t.Fatalf("connects = %v", got)
	}
	if strings.Join(*ev, "|") != "hold web-r1 10.0.0.250" {
		t.Fatalf("events = %v", *ev)
	}
}

func TestIngressHoldFailureDoesNotConnect(t *testing.T) {
	l, fake, web, _ := holdRig(t, []string{"err"})
	_, err := l.Attach(ctx, web, domain.Spec{Host: "a.io", Port: 80}, false, []string{"web-r1"})
	if err == nil || !strings.Contains(err.Error(), "firewall rules") {
		t.Fatalf("err = %v", err)
	}
	if got := connects(fake); len(got) != 0 {
		t.Fatalf("connected anyway: %v", got)
	}
}

func TestIngressFailedConnectReleasesHold(t *testing.T) {
	l, fake, web, ev := holdRig(t, []string{"10.0.0.250"})
	net := domain.Ingress(web)
	fake.Err = map[string]error{"Connect(" + net + ", web-r1, , 10.0.0.250)": errors.New("boom")}
	_, err := l.Attach(ctx, web, domain.Spec{Host: "a.io", Port: 80}, false, []string{"web-r1"})
	if err == nil {
		t.Fatal("want the connect error")
	}
	if strings.Join(*ev, "|") != "hold web-r1 10.0.0.250|unhold web-r1" {
		t.Fatalf("events = %v", *ev)
	}
}

func TestIngressOpenTileConnectsUnpinned(t *testing.T) {
	l, fake, web, ev := holdRig(t, nil) // Hold hands nets back: not a none tile
	_, err := l.Attach(ctx, web, domain.Spec{Host: "a.io", Port: 80}, false, []string{"web-r1"})
	must(t, err)
	if got := connects(fake); len(got) != 1 || strings.Count(got[0], ",") != 2 {
		t.Fatalf("connects = %v", got)
	}
	if strings.Join(*ev, "|") != "hold web-r1 " {
		t.Fatalf("events = %v", *ev)
	}
}

func TestIngressRepicksOnAddressInUse(t *testing.T) {
	l, fake, web, ev := holdRig(t, []string{"10.0.0.250", "10.0.0.249"})
	net := domain.Ingress(web)
	fake.Err = map[string]error{"Connect(" + net + ", web-r1, , 10.0.0.250)": errors.New("Address already in use")}
	_, err := l.Attach(ctx, web, domain.Spec{Host: "a.io", Port: 80}, false, []string{"web-r1"})
	must(t, err)
	if got := connects(fake); len(got) != 2 || !strings.HasSuffix(got[1], ", 10.0.0.249)") {
		t.Fatalf("connects = %v", got)
	}
	if strings.Join(*ev, "|") != "hold web-r1 10.0.0.250|unhold web-r1|hold web-r1 10.0.0.249" {
		t.Fatalf("events = %v", *ev)
	}
}

func TestCloseIngressReleasesReplicaHolds(t *testing.T) {
	l, fake, web, ev := holdRig(t, []string{"10.0.0.250", "10.0.0.250"})
	net := domain.Ingress(web)
	d, err := l.Attach(ctx, web, domain.Spec{Host: "a.io", Port: 80}, false, []string{"web-r1"})
	must(t, err)
	fake.Details["stackr-proxy"] = docker.Detail{Name: "stackr-proxy"}
	fake.Members = map[string][]string{net: {"stackr-proxy", "web-r1"}}
	l.Unhold = func(_ context.Context, _, name, n string) {
		var gone bool
		for _, c := range fake.Calls() {
			gone = gone || c.String() == "Disconnect("+net+", "+name+")"
		}
		if !gone {
			t.Errorf("unhold %s before its disconnect", name)
		}
		*ev = append(*ev, "unhold "+name+" "+n)
	}
	*ev = nil
	must(t, l.Detach(ctx, d))
	if strings.Join(*ev, "|") != "unhold web-r1 "+net {
		t.Fatalf("events = %v", *ev)
	}
	// Re-adding a domain picks and holds again.
	fake.Details["web-r1"] = docker.Detail{Name: "web-r1", Networks: map[string]string{}}
	_, err = l.Attach(ctx, web, domain.Spec{Host: "b.io", Port: 80}, false, []string{"web-r1"})
	must(t, err)
	if got := connects(fake); !strings.HasSuffix(got[len(got)-1], ", 10.0.0.250)") {
		t.Fatalf("connects = %v", got)
	}
}
