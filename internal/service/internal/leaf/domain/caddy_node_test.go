package domain_test

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
)

// One node, nothing named: the per-node config is the old single config.
func TestBuildNodeSingleNodeIdentical(t *testing.T) {
	in := install
	in.PanelHost, in.PanelUpstream = "panel.example.com", "stackrd:8080"
	tiles := one(row("app.example.com", domain.Extras{}))
	ext := []domain.Route{{Host: "x.example.com", Mode: "http", Target: "10.0.0.5:80"}}
	want, err := domain.Build(in, tiles, ext, nil)
	if err != nil {
		t.Fatal(err)
	}
	all, err := domain.BuildAll(in, tiles, []domain.NodeRoute{{Route: ext[0]}}, nil)
	if err != nil || len(all) != 1 || !bytes.Equal(all[""], want) {
		t.Fatalf("single node differs: %v\n%s\n%s", err, all[""], want)
	}
	in.DefaultIngress = "n1"
	all, _ = domain.BuildAll(in, tiles, []domain.NodeRoute{{Route: ext[0]}}, nil)
	if len(all) != 1 || !bytes.Equal(all["n1"], want) {
		t.Fatal("a named default ingress node changed the config")
	}
}

func TestBuildAllPerIngressNode(t *testing.T) {
	in := install
	in.PanelHost, in.PanelUpstream, in.DefaultIngress = "panel.example.com", "stackrd:8080", "head"
	local := one(row("local.example.com", domain.Extras{}))[0]
	local.IngressNode, local.Node = "head", "head"
	remote := one(row("far.example.com", domain.Extras{}))[0]
	remote.IngressNode, remote.Node, remote.VIP = "edge", "w2", "10.9.0.7"
	def := one(row("def.example.com", domain.Extras{}))[0] // no ingress node: the default
	all, err := domain.BuildAll(in, []domain.TileRoute{local, remote, def},
		[]domain.NodeRoute{{Route: domain.Route{Host: "r.example.com", Mode: "http", Target: "1.2.3.4:80"}, IngressNode: "edge"}}, nil)
	if err != nil || len(all) != 2 {
		t.Fatalf("%v %d", err, len(all))
	}
	head, edge := string(all["head"]), string(all["edge"])
	for _, h := range []string{"panel.example.com", "local.example.com", "def.example.com"} {
		if !strings.Contains(head, h) || strings.Contains(edge, h) {
			t.Errorf("%s belongs on head only", h)
		}
	}
	for _, h := range []string{"far.example.com", "r.example.com"} {
		if !strings.Contains(edge, h) || strings.Contains(head, h) {
			t.Errorf("%s belongs on edge only", h)
		}
	}
	if !strings.Contains(edge, `"10.9.0.7:8080"`) || strings.Contains(edge, "web-r1") {
		t.Errorf("cross-node upstream should be the VIP: %s", edge)
	}
	if !strings.Contains(head, `"web-r1:8080"`) {
		t.Errorf("same-node upstream should stay container names: %s", head)
	}
}

// Every ingress node gets the trusted proxies: "through" and "visitors" on a
// worker's Caddy read the same list.
func TestBuildAllTrustedProxiesOnEveryIngress(t *testing.T) {
	in := install
	in.DefaultIngress = "ctl"
	in.TrustedProxies = []string{"192.168.1.100/32"}
	in.IngressNodes = []string{"w1"}
	all, err := domain.BuildAll(in, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"ctl", "w1"} {
		if !strings.Contains(string(all[n]), "192.168.1.100/32") {
			t.Errorf("%s lost the trusted proxy", n)
		}
	}
}

