package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// The direct approval flow is gone: a row that says direct is direct. This is
// the one boot step that closes it out. Migration 040 leaves the marker; the
// step lists the rows the old flow held, strips the retired asks from parked
// jobs, and deletes the marker once the scan read everything and the problem
// is saved. Delete this file once every install has run it.

const (
	directRetiredKey  = "upgrade.direct_retired"
	directOpenProblem = "upgrade.direct_open"
	directPerm        = "direct:" // the retired grant perm, frozen here
	directListMax     = 5
)

// bootDirectRetired runs before the job queue starts. Best effort: a failed
// step keeps the marker and runs again at the next boot.
func (o *Orchestrator) bootDirectRetired(ctx context.Context) {
	if _, ok, err := o.store.Settings.Get(ctx, directRetiredKey); err != nil || !ok {
		return
	}
	held, err := o.heldDirectRows(ctx)
	if err != nil {
		slog.Warn("upgrade: direct rows not read", "err", err.Error())
		return
	}
	if len(held) > 0 {
		what := "addresses that said direct now answer"
		if len(held) == 1 {
			what = "address that said direct now answers"
		}
		msg := fmt.Sprintf("%d %s direct visits: %s", len(held), what, strings.Join(held[:min(len(held), directListMax)], ", "))
		if len(held) > directListMax {
			msg += fmt.Sprintf(" and %d more", len(held)-directListMax)
		}
		key := "alert." + directOpenProblem
		o.openProblem(ctx, key, SevWarning, msg+".")
		if !o.hasProblem(ctx, key) {
			slog.Warn("upgrade: direct problem not saved, kept for the next boot")
			return
		}
	}
	if err := o.stripDirectAsks(ctx); err != nil {
		slog.Warn("upgrade: parked direct asks not stripped", "err", err.Error())
		return
	}
	_ = o.store.Settings.Delete(ctx, directRetiredKey)
}

// heldDirectRows is a frozen copy of the retired hold logic: with sites_through
// at proxy, the rows that said direct while the stack's grant lacked their
// "<slug> direct:<host><path>" line (a PR env holds no grants, so all of its
// direct rows were held). It reads the raw grant row, which reads now skip.
func (o *Orchestrator) heldDirectRows(ctx context.Context) ([]string, error) {
	through, err := o.settings.Get(ctx, "sites_through")
	if err != nil || through != domain.ThroughProxy {
		return nil, err
	}
	ds, err := o.domains.List(ctx)
	if err != nil {
		return nil, err
	}
	grants := map[string][]string{} // stack id -> raw lines
	var held []string
	for _, d := range ds {
		if x, err := domain.ExtrasOf(d); err != nil || x.Through != domain.ThroughDirect {
			continue
		}
		// a row that is gone has nothing to hold; a failed read must not hide one
		t, err := o.tiles.Get(ctx, d.TileID)
		if errors.Is(err, errs.ErrNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		e, err := o.envs.Get(ctx, t.EnvironmentID)
		if errors.Is(err, errs.ErrNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		if e.Type != environment.Ephemeral {
			ls, ok := grants[t.StackID]
			if !ok {
				if g, err := o.hostgrant.Row(ctx, t.StackID); err == nil {
					ls = strings.Split(g.Lines, "\n")
				} else if !errors.Is(err, errs.ErrNotFound) {
					return nil, err
				}
				grants[t.StackID] = ls
			}
			if slices.Contains(ls, hostgrant.Line(t.Slug, directPerm+strings.ToLower(d.Host)+d.Path)) {
				continue
			}
		}
		held = append(held, d.Host+d.Path)
	}
	slices.Sort(held)
	return slices.Compact(held), nil
}

// stripDirectAsks drops the retired direct: lines from every parked host
// access ask. A job left with nothing is requeued; a mixed one keeps its
// internet and host-mount lines and stays parked.
func (o *Orchestrator) stripDirectAsks(ctx context.Context) error {
	waiting, err := o.jobRows.List(ctx, job.Waiting)
	if err != nil {
		return err
	}
	for _, j := range waiting {
		var p struct {
			HostAccess *hostAccess `json:"host_access"`
		}
		_ = json.Unmarshal([]byte(j.Payload), &p)
		what := ""
		switch {
		case p.HostAccess != nil:
			what = p.HostAccess.What
		case j.WaitingParam != nil:
			what = *j.WaitingParam // parked on the same text through a dependency
		}
		ask, ok := hostgrant.Parse(what)
		if !ok {
			continue
		}
		var keep []string
		for _, l := range ask.Lines {
			if _, perm := hostgrant.Split(l); !strings.HasPrefix(perm, directPerm) {
				keep = append(keep, l)
			}
		}
		if len(keep) == len(ask.Lines) {
			continue
		}
		if len(keep) == 0 {
			j.Payload = withApproval(j.Payload, nil)
			j.WaitingParam = nil
		} else {
			text := hostgrant.Text(keep)
			if p.HostAccess != nil {
				j.Payload = withApproval(j.Payload, &errs.NeedsApproval{Stack: p.HostAccess.Stack, What: text})
			}
			j.WaitingParam = &text
		}
		// payload, wait state and requeue land together: a cut half way would
		// leave a waiting job with no ask the next boot could recognise
		if err := o.store.Tx(ctx, func(tx store.Tx) error {
			if err := tx.Jobs.Update(ctx, j); err != nil {
				return err
			}
			if len(keep) == 0 {
				return tx.Jobs.RequeueIfWaiting(ctx, j.ID)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}
