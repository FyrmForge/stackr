package service_test

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

var edge = []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("2001:db8::/32")}

// useProxy puts shop.acme.dev behind the fake proxy ingress.
func useProxy(t *testing.T) (*servicetest.Env, string) {
	t.Helper()
	env, tl, conn, _ := ingressRig(t)
	ctx := context.Background()
	env.DNS.SetTrusted(edge, nil)
	if _, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "proxy"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev"}); err != nil {
		t.Fatal(err)
	}
	return env, conn
}

func proxyJSON(t *testing.T, env *servicetest.Env) string {
	t.Helper()
	cfgs, err := env.Orch.ProxyConfigsForTest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	for _, c := range cfgs {
		sb.Write(c)
	}
	return sb.String()
}

func front(t *testing.T, env *servicetest.Env) []string {
	t.Helper()
	ns, err := env.Store.Nodes.List(context.Background())
	if err != nil || len(ns) == 0 {
		t.Fatalf("nodes %v %v", ns, err)
	}
	return env.Orch.FrontForTest(context.Background(), ns[0])
}

// An address on a connector ingress makes its ranges trusted in the Caddy
// config and, IPv4 only, in the firewall front list.
func TestIngressRangesAreTrusted(t *testing.T) {
	t.Parallel()
	env, _ := useProxy(t)
	if j := proxyJSON(t, env); !strings.Contains(j, "192.0.2.0/24") || !strings.Contains(j, "2001:db8::/32") {
		t.Errorf("caddy config lacks the ranges: %s", j)
	}
	if f := front(t, env); !slices.Equal(f, []string{"192.0.2.0/24"}) {
		t.Errorf("front = %v, want the IPv4 range only", f)
	}
}

// With no address on a connector ingress the connector's ranges are not
// trusted, whatever it answers.
func TestNoIngressInUseTrustsNothingExtra(t *testing.T) {
	t.Parallel()
	env, tl, _, _ := ingressRig(t)
	env.DNS.SetTrusted(edge, nil)
	if _, err := env.Orch.AttachDomain(context.Background(), tl.ID, service.DomainSpec{Host: "shop.acme.dev"}); err != nil {
		t.Fatal(err)
	}
	if j := proxyJSON(t, env); strings.Contains(j, "192.0.2.0/24") || strings.Contains(j, "2001:db8::/32") {
		t.Errorf("caddy config trusts unused ranges: %s", j)
	}
	if f := front(t, env); len(f) != 0 {
		t.Errorf("front = %v, want none", f)
	}
}

// Ranges that come with an error are used, and the failure is a warning on
// the connection until a clean answer clears it.
func TestIngressRangesWithErrorWarn(t *testing.T) {
	t.Parallel()
	env, conn := useProxy(t)
	ctx := context.Background()
	key := "alert.conn." + conn + ".ranges"
	env.DNS.SetTrusted(edge[:1], errors.New("fetch failed"))
	env.Orch.TrustedWatchForTest(ctx)
	if !env.Orch.ProblemOpenForTest(ctx, key) {
		t.Error("a failed range fetch opened no warning")
	}
	if j := proxyJSON(t, env); !strings.Contains(j, "192.0.2.0/24") {
		t.Errorf("usable ranges dropped: %s", j)
	}
	env.DNS.SetTrusted(edge, nil)
	env.Orch.TrustedWatchForTest(ctx)
	if env.Orch.ProblemOpenForTest(ctx, key) {
		t.Error("a clean answer left the warning open")
	}
}
