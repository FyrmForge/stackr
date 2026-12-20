package main

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func ips(s ...string) []string { return s }

func TestSyncSplit(t *testing.T) {
	ctx := context.Background()
	t.Run("writes ours, adopts nothing foreign", func(t *testing.T) {
		box, api := newMemBox(), &fakeSplit{dns: map[string][]string{"foreign.com": ips("9.9.9.9")}}
		res, err := SyncSplit(ctx, api, "t", box, map[string][]string{"a.example.com": ips("100.1.1.1")}, nil)
		if err != nil || !res.Wrote {
			t.Fatalf("%+v %v", res, err)
		}
		if !reflect.DeepEqual(api.dns["a.example.com"], ips("100.1.1.1")) || len(api.dns["foreign.com"]) != 1 {
			t.Fatalf("dns: %v", api.dns)
		}
	})
	t.Run("own changed is rewritten", func(t *testing.T) {
		box, api := newMemBox(), &fakeSplit{dns: map[string][]string{}}
		_, _ = SyncSplit(ctx, api, "t", box, map[string][]string{"a.example.com": ips("100.1.1.1")}, nil)
		_, err := SyncSplit(ctx, api, "t", box, map[string][]string{"a.example.com": ips("100.2.2.2")}, nil)
		if err != nil || !reflect.DeepEqual(api.dns["a.example.com"], ips("100.2.2.2")) {
			t.Fatalf("%v %v", api.dns, err)
		}
	})
	t.Run("foreign entry untouched and reported", func(t *testing.T) {
		box, api := newMemBox(), &fakeSplit{dns: map[string][]string{"a.example.com": ips("9.9.9.9")}}
		res, err := SyncSplit(ctx, api, "t", box, map[string][]string{"a.example.com": ips("100.1.1.1")}, nil)
		if err != nil || !reflect.DeepEqual(res.Foreign, []string{"a.example.com"}) || api.patches != 0 {
			t.Fatalf("%+v %v patches=%d", res, err, api.patches)
		}
	})
	t.Run("drifted entry is left alone", func(t *testing.T) {
		box, api := newMemBox(), &fakeSplit{dns: map[string][]string{}}
		_, _ = SyncSplit(ctx, api, "t", box, map[string][]string{"a.example.com": ips("100.1.1.1")}, nil)
		api.dns["a.example.com"] = ips("5.5.5.5") // someone changed it
		res, _ := SyncSplit(ctx, api, "t", box, map[string][]string{}, nil)
		if len(res.Foreign) != 0 || !reflect.DeepEqual(api.dns["a.example.com"], ips("5.5.5.5")) {
			t.Fatalf("%+v %v", res, api.dns)
		}
	})
	t.Run("removed host is deleted when ours", func(t *testing.T) {
		box, api := newMemBox(), &fakeSplit{dns: map[string][]string{}}
		_, _ = SyncSplit(ctx, api, "t", box, map[string][]string{"a.example.com": ips("100.1.1.1")}, nil)
		_, err := SyncSplit(ctx, api, "t", box, map[string][]string{}, nil)
		if err != nil || len(api.dns) != 0 {
			t.Fatalf("%v %v", api.dns, err)
		}
	})
	t.Run("partial read never deletes", func(t *testing.T) {
		box, api := newMemBox(), &fakeSplit{dns: map[string][]string{}}
		_, _ = SyncSplit(ctx, api, "t", box, map[string][]string{"a.example.com": ips("100.1.1.1")}, nil)
		api.getErr = errors.New("read failed")
		_, err := SyncSplit(ctx, api, "t", box, map[string][]string{}, nil)
		if err == nil || len(api.dns) != 1 {
			t.Fatalf("%v %v", api.dns, err)
		}
	})
	t.Run("an incomplete inventory deletes only the names it lists", func(t *testing.T) {
		box, api := newMemBox(), &fakeSplit{dns: map[string][]string{}}
		_, _ = SyncSplit(ctx, api, "t", box, map[string][]string{"a.example.com": ips("100.1.1.1"), "b.example.com": ips("100.1.1.1")}, nil)
		// a is listed as no longer private, b is missing from the list
		_, err := SyncSplit(ctx, api, "t", box, map[string][]string{}, map[string]bool{"a.example.com": true})
		if _, ok := api.dns["a.example.com"]; ok || err != nil {
			t.Fatalf("a stays: %v %v", api.dns, err)
		}
		if _, ok := api.dns["b.example.com"]; !ok {
			t.Fatalf("b was deleted on an incomplete list: %v", api.dns)
		}
	})
	t.Run("pending absent write is retried after restart", func(t *testing.T) {
		box, api := newMemBox(), &fakeSplit{dns: map[string][]string{}}
		api.patchFn = func() error { return errors.New("down") }
		want := map[string][]string{"a.example.com": ips("100.1.1.1")}
		if _, err := SyncSplit(ctx, api, "t", box, want, nil); err == nil {
			t.Fatal("want failure")
		}
		if box.m[keyPending] == nil {
			t.Fatal("pending not kept")
		}
		// The entry is still absent, so a new PATCH can establish ownership.
		api.patchFn = nil
		if _, err := SyncSplit(ctx, api, "t", box, want, nil); err != nil {
			t.Fatal(err)
		}
		if box.m[keyPending] != nil || box.m[keyWritten] == nil {
			t.Fatalf("box: %v", box.m)
		}
		// a confirmed write can be updated
		_, err := SyncSplit(ctx, api, "t", box, map[string][]string{"a.example.com": ips("100.9.9.9")}, nil)
		if err != nil || !reflect.DeepEqual(api.dns["a.example.com"], ips("100.9.9.9")) {
			t.Fatalf("%v %v", api.dns, err)
		}
	})

}

