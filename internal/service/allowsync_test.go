package service

import (
	"context"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
)

func (w *world) allowDomain(t *testing.T, tl Tile, host string, allow ...string) Domain {
	t.Helper()
	d, err := w.orch.AttachDomain(context.Background(), tl.ID, DomainSpec{Host: host, Extras: domain.Extras{Allow: allow}})
	must(t, err)
	return d
}

func (w *world) setNet(t *testing.T, v string) ([]Redeploy, error) {
	t.Helper()
	return w.orch.SetParams(context.Background(), ParamScope{Kind: "env", ID: w.env},
		[]ParamEntry{{Collection: "net", Name: "office", Kind: "param", Value: v}})
}

// A param a domain allow list reads rebuilds the proxy with the new value and
// redeploys nothing; a value that is no address list, and a delete while read,
// are refused naming the list.
func TestAllowParamChangeSyncsProxyAndRefusesBad(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	api := w.tile(t, "api", true)
	_, err := w.setNet(t, "203.0.113.0/24")
	must(t, err)
	w.allowDomain(t, api, "api.example.com", "${{ params.net.office }}")
	if !strings.Contains(w.lastPush(), "203.0.113.0/24") {
		t.Fatalf("push lacks the range:\n%s", w.lastPush())
	}
	before := w.deploys(t, api)
	rs, err := w.setNet(t, "198.51.100.7, 192.0.2.0/24")
	must(t, err)
	if len(rs) != 0 || w.deploys(t, api) != before {
		t.Errorf("a list reader redeployed: %v", rs)
	}
	if p := w.lastPush(); !strings.Contains(p, "198.51.100.7") || strings.Contains(p, "203.0.113.0/24") {
		t.Errorf("proxy not rebuilt:\n%s", p)
	}
	for _, v := range []string{"not an address", "", "10.0.0.1,"} {
		if _, err := w.setNet(t, v); err == nil || !strings.Contains(err.Error(), "api.example.com") {
			t.Errorf("value %q: err = %v", v, err)
		}
	}
	_, err = w.orch.DeleteParam(ctx, ParamScope{Kind: "env", ID: w.env}, "net", "office")
	if err == nil || !strings.Contains(err.Error(), "api.example.com") {
		t.Errorf("delete while read: %v", err)
	}
	_, err = w.orch.SetParams(ctx, ParamScope{Kind: "env", ID: w.env},
		[]ParamEntry{{Collection: "net", Name: "office", Kind: "secret", Value: "10.0.0.1"}})
	if err == nil {
		t.Error("a secret was accepted under a list")
	}
	// an unrelated param is never checked
	_, err = w.orch.SetParams(ctx, ParamScope{Kind: "env", ID: w.env}, []ParamEntry{{Collection: "app", Name: "x", Kind: "param", Value: "not an address"}})
	must(t, err)
	hs, err := w.orch.ParamGateHosts(ctx, ParamScope{Kind: "env", ID: w.env}, []ParamEntry{{Collection: "net", Name: "office", Kind: "param", Value: "192.0.2.1"}})
	if err != nil || len(hs) != 1 || hs[0] != "api.example.com" {
		t.Errorf("preview hosts = %v %v", hs, err)
	}
}

// A param a port list reads rewrites the node's rules and redeploys nothing;
// the same refusals apply, and the preview names the tile.
func TestPortParamChangeRewritesRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := portRig(t, "${{ params.net.office }}")
	scope := ParamScope{Kind: "env", ID: r.env}
	set := func(v string) ([]Redeploy, error) {
		return r.orch.SetParams(ctx, scope, []ParamEntry{{Collection: "net", Name: "office", Kind: "param", Value: v}})
	}
	_, err := set("203.0.113.0/24")
	must(t, err)
	r.orch.vipAsync.Wait()
	rs, err := set("192.0.2.9")
	must(t, err)
	r.orch.vipAsync.Wait()
	if len(rs) != 0 {
		t.Errorf("redeployed %v", rs)
	}
	if s := lastScript(r); !strings.Contains(s, "--ctorigdstport 5432 -s 192.0.2.9/32 -j RETURN") || strings.Contains(s, "203.0.113.0/24") {
		t.Errorf("rules not rewritten:\n%s", s)
	}
	if _, err := set("nonsense"); err == nil || !strings.Contains(err.Error(), "port sources") {
		t.Errorf("bad value: %v", err)
	}
	if _, err := r.orch.DeleteParam(ctx, scope, "net", "office"); err == nil {
		t.Error("delete while read was allowed")
	}
	ns, err := r.orch.ParamPortTiles(ctx, scope, []ParamEntry{{Collection: "net", Name: "office", Kind: "param", Value: "192.0.2.10"}})
	if err != nil || len(ns) != 1 {
		t.Errorf("preview = %v %v", ns, err)
	}
}

// A lock, rename or tier change moves what an [x] ref sees; the proxy is
// rebuilt for the domain list that reads it.
func TestAllowResyncOnLockAndTierChange(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	api := w.tile(t, "api", true)
	w.allowDomain(t, api, "api.example.com", "${{ org.params.net[prod].office }}")
	n := func() int { w.mu.Lock(); defer w.mu.Unlock(); return len(w.pushed) }
	at := n()
	_, err := w.orch.CreateTier(ctx, w.org, "prod")
	must(t, err)
	if n() == at {
		t.Error("tier create did not re-sync")
	}
	at = n()
	_, err = w.orch.SetTierLock(ctx, w.org, "prod", false)
	must(t, err)
	if n() == at {
		t.Error("tier unlock did not re-sync")
	}
	at = n()
	_, err = w.orch.RenameTier(ctx, w.org, "prod", "live")
	must(t, err)
	if n() == at {
		t.Error("tier rename did not re-sync")
	}
	at = n()
	_, err = w.orch.SetEnvLock(ctx, w.env, true)
	if err == nil && n() == at {
		t.Error("env lock did not re-sync")
	}
}
