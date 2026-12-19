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
		tier                 Tier
		offered              []connectors.Ingress
		want                 Picked
	}{
		{"apex default", "", "vulpe.dev", z, Tier{}, proxy, Picked{Name: "proxy", Why: "From vulpe.dev."}},
		{"depth 1 default", "", "blog.vulpe.dev", z, Tier{}, proxy, Picked{Name: "proxy", Why: "From vulpe.dev."}},
		{"depth 2 too deep", "", "app.media.vulpe.dev", z, Tier{}, proxy, Picked{Name: Direct, Why: TooDeep}},
		{"no limit", "", "a.b.c.vulpe.dev", z, Tier{}, anyDepth, Picked{Name: "proxy", Why: "From vulpe.dev."}},
		{"explicit wins", "direct", "blog.vulpe.dev", z, Tier{}, proxy, Picked{Name: Direct, Why: ""}},
		{"explicit proxy, no default", "proxy", "blog.vulpe.dev", Zone{Name: "vulpe.dev"}, Tier{}, proxy, Picked{Name: "proxy", Why: ""}},
		{"explicit too deep", "proxy", "app.media.vulpe.dev", Zone{Name: "vulpe.dev"}, Tier{}, proxy, Picked{Name: Direct, Why: TooDeep}},
		{"explicit at the limit", "proxy", "blog.vulpe.dev", Zone{Name: "vulpe.dev"}, Tier{}, proxy, Picked{Name: "proxy", Why: ""}},
		{"no default", "", "blog.vulpe.dev", Zone{Name: "vulpe.dev"}, Tier{}, proxy, Picked{Name: Direct, Why: ""}},
		{"default not offered", "", "blog.vulpe.dev", z, Tier{}, nil, Picked{Name: Direct, Why: ""}},
		{"case and dot", "", "Blog.Vulpe.Dev.", z, Tier{}, proxy, Picked{Name: "proxy", Why: "From vulpe.dev."}},
		{"tier default beats zone", "", "blog.vulpe.dev", z, Tier{"tier", "tier prod", "proxy"}, proxy, Picked{Name: "proxy", Why: "From tier prod."}},
		{"tier direct beats zone", "", "blog.vulpe.dev", z, Tier{"tier", "tier prod", "direct"}, proxy, Picked{Name: Direct, Why: ""}},
		{"explicit beats tier", "direct", "blog.vulpe.dev", z, Tier{"tier", "tier prod", "proxy"}, proxy, Picked{Name: Direct, Why: ""}},
		{"tier default too deep", "", "app.media.vulpe.dev", z, Tier{"pr", "PR default", "proxy"}, proxy, Picked{Name: Direct, Why: TooDeep}},
		{"tier default not offered", "", "blog.vulpe.dev", z, Tier{"pr", "PR default", "proxy"}, nil, Picked{Name: Direct, Why: ""}},
		{"pr default reason", "", "blog.vulpe.dev", Zone{Name: "vulpe.dev"}, Tier{"pr", "PR default", "proxy"}, proxy, Picked{Name: "proxy", Why: "From PR default."}},
	} {
		if got := Pick(c.explicit, c.host, c.z, c.tier, c.offered); got.Name != c.want.Name || got.Why != c.want.Why {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestPickSource(t *testing.T) {
	z := Zone{Name: "vulpe.dev", Default: "proxy"}
	tier := Tier{SrcTier, "tier prod", "proxy"}
	for _, c := range []struct {
		name, explicit, want string
		z                    Zone
		tier                 Tier
	}{
		{"host", "direct", SrcHost, z, tier},
		{"tier", "", SrcTier, z, tier},
		{"pr", "", SrcPR, z, Tier{SrcPR, "PR default", "proxy"}},
		{"zone", "", SrcZone, z, Tier{}},
		{"nothing", "", SrcDefault, Zone{Name: "vulpe.dev"}, Tier{}},
	} {
		if got := Pick(c.explicit, "blog.vulpe.dev", c.z, c.tier, proxy).Source; got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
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