// A worker has no wildcard of its own: an exact managed host goes DNS-01
// first and falls back to HTTP-01. The controller still shares its managed
// certificates.
func TestBuildAllDNSChallengeByIngress(t *testing.T) {
	in := install
	in.ControllerID, in.DefaultIngress, in.Managed = "ctl", "w1", []string{"example.com"}
	in.Accounts = []domain.Account{{Host: "b.example.com", Email: "ops@example.com"}}
	ctl := one(row("api.a.example.com", domain.Extras{}))[0]
	ctl.IngressNode = "ctl"
	exact := one(row("web.b.example.com", domain.Extras{}))[0]
	wild := one(row("*.c.example.com", domain.Extras{}))[0]
	for range 2 {
		all, err := domain.BuildAll(in, []domain.TileRoute{ctl, exact, wild}, nil, nil)
		must(t, err)
		for n, cfg := range all {
			s := string(cfg)
			if strings.Contains(s, "{env.") || strings.Contains(s, "token") {
				t.Errorf("%s: secret in config", n)
			}
		}
		if !strings.Contains(string(all["ctl"]), `"automate":["*.a.example.com"]`) {
			t.Errorf("controller: %s", all["ctl"])
		}
		cfg := string(all["w1"])
		if strings.Contains(cfg, "*.b.example.com") || !strings.Contains(cfg, `"subjects":["*.c.example.com"]`) || !strings.Contains(cfg, `"provider":{"name":"stackr"}`) || !strings.Contains(cfg, `"email":"ops@example.com"`) || !strings.Contains(cfg, `"subjects":["web.b.example.com"]`) || !strings.Contains(cfg, `"issuers":[{"challenges":{"dns":{"provider":{"name":"stackr"}}},"email":"ops@example.com","module":"acme"},{"email":"ops@example.com","module":"acme"}],"subjects":["web.b.example.com"]`) {
			t.Errorf("worker: %s", cfg)
		}
	}
}

// The panel never rides a wildcard: under a managed domain it is automated
// on its own certificate (HTTP-01), and alone it makes no wildcard.
func TestPanelKeepsItsOwnCertificate(t *testing.T) {
	in := install
	in.Managed, in.PanelHost, in.PanelUpstream = []string{"example.com"}, "panel.example.com", "stackrd:8080"
	cfg, err := domain.Build(in, nil, nil, nil)
	must(t, err)
	if strings.Contains(string(cfg), `"automate"`) {
		t.Errorf("panel alone: %s", cfg)
	}
	cfg, err = domain.Build(in, one(row("shop.example.com", domain.Extras{})), nil, nil)
	must(t, err)
	if !strings.Contains(string(cfg), `"automate":["*.example.com","panel.example.com","registry.panel.example.com"]`) {
		t.Errorf("panel beside a wildcard: %s", cfg)
	}
}

