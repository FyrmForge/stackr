package domain_test

import (
	"context"
	"net/netip"
	"os"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
)

// TestMain gives the suite a DNS-free resolver: every name is public. The
// tests that care install their own with stubDNS.
func TestMain(m *testing.M) {
	domain.SetLookupAddrs(func(context.Context, string) []netip.Addr {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}
	})
	os.Exit(m.Run())
}

// What a forward auth URL may name when it is saved: a private host is
// accepted (approval comes at deploy), loopback, link-local and names that do
// not resolve are refused on the URL field.
func TestForwardAuthTargets(t *testing.T) {
	stubDNS(t, map[string][]string{
		"public.example.com": {"93.184.216.34"},
		"nas.lan":            {"192.168.1.5"},
	})
	l, _, web, _ := setup(t)
	l.WithOrgNames(func(context.Context, string) ([]string, error) { return []string{"stackr-auth-1"}, nil })
	for _, c := range []struct {
		name, url string
		ok        bool
	}{
		{"public name", "https://public.example.com/verify", true},
		{"public ip", "https://93.184.216.34/verify", true},
		{"public ipv6", "https://[2606:2800:220:1::1]/verify", true},
		{"same-org tile", "http://stackr-auth-1:9091/api/verify", true},
		{"same-org tile, any case", "http://Stackr-Auth-1:9091/", true},
		{"other org's tile", "http://stackr-other-1:8080/", false},
		{"panel by name", "http://stackr:8080/", false},
		{"loopback", "http://127.0.0.1:2019/", false},
		{"loopback v6", "http://[::1]:2019/", false},
		{"v4-mapped loopback", "http://[::ffff:127.0.0.1]/", false},
		{"metadata", "http://169.254.169.254/latest/meta-data/", false},
		{"unspecified", "http://0.0.0.0/", false},
		{"metadata v6", "http://[fd00:ec2::254]/", true},
		{"private LAN", "http://192.168.1.1/", true},
		{"private name", "http://nas.lan/", true},
		{"docker bridge", "http://172.17.0.1:8080/", true},
		{"mesh", "http://10.208.0.1:8080/", true},
		{"shared space", "http://100.64.0.1/", true},
		{"unresolvable name", "http://nonexistent.invalid/", false},
	} {
		fa := &domain.ForwardAuth{URL: c.url}
		d, err := l.Attach(ctx, web, domain.Spec{Host: "g.example.com", Port: 80, Extras: domain.Extras{ForwardAuth: fa}}, false, nil)
		inv, isInv := errs.IsInvalid(err)
		switch {
		case c.ok && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case !c.ok && (!isInv || inv.Field != "proxy.forward_auth.url"):
			t.Errorf("%s: %v, want a forward_auth.url refusal", c.name, err)
		}
		if err == nil {
			must(t, l.Detach(ctx, d)) // free the host for the next case
		}
	}
}
