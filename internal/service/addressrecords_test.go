package service

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// recordsAtOf is every node's RecordsAt from one ListNodes.
func recordsAtOf(t *testing.T, o *Orchestrator) map[string][]string {
	t.Helper()
	ns, err := o.ListNodes(context.Background())
	must(t, err)
	out := map[string][]string{}
	for _, n := range ns {
		if n.RecordsAt == nil {
			t.Fatalf("%s: records_at is nil", n.Name)
		}
		out[n.ID] = n.RecordsAt
	}
	return out
}

// What the screens say about a node's records comes from stackr's own record
// rows, per node, and never from the address stackr would write.
func TestRecordsAtIsWhatTheRowsHold(t *testing.T) {
	t.Parallel()
	f := &zoneFake{}
	n := newTwoNodes(t, WithDNS(func(string, DNSCreds) (DNSProvider, error) { return f, nil }))
	ctx := context.Background()
	o := n.orch
	for id, ip := range map[string]string{n.ctl.ID: "198.51.100.1", "w1": "198.51.100.2"} {
		nd, err := n.st.Nodes.Get(ctx, id)
		must(t, err)
		nd.PublicIP = ip
		must(t, n.st.Nodes.Update(ctx, nd))
	}
	c, err := o.AddConnector(ctx, ConnectorAdd{OrgID: nil, Kind: "namecheap", Values: map[string]string{"user": "u", "key": "k", "client_ip": "203.0.113.7"}})
	must(t, err)
	_, err = o.ManageDNSDomain(ctx, nil, c.Connector.ID, "acme.dev", nil)
	must(t, err)
	_, err = o.AttachDomain(ctx, n.edgeT.ID, DomainSpec{Host: "shop.acme.dev"})
	must(t, err)
	o.WaitDomainApply()
	o.WaitDNS()
	// no sync from here on: the rows below are written by hand
	defer pauseDNS(o)()

	// held equal to the node, and the other node holds nothing (a list reads once for both)
	got := recordsAtOf(t, o)
	if !slices.Equal(got[n.ctl.ID], []string{"198.51.100.1"}) || len(got["w1"]) != 0 {
		t.Fatalf("held: %v", got)
	}
	d, err := o.NodeDetail(ctx, n.ctl.ID)
	must(t, err)
	if !slices.Equal(d.RecordsAt, []string{"198.51.100.1"}) || d.EffectiveIP != "198.51.100.1" {
		t.Fatalf("detail: %v %q", d.RecordsAt, d.EffectiveIP)
	}

	// held elsewhere: the node moved on, its rows did not
	nd, _ := n.st.Nodes.Get(ctx, n.ctl.ID)
	nd.PublicIP = "198.51.100.9"
	must(t, n.st.Nodes.Update(ctx, nd))
	d, err = o.NodeDetail(ctx, n.ctl.ID)
	must(t, err)
	if !slices.Equal(d.RecordsAt, []string{"198.51.100.1"}) || d.EffectiveIP != "198.51.100.9" {
		t.Fatalf("elsewhere: %v %q", d.RecordsAt, d.EffectiveIP)
	}

	// two values, sorted, none picked
	rows, err := n.st.DNSRecords.List(ctx)
	must(t, err)
	i := slices.IndexFunc(rows, func(r store.DNSRecord) bool { return r.Name == "shop" && r.Type == "A" })
	if i < 0 {
		t.Fatalf("no shop row in %+v", rows)
	}
	a := rows[i]
	// the panel name is served by the default ingress too
	must(t, o.settings.Set(ctx, "panel_domain", "panel.acme.dev"))
	hand := store.DNSRecord{ID: "hand-1", Zone: a.Zone, Name: "panel", Type: "A", Value: "198.51.100.0", TTL: 300, CreatedAt: time.Now()}
	must(t, n.st.DNSRecords.Create(ctx, hand))
	if got := recordsAtOf(t, o)[n.ctl.ID]; !slices.Equal(got, []string{"198.51.100.0", "198.51.100.1"}) {
		t.Fatalf("two: %v", got)
	}
	// the API says it as a list
	out, err := o.GetNode(ctx, n.ctl.ID)
	must(t, err)
	if b, _ := json.Marshal(out); !strings.Contains(string(b), `"records_at":["198.51.100.0","198.51.100.1"]`) {
		t.Fatalf("json: %s", b)
	}

	// AAAA only counts when there is no A at all
	a.Type, a.Value = "AAAA", "2001:db8::5"
	must(t, n.st.DNSRecords.Update(ctx, a))
	hand.Type, hand.Value = "AAAA", "2001:db8::1"
	must(t, n.st.DNSRecords.Update(ctx, hand))
	if got := recordsAtOf(t, o)[n.ctl.ID]; !slices.Equal(got, []string{"2001:db8::1", "2001:db8::5"}) {
		t.Fatalf("aaaa: %v", got)
	}
	hand.Type, hand.Value = "A", "198.51.100.3"
	must(t, n.st.DNSRecords.Update(ctx, hand))
	if got := recordsAtOf(t, o)[n.ctl.ID]; !slices.Equal(got, []string{"198.51.100.3"}) {
		t.Fatalf("aaaa with an A: %v", got)
	}

	// none: an empty list, never null
	must(t, n.st.DNSRecords.Delete(ctx, hand.ID))
	must(t, n.st.DNSRecords.Delete(ctx, a.ID))
	out, err = o.GetNode(ctx, n.ctl.ID)
	must(t, err)
	if b, _ := json.Marshal(out); !strings.Contains(string(b), `"records_at":[]`) {
		t.Fatalf("json: %s", b)
	}

	// redacted with the other addresses
	must(t, n.st.DNSRecords.Create(ctx, store.DNSRecord{ID: "hand-3", Zone: a.Zone, Name: "panel", Type: "A", Value: "198.51.100.4", TTL: 300, CreatedAt: time.Now()}))
	out, err = o.GetNode(ctx, n.ctl.ID)
	must(t, err)
	if len(out.RecordsAt) != 1 {
		t.Fatalf("before redaction: %v", out.RecordsAt)
	}
	out.AddressWaiting = "198.51.100.77"
	if red := out.Redacted(); red.AddressWaiting != "" || red.RecordsAt == nil || len(red.RecordsAt) != 0 {
		t.Fatalf("redacted: %v", red.RecordsAt)
	}
}