// The port-forward probe answers each node's own id, first on both servers.
func TestBuildAllProbe(t *testing.T) {
	in := install
	in.DefaultIngress, in.Probe = "head", "/.well-known/stackr-probe/abc"
	edge := one(row("far.example.com", domain.Extras{}))[0]
	edge.IngressNode = "edge"
	all, err := domain.BuildAll(in, []domain.TileRoute{edge}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for node, cfg := range all {
		probe := `{"handle":[{"body":"` + node + `","handler":"static_response","status_code":200}],"match":[{"path":["/.well-known/stackr-probe/abc"]}],"terminal":true}`
		if got := strings.Count(string(cfg), probe); got != 2 {
			t.Errorf("%s: probe route %d times, want on :80 and :443", node, got)
		}
		if !strings.Contains(string(cfg), `"routes":[`+probe) {
			t.Errorf("%s: the probe is not the first route", node)
		}
	}
}

// A node tagged ingress gets a config (and so its probe) with nothing routed
// to it; a tile on a worker is dialled by VIP even from that worker's Caddy.
func TestBuildAllIngressNodesAndWorkerLocal(t *testing.T) {
	in := install
	in.DefaultIngress, in.IngressNodes, in.Probe = "head", []string{"head", "idle", "w1"}, "/.well-known/stackr-probe/abc"
	local := one(row("w1.example.com", domain.Extras{}))[0]
	local.IngressNode, local.Node, local.VIP = "w1", "w1", "10.210.1.2"
	all, err := domain.BuildAll(in, []domain.TileRoute{local}, nil, nil)
	if err != nil || len(all) != 3 {
		t.Fatalf("%v: %d configs, want head, idle and w1", err, len(all))
	}
	if !strings.Contains(string(all["idle"]), `"body":"idle"`) {
		t.Error("idle ingress node has no probe")
	}
	if w1 := string(all["w1"]); !strings.Contains(w1, `"10.210.1.2:8080"`) || strings.Contains(w1, "web-r1") {
		t.Errorf("worker-local upstream should be the VIP: %s", w1)
	}
}

// tlsPolicy is the part of a Caddy automation policy these tests read.
type tlsPolicy struct {
	Subjects []string `json:"subjects"`
	Issuers  []struct {
		Email      string `json:"email"`
		Challenges struct {
			DNS struct {
				Provider struct {
					Name string `json:"name"`
				} `json:"provider"`
			} `json:"dns"`
		} `json:"challenges"`
	} `json:"issuers"`
}

// issuers reads the policy's issuers in order as dns:email or acme:email.
func (p tlsPolicy) issuers() string {
	var out []string
	for _, i := range p.Issuers {
		kind := "acme"
		if i.Challenges.DNS.Provider.Name != "" {
			kind = "dns"
		}
		out = append(out, kind+":"+i.Email)
	}
	return strings.Join(out, ",")
}

func tlsPolicies(t *testing.T, cfg []byte) []tlsPolicy {
	t.Helper()
	var c struct {
		Apps struct {
			TLS struct {
				Automation struct {
					Policies []tlsPolicy `json:"policies"`
				} `json:"automation"`
			} `json:"tls"`
		} `json:"apps"`
	}
	must(t, json.Unmarshal(cfg, &c))
	return c.Apps.TLS.Automation.Policies
}

// Which certificate each host gets: DNS-01 first for an exact managed host,
// nothing of its own under a wildcard, and never DNS for a panel, closed or
// private name.
func TestExactHostCertificatePolicy(t *testing.T) {
	type check struct {
		host, want string
		first      bool // its policy comes first, ahead of the wildcards
	}
	const exact = "dns:ops@stackr.io,acme:ops@stackr.io"
	two := func(a, b string) []domain.TileRoute {
		ts := append(one(row(a, domain.Extras{})), one(row(b, domain.Extras{}))...)
		ts[1].TileID = "t2"
		return ts
	}
	for _, tc := range []struct {
		name, node string
		edit       func(*domain.Install)
		tiles      []domain.TileRoute
		checks     []check
		noDNS      bool // no DNS challenge anywhere in the config
	}{
		{"worker exact host", "w1", nil, one(row("app.example.com", domain.Extras{})),
			[]check{{"app.example.com", exact, true}}, false},
		{"worker apex", "w1", nil, one(row("example.com", domain.Extras{})),
			[]check{{"example.com", exact, true}}, false},
		{"controller scope root", "ctl", func(in *domain.Install) { in.Managed = []string{"apps.example.com"} },
			one(row("apps.example.com", domain.Extras{})), []check{{"apps.example.com", exact, true}}, false},
		{"controller under shared wildcard", "ctl", nil, one(row("app.example.com", domain.Extras{})),
			[]check{{"app.example.com", "", false}, {"*.example.com", "dns:ops@stackr.io", false}}, false},
		{"worker explicit wildcard beside exact", "w1", nil, two("*.example.com", "app.example.com"),
			[]check{{"*.example.com", "dns:ops@stackr.io", false}, {"app.example.com", "", false}}, false},
		{"worker explicit wildcard only", "w1", nil, one(row("*.example.com", domain.Extras{})),
			[]check{{"*.example.com", "dns:ops@stackr.io", false}}, false},
		{"worker closed and private", "w1", func(in *domain.Install) {
			in.ClosedHosts, in.PrivateHosts = []string{"secret.example.com"}, []string{"priv.example.com"}
		}, two("secret.example.com", "priv.example.com"),
			[]check{{"secret.example.com", "", false}, {"priv.example.com", "", false}}, true},
		{"controller panel and registry", "ctl", func(in *domain.Install) {
			in.PanelHost, in.PanelUpstream = "panel.example.com", "stackrd:8080"
		}, nil, []check{{"panel.example.com", "", false}, {"registry.panel.example.com", "", false}}, true},
		{"worker panel and registry", "w1", func(in *domain.Install) {
			in.PanelHost, in.PanelUpstream = "panel.example.com", "stackrd:8080"
		}, nil, []check{{"panel.example.com", "", false}, {"registry.panel.example.com", "", false}}, true},
		{"mixed case panel", "ctl", func(in *domain.Install) {
			in.PanelHost, in.PanelUpstream = "Panel.Example.com", "stackrd:8080"
		}, nil, []check{{"Panel.Example.com", "", false}, {"registry.Panel.Example.com", "", false}}, true},
		{"mixed case panel keeps its account email", "ctl", func(in *domain.Install) {
			in.PanelHost, in.PanelUpstream = "Panel.Example.com", "stackrd:8080"
			in.Accounts = []domain.Account{{Host: "example.com", Email: "a@example.com"}}
		}, nil, []check{{"Panel.Example.com", "acme:a@example.com", false}}, true},
		{"unmanaged host", "w1", func(in *domain.Install) { in.Managed = nil },
			one(row("app.example.com", domain.Extras{})), []check{{"app.example.com", "", false}}, true},
		{"host outside the scope", "ctl", func(in *domain.Install) { in.Managed = []string{"apps.example.com"} },
			one(row("www.example.com", domain.Extras{})), []check{{"www.example.com", "", false}}, true},
		{"explicit wildcard one issuer", "w1", nil, one(row("*.example.com", domain.Extras{})),
			[]check{{"*.example.com", "dns:ops@stackr.io", true}}, false},
		{"account email on both issuers", "w1", func(in *domain.Install) {
			in.Accounts = []domain.Account{{Host: "example.com", Email: "a@example.com"}}
		}, one(row("app.example.com", domain.Extras{})),
			[]check{{"app.example.com", "dns:a@example.com,acme:a@example.com", true}}, false},
		// Rows reach the policies lower case already, so the subject is
		// the lower-case host, as it was before.
		{"mixed case host", "w1", func(in *domain.Install) {
			in.Accounts = []domain.Account{{Host: "example.com", Email: "a@example.com"}}
		}, one(row("App.Example.com", domain.Extras{})),
			[]check{{"app.example.com", "dns:a@example.com,acme:a@example.com", true}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := install
			in.Managed = []string{"example.com"}
			in.ControllerID, in.DefaultIngress = "ctl", tc.node
			if tc.edit != nil {
				tc.edit(&in)
			}
			cfg, err := domain.BuildNode(tc.node, in, tc.tiles, nil, nil)
			must(t, err)
			s := string(cfg)
			if tc.noDNS && strings.Contains(s, `"challenges"`) {
				t.Errorf("a DNS challenge in the config: %s", s)
			}
			pols := tlsPolicies(t, cfg)
			for _, c := range tc.checks {
				if !strings.Contains(s, c.host) {
					t.Errorf("%s is not in the config, the check proves nothing", c.host)
					continue
				}
				idx := slices.IndexFunc(pols, func(p tlsPolicy) bool { return slices.Contains(p.Subjects, c.host) })
				got := ""
				if idx >= 0 {
					got = pols[idx].issuers()
				}
				if got != c.want {
					t.Errorf("%s: issuers %q, want %q: %s", c.host, got, c.want, s)
				}
				if c.first && idx != 0 {
					t.Errorf("%s: policy %d, want the first", c.host, idx)
				}
			}
		})
	}
}
