package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
)

// thruKind is a connector kind with the through_node setting, so the server
// file's through_node meets a real UpdateConnector.
type thruKind struct{}

func (thruKind) Name() string  { return "xthru" }
func (thruKind) Label() string { return "Xthru" }
func (thruKind) Hint() string  { return "A kind for tests." }
func (thruKind) Steps() []connectors.Step {
	return []connectors.Step{{Title: "Account", Fields: []connectors.Field{
		{Name: "user", Label: "User"},
		{Name: "secret", Label: "Secret", Secret: true, Optional: true},
		{Name: "address_mode", Label: "Address", Type: connectors.FieldChoice, Optional: true, Choices: []string{"fixed", "change"}},
		{Name: "through_node", Label: "Through", Optional: true, When: &connectors.When{Field: "address_mode", Equals: "change"}},
	}}}
}
func (thruKind) Capabilities() []string { return []string{CapDNS} }
func (thruKind) New() connectors.Conn   { return &thruConn{} }

type thruConn struct {
	User   string `json:"user"`
	Secret string `json:"secret"`
	Mode   string `json:"address_mode,omitempty"`
	Node   string `json:"through_node,omitempty"`
}

func (c *thruConn) Name() string { return "Xthru " + c.User }
func (c *thruConn) Setup(v map[string]string) error {
	c.User, c.Secret, c.Mode, c.Node = v["user"], v["secret"], v["address_mode"], v["through_node"]
	if c.User == "" {
		return errs.Invalidf("user", "Enter the user")
	}
	return nil
}
func (c *thruConn) Values() map[string]string {
	node := c.Node
	if c.Mode != "change" {
		node = "" // what the connection really uses
	}
	return map[string]string{"user": c.User, "secret": c.Secret, "address_mode": c.Mode, "through_node": node}
}

