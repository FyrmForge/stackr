package tileingress

import (
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
)

var proxy = []connectors.Ingress{{Name: "proxy", Label: "Cloudflare proxy", MaxDepth: 1}}
var anyDepth = []connectors.Ingress{{Name: "proxy", Label: "P"}}

func TestPick(t *testing.T) {
	z := Zone{Name: "vulpe.dev", Default: "proxy"}
	for _, c := range []struct {
		name, explicit, host string
		z                    Zone
		offered              []connectors.Ingress
		want                 Picked
	}{
		{"apex default", "", "vulpe.dev", z, proxy, Picked{"proxy", "From vulpe.dev."}},
		{"depth 1 default", "", "blog.vulpe.dev", z, proxy, Picked{"proxy", "From vulpe.dev."}},
		{"depth 2 too deep", "", "app.media.vulpe.dev", z, proxy, Picked{Direct, TooDeep}},
		{"no limit", "", "a.b.c.vulpe.dev", z, anyDepth, Picked{"proxy", "From vulpe.dev."}},
		{"explicit wins", "direct", "blog.vulpe.dev", z, proxy, Picked{Direct, ""}},
		{"explicit proxy, no default", "proxy", "blog.vulpe.dev", Zone{Name: "vulpe.dev"}, proxy, Picked{"proxy", ""}},
		{"explicit too deep", "proxy", "app.media.vulpe.dev", Zone{Name: "vulpe.dev"}, proxy, Picked{Direct, TooDeep}},
		{"explicit at the limit", "proxy", "blog.vulpe.dev", Zone{Name: "vulpe.dev"}, proxy, Picked{"proxy", ""}},
		{"no default", "", "blog.vulpe.dev", Zone{Name: "vulpe.dev"}, proxy, Picked{Direct, ""}},
		{"default not offered", "", "blog.vulpe.dev", z, nil, Picked{Direct, ""}},
		{"case and dot", "", "Blog.Vulpe.Dev.", z, proxy, Picked{"proxy", "From vulpe.dev."}},
	} {
		if got := Pick(c.explicit, c.host, c.z, c.offered); got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestDepth(t *testing.T) {
	for host, want := range map[string]int{"vulpe.dev": 0, "blog.vulpe.dev": 1, "app.media.vulpe.dev": 2} {
		if got := depth(host, "vulpe.dev"); got != want {
			t.Errorf("%s: %d, want %d", host, got, want)
		}
	}
}

func TestCheck(t *testing.T) {
	z := Zone{Name: "vulpe.dev"}
	for _, c := range []struct {
		name, explicit, host, errHas string
		offered                      []connectors.Ingress
	}{
		{"empty", "", "a.b.vulpe.dev", "", proxy},
		{"direct always", "direct", "a.b.vulpe.dev", "", nil},
		{"on offer", "proxy", "blog.vulpe.dev", "", proxy},
		{"unknown lists offers", "tunnel", "blog.vulpe.dev", "direct, proxy", proxy},
		{"too deep", "proxy", "a.b.vulpe.dev", TooDeep, proxy},
	} {
		err := Check(c.explicit, c.host, z, c.offered)
		switch {
		case c.errHas == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.errHas != "" && (err == nil || !strings.Contains(err.Error(), c.errHas)):
			t.Errorf("%s: err %v, want it to hold %q", c.name, err, c.errHas)
		}
	}
}
