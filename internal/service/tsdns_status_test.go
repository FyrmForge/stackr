package service

import (
	"testing"
	"time"
)

func TestForeignSplitBlocksOnlyAffectedHostAndAggregateSync(t *testing.T) {
	w := newTSWorld(t)
	w.connect(t)
	plan, err := w.orch.ingressPlan(t.Context())
	must(t, err)
	if plan.Generation == "" {
		t.Fatal("missing generation")
	}
	w.orch.ts.set(w.in.ID, tsRun{Phase: "joined", ListenerOK: true, At: time.Now(), DNSGen: plan.Generation, DNSForeign: map[string]bool{"wiki.example.com": true}})
	v, err := w.orch.TailscaleStatus(t.Context(), adminP())
	must(t, err)
	ok, why := w.orch.cutoverSplitApplied(t.Context(), plan.Generation, "wiki.example.com", true)
	if ok {
		t.Fatal("foreign name should be blocked")
	}
	if ready, reason := w.orch.cutoverSplitApplied(t.Context(), plan.Generation, "other.example.com", true); !ready {
		t.Fatal(reason)
	}
	if v.DNSInSync {
		t.Fatalf("in sync despite blocked cutover: %s", why)
	}
}

func TestSplitWithdrawalWaitsOnlyForAffectedHost(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := t.Context()
	plan, err := w.orch.ingressPlan(ctx)
	must(t, err)
	if plan.Generation == "" {
		t.Fatal("missing generation")
	}
	w.status(t, `{"phase":"joined","dns_generation":"`+plan.Generation+`","dns_withdrawals":["Wiki.example.com."]}`)
	v, err := w.orch.TailscaleStatus(ctx, adminP())
	must(t, err)
	if v.DNSInSync {
		t.Fatal("pending removal reported as in sync")
	}
	for _, private := range []bool{false, true} {
		if ok, why := w.orch.cutoverSplitApplied(ctx, plan.Generation, "wiki.example.com", private); ok || why == "" {
			t.Fatal("confirmed unresolved withdrawal")
		}
		if ok, why := w.orch.cutoverSplitApplied(ctx, plan.Generation, "app.example.com", private); !ok {
			t.Fatal(why)
		}
	}
	w.status(t, `{"phase":"joined","dns_generation":"`+plan.Generation+`"}`)
	if ok, why := w.orch.cutoverSplitApplied(ctx, plan.Generation, "wiki.example.com", false); !ok {
		t.Fatal(why)
	}
	v, err = w.orch.TailscaleStatus(ctx, adminP())
	must(t, err)
	if !v.DNSInSync {
		t.Fatal("clean report did not clear the warning")
	}
}

func TestPartialSplitOnlyConfirmsCheckedHosts(t *testing.T) {
	w := newTSWorld(t)
	w.connect(t)
	ctx := t.Context()
	plan, err := w.orch.ingressPlan(ctx)
	must(t, err)
	w.status(t, `{"phase":"joined","dns_partial_generation":"`+plan.Generation+`","dns_checked":["App.example.com."]}`)
	for _, private := range []bool{true, false} {
		if ok, _ := w.orch.cutoverSplitApplied(ctx, plan.Generation, "missing.example.com", private); ok {
			t.Fatal("omitted host confirmed")
		}
		if ok, why := w.orch.cutoverSplitApplied(ctx, plan.Generation, "app.example.com", private); !ok {
			t.Fatal(why)
		}
	}
	v, err := w.orch.TailscaleStatus(ctx, adminP())
	must(t, err)
	if v.DNSInSync {
		t.Fatal("partial inventory reported in sync")
	}
	w.status(t, `{"phase":"joined","dns_generation":"`+plan.Generation+`"}`)
	if ok, why := w.orch.cutoverSplitApplied(ctx, plan.Generation, "missing.example.com", false); !ok {
		t.Fatal(why)
	}
}