func TestSyncSplitEqualUnownedEntryIsForeign(t *testing.T) {
	ctx := context.Background()
	box, api := newMemBox(), &fakeSplit{dns: map[string][]string{"a.example.com": ips("100.1.1.1")}}
	want := map[string][]string{"a.example.com": ips("100.1.1.1")}
	res, err := SyncSplit(ctx, api, "t", box, want, nil)
	if err != nil || !reflect.DeepEqual(res.Foreign, []string{"a.example.com"}) {
		t.Fatalf("%+v %v", res, err)
	}
	if box.m[keyWritten] != nil {
		t.Fatalf("claimed an entry it never wrote: %s", box.m[keyWritten])
	}
	// it is not ours, so removing the host must not delete it, and cleanup leaves it
	if _, err := SyncSplit(ctx, api, "t", box, map[string][]string{}, nil); err != nil || len(api.dns) != 1 {
		t.Fatalf("%v %v", api.dns, err)
	}
	if err := CleanupSplit(ctx, api, "t", box); err != nil || len(api.dns) != 1 {
		t.Fatalf("cleanup took a foreign entry: %v %v", api.dns, err)
	}
}

// failDelBox fails the delete of one key.
type failDelBox struct {
	*memBox
	key string
}

func (b *failDelBox) Delete(ctx context.Context, k string) error {
	if k == b.key {
		return errors.New("box down")
	}
	return b.memBox.Delete(ctx, k)
}

func TestSyncSplitConfirmedOwnershipPersistedBeforePendingCleared(t *testing.T) {
	ctx := t.Context()
	mb := newMemBox()
	box := &failDelBox{memBox: mb, key: keyPending}
	api := &fakeSplit{dns: map[string][]string{}}
	if _, err := SyncSplit(ctx, api, "t", box, map[string][]string{"a.example.com": ips("100.1.1.1")}, nil); err == nil {
		t.Fatal("want the pending delete to fail")
	}
	if mb.m[keyWritten] == nil {
		t.Fatal("the confirmed write must survive a failed pending delete")
	}
}

