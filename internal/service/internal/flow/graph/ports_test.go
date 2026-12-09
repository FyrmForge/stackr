package graph

import "testing"

func TestPortsText(t *testing.T) {
	cases := []struct {
		ports []Port
		want  string
	}{
		{nil, ""},
		{[]Port{{"80/tcp", 80}}, "80/tcp"},
		{[]Port{{"53/udp", 53}, {"53/tcp", 53}}, "53/udp, 53/tcp"},
		{[]Port{{"53/udp", 53}, {"53/tcp", 53}, {"80/tcp", 80}}, "53/udp +2"},
		{[]Port{{"8443/tcp", 1}, {"8444/tcp", 1}}, "8443/tcp +1"},
	}
	for _, c := range cases {
		if got, _ := (Node{Ports: c.ports}).PortsText(); got != c.want {
			t.Errorf("%v = %q, want %q", c.ports, got, c.want)
		}
	}
	if _, title := (Node{Ports: cases[2].ports}).PortsText(); title != "53/udp -> 53, 53/tcp -> 53" {
		t.Errorf("title = %q", title)
	}
}

// The server card goes under the other system cards; a lone one sits level
// with its tile; a saved card never moves.
func TestServerCardPlacement(t *testing.T) {
	srv := systemNode(KindServer)
	v := envView([]Node{tileNode("a1"), tileNode("a2"), systemNode(KindProxy), systemNode(KindInternet), srv},
		Edge{Kind: EdgeIngress, From: KindProxy, To: "a1"},
		Edge{Kind: EdgePort, From: KindServer, To: "a2"},
		Edge{Kind: EdgeEgress, From: "a1", To: KindInternet})
	arrange(&v, nil)
	n := nodesByID(v)
	if n[KindServer].X != colSystemX || n[KindServer].Y <= n[KindProxy].Y || n[KindServer].Y <= n[KindInternet].Y {
		t.Errorf("server %+v not under proxy %+v and internet %+v", n[KindServer], n[KindProxy], n[KindInternet])
	}
	checkInvariants(t, v)

	v = envView([]Node{tileNode("a1"), srv}, Edge{Kind: EdgePort, From: KindServer, To: "a1"})
	arrange(&v, nil)
	if n := nodesByID(v); n[KindServer].Y != n["a1"].Y {
		t.Errorf("lone server y %d, its tile y %d", n[KindServer].Y, n["a1"].Y)
	}
}

func TestServerCardHiddenWithSystem(t *testing.T) {
	v := envView([]Node{tileNode("a1"), systemNode(KindServer)}, Edge{Kind: EdgePort, From: KindServer, To: "a1"})
	filter(&v, Show{Refs: true})
	if len(v.Nodes) != 1 || len(v.Edges) != 0 {
		t.Errorf("nodes %d edges %d, want the server card and its edge gone", len(v.Nodes), len(v.Edges))
	}
}

// An entry card sits left of the system column, level with the proxy, and
// every other card sits where it would without it.
func TestEntryCardColumn(t *testing.T) {
	nodes := func(extra ...Node) []Node {
		return append([]Node{tileNode("a1"), tileNode("a2"), systemNode(KindProxy), systemNode(KindInternet), systemNode(KindServer)}, extra...)
	}
	edges := []Edge{
		{Kind: EdgeIngress, From: KindProxy, To: "a1"},
		{Kind: EdgePort, From: KindServer, To: "a2"},
		{Kind: EdgeEgress, From: "a1", To: KindInternet},
	}
	before := envView(nodes(), edges...)
	arrange(&before, nil)
	with := envView(nodes(systemNode("e2"), systemNode("e1")), append(edges, Edge{Kind: EdgeEntry, From: "e1", To: KindProxy}, Edge{Kind: EdgeEntry, From: "e2", To: KindProxy})...)
	for i := range with.Nodes {
		if id := with.Nodes[i].ID; id == "e1" || id == "e2" {
			with.Nodes[i].Kind = KindEntry
		}
	}
	arrange(&with, nil)
	b, w := nodesByID(before), nodesByID(with)
	for id, n := range b {
		if w[id].X != n.X || w[id].Y != n.Y {
			t.Errorf("%s moved from %d,%d to %d,%d", id, n.X, n.Y, w[id].X, w[id].Y)
		}
	}
	if w["e1"].X != colEntryX || w["e1"].Y != w[KindProxy].Y || w["e2"].X != colEntryX || w["e2"].Y <= w["e1"].Y {
		t.Errorf("entries %+v %+v, proxy %+v", w["e1"], w["e2"], w[KindProxy])
	}
	wall(&with)
	wall(&before)
	if with.Divider != before.Divider {
		t.Errorf("divider %d, was %d", with.Divider, before.Divider)
	}
}
