package service_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
	"sync/atomic"
)

// failSet is a settings store whose Set of panel_address can be made to fail.
type failSet struct {
	store.SettingStore
	on *atomic.Bool
}

func (f failSet) Set(ctx context.Context, k, v string) error {
	if k == "panel_address" && f.on.Load() {
		return errors.New("disk full")
	}
	return f.SettingStore.Set(ctx, k, v)
}

const (
	mvX = "203.0.113.10"
	mvY = "203.0.113.20"
	mvZ = "203.0.113.30"
)

// mvRig is acme.dev and shop.io managed through one server connector, the
// controller's records pointing at mvX, a tile domain shop.acme.dev, an
// adopted www at mvX in both zones (selected, so it moves), and somebody
// else's blog at mvX in both zones: never selected, so no move writes it.
type mvRig struct {
	env  *servicetest.Env
	srv  string
	node string
	tile servicetest.Tile
	dom  service.Domain
	org2 string
}

func newMvRig(t *testing.T, opts ...service.Option) *mvRig {
	t.Helper()
	env := servicetest.NewWith(t, opts)
	env.DNS.Zones = []service.DNSZone{{Name: "acme.dev", OurDNS: true}, {Name: "shop.io", OurDNS: true}, {Name: "away.com"}}
	acme, other := env.Org(t, "acme"), env.Org(t, "other")
	ctx := context.Background()
	setIP(t, env, mvX)
	srv, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: nil, Kind: "namecheap", Values: account()})
	if err != nil {
		t.Fatal(err)
	}
	env.DNS.Put("acme.dev",
		a("blog", mvX), a("www", mvX), a("keep", "198.51.100.50"),
		libdns.RR{Name: "@", Type: "TXT", Data: "v=spf1 ip4:" + mvX + " -all"},
		libdns.RR{Name: "@", Type: "MX", Data: "10 mail.example.net."},
		libdns.RR{Name: "@", Type: "CAA", Data: `0 issue "ca.example"`})
	env.DNS.Put("shop.io", a("blog", mvX), a("www", mvX))
	adopt := []service.DNSRef{{Name: "www", Type: "A", Value: mvX}}
	for _, z := range []string{"acme.dev", "shop.io"} {
		if _, err := env.Orch.ManageDNSDomainAdopting(ctx, nil, srv.Connector.ID, z, "", nil, adopt); err != nil {
			t.Fatal(err)
		}
	}
	tl := env.Tile(t, acme)
	d, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev"})
	if err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	ns, _ := env.Store.Nodes.List(ctx)
	return &mvRig{env: env, srv: srv.Connector.ID, node: ns[0].ID, tile: tl, dom: d, org2: other}
}

// custom declares an A at mvX on the tile domain (api.shop.acme.dev) and on
// acme.dev itself (apex.acme.dev), and a TXT on each.
func (r *mvRig) custom(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	for _, in := range []service.CustomRecordIn{{Name: "api", Type: "A", Value: mvX}, {Name: "txt", Type: "TXT", Value: "v=" + mvX}} {
		if _, err := r.env.Orch.AddTileDomainRecord(ctx, r.tile.ID, r.dom.ID, in); err != nil {
			t.Fatal(err)
		}
	}
	for _, in := range []service.CustomRecordIn{{Name: "apex", Type: "A", Value: mvX}, {Name: "ztxt", Type: "TXT", Value: "z"}} {
		if _, err := r.env.Orch.AddDNSDomainRecord(ctx, nil, r.srv, "acme.dev", in); err != nil {
			t.Fatal(err)
		}
	}
}

// change records old to new and runs the background sync.
func (r *mvRig) change(t *testing.T, old, new string, trusted bool) {
	t.Helper()
	setIP(t, r.env, new)
	if err := r.env.Orch.AddChangeForTest(context.Background(), old, new, []string{r.node}, trusted); err != nil {
		t.Fatal(err)
	}
	r.sync()
}

func (r *mvRig) sync() {
	r.env.Orch.KickDNSForTest()
	r.env.Orch.WaitDNS()
}

