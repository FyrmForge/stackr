package service_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
)

// walkJSON calls fn on every object in the configs.
func walkJSON(t *testing.T, j string, fn func(map[string]any)) {
	t.Helper()
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			fn(x)
			for _, c := range x {
				walk(c)
			}
		case []any:
			for _, c := range x {
				walk(c)
			}
		}
	}
	dec := json.NewDecoder(strings.NewReader(j))
	for {
		var v any
		if err := dec.Decode(&v); err != nil {
			break
		}
		walk(v)
	}
}

// Another org's host never trusts a forwarded address that arrives from a
// connector's ranges: a visitor list refuses it, a plain site drops the
// forwarded headers. The host on the ingress itself is left alone.
func TestIngressRangesDoNotReachOtherHosts(t *testing.T) {
	t.Parallel()
	env, acme, other, tl := recordsRig(t)
	ctx := context.Background()
	env.DNS.OfferProxy()
	env.DNS.SetTrusted(edge, nil)
	own, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: &acme, Kind: "namecheap", Values: account()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.ManageDNSDomain(ctx, &acme, own.Connector.ID, "shop.io", nil); err != nil {
		t.Fatal(err)
	}
	otl := env.Tile(t, other)
	if _, err := env.Orch.AttachDomain(ctx, otl.ID, service.DomainSpec{Host: "intra.example.org", Extras: service.DomainExtras{Allow: []string{"203.0.113.77"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.AttachDomain(ctx, otl.ID, service.DomainSpec{Host: "open.example.org"}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "www.shop.io", TileIngress: "proxy"}); err != nil {
		t.Fatal(err)
	}
	refuses, drops := map[string]bool{}, map[string]bool{}
	walkJSON(t, proxyJSON(t, env), func(m map[string]any) {
		ms, _ := m["match"].([]any)
		if len(ms) != 1 {
			return
		}
		mm, _ := ms[0].(map[string]any)
		hs, _ := mm["host"].([]any)
		ri, _ := mm["remote_ip"].(map[string]any)
		if len(hs) != 1 || ri == nil {
			return
		}
		h := hs[0].(string)
		for _, hd := range m["handle"].([]any) {
			switch hd.(map[string]any)["handler"] {
			case "static_response":
				refuses[h] = true
			case "headers":
				drops[h] = true
			}
		}
	})
	if !refuses["intra.example.org"] || drops["intra.example.org"] {
		t.Errorf("visitor list host: refuses=%v drops=%v, want refuse only", refuses["intra.example.org"], drops["intra.example.org"])
	}
	if refuses["open.example.org"] || !drops["open.example.org"] {
		t.Errorf("plain host: refuses=%v drops=%v, want drop only", refuses["open.example.org"], drops["open.example.org"])
	}
	if refuses["www.shop.io"] || drops["www.shop.io"] {
		t.Errorf("the ingress host got a guard for its own ranges")
	}
}

// Without any address on a connector ingress the proxy config has no
// guard of this kind.
func TestNoIngressNoExtraGuards(t *testing.T) {
	t.Parallel()
	env, _, other, _ := recordsRig(t)
	ctx := context.Background()
	otl := env.Tile(t, other)
	if _, err := env.Orch.AttachDomain(ctx, otl.ID, service.DomainSpec{Host: "intra.example.org", Extras: service.DomainExtras{Allow: []string{"203.0.113.77"}}}); err != nil {
		t.Fatal(err)
	}
	if j := proxyJSON(t, env); strings.Contains(j, `"remote_ip"`) || strings.Contains(j, "ingress") {
		t.Errorf("extra guard without a connector ingress: %s", j)
	}
}
