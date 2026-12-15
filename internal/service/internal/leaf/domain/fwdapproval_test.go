package domain_test

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

const fwdURL = "https://auth.vulpe.dev/api/authz/forward-auth"

// resolveAuth makes auth.vulpe.dev a private name that answers ip, and every
// other name public.
func resolveAuth(t *testing.T, ip *string) {
	t.Helper()
	t.Cleanup(domain.SetPublicAddr(func(raw string) (netip.Addr, bool) {
		if strings.Contains(raw, "auth.vulpe.dev") {
			return netip.Addr{}, false
		}
		return netip.MustParseAddr("93.184.216.34"), true
	}))
	t.Cleanup(domain.SetLookupAddrs(func(string) []netip.Addr { return []netip.Addr{netip.MustParseAddr(*ip)} }))
}

func fwdTiles() []domain.TileRoute {
	a := one(row("a.vulpe.dev", domain.Extras{ForwardAuth: &domain.ForwardAuth{URL: fwdURL}}))[0]
	b := domain.TileRoute{TileID: "t2", Upstreams: []string{"b-1"}, Domains: []store.Domain{row("b.vulpe.dev", domain.Extras{})}}
	return []domain.TileRoute{a, b}
}

// A private forward auth host is written without a refusal; the build leaves
// the route out until its pinned address is approved, then dials that address.
func TestForwardAuthPrivateHostNeedsApproval(t *testing.T) {
	ip := "192.168.1.103"
	resolveAuth(t, &ip)
	l, _, web, _ := setup(t)
	if _, err := l.Attach(ctx, web, domain.Spec{Host: "g.vulpe.dev", Port: 80, Extras: domain.Extras{ForwardAuth: &domain.ForwardAuth{URL: fwdURL}}}, false, nil); err != nil {
		t.Fatalf("a private forward auth host is refused: %v", err)
	}
	pin := "auth.vulpe.dev@192.168.1.103:443"
	if got := domain.FwdPin(fwdURL, nil); got != pin {
		t.Fatalf("pin = %q, want %q", got, pin)
	}

	off := install
	off.TLSOff = true
	var left []string
	off.LeftOut = func(id string, err error) { left = append(left, id+": "+err.Error()) }
	tiles := fwdTiles()
	raw, err := domain.Build(off, tiles, nil, expand)
	if err != nil {
		t.Fatalf("an unapproved tile fails the build: %v", err)
	}
	if len(left) != 1 || !strings.HasPrefix(left[0], "t1: domain a.vulpe.dev is left out") || !strings.Contains(left[0], "192.168.1.103:443 (auth.vulpe.dev)") {
		t.Errorf("left out = %q", left)
	}
	if strings.Contains(string(raw), "a.vulpe.dev") || !strings.Contains(string(raw), "b.vulpe.dev") {
		t.Errorf("the unapproved route is served, or the other tile is not: %s", raw)
	}

	// Approved: dialled at the pinned address, the name kept for Host and TLS.
	left = nil
	tiles[0].FwdApproved = []string{pin}
	raw, err = domain.Build(off, tiles, nil, expand)
	if err != nil || len(left) != 0 {
		t.Fatalf("approved: err=%v left=%q", err, left)
	}
	for _, w := range []string{`"192.168.1.103:443"`, `"server_name":"auth.vulpe.dev"`} {
		if !strings.Contains(strings.ReplaceAll(string(raw), ": ", ":"), w) {
			t.Errorf("approved build lacks %s", w)
		}
	}

	// The name moves: the old approval no longer covers it, fail closed.
	ip = "192.168.1.104"
	left = nil
	raw, err = domain.Build(off, tiles, nil, expand)
	if err != nil || len(left) != 1 || strings.Contains(string(raw), "a.vulpe.dev") || strings.Contains(string(raw), "192.168.1.103") {
		t.Errorf("a changed resolution was followed: err=%v left=%q", err, left)
	}
	if got := domain.FwdPin(fwdURL, nil); got != "auth.vulpe.dev@192.168.1.104:443" {
		t.Errorf("new pin = %q", got)
	}
}

// Without a LeftOut hook Build still reports the tile (the old behaviour).
func TestForwardAuthUnapprovedErrorsWithoutHook(t *testing.T) {
	ip := "192.168.1.103"
	resolveAuth(t, &ip)
	off := install
	off.TLSOff = true
	if _, err := domain.Build(off, fwdTiles(), nil, expand); err == nil {
		t.Error("no error for an unapproved tile")
	}
}

// Public hosts, same-org tiles and unusable addresses ask for no approval.
func TestForwardAuthPinOnlyForPrivateHosts(t *testing.T) {
	ip := "192.168.1.103"
	resolveAuth(t, &ip)
	for _, c := range []struct {
		url   string
		names []string
		want  string
	}{
		{"https://login.example.com/v", nil, ""},
		{"http://Stackr-Auth-1:9091/", []string{"stackr-auth-1"}, ""},
		{"https://auth.vulpe.dev:8443/v", nil, "auth.vulpe.dev@192.168.1.103:8443"},
		{"http://auth.vulpe.dev/v", nil, "auth.vulpe.dev@192.168.1.103:80"},
	} {
		if got := domain.FwdPin(c.url, c.names); got != c.want {
			t.Errorf("%s: pin %q, want %q", c.url, got, c.want)
		}
	}
	ip = "127.0.0.1"
	if got := domain.FwdPin(fwdURL, nil); got != "" {
		t.Errorf("loopback asked for approval: %q", got)
	}
}
