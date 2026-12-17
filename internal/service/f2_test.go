package service_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/worker"
)

// The filter lets the connector's own container reach the private listener,
// read from its address on the install's network; before it runs, nobody.
func TestPrivateListenerSourceIsTheConnectorContainer(t *testing.T) {
	t.Parallel()
	r := newPrivRig(t)
	r.attached(privAddr)
	ctx := context.Background()
	if ls := r.env.Orch.PrivateListenersForTest(ctx, r.node); len(ls) != 1 || ls[0].Source.IsValid() {
		t.Fatalf("source before the connector runs: %+v", ls)
	}
	r.env.Docker.Containers = append(r.env.Docker.Containers, docker.Container{ID: "c1", Name: "stackr-xconn-" + r.install, State: "running",
		Labels: map[string]string{installspec.LabelRole: worker.ConnectorRole, worker.LabelConnector: r.install},
		Nets:   map[string]string{r.net: "10.213.8.3"}})
	if ls := r.env.Orch.PrivateListenersForTest(ctx, r.node); len(ls) != 1 || ls[0].Source.String() != "10.213.8.3" {
		t.Fatalf("source = %+v, want the connector container's address", ls)
	}
}

// A host wanted private that cannot be served raises a problem with the
// reason and the build keeps it closed; the problem clears once it can be served.
func TestBlockedPrivateHostRaisesAProblem(t *testing.T) {
	t.Parallel()
	r := newPrivRig(t)
	ctx := context.Background()
	r.attached(privAddr)
	list := func() int {
		rows, err := r.env.Store.Settings.ListPrefix(ctx, "problem.ingress.blocked.")
		must(t, err)
		return len(rows)
	}
	r.binding(t, "active", "") // no connection: tailscale cannot serve
	r.config(t)
	rows, err := r.env.Store.Settings.ListPrefix(ctx, "problem.ingress.blocked.shop.acme.dev")
	must(t, err)
	if len(rows) != 1 {
		t.Fatalf("blocked problems = %d, want one for shop.acme.dev", len(rows))
	}
	for _, v := range rows {
		if !strings.Contains(v, "shop.acme.dev") || !strings.Contains(v, "closed") {
			t.Errorf("problem text %q", v)
		}
	}
	r.binding(t, "active", r.conn)
	r.config(t)
	if n := list(); n != 0 {
		t.Errorf("problem kept after the host can be served: %d", n)
	}
}

// The split entry waits for the connector's own probe of the host: fresh,
// passed for this host, and run against this step's plan.
func TestCutoverSplitWaitsForTheHostProbe(t *testing.T) {
	t.Parallel()
	r := newCutRig(t)
	ctx := context.Background()
	host := "shop.acme.dev"
	d, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: host, TileIngress: "direct"})
	must(t, err)
	must(t, r.env.Orch.ReconcileDNSForTest(ctx))
	r.settle(t)
	_, err = r.env.Orch.SetDomainTileIngress(ctx, d.ID, "tailscale")
	must(t, err)
	r.gate(false)
	r.status(false, "")
	r.pass(t)
	if c, _ := r.row(t, host); c.Step != "split" || c.Generation != "" {
		t.Fatalf("row = %+v, want split unpublished", c)
	}
	r.status(true, "") // the listener answers
	now := time.Now()
	for name, probe := range map[string]struct {
		hosts []string
		gen   string
		at    time.Time
	}{
		"no host passed":  {nil, r.gen(t), now},
		"another host":    {[]string{"other.acme.dev"}, r.gen(t), now},
		"another plan":    {[]string{host}, "other", now},
		"an old result":   {[]string{host}, r.gen(t), now.Add(-3 * time.Minute)},
		"an unknown time": {[]string{host}, r.gen(t), time.Time{}},
	} {
		r.env.Orch.SetTSProbeForTest(r.install, probe.hosts, probe.gen, probe.at)
		r.pass(t)
		if c, _ := r.row(t, host); c.Generation != "" {
			t.Fatalf("%s: the split entry was published: %+v", name, c)
		}
	}
	r.env.Orch.SetTSProbeForTest(r.install, []string{host}, r.gen(t), time.Now())
	r.pass(t)
	if c, _ := r.row(t, host); c.Generation != "published" {
		t.Fatalf("row = %+v, want published after a fresh probe", c)
	}
}

