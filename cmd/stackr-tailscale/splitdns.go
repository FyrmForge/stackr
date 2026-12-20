package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
)

const (
	keyWritten = "splitdns/written"
	keyPending = "splitdns/pending"
)

// ledgerRoot holds one ledger (written and pending lists) per OAuth client. A
// client belongs to one tailnet, so a name another client or tailnet wrote
// is never ours, whatever its value.
const ledgerRoot = "splitdns/"

// ledgerID names the ledger of an OAuth client.
func ledgerID(client string) string {
	sum := sha256.Sum256([]byte(client))
	return hex.EncodeToString(sum[:8])
}

// ledgerBox is the box seen through one ledger: keyWritten and keyPending sit under splitdns/<id>/.
type ledgerBox struct {
	Box
	id string
}

func ledger(b Box, client string) Box { return ledgerBox{b, ledgerID(client)} }

func (l ledgerBox) key(k string) string {
	return ledgerRoot + l.id + "/" + strings.TrimPrefix(k, ledgerRoot)
}
func (l ledgerBox) Get(ctx context.Context, k string) ([]byte, error) {
	return l.Box.Get(ctx, l.key(k))
}
func (l ledgerBox) Put(ctx context.Context, k string, v []byte) error {
	return l.Box.Put(ctx, l.key(k), v)
}
func (l ledgerBox) Delete(ctx context.Context, k string) error { return l.Box.Delete(ctx, l.key(k)) }

// ledgerIDs are the ledgers in the box.
func ledgerIDs(ctx context.Context, b Box) ([]string, error) {
	keys, err := b.Keys(ctx, ledgerRoot)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, k := range keys {
		if id, _, ok := strings.Cut(strings.TrimPrefix(k, ledgerRoot), "/"); ok && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out, nil
}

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

// ownsSplit reports whether the live value is backed by a confirmed write.
func ownsSplit(written map[string][]string, name string, live []string) bool {
	value, ok := written[name]
	return ok && len(live) != 0 && eqSet(value, live)
}

// unresolvedSplit preserves evidence of matching writes with unknown outcomes.
// A matching intent alone cannot distinguish our write from an operator's.
func unresolvedSplit(live, written map[string][]string, pending Pending) map[string][]string {
	unresolved := map[string][]string{}
	for name, value := range pending.Set {
		if cur, ok := live[name]; ok && eqSet(cur, value) && !ownsSplit(written, name, cur) {
			unresolved[name] = value
		}
	}
	return unresolved
}

func savePending(ctx context.Context, box Box, p Pending, existed bool) error {
	if len(p.Set) != 0 || len(p.Del) != 0 {
		return saveJSON(ctx, box, keyPending, p)
	}
	if existed {
		return box.Delete(ctx, keyPending)
	}
	return nil
}

// SyncSplit makes the names we own match want (name to resolvers).
// On an incomplete inventory, known names alone may be deleted.
func SyncSplit(ctx context.Context, api SplitAPI, tok string, box Box, want map[string][]string, known map[string]bool) (SplitResult, error) {
	var res SplitResult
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
	unresolved := unresolvedSplit(read, written, pend)
	set := map[string][]string{}
	var del []string
	next := map[string][]string{}
	for name, value := range want {
		cur, exists := read[name]
		switch {
		case !exists:
			set[name] = value
		case ownsSplit(written, name, cur) && eqSet(cur, value):
			next[name] = value
		case ownsSplit(written, name, cur):
			set[name] = value
		default:
			res.Foreign = append(res.Foreign, name)
		}
	}
	for name, value := range written {
		if _, wanted := want[name]; wanted {
			continue
		}
		if known != nil && !known[name] {
			next[name] = value
			continue
		}
		if cur, exists := read[name]; exists && ownsSplit(written, name, cur) {
			del = append(del, name)
		}
	}
	sort.Strings(res.Foreign)
	sort.Strings(del)
	if len(set) == 0 && len(del) == 0 {
		if err := saveIfChanged(ctx, box, written, next); err != nil {
			return res, err
		}
		if len(pend.Del) == 0 && maps.EqualFunc(pend.Set, unresolved, eqSet) && len(unresolved) != 0 {
			return res, nil
		}
		return res, savePending(ctx, box, Pending{Set: unresolved}, hasPend)
	}

	intent := Pending{Set: maps.Clone(unresolved), Del: del}
	for name, value := range set {
		intent.Set[name] = value
		next[name] = value
	}
	if err := savePending(ctx, box, intent, hasPend); err != nil {
		return res, err
	}
	if err := api.PatchSplit(ctx, tok, set, del); err != nil {
		var ae *APIError
		if errors.As(err, &ae) && ae.Status >= 400 && ae.Status < 500 {
			// A refusal leaves earlier ambiguous writes unresolved.
			_ = savePending(ctx, box, Pending{Set: unresolved}, true)
		}
		return res, err
	}
	res.Wrote = true
	if err := saveJSON(ctx, box, keyWritten, next); err != nil {
		return res, err
	}
	return res, savePending(ctx, box, Pending{Set: unresolved}, true)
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

var errUnverifiedSplit = errors.New("split DNS entries with unconfirmed writes need review")

// CleanupSplit removes entries that still match confirmed writes. Matching
// unconfirmed writes stay in the ledger for operator review.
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
	for name, cur := range read {
		if ownsSplit(written, name, cur) {
			del = append(del, name)
		}
	}
	sort.Strings(del)
	if len(del) > 0 {
		if err := api.PatchSplit(ctx, tok, nil, del); err != nil {
			return err
		}
	}
	if len(unresolvedSplit(read, written, pend)) > 0 {
		return errUnverifiedSplit
	}
	if err := box.Delete(ctx, keyWritten); err != nil {
		return &bookErr{err}
	}
	if err := box.Delete(ctx, keyPending); err != nil {
		return &bookErr{err}
	}
	return nil
}
