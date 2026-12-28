package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// volVerdict is what is wrong with a volume's data, kept in a settings row
// per volume. Rev changes on every write, so a job can tell its record from a
// newer one.
type volVerdict struct {
	State      volState  `json:"state"`
	Rev        string    `json:"rev"`
	Since      time.Time `json:"since"`
	Dump       bool      `json:"dump,omitempty"`
	FromBackup bool      `json:"from_backup,omitempty"`
	Wipe       bool      `json:"wipe,omitempty"` // a wipe did it, not a restore
}

type volState string

const (
	volWaiting    volState = "waiting"
	volWriting    volState = "writing"
	volIncomplete volState = "incomplete"
)

func (s volState) known() bool {
	return s == volWaiting || s == volWriting || s == volIncomplete
}

const (
	volVerdictKey = "volverdict."
	badBackupKey  = "badbackup."
)

var errVolVerdict = errors.New("volume verdict unreadable")

// getVolVerdict answers (record, found, error). A row that cannot be parsed
// is an error, never "no record".
func getVolVerdict(ctx context.Context, s store.SettingStore, volID string) (volVerdict, bool, error) {
	v, ok, err := s.Get(ctx, volVerdictKey+volID)
	if err != nil || !ok {
		return volVerdict{}, false, err
	}
	var r volVerdict
	if err := json.Unmarshal([]byte(v), &r); err != nil {
		return volVerdict{}, false, fmt.Errorf("volume %s: %w: %w", volID, errVolVerdict, err)
	}
	if !r.State.known() || r.Rev == "" {
		return volVerdict{}, false, fmt.Errorf("volume %s: %w: unknown state or no rev", volID, errVolVerdict)
	}
	return r, true, nil
}

// setVolVerdict writes r with a fresh rev on every call and returns what it
// wrote. A zero Since becomes now.
func setVolVerdict(ctx context.Context, s store.SettingStore, volID string, r volVerdict) (volVerdict, error) {
	if !r.State.known() {
		return volVerdict{}, fmt.Errorf("volume %s: %w: unknown state", volID, errVolVerdict)
	}
	r.Rev = uuid.NewString()
	if r.Since.IsZero() {
		r.Since = time.Now()
	}
	r.Since = r.Since.UTC()
	b, err := json.Marshal(r)
	if err != nil {
		return volVerdict{}, err
	}
	return r, s.Set(ctx, volVerdictKey+volID, string(b))
}

func clearVolVerdict(ctx context.Context, s store.SettingStore, volID string) error {
	return s.Delete(ctx, volVerdictKey+volID)
}

// clearVolVerdictIf clears the record only while its rev is still rev, and
// says whether it did. The caller runs it inside a store.Tx.
func clearVolVerdictIf(ctx context.Context, s store.SettingStore, volID, rev string) (bool, error) {
	r, ok, err := getVolVerdict(ctx, s, volID)
	if err != nil || !ok || r.Rev != rev {
		return false, err
	}
	return true, clearVolVerdict(ctx, s, volID)
}

// exchangeVolVerdicts swaps the records of two volumes. Each moved record
// keeps its since and gets a fresh rev.
func exchangeVolVerdicts(ctx context.Context, s store.SettingStore, a, b string) error {
	ra, hasA, err := getVolVerdict(ctx, s, a)
	if err != nil {
		return err
	}
	rb, hasB, err := getVolVerdict(ctx, s, b)
	if err != nil {
		return err
	}
	if err := moveVolVerdict(ctx, s, a, rb, hasB); err != nil {
		return err
	}
	return moveVolVerdict(ctx, s, b, ra, hasA)
}

// copyVolVerdict makes to's record the same as from's, or clears to when from
// has none.
func copyVolVerdict(ctx context.Context, s store.SettingStore, from, to string) error {
	r, has, err := getVolVerdict(ctx, s, from)
	if err != nil {
		return err
	}
	return moveVolVerdict(ctx, s, to, r, has)
}

// moveVolVerdict writes r to volID when has, and clears volID otherwise.
func moveVolVerdict(ctx context.Context, s store.SettingStore, volID string, r volVerdict, has bool) error {
	if !has {
		return clearVolVerdict(ctx, s, volID)
	}
	_, err := setVolVerdict(ctx, s, volID, r)
	return err
}

// markBadBackup says a backup run was taken while its volume had a record.
func markBadBackup(ctx context.Context, s store.SettingStore, runID string) error {
	return s.Set(ctx, badBackupKey+runID, time.Now().UTC().Format(time.RFC3339))
}

func isBadBackup(ctx context.Context, s store.SettingStore, runID string) (bool, error) {
	_, ok, err := s.Get(ctx, badBackupKey+runID)
	return ok, err
}
