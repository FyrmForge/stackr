package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// not under volVerdictKey: a listing of the records would read it as one
const volConvertedKey = "volverdict_converted"

// convertVolVerdicts turns the "data is not whole" marks of old job rows into
// volume records and bad backup marks, once. It runs at boot before any job is
// settled or started. It and the job mark readers it uses can go once no panel
// can upgrade straight from a release that has the job marks.
func (o *Orchestrator) convertVolVerdicts(ctx context.Context) error {
	if _, done, err := o.store.Settings.Get(ctx, volConvertedKey); err != nil || done {
		return err
	}
	js, err := o.store.Jobs.ListByState(ctx) // all of them, newest first
	if err != nil {
		return err
	}
	type row store.Job // drops its UnmarshalJSON, which would take the payload
	type old struct {
		row      `json:"-"` // a payload key must not overwrite a column
		restoreJob
		Restores []string `json:"restores"`
		Half     any      `json:"half_written"` // true, false or the time of a wipe
	}
	// good data in place, app up or not
	good := func(j old) bool { return j.Half == false || j.Half == nil && j.State == job.Done }
	rows, byID, restores := []old{}, map[string]old{}, map[string][]old{}
	for _, j := range js {
		r := old{row: row(j)}
		_ = json.Unmarshal([]byte(j.Payload), &r) // unreadable = no mark
		rows = append(rows, r)
		if j.Kind == string(kindRestore) && r.TargetVolumeID != "" {
			byID[j.ID], restores[r.TargetVolumeID] = r, append(restores[r.TargetVolumeID], r)
		}
	}
	recs, bad := map[string]volVerdict{}, []string{}
	for volID, rs := range restores {
		for _, r := range rs {
			if r.Half == true { // raw: a cut restore is still running here
				recs[volID] = volVerdict{State: volIncomplete, Since: *cmp.Or(r.FinishedAt, new(time.Time)), FromBackup: r.State == job.Done}
			}
			if r.Half != nil || good(r) {
				break
			}
		}
		runs, err := o.store.BackupRuns.ListByVolume(ctx, volID)
		if err != nil {
			return err
		}
		for _, run := range runs {
			half, err := o.jobRows.HalfWrittenAt(ctx, volID, run.CreatedAt)
			if err != nil {
				return err
			}
			if half {
				bad = append(bad, run.ID)
			}
		}
	}

	// a restore that a deploy waits for and that never put its data in place
	started := map[string]bool{} // tiles with a later deploy that ended done
	for _, j := range rows {
		if !slices.Contains([]string{string(kindDeploy), string(kindPromote), string(kindEnvSync)}, j.Kind) || j.State == job.Superseded {
			continue
		}
		open := false
		for _, k := range j.LockSet {
			// a promote or env sync locks its env too, which is no tile
			open, started[k] = open || !started[k] && !strings.HasPrefix(k, "env:"), started[k] || j.State == job.Done
		}
		if !open || j.State == job.Done {
			continue
		}
		for _, id := range j.Restores {
			r, found := byID[id]
			if !found || r.State == job.Done {
				continue
			}
			vol := restores[r.TargetVolumeID]
			newer := vol[:slices.IndexFunc(vol, func(n old) bool { return n.ID == id })+1]
			if _, has := recs[r.TargetVolumeID]; has || slices.ContainsFunc(newer, good) {
				continue // incomplete wins
			}
			run, err := o.store.BackupRuns.Get(ctx, r.RunID)
			if err != nil && !errors.Is(err, errs.ErrNotFound) {
				return err
			}
			// the suffix is enough: only an instance has a dump
			recs[r.TargetVolumeID] = volVerdict{State: volWaiting, Since: *cmp.Or(r.FinishedAt, new(time.Time)), Dump: strings.HasSuffix(run.ObjectKey, ".sql.gz.age")}
		}
	}

	return o.store.Tx(ctx, func(tx store.Tx) error {
		for volID, r := range recs {
			_, has, err := getVolVerdict(ctx, tx.Settings, volID)
			if err == nil && !has {
				_, err = setVolVerdict(ctx, tx.Settings, volID, r)
			}
			if err != nil && !errors.Is(err, errVolVerdict) { // a broken record refuses its volume already
				return err
			}
		}
		for _, runID := range bad {
			if err := markBadBackup(ctx, tx.Settings, runID); err != nil {
				return err
			}
		}
		return tx.Settings.Set(ctx, volConvertedKey, time.Now().UTC().Format(time.RFC3339))
	})
}
