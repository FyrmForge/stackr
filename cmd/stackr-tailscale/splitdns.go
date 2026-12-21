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
	Foreign     []string // names held by someone else, left alone
	Withdrawals []string // unresolved rules that need review
	Wrote       bool
	unowned     map[string][]string // live rules outside the desired set and our ledger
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

// retainLiveOwnership drops stale claims even when the panel inventory is
// incomplete. Save the loss before a later write or cleanup can fail.
func retainLiveOwnership(ctx context.Context, box Box, written, live map[string][]string) error {
	before := len(written)
	for name := range written {
		if !ownsSplit(written, name, live[name]) {
			delete(written, name)
		}
	}
	if len(written) == before {
		return nil
	}
	return saveJSON(ctx, box, keyWritten, written)
}

// readSplitLedger reads both keys before modifying either one.
func readSplitLedger(ctx context.Context, box Box) (map[string][]string, Pending, bool, error) {
	written, _, err := loadJSON[map[string][]string](ctx, box, keyWritten)
	if err != nil {
		return nil, Pending{}, false, err
	}
	p, found, err := loadJSON[Pending](ctx, box, keyPending)
	return written, p, found, err
}

func (p Pending) empty() bool { return len(p.Set) == 0 && len(p.Del) == 0 }

// unresolvedSplit runs after stale ownership is removed. A pending delete
// matching a confirmed value might be an identical replacement. Keep the
// evidence, but never retry or update that rule without a decision.
func unresolvedSplit(live, written map[string][]string, p Pending) Pending {
	left := Pending{Set: map[string][]string{}}
	for name, value := range p.Set {
		if cur, ok := live[name]; ok && eqSet(cur, value) && !ownsSplit(written, name, cur) {
			left.Set[name] = value
		}
	}
	for _, name := range p.Del {
		if written[name] != nil {
			left.Del = append(left.Del, name)
		}
	}
	slices.Sort(left.Del)
	left.Del = slices.Compact(left.Del)
	return left
}

func savePending(ctx context.Context, box Box, p Pending, existed bool) error {
	if !p.empty() {
		return saveJSON(ctx, box, keyPending, p)
	}
	if existed {
		return box.Delete(ctx, keyPending)
	}
	return nil
}

// patchSplit journals the entire mixed batch before sending it. The caller
// clears settled intents only after the new ownership list is durable.
func patchSplit(ctx context.Context, api SplitAPI, tok string, box Box, left Pending, set map[string][]string, del []string, next map[string][]string) (bool, error) {
	intent := Pending{Set: maps.Clone(left.Set), Del: append(slices.Clone(left.Del), del...)}
	maps.Copy(intent.Set, set)
	slices.Sort(intent.Del)
	if err := saveJSON(ctx, box, keyPending, intent); err != nil {
		return false, err
	}
	if err := api.PatchSplit(ctx, tok, set, del); err != nil {
		var ae *APIError
		// A denied or rate-limited request can be retried. Keep ambiguous outcomes journaled.
		if errors.As(err, &ae) && (ae.Status == 401 || ae.Status == 403 || ae.Status == 429) {
			if restoreErr := savePending(ctx, box, left, true); restoreErr != nil {
				return false, errors.Join(err, restoreErr)
			}
		}
		return false, err
	}
	return true, saveJSON(ctx, box, keyWritten, next)
}

