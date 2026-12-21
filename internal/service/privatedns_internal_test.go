package service

import (
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func TestPrivateDNSInventoryScopeAndGeneration(t *testing.T) {
	ctx := t.Context()
	w := newTSWorld(t)
	w.connect(t)
	account, err := w.orch.privateDNSAccount(ctx, w.in.ID)
	must(t, err)
	if account != "" {
		t.Fatal("addresses.read exposed private custom records")
	}
	must(t, w.orch.extconn.SetGrants(ctx, w.in.ID, []store.ConnectorGrant{
		{InstallID: w.in.ID, Permission: "addresses.read"},
		{InstallID: w.in.ID, Permission: "private_dns.read"},
	}))
	account, err = w.orch.privateDNSAccount(ctx, w.in.ID)
	must(t, err)
	if account != w.cn {
		t.Fatal("the bound install did not receive its scoped grant")
	}

	rows := []Domain{
		{Host: "Wiki.example.com.", Records: []store.CustomRecord{{Type: "TXT", Value: "own"}}},
		{Host: "foreign.example.com", Records: []store.CustomRecord{{Type: "TXT", Value: "foreign"}}},
		{Host: "public.example.com", Records: []store.CustomRecord{{Type: "TXT", Value: "public"}}},
		{Host: "waiting.example.com", Records: []store.CustomRecord{{Type: "TXT", Value: "not ready"}}},
	}
	plan := HostPlan{Hosts: map[string]HostPolicy{
		"wiki.example.com":    {Private: true, SplitDNS: true, ConnectorID: account},
		"foreign.example.com": {Private: true, SplitDNS: true, ConnectorID: "other"},
		"public.example.com":  {},
		"waiting.example.com": {Private: true, ConnectorID: account},
	}}
	recs, first := privateDNSRecords(plan, rows, account)
	if len(recs) != 1 || recs[0].Name != "wiki.example.com" || recs[0].Value != "own" {
		t.Fatalf("scoped records = %+v", recs)
	}
	rows[0].Records[0].Value = "new"
	_, second := privateDNSRecords(plan, rows, account)
	if first == second {
		t.Fatal("changing a declared record did not change the generation")
	}
}