func TestCleanupSplit(t *testing.T) {
	ctx := context.Background()
	box, api := newMemBox(), &fakeSplit{dns: map[string][]string{"foreign.com": ips("9.9.9.9")}}
	_, _ = SyncSplit(ctx, api, "t", box, map[string][]string{"a.example.com": ips("100.1.1.1")}, nil)
	if err := CleanupSplit(ctx, api, "t", box); err != nil {
		t.Fatal(err)
	}
	if _, ok := api.dns["a.example.com"]; ok || len(api.dns["foreign.com"]) != 1 || box.m[keyWritten] != nil {
		t.Fatalf("%v %v", api.dns, box.m)
	}
}

func TestSyncSplitPreservesUnverifiedIntentAcrossOtherWrites(t *testing.T) {
	ctx := t.Context()
	const uncertain = "uncertain.example.com"
	const owned = "owned.example.com"
	value := ips("100.1.1.1")
	for _, failure := range []error{nil, errors.New("api down"), &APIError{Status: 403}} {
		box := newMemBox()
		api := &fakeSplit{dns: map[string][]string{uncertain: value}, patchFn: func() error { return failure }}
		must(t, saveJSON(ctx, box, keyPending, Pending{Set: map[string][]string{uncertain: value}}))
		want := map[string][]string{uncertain: ips("100.9.9.9"), owned: value}
		res, err := SyncSplit(ctx, api, "t", box, want, nil)
		if !errors.Is(err, failure) || !reflect.DeepEqual(res.Foreign, []string{uncertain}) {
			t.Fatalf("sync = %+v, %v", res, err)
		}
		if !eqSet(api.dns[uncertain], value) {
			t.Fatalf("the unverified entry changed: %v", api.dns)
		}
		w, _, err := loadJSON[map[string][]string](ctx, box, keyWritten)
		must(t, err)
		p, _, err := loadJSON[Pending](ctx, box, keyPending)
		must(t, err)
		if _, claimed := w[uncertain]; claimed || !eqSet(p.Set[uncertain], value) {
			t.Fatalf("written=%v pending=%v", w, p)
		}
	}
}

// stackr removed our entry while the connector was down: when the connector is
// back, a wanted name is written again and an unwanted one just stops being owned.
func TestSyncSplitEntryRemovedByStackr(t *testing.T) {
	ctx := context.Background()
	for _, wanted := range []bool{true, false} {
		box, api := newMemBox(), &fakeSplit{dns: map[string][]string{}}
		_, _ = SyncSplit(ctx, api, "t", box, map[string][]string{"a.example.com": ips("100.1.1.1")}, nil)
		delete(api.dns, "a.example.com") // the panel removed it
		want := map[string][]string{}
		if wanted {
			want["a.example.com"] = ips("100.1.1.1")
		}
		before := api.patches
		if _, err := SyncSplit(ctx, api, "t", box, want, nil); err != nil {
			t.Fatal(err)
		}
		_, back := api.dns["a.example.com"]
		if back != wanted {
			t.Fatalf("wanted=%v: entry present=%v", wanted, back)
		}
		if !wanted && api.patches != before {
			t.Fatal("wrote although there is nothing to write")
		}
		w, _, _ := loadJSON[map[string][]string](ctx, box, keyWritten)
		if _, owned := w["a.example.com"]; owned != wanted {
			t.Fatalf("wanted=%v: still owned=%v", wanted, owned)
		}
	}
}

