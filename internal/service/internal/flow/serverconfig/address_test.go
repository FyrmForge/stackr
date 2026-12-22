package serverconfig_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/serverconfig"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func TestParseNodeAddress(t *testing.T) {
	f := parse(t, "nodes:\n  a: {public_ip: automatic}\n  e: {public_ip: Off}\n  b: {public_ip: 203.0.113.9, tags: [storage]}\n  c: {public_ip: '::ffff:203.0.113.10'}\n  d: {tags: [egress]}\n")
	if p := f.Nodes["a"].PublicIP; p == nil || *p != "automatic" {
		t.Errorf("a = %v, want automatic", p)
	}
	if p := f.Nodes["e"].PublicIP; p == nil || *p != "off" {
		t.Errorf("e = %v, want off", p)
	}
	if p := f.Nodes["b"].PublicIP; p == nil || *p != "203.0.113.9" || !slices.Equal(f.Nodes["b"].Tags, []string{"storage"}) {
		t.Errorf("b = %+v, want the address and its tags", f.Nodes["b"])
	}
	if p := f.Nodes["c"].PublicIP; p == nil || *p != "203.0.113.10" {
		t.Errorf("c = %v, want the mapped address unmapped", p)
	}
	if f.Nodes["d"].PublicIP != nil {
		t.Errorf("d = %v, want not managed", f.Nodes["d"].PublicIP)
	}
	for name, file := range map[string]string{
		"private":  "nodes:\n  a: {public_ip: 10.0.0.1}\n",
		"loopback": "nodes:\n  a: {public_ip: 127.0.0.1}\n",
		"word":     "nodes:\n  a: {public_ip: home}\n",
		"empty":    "nodes:\n  a: {public_ip: ''}\n",
	} {
		if _, err := serverconfig.Parse([]byte(v1 + file)); err == nil || !strings.Contains(err.Error(), "nodes.a: public_ip") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := serverconfig.Parse([]byte(v1 + "nodes:\n  a: {public_ip: ''}\n")); err == nil || !strings.Contains(err.Error(), "automatic") || !strings.Contains(err.Error(), "off") {
		t.Errorf("empty must name the two words: %v", err)
	}
}

func TestDiffNodeAddress(t *testing.T) {
	typed := func(l *serverconfig.Live) {
		withNodes(l)
		l.Nodes[1].PublicIP = "203.0.113.5" // h3 is Fixed, the others Automatic
	}
	offH4 := func(l *serverconfig.Live) {
		typed(l)
		l.Nodes[2].PublicIP = "off" // h4 is Off
	}
	for _, c := range []struct {
		name    string
		file    string
		mut     func(*serverconfig.Live)
		changes []string
		impact  string
	}{
		{name: "absent is not managed", file: sameNodes},
		{name: "same typed address", file: "nodes:\n  h3: {public_ip: 203.0.113.5}\n  h4: {public_ip: automatic}\n"},
		{name: "fixed to automatic moves records", file: "nodes:\n  h3: {public_ip: automatic}\n", changes: []string{"node-address:public_ip"}, impact: "records that point at 203.0.113.5"},
		{name: "a typed IPv6 to automatic names no test", file: "nodes:\n  h3: {public_ip: automatic}\n", mut: func(l *serverconfig.Live) {
			typed(l)
			l.Nodes[1].PublicIP = "2001:db8::5"
		}, changes: []string{"node-address:public_ip"}, impact: "records that point at 2001:db8::5 follow the address stackr finds for h3"},
		{name: "automatic to fixed", file: "nodes:\n  h4: {public_ip: 198.51.100.7}\n", changes: []string{"node-address:public_ip"}},
		{name: "fixed to off", file: "nodes:\n  h3: {public_ip: off}\n", changes: []string{"node-address:public_ip"}},
		{name: "fixed to another fixed", file: "nodes:\n  h3: {public_ip: 203.0.113.6}\n", changes: []string{"node-address:public_ip"}},
		{name: "off stays off", file: "nodes:\n  h4: {public_ip: off}\n", mut: offH4},
		{name: "off to automatic", file: "nodes:\n  h4: {public_ip: automatic}\n", mut: offH4, changes: []string{"node-address:public_ip"}, impact: "records h4 holds stay"},
		{name: "off to a typed address", file: "nodes:\n  h4: {public_ip: 198.51.100.7}\n", mut: offH4, changes: []string{"node-address:public_ip"}},
		{name: "automatic to off", file: "nodes:\n  h4: {public_ip: off}\n", changes: []string{"node-address:public_ip"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			mut := typed
			if c.mut != nil {
				mut = c.mut
			}
			p := diff(t, c.file, mut)
			var got []string
			for _, k := range kinds(p) {
				if strings.HasPrefix(k, "node-address") {
					got = append(got, k)
				}
			}
			if !slices.Equal(got, c.changes) {
				t.Fatalf("changes = %q, want %q", got, c.changes)
			}
			imp := strings.Join(p.Impacts(), "|")
			if (c.impact == "") != (imp == "") || !strings.Contains(imp, c.impact) {
				t.Errorf("impacts = %q, want %q", imp, c.impact)
			}
		})
	}
	// a node that has not joined is a gap, never an address change
	p := diff(t, "nodes:\n  h5: {public_ip: 203.0.113.5}\n", typed)
	for _, k := range kinds(p) {
		if strings.HasPrefix(k, "node-address") {
			t.Errorf("a pending node got %s", k)
		}
	}
}

