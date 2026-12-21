package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestCleanupSplitRetryPreservesRecreatedRule(t *testing.T) {
	ctx := t.Context()
	const a, b = "a.example.com", "b.example.com"
	value := ips("100.1.1.1")
	box, api := newMemBox(), &fakeSplit{dns: map[string][]string{a: value, b: value}}
	must(t, saveJSON(ctx, box, keyWritten, map[string][]string{a: value}))
	must(t, saveJSON(ctx, box, keyPending, Pending{Set: map[string][]string{b: value}}))
	if err := CleanupSplit(ctx, api, "t", box); !errors.Is(err, errUnverifiedSplit) {
		t.Fatal(err)
	}
	if _, ok := api.dns[a]; ok {
		t.Fatal("cleanup did not delete a")
	}
	delete(api.dns, b)
	api.dns[a] = value
	must(t, CleanupSplit(ctx, api, "t", box))
	if _, ok := api.dns[a]; !ok {
		t.Fatal("retry removed a recreated by operator")
	}
}

func TestSplitMixedResolversOnUnchangedInventory(t *testing.T) {
	ctx := t.Context()
	const a, b = "a.example.com", "b.example.com"
	box, api := newMemBox(), &fakeSplit{dns: map[string][]string{}}
	want := map[string][]string{a: ips("100.1.1.1"), b: ips("100.1.1.1")}
	_, err := SyncSplit(ctx, api, "t", box, want, nil)
	must(t, err)
	mixed := ips("100.1.1.1", "100.2.2.2")
	api.dns[a] = mixed
	delete(api.dns, b)
	for i := range 3 {
		res, err := SyncSplit(ctx, api, "t", box, want, nil)
		must(t, err)
		if len(res.Foreign) != 1 || res.Foreign[0] != a || !eqSet(api.dns[a], mixed) || !eqSet(api.dns[b], want[b]) || res.Wrote != (i == 0) {
			t.Fatalf("pass %d: %+v, DNS %v", i, res, api.dns)
		}
	}
	delete(api.dns, a)
	res, err := SyncSplit(ctx, api, "t", box, want, nil)
	must(t, err)
	if !res.Wrote || len(res.Foreign) != 0 || !eqSet(api.dns[a], want[a]) {
		t.Fatalf("recovery: %+v, DNS %v", res, api.dns)
	}
}

