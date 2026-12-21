package service_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// cutRig is a Tailscale rig whose cutovers only move when the test says so.
type cutRig struct {
	tsRig
	gate func(fail bool)
}

func newCutRig(t *testing.T) cutRig {
	t.Helper()
	var gate atomic.Bool
	r := cutRig{tsRig: newTSRig(t, service.WithProxyPushGateForTest(&gate)), gate: gate.Store}
	r.env.Orch.ManualCutoversForTest()
	return r
}

// status is a post of the connector: joined, with its listener up or not,
// having applied dns.
func (r cutRig) status(ok bool, dns string) {
	phase := "joined"
	if !ok {
		phase = "joining"
	}
	r.env.Orch.SetTSRunForTest(r.install, phase, ok, dns)
}

func (r cutRig) pass(t *testing.T) (waiting bool) {
	t.Helper()
	r.env.Orch.CutoverPauseOverForTest() // each pass is one timer look
	w, err := r.env.Orch.CutoverPassForTest(context.Background())
	if err != nil {
		t.Fatalf("pass: %v", err)
	}
	return w
}

func (r cutRig) row(t *testing.T, host string) (store.IngressCutover, bool) {
	t.Helper()
	rows, err := r.env.Orch.CutoverRowsForTest(context.Background())
	must(t, err)
	for _, c := range rows {
		if c.Host == host {
			return c, true
		}
	}
	return store.IngressCutover{}, false
}

func (r cutRig) gen(t *testing.T) string {
	t.Helper()
	p, err := r.env.Orch.IngressPlanForTest(context.Background())
	must(t, err)
	return p.Generation
}

// records is the A records of host's name in acme.dev at the fake provider.
func (r cutRig) records(host string) []string {
	var out []string
	name := strings.TrimSuffix(host, ".acme.dev")
	for _, rr := range r.env.DNS.Zone("acme.dev") {
		if rr.Name == name && (rr.Type == "A" || rr.Type == "AAAA") {
			out = append(out, rr.Data)
		}
	}
	return out
}

func (r cutRig) inventoryDNS(t *testing.T, host string) bool {
	t.Helper()
	inv, err := r.env.Orch.ConnectorAddressesForTest(context.Background())
	must(t, err)
	for _, a := range inv.Addresses {
		if a.Host == host {
			return a.PrivateDNS
		}
	}
	t.Fatalf("host %s not in the inventory", host)
	return false
}

func mustFlags(t *testing.T, h service.HostPolicy, pubRoute, pubRec, privRoute, split bool) {
	t.Helper()
	if h.PublicRoute != pubRoute || h.PublicRecords != pubRec || h.PrivateRoute != privRoute || h.SplitDNS != split {
		t.Fatalf("flags of %s = route %t records %t private %t split %t, want %t %t %t %t",
			h.Host, h.PublicRoute, h.PublicRecords, h.PrivateRoute, h.SplitDNS, pubRoute, pubRec, privRoute, split)
	}
}