// An entry we wrote, then changed by hand while the connector runs: foreign on every pass
// (the connector warns naming the host), never patched back, and written again once it is deleted.
func TestSyncSplitHandEditedEntryIsForeignUntilRestored(t *testing.T) {
	ctx := context.Background()
	box, api := newMemBox(), &fakeSplit{dns: map[string][]string{}}
	want := map[string][]string{"p.example.com": ips("100.1.1.1")}
	for range 2 { // the first pass writes, the next one confirms it into the written list
		if _, err := SyncSplit(ctx, api, "t", box, want, nil); err != nil {
			t.Fatal(err)
		}
	}
	api.dns["p.example.com"] = ips("9.9.9.9")
	for range 3 {
		res, err := SyncSplit(ctx, api, "t", box, want, nil)
		if err != nil || !reflect.DeepEqual(res.Foreign, []string{"p.example.com"}) || !reflect.DeepEqual(api.dns["p.example.com"], ips("9.9.9.9")) {
			t.Fatalf("%+v %v %v", res, err, api.dns)
		}
	}
	// the owner deletes it: stackr writes its own again and the warning goes
	delete(api.dns, "p.example.com")
	if res, err := SyncSplit(ctx, api, "t", box, want, nil); err != nil || len(res.Foreign) != 0 || !reflect.DeepEqual(api.dns["p.example.com"], ips("100.1.1.1")) {
		t.Fatalf("deleted: %+v %v %v", res, err, api.dns)
	}
}

func TestSyncSplitIncompleteKeepsOnlyConfirmedOwnership(t *testing.T) {
	ctx := t.Context()
	const owned, uncertain = "a.example.com", "b.example.com"
	value := ips("100.1.1.1")
	box, api := newMemBox(), &fakeSplit{dns: map[string][]string{owned: value, uncertain: value}}
	must(t, saveJSON(ctx, box, keyWritten, map[string][]string{owned: value}))
	must(t, saveJSON(ctx, box, keyPending, Pending{Set: map[string][]string{uncertain: value}}))
	_, err := SyncSplit(ctx, api, "t", box, nil, map[string]bool{})
	must(t, err)
	written, _, err := loadJSON[map[string][]string](ctx, box, keyWritten)
	must(t, err)
	if !reflect.DeepEqual(written, map[string][]string{owned: value}) {
		t.Fatalf("written = %v", written)
	}
	_, err = SyncSplit(ctx, api, "t", box, nil, nil)
	must(t, err)
	if _, found := api.dns[owned]; found || !eqSet(api.dns[uncertain], value) {
		t.Fatalf("DNS after withdrawal = %v", api.dns)
	}
}

func TestSyncSplitDoesNotRewriteAnUnchangedIntent(t *testing.T) {
	ctx := t.Context()
	const host = "a.example.com"
	value := ips("100.1.1.1")
	box, api := newMemBox(), &fakeSplit{dns: map[string][]string{host: value}}
	must(t, saveJSON(ctx, box, keyPending, Pending{Set: map[string][]string{host: value}}))
	_, err := SyncSplit(ctx, api, "t", box, nil, nil)
	must(t, err)
	if box.puts[keyPending] != 1 || api.patches != 0 {
		t.Fatalf("unchanged intent was rewritten: %v, patches=%d", box.puts, api.patches)
	}
}

func TestCleanupSplitLeavesUnverifiedEntriesAndRemovesConfirmedEntries(t *testing.T) {
	ctx := t.Context()
	const owned, uncertain = "a.example.com", "b.example.com"
	value := ips("100.1.1.1")
	box, api := newMemBox(), &fakeSplit{dns: map[string][]string{owned: value, uncertain: value}}
	must(t, saveJSON(ctx, box, keyWritten, map[string][]string{owned: value}))
	must(t, saveJSON(ctx, box, keyPending, Pending{Set: map[string][]string{owned: value, uncertain: value}}))
	if err := CleanupSplit(ctx, api, "t", box); !errors.Is(err, errUnverifiedSplit) {
		t.Fatalf("cleanup = %v", err)
	}
	if _, found := api.dns[owned]; found || !eqSet(api.dns[uncertain], value) || box.m[keyPending] == nil {
		t.Fatalf("DNS after cleanup = %v, storage = %v", api.dns, box.m)
	}
}