func TestSplitRetryAfterLostDeleteResponse(t *testing.T) {
	ctx := t.Context()
	const host = "a.example.com"
	value := ips("100.1.1.1")
	box, api := newMemBox(), &fakeSplit{dns: map[string][]string{host: value}}
	must(t, saveJSON(ctx, box, keyWritten, api.dns))
	api.patchFn = func() error { delete(api.dns, host); return context.DeadlineExceeded }
	if _, err := SyncSplit(ctx, api, "t", box, nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	api.patchFn = nil
	api.dns[host] = value
	for range 2 {
		_, err := SyncSplit(ctx, api, "t", box, nil, nil)
		if err != nil && !errors.Is(err, errUnverifiedSplit) {
			t.Fatal(err)
		}
		if !eqSet(api.dns[host], value) {
			t.Fatal("deleted a recreated rule after losing the first response")
		}
	}
}

func TestLifecycleRetryAfterFailedLedgerClear(t *testing.T) {
	ctx := t.Context()
	const host = "a.example.com"
	value := ips("100.1.1.1")
	box, api := newMemBox(), &fakeSplit{dns: map[string][]string{host: value}}
	must(t, saveJSON(ctx, box, keyWritten, api.dns))
	box.failDel = true
	if cleanupVerifiedSplit(ctx, api, "t", box) != removeFailed || len(api.dns) != 0 {
		t.Fatal("expected provider success and a local failure")
	}
	box.failDel = false
	api.dns[host] = value
	result := cleanupVerifiedSplit(ctx, api, "t", box)
	if !eqSet(api.dns[host], value) || result == removeFailed {
		t.Fatalf("retry result %d, DNS %v", result, api.dns)
	}
}

// Inventory controls what we may delete. A complete provider read still
// tells us which of our old rules no longer exist.
func TestPartialInventoryObservesLostOwnership(t *testing.T) {
	ctx := t.Context()
	const gone, edited, kept = "gone.example.com", "edited.example.com", "kept.example.com"
	value := ips("100.1.1.1")
	want := map[string][]string{gone: value, edited: value, kept: value}
	box, api := newMemBox(), &fakeSplit{dns: map[string][]string{}}
	_, err := SyncSplit(ctx, api, "t", box, want, nil)
	must(t, err)
	delete(api.dns, gone)
	mixed := ips("100.1.1.1", "100.2.2.2")
	api.dns[edited] = mixed
	_, err = SyncSplit(ctx, api, "t", box, nil, map[string]bool{})
	must(t, err)
	if api.patches != 1 || !eqSet(api.dns[edited], mixed) {
		t.Fatal("modified a host omitted from the inventory")
	}
	written, _, err := loadJSON[map[string][]string](ctx, box, keyWritten)
	must(t, err)
	if len(written) != 1 || !eqSet(written[kept], value) {
		t.Errorf("expected only the unchanged rule, got %v", written)
	}
	api.dns[gone], api.dns[edited] = value, value
	res, err := SyncSplit(ctx, api, "t", box, want, nil)
	must(t, err)
	if len(res.Foreign) != 2 || res.Foreign[0] != edited || res.Foreign[1] != gone {
		t.Errorf("claimed replacement rule: %+v", res)
	}
	must(t, CleanupSplit(ctx, api, "t", box))
	if len(api.dns) != 2 || !eqSet(api.dns[gone], value) || !eqSet(api.dns[edited], value) {
		t.Fatalf("cleanup left %v", api.dns)
	}
}

func TestSplitLosesOwnershipBeforeUnrelatedWriteFails(t *testing.T) {
	ctx := t.Context()
	const host = "gone.example.com"
	value := ips("100.1.1.1")
	box, api := newMemBox(), &fakeSplit{dns: map[string][]string{}}
	must(t, saveJSON(ctx, box, keyWritten, map[string][]string{host: value}))
	api.patchFn = func() error { return context.DeadlineExceeded }
	_, err := SyncSplit(ctx, api, "t", box, map[string][]string{"other.example.com": value}, map[string]bool{})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	api.patchFn = nil
	api.dns[host] = value
	must(t, CleanupSplit(ctx, api, "t", box))
	if !eqSet(api.dns[host], value) {
		t.Fatal("failed write restored stale ownership")
	}
}

func TestBlockedCleanupDropsStaleOwnership(t *testing.T) {
	for _, mode := range []string{"cleanup", "uninstall"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			const gone, pending = "gone.example.com", "pending.example.com"
			value := ips("100.1.1.1")
			box, api := newMemBox(), &fakeSplit{dns: map[string][]string{pending: value}}
			must(t, saveJSON(ctx, box, keyWritten, map[string][]string{gone: value}))
			must(t, saveJSON(ctx, box, keyPending, Pending{Set: map[string][]string{pending: value}}))
			if mode == "uninstall" {
				if code := cleanupVerifiedSplit(ctx, api, "t", box); code != removeUnverified {
					t.Fatalf("uninstall exit %d", code)
				}
			} else if err := CleanupSplit(ctx, api, "t", box); !errors.Is(err, errUnverifiedSplit) {
				t.Fatal(err)
			}
			delete(api.dns, pending)
			api.dns[gone] = value
			if mode == "uninstall" {
				if code := cleanupVerifiedSplit(ctx, api, "t", box); code != 0 {
					t.Fatalf("retry exit %d", code)
				}
			} else {
				must(t, CleanupSplit(ctx, api, "t", box))
			}
			if api.patches != 0 || !eqSet(api.dns[gone], value) {
				t.Fatalf("modified recreated rule: %v", api.dns)
			}
		})
	}
}

func TestUncertainDeleteSurvivesMixedBatch(t *testing.T) {
	ctx := t.Context()
	const a, b, c = "a.example.com", "b.example.com", "c.example.com"
	value := ips("100.1.1.1")
	box, api := newMemBox(), &fakeSplit{dns: map[string][]string{a: value, b: value}}
	must(t, saveJSON(ctx, box, keyWritten, api.dns))
	api.patchFn = func() error { return &APIError{Status: 503} }
	if _, err := SyncSplit(ctx, api, "t", box, nil, map[string]bool{a: true}); err == nil {
		t.Fatal("expected unavailable provider")
	}
	api.patchFn = nil
	want := map[string][]string{a: ips("100.2.2.2"), c: value}
	for i := range 2 {
		result, err := SyncSplit(ctx, api, "t", box, want, nil)
		must(t, err)
		if !slices.Equal(result.Withdrawals, []string{a}) || len(result.Foreign) != 0 || result.Wrote != (i == 0) {
			t.Fatalf("pass %d: %+v", i, result)
		}
		if api.patches != 2 || len(api.dns) != 2 || !eqSet(api.dns[a], value) || !eqSet(api.dns[c], value) {
			t.Fatalf("patches %d, DNS %v", api.patches, api.dns)
		}
		written, p, _, err := readSplitLedger(ctx, box)
		must(t, err)
		if len(written) != 2 || !eqSet(written[a], value) || !eqSet(written[c], value) || !slices.Equal(p.Del, []string{a}) || len(p.Set) != 0 {
			t.Fatalf("written=%v pending=%v", written, p)
		}
	}
	// A changed rule retires the claim. B and C have no bearing on that decision.
	api.dns[a] = ips("100.5.5.5")
	res, err := SyncSplit(ctx, api, "t", box, want, nil)
	must(t, err)
	if len(res.Withdrawals) != 0 || !slices.Equal(res.Foreign, []string{a}) || box.m[keyPending] != nil || api.patches != 2 {
		t.Fatalf("drift: %+v, ledger %v", res, box.m)
	}
}