// A move turned back while its split entry may be out keeps that entry in the
// plan until the connector confirmed it gone, and the public records must be
// the intended ones before it goes.
func TestCutoverReversalKeepsPossiblyPublishedSplit(t *testing.T) {
	t.Parallel()
	r := newCutRig(t)
	ctx := context.Background()
	host := "shop.acme.dev"
	d, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: host, TileIngress: "direct"})
	must(t, err)
	must(t, r.env.Orch.ReconcileDNSForTest(ctx))
	r.settle(t)
	_, err = r.env.Orch.SetDomainTileIngress(ctx, d.ID, "tailscale")
	must(t, err)
	r.gate(false)
	r.status(false, "")
	r.pass(t)
	r.status(true, "stale")
	r.pass(t) // published, not applied by the connector: not live
	if c, _ := r.row(t, host); c.Generation != "published" {
		t.Fatalf("row = %+v, want published", c)
	}
	if live, _ := r.env.Orch.PrivateLiveForTest(ctx); live[host] {
		t.Fatal("live before the connector applied the entry")
	}
	_, err = r.env.Orch.SetDomainTileIngress(ctx, d.ID, "direct", rowCode(r, d.ID, "direct"))
	must(t, err)
	mustFlags(t, r.want(t, host), true, true, true, true) // the entry stays until public is ready

	// public records are not ready while the provider refuses the write: the
	// entry stays and the step does not move on
	setIP(t, r.env, "203.0.113.9")
	r.env.DNS.Fail(errors.New("provider down"))
	r.pass(t)
	if c, _ := r.row(t, host); c.Direction != "to_public" || c.Step != "routes" {
		t.Fatalf("row = %+v, want to_public held at routes", c)
	}
	mustFlags(t, r.want(t, host), true, true, true, true)
	r.env.DNS.Fail(nil)
	r.pass(t)
	if c, _ := r.row(t, host); c.Step != "split" {
		t.Fatalf("row = %+v, want split once the records are written", c)
	}
	if got := r.records(host); len(got) != 1 || got[0] != "203.0.113.9" {
		t.Fatalf("records = %v", got)
	}
}

// With no explicit pick on the host, rows whose tiers disagree resolve
// private whichever row sorts first.
func TestPlanNeverPublicWhenAnyRowIsPrivate(t *testing.T) {
	t.Parallel()
	for _, privateTier := range []string{"dev", "prod"} {
		r := newTSRig(t)
		r.env.Domain(t, r.dev.ID, "shared.acme.dev")
		r.twin(t, r.prod.ID, "shared.acme.dev")
		r.tierDefault(t, privateTier, "tailscale")
		h := r.want(t, "shared.acme.dev")
		if !h.Private || h.Want != "tailscale" {
			t.Errorf("tailscale on %s: %+v, want private", privateTier, h)
		}
	}
}

// Clearing a host's own pick leaves its rows on their tiers' defaults: an
// edit that leaves them disagreeing is refused, not committed.
func TestClearingTheHostPickIsCheckedAfterTheEdit(t *testing.T) {
	t.Parallel()
	r := newTSRig(t)
	ctx := context.Background()
	d, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: "shared.acme.dev", TileIngress: "direct"})
	must(t, err)
	id := r.twin(t, r.prod.ID, "shared.acme.dev")
	row, err := r.env.Store.Domains.Get(ctx, id)
	must(t, err)
	row.TileIngress = "direct"
	must(t, r.env.Store.Domains.Update(ctx, row))
	r.tierDefault(t, "prod", "tailscale")
	if _, err := r.env.Orch.SetDomainTileIngress(ctx, d.ID, ""); err == nil {
		t.Fatal("the pick was cleared with the tiers disagreeing")
	} else if _, ok := errs.IsConflict(err); !ok {
		t.Fatalf("err = %v, want a conflict", err)
	}
	got, err := r.env.Store.Domains.Get(ctx, d.ID)
	must(t, err)
	if got.TileIngress != "direct" {
		t.Errorf("the refused edit changed the row: %q", got.TileIngress)
	}
	// the tiers agree: clearing is fine
	r.tierDefault(t, "prod", "")
	if _, err := r.env.Orch.SetDomainTileIngress(ctx, d.ID, ""); err != nil {
		t.Fatalf("clearing with the tiers alike: %v", err)
	}
}

