package service_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
)

// One admin makes the dev tier's default direct while another clears the
// tailscale pick of the address in it. Alone, each change is harmless (the
// pick keeps it private; the default keeps it private); together they open
// it. The ingress lock lets one land and makes the other see the address, so
// exactly one succeeds and the other is asked.
func TestTwoAdminsCannotTogetherOpenAnAddress(t *testing.T) {
	ctx := context.Background()
	r, host := filesRig(t)
	must(t, r.env.Store.Domains.Delete(ctx, host+"b"))
	d, err := r.env.Store.Domains.Get(ctx, host+"a")
	must(t, err)
	d.TileIngress, d.ContainerPort = "tailscale", 80
	must(t, r.env.Store.Domains.Update(ctx, d))
	// each guard waits a moment for the other admin to pass its own, which
	// only happens when nothing orders the two changes
	var mu sync.Mutex
	passed := 0
	r.env.Orch.AfterGuardForTest(func() {
		mu.Lock()
		passed++
		mu.Unlock()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			n := passed
			mu.Unlock()
			if n >= 2 {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
	errsOf := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errsOf[0] = r.env.Orch.SetTierIngress(ctx, r.org, "dev", "direct", "")
	}()
	go func() {
		defer wg.Done()
		_, errsOf[1] = r.env.Orch.SetDomainTileIngress(ctx, host+"a", "")
	}()
	wg.Wait()
	ok, asked := 0, 0
	for _, err := range errsOf {
		var cn *service.ConfirmNeeded
		switch {
		case err == nil:
			ok++
		case errors.As(err, &cn) && strings.Contains(strings.Join(cn.Lines(), "\n"), host):
			asked++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != 1 || asked != 1 {
		t.Fatalf("landed %d, asked %d; want one of each", ok, asked)
	}
	p, err := r.env.Orch.IngressPlanForTest(ctx)
	must(t, err)
	if !p.Hosts[host].Private {
		t.Error("the address opened without anyone being asked")
	}
}

// Renaming a domain resource moves the auto hosts under it to the new name:
// out of a private managed domain they open, so the rename names them and needs the
// code; a stale code and no code change nothing.
func TestRenameDomainResourceNamesTheHostsItOpens(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	z := newZoneRig(t)
	st, err := z.env.Store.Stacks.Get(ctx, z.tile.Stack)
	must(t, err)
	res, err := z.env.Orch.CreateDomainResource(ctx, "org", st.OrgID, "sub.acme.dev", false, "")
	must(t, err)
	auto, err := z.env.Orch.AttachDomain(ctx, z.tile.ID, service.DomainSpec{Auto: true})
	must(t, err)
	if !z.private(t, auto.Host) {
		t.Fatalf("setup: %s is not private", auto.Host)
	}
	_, err = z.env.Orch.RenameDomainResource(ctx, res.ID, "sub.elsewhere.org")
	var cn *service.ConfirmNeeded
	if !errors.As(err, &cn) || !strings.Contains(strings.Join(cn.Lines(), "\n"), "sub.elsewhere.org") {
		t.Fatalf("rename = %v, want ConfirmNeeded naming the new host", err)
	}
	if _, err := z.env.Orch.RenameDomainResource(ctx, res.ID, "sub.elsewhere.org", "deadbeef"); !errors.As(err, &cn) {
		t.Fatalf("rename with a wrong code = %v, want ConfirmNeeded", err)
	}
	if got, err := z.env.Store.Domains.Get(ctx, auto.ID); err != nil || got.Host != auto.Host {
		t.Fatalf("row %+v %v, want it untouched", got, err)
	}
	if _, err := z.env.Orch.RenameDomainResource(ctx, res.ID, "sub.elsewhere.org", cn.Code); err != nil {
		t.Fatal(err)
	}
	if got, err := z.env.Store.Domains.Get(ctx, auto.ID); err != nil || !strings.HasSuffix(got.Host, "sub.elsewhere.org") {
		t.Fatalf("row %+v %v, want it on elsewhere.org", got, err)
	}
}

// A server file that renames an instance domain names the addresses the
// rename opens in its plan, and its approval asks for the confirm.
func TestServerFileDomainRenameNamesTheAddressesItOpens(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	z := newZoneRig(t)
	_, err := z.env.Orch.CreateDomainResource(ctx, "instance", "", "sub.acme.dev", false, "")
	must(t, err)
	auto, err := z.env.Orch.AttachDomain(ctx, z.tile.ID, service.DomainSpec{Auto: true})
	must(t, err)
	if !strings.HasSuffix(auto.Host, "sub.acme.dev") || !z.private(t, auto.Host) {
		t.Fatalf("setup: auto host %s, want a private one under sub.acme.dev", auto.Host)
	}
	out, err := z.env.Orch.ExportServerConfig(ctx)
	must(t, err)
	file := strings.Replace(string(out), "  - host: sub.acme.dev\n", "  - host: sub.elsewhere.org\n    from: sub.acme.dev\n", 1)
	if file == string(out) {
		t.Fatalf("the export has no sub.acme.dev entry:\n%s", out)
	}
	in := []byte(file)
	pv, err := z.env.Orch.PreviewServerConfig(ctx, in)
	must(t, err)
	var impact string
	for _, c := range pv.Changes {
		impact += c.Impact
	}
	if len(pv.Blockers) > 0 || !strings.Contains(impact, "elsewhere.org") || !strings.Contains(impact, "public") {
		t.Fatalf("blockers %v, impact %q: want the opened address named", pv.Blockers, impact)
	}
	pl, err := z.env.Orch.PlanServerFile(ctx, in)
	must(t, err)
	if _, err := z.env.Orch.ApproveServerPlan(ctx, pl.ID, service.ApproveOpts{}); !isConflict(err) {
		t.Fatalf("approve without the confirm = %v, want Conflict", err)
	}
}
