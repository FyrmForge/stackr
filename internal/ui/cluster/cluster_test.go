package cluster_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/ui/cluster"
	"github.com/FyrmForge/stackr/internal/ui/graph"
)

func envs(health ...string) []cluster.Env {
	var out []cluster.Env
	for i, h := range health {
		out = append(out, cluster.Env{Name: "acme/web/e" + string(rune('a'+i)), Href: "/acme/web/e", Health: h})
	}
	return out
}

func sample() cluster.Map {
	return cluster.Map{
		Nodes: []cluster.Node{
			{ID: "h", Name: "home", Role: "controller", Status: "online", Tags: []string{"ingress", "egress"},
				Domains: []string{"home.example.com", "a.example.com", "b.example.com"}, ExitOwn: []string{"smoke/web/dev"},
				Envs: envs("healthy", "degraded", "healthy", "stopped", "healthy")},
			{ID: "n", Name: "nas", Role: "worker", Status: "online", Arch: "arm64", Envs: envs("down"), Tags: []string{"ingress"}, NoForward: true},
			{ID: "f", Name: "fsn1", Role: "worker", Status: "online", Docker: "29.9.0", Arch: "amd64", Public: []string{"203.0.113.5"},
				Tags: []string{"ingress"}, Domains: []string{"shop.example.com"}, ExitOwn: []string{"acme/prod/web"}, ExitOthers: []string{"x/y/z"},
				Envs: envs("moving")},
			{ID: "g", Name: "fsn2", Role: "worker", Status: "unreachable", ReachedVia: []string{"fsn1"}},
		},
		Nets: []cluster.Net{
			{ID: "192.168.1.0/24", CIDR: "192.168.1.0/24", Nodes: []string{"h", "n"}, Router: true, Forward: "h"},
			{ID: "10.20.0.0/24", CIDR: "10.20.0.0/24", Nodes: []string{"f", "g"}},
		},
		Links: []cluster.Link{
			{A: "h", B: "n", Kind: "LAN", MS: 0.3},
			{A: "h", B: "f", Kind: "internet", MS: 21},
			{A: "f", B: "g", Kind: "private", MS: -1},
		},
		Backups: []cluster.Backup{{ID: "b", Name: "nightly", Nodes: []string{"n"}}},
	}
}

func render(t *testing.T) string {
	t.Helper()
	m := sample()
	var sb strings.Builder
	v := cluster.Build(m, cluster.Base, nil, nil)
	v.Events = cluster.Base + "/events?n=x"
	if err := cluster.Page(v, m).Render(context.Background(), &sb); err != nil {
		t.Fatal(err)
	}
	return sb.String()
}