// A public host moves to private and back through every step in order, with
// the docker fake, the DNS fake and a fake connector status.
func TestCutoverEndToEnd(t *testing.T) {
	t.Parallel()
	r := newCutRig(t)
	ctx := context.Background()
	host := "shop.acme.dev"
	d, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: host, TileIngress: "direct"})
	must(t, err)
	must(t, r.env.Orch.ReconcileDNSForTest(ctx))
	r.settle(t) // a public host: nothing to move
	if got := r.records(host); len(got) != 1 {
		t.Fatalf("public host records = %v", got)
	}
	if _, ok := r.row(t, host); ok {
		t.Fatal("a public host has a cutover")
	}

	// to private: the pick changes, the public route closes at once, the records stay
	_, err = r.env.Orch.SetDomainTileIngress(ctx, d.ID, "tailscale")
	must(t, err)
	mustFlags(t, r.want(t, host), false, true, false, false)
	if c, ok := r.row(t, host); ok && c.Step != "routes" {
		t.Fatalf("step %q", c.Step)
	}

	// 1. no proxy acknowledges: nothing moves, the records stay
	r.gate(true)
	r.status(true, "")
	r.pass(t)
	c, ok := r.row(t, host)
	if !ok || c.Direction != "to_private" || c.Step != "routes" {
		t.Fatalf("row = %+v %t, want to_private at routes", c, ok)
	}
	if got := r.records(host); len(got) != 1 {
		t.Fatalf("records removed before the proxies acknowledged: %v", got)
	}
	mustFlags(t, r.want(t, host), false, true, false, false)

	// 2. the proxies acknowledge: the records go, the private route renders, the
	// listener is not answering yet, so no split entry
	r.gate(false)
	r.status(false, "")
	r.pass(t)
	if got := r.records(host); len(got) != 0 {
		t.Fatalf("records after the 403: %v", got)
	}
	c, _ = r.row(t, host)
	if c.Step != "split" || c.Generation != "" {
		t.Fatalf("row = %+v, want split unpublished", c)
	}
	mustFlags(t, r.want(t, host), false, false, true, false)
	if r.inventoryDNS(t, host) {
		t.Fatal("split DNS published before the listener answered")
	}

	// 3. the listener answers: the split entry goes out, and the row waits
	// for the connector to apply it (a restart in between changes nothing)
	r.status(true, "stale")
	r.env.Orch.RestartCutoverForTest()
	if !r.pass(t) {
		t.Fatal("done before the connector applied the DNS")
	}
	c, _ = r.row(t, host)
	if c.Step != "split" || c.Generation != "published" {
		t.Fatalf("row = %+v, want split published", c)
	}
	mustFlags(t, r.want(t, host), false, false, true, true)
	if !r.inventoryDNS(t, host) {
		t.Fatal("split DNS not in the inventory")
	}

	// 4. the connector applies the generation: done, and live
	r.status(true, r.gen(t))
	if r.pass(t) {
		t.Fatal("still waiting after the connector applied the DNS")
	}
	if _, ok := r.row(t, host); ok {
		t.Fatal("row kept after done")
	}
	live, _ := r.env.Orch.PrivateLiveForTest(ctx)
	if !live[host] {
		t.Fatalf("live = %v", live)
	}
	mustFlags(t, r.want(t, host), false, false, true, true)

	// back to public: route and records come first while the private path serves
	_, err = r.env.Orch.SetDomainTileIngress(ctx, d.ID, "direct", rowCode(r, d.ID, "direct"))
	must(t, err)
	mustFlags(t, r.want(t, host), true, true, true, true)
	r.gate(true)
	r.pass(t)
	if c, _ := r.row(t, host); c.Direction != "to_public" || c.Step != "routes" {
		t.Fatalf("row = %+v, want to_public at routes while the proxies are behind", c)
	}
	mustFlags(t, r.want(t, host), true, true, true, true)
	r.gate(false)
	r.status(true, "stale")
	r.pass(t)
	if got := r.records(host); len(got) != 1 {
		t.Fatalf("records not back before the split entry went: %v", got)
	}
	c, _ = r.row(t, host)
	if c.Step != "split" {
		t.Fatalf("row = %+v, want split", c)
	}
	// the private route stays until the connector confirmed the split entry is gone
	mustFlags(t, r.want(t, host), true, true, true, false)
	if r.inventoryDNS(t, host) {
		t.Fatal("split DNS still published")
	}
	r.status(true, r.gen(t))
	if r.pass(t) {
		t.Fatal("still waiting after the confirmation")
	}
	if _, ok := r.row(t, host); ok {
		t.Fatal("row kept after done")
	}
	mustFlags(t, r.want(t, host), true, true, false, false)
	if live, _ = r.env.Orch.PrivateLiveForTest(ctx); live[host] {
		t.Fatalf("live = %v", live)
	}
}

// Answers stackr did not make, and may not delete, are reported; the records
// stackr made go.
func TestCutoverReportsSurvivingAnswers(t *testing.T) {
	t.Parallel()
	r := newCutRig(t)
	ctx := context.Background()
	host := "shop.acme.dev"
	d, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: host, TileIngress: "direct"})
	must(t, err)
	if len(r.records(host)) != 1 {
		t.Fatalf("records = %v", r.records(host))
	}
	r.env.DNS.Put("acme.dev",
		libdns.RR{Name: "shop", Type: "A", Data: "192.0.2.77", TTL: 300e9},
		libdns.RR{Name: "*", Type: "A", Data: "192.0.2.9", TTL: 300e9})
	_, err = r.env.Orch.SetDomainTileIngress(ctx, d.ID, "tailscale")
	must(t, err)
	r.status(true, "")
	r.pass(t)
	got := r.records(host)
	if !slices.Contains(got, "192.0.2.77") || len(got) != 1 {
		t.Fatalf("records = %v, want only the foreign one", got)
	}
	if !slices.ContainsFunc(r.env.DNS.Zone("acme.dev"), func(x libdns.RR) bool { return x.Name == "*" }) {
		t.Fatal("the wildcard was deleted")
	}
	c, _ := r.row(t, host)
	for _, want := range []string{"192.0.2.77", "192.0.2.9"} {
		if !strings.Contains(c.Report, want) {
			t.Errorf("report %q lacks %s", c.Report, want)
		}
	}
	ps, err := r.env.Orch.Problems(ctx)
	must(t, err)
	if !slices.ContainsFunc(ps, func(p service.Problem) bool {
		return p.Key == "cutover."+host && strings.Contains(p.Message, "192.0.2.9")
	}) {
		t.Errorf("no cutover problem in %+v", ps)
	}
}

