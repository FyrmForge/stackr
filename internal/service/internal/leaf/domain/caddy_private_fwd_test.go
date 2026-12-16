package domain_test

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Forward auth judges a private row like a public one: the approved address
// is dialled, an unapproved one leaves the row out (never open), and the tile
// is reported through OnTile with the host that caused it.
func TestPrivateRowForwardAuth(t *testing.T) {
	row := row("wiki.example.com", domain.Extras{ForwardAuth: &domain.ForwardAuth{URL: fwdURL}})
	build := func(tgt domain.FwdTarget, hook func(string, error)) (string, error) {
		in := privInstall()
		in.OnTile = hook
		tile := domain.TileRoute{TileID: "t1", Upstreams: []string{"web-r1"}, Domains: []store.Domain{row},
			Fwd: map[string]domain.FwdTarget{fwdURL: tgt}}
		all, err := domain.BuildAll(in, []domain.TileRoute{tile}, nil, nil)
		var priv []string
		for _, r := range parse(t, all["ctl"]).Apps.HTTP.Servers["private"].Routes {
			priv = append(priv, string(r))
		}
		return strings.ReplaceAll(strings.Join(priv, "\n"), ": ", ":"), err
	}

	got, err := build(domain.FwdTarget{IP: netip.MustParseAddr("192.168.1.103")}, nil)
	must(t, err)
	if !strings.Contains(got, `"192.168.1.103:443"`) || !strings.Contains(got, `"server_name":"auth.vulpe.dev"`) {
		t.Errorf("approved private row does not dial the approved address: %s", got)
	}

	var seen []string
	var host string
	hook := func(id string, err error) {
		if err != nil {
			seen = append(seen, id)
			host = domain.LeftOutHost(err)
		}
	}
	for _, tgt := range []domain.FwdTarget{
		{Err: &domain.FwdApprovalError{Host: "auth.vulpe.dev", Addr: "192.168.1.103:443"}},
		{Err: &domain.FwdLookupError{Host: "auth.vulpe.dev"}},
	} {
		seen, host = nil, ""
		got, err = build(tgt, hook)
		if err != nil {
			t.Errorf("a left out private row fails the build with a hook: %v", err)
		}
		if strings.Contains(got, "wiki.example.com") && strings.Contains(got, "reverse_proxy") {
			t.Errorf("a private row with no approved forward auth is served: %s", got)
		}
		if !slices.Equal(seen, []string{"t1"}) || host != "wiki.example.com" {
			t.Errorf("left out = %v host %q", seen, host)
		}
		if _, err = build(tgt, nil); err == nil {
			t.Error("no error without a hook")
		}
	}
	// A url the caller never resolved is left out as well.
	seen = nil
	in := privInstall()
	in.OnTile = hook
	tile := domain.TileRoute{TileID: "t1", Upstreams: []string{"web-r1"}, Domains: []store.Domain{row}}
	all, err := domain.BuildAll(in, []domain.TileRoute{tile}, nil, nil)
	must(t, err)
	if !slices.Equal(seen, []string{"t1"}) || strings.Contains(string(all["ctl"]), "reverse_proxy") && strings.Contains(string(all["ctl"]), "web-r1") {
		t.Errorf("unresolved url: seen %v", seen)
	}
}
