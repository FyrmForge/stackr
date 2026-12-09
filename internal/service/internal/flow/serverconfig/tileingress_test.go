package serverconfig_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/serverconfig"
)

func ingressLive(have string) func(*serverconfig.Live) {
	return func(l *serverconfig.Live) {
		l.Ingress = map[string]serverconfig.IngressLive{
			"example.com": {
				Have: have,
				Check: func(name string) error {
					if name != "proxy" {
						return errors.New("Unknown tile ingress. Choose one of: direct, proxy.")
					}
					return nil
				},
			},
		}
	}
}

func TestDiffDomainTileIngress(t *testing.T) {
	for _, c := range []struct {
		name    string
		file    string
		mut     func(*serverconfig.Live)
		changes []string
		blocker string
	}{
		{
			name: "set",
			file: "domains:\n  - host: example.com\n    tile_ingress: proxy\n",
			mut:  ingressLive(""), changes: []string{"domain-update:tile_ingress"},
		},
		{
			name: "same",
			file: "domains:\n  - host: example.com\n    tile_ingress: Proxy\n",
			mut:  ingressLive("proxy"),
		},
		{
			name: "absent clears",
			file: "domains:\n  - host: example.com\n",
			mut:  ingressLive("proxy"), changes: []string{"domain-update:tile_ingress"},
		},
		{
			name: "direct is the same as absent",
			file: "domains:\n  - host: example.com\n    tile_ingress: direct\n",
			mut:  ingressLive(""),
		},
		{
			name: "unknown name",
			file: "domains:\n  - host: example.com\n    tile_ingress: tunnel\n",
			mut:  ingressLive(""), blocker: "Unknown tile ingress",
		},
		{
			name:    "not managed",
			file:    "domains:\n  - host: example.com\n    tile_ingress: proxy\n",
			blocker: "example.com is not managed by a DNS connector.",
		},
		{
			name:    "new resource",
			file:    "domains:\n  - host: example.com\n  - host: apps.example.net\n    tile_ingress: proxy\n",
			blocker: "apps.example.net is not managed by a DNS connector.",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			var mut []func(*serverconfig.Live)
			if c.mut != nil {
				mut = append(mut, c.mut)
			}
			p := diff(t, c.file, mut...)
			wantKinds(t, p, c.changes...)
			has(t, "blockers", p.Blockers, c.blocker)
		})
	}
}

func TestExportDomainTileIngressRoundTrip(t *testing.T) {
	l := live()
	ingressLive("proxy")(&l)
	out, err := serverconfig.Export(l)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "tile_ingress: proxy") {
		t.Errorf("export lacks the key:\n%s", out)
	}
	f, err := serverconfig.Parse(out)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if p := serverconfig.Diff(f, l); len(p.Changes) != 0 || p.Blocked() {
		t.Errorf("export diffs against itself: %+v\n%s", p, out)
	}
	l = live()
	out, _ = serverconfig.Export(l)
	if strings.Contains(string(out), "tile_ingress") {
		t.Errorf("an unset default is written:\n%s", out)
	}
}

// A file that leaves the key out on a proxied domain makes the node's address
// public: that needs a confirm, so an automatic apply never takes it.
func TestDiffDroppingTileIngressNeedsConfirm(t *testing.T) {
	p := diff(t, "domains:\n  - host: example.com\n", ingressLive("proxy"))
	if !p.Risky() || p.AutoOK() {
		t.Errorf("risky = %v, auto = %v, changes = %+v", p.Risky(), p.AutoOK(), p.Changes)
	}
}

// A rename and a tile_ingress change in one file: the change is named for the
// new host (the file's entry), the live default is read at the old one.
func TestDiffRenameWithTileIngressNamesTheNewHost(t *testing.T) {
	p := diff(t, "domains:\n  - {host: new.com, from: example.com, tile_ingress: proxy}\n", ingressLive(""))
	var got string
	for _, c := range p.Changes {
		if c.Field == "tile_ingress" {
			got = c.Tile
		}
	}
	if got != "new.com" || len(p.Blockers) > 0 {
		t.Errorf("tile_ingress change for %q, blockers %v", got, p.Blockers)
	}
}