// A host that cannot be served privately goes closed and is parked: when it
// can be served again it takes the whole probe path, never a direct publish.
func TestCutoverBlockedHostParksThenProbes(t *testing.T) {
	t.Parallel()
	r := newCutRig(t)
	ctx := context.Background()
	host := "shop.acme.dev"
	d, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: host, TileIngress: "direct"})
	must(t, err)
	r.binding(t, "active", r.conn) // picking tailscale needs a connection
	_, err = r.env.Orch.SetDomainTileIngress(ctx, d.ID, "tailscale")
	must(t, err)
	r.binding(t, "active", "") // then it goes away: tailscale cannot serve
	closed(t, r.want(t, host), "not connected")
	if r.pass(t) {
		t.Fatal("a parked host keeps the driver waiting")
	}
	closed(t, r.want(t, host), "not connected")
	if len(r.records(host)) != 0 {
		t.Fatalf("records = %v", r.records(host))
	}
	if c, ok := r.row(t, host); !ok || c.Step != "split" {
		t.Fatalf("row = %+v %t, want parked at split", c, ok)
	}
	if live, _ := r.env.Orch.PrivateLiveForTest(ctx); live[host] {
		t.Fatal("a closed host is not live")
	}
	// a host that cannot be served promises no address that is getting ready
	if ms, err := r.env.Orch.HostMoves(ctx); err != nil || strings.Contains(ms[host].Text, "getting the private address ready") {
		t.Fatalf("move line %q (%v): the host cannot be served, nothing is getting ready", ms[host].Text, err)
	}

	// connected: served, but the split entry waits for the probe
	r.binding(t, "active", r.conn)
	r.status(false, "")
	r.pass(t)
	mustFlags(t, r.want(t, host), false, false, true, false)
	r.status(true, "")
	if !r.pass(t) {
		t.Fatal("done before the connector applied the DNS")
	}
	mustFlags(t, r.want(t, host), false, false, true, true)
	r.status(true, r.gen(t))
	if r.pass(t) {
		t.Fatal("still waiting")
	}
	if live, _ := r.env.Orch.PrivateLiveForTest(ctx); !live[host] {
		t.Fatal("not live after the probe path")
	}

	// the connection goes away and comes back: closed, then the probe path again
	r.binding(t, "active", "")
	r.status(true, "")
	r.pass(t)
	closed(t, r.want(t, host), "not connected")
	r.binding(t, "active", r.conn)
	r.status(false, "")
	r.pass(t)
	mustFlags(t, r.want(t, host), false, false, true, false)
}

// A fresh private host never gets a public record, and what survives next to
// it (a CNAME, an adopted record) is reported and kept.
func TestCutoverFreshPrivateHostHasNoRecord(t *testing.T) {
	t.Parallel()
	r := newCutRig(t)
	ctx := context.Background()
	host := "shop.acme.dev"
	_, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: host, TileIngress: "tailscale"})
	must(t, err)
	if got := r.records(host); len(got) != 0 {
		t.Fatalf("a new private host got records %v", got)
	}
	r.env.DNS.Put("acme.dev", libdns.RR{Name: "shop", Type: "CNAME", Data: "elsewhere.example.net.", TTL: 300e9})
	r.status(true, "")
	r.pass(t)
	if !slices.ContainsFunc(r.env.DNS.Zone("acme.dev"), func(x libdns.RR) bool { return x.Name == "shop" && x.Type == "CNAME" }) {
		t.Fatal("the CNAME was deleted")
	}
	c, _ := r.row(t, host)
	if !strings.Contains(c.Report, "CNAME") {
		t.Errorf("report = %q", c.Report)
	}
}