func TestMapDraws(t *testing.T) {
	body := render(t)
	if got := cluster.Subtitle(sample()); got != "4 nodes · 2 networks" { // the shell's bar shows it
		t.Errorf("subtitle %q", got)
	}
	for _, want := range []string{
		`node-id="node:h"`, `node-id="node:f"`,
		`hx-get="/-/admin/nodes/f"`, `hx-push-url="?drawer=node:f"`, // a node opens its drawer
		`node-id="nat:192.168.1.0/24"`, ">NAT<", "192.168.1.0/24", "behind a router",
		`node-id="internet:nat:192.168.1.0/24"`, `node-id="internet:node:f"`, `node-id="s3:b"`, "S3 · nightly",
		`members="nat:192.168.1.0/24 node:h node:n"`, // a box holds its NAT and nodes
		">0.3 ms<", ">21 ms<", // tunnels say only their latency; colour says internet or private
		// The internet card opens its drawer; the map lists nothing itself.
		`hx-get="/-/cluster/internet?from=nat%3A192.168.1.0%2F24"`, `hx-push-url="?drawer=internet%3Anat%3A192.168.1.0%2F24"`,
		`hx-get="/-/cluster/internet?from=node%3Af"`,
		"+2 more", // five envs: three listed, the rest counted
		"Not answering", "Healthy", "Moving",
		"Public IP", "203.0.113.5", "No public IP",
		"docker 29.9.0 · amd64", ">arm64<", // docker unknown: the arch alone
		"No port forward",
		"Reached via", // a routed node names its hop
		"encrypted tunnel, internet", "encrypted tunnel, private", ">ingress<", ">egress<", "port forward",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	for _, want := range []string{
		`data-edge-kind="ingress" data-from="internet:nat:192.168.1.0/24" data-to="nat:192.168.1.0/24"`,
		`data-edge-kind="forward" data-from="nat:192.168.1.0/24" data-to="node:h"`,
		// one node's ingress and egress share its own internet card
		`data-edge-kind="ingress" data-from="internet:node:f" data-to="node:f"`,
		`data-edge-kind="egress" data-from="node:f" data-to="internet:node:f"`,
		`data-edge-kind="tunnel-lan" data-from="node:h" data-to="node:n"`,
		`data-edge-kind="tunnel" data-from="node:h" data-to="node:f"`,
		`data-edge-kind="backup" data-from="node:n" data-to="s3:b"`,
		"data-edge-core", // a tunnel is drawn as a pipe
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks edge %s", want)
		}
	}
	// Tunnels name no kind and ingress and egress carry no label at all.
	for _, bad := range []string{">LAN ·", ">internet ·", ">private<", "egress ·", "home.example.com +2"} {
		if strings.Contains(body, bad) {
			t.Errorf("page still labels an edge %q", bad)
		}
	}
	// No shared internet card: two public sources, two cards; a tunnel over
	// the internet stays node to node.
	if strings.Contains(body, `node-id="internet"`) || strings.Count(body, `node-id="internet:`) != 2 {
		t.Errorf("want two per-source internet cards and no shared one")
	}
	// home lists three envs and the "+N more" row inside its card.
	if got := strings.Count(body, `hx-trigger="click consume"`); got != 4+1+1 {
		t.Errorf("%d env rows, want home 4, nas 1, fsn1 1", got)
	}
	// The refresh is the page's stream, as every canvas has one.
	if !strings.Contains(body, `sse-connect="/-/cluster/events?n=x"`) || strings.Contains(body, `hx-trigger="every 3s"`) {
		t.Error("map refresh is not the page stream")
	}
	// The canvas fits the map above the legends it finds by this hook.
	if !strings.Contains(body, `<div data-legend`) {
		t.Error("the env health legend lacks data-legend")
	}
}

// Cards never overlap each other, and every box holds its cards.
// A behind node's card says so; an expired cert says rejoin and opens the
// node's drawer; a cert near its end counts the days.
func TestCardNotes(t *testing.T) {
	m := sample()
	m.Nodes[1].Warnings = []cluster.Warning{{Kind: "version", Label: "behind"}}
	m.Nodes[2].Warnings = []cluster.Warning{{Kind: "cert", Label: "Cert expired, rejoin needed", Critical: true}}
	m.Nodes[3].Warnings = []cluster.Warning{{Kind: "version", Label: "too old", Critical: true}, {Kind: "cert", Label: "Cert expires in 9 days"},
		{Kind: "clock", Label: "Clock 2m ahead", Detail: "Its clock is 2m ahead of the panel."}}
	m.Nodes[0].Warnings = []cluster.Warning{{Kind: "proxy", Label: "Proxy behind since 14:05", Detail: "The node has not taken the new proxy config yet."}}
	var sb strings.Builder
	if err := cluster.Page(cluster.Build(m, cluster.Base, nil, nil), m).Render(context.Background(), &sb); err != nil {
		t.Fatal(err)
	}
	body := sb.String()
	for _, want := range []string{">behind<", ">too old<", "Cert expired, rejoin needed", "Cert expires in 9 days", ">Clock 2m ahead<", ">Proxy behind since 14:05<", `title="Its clock is 2m ahead of the panel."`} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(render(t), "behind<") || strings.Contains(render(t), "Cert ") || strings.Contains(render(t), "Proxy") {
		t.Error("a healthy map shows a note")
	}
}