// applyFile plans file, approves it (confirmed) and waits for it to end.
func (r *addrRig) applyFile(t *testing.T, file string) ServerPlan {
	t.Helper()
	ctx := context.Background()
	pl, err := r.o.PlanServerFile(ctx, []byte(file))
	must(t, err)
	if pl.Status == "clean" {
		return pl
	}
	if _, err := r.o.ApproveServerPlan(ctx, pl.ID, ApproveOpts{Confirm: true}); err != nil {
		t.Fatalf("approve: %v (plan %s)", err, pl.Plan)
	}
	for range 200 {
		p, err := r.o.ServerPlan(ctx, pl.ID)
		must(t, err)
		if p.Status == "applied" || p.Status == "error" {
			if p.Status != "applied" {
				t.Fatalf("plan ended %s: %s", p.Status, p.Error)
			}
			return p
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("plan did not end")
	return pl
}

func TestServerFileNodeAddressAndThrough(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.reboot(t, &noticeBox{}, WithKinds(thruKind{}), WithDNS(func(string, DNSCreds) (DNSProvider, error) { return &zoneFake{}, nil }))
	added, err := r.o.AddConnector(ctx, ConnectorAdd{Kind: "xthru", Values: map[string]string{"user": "u", "secret": "s3cret", "address_mode": "change"}})
	must(t, err)
	name := added.Connector.Name
	fixed, err := r.o.AddConnector(ctx, ConnectorAdd{Kind: "xthru", Values: map[string]string{"user": "fixed-one", "address_mode": "fixed"}})
	must(t, err)

	// typed addresses and a connector through w1
	r.applyFile(t, "version: 1\nnodes:\n  w1: {public_ip: "+ipX+"}\n  w2: {public_ip: automatic}\nconnectors:\n  - {name: "+name+", through_node: w2}\n")
	n1, _ := r.o.store.Nodes.Get(ctx, "w1")
	n2, _ := r.o.store.Nodes.Get(ctx, "w2")
	if n1.PublicIP != ipX || n2.PublicIP != "" {
		t.Fatalf("addresses = %q %q", n1.PublicIP, n2.PublicIP)
	}
	c, err := r.o.store.Connectors.Get(ctx, added.Connector.ID)
	must(t, err)
	if !strings.Contains(c.Settings, `"through_node":"w2"`) || !strings.Contains(c.Settings, "s3cret") {
		t.Fatalf("connector settings = %s", c.Settings)
	}

	// the same file again is clean; the export says what is set
	if p, err := r.o.PlanServerFile(ctx, []byte("version: 1\nnodes:\n  w1: {public_ip: "+ipX+"}\nconnectors:\n  - {name: "+name+", through_node: w2}\n")); err != nil || p.Status != "clean" {
		t.Fatalf("replan = %+v, %v", p, err)
	}
	out, err := r.o.ExportServerConfig(ctx)
	must(t, err)
	if !strings.Contains(string(out), "public_ip: "+ipX) || !strings.Contains(string(out), "through_node: w2") {
		t.Fatalf("export:\n%s", out)
	}

	// back to Automatic and to this server; w2 goes Off
	r.applyFile(t, "version: 1\nnodes:\n  w1: {public_ip: automatic}\n  w2: {public_ip: off}\nconnectors:\n  - {name: "+name+", through_node: ''}\n")
	n1, _ = r.o.store.Nodes.Get(ctx, "w1")
	c, _ = r.o.store.Connectors.Get(ctx, added.Connector.ID)
	n2, _ = r.o.store.Nodes.Get(ctx, "w2")
	if n1.PublicIP != "" || n1.AddressOff || !n2.AddressOff || strings.Contains(c.Settings, `"through_node":"w2"`) || !strings.Contains(c.Settings, "s3cret") {
		t.Fatalf("after: node %q off=%v, w2 off=%v, connector %s", n1.PublicIP, n1.AddressOff, n2.AddressOff, c.Settings)
	}
	if _, err := r.o.PlanServerFile(ctx, []byte("version: 1\nnodes:\n  w1: {public_ip: ''}\n")); err == nil || !strings.Contains(err.Error(), "automatic") {
		t.Fatalf("an empty public_ip must name the words: %v", err)
	}
	// the export, applied again, changes nothing in any state
	out, err = r.o.ExportServerConfig(ctx)
	must(t, err)
	if p, err := r.o.PlanServerFile(ctx, out); err != nil || p.Status != "clean" {
		t.Fatalf("export then apply = %+v, %v\n%s", p, err, out)
	}

	// a connector whose address is Fixed hides the setting: a blocker, not a value silently dropped
	pl, err := r.o.PlanServerFile(ctx, []byte("version: 1\nconnectors:\n  - {name: "+fixed.Connector.Name+", through_node: w2}\n"))
	must(t, err)
	if !strings.Contains(pl.Plan, "to Can change in the panel first") {
		t.Fatalf("fixed connector plan = %s", pl.Plan)
	}
	if pl, err = r.o.PlanServerFile(ctx, []byte("version: 1\nconnectors:\n  - {name: "+fixed.Connector.Name+", through_node: ''}\n")); err != nil || pl.Status != "clean" {
		t.Fatalf("an empty through_node on a Fixed connector = %+v, %v; want clean", pl, err)
	}

	// an unknown node is a blocker, not a half apply
	pl, err = r.o.PlanServerFile(ctx, []byte("version: 1\nconnectors:\n  - {name: "+name+", through_node: nope}\n"))
	must(t, err)
	if !strings.Contains(pl.Plan, `no node named`) {
		t.Fatalf("plan = %s", pl.Plan)
	}
}

func TestServerFileAddressLookupSetting(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	if !r.o.addressLookupOn(ctx) {
		t.Fatal("lookup is on by default")
	}
	r.applyFile(t, "version: 1\nsettings:\n  address_lookup: false\n")
	if r.o.addressLookupOn(ctx) {
		t.Fatal("the file did not switch the lookup off")
	}
	out, err := r.o.ExportServerConfig(ctx)
	must(t, err)
	if !strings.Contains(string(out), "address_lookup: false") {
		t.Fatalf("export lacks address_lookup:\n%s", out)
	}
	// the ordinary settings verb reaches it too
	must(t, r.o.SetSettings(ctx, map[string]string{"address_lookup": "true"}))
	if !r.o.addressLookupOn(ctx) {
		t.Fatal("SetSettings did not switch the lookup on")
	}
}
