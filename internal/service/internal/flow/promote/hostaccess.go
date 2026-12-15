package promote

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// checkHostAccess compares the per tile elevated access lines the plan would
// run with against the stack's approved host_grants row; what the row lacks
// is a blocker Apply turns into errs.NeedsApproval.
func (f *Flow) checkHostAccess(ctx context.Context, p *Plan, w *work) error {
	if w.re == nil || f.D.HostGrants == nil {
		return nil
	}
	var rows []store.Tile
	for _, name := range slices.Sorted(maps.Keys(w.re.Tiles)) {
		rows = append(rows, toRow(name, w.re.Tiles[name], w.st, w.e))
	}
	have, err := f.D.HostGrants.Of(ctx, w.st.ID)
	if err != nil {
		return err
	}
	want, _ := f.D.PinnedHostSet(ctx, w.st, rows...) // a share that does not resolve keeps its bare line; the deploy reports it
	// Loosening a server or org rule asks as well, over the file's own stack
	// and env rungs; a PR env skips the ask (it runs with the tighter value).
	if w.e.Type != environment.Ephemeral {
		stackBlob, envBlob := w.st.Settings, w.e.Settings
		if w.stackBlob != nil {
			stackBlob = *w.stackBlob
		}
		if w.envBlob != "" {
			envBlob = w.envBlob
		}
		lv, err := f.D.Levels(ctx, w.st, stackBlob, envBlob)
		if err != nil {
			return err
		}
		through, err := f.D.Settings.Get(ctx, "sites_through")
		if err != nil {
			return err
		}
		for _, r := range rows {
			want = want.Union(deploy.WidenSet(r, w.wants[r.Slug], through, lv...)).
				Union(f.D.FwdAuthSet(ctx, r, w.wants[r.Slug]))
		}
	}
	if m := want.Missing(have); len(m) > 0 {
		p.block("%s", hostgrant.Text(m))
	}
	return nil
}

// dropGrantTiles: a PR env never gets elevated access, so a tile of it that
// needs a grant is left out of the plan, with a note, not parked.
func (f *Flow) dropGrantTiles(p *Plan, w *work, log io.Writer) {
	if w.e.Type != environment.Ephemeral {
		return
	}
	tiles := maps.Clone(w.re.Tiles)
	for _, name := range slices.Sorted(maps.Keys(tiles)) {
		if len(deploy.HostSet(toRow(name, tiles[name], w.st, w.e)).Lines) == 0 {
			continue
		}
		delete(tiles, name)
		msg := fmt.Sprintf("tile %s needs elevated host access; PR envs never get it, so it is skipped in %s", name, w.e.Slug)
		p.Warnings = append(p.Warnings, msg)
		logf(log, "%s\n", msg)
	}
	w.re.Tiles = tiles
}

// OnlyHostAccess is a plan whose one blocker is elevated access: promoting it
// queues a job that parks on an admin, so it is not a refusal.
func (p *Plan) OnlyHostAccess() bool {
	return len(p.Blockers) == 1 && strings.HasPrefix(p.Blockers[0], hostgrant.Prefix)
}

// needsApproval is Apply's answer to a plan whose only blocker is host
// access: the job parks on an admin instead of failing. Any other blocker
// beside it is a plain Conflict, since approval would not unblock the plan.
func needsApproval(p *Plan, st store.Stack) error {
	if !p.OnlyHostAccess() {
		return nil
	}
	return errs.NeedsApproval{Stack: st.ID, What: p.Blockers[0]}
}
