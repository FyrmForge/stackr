package service

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/workerclient"
	"github.com/FyrmForge/stackr/internal/worker"
)

// outKind is a kind shaped like Namecheap (address mode, allowed IP, node
// pick) that records how each connection was routed, so the core's routing is
// tested without a provider.
type outKind struct {
	mu   sync.Mutex
	made []*outConn
}

func (k *outKind) Name() string  { return "xout" }
func (k *outKind) Label() string { return "Xout" }
func (k *outKind) Hint() string  { return "A kind for tests." }
func (k *outKind) Steps() []connectors.Step {
	return []connectors.Step{{
		Title: "Account",
		Fields: []connectors.Field{
			{Name: "user", Label: "User"},
			{
				Name: "address_mode", Label: "Address", Type: connectors.FieldChoice, Optional: true,
				Choices: []string{"fixed", "change"}, ChoiceLabels: map[string]string{"fixed": "Fixed", "change": "Can change"},
				Help: "If it can change, allow any IP.",
			},
			{
				Name: "client_ip", Label: "IP", Prefill: connectors.ServerIPv4, Help: "Allow this IP. Behind NAT, use your router's public IPv4.",
				When: &connectors.When{Field: "address_mode", Equals: "fixed"},
			},
			{
				Name: "through_node", Label: "Through", Optional: true, Options: connectors.FixedNodes,
				When: &connectors.When{Field: "address_mode", Equals: "change"},
			},
		},
	}}
}

func (k *outKind) New() connectors.Conn {
	c := &outConn{k: k}
	k.mu.Lock()
	k.made = append(k.made, c)
	k.mu.Unlock()
	return c
}

// last is the newest connection the core routed (the scratch ones it makes
// to read values are never routed).
func (k *outKind) last() *outConn {
	k.mu.Lock()
	defer k.mu.Unlock()
	for i := len(k.made) - 1; i >= 0; i-- {
		if k.made[i].routed {
			return k.made[i]
		}
	}
	return nil
}

type outConn struct {
	k      *outKind
	User   string `json:"user"`
	Mode   string `json:"address_mode,omitempty"`
	IP     string `json:"client_ip"`
	Node   string `json:"through_node,omitempty"`
	dial   func(context.Context, string, string) (net.Conn, error)
	source string
	routed bool
}

func (c *outConn) Name() string { return "Xout " + c.User }
func (c *outConn) Setup(v map[string]string) error {
	c.User, c.Mode, c.IP, c.Node = v["user"], v["address_mode"], v["client_ip"], v["through_node"]
	if c.User == "" {
		return errs.Invalidf("user", "Enter the user")
	}
	return nil
}
func (c *outConn) Values() map[string]string {
	return map[string]string{"user": c.User, "address_mode": c.Mode, "client_ip": c.IP, "through_node": c.Node}
}
func (c *outConn) Through() string {
	if c.Mode != "change" {
		return ""
	}
	return c.Node
}
func (c *outConn) CanChange() bool { return c.Mode == "change" }
func (c *outConn) UseDial(d func(context.Context, string, string) (net.Conn, error)) {
	c.dial, c.routed = d, true
}
func (c *outConn) UseSource(ip string) { c.source = ip }

// outRig is a panel with a controller on a public address, an org, and
// workers: w1 fine, w2 behind a router with a typed address, w3 with an old
// agent, w4 offline. An agent of w1 is a fake that records the CONNECT.
type outRig struct {
	o       *Orchestrator
	kind    *outKind
	org     string
	mu      sync.Mutex
	targets []string
	refuse  atomic.Bool // the fake agent refuses every CONNECT
}

func pubIface(prefix string) worker.Iface {
	return worker.Iface{Name: "eth0", Prefixes: []string{prefix}, Public: true}
}

