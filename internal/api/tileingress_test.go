package api_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
)

// An address names its tile ingress and keeps it through an edit that does
// not mention another; a value the connection does not offer is refused.
// A managed domain's default is set by who manages it, cleared by "direct",
// and read back with the offered ingresses.
func TestTileIngressAPI(t *testing.T) {
	w := newWorld(t)
	w.env.DNS.Zones = []service.DNSZone{{Name: "acme.dev", OurDNS: true}}
	w.env.DNS.OfferNamed("proxy", "Proxy", "Through the edge.", map[string]string{"proxied": "true"})
	ns, err := w.env.Store.Nodes.List(context.Background())
	if err != nil || len(ns) == 0 {
		t.Fatalf("nodes %v %v", ns, err)
	}
	ns[0].PublicIP = "198.51.100.1"
	if err := w.env.Store.Nodes.Update(context.Background(), ns[0]); err != nil {
		t.Fatal(err)
	}
	got, err := w.env.Orch.AddConnector(context.Background(), service.ConnectorAdd{
		OrgID: &w.acme, Kind: "namecheap",
		Values: map[string]string{"user": "jo", "key": "k", "client_ip": "203.0.113.7"},
	})
	if err != nil {
		t.Fatal(err)
	}
	base := "/orgs/acme/dns-connectors/" + got.Connector.ID + "/domains/acme.dev"
	if code, out := w.do(t, w.owner, "PUT", base, ""); code != 200 {
		t.Fatalf("manage = %d %s", code, out)
	}

	m := w.env.User(t, "member@x", false)
	w.env.Member(t, w.acme, m, "member")
	member := w.env.APIKey(t, m, w.acme)
	if code, _ := w.do(t, member, "PUT", base+"/tile-ingress", `{"tile_ingress":"proxy"}`); code != 403 {
		t.Errorf("member sets the default = %d, want 403", code)
	}
	if code, _ := w.do(t, w.owner, "PUT", "/admin/dns-connectors/"+got.Connector.ID+"/domains/acme.dev/tile-ingress", `{"tile_ingress":"proxy"}`); code != 403 {
		t.Errorf("owner on the server route = %d, want 403", code)
	}
	if code, out := w.do(t, w.owner, "PUT", base+"/tile-ingress", `{"tile_ingress":"nope"}`); code < 400 || code >= 500 {
		t.Errorf("default nope = %d %s, want a 4xx", code, out)
	}
	if code, out := w.do(t, w.owner, "PUT", base+"/tile-ingress", `{"tile_ingress":"proxy"}`); code != 200 || !strings.Contains(out, `"tile_ingress":"proxy"`) || !strings.Contains(out, `"name":"proxy"`) {
		t.Errorf("set default = %d %s", code, out)
	}
	if code, out := w.do(t, w.owner, "GET", base[:strings.LastIndex(base, "/domains/")]+"/domains", ""); code != 200 || !strings.Contains(out, `"ingresses":[{"name":"proxy","label":"Proxy","hint":"Through the edge."}]`) {
		t.Errorf("read = %d %s", code, out)
	}
	if code, out := w.do(t, w.owner, "PUT", base+"/tile-ingress", `{"tile_ingress":"direct"}`); code != 200 || strings.Contains(out, `"tile_ingress":"proxy"`) {
		t.Errorf("clear default = %d %s", code, out)
	}

	const tile = "/orgs/acme/stacks/shop/envs/dev/tiles/api"
	code, out := w.do(t, w.owner, "POST", tile+"/domains", `{"host":"a.acme.dev","tile_ingress":"proxy"}`)
	var d service.Domain
	if err := json.Unmarshal([]byte(out), &d); err != nil || code != 201 || d.TileIngress != "proxy" {
		t.Fatalf("attach = %d %s", code, out)
	}
	put := func(body string) (int, service.Domain) {
		code, out := w.do(t, w.owner, "PUT", tile+"/domains/"+d.ID, body)
		var r service.Domain
		_ = json.Unmarshal([]byte(out), &r)
		return code, r
	}
	if code, r := put(`{"host":"a.acme.dev","tile_ingress":"proxy","path":"/x"}`); code != 200 || r.TileIngress != "proxy" {
		t.Errorf("edit carrying it = %d %q", code, r.TileIngress)
	}
	if code, r := put(`{"host":"a.acme.dev"}`); code != 200 || r.TileIngress != "proxy" {
		t.Errorf("edit without the field = %d %q, want proxy kept", code, r.TileIngress)
	}
	if code, r := put(`{"host":"a.acme.dev","tile_ingress":"direct"}`); code != 200 || r.TileIngress != "direct" {
		t.Errorf("set direct = %d %q", code, r.TileIngress)
	}
	if code, r := put(`{"host":"a.acme.dev","tile_ingress":""}`); code != 200 || r.TileIngress != "" {
		t.Errorf("clear = %d %q", code, r.TileIngress)
	}
	if code, _ := put(`{"host":"a.acme.dev","tile_ingress":"nope"}`); code < 400 || code >= 500 {
		t.Errorf("refused value = %d, want a 4xx", code)
	}
	// An old client that moves the address without the field: the kept name
	// is dropped when the new host does not offer it, never refused; a value
	// it does send is still checked.
	if code, r := put(`{"host":"a.acme.dev","tile_ingress":"proxy"}`); code != 200 || r.TileIngress != "proxy" {
		t.Fatalf("set proxy = %d %q", code, r.TileIngress)
	}
	if code, r := put(`{"host":"b.acme.dev"}`); code != 200 || r.TileIngress != "proxy" {
		t.Errorf("moved within the domain = %d %q, want proxy kept", code, r.TileIngress)
	}
	if code, r := put(`{"host":"b.elsewhere.example"}`); code != 200 || r.TileIngress != "" {
		t.Errorf("moved off the domain = %d %q, want it dropped", code, r.TileIngress)
	}
	if code, _ := put(`{"host":"c.elsewhere.example","tile_ingress":"proxy"}`); code < 400 || code >= 500 {
		t.Errorf("proxy off the domain = %d, want a 4xx", code)
	}
}