// The wait on a failed probe pushes the proxy config again on every look: the
// probe may have hit a config that was stale, and nothing else would build it.
func TestCutoverToPrivatePushesAgainWhileTheProbeFails(t *testing.T) {
	t.Parallel()
	r := newCutRig(t)
	ctx := context.Background()
	host := "shop.acme.dev"
	d, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: host, TileIngress: "direct"})
	must(t, err)
	must(t, r.env.Orch.ReconcileDNSForTest(ctx))
	r.settle(t)
	_, err = r.env.Orch.SetDomainTileIngress(ctx, d.ID, "tailscale")
	must(t, err)
	r.gate(false)
	r.status(true, "")
	r.pass(t)
	r.env.Orch.SetTSProbeFailedForTest(r.install, host, r.gen(t), "the site answers 503")
	r.pass(t) // the wait is known
	for range 2 {
		before := r.env.Orch.SyncRunsForTest()
		r.pass(t)
		if r.env.Orch.SyncRunsForTest() == before {
			t.Fatal("a look at a failed probe pushed no proxy config")
		}
		if c, _ := r.row(t, host); !strings.Contains(c.Error, "Waiting because the site answers 503.") {
			t.Fatalf("row = %+v", c)
		}
	}
}

// An app that answers 502 (or a held address, or one with no running replica) does not publish its split entry.
// The row says what came back, the public side stays closed meanwhile, and the switch ends once the app answers.
func TestCutoverToPrivateWaitsForAnAppThatIsDown(t *testing.T) {
	t.Parallel()
	r := newCutRig(t)
	ctx := context.Background()
	host := "shop.acme.dev"
	d, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: host, TileIngress: "direct"})
	must(t, err)
	must(t, r.env.Orch.ReconcileDNSForTest(ctx))
	r.settle(t)
	_, err = r.env.Orch.SetDomainTileIngress(ctx, d.ID, "tailscale")
	must(t, err)
	r.gate(false)
	r.status(true, "")
	r.pass(t)
	r.env.Orch.SetTSProbeFailedForTest(r.install, host, r.gen(t), "the site answers 502")
	for range 2 {
		r.pass(t)
		c, _ := r.row(t, host)
		if c.Generation != "" || !strings.Contains(c.Error, "Waiting because the site answers 502.") {
			t.Fatalf("row = %+v, want unpublished with the reason", c)
		}
		if got := r.records(host); len(got) != 0 {
			t.Fatalf("public records are back while the app is down: %v", got)
		}
		mustFlags(t, r.want(t, host), false, false, true, false) // public closed, no split entry
	}
	r.env.Orch.SetTSProbeForTest(r.install, []string{host}, r.gen(t), time.Now()) // the app is back
	r.pass(t)
	if c, _ := r.row(t, host); c.Generation != "published" {
		t.Fatalf("row = %+v, want published once the app answers", c)
	}
	r.status(true, r.gen(t))
	if r.pass(t) {
		t.Fatal("still waiting after the connector applied the DNS")
	}
}

// A probe that keeps failing pushes again at growing gaps, not on every look.
func TestCutoverRetryPushBacksOff(t *testing.T) {
	t.Parallel()
	r := newCutRig(t)
	ctx := context.Background()
	host := "shop.acme.dev"
	d, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: host, TileIngress: "direct"})
	must(t, err)
	must(t, r.env.Orch.ReconcileDNSForTest(ctx))
	r.settle(t)
	_, err = r.env.Orch.SetDomainTileIngress(ctx, d.ID, "tailscale")
	must(t, err)
	r.gate(false)
	r.status(true, "")
	r.pass(t)
	r.env.Orch.SetTSProbeFailedForTest(r.install, host, r.gen(t), "the site answers 503")
	r.pass(t) // the wait is known
	look := func(ago time.Duration) bool {
		before := r.env.Orch.SyncRunsForTest()
		r.env.Orch.SetCutoverPushedForTest(host+"/private", ago)
		_, err := r.env.Orch.CutoverPassForTest(ctx)
		must(t, err)
		return r.env.Orch.SyncRunsForTest() != before
	}
	// the known wait made the first retry: the next waits 60 s, then 120 s, then 240 s
	for i, gap := range []time.Duration{60, 120, 240} {
		if look(gap*time.Second - time.Second) {
			t.Fatalf("retry %d pushed %d s after the last push", i+1, gap-1)
		}
		if !look(gap*time.Second + time.Second) {
			t.Fatalf("retry %d did not push %d s after the last push", i+1, gap+1)
		}
	}
}
