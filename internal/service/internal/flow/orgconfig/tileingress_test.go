package orgconfig_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/orgconfig"
)

func TestDiffDomainTileIngress(t *testing.T) {
	check := func(name string) error {
		if name != "proxy" {
			return errors.New("Unknown tile ingress. Choose one of: direct, proxy.")
		}
		return nil
	}
	managed := func(have string) func(*orgconfig.Live) {
		return func(l *orgconfig.Live) {
			l.Ingress = map[string]orgconfig.IngressLive{"acme.example.com": {Have: have, Check: check}}
		}
	}
	for _, c := range []struct {
		name    string
		extra   string
		live    func(*orgconfig.Live)
		changes int
		blocker string
	}{
		{name: "set", extra: "    tile_ingress: proxy\n", live: managed(""), changes: 1},
		{name: "same", extra: "    tile_ingress: proxy\n", live: managed("proxy")},
		{name: "absent clears", live: managed("proxy"), changes: 1},
		{name: "unknown", extra: "    tile_ingress: tunnel\n", live: managed(""), blocker: "Unknown tile ingress"},
		{name: "not managed", extra: "    tile_ingress: proxy\n", blocker: "acme.example.com is not managed by a DNS connector."},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, err := orgconfig.Parse([]byte(v1 + "domains:\n  - host: acme.example.com\n" + c.extra))
			if err != nil {
				t.Fatal(err)
			}
			l := live()
			if c.live != nil {
				c.live(&l)
			}
			p := orgconfig.Diff(f, l)
			if len(p.Changes) != c.changes {
				t.Errorf("changes = %+v", p.Changes)
			}
			one(t, "blockers", p.Blockers, c.blocker)
		})
	}
}

func TestExportDomainTileIngressRoundTrip(t *testing.T) {
	l := live()
	l.Ingress = map[string]orgconfig.IngressLive{"acme.example.com": {Have: "proxy"}}
	out, err := orgconfig.Export(l)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "tile_ingress: proxy") {
		t.Errorf("export lacks the key:\n%s", out)
	}
	f, err := orgconfig.Parse(out)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if p := orgconfig.Diff(f, l); len(p.Changes) != 0 || p.Blocked() {
		t.Errorf("export diffs against itself: %+v\n%s", p, out)
	}
}

// A file that leaves the key out on a proxied domain makes the node's address
// public: that needs a confirm, so an automatic apply never takes it.
func TestDiffDroppingTileIngressNeedsConfirm(t *testing.T) {
	f, err := orgconfig.Parse([]byte(v1 + "domains:\n  - host: acme.example.com\n"))
	if err != nil {
		t.Fatal(err)
	}
	l := live()
	l.Ingress = map[string]orgconfig.IngressLive{"acme.example.com": {Have: "proxy"}}
	if p := orgconfig.Diff(f, l); !p.Risky() || p.AutoOK() {
		t.Errorf("risky = %v, auto = %v, changes = %+v", p.Risky(), p.AutoOK(), p.Changes)
	}
}
