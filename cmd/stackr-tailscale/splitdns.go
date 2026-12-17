package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
)

const (
	keyWritten = "splitdns/written"
	keyPending = "splitdns/pending"
)

// Pending is a write that was started and not confirmed.
type Pending struct {
	Set map[string][]string `json:"set,omitempty"`
	Del []string            `json:"del,omitempty"`
}

// SplitAPI is the Tailscale side of the sync.
type SplitAPI interface {
	GetSplit(ctx context.Context, tok string) (map[string][]string, error)
	PatchSplit(ctx context.Context, tok string, set map[string][]string, del []string) error
}

// SplitResult is what one sync did.
type SplitResult struct {
	Skipped bool     // incomplete inventory: nothing was touched
	Foreign []string // names held by someone else, left alone
	Wrote   bool
}

func eqSet(a, b []string) bool {
	x, y := slices.Clone(a), slices.Clone(b)
	sort.Strings(x)
	sort.Strings(y)
	return slices.Equal(x, y)
}

func loadJSON[T any](ctx context.Context, box Box, key string) (T, bool, error) {
	var v T
	raw, err := box.Get(ctx, key)
	if err != nil || raw == nil {
		return v, false, err
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, false, fmt.Errorf("the box value %s is not readable", key)
	}
	return v, true, nil
}

func saveJSON(ctx context.Context, box Box, key string, v any) error {
	b, _ := json.Marshal(v)
	return box.Put(ctx, key, b)
}

// SyncSplit makes the names we own match want (name to resolvers) and nothing else.
// It never deletes on an incomplete inventory or a failed read, replays a
// pending write after a restart, and leaves foreign or drifted names alone.
func SyncSplit(ctx context.Context, api SplitAPI, tok string, box Box, want map[string][]string, complete bool) (SplitResult, error) {
	var res SplitResult
	if !complete {
		res.Skipped = true
		return res, nil
	}
	read, err := api.GetSplit(ctx, tok)
	if err != nil {
		return res, err
	}
	written, _, err := loadJSON[map[string][]string](ctx, box, keyWritten)
	if err != nil {
		return res, err
	}
	pend, hasPend, err := loadJSON[Pending](ctx, box, keyPending)
	if err != nil {
		return res, err
	}
	if written == nil {
		written = map[string][]string{}
	}
	// ours reports whether the current value is one we wrote or were about to write.
	ours := func(name string, cur []string) bool {
		if w, ok := written[name]; ok && eqSet(w, cur) {
			return true
		}
		if w, ok := pend.Set[name]; ok && eqSet(w, cur) {
			return true
		}
		return false
	}
	set := map[string][]string{}
	var del []string
	next := map[string][]string{}
	for name, w := range want {
		cur, exists := read[name]
		switch {
		case !exists:
			set[name] = w
		case ours(name, cur) && eqSet(cur, w):
			next[name] = w
		case ours(name, cur):
			set[name] = w
		default:
			// equal or different, an entry we never wrote is not ours to own
			res.Foreign = append(res.Foreign, name)
		}
	}
	owned := map[string]bool{}
	for n := range written {
		owned[n] = true
	}
	for n := range pend.Set {
		owned[n] = true
	}
	for name := range owned {
		if _, wanted := want[name]; wanted {
			continue
		}
		if cur, exists := read[name]; exists && ours(name, cur) {
			del = append(del, name)
		}
	}
	sort.Strings(res.Foreign)
	sort.Strings(del)
	// ownership first: entries recovered from pending must survive the pending overwrite below
	if len(set) > 0 || len(del) > 0 {
		keep := map[string][]string{}
		maps.Copy(keep, written)
		for n, w := range pend.Set { // a pending name this sync deletes or replaces stays owned if the PATCH fails
			if cur, ok := read[n]; ok && eqSet(cur, w) {
				keep[n] = w
			}
		}
		maps.Copy(keep, next)
		if err := saveIfChanged(ctx, box, written, keep); err != nil {
			return res, err
		}
	}
	for n, w := range set {
		next[n] = w
	}
	if len(set) == 0 && len(del) == 0 {
		// ownership first: a crash between the two must not lose a recovered entry
		if err := saveIfChanged(ctx, box, written, next); err != nil {
			return res, err
		}
		if hasPend {
			return res, box.Delete(ctx, keyPending)
		}
		return res, nil
	}
	if err := saveJSON(ctx, box, keyPending, Pending{Set: set, Del: del}); err != nil {
		return res, err
	}
	if err := api.PatchSplit(ctx, tok, set, del); err != nil {
		return res, err
	}
	res.Wrote = true
	if err := saveJSON(ctx, box, keyWritten, next); err != nil {
		return res, err
	}
	return res, box.Delete(ctx, keyPending)
}

func saveIfChanged(ctx context.Context, box Box, old, next map[string][]string) error {
	if len(old) == len(next) {
		same := true
		for n, v := range next {
			if o, ok := old[n]; !ok || !eqSet(o, v) {
				same = false
			}
		}
		if same {
			return nil
		}
	}
	return saveJSON(ctx, box, keyWritten, next)
}

// bookErr is a failure of our own bookkeeping (the written and pending keys)
// after the tailnet was already cleaned: nothing is left in the tailnet.
type bookErr struct{ err error }

func (e *bookErr) Error() string { return e.err.Error() }
func (e *bookErr) Unwrap() error { return e.err }

// CleanupSplit removes every entry we own that still has the value we wrote.
// A failure to forget the lists afterwards is a *bookErr.
func CleanupSplit(ctx context.Context, api SplitAPI, tok string, box Box) error {
	read, err := api.GetSplit(ctx, tok)
	if err != nil {
		return err
	}
	written, _, err := loadJSON[map[string][]string](ctx, box, keyWritten)
	if err != nil {
		return err
	}
	pend, _, err := loadJSON[Pending](ctx, box, keyPending)
	if err != nil {
		return err
	}
	var del []string
	check := func(m map[string][]string) {
		for n, w := range m {
			if cur, ok := read[n]; ok && eqSet(cur, w) && !slices.Contains(del, n) {
				del = append(del, n)
			}
		}
	}
	check(written)
	check(pend.Set)
	if len(del) > 0 {
		if err := api.PatchSplit(ctx, tok, nil, del); err != nil {
			return err
		}
	}
	if err := box.Delete(ctx, keyWritten); err != nil {
		return &bookErr{err}
	}
	if err := box.Delete(ctx, keyPending); err != nil {
		return &bookErr{err}
	}
	return nil
}
