package service

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/authz"
)

// A node's records can disagree: shop at Y, blog at Z. Switching its Off node
// to Automatic and finding X moves only what was at Y (the plan's old
// address); what happens to blog is what these tests pin.
func TestSwitchWithDisagreeingRecords(t *testing.T) {
	t.Parallel()
	f := &zoneFake{}
	r := &addrRig{view: map[string]string{}, by: map[string][]string{}, look: map[string]string{}, asked: map[string]int{},
		now: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC), probeAsked: true, hostName: "home.test", mu: sync.Mutex{},
		admin: &Principal{User: User{ID: "u-admin"}, Access: authz.User{ID: "u-admin", Active: true, Admin: true}}}
	n := newTwoNodes(t, r.seams(), WithDNS(func(string, DNSCreds) (DNSProvider, error) { return f, nil }))
	r.o = n.orch
	ctx := context.Background()
	o := n.orch
	ctl := n.ctl.ID
	nd, err := n.st.Nodes.Get(ctx, ctl)
	must(t, err)
	nd.PublicIP = ipY
	must(t, n.st.Nodes.Update(ctx, nd))
	c, err := o.AddConnector(ctx, ConnectorAdd{OrgID: nil, Kind: "namecheap", Values: map[string]string{"user": "u", "key": "k", "client_ip": "203.0.113.7"}})
	must(t, err)
	_, err = o.ManageDNSDomain(ctx, nil, c.Connector.ID, "acme.dev", nil)
	must(t, err)
	for _, h := range []string{"shop.acme.dev", "blog.acme.dev"} {
		_, err = o.AttachDomain(ctx, n.edgeT.ID, DomainSpec{Host: h})
		must(t, err)
	}
	o.WaitDomainApply()
	o.WaitDNS()
	// Off, nothing of its own: the records are held
	_, err = o.SetNodeAddress(ctx, r.admin, ctl, AddressOff, "")
	must(t, err)
	o.WaitDNS()
	rows, err := n.st.DNSRecords.List(ctx)
	must(t, err)
	for _, row := range rows {
		if row.Name == "blog" {
			row.Value = ipZ
			must(t, n.st.DNSRecords.Update(ctx, row))
		}
	}
	f.mu.Lock()
	for i := range f.rs {
		if f.rs[i].Name == "blog" {
			f.rs[i].Data = ipZ
		}
	}
	f.mu.Unlock()
	values := func() map[string]string {
		rows, err := n.st.DNSRecords.List(ctx)
		must(t, err)
		out := map[string]string{}
		for _, row := range rows {
			if row.Type == "A" {
				out[row.Name] = row.Value
			}
		}
		return out
	}
	d, err := o.NodeDetail(ctx, ctl)
	must(t, err)
	if !slices.Equal(d.RecordsAt, []string{ipY, ipZ}) {
		t.Fatalf("records at %v", d.RecordsAt)
	}

	save, err := o.SaveNodeAddress(ctx, r.admin, ctl, AddressAutomatic, "", false)
	must(t, err)
	p, err := o.PlanAutomaticAddress(ctx, r.admin, ctl)
	must(t, err)
	// the plan names the record it moves and the address it also rewrites
	if !save.NeedsPlan || p.Typed != ipY || len(p.Zones) != 1 || len(p.Zones[0].Records) != 1 || !slices.Equal(p.Others, []string{ipZ}) {
		t.Fatalf("save %+v plan %+v", save, p)
	}
	_, err = o.SetNodeAddress(ctx, r.admin, ctl, AddressAutomatic, "")
	must(t, err)
	o.trustAsync.Wait()
	o.WaitDNS()
	r.ask(ctl, ipX) // found, and the new address does not answer
	r.passes(2)
	o.WaitDNS()
	cs := r.changes(t)
	if len(cs) != 1 || cs[0].Old != ipY || cs[0].New != ipX || cs[0].Hold == "" {
		t.Fatalf("changes %+v", cs)
	}
	// nothing moves before the new address is proven or confirmed
	if got := values(); got["shop"] != ipY || got["blog"] != ipZ {
		t.Fatalf("before Move now: %v", got)
	}
	must(t, o.MoveAddressNow(ctx, r.admin, cs[0].ID))
	o.WaitDNS()
	// both end at the found address: the other one is rewritten by the
	// ordinary sync once the address is saved
	if got := values(); got["shop"] != ipX || got["blog"] != ipX {
		t.Fatalf("after Move now: %v", got)
	}
}