// An adopted record is reported, never deleted.
func TestCutoverAdoptedRecordIsKept(t *testing.T) {
	t.Parallel()
	r := newCutRig(t)
	ctx := context.Background()
	host := "shop.acme.dev"
	d, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: host, TileIngress: "direct"})
	must(t, err)
	rows, err := r.env.Store.DNSRecords.List(ctx)
	must(t, err)
	if len(rows) != 1 {
		t.Fatalf("rows = %+v", rows)
	}
	rows[0].Adopted = true
	must(t, r.env.Store.DNSRecords.Update(ctx, rows[0]))
	_, err = r.env.Orch.SetDomainTileIngress(ctx, d.ID, "tailscale")
	must(t, err)
	r.status(true, "")
	r.pass(t)
	if got := r.records(host); len(got) != 1 {
		t.Fatalf("adopted record = %v, want kept", got)
	}
	if c, _ := r.row(t, host); !strings.Contains(c.Report, "198.51.100.1") {
		t.Errorf("report = %q", c.Report)
	}
}

// A confirmed tier default that flips an address enqueues its cutover with
// the change, and an unconfirmed one is refused.
func TestCutoverTierDefaultFlipEnqueues(t *testing.T) {
	t.Parallel()
	r := newCutRig(t)
	ctx := context.Background()
	host := "www.acme.dev"
	_, err := r.env.Orch.AttachDomain(ctx, r.prod.ID, service.DomainSpec{Host: host})
	must(t, err)
	_, err = r.env.Orch.SetTierIngress(ctx, r.org, "prod", "tailscale", "")
	var need *service.ConfirmNeeded
	if !errors.As(err, &need) || len(need.Flips) != 1 || need.Flips[0].Host != host {
		t.Fatalf("err = %v, want the flip refused", err)
	}
	if _, ok := r.row(t, host); ok {
		t.Fatal("a refused change enqueued a cutover")
	}
	_, err = r.env.Orch.SetTierIngress(ctx, r.org, "prod", "tailscale", need.Code)
	must(t, err)
	c, ok := r.row(t, host)
	if !ok || c.Direction != "to_private" || c.Step != "routes" {
		t.Fatalf("row = %+v %t", c, ok)
	}
	mustFlags(t, r.want(t, host), false, true, false, false)
}

// PlanTierDefaults answers what a save would ask to confirm and writes
// nothing: no flip is enqueued and the default stays.
func TestPlanTierDefaultsWritesNothing(t *testing.T) {
	t.Parallel()
	r := newCutRig(t)
	ctx := context.Background()
	host := "www.acme.dev"
	_, err := r.env.Orch.AttachDomain(ctx, r.prod.ID, service.DomainSpec{Host: host})
	must(t, err)
	err = r.env.Orch.PlanTierDefaults(ctx, nil, r.org, "prod", "tailscale", "")
	var need *service.ConfirmNeeded
	if !errors.As(err, &need) || len(need.Flips) != 1 || need.Flips[0].Host != host {
		t.Fatalf("plan = %v, want the flip", err)
	}
	if _, ok := r.row(t, host); ok {
		t.Error("a plan enqueued a cutover")
	}
	if tr, _ := r.env.Orch.TierBySlug(ctx, r.org, "prod"); tr.TileIngress != "" {
		t.Errorf("a plan stored %q", tr.TileIngress)
	}
	if err := r.env.Orch.PlanTierDefaults(ctx, nil, r.org, "prod", "", ""); err != nil {
		t.Errorf("plan of no change = %v", err)
	}
	if err := r.env.Orch.PlanPRIngress(ctx, r.org, ""); err != nil {
		t.Errorf("pr plan of no change = %v", err)
	}
}