// The address a screen says new records get is the one stackr writes: an
// IPv6 only counts while IPv6 records are on (otherwise the node has no
// public address to write, dnsWants holds its hosts).
func TestEffectiveIPIsWhatStackrWrites(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t, pubIface("2a01:4f8::7/64")) // an IPv6 of its own, no IPv4
	ctx := context.Background()
	ctl, err := r.o.controllerID(ctx)
	must(t, err)
	d, err := r.o.NodeDetail(ctx, ctl)
	must(t, err)
	if d.EffectiveIP != "" || !d.AddressNoIPv4 {
		t.Fatalf("ipv6 off: %q no IPv4 %v", d.EffectiveIP, d.AddressNoIPv4)
	}
	must(t, r.o.settings.Set(ctx, "ipv6", "true"))
	d, err = r.o.NodeDetail(ctx, ctl)
	must(t, err)
	if d.EffectiveIP != "2a01:4f8::7" || !d.AddressNoIPv4 || d.RecordsAt == nil || len(d.RecordsAt) != 0 {
		t.Fatalf("ipv6 on: %q no IPv4 %v at %v", d.EffectiveIP, d.AddressNoIPv4, d.RecordsAt)
	}
}

// An Off node keeps showing the rows it holds, written by hand here with
// the background sync stopped.
func TestRecordsAtOnAnOffNodeWithHeldRows(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	defer pauseDNS(r.o)()
	ctl := r.holdOff(t)
	d, err := r.o.NodeDetail(context.Background(), ctl)
	must(t, err)
	if !slices.Equal(d.RecordsAt, []string{ipX}) || d.EffectiveIP != "" || d.AddressMode != AddressOff {
		t.Fatalf("off: %v %q %s", d.RecordsAt, d.EffectiveIP, d.AddressMode)
	}
}