func newOutRig(t *testing.T, ctlIfaces ...worker.Iface) *outRig {
	t.Helper()
	r := &outRig{kind: &outKind{}, org: "org-acme"}
	if len(ctlIfaces) == 0 {
		ctlIfaces = []worker.Iface{pubIface("203.0.113.50/24")}
	}
	pub := func(prefix string, tunnel bool) worker.Facts {
		return worker.Facts{Tunnel: true, Outbound: tunnel, Interfaces: []worker.Iface{pubIface(prefix)}}
	}
	facts := map[string]worker.Facts{
		"w1": pub("198.51.100.11/24", true),
		"w2": {Tunnel: true, Outbound: true, Interfaces: []worker.Iface{{Name: "eth0", Prefixes: []string{"192.168.1.5/24"}}}},
		"w3": pub("198.51.100.13/24", false),
		"w4": pub("198.51.100.14/24", true),
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.targets = append(r.targets, req.Method+" "+req.Host)
		r.mu.Unlock()
		w.Header().Set(worker.TunnelHeader, "1")
		w.Header().Set(worker.OutboundHeader, "1")
		if r.refuse.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	o, err := New(Config{DataDir: dir, SecretsKey: testKey, Conntrack: dir + "/nf_conntrack", KindOptions: map[string]map[string]string{
		"cloudflare": {"api": "http://127.0.0.1:1"}, "namecheap": {"api": "http://127.0.0.1:1/xml.response"},
	}},
		WithDocker(dockerfake.New()), WithVIP(vipStub{}), WithProxy(func(context.Context, json.RawMessage) error { return nil }),
		WithHostInterfaces(func() []worker.Iface { return ctlIfaces }), WithKinds(r.kind),
		withSetup(func(o *Orchestrator) {
			for id, f := range facts {
				o.mesh.facts[id], o.mesh.at[id] = f, time.Now()
			}
			if o.cluster == nil {
				o.cluster = &clusterPKI{}
			}
			if o.cluster.ext == nil {
				o.cluster.ext = map[string]*workerclient.Client{}
			}
			o.cluster.ext["w1"] = workerclient.New(srv.Listener.Addr().String(), &tls.Config{InsecureSkipVerify: true})
		}))
	must(t, err)
	t.Cleanup(func() { _ = o.Close() })
	o.trustAsync.Wait()
	r.o = o
	ctx := context.Background()
	must(t, o.store.Orgs.Create(ctx, store.Org{ID: r.org, Name: "acme", Slug: "acme", EnvColors: "{}", Settings: "{}", CreatedAt: time.Now()}))
	mk := func(id, status, ip string) {
		must(t, o.store.Nodes.Create(ctx, store.Node{
			ID: id, Name: "node-" + id, Slug: id, Role: node.Worker, Tags: "[]", RangeCIDR: "10." + string(id[1]) + ".0.0/16",
			Status: status, PublicIP: ip, CreatedAt: time.Now(),
		}))
	}
	mk("w1", node.StatusOnline, "")
	mk("w2", node.StatusOnline, "198.51.100.12")
	mk("w3", node.StatusOnline, "")
	mk("w4", node.StatusOffline, "")
	return r
}

func (r *outRig) add(t *testing.T, org *string, vals map[string]string) (ConnectorAdded, error) {
	t.Helper()
	return r.o.AddConnector(context.Background(), ConnectorAdd{OrgID: org, Kind: "xout", Values: vals})
}

func (r *outRig) blob(t *testing.T, id string) map[string]string {
	t.Helper()
	c, err := r.o.store.Connectors.Get(context.Background(), id)
	must(t, err)
	m := map[string]string{}
	must(t, json.Unmarshal([]byte(c.Settings), &m))
	return m
}

func (r *outRig) pickIDs(t *testing.T, org *string, saved string) []string {
	t.Helper()
	k, err := r.o.ConnectorFormFor(context.Background(), org, "xout")
	must(t, err)
	for _, f := range k.Steps[0].Fields {
		if f.Name == "through_node" {
			return f.Choices
		}
	}
	return nil
}

func TestOutboundChangeModeDropsIPAndUsesServerAddress(t *testing.T) {
	t.Parallel()
	r := newOutRig(t)
	a, err := r.add(t, nil, map[string]string{"user": "jo", "address_mode": "change", "client_ip": "198.51.100.99"})
	must(t, err)
	b := r.blob(t, a.Connector.ID)
	if b["address_mode"] != "change" || b["client_ip"] != "" {
		t.Fatalf("blob = %v", b)
	}
	c := r.kind.last()
	if c.dial != nil || c.source != "203.0.113.50" {
		t.Fatalf("while adding: dial %v source %q", c.dial != nil, c.source)
	}
	// a saved connection is prepared when opened too
	row, _ := r.o.store.Connectors.Get(context.Background(), a.Connector.ID)
	_, _, err = r.o.open(row)
	must(t, err)
	if c := r.kind.last(); c.dial != nil || c.source != "203.0.113.50" {
		t.Fatalf("opened: dial %v source %q", c.dial != nil, c.source)
	}
}

func TestOutboundFixedModeAndOldCaller(t *testing.T) {
	t.Parallel()
	r := newOutRig(t)
	// an old caller: user and IP only, no mode, no node
	a, err := r.add(t, nil, map[string]string{"user": "jo", "client_ip": "198.51.100.99"})
	must(t, err)
	if b := r.blob(t, a.Connector.ID); b["client_ip"] != "198.51.100.99" || b["address_mode"] != "fixed" {
		t.Fatalf("old caller blob = %v", b)
	}
	// an empty IP in fixed mode takes the server's address, as before
	a, err = r.add(t, nil, map[string]string{"user": "jo2"})
	must(t, err)
	if b := r.blob(t, a.Connector.ID); b["client_ip"] != "203.0.113.50" {
		t.Fatalf("prefill = %v", b)
	}
	// a node posted in fixed mode is hidden, so it is dropped, not checked
	a, err = r.add(t, nil, map[string]string{"user": "jo3", "client_ip": "198.51.100.99", "through_node": "nonsense"})
	must(t, err)
	if b := r.blob(t, a.Connector.ID); b["through_node"] != "" {
		t.Fatalf("hidden value kept: %v", b)
	}
	// an old blob without a mode opens fixed and is not routed
	row, _ := r.o.store.Connectors.Get(context.Background(), a.Connector.ID)
	row.Settings = `{"user":"old","client_ip":"198.51.100.1"}`
	_, _, err = r.o.open(row)
	must(t, err)
	if c := r.kind.last(); c.dial != nil || c.source != "" || c.CanChange() {
		t.Fatalf("old blob routed: %+v", c)
	}
}

func TestOutboundThroughNodeDialsThePickedNode(t *testing.T) {
	t.Parallel()
	r := newOutRig(t)
	ctx := context.Background()
	// by name; the id is what is stored
	a, err := r.add(t, nil, map[string]string{"user": "jo", "address_mode": "change", "through_node": "node-w1"})
	must(t, err)
	if b := r.blob(t, a.Connector.ID); b["through_node"] != "w1" {
		t.Fatalf("stored %q, want the id", b["through_node"])
	}
	c := r.kind.last()
	if c.dial == nil || c.source != "198.51.100.11" {
		t.Fatalf("dial %v, source %q: want the node's dial and its own address", c.dial != nil, c.source)
	}
	conn, err := c.dial(ctx, "tcp", "api.example.com:443")
	must(t, err)
	_ = conn.Close()
	r.mu.Lock()
	got := slices.Clone(r.targets)
	r.mu.Unlock()
	if !slices.Equal(got, []string{"CONNECT api.example.com:443"}) {
		t.Fatalf("the node saw %v", got)
	}
}

func TestOutboundOfflineAndRemovedNodeNeverFallBack(t *testing.T) {
	t.Parallel()
	r := newOutRig(t)
	ctx := context.Background()
	a, err := r.add(t, nil, map[string]string{"user": "jo", "address_mode": "change", "through_node": "w1"})
	must(t, err)
	id := a.Connector.ID
	row, _ := r.o.store.Connectors.Get(ctx, id)

	// offline
	n, _ := r.o.store.Nodes.Get(ctx, "w1")
	n.Status = node.StatusOffline
	must(t, r.o.store.Nodes.Update(ctx, n))
	_, _, err = r.o.open(row) // opening never fails on a node
	must(t, err)
	_, derr := r.kind.last().dial(ctx, "tcp", "api.example.com:443")
	var te *ThroughError
	if !errors.As(derr, &te) || te.Msg != "Calls go through node-w1, which is offline." || !errors.Is(derr, errs.ErrRefused) {
		t.Fatalf("offline dial = %v", derr)
	}
	// the form keeps the saved node, marked
	fs, _, err := r.o.ConnectorCredentials(ctx, nil, id)
	must(t, err)
	i := slices.IndexFunc(fs, func(f ConnectorField) bool { return f.Name == "through_node" })
	if i < 0 || !slices.Contains(fs[i].Choices, "w1") || fs[i].ChoiceLabels["w1"] != "node-w1 (offline)" {
		t.Fatalf("saved offline node not in the form: %+v", fs)
	}
	// an unrelated edit is refused, naming the node, and nothing is saved over
	_, err = r.o.UpdateConnector(ctx, nil, id, map[string]string{"user": "ann", "address_mode": "change", "through_node": "w1"})
	if inv, ok := errs.IsInvalid(err); !ok || inv.Field != "through_node" || inv.Msg != "Calls go through node-w1, which is offline." {
		t.Fatalf("edit with the node offline = %v", err)
	}
	if b := r.blob(t, id); b["user"] != "jo" {
		t.Fatalf("a refused edit saved: %v", b)
	}

	// removed
	must(t, r.o.store.Nodes.Delete(ctx, "w1"))
	_, _, err = r.o.open(row)
	must(t, err)
	_, derr = r.kind.last().dial(ctx, "tcp", "api.example.com:443")
	if !errors.As(derr, &te) || !strings.HasSuffix(te.Msg, "which was removed.") {
		t.Fatalf("removed dial = %v", derr)
	}
	// switching to this server is the way out
	if _, err = r.o.UpdateConnector(ctx, nil, id, map[string]string{"user": "ann", "address_mode": "change", "through_node": ""}); err != nil {
		t.Fatalf("switch away from a removed node: %v", err)
	}
	if b := r.blob(t, id); b["through_node"] != "" || b["user"] != "ann" {
		t.Fatalf("after switch: %v", b)
	}
}

func TestOutboundChoices(t *testing.T) {
	t.Parallel()
	r := newOutRig(t)
	// w1 only: w2 has a typed home address and no public interface, w3 an old
	// agent, w4 is offline
	if got := r.pickIDs(t, nil, ""); !slices.Equal(got, []string{"", "w1"}) {
		t.Fatalf("choices = %v", got)
	}
	k, _ := r.o.ConnectorFormFor(context.Background(), nil, "xout")
	for _, f := range k.Steps[0].Fields {
		if f.Name == "through_node" && (f.ChoiceLabels[""] != "This server" || f.ChoiceLabels["w1"] != "node-w1" || f.Type != FieldChoice) {
			t.Fatalf("field = %+v", f)
		}
	}
	// the typed address does not count even if the posted id is known
	_, err := r.add(t, nil, map[string]string{"user": "jo", "address_mode": "change", "through_node": "w2"})
	if inv, ok := errs.IsInvalid(err); !ok || inv.Field != "through_node" {
		t.Fatalf("home node accepted: %v", err)
	}
	for _, id := range []string{"w3", "w4", "nope"} {
		if _, err := r.add(t, nil, map[string]string{"user": "jo", "address_mode": "change", "through_node": id}); err == nil {
			t.Fatalf("%s accepted", id)
		}
	}
	// no node qualifies and nothing is saved: the field is left out
	n, _ := r.o.store.Nodes.Get(context.Background(), "w1")
	n.Status = node.StatusOffline
	must(t, r.o.store.Nodes.Update(context.Background(), n))
	if got := r.pickIDs(t, nil, ""); got != nil {
		t.Fatalf("choices with no node = %v", got)
	}
}

func TestOutboundOrgNeverSeesNodes(t *testing.T) {
	t.Parallel()
	r := newOutRig(t)
	if got := r.pickIDs(t, &r.org, ""); got != nil {
		t.Fatalf("org choices = %v", got)
	}
	_, err := r.add(t, &r.org, map[string]string{"user": "jo", "address_mode": "change", "through_node": "w1"})
	if inv, ok := errs.IsInvalid(err); !ok || inv.Field != "through_node" {
		t.Fatalf("an org posting a node id: %v", err)
	}
	// by name too
	if _, err := r.add(t, &r.org, map[string]string{"user": "jo", "address_mode": "change", "through_node": "node-w1"}); err == nil {
		t.Fatal("an org posting a node name was accepted")
	}
	// change mode without a node works for an org
	a, err := r.add(t, &r.org, map[string]string{"user": "jo", "address_mode": "change"})
	must(t, err)
	if b := r.blob(t, a.Connector.ID); b["through_node"] != "" || b["address_mode"] != "change" {
		t.Fatalf("org blob = %v", b)
	}
	// and an update cannot add one
	_, err = r.o.UpdateConnector(context.Background(), &r.org, a.Connector.ID, map[string]string{"user": "jo", "address_mode": "change", "through_node": "w1"})
	if inv, ok := errs.IsInvalid(err); !ok || inv.Field != "through_node" {
		t.Fatalf("an org update with a node: %v", err)
	}
}

func TestOutboundUpdateModes(t *testing.T) {
	t.Parallel()
	r := newOutRig(t)
	ctx := context.Background()
	a, err := r.add(t, nil, map[string]string{"user": "jo", "client_ip": "198.51.100.99"})
	must(t, err)
	id := a.Connector.ID
	// fixed to change with a node: the IP goes
	if _, err = r.o.UpdateConnector(ctx, nil, id, map[string]string{"user": "jo", "address_mode": "change", "client_ip": "198.51.100.99", "through_node": "w1"}); err != nil {
		t.Fatal(err)
	}
	if b := r.blob(t, id); b["client_ip"] != "" || b["through_node"] != "w1" || b["address_mode"] != "change" {
		t.Fatalf("blob = %v", b)
	}
	// back to fixed: the node goes, the IP is needed again
	if _, err = r.o.UpdateConnector(ctx, nil, id, map[string]string{"user": "jo", "address_mode": "fixed", "client_ip": "198.51.100.5", "through_node": "w1"}); err != nil {
		t.Fatal(err)
	}
	if b := r.blob(t, id); b["client_ip"] != "198.51.100.5" || b["through_node"] != "" {
		t.Fatalf("blob = %v", b)
	}
	// an old caller: user and IP only
	if _, err = r.o.UpdateConnector(ctx, nil, id, map[string]string{"user": "bo", "client_ip": "198.51.100.6"}); err != nil {
		t.Fatal(err)
	}
	if b := r.blob(t, id); b["user"] != "bo" || b["client_ip"] != "198.51.100.6" || b["address_mode"] != "fixed" {
		t.Fatalf("blob = %v", b)
	}
	// the form of a saved connection is not prefilled in change mode
	if _, err = r.o.UpdateConnector(ctx, nil, id, map[string]string{"user": "bo", "address_mode": "change"}); err != nil {
		t.Fatal(err)
	}
	_, vals, err := r.o.ConnectorCredentials(ctx, nil, id)
	must(t, err)
	if vals["address_mode"] != "change" || vals["client_ip"] != "" {
		t.Fatalf("form values = %v", vals)
	}
}

func TestOutboundFormNote(t *testing.T) {
	t.Parallel()
	r := newOutRig(t)
	ctx := context.Background()
	help := func() (string, string) {
		k, err := r.o.ConnectorFormFor(ctx, nil, "xout")
		must(t, err)
		s := k.Steps[0]
		for _, f := range s.Fields {
			if f.Name == "client_ip" {
				return f.Help, s.Note
			}
		}
		return "", ""
	}
	// the NAT line is about the typed IP, so it sits with that field
	h, note := help()
	if note != "" || !strings.Contains(h, "Behind NAT") || strings.Contains(h, "Can change") {
		t.Fatalf("help %q note %q", h, note)
	}
	// a controller behind a router that follows its found address is told
	rr := newOutRig(t, worker.Iface{Name: "eth0", Prefixes: []string{"192.168.1.5/24"}})
	ctl, err := rr.o.controllerID(ctx)
	must(t, err)
	must(t, rr.o.store.Nodes.SetFound(ctx, ctl, "203.0.113.77", time.Now()))
	k, err := rr.o.ConnectorFormFor(ctx, nil, "xout")
	must(t, err)
	for _, f := range k.Steps[0].Fields {
		if f.Name == "client_ip" && !strings.Contains(f.Help, "pick Can change") {
			t.Fatalf("help = %q", f.Help)
		}
	}
	// and the change mode asks for the found address
	a, err := rr.add(t, nil, map[string]string{"user": "jo", "address_mode": "change"})
	must(t, err)
	row, _ := rr.o.store.Connectors.Get(ctx, a.Connector.ID)
	_, _, err = rr.o.open(row)
	must(t, err)
	if c := rr.kind.last(); c.source != "203.0.113.77" {
		t.Fatalf("source = %q", c.source)
	}
}

func TestOutboundCallerRefusedText(t *testing.T) {
	t.Parallel()
	r := newOutRig(t)
	ctx := context.Background()
	cr := connectors.CallerRefused{Provider: "Namecheap"}
	srv := r.o.refusedText(ctx, nil, cr)
	if !strings.Contains(srv, "Send calls through a node") || !strings.Contains(srv, "Allow API access from any IP") {
		t.Fatalf("server text = %q", srv)
	}
	if org := r.o.refusedText(ctx, &r.org, cr); strings.Contains(org, "node") || !strings.Contains(org, "Allow API access from any IP") {
		t.Fatalf("org text = %q", org)
	}
	// no node could carry the calls: only the other fix is offered
	for _, id := range []string{"w1"} {
		n, _ := r.o.store.Nodes.Get(ctx, id)
		n.Status = node.StatusOffline
		must(t, r.o.store.Nodes.Update(ctx, n))
	}
	if s := r.o.refusedText(ctx, nil, cr); strings.Contains(s, "node") {
		t.Fatalf("text with no node = %q", s)
	}
	// the banner and the check line say the same, and an org's never names a node
	a, err := r.add(t, &r.org, map[string]string{"user": "jo"})
	must(t, err)
	r.o.failed(ctx, a.Connector.ID, connectors.CallerRefused{Provider: "Namecheap"})
	row, _ := r.o.store.Connectors.Get(ctx, a.Connector.ID)
	if strings.Contains(row.CheckError, "node") || !strings.Contains(row.CheckError, "Allow API access") {
		t.Fatalf("check error = %q", row.CheckError)
	}
	n, _ := r.o.store.Nodes.Get(ctx, "w1")
	n.Status = node.StatusOnline
	must(t, r.o.store.Nodes.Update(ctx, n))
	banner := r.o.syncBanner(ctx, &dnscap.ZoneError{Zone: "acme.dev", Err: cr})
	if !strings.Contains(banner, "Send calls through a node") {
		t.Fatalf("banner = %q", banner)
	}
}

func modeHelp(t *testing.T, o *Orchestrator, org *string) string {
	t.Helper()
	k, err := o.ConnectorFormFor(context.Background(), org, "xout")
	must(t, err)
	for _, f := range k.Steps[0].Fields {
		if f.Name == "address_mode" {
			return f.Help
		}
	}
	return ""
}

// The address mode's help says what to do in the provider in every case, and
// names a node only where one is offered.
func TestOutboundAddressModeHelp(t *testing.T) {
	t.Parallel()
	r := newOutRig(t)
	ctx := context.Background()
	if h := modeHelp(t, r.o, nil); !strings.Contains(h, "allow any IP") || !strings.Contains(h, "send calls through a node") {
		t.Fatalf("server help = %q", h)
	}
	if h := modeHelp(t, r.o, &r.org); !strings.Contains(h, "allow any IP") || strings.Contains(h, "node") {
		t.Fatalf("org help = %q", h)
	}
	n, _ := r.o.store.Nodes.Get(ctx, "w1")
	n.Status = node.StatusOffline
	must(t, r.o.store.Nodes.Update(ctx, n))
	if h := modeHelp(t, r.o, nil); !strings.Contains(h, "allow any IP") || strings.Contains(h, "node") {
		t.Fatalf("help with no node = %q", h)
	}
}

// A node is posted by its plain name even while it is marked offline, and a
// name two nodes share is refused, never picked at random.
func TestSettleNodesByName(t *testing.T) {
	t.Parallel()
	raw := []connectors.Field{{Name: "through_node", Options: connectors.FixedNodes}}
	offered := []connectors.Field{{
		Name: "through_node", Type: connectors.FieldChoice, Choices: []string{"", "a", "b", "c"},
		ChoiceLabels: map[string]string{"": "This server", "a": "ext (offline)", "b": "lab", "c": "lab"},
	}}
	vals := map[string]string{"through_node": "ext"}
	if err := settleNodes(raw, offered, vals); err != nil || vals["through_node"] != "a" {
		t.Fatalf("offline name: %v %v", vals, err)
	}
	vals = map[string]string{"through_node": "lab"}
	if inv, ok := errs.IsInvalid(settleNodes(raw, offered, vals)); !ok || inv.Field != "through_node" {
		t.Fatal("a shared name was accepted")
	}
}

// cfRow saves a Cloudflare connection through node w1, as an add would have.
func (r *outRig) cfRow(t *testing.T, org *string) store.Connector {
	t.Helper()
	c := store.Connector{
		ID: "c-cf", OrgID: org, Kind: "cloudflare", Name: "Cloudflare", ShareAll: true,
		Settings: `{"token":"tok","through_node":"w1"}`, Capabilities: store.StringList{"dns"}, CreatedAt: time.Now(),
	}
	must(t, r.o.store.Connectors.Create(context.Background(), c))
	return c
}

func (r *outRig) nodeStatus(t *testing.T, id, status string) {
	t.Helper()
	n, err := r.o.store.Nodes.Get(context.Background(), id)
	must(t, err)
	n.Status = status
	must(t, r.o.store.Nodes.Update(context.Background(), n))
}

// A saved connector whose node went offline says so on its check line,
// exactly: no "did not answer", no URL.
func TestOutboundCheckSaysTheNodeIsOffline(t *testing.T) {
	t.Parallel()
	r := newOutRig(t)
	c := r.cfRow(t, nil)
	r.nodeStatus(t, "w1", node.StatusOffline)
	got, err := r.o.CheckConnector(context.Background(), nil, c.ID)
	must(t, err)
	if want := "Calls go through node-w1, which is offline."; got.CheckError != want {
		t.Fatalf("check line = %q, want %q", got.CheckError, want)
	}
}

// The records sync's problem holds the same sentence, no URL, and the
// same for Namecheap.
func TestOutboundSyncProblemSaysTheNodeIsOffline(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"cloudflare", "namecheap"} {
		r := newOutRig(t)
		ctx := context.Background()
		c := store.Connector{
			ID: "c-x", Kind: kind, Name: kind, ShareAll: true, Capabilities: store.StringList{"dns"}, CreatedAt: time.Now(),
			Settings: `{"token":"tok","user":"jo","key":"k","address_mode":"change","through_node":"w1"}`,
		}
		must(t, r.o.store.Connectors.Create(ctx, c))
		r.nodeStatus(t, "w1", node.StatusOffline)
		p, err := r.o.dnsOf(c)
		must(t, err)
		_, err = p.Get(ctx, "acme.dev")
		banner := r.o.syncBanner(ctx, &dnscap.ZoneError{Zone: "acme.dev", Err: err})
		if !strings.Contains(banner, "Calls go through node-w1, which is offline.") || strings.Contains(banner, "did not answer") || strings.Contains(banner, "http") {
			t.Errorf("%s: banner = %q", kind, banner)
		}
	}
}