func TestMapNoOverlap(t *testing.T) {
	v := cluster.Build(sample(), cluster.Base, nil, nil)
	byID := map[string]int{}
	for i, n := range v.Nodes {
		byID[n.ID] = i
	}
	for i, a := range v.Nodes {
		for _, m := range a.Members {
			b := v.Nodes[byID[m]]
			if b.X < a.X || b.Y < a.Y || b.X+b.W > a.X+a.W || b.Y+b.H > a.Y+a.H {
				t.Errorf("%s is not inside %s", b.ID, a.ID)
			}
		}
		if len(a.Members) > 0 {
			continue
		}
		for _, b := range v.Nodes[i+1:] {
			if len(b.Members) == 0 && a.X < b.X+b.W && b.X < a.X+a.W && a.Y < b.Y+b.H && b.Y < a.Y+a.H {
				t.Errorf("%s and %s overlap", a.ID, b.ID)
			}
		}
	}
}

// A dropped card stays where it was put and its box wraps it; a box's own
// drop is not kept (it goes where its cards are).
func TestMapPlaced(t *testing.T) {
	m := sample()
	at := func(id string) (x, y, w, h int) {
		for _, n := range cluster.Build(m, cluster.Base, nil, nil).Nodes {
			if n.ID == id {
				return n.X, n.Y, n.W, n.H
			}
		}
		t.Fatalf("no %s", id)
		return
	}
	m.Placed = map[string][2]int{"node:f": {2000, 1500}}
	if x, y, _, _ := at("node:f"); x != 2000 || y != 1500 {
		t.Errorf("fsn1 at %d,%d, want 2000,1500", x, y)
	}
	bx, by, bw, bh := at("net:10.20.0.0/24")
	if bx > 2000 || by > 1500 || bx+bw < 2000+240 || by+bh < 1500+164 {
		t.Errorf("box %d,%d %dx%d does not hold fsn1", bx, by, bw, bh)
	}
	for id, want := range map[string]bool{"node:f": true, "nat:x": true, "internet:node:f": true, "internet": false, "s3:b": true, "net:x": false, "env:f:0": false} {
		if cluster.Movable(id) != want {
			t.Errorf("Movable(%s) = %v", id, !want)
		}
	}
}

// A network with one node draws no box; the node and its NAT stand alone.
func TestMapSingleNodeNetNoBox(t *testing.T) {
	m := sample()
	m.Nets[1].Nodes = []string{"f"}
	m.Nets[0].Nodes = []string{"h"}
	ids := map[string]bool{}
	for _, n := range cluster.Build(m, cluster.Base, nil, nil).Nodes {
		ids[n.ID] = true
	}
	for id, want := range map[string]bool{"net:10.20.0.0/24": false, "net:192.168.1.0/24": false, "node:f": true, "node:h": true, "nat:192.168.1.0/24": true} {
		if ids[id] != want {
			t.Errorf("%s drawn = %v, want %v", id, ids[id], want)
		}
	}
}

// A remembered tunnel to an offline node is drawn down; a node cut off
// behind a down hop says so in the warning colour.
func TestMapDownTunnelAndHop(t *testing.T) {
	m := sample()
	m.Links = append(m.Links, cluster.Link{A: "h", B: "n", Kind: "LAN", MS: -1, Down: true})
	m.Nodes[0].ReachedVia, m.Nodes[0].ViaDown = []string{"h4"}, []string{"h4"}
	m.Nodes[0].Public = nil
	v := cluster.Build(m, cluster.Base, nil, nil)
	found := false
	for _, e := range v.Edges {
		found = found || (e.Kind == "tunnel-down" && e.Label == "down")
	}
	if !found {
		t.Error("no tunnel-down edge")
	}
	var b strings.Builder
	if err := cluster.Page(v, m).Render(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "h4 (down)") || !strings.Contains(b.String(), "tunnel down") {
		t.Error("page lacks the down hop or the legend row")
	}
}