// A tier rename that brings an env under a private default, and an env
// rename into such a tier, enqueue the flipped hosts in the same transaction.
func TestCutoverRenamesEnqueue(t *testing.T) {
	t.Parallel()
	r := newCutRig(t)
	ctx := context.Background()
	if _, err := r.env.Orch.CreateTier(ctx, r.org, "live"); err != nil {
		t.Fatal(err)
	}
	_, err := r.env.Orch.SetTierIngress(ctx, r.org, "live", "tailscale", "")
	must(t, err)
	en, err := r.env.Orch.CreateEnv(ctx, r.dev.Stack, "stage", service.EnvSpec{Type: "static", FromKind: "branch", FromBranch: "main"})
	must(t, err)
	tl, err := r.env.Orch.CreateTile(ctx, service.Tile{StackID: r.dev.Stack, EnvironmentID: en.ID, Name: "web", Kind: "image", ImageRef: "nginx:1", ContainerPort: 80})
	must(t, err)
	host := "stage.acme.dev"
	_, err = r.env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: host})
	must(t, err)

	// the tier takes the env's slug: the env joins it
	var cn *service.ConfirmNeeded
	if _, _, err := r.env.Orch.RenameTierMove(ctx, nil, r.org, "live", "stage", ""); !errors.As(err, &cn) {
		t.Fatalf("tier rename err = %v, want the flip refused", err)
	}
	if _, ok := r.row(t, host); ok {
		t.Fatal("a refused rename enqueued a cutover")
	}
	if _, _, err := r.env.Orch.RenameTierMove(ctx, nil, r.org, "live", "stage", cn.Code); err != nil {
		t.Fatal(err)
	}
	if c, ok := r.row(t, host); !ok || c.Direction != "to_private" {
		t.Fatalf("row = %+v %t", c, ok)
	}

	// an env renamed into a private tier does the same
	if _, err := r.env.Orch.CreateTier(ctx, r.org, "gold"); err != nil {
		t.Fatal(err)
	}
	_, err = r.env.Orch.SetTierIngress(ctx, r.org, "gold", "tailscale", "")
	must(t, err)
	en2, err := r.env.Orch.CreateEnv(ctx, r.dev.Stack, "qa", service.EnvSpec{Type: "static", FromKind: "branch", FromBranch: "main"})
	must(t, err)
	tl2, err := r.env.Orch.CreateTile(ctx, service.Tile{StackID: r.dev.Stack, EnvironmentID: en2.ID, Name: "web", Kind: "image", ImageRef: "nginx:1", ContainerPort: 80})
	must(t, err)
	host2 := "qa.acme.dev"
	_, err = r.env.Orch.AttachDomain(ctx, tl2.ID, service.DomainSpec{Host: host2})
	must(t, err)
	if _, _, _, err := r.env.Orch.RenameEnvMove(ctx, nil, en2.ID, "gold", ""); !errors.As(err, &cn) {
		t.Fatalf("env rename err = %v, want the flip refused", err)
	}
	if _, ok := r.row(t, host2); ok {
		t.Fatal("a refused rename enqueued a cutover")
	}
	if _, _, _, err := r.env.Orch.RenameEnvMove(ctx, nil, en2.ID, "gold", cn.Code); err != nil {
		t.Fatal(err)
	}
	if c, ok := r.row(t, host2); !ok || c.Direction != "to_private" {
		t.Fatalf("row = %+v %t", c, ok)
	}
}

// The restart rebases the proxy wait: a step in flight resumes from the table.
func TestCutoverResumesAfterRestart(t *testing.T) {
	t.Parallel()
	r := newCutRig(t)
	ctx := context.Background()
	host := "shop.acme.dev"
	d, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: host, TileIngress: "direct"})
	must(t, err)
	_, err = r.env.Orch.SetDomainTileIngress(ctx, d.ID, "tailscale")
	must(t, err)
	r.gate(true)
	r.pass(t)
	r.env.Orch.RestartCutoverForTest()
	r.gate(false)
	r.status(true, "")
	r.pass(t)
	if c, ok := r.row(t, host); !ok || c.Step != "split" {
		t.Fatalf("row = %+v %t, want split after the restart", c, ok)
	}
}

// Hosts that all pass their probe in one pass all publish in that pass:
// publishing one must not make the next one's probe look stale.
func TestCutoverMassFlipPublishesInOnePass(t *testing.T) {
	t.Parallel()
	r := newCutRig(t)
	ctx := context.Background()
	hosts := []string{"a.acme.dev", "b.acme.dev", "c.acme.dev"}
	for _, h := range hosts {
		d, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: h, TileIngress: "direct"})
		must(t, err)
		_, err = r.env.Orch.SetDomainTileIngress(ctx, d.ID, "tailscale")
		must(t, err)
	}
	r.status(false, "")
	r.pass(t) // acked, records gone, all at split unpublished
	r.status(true, "")
	r.pass(t)
	for _, h := range hosts {
		if c, ok := r.row(t, h); !ok || c.Generation != "published" {
			t.Fatalf("%s row = %+v %t, want published in the first pass", h, c, ok)
		}
	}
}

// A to_public row that replaces a published to_private one keeps "published":
// the split entry may still be out, so public has to be ready first.
func TestCutoverFlipBackKeepsPublished(t *testing.T) {
	t.Parallel()
	r := newCutRig(t)
	ctx := context.Background()
	host := "www.acme.dev"
	_, err := r.env.Orch.AttachDomain(ctx, r.prod.ID, service.DomainSpec{Host: host})
	must(t, err)
	_, err = r.env.Orch.SetTierIngress(ctx, r.org, "prod", "tailscale", flipCode(&r, "prod", "tailscale"))
	must(t, err)
	r.status(false, "")
	r.pass(t)
	r.status(true, "")
	r.pass(t)
	if c, _ := r.row(t, host); c.Step != "split" || c.Generation != "published" {
		t.Fatalf("row = %+v, want split published", c)
	}
	_, err = r.env.Orch.SetTierIngress(ctx, r.org, "prod", "direct", flipCode(&r, "prod", "direct"))
	must(t, err)
	if c, ok := r.row(t, host); !ok || c.Direction != "to_public" || c.Generation != "published" {
		t.Fatalf("row = %+v %t, want to_public carrying published", c, ok)
	}
}