// An update or an add through a node that refuses the call answers with
// that, in the error the web form and the API both show (Error, not a
// helper of the status line): the admin learns which node and why.
func TestOutboundAdminAnswersNameTheNode(t *testing.T) {
	t.Parallel()
	r := newOutRig(t)
	ctx := context.Background()
	c := r.cfRow(t, nil)
	r.refuse.Store(true)
	_, err := r.o.UpdateConnector(ctx, nil, c.ID, map[string]string{"token": "tok2", "through_node": "w1"})
	if err == nil || err.Error() != "node-w1 refused the call." || !errors.Is(err, errs.ErrRefused) {
		t.Fatalf("update = %v", err)
	}
	_, err = r.o.AddConnector(ctx, ConnectorAdd{Kind: "cloudflare", Values: map[string]string{"token": "tok", "through_node": "node-w1"}})
	if err == nil || err.Error() != "node-w1 refused the call." {
		t.Fatalf("add = %v", err)
	}
	// a zone list is a server admin's verb too
	r.refuse.Store(false)
	r.nodeStatus(t, "w1", node.StatusOffline)
	if _, err = r.o.DNSDomains(ctx, nil, c.ID); err == nil || err.Error() != "Calls go through node-w1, which is offline." {
		t.Fatalf("zone list = %v", err)
	}
}