func TestSplitDeleteRefusalRollsBackOnlyNewIntent(t *testing.T) {
	for _, code := range []int{403, 429} {
		ctx := t.Context()
		const a, b = "a.example.com", "b.example.com"
		value := ips("100.1.1.1")
		box, api := newMemBox(), &fakeSplit{dns: map[string][]string{a: value, b: value}}
		must(t, saveJSON(ctx, box, keyWritten, api.dns))
		must(t, saveJSON(ctx, box, keyPending, Pending{Del: []string{a}}))
		api.patchFn = func() error { return &APIError{Status: code} }
		if _, err := SyncSplit(ctx, api, "t", box, nil, nil); err == nil {
			t.Fatal("missing refusal")
		}
		written, p, _, err := readSplitLedger(ctx, box)
		must(t, err)
		if len(written) != 2 || !slices.Equal(p.Del, []string{a}) {
			t.Fatalf("written=%v pending=%v", written, p)
		}
		api.patchFn = nil
		_, err = SyncSplit(ctx, api, "t", box, nil, nil)
		must(t, err)
		if len(api.dns) != 1 || !eqSet(api.dns[a], value) {
			t.Fatalf("retry: %v", api.dns)
		}
	}
}

func TestSplitCleanupPersistenceBoundaries(t *testing.T) {
	for _, mode := range []string{"sync", "cleanup", "uninstall"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			const host = "wiki.example.com"
			value := ips("100.1.1.1")
			box := &failBox{memBox: newMemBox()}
			api := &fakeSplit{dns: map[string][]string{host: value}}
			must(t, saveJSON(ctx, box.memBox, keyWritten, api.dns))
			run := func() bool {
				switch mode {
				case "sync":
					res, err := SyncSplit(ctx, api, "t", box, nil, nil)
					return err == nil && len(res.Withdrawals) == 0
				case "cleanup":
					return CleanupSplit(ctx, api, "t", box) == nil
				default:
					return cleanupVerifiedSplit(ctx, api, "t", box) == 0
				}
			}
			if run() || api.patches != 0 {
				t.Fatal("provider reached without durable intent")
			}
			box.left = 1
			if run() || api.patches != 1 || len(api.dns) != 0 {
				t.Fatal("expected failed ownership save after delete")
			}
			box.left = -1
			api.dns[host] = value
			if run() || api.patches != 1 || !eqSet(api.dns[host], value) {
				t.Fatal("recreated rule should require review")
			}
			delete(api.dns, host)
			if !run() || api.patches != 1 {
				t.Fatal("absent rule should settle without another patch")
			}
			w, p, _, err := readSplitLedger(ctx, box)
			must(t, err)
			if len(w) != 0 || !p.empty() {
				t.Fatalf("unsettled ledger %v %+v", w, p)
			}
		})
	}
}

func TestSplitWithdrawalStatusAndUninstall(t *testing.T) {
	ctx := t.Context()
	r, provider, s, _ := tsRuntime(t)
	const host = "wiki.example.com"
	provider.split[host] = ips(swIP)
	box := ledger(r.St, s.OAuthClientID)
	must(t, saveJSON(ctx, box, keyWritten, map[string][]string{host: ips(swIP)}))
	must(t, saveJSON(ctx, box, keyPending, Pending{Del: []string{host}}))
	var st Status
	warn := map[string]string{}
	r.syncSplit(ctx, s, nil, &privateDNSCache{}, Inventory{Generation: "g1", Complete: true}, warn, &st)
	if st.DNSGeneration != "g1" || !slices.Equal(st.DNSWithdrawals, []string{host}) || len(st.DNSForeign) != 0 || !strings.Contains(warn[wWithdrawal], host) {
		t.Fatalf("status %+v warnings %v", st, warn)
	}
	raw, err := json.Marshal(map[string]any{"settings": s})
	must(t, err)
	accounts := []removalAccount{{ID: "reviewed", Settings: raw}}
	for _, step := range []string{removeDNS, removeDevice} {
		if code := r.removeLifecycle(ctx, step, accounts); code != removeUnverified {
			t.Fatalf("%s exit %d", step, code)
		}
	}
	if !eqSet(provider.split[host], ips(swIP)) {
		t.Fatal("uninstall removed an uncertain rule")
	}
}