// A published host that gets parked as blocked loses its probe but keeps the
// mark that its split entry may be out: serving it again publishes only after
// a new probe, and turning back holds the split until the connector drops it.
func TestCutoverParkingKeepsMaybePublished(t *testing.T) {
	t.Parallel()
	r := newCutRig(t)
	ctx := context.Background()
	host := "shop.acme.dev"
	d, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: host, TileIngress: "direct"})
	must(t, err)
	_, err = r.env.Orch.SetDomainTileIngress(ctx, d.ID, "tailscale")
	must(t, err)
	r.status(false, "")
	r.pass(t)
	r.status(true, "")
	r.pass(t)
	if c, _ := r.row(t, host); c.Generation != "published" {
		t.Fatalf("row = %+v, want published", c)
	}
	r.binding(t, "active", "")
	r.pass(t)
	if c, _ := r.row(t, host); c.Generation != "parked" {
		t.Fatalf("row = %+v, want parked with the mark kept", c)
	}
	// serving again: a stale probe does not republish
	r.binding(t, "active", r.conn)
	r.env.Orch.SetTSProbeForTest(r.install, []string{host}, "old-generation", time.Now())
	r.pass(t)
	if c, _ := r.row(t, host); c.Generation == "published" {
		t.Fatalf("row = %+v, republished on a stale probe", c)
	}
	// turned back while parked: public first, the split held
	r.binding(t, "active", "")
	r.pass(t)
	_, err = r.env.Orch.SetDomainTileIngress(ctx, d.ID, "direct", rowCode(r, d.ID, "direct"))
	must(t, err)
	r.binding(t, "active", r.conn)
	r.status(true, "stale")
	r.gate(true)
	r.pass(t)
	if c, ok := r.row(t, host); !ok || c.Direction != "to_public" || c.Generation != "published" {
		t.Fatalf("row = %+v %t, want to_public carrying the mark", c, ok)
	}
	mustFlags(t, r.want(t, host), true, true, true, true)
}

// Hosts going back to public all leave the split step in one pass: one host
// advancing must not make the next host's wait for the connector look stale.
func TestCutoverMassBackToPublicLeavesSplitInOnePass(t *testing.T) {
	t.Parallel()
	r := newCutRig(t)
	ctx := context.Background()
	hosts := []string{"a.acme.dev", "b.acme.dev", "c.acme.dev"}
	var ids []string
	for _, h := range hosts {
		d, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: h, TileIngress: "direct"})
		must(t, err)
		_, err = r.env.Orch.SetDomainTileIngress(ctx, d.ID, "tailscale")
		must(t, err)
		ids = append(ids, d.ID)
	}
	r.settle(t)
	for _, id := range ids {
		_, err := r.env.Orch.SetDomainTileIngress(ctx, id, "direct", rowCode(r, id, "direct"))
		must(t, err)
	}
	for range 4 { // the connector applies nothing: every host waits at split
		r.status(true, "stale")
		r.pass(t)
	}
	for _, h := range hosts {
		if c, ok := r.row(t, h); !ok || c.Step != "split" {
			t.Fatalf("%s row = %+v %t, want waiting at split", h, c, ok)
		}
	}
	r.status(true, r.gen(t)) // the connector applied the generation of the pass
	r.pass(t)
	for _, h := range hosts {
		if c, ok := r.row(t, h); ok && c.Step == "split" {
			t.Fatalf("%s is still at split: %+v", h, c)
		}
	}
}

// flipCode is the code a refused SetTierIngress of slug to name asks for.
func flipCode(r *cutRig, slug, name string) string {
	_, err := r.env.Orch.SetTierIngress(context.Background(), r.org, slug, name, "")
	var cn *service.ConfirmNeeded
	if errors.As(err, &cn) {
		return cn.Code
	}
	return ""
}

// rowCode is the code a refused SetDomainTileIngress of row id to name asks
// for ("" when none is asked).
func rowCode(r cutRig, id, name string) string {
	_, err := r.env.Orch.SetDomainTileIngress(context.Background(), id, name)
	var cn *service.ConfirmNeeded
	if errors.As(err, &cn) {
		return cn.Code
	}
	return ""
}