func TestDiffConnectorThrough(t *testing.T) {
	dns := func(can bool, through string) func(*serverconfig.Live) {
		return func(l *serverconfig.Live) {
			withNodes(l)
			l.DNSConnectors = []serverconfig.ConnectorLive{{Connector: store.Connector{ID: "d1", Name: "ns-main"}, CanThrough: can, Through: through}}
		}
	}
	off := func(l *serverconfig.Live) {
		withNodes(l)
		l.DNSConnectors = []serverconfig.ConnectorLive{{Connector: store.Connector{ID: "d1", Name: "ns-main"}, ThroughOff: true}}
	}
	can := func(through string) func(*serverconfig.Live) { return dns(true, through) }
	for _, c := range []struct {
		name    string
		file    string
		mut     func(*serverconfig.Live)
		changes []string
		blocker string
	}{
		{name: "absent is not managed", file: "connectors:\n  - {name: ns-main}\n", mut: can("h3")},
		{name: "same node", file: "connectors:\n  - {name: ns-main, through_node: h3}\n", mut: can("h3")},
		{name: "this server is empty", file: "connectors:\n  - {name: ns-main, through_node: ''}\n", mut: can("")},
		{name: "to a node", file: "connectors:\n  - {name: ns-main, through_node: h4}\n", mut: can(""), changes: []string{"connector-through:through_node"}},
		{name: "back to this server", file: "connectors:\n  - {name: ns-main, through_node: ''}\n", mut: can("h4"), changes: []string{"connector-through:through_node"}},
		{name: "unknown node", file: "connectors:\n  - {name: ns-main, through_node: h9}\n", mut: can(""), blocker: `no node named "h9"`},
		{name: "pending node", file: "connectors:\n  - {name: ns-main, through_node: h5}\n", mut: can(""), blocker: `no node named "h5"`},
		{name: "a git connector has no through_node", file: "connectors:\n  - {name: gh-main, through_node: h4}\n", mut: can(""), blocker: "does not send its calls through a node"},
		{name: "a DNS connector has no share", file: "connectors:\n  - {name: ns-main, share: all}\n", mut: can(""), blocker: "share is for git connectors"},
		{name: "a hidden setting blocks a node", file: "connectors:\n  - {name: ns-main, through_node: h4}\n", mut: off, blocker: "to Can change in the panel first"},
		{name: "a hidden setting takes the empty value", file: "connectors:\n  - {name: ns-main, through_node: ''}\n", mut: off},
		{name: "a kind without the setting", file: "connectors:\n  - {name: ns-main, through_node: h4}\n", mut: dns(false, ""), blocker: "does not send its calls through a node"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := diff(t, c.file, c.mut)
			var got []string
			for _, k := range kinds(p) {
				if strings.HasPrefix(k, "connector-through") {
					got = append(got, k)
				}
			}
			if !slices.Equal(got, c.changes) {
				t.Errorf("changes = %q, want %q", got, c.changes)
			}
			has(t, "blockers", p.Blockers, c.blocker)
		})
	}
}

func TestExportNodeAddressAndThroughRoundTrip(t *testing.T) {
	l := full()
	withNodes(&l)
	l.Nodes[1].PublicIP = "203.0.113.5"
	l.Nodes[2].PublicIP = "off"
	l.DNSConnectors = []serverconfig.ConnectorLive{{Connector: store.Connector{ID: "d1", Name: "ns-main"}, CanThrough: true, Through: "h4"}}
	out, err := serverconfig.Export(l)
	if err != nil {
		t.Fatal(err)
	}
	f, err := serverconfig.Parse(out)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if p := serverconfig.Diff(f, l); len(p.Changes) != 0 || p.Blocked() {
		t.Errorf("export diffs against itself: %+v\n%s", p, out)
	}
	for _, want := range []string{"public_ip: 203.0.113.5", `public_ip: "off"`, "public_ip: automatic", "through_node: h4"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("export lacks %q:\n%s", want, out)
		}
	}
	if strings.Count(string(out), "public_ip:") != 3 {
		t.Errorf("every node writes its address:\n%s", out)
	}
}