func TestSplitSwitchKeepsOnlyUnresolvedNames(t *testing.T) {
	ctx := t.Context()
	f := newSwitchTS(t, map[string]string{"A": "netA", "B": "netB"}, map[string]map[string][]string{"netA": ours(), "netB": {}})
	r, box := switchRT(t, f, swSettings(modeTailscale, "A"), swSettings(modeTailscale, "B"), ours())
	l := ledger(box, "A")
	must(t, saveJSON(ctx, l, keyPending, Pending{Del: []string{swPanel}}))
	st := r.retireAndPost(t)
	if !strings.Contains(st.RetiredNote, swPanel) || strings.Contains(st.RetiredNote, swSite) || f.has("netA", swSite) || !f.has("netA", swPanel) {
		t.Fatalf("note %q, DNS %v", st.RetiredNote, f.nets)
	}
	r.orphanSplit(ctx, swSettings(modeTailscale, "B"))
	if len(r.retired.dropLedgers) != 0 || !strings.Contains(r.retired.note, swPanel) {
		t.Fatalf("orphan %+v", r.retired)
	}
	r.post(ctx, Status{Phase: "joined"})
	res, err := SyncSplit(ctx, &fakeSplit{dns: ours()}, "t", l, nil, nil)
	must(t, err)
	if !slices.Equal(res.Withdrawals, []string{swPanel}) {
		t.Fatalf("lost on reactivation: %+v", res)
	}
}

func TestSplitDelayedDropChecksPendingAgain(t *testing.T) {
	ctx := t.Context()
	box := newMemBox()
	l := ledger(box, "A")
	must(t, saveJSON(ctx, l, keyWritten, ours()))
	must(t, saveJSON(ctx, l, keyPending, Pending{Del: []string{swPanel}}))
	for _, bookkeeping := range []bool{true, false} {
		if dropLedger(ctx, box, ledgerID("A"), bookkeeping) {
			t.Fatal("discarded unresolved deletion")
		}
	}
	w, p, _, err := readSplitLedger(ctx, l)
	must(t, err)
	if len(w) != 2 || !slices.Equal(p.Del, []string{swPanel}) {
		t.Fatalf("lost evidence: %v %+v", w, p)
	}
}

func TestSplitObsoleteDeleteKeepsUnconfirmedSet(t *testing.T) {
	ctx := t.Context()
	const a = "wiki.example.com"
	box, api := newMemBox(), &fakeSplit{dns: map[string][]string{a: ips(swIP)}}
	must(t, saveJSON(ctx, box, keyPending, Pending{Del: []string{a}, Set: api.dns}))
	if code := cleanupVerifiedSplit(ctx, api, "t", box); code != removeUnverified {
		t.Fatalf("exit %d", code)
	}
	_, p, _, err := readSplitLedger(ctx, box)
	must(t, err)
	if api.patches != 0 || len(p.Del) != 0 || !eqSet(p.Set[a], ips(swIP)) {
		t.Fatalf("pending %+v, patches %d", p, api.patches)
	}
}

func TestSplitOrphanEmptyLedgerDoesNotBlockUninstall(t *testing.T) {
	ctx := t.Context()
	box := &delStack{memBox: newMemBox()}
	must(t, saveJSON(ctx, ledger(box, "A"), keyWritten, map[string][]string{}))
	r := &Runtime{St: box, Log: quietLog, API: NewTSAPI()}
	r.orphanSplit(ctx, swSettings(modeTailscale, "B"))
	ids, err := ledgerIDs(ctx, box)
	must(t, err)
	if len(ids) != 0 || r.retired.note != "" {
		t.Fatalf("empty ledger left %v, note %q", ids, r.retired.note)
	}
}

func TestLostCreateThenWithdrawalRequiresReview(t *testing.T) {
	const host = "wiki.example.com"
	api := &fakeSplit{dns: map[string][]string{}}
	box := newMemBox()
	api.patchFn = func() error { api.dns[host] = ips(swIP); return context.DeadlineExceeded }
	_, err := SyncSplit(t.Context(), api, "t", box, map[string][]string{host: ips(swIP)}, nil)
	if err == nil {
		t.Fatal("expected lost response")
	}
	api.patchFn = nil
	res, err := SyncSplit(t.Context(), api, "t", box, nil, nil)
	must(t, err)
	if len(api.dns[host]) == 0 || !slices.Equal(res.Withdrawals, []string{host}) {
		t.Fatalf("still live with no unresolved withdrawal: %+v", res)
	}
}