func TestCutoverPublicWarningSurvivesPrivateSuccess(t *testing.T) {
	for _, rr := range []libdns.RR{
		{Name: "shop", Type: "A", Data: "192.0.2.77"},
		{Name: "shop", Type: "AAAA", Data: "2001:db8::42"},
		{Name: "shop", Type: "CNAME", Data: "parking.example."},
		{Name: "*", Type: "A", Data: "192.0.2.9"},
		{Name: "shop", Type: "URL", Data: "http://parking.example/"},
		{Name: "shop", Type: "URL301", Data: "https://redirect.example/"},
		{Name: "shop", Type: "FRAME", Data: "https://frame.example/"},
	} {
		t.Run(rr.Type+"-"+rr.Name, func(t *testing.T) {
			t.Parallel()
			r := newCutRig(t)
			ctx := t.Context()
			const host = "shop.acme.dev"
			d, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: host, TileIngress: "direct"})
			must(t, err)
			if len(r.records(host)) != 1 {
				t.Fatal("missing managed public record")
			}
			txt := libdns.RR{Name: "shop", Type: "TXT", Data: "unrelated"}
			r.env.DNS.Put("acme.dev", rr, txt)
			_, err = r.env.Orch.SetDomainTileIngress(ctx, d.ID, "tailscale")
			must(t, err)
			r.settle(t)
			mustFlags(t, r.want(t, host), false, false, true, true)
			zone := r.env.DNS.Zone("acme.dev")
			if !slices.Contains(zone, rr) || !slices.Contains(zone, txt) {
				t.Fatalf("lost foreign records: %v", zone)
			}
			for _, record := range zone {
				if record.Name == "shop" && record.Type == "A" && record != rr {
					t.Errorf("owned address remains: %v", record)
				}
			}
			ps, err := r.env.Orch.Problems(ctx)
			must(t, err)
			if !slices.ContainsFunc(ps, func(p service.Problem) bool {
				return p.Key == "cutover."+host && strings.Contains(p.Message, rr.Data) && !strings.Contains(p.Message, txt.Data)
			}) {
				t.Errorf("missing warning for %v after private DNS succeeded: %+v", rr, ps)
			}
		})
	}
}

func TestCutoverDNSFailureAcrossRestart(t *testing.T) {
	t.Parallel()
	r := newCutRig(t)
	ctx := t.Context()
	const host = "shop.acme.dev"
	d, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: host, TileIngress: "direct"})
	must(t, err)
	_, err = r.env.Orch.SetDomainTileIngress(ctx, d.ID, "tailscale")
	must(t, err)
	r.env.DNS.Fail(errors.New("public DNS unavailable"))
	r.status(true, "")
	for range 2 {
		r.pass(t)
		if p := r.want(t, host); p.PublicRoute || p.SplitDNS || len(r.records(host)) != 1 {
			t.Fatalf("advanced while public DNS unavailable: %+v", p)
		}
		r.env.Orch.RestartCutoverForTest()
	}
	r.env.DNS.Fail(nil)
	r.env.Orch.CutoverPauseOverForTest()
	r.settle(t)
	mustFlags(t, r.want(t, host), false, false, true, true)
	if len(r.records(host)) != 0 {
		t.Fatal("owned public record survived recovery")
	}
}