// Default spots: boxes stacked, one row each; the NAT, then the node it
// forwards to; an internet card above each source; tunnels fan out wider.
func TestMapLayout(t *testing.T) {
	v := cluster.Build(sample(), cluster.Base, nil, nil)
	at := map[string][4]int{}
	for _, n := range v.Nodes {
		at[n.ID] = [4]int{n.X, n.Y, n.W, n.H}
	}
	home, lan := at["net:192.168.1.0/24"], at["net:10.20.0.0/24"]
	if lan[1] < home[1]+home[3]+100 {
		t.Errorf("boxes not stacked with a gap: %v then %v", home, lan)
	}
	nat, h, n := at["nat:192.168.1.0/24"], at["node:h"], at["node:n"]
	if nat[0] >= h[0] || h[0] >= n[0] || h[1] != n[1] {
		t.Errorf("row order NAT %v, forward target %v, rest %v", nat, h, n)
	}
	f, g := at["node:f"], at["node:g"]
	if f[0] >= g[0] || f[1] != g[1] {
		t.Errorf("public node %v not first in the row before %v", f, g)
	}
	// Each internet card sits above its own source, outside that box.
	for src, b := range map[string][4]int{"nat:192.168.1.0/24": home, "node:f": lan} {
		in := at["internet:"+src]
		if in[2] == 0 || in[1]+in[3] > b[1] {
			t.Errorf("internet card of %s %v not above its box %v", src, in, b)
		}
	}
	if v.FanGap == 0 {
		t.Error("cluster map keeps the default fan gap")
	}
}

// A tunnel's line points from the side that dials to the side that waits;
// both dialling, or nothing known, draws no arrow. Every line opens its drawer.
func TestTunnelArrows(t *testing.T) {
	m := sample()
	dial, wait := cluster.End{Dials: true, Endpoint: "203.0.113.5:51820"}, cluster.End{}
	m.Links[0].Ends = [2]cluster.End{dial, dial} // h-n: both dial, no arrow
	m.Links[1].Ends = [2]cluster.End{wait, dial} // h-f: f dials h
	m.Links[2].Ends = [2]cluster.End{dial, wait} // f-g: f dials g
	got := map[string]graph.Edge{}
	for _, e := range cluster.Build(m, cluster.Base, nil, nil).Edges {
		if strings.HasPrefix(e.Kind, "tunnel") {
			got[e.From+">"+e.To] = e
			got[e.To+">"+e.From] = e
		}
	}
	for _, c := range []struct {
		from, to string
		dir      bool
	}{{"node:h", "node:n", false}, {"node:f", "node:h", true}, {"node:f", "node:g", true}} {
		e, ok := got[c.from+">"+c.to]
		if !ok || e.Dir != c.dir || (c.dir && (e.From != c.from || e.To != c.to)) {
			t.Errorf("edge %s to %s = %+v, want dir %v", c.from, c.to, e, c.dir)
		}
		if e.Drawer == "" || !strings.HasPrefix(e.Push, "?drawer=tunnel:") {
			t.Errorf("edge %s to %s opens no tunnel drawer: %+v", c.from, c.to, e)
		}
	}
	// The pair is in one fixed order whichever way it is asked.
	if cluster.TunnelDrawer("b", "a") != cluster.TunnelDrawer("a", "b") || cluster.TunnelDrawer("a", "b") != "/-/cluster/tunnel?a=a&b=b" {
		t.Errorf("tunnel drawer url = %s", cluster.TunnelDrawer("b", "a"))
	}
	if cluster.TunnelPush("b", "a") != "?drawer=tunnel:a:b" {
		t.Errorf("tunnel push = %s", cluster.TunnelPush("b", "a"))
	}
}

// A destination whose address is inside a drawn network is a member of its box;
// one outside, or with no address, stands below the boxes.
func TestBackupInsideItsNetwork(t *testing.T) {
	member := func(addr string) (in, drawn bool) {
		m := sample()
		m.Backups[0].Addr = addr
		for _, n := range cluster.Build(m, cluster.Base, nil, nil).Nodes {
			if n.ID == "net:192.168.1.0/24" {
				in = slices.Contains(n.Members, "s3:b")
			}
			drawn = drawn || n.ID == "s3:b"
		}
		return
	}
	for addr, want := range map[string]bool{"192.168.1.50": true, "8.8.8.8": false, "": false} {
		if in, drawn := member(addr); in != want || !drawn {
			t.Errorf("addr %q: in box %v (want %v), drawn %v", addr, in, want, drawn)
		}
	}
}