// A node named in a config file or sent by the API that cannot take calls
// is told why, never "Not available here".
func TestOutboundNodeRefusalsSayWhy(t *testing.T) {
	t.Parallel()
	r := newOutRig(t)
	for name, want := range map[string]string{
		"node-w2": "no public address of its own",
		"node-w4": "node-w4 is offline.",
		"node-w3": "w3", // fine: an old agent is not offered, and says so
		"nope":    "No node is called nope.",
	} {
		_, err := r.add(t, nil, map[string]string{"user": "jo", "address_mode": "change", "through_node": name})
		inv, ok := errs.IsInvalid(err)
		if !ok || inv.Field != "through_node" || strings.Contains(inv.Msg, "Not available here") || (name != "node-w3" && !strings.Contains(inv.Msg, want)) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// an org is told only that it is not available
	_, err := r.add(t, &r.org, map[string]string{"user": "jo", "address_mode": "change", "through_node": "node-w4"})
	if inv, ok := errs.IsInvalid(err); !ok || inv.Msg != "Not available here." {
		t.Errorf("org: %v", err)
	}
}

// An org that uses a shared server connector never gets the node's name:
// not in the sync banner it may see, not in the error an action of its own
// (a tile domain's record write) hands back. The admin's banner names it.
func TestOutboundOrgNeverGetsTheNodeName(t *testing.T) {
	t.Parallel()
	r := newOutRig(t)
	ctx := context.Background()
	c := r.cfRow(t, nil)
	must(t, r.o.store.DNSDomains.Create(ctx, store.DNSDomain{ID: "z-1", ConnectorID: c.ID, Name: "acme.dev", ShareAll: true, Records: store.CustomRecords{{ID: "r1", Name: "_x", Type: "TXT", Value: "v"}}, CreatedAt: time.Now()}))
	r.nodeStatus(t, "w1", node.StatusOffline)
	r.o.syncDNS()
	if got := r.o.DNSSyncErrorFor(ctx, &r.org); strings.Contains(got, "node-w1") {
		t.Fatalf("org banner = %q", got)
	}
	if admin := r.o.DNSSyncError(); !strings.Contains(admin, "node-w1") {
		t.Fatalf("admin banner lost the node: %q", admin)
	}
	p, err := r.o.dnsOf(c)
	must(t, err)
	_, err = p.Get(ctx, "acme.dev")
	err = dnsErrFor(errors.Join(&dnscap.ZoneError{Zone: "acme.dev", Err: err}), "acme.dev", "shop.acme.dev")
	if err == nil || strings.Contains(err.Error(), "node-w1") || strings.Contains(err.Error(), "http") {
		t.Fatalf("org action error = %v", err)
	}
	// a certificate's challenge runs on the server's row, but an org reads its error
	_, err = r.o.ACMEChallenge(ctx, false, "acme.dev", []libdns.RR{{Name: "_acme-challenge.shop", Type: "TXT", Data: "x"}})
	if err == nil || !strings.Contains(err.Error(), "cannot reach its provider") || strings.Contains(err.Error(), "node-w1") {
		t.Fatalf("certificate error = %v", err)
	}
}