// SyncSplit makes the names we own match want (name to resolvers).
// On an incomplete inventory, known names alone may be deleted.
func SyncSplit(ctx context.Context, api SplitAPI, tok string, box Box, want map[string][]string, known map[string]bool) (SplitResult, error) {
	var res SplitResult
	read, err := api.GetSplit(ctx, tok)
	if err != nil {
		return res, err
	}
	written, pend, hasPend, err := readSplitLedger(ctx, box)
	if err != nil {
		return res, err
	}
	if err := retainLiveOwnership(ctx, box, written, read); err != nil {
		return res, err
	}
	left := unresolvedSplit(read, written, pend)
	res.Withdrawals = slices.Clone(left.Del)
	// A lost create or an edited rule can still direct queries here.
	// Neither grants permission to change the live rule.
	res.unowned = map[string][]string{}
	for name, live := range read {
		if _, wanted := want[name]; wanted || written[name] != nil || (known != nil && !known[name]) {
			continue
		}
		if left.Set[name] != nil {
			res.Withdrawals = append(res.Withdrawals, name)
		} else {
			res.unowned[name] = live
		}
	}
	slices.Sort(res.Withdrawals)
	set := map[string][]string{}
	var del []string
	next := map[string][]string{}
	for _, name := range left.Del {
		next[name] = written[name]
	}
	for name, value := range want {
		if _, blocked := next[name]; blocked {
			continue
		}
		cur, exists := read[name]
		switch {
		case !exists:
			set[name] = value
		case written[name] == nil:
			res.Foreign = append(res.Foreign, name)
		case eqSet(cur, value):
			next[name] = value
		default:
			set[name] = value
		}
	}
	for name, value := range written {
		if _, wanted := want[name]; wanted {
			continue
		}
		if _, blocked := next[name]; blocked {
			continue
		}
		if known != nil && !known[name] {
			next[name] = value
			continue
		}
		del = append(del, name)
	}
	slices.Sort(res.Foreign)
	slices.Sort(del)
	if len(set) == 0 && len(del) == 0 {
		if slices.Equal(pend.Del, left.Del) && maps.EqualFunc(pend.Set, left.Set, eqSet) && !left.empty() {
			return res, nil
		}
		return res, savePending(ctx, box, left, hasPend)
	}
	maps.Copy(next, set)
	res.Wrote, err = patchSplit(ctx, api, tok, box, left, set, del, next)
	if err != nil {
		// Even without a readable cache, the ledger and live rule showed
		// which answers to keep until deletion succeeds.
		if !res.Wrote {
			res.Withdrawals = append(res.Withdrawals, del...)
			slices.Sort(res.Withdrawals)
		}
		return res, err
	}
	return res, savePending(ctx, box, left, true)
}

// bookErr is a failure of our own bookkeeping (the written and pending keys)
// after the tailnet was already cleaned: nothing is left in the tailnet.
type bookErr struct{ err error }

func (e *bookErr) Error() string { return e.err.Error() }
func (e *bookErr) Unwrap() error { return e.err }

var errUnverifiedSplit = errors.New("split DNS entries with unconfirmed writes need review")

// CleanupSplit removes verified entries even when other names need review.
func CleanupSplit(ctx context.Context, api SplitAPI, tok string, box Box) error {
	return cleanupSplitLedger(ctx, api, tok, box, false)
}

func cleanupSplitLedger(ctx context.Context, api SplitAPI, tok string, box Box, strict bool) error {
	written, pend, hasPend, err := readSplitLedger(ctx, box)
	if err != nil {
		return errors.Join(errUnverifiedSplit, err)
	}
	live, err := api.GetSplit(ctx, tok)
	if err != nil {
		return err
	}
	if err := retainLiveOwnership(ctx, box, written, live); err != nil {
		return err
	}
	left := unresolvedSplit(live, written, pend)
	if strict && !left.empty() {
		if !slices.Equal(pend.Del, left.Del) || !maps.EqualFunc(pend.Set, left.Set, eqSet) {
			if err := savePending(ctx, box, left, hasPend); err != nil {
				return err
			}
		}
		return errUnverifiedSplit
	}
	next := map[string][]string{}
	for _, name := range left.Del {
		next[name] = written[name]
	}
	var del []string
	for name := range written {
		if _, blocked := next[name]; !blocked {
			del = append(del, name)
		}
	}
	slices.Sort(del)
	if len(del) > 0 {
		if _, err := patchSplit(ctx, api, tok, box, left, nil, del, next); err != nil {
			return err
		}
		hasPend = true
	}
	if !left.empty() {
		if err := savePending(ctx, box, left, hasPend); err != nil {
			return err
		}
		return errUnverifiedSplit
	}
	// All deletions were confirmed and ownership is already retired. Clear
	// pending first so an old delete cannot attach to a future new write.
	if err := box.Delete(ctx, keyPending); err != nil {
		return &bookErr{err}
	}
	if err := box.Delete(ctx, keyWritten); err != nil {
		return &bookErr{err}
	}
	return nil
}