// On the way back to public, a local row alone cannot prove that the
// address is still available before the connector withdraws split DNS.
func TestCutoverPublicReturnChecksLiveAddress(t *testing.T) {
	for _, tc := range []string{"missing", "wrong address", "read failure", "IPv6", "A", "AAAA", "CNAME", "URL", "URL301", "FRAME"} {
		t.Run(tc, func(t *testing.T) {
			t.Parallel()
			r := newCutRig(t)
			ctx := t.Context()
			const host = "shop.acme.dev"
			if tc == "IPv6" {
				must(t, r.env.Orch.SetSettings(ctx, map[string]string{"ipv6": "true"}))
				setIP(t, r.env, "2001:db8::1")
			}
			d, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: host, TileIngress: "tailscale"})
			must(t, err)
			r.settle(t)
			_, err = r.env.Orch.SetDomainTileIngress(ctx, d.ID, "direct", rowCode(r, d.ID, "direct"))
			must(t, err)
			must(t, r.env.Orch.ReconcileDNSForTest(ctx))
			r.env.Orch.WaitDNS()
			if len(r.records(host)) != 1 {
				t.Fatal("expected one public record before provider drift")
			}
			original := r.env.DNS.Zone("acme.dev")
			extra := map[string]string{"A": "192.0.2.99", "AAAA": "2001:db8::9", "CNAME": "other.example.com.", "URL": "https://example.com/", "URL301": "https://example.com/", "FRAME": "https://example.com/"}
			if value, ok := extra[tc]; ok {
				r.env.DNS.Put("acme.dev", libdns.RR{Name: "shop", Type: tc, Data: value})
			} else if tc == "read failure" {
				r.env.DNS.FailReads(errors.New("provider unavailable"))
			} else {
				r.env.DNS.Records["acme.dev"] = slices.DeleteFunc(slices.Clone(original), func(rr libdns.RR) bool { return rr.Name == "shop" && (rr.Type == "A" || rr.Type == "AAAA") })
				if tc == "wrong address" {
					r.env.DNS.Put("acme.dev", a("shop", "192.0.2.99"))
				}
			}
			r.status(true, "stale")
			for range 2 {
				if !r.pass(t) {
					t.Fatal("finished without verifying public DNS")
				}
				mustFlags(t, r.want(t, host), true, true, true, true)
				if c, ok := r.row(t, host); !ok || c.Step != "routes" || c.Error == "" {
					t.Fatalf("expected a reason to wait for DNS: %+v", c)
				}
				moves, err := r.env.Orch.HostMoves(ctx)
				must(t, err)
				action := "Restore"
				if tc == "read failure" {
					action = "retries"
				} else if tc == "wrong address" || extra[tc] != "" {
					action = "Review"
				}
				if text := moves[host].Text; !strings.Contains(text, "DNS provider") || !strings.Contains(text, "Private access stays active") || !strings.Contains(text, action) {
					t.Errorf("missing DNS recovery explanation: %q", text)
				}
				if !r.inventoryDNS(t, host) {
					t.Fatal("withdrew split DNS before confirming public DNS")
				}
				r.env.Orch.RestartCutoverForTest()
			}
			r.env.DNS.FailReads(nil)
			if tc == "IPv6" {
				for i, rr := range original {
					if rr.Name == "shop" && rr.Type == "AAAA" {
						original[i].Data = "2001:0db8:0:0:0:0:0:1"
					}
				}
			}
			r.env.DNS.Records["acme.dev"] = original
			r.pass(t)
			mustFlags(t, r.want(t, host), true, true, true, false)
			r.settle(t)
			mustFlags(t, r.want(t, host), true, true, false, false)
		})
	}
}

func TestCutoverReportsAllPublicAnswersWithoutURLSecrets(t *testing.T) {
	t.Parallel()
	r := newCutRig(t)
	ctx := t.Context()
	const host = "shop.acme.dev"
	d, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: host, TileIngress: "direct"})
	must(t, err)
	records := []libdns.RR{
		{Name: "*", Type: "URL301", Data: "https://private-user:private-pass@redirect.example/private-path?private-query#private-fragment"},
		{Name: "shop", Type: "FRAME", Data: "private-invalid-url"},
		{Name: "elsewhere", Type: "URL", Data: "https://unrelated.example/"},
	}
	want := []string{"URL301 * https://redirect.example/…", "FRAME shop (forwarding target hidden)"}
	for i := 1; i <= 24; i++ {
		ip := fmt.Sprintf("192.0.2.%d", i)
		records = append(records, libdns.RR{Name: "shop", Type: "A", Data: ip})
		want = append(want, "A shop "+ip)
	}
	r.env.DNS.Put("acme.dev", records...)
	_, err = r.env.Orch.SetDomainTileIngress(ctx, d.ID, "tailscale")
	must(t, err)
	r.status(true, "")
	r.pass(t)
	row, ok := r.row(t, host)
	if !ok || !strings.Contains(row.Report, "redirect.example") || strings.Contains(row.Report, "private-") || strings.Contains(row.Report, "unrelated.example") {
		t.Fatalf("unexpected saved report %q", row.Report)
	}
	r.env.Orch.RestartCutoverForTest()
	r.settle(t)
	mustFlags(t, r.want(t, host), false, false, true, true)
	ps, err := r.env.Orch.Problems(ctx)
	must(t, err)
	for _, p := range ps {
		if p.Key != "cutover."+host {
			continue
		}
		if strings.Contains(p.Message, "private-") || strings.Contains(p.Message, "unrelated.example") {
			t.Fatalf("unexpected details in warning %q", p.Message)
		}
		for _, answer := range want {
			if !strings.Contains(p.Message, answer) {
				t.Errorf("missing %q in %q", answer, p.Message)
			}
		}
		return
	}
	t.Fatal("no warning after private DNS succeeded")
}