func (r *mvRig) changes(t *testing.T) []service.AddressChange {
	t.Helper()
	cs, err := r.env.Orch.AddressChanges(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

func (r *mvRig) audits(t *testing.T) []store.SecurityEvent {
	t.Helper()
	es, err := r.env.Store.SecurityEvents.Find(context.Background(), store.SecurityFilter{Action: "address.moved"})
	if err != nil {
		t.Fatal(err)
	}
	return es
}

// nowhere fails when any A record in the zone still has ip, and when the
// foreign blog is anywhere but mvX: the same address gives no right to it.
func nowhere(t *testing.T, env *servicetest.Env, ip string, zones ...string) {
	t.Helper()
	for _, z := range zones {
		for _, r := range env.DNS.Zone(z) {
			switch {
			case r.Type != "A":
			case r.Name == "blog":
				if r.Data != mvX {
					t.Errorf("%s: the foreign blog was written: %s", z, r.Data)
				}
			case r.Data == ip:
				t.Errorf("%s still has an A at %s: %s", z, ip, r.Name)
			}
		}
		if !has(env.DNS.Zone(z), "blog", "A", mvX) {
			t.Errorf("%s: the foreign blog is gone: %v", z, env.DNS.Zone(z))
		}
	}
}

// neverMoved fails when a zone of the change lists name as moved.
func neverMoved(t *testing.T, c service.AddressChange, name string) {
	t.Helper()
	for _, d := range c.Done {
		if slices.ContainsFunc(d.Moved, func(m dnscap.MovedRecord) bool { return m.Name == name }) {
			t.Errorf("%s: %s is listed as moved: %+v", d.Zone, name, d.Moved)
		}
	}
}

func problemsOf(t *testing.T, env *servicetest.Env, prefix string) []service.Problem {
	t.Helper()
	ps, err := env.Orch.Problems(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []service.Problem
	for _, p := range ps {
		if strings.HasPrefix(p.Key, prefix) {
			out = append(out, p)
		}
	}
	return out
}

// noBadProblems fails when an address problem that is not an info notice
// is left.
func noBadProblems(t *testing.T, env *servicetest.Env) {
	t.Helper()
	for _, p := range problemsOf(t, env, "address.") {
		if !p.Info() {
			t.Errorf("problem left: %+v", p)
		}
	}
}

// X to Y moves stackr's own records, the custom A records in both stores
// and the adopted ones, in both zones; the foreign blog and the held name
// stay put; MX, TXT and CAA are not touched; the change finishes once, with
// one audit entry.
func TestAddressMoveEverything(t *testing.T) {
	t.Parallel()
	r := newMvRig(t)
	r.custom(t)
	env := r.env
	// a held row: dev.acme.dev has a record of stackr's and no want
	if _, err := env.Orch.AttachDomain(context.Background(), r.tile.ID, service.DomainSpec{Host: "dev.acme.dev"}); err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	if err := env.Store.Settings.Set(context.Background(), "dns_hold", "dev.acme.dev"); err != nil {
		t.Fatal(err)
	}
	// the preview says the same: the foreign and the held names are left
	admin := &service.Principal{User: service.User{ID: "u-admin"}, Access: authz.User{ID: "u-admin", Active: true, Admin: true}}
	plan, err := env.Orch.PlanAutomaticAddress(context.Background(), admin, r.node)
	if err != nil {
		t.Fatal(err)
	}
	left := map[string]bool{}
	for _, rec := range plan.Left {
		left[rec.Host] = true
	}
	for _, h := range []string{"blog.acme.dev", "blog.shop.io", "dev.acme.dev"} {
		if !left[h] {
			t.Errorf("preview does not leave %s: %+v", h, plan.Left)
		}
	}
	for _, pz := range plan.Zones {
		for _, rec := range pz.Records {
			if left[rec.Host] || rec.Foreign {
				t.Errorf("preview moves %+v", rec)
			}
		}
	}
	r.change(t, mvX, mvY, true)

	z := env.DNS.Zone("acme.dev")
	for _, n := range []string{"shop", "www", "api.shop", "apex"} {
		if !has(z, n, "A", mvY) || has(z, n, "A", mvX) {
			t.Errorf("acme.dev %s is not at Y: %v", n, z)
		}
	}
	for _, n := range []string{"blog", "dev"} { // foreign, held
		if !has(z, n, "A", mvX) || has(z, n, "A", mvY) {
			t.Errorf("acme.dev %s moved: %v", n, z)
		}
	}
	if !has(z, "keep", "A", "198.51.100.50") ||
		!has(z, "@", "TXT", "v=spf1 ip4:"+mvX+" -all") || !has(z, "@", "MX", "10 mail.example.net.") ||
		!has(z, "@", "CAA", `0 issue "ca.example"`) || !has(z, "txt.shop", "TXT", "v="+mvX) {
		t.Errorf("a record that is not an A at X changed: %v", z)
	}
	nowhere(t, env, mvX, "shop.io")
	if !has(env.DNS.Zone("shop.io"), "www", "A", mvY) {
		t.Errorf("shop.io: %v", env.DNS.Zone("shop.io"))
	}

	// the typed values and the rows follow
	d, _ := env.Store.Domains.Get(context.Background(), r.dom.ID)
	for _, c := range d.Records {
		if (c.Name == "api") != (c.Value == mvY) && c.Type == "A" {
			t.Errorf("tile record %+v", c)
		}
		if c.Type == "TXT" && c.Value != "v="+mvX {
			t.Errorf("a TXT was rewritten: %+v", c)
		}
	}
	zs, _ := env.Store.DNSDomains.List(context.Background())
	for _, row := range zs {
		for _, c := range row.Records {
			if c.Type == "A" && c.Value != mvY || c.Type == "TXT" && c.Value != "z" {
				t.Errorf("zone record %+v", c)
			}
		}
	}
	rows, _ := env.Store.DNSRecords.List(context.Background())
	for _, row := range rows {
		if row.Type == "A" && (row.Value == mvY) == (row.Name == "dev") {
			t.Errorf("row %s %s says %s", row.Zone, row.Name, row.Value)
		}
		if row.Name == "blog" {
			t.Errorf("a foreign record got a row: %+v", row)
		}
	}

	cs := r.changes(t)
	if len(cs) != 1 || cs[0].DoneAt == nil || len(cs[0].Zones) != 0 || len(cs[0].Done) != 2 || len(cs[0].Files) != 0 {
		t.Fatalf("change = %+v", cs)
	}
	neverMoved(t, cs[0], "blog") // foreign
	neverMoved(t, cs[0], "dev")  // held
	if es := r.audits(t); len(es) != 1 || !strings.Contains(es[0].Detail, mvX+" to "+mvY) || strings.Contains(es[0].Detail, "blog") {
		t.Fatalf("audit = %+v", es)
	}
	// a later sync does nothing more
	r.sync()
	if got := r.audits(t); len(got) != 1 {
		t.Errorf("audit twice: %v", got)
	}
	noBadProblems(t, env)
	// the detached info notice of the finished change: shop, www, api.shop
	// and apex in acme.dev, www in shop.io
	var info []service.Problem
	for i := 0; i < 2000 && len(info) == 0; i++ {
		info = append(info, problemsOf(t, env, "address.changed.")...)
		if len(info) == 0 {
			time.Sleep(5 * time.Millisecond)
		}
	}
	if len(info) != 1 || !info[0].Info() || !strings.Contains(info[0].Message, "5 records moved") {
		t.Errorf("notice = %+v", info)
	}
}

// A zone with a scope moves the adopted record inside it and lists what is
// outside, the www it handed back too.
func TestAddressMoveScopedLeft(t *testing.T) {
	t.Parallel()
	r := newMvRig(t)
	ctx := context.Background()
	r.env.DNS.Put("shop.io", a("x.app", mvX))
	adopt := []service.DNSRef{{Name: "x.app", Type: "A", Value: mvX}}
	if _, err := r.env.Orch.RescopeDNSDomain(ctx, nil, r.srv, "shop.io", "app.shop.io", nil, adopt); err != nil {
		t.Fatal(err)
	}
	r.env.Orch.WaitDNS()
	r.change(t, mvX, mvY, true)
	z := r.env.DNS.Zone("shop.io")
	if !has(z, "x.app", "A", mvY) || !has(z, "blog", "A", mvX) || !has(z, "www", "A", mvX) {
		t.Fatalf("shop.io = %v", z)
	}
	cs := r.changes(t)
	for _, d := range cs[0].Done {
		if d.Zone != "shop.io" {
			continue
		}
		var left []string
		for _, m := range d.Left {
			left = append(left, m.Name)
		}
		slices.Sort(left)
		if !slices.Equal(left, []string{"blog", "www"}) || len(d.Moved) != 1 || d.Moved[0].Name != "x.app" {
			t.Errorf("Moved = %+v, Left = %+v", d.Moved, d.Left)
		}
	}
}

// A record declared in a stack file is not rewritten; the change names it.
func TestAddressMoveStackFileRecord(t *testing.T) {
	t.Parallel()
	r := newMvRig(t)
	r.custom(t)
	ctx := context.Background()
	st, err := r.env.Store.Stacks.Get(ctx, r.tile.Stack)
	if err != nil {
		t.Fatal(err)
	}
	st.ConfigRepo = "https://example.invalid/repo.git"
	if err := r.env.Store.Stacks.Update(ctx, st); err != nil {
		t.Fatal(err)
	}
	r.change(t, mvX, mvY, true)

	d, _ := r.env.Store.Domains.Get(ctx, r.dom.ID)
	for _, c := range d.Records {
		if c.Type == "A" && c.Value != mvX {
			t.Errorf("a file record was rewritten: %+v", c)
		}
	}
	z := r.env.DNS.Zone("acme.dev")
	if !has(z, "api.shop", "A", mvX) || !has(z, "apex", "A", mvY) || !has(z, "www", "A", mvY) || !has(z, "blog", "A", mvX) {
		t.Errorf("zone = %v", z)
	}
	cs := r.changes(t)
	if len(cs[0].Files) != 1 || cs[0].Files[0] != "api.shop.acme.dev A (stackr-compose.yml)" {
		t.Errorf("Files = %v", cs[0].Files)
	}
	r.sync()
	if cs = r.changes(t); len(cs[0].Files) != 1 {
		t.Errorf("Files grew: %v", cs[0].Files)
	}
}

// panel_address in ip mode follows; one the server file declares is named.
func TestAddressMovePanelAddress(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newMvRig(t)
	if err := r.env.Store.Settings.Set(ctx, "panel_address", "ip:"+mvX); err != nil {
		t.Fatal(err)
	}
	r.change(t, mvX, mvY, true)
	if v, _, _ := r.env.Store.Settings.Get(ctx, "panel_address"); v != "ip:"+mvY {
		t.Errorf("panel_address = %q", v)
	}

	f := newMvRig(t)
	set := func(k, v string) {
		if err := f.env.Store.Settings.Set(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	set("panel_address", "ip:"+mvX)
	set("server_config_repo", "https://example.invalid/server.git")
	err := f.env.Store.ServerPlans.Create(ctx, store.ServerPlan{ID: "sp-1", Source: "local", Status: "applied", CreatedAt: time.Now(),
		File: "version: 1\nsettings:\n  panel_address: ip:" + mvX + "\n"})
	if err != nil {
		t.Fatal(err)
	}
	f.change(t, mvX, mvY, true)
	if v, _, _ := f.env.Store.Settings.Get(ctx, "panel_address"); v != "ip:"+mvX {
		t.Errorf("a declared panel_address was rewritten: %q", v)
	}
	if cs := f.changes(t); len(cs[0].Files) != 1 || !strings.HasPrefix(cs[0].Files[0], "panel_address") {
		t.Errorf("Files = %v", cs[0].Files)
	}
}

// X to Y with one zone failing, then Y to Z, a restart, and the heal: every
// record ends at Z. The failing zone raises the red problem, which clears.
func TestAddressMoveChainFailRestart(t *testing.T) {
	t.Parallel()
	r := newMvRig(t)
	r.custom(t)
	ctx := context.Background()
	r.env.DNS.FailZone("shop.io", errors.New("provider says no"))
	r.change(t, mvX, mvY, true)

	cs := r.changes(t)
	if len(cs) != 1 || !slices.Equal(cs[0].Zones, []string{"shop.io"}) || cs[0].DoneAt != nil || len(cs[0].Done) != 1 {
		t.Fatalf("after the failure: %+v", cs)
	}
	ps := problemsOf(t, r.env, "address.move.")
	if len(ps) != 1 || ps[0].Severity != service.SevCritical || !strings.Contains(ps[0].Message, "shop.io") || !strings.Contains(ps[0].Message, "provider says no") {
		t.Fatalf("problem = %+v", ps)
	}
	if !has(r.env.DNS.Zone("acme.dev"), "www", "A", mvY) || !has(r.env.DNS.Zone("shop.io"), "www", "A", mvX) {
		t.Fatal("zones after the failure")
	}

	// Y to Z while shop.io is still at X
	r.change(t, mvY, mvZ, true)
	if cs = r.changes(t); len(cs) != 2 {
		t.Fatalf("changes = %+v", cs)
	}
	nowhere(t, r.env, mvY, "acme.dev")

	// restart: a new orchestrator on the same store, the provider's zones kept
	if err := r.env.Orch.Close(); err != nil {
		t.Fatal(err)
	}
	r.env.DNS.FailZone("shop.io", nil)
	env2 := servicetest.NewWith(t, []service.Option{r.env.DNS.Option()}, func(c *service.Config) { *c = r.env.Config })
	env2.DNS = r.env.DNS
	env2.Orch.RetryDNSForTest(false) // the first tick after boot: no sync yet, a change is runnable
	env2.Orch.WaitDNS()

	nowhere(t, env2, mvX, "acme.dev", "shop.io")
	nowhere(t, env2, mvY, "acme.dev", "shop.io")
	for _, z := range []string{"acme.dev", "shop.io"} {
		if !has(env2.DNS.Zone(z), "www", "A", mvZ) {
			t.Errorf("%s = %v", z, env2.DNS.Zone(z))
		}
	}
	if !has(env2.DNS.Zone("acme.dev"), "shop", "A", mvZ) || !has(env2.DNS.Zone("acme.dev"), "api.shop", "A", mvZ) ||
		!has(env2.DNS.Zone("acme.dev"), "www", "A", mvZ) || !has(env2.DNS.Zone("acme.dev"), "apex", "A", mvZ) {
		t.Errorf("acme.dev = %v", env2.DNS.Zone("acme.dev"))
	}
	cs, err := env2.Orch.AddressChanges(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cs {
		if c.DoneAt == nil || len(c.Zones) != 0 {
			t.Errorf("not finished: %+v", c)
		}
	}
	noBadProblems(t, env2)
	es, _ := env2.Store.SecurityEvents.Find(ctx, store.SecurityFilter{Action: "address.moved"})
	if len(es) != 2 {
		t.Errorf("audit entries = %d, want one per change", len(es))
	}
}

// A failed zone is retried by the tick once the failed sync is old enough.
func TestAddressMoveFailedZoneRetries(t *testing.T) {
	t.Parallel()
	r := newMvRig(t)
	r.env.DNS.FailZone("shop.io", errors.New("down"))
	r.change(t, mvX, mvY, true)
	r.env.DNS.FailZone("shop.io", nil)
	r.env.Orch.RetryDNSForTest(false) // too young
	r.env.Orch.WaitDNS()
	if !has(r.env.DNS.Zone("shop.io"), "www", "A", mvX) {
		t.Fatal("retried before its time")
	}
	r.env.Orch.RetryDNSForTest(true)
	r.env.Orch.WaitDNS()
	if !has(r.env.DNS.Zone("shop.io"), "www", "A", mvY) {
		t.Fatalf("not retried: %v", r.env.DNS.Zone("shop.io"))
	}
	nowhere(t, r.env, mvX, "acme.dev", "shop.io")
	if cs := r.changes(t); cs[0].DoneAt == nil {
		t.Errorf("not finished: %+v", cs[0])
	}
}

// A zone nobody manages any more has nothing to move: it clears as done.
func TestAddressMoveUnmanagedZoneClears(t *testing.T) {
	t.Parallel()
	r := newMvRig(t)
	ctx := context.Background()
	setIP(t, r.env, mvY)
	if err := r.env.Orch.AddChangeForTest(ctx, mvX, mvY, []string{r.node}, true); err != nil {
		t.Fatal(err)
	}
	zs, _ := r.env.Store.DNSDomains.List(ctx)
	for _, z := range zs {
		if z.Name == "shop.io" {
			if err := r.env.Store.DNSDomains.Delete(ctx, z.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	r.sync()
	cs := r.changes(t)
	if cs[0].DoneAt == nil || len(cs[0].Zones) != 0 || !has(r.env.DNS.Zone("acme.dev"), "www", "A", mvY) || !has(r.env.DNS.Zone("acme.dev"), "blog", "A", mvX) {
		t.Fatalf("change = %+v", cs[0])
	}
}

// While the change is held for one source, only stackr's own records move;
// the warning says so; Move now lets the rest go.
func TestAddressMoveHeldOneSource(t *testing.T) {
	t.Parallel()
	r := newMvRig(t)
	r.custom(t)
	r.change(t, mvX, mvY, false)
	z := r.env.DNS.Zone("acme.dev")
	if !has(z, "shop", "A", mvY) || !has(z, "blog", "A", mvX) || !has(z, "api.shop", "A", mvX) || !has(z, "apex", "A", mvX) {
		t.Fatalf("held: %v", z)
	}
	cs := r.changes(t)
	if cs[0].Hold != service.HoldOneSource || cs[0].DoneAt != nil {
		t.Fatalf("change = %+v", cs[0])
	}
	r.env.Orch.RetryDNSForTest(false) // the tick shows the hold without a sync
	ps := problemsOf(t, r.env, "address.hold.")
	want := "The address changed from " + mvX + " to " + mvY + ". Managed records wait for you."
	if len(ps) != 1 || ps[0].Severity != service.SevWarning || ps[0].Message != want {
		t.Fatalf("problem = %+v", ps)
	}

	admin := &service.Principal{User: service.User{ID: "u-admin"}, Access: authz.User{ID: "u-admin", Active: true, Admin: true}}
	if err := r.env.Orch.MoveAddressNow(context.Background(), admin, cs[0].ID); err != nil {
		t.Fatal(err)
	}
	r.env.Orch.WaitDNS()
	nowhere(t, r.env, mvX, "acme.dev", "shop.io")
	if !has(r.env.DNS.Zone("acme.dev"), "api.shop", "A", mvY) {
		t.Errorf("typed record after Move now: %v", r.env.DNS.Zone("acme.dev"))
	}
	noBadProblems(t, r.env)
}

// Old is still another node's address: the change is held, nothing foreign
// or typed moves, the warning names the node.
func TestAddressMoveSharedOld(t *testing.T) {
	t.Parallel()
	r := newMvRig(t)
	r.custom(t)
	ctx := context.Background()
	err := r.env.Store.Nodes.Create(ctx, store.Node{ID: "w2", Name: "w-two", Slug: "w-two", Role: "worker", Tags: "[]",
		RangeCIDR: "10.209.0.0/16", Status: "online", PublicIP: mvX, CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	r.change(t, mvX, mvY, true)
	z := r.env.DNS.Zone("acme.dev")
	if !has(z, "blog", "A", mvX) || !has(z, "api.shop", "A", mvX) || !has(z, "apex", "A", mvX) {
		t.Fatalf("shared old moved something: %v", z)
	}
	r.env.Orch.RetryDNSForTest(false)
	ps := problemsOf(t, r.env, "address.hold.")
	if len(ps) != 1 || !strings.Contains(ps[0].Message, "w-two") {
		t.Fatalf("problem = %+v", ps)
	}
	if cs := r.changes(t); cs[0].Hold != service.HoldShared || cs[0].HoldNode != "w2" {
		t.Errorf("change = %+v", cs[0])
	}
}

// A proxied adopted record keeps its flag through the move.
func TestAddressMoveKeepsProxied(t *testing.T) {
	t.Parallel()
	r := newMvRig(t)
	r.env.DNS.OfferProxy()
	r.env.DNS.SetOptions("acme.dev", "www", "A", mvX, map[string]string{"proxied": "true"})
	r.change(t, mvX, mvY, true)
	if !has(r.env.DNS.Zone("acme.dev"), "www", "A", mvY) || r.env.DNS.OptionsOf("acme.dev", "www", "A", mvY)["proxied"] != "true" {
		t.Fatalf("zone = %v, options = %v", r.env.DNS.Zone("acme.dev"), r.env.DNS.OptionsOf("acme.dev", "www", "A", mvY))
	}
}

// Syncs that run while the move starts never leave a record at Old.
func TestAddressMoveRacingSyncs(t *testing.T) {
	t.Parallel()
	r := newMvRig(t)
	r.custom(t)
	ctx := context.Background()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // user driven syncs: add and remove a record in a loop
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			rec, err := r.env.Orch.AddTileDomainRecord(ctx, r.tile.ID, r.dom.ID, service.CustomRecordIn{Name: "race", Type: "TXT", Value: "v=" + string(rune('a'+i%20))})
			if err == nil {
				_ = r.env.Orch.RemoveTileDomainRecord(ctx, r.tile.ID, r.dom.ID, rec.ID)
			}
		}
	}()
	r.change(t, mvX, mvY, true)
	close(stop)
	wg.Wait()
	r.sync()
	nowhere(t, r.env, mvX, "acme.dev", "shop.io")
	if !has(r.env.DNS.Zone("acme.dev"), "api.shop", "A", mvY) {
		t.Errorf("zone = %v", r.env.DNS.Zone("acme.dev"))
	}
	d, _ := r.env.Store.Domains.Get(ctx, r.dom.ID)
	for _, c := range d.Records {
		if c.Type == "A" && c.Value != mvY {
			t.Errorf("record %+v", c)
		}
	}
}

// A user verb that wrote its stale copy of a record over the rewrite must
// not let the zone finish: the next sync rewrites it and moves again.
func TestAddressMoveLostRewriteHealsBeforeDone(t *testing.T) {
	t.Parallel()
	r := newMvRig(t)
	r.custom(t)
	ctx := context.Background()
	r.env.DNS.AfterNextGet(func() { // inside the move's own sync, after the rewrite
		d, err := r.env.Store.Domains.Get(ctx, r.dom.ID)
		if err != nil {
			t.Error(err)
			return
		}
		for i := range d.Records {
			if d.Records[i].Type == "A" {
				d.Records[i].Value = mvX
			}
		}
		if err := r.env.Store.Domains.Update(ctx, d); err != nil {
			t.Error(err)
		}
	})
	r.change(t, mvX, mvY, true)
	r.sync()
	d, _ := r.env.Store.Domains.Get(ctx, r.dom.ID)
	for _, c := range d.Records {
		if c.Type == "A" && c.Value != mvY {
			t.Errorf("record %+v", c)
		}
	}
	nowhere(t, r.env, mvX, "acme.dev", "shop.io")
	cs := r.changes(t)
	if cs[0].DoneAt == nil || len(r.audits(t)) != 1 {
		t.Errorf("change = %+v", cs[0])
	}
	// what the first pass moved is still listed: the zone is reported twice
	for _, d := range cs[0].Done {
		if d.Zone != "acme.dev" {
			continue
		}
		names := map[string]bool{}
		for _, m := range d.Moved {
			names[m.Name] = true
		}
		if names["blog"] || !names["www"] {
			t.Errorf("Moved lost the first pass: %+v", d.Moved)
		}
	}
	if es := r.audits(t); !strings.Contains(es[0].Detail, "records") || strings.Contains(es[0].Detail, " 0 records") {
		t.Errorf("audit = %q", es[0].Detail)
	}
}

// A tile whose org may not use the zone any more gets no rewrite, and its
// record does not hold the change back.
func TestAddressMoveUnusableZoneDoesNotLoop(t *testing.T) {
	t.Parallel()
	r := newMvRig(t)
	ctx := context.Background()
	tl := r.env.Tile(t, r.org2)
	d, err := r.env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "other.acme.dev"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.env.Orch.AddTileDomainRecord(ctx, tl.ID, d.ID, service.CustomRecordIn{Name: "api", Type: "A", Value: mvX}); err != nil {
		t.Fatal(err)
	}
	zs, _ := r.env.Store.DNSDomains.List(ctx)
	for _, z := range zs {
		if z.Name == "acme.dev" {
			z.ShareAll = false
			z.OrgIDs = store.StringList{"nobody"}
			if err := r.env.Store.DNSDomains.Update(ctx, z); err != nil {
				t.Fatal(err)
			}
		}
	}
	r.change(t, mvX, mvY, true)
	if cs := r.changes(t); cs[0].DoneAt == nil {
		t.Fatalf("change = %+v", cs[0])
	}
}

// One domain row that cannot be saved holds back its zone only: the other
// zone finishes, the red problem says which domain and why, nothing spins,
// and the heal finishes the change.
func TestAddressMoveFailingRowHoldsBackOnlyItsZone(t *testing.T) {
	t.Parallel()
	r := newMvRig(t)
	r.custom(t)
	ctx := context.Background()
	d, _ := r.env.Store.Domains.Get(ctx, r.dom.ID)
	good := d.ProxyJSON
	d.ProxyJSON = `{"through":"bogus"}` // an old row that no longer passes validation
	if err := r.env.Store.Domains.Update(ctx, d); err != nil {
		t.Fatal(err)
	}
	r.change(t, mvX, mvY, true)
	cs := r.changes(t)
	if len(cs) != 1 || !slices.Equal(cs[0].Zones, []string{"acme.dev"}) || cs[0].DoneAt != nil {
		t.Fatalf("change = %+v", cs)
	}
	if !has(r.env.DNS.Zone("shop.io"), "www", "A", mvY) || !has(r.env.DNS.Zone("acme.dev"), "www", "A", mvX) {
		t.Errorf("zones: %v %v", r.env.DNS.Zone("acme.dev"), r.env.DNS.Zone("shop.io"))
	}
	ps := problemsOf(t, r.env, "address.move.")
	if len(ps) != 1 || ps[0].Severity != service.SevCritical || !strings.Contains(ps[0].Message, "acme.dev") || !strings.Contains(ps[0].Message, "shop.acme.dev could not be saved") {
		t.Fatalf("problem = %+v", ps)
	}
	calls := r.env.DNS.Calls
	time.Sleep(300 * time.Millisecond)
	r.env.Orch.WaitDNS()
	if r.env.DNS.Calls != calls {
		t.Errorf("syncs kept running: %d provider calls", r.env.DNS.Calls-calls)
	}

	d, _ = r.env.Store.Domains.Get(ctx, r.dom.ID)
	d.ProxyJSON = good
	if err := r.env.Store.Domains.Update(ctx, d); err != nil {
		t.Fatal(err)
	}
	r.env.Orch.RetryDNSForTest(true)
	r.env.Orch.WaitDNS()
	nowhere(t, r.env, mvX, "acme.dev", "shop.io")
	if cs = r.changes(t); cs[0].DoneAt == nil {
		t.Errorf("not healed: %+v", cs[0])
	}
	noBadProblems(t, r.env)
}

// panel_address that cannot be written: the zones move, the change does not
// finish, the problem says why, and the retry finishes it.
func TestAddressMovePanelAddressWriteFails(t *testing.T) {
	t.Parallel()
	var failing atomic.Bool
	r := newMvRig(t, service.WithSettingsStore(func(s store.SettingStore) store.SettingStore { return failSet{s, &failing} }))
	ctx := context.Background()
	if err := r.env.Store.Settings.Set(ctx, "panel_address", "ip:"+mvX); err != nil {
		t.Fatal(err)
	}
	failing.Store(true)
	r.change(t, mvX, mvY, true)
	nowhere(t, r.env, mvX, "acme.dev", "shop.io")
	if cs := r.changes(t); cs[0].DoneAt != nil || len(cs[0].Zones) != 1 {
		t.Fatalf("change = %+v", cs[0])
	}
	if ps := problemsOf(t, r.env, "address.move."); len(ps) != 1 || !strings.Contains(ps[0].Message, "panel_address could not be saved: disk full") {
		t.Fatalf("problem = %+v", ps)
	}
	failing.Store(false)
	r.env.Orch.RetryDNSForTest(true)
	r.env.Orch.WaitDNS()
	if v, _, _ := r.env.Store.Settings.Get(ctx, "panel_address"); v != "ip:"+mvY {
		t.Errorf("panel_address = %q", v)
	}
	if cs := r.changes(t); cs[0].DoneAt == nil {
		t.Errorf("not healed: %+v", cs[0])
	}
	noBadProblems(t, r.env)
}

// A user's edit between the list and the write is kept: the row is read
// again right before the write.
func TestAddressMoveTileRowEditSurvives(t *testing.T) {
	t.Parallel()
	r := newMvRig(t)
	r.custom(t)
	ctx := context.Background()
	d, _ := r.env.Store.Domains.Get(ctx, r.dom.ID) // what the list saw
	d.Records = append(d.Records, store.CustomRecord{ID: "late", Name: "late", Type: "TXT", Value: "added since"})
	if err := r.env.Store.Domains.Update(ctx, d); err != nil {
		t.Fatal(err)
	}
	if err := r.env.Orch.RewriteTileRowForTest(ctx, r.dom.ID, mvX, mvY, "acme.dev"); err != nil {
		t.Fatal(err)
	}
	d, _ = r.env.Store.Domains.Get(ctx, r.dom.ID)
	var late, api bool
	for _, c := range d.Records {
		late = late || c.ID == "late"
		api = api || c.Name == "api" && c.Value == mvY
	}
	if !late || !api {
		t.Errorf("records = %+v", d.Records)
	}
	if err := r.env.Orch.RewriteTileRowForTest(ctx, "gone", mvX, mvY, "acme.dev"); err != nil {
		t.Errorf("a missing row is skipped: %v", err)
	}
}

// Fixed to Automatic: the change's own sync counts stackr's own records
// too, so the notice and the change agree with what really moved.
func TestAddressMoveTypedToAutomaticCountsOwn(t *testing.T) {
	t.Parallel()
	r := newMvRig(t)
	ctx := context.Background()
	if err := r.env.Store.Nodes.SetFound(ctx, r.node, mvY, time.Now()); err != nil {
		t.Fatal(err)
	}
	r.env.Orch.WaitDNS()
	admin := &service.Principal{User: service.User{ID: "u-admin"}, Access: authz.User{ID: "u-admin", Active: true, Admin: true}}
	release := r.env.Orch.HoldDNSKicks() // the save's sync waits for the change below
	if _, err := r.env.Orch.SetNodePublicIP(ctx, admin, r.node, ""); err != nil {
		t.Fatal(err)
	}
	// the switch moves nothing: the first find waits for its outside test; it
	// passed, so the address is found and the change is the watch's
	if err := r.env.Store.Nodes.SetFound(ctx, r.node, mvY, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := r.env.Orch.AddChangeForTest(ctx, mvX, mvY, []string{r.node}, true); err != nil {
		t.Fatal(err)
	}
	count := func() int {
		n := 0
		for _, c := range r.changes(t) {
			for _, d := range c.Done {
				n += len(d.Moved)
			}
		}
		return n
	}
	release()
	r.env.Orch.WaitDNS() // the save kicks the sync; it carries the change
	if cs := r.changes(t); len(cs) != 1 || cs[0].DoneAt == nil || count() != 3 {
		t.Fatalf("after the sync: %+v", cs)
	}
	// shop (ours) and www (adopted) in acme.dev, www (adopted) in shop.io
	nowhere(t, r.env, mvX, "acme.dev", "shop.io")
	cs := r.changes(t)
	if len(cs) != 1 || cs[0].DoneAt == nil {
		t.Fatalf("changes = %+v", cs)
	}
	n := 0
	for _, d := range cs[0].Done {
		n += len(d.Moved)
	}
	if n != 3 {
		t.Errorf("moved = %d, want 3: %+v", n, cs[0].Done)
	}
	if es := r.audits(t); len(es) != 1 || !strings.Contains(es[0].Detail, "3 records") {
		t.Errorf("audit = %+v", es)
	}
	var info []service.Problem
	for i := 0; i < 2000 && len(info) == 0; i++ {
		info = problemsOf(t, r.env, "address.changed.")
		if len(info) == 0 {
			time.Sleep(5 * time.Millisecond)
		}
	}
	if len(info) != 1 || !strings.Contains(info[0].Message, "3 records moved") {
		t.Errorf("notice = %+v", info)
	}
	noBadProblems(t, r.env)
}

func TestAddressMoveKeepsPrivateAndHeldRecords(t *testing.T) {
	t.Parallel()
	r := newMvRig(t)
	ctx := t.Context()
	d, err := r.env.Store.Domains.Get(ctx, r.dom.ID)
	if err != nil {
		t.Fatal(err)
	}
	d.Records = append(d.Records, store.CustomRecord{Name: "private", Type: "A", Value: mvX, PrivateOnly: true})
	d.Records = append(d.Records, store.CustomRecord{Name: "held", Type: "A", Value: mvX})
	if err := r.env.Store.Settings.Set(ctx, "dns_hold", "held.shop.acme.dev"); err != nil {
		t.Fatal(err)
	}
	if err := r.env.Store.Domains.Update(ctx, d); err != nil {
		t.Fatal(err)
	}
	r.change(t, mvX, mvY, true)
	got, err := r.env.Store.Domains.Get(ctx, d.ID)
	if err != nil || !slices.Equal(got.Records, d.Records) || r.changes(t)[0].DoneAt == nil {
		t.Fatalf("private record or move status: %+v %v", got.Records, err)
	}
	for _, rr := range r.env.DNS.Zone("acme.dev") {
		if rr.Name == "private.shop" {
			t.Fatalf("private name in public DNS: %+v", rr)
		}
	}
}
