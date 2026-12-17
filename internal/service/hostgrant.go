package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// HostGrant is the elevated access a server admin approved for a stack, one
// "<tile-slug> <perm>" line each (hostgrant.Line): "web host:/a:/b[:ro]",
// "web device:/dev/x", "web privileged", "web lan:10.0.0.5:80", "web port:8080",
// "web network:host". Pending is what its waiting jobs ask for and are not
// yet granted.
type HostGrant struct {
	StackID    string    `json:"stack_id"`
	Granted    bool      `json:"granted"` // false: no row, nothing approved
	Lines      []string  `json:"lines"`
	ApprovedBy string    `json:"approved_by"`
	CreatedAt  time.Time `json:"created_at"`
	Pending    []string  `json:"pending"`
}

// hostAccess is the part of a job payload that says what it waits on.
type hostAccess struct {
	Stack string `json:"stack"`
	What  string `json:"what"`
}

// withApproval records on the job payload the host access the job parks on,
// or (n nil) clears it so a job that later parks on something else is not
// mistaken for one. Every other key stays.
func withApproval(payload string, n *errs.NeedsApproval) string {
	var m map[string]any
	if json.Unmarshal([]byte(payload), &m) != nil || m == nil {
		m = map[string]any{}
	}
	if n == nil {
		delete(m, "host_access")
	} else {
		m["host_access"] = hostAccess{Stack: n.Stack, What: n.What}
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// parkOnApproval keeps the job payload in step with how the handler ended:
// a NeedsApproval stores its ask there (ApproveHostGrant reads it), any
// other end clears an old one. When a server admin asked for the job, the
// ask is granted on the spot in their name; the park then clears on the
// runner's next poll, as the grant covers it.
func (o *Orchestrator) parkOnApproval(ctx context.Context, r *jobs.Run, err error) error {
	if n, ok := errs.IsNeedsApproval(err); ok {
		r.Job.Payload = withApproval(r.Job.Payload, &n)
		ask, ok := hostgrant.Parse(n.What)
		if ok && strings.Contains(r.Job.Payload, `"cascade":true`) {
			// A cascade (an admin's server setting redeploying every org) never
			// approves a widening the admin did not look at: the ask stays pending.
			ok = !slices.ContainsFunc(ask.Lines, func(l string) bool {
				_, p := hostgrant.Split(l)
				return p == hostgrant.InternetOpen || strings.HasPrefix(p, hostgrant.FwdAuth)
			})
		}
		// The ask a refused move leaves is for an admin to approve on purpose.
		if ok && r.Job.Kind != string(kindAccessAsk) && o.adminActor(ctx, r.Job.ActorID, r.Job.ActorKeyID) {
			if gerr := o.grantLines(ctx, n.Stack, r.Job.ActorID, ask); gerr != nil {
				slog.Error("auto-approve host access", "stack", n.Stack, "error", gerr.Error())
			} else {
				n.Granted = true
				err = n // the job log says it was approved, not that it waits
			}
		}
	} else if strings.Contains(r.Job.Payload, `"host_access"`) {
		r.Job.Payload = withApproval(r.Job.Payload, nil)
	}
	return err
}

// asks are the waiting jobs parked on host access for the stack, with what
// each wants. A job parked on the same text through a dependency counts too.
func (o *Orchestrator) asks(ctx context.Context, stackID string) (jobs []Job, what []string, err error) {
	waiting, err := o.jobRows.List(ctx, job.Waiting)
	if err != nil {
		return nil, nil, err
	}
	for _, j := range waiting {
		var p struct {
			HostAccess *hostAccess `json:"host_access"`
		}
		if json.Unmarshal([]byte(j.Payload), &p) == nil && p.HostAccess != nil && p.HostAccess.Stack == stackID {
			jobs, what = append(jobs, j), append(what, p.HostAccess.What)
		}
	}
	for _, j := range waiting {
		if j.WaitingParam != nil && slices.Contains(what, *j.WaitingParam) && !slices.ContainsFunc(jobs, func(x Job) bool { return x.ID == j.ID }) {
			jobs = append(jobs, j)
		}
	}
	return jobs, what, nil
}

// HostGrant is the stack's host access; no row is an ungranted stack, not an
// error.
func (o *Orchestrator) HostGrant(ctx context.Context, stackID string) (HostGrant, error) {
	out := HostGrant{StackID: stackID, Lines: []string{}, Pending: []string{}}
	g, err := o.hostgrant.Row(ctx, stackID)
	if err == nil {
		have, _ := o.hostgrant.Of(ctx, stackID)
		out.Granted, out.Lines = true, have.Lines
		out.ApprovedBy, out.CreatedAt = g.ApprovedBy, g.CreatedAt
	} else if _, err = o.stacks.Get(ctx, stackID); err != nil {
		return out, err
	}
	js, what, err := o.asks(ctx, stackID)
	// Jobs asking for different addresses of one tile, host and port (the DNS
	// answer changed between them): only the newest job's line is shown, and
	// what the admin approves is exactly that. The others are requeued by the
	// approval and ask again by themselves if they still differ.
	order := make([]int, len(what))
	for i := range order {
		order[i] = len(order) - 1 - i // asks lists oldest first: on a tie the later one is newer
	}
	slices.SortStableFunc(order, func(a, b int) int { return js[b].CreatedAt.Compare(js[a].CreatedAt) })
	fwdShown := map[string]string{}
	for _, i := range order {
		s, ok := hostgrant.Parse(what[i])
		if !ok {
			continue
		}
		for _, l := range s.Missing(hostgrant.Set{Lines: out.Lines}) {
			if k, ok := fwdKey(l); ok {
				if shown, dup := fwdShown[k]; dup && shown != l {
					continue
				}
				fwdShown[k] = l
			}
			out.Pending = append(out.Pending, l)
		}
	}
	slices.Sort(out.Pending)
	out.Pending = slices.Compact(out.Pending)
	return out, err
}

// fwdKey is the tile, host and port of a forward auth line: its address is
// not part of it.
func fwdKey(line string) (string, bool) {
	slug, p := hostgrant.Split(line)
	f, ok := hostgrant.ParseFwd(p)
	return slug + "\x00" + f.Host + "\x00" + f.Port, ok
}

// RenameCutsSite says whether renaming t would take a site offline: one of
// its own domains has a forward auth host and port that t's approval covers
// now, and a new name loses that approval until an admin gives it again. Not
// in a preview env; the same-org name check is left out, see TileFwdChecks.
func (o *Orchestrator) RenameCutsSite(ctx context.Context, t Tile) (bool, error) {
	cs, err := o.deploy.TileFwdChecks(ctx, t.ID)
	return len(cs) > 0, err
}

// HostGrantOf is HostGrant as the tile's own screens show it: a tile in a
// preview env never uses a forward auth approval (it gets no LAN access), so
// those lines and asks are left out.
func (o *Orchestrator) HostGrantOf(ctx context.Context, t Tile) (HostGrant, error) {
	g, err := o.HostGrant(ctx, t.StackID)
	if err != nil {
		return g, err
	}
	if e, err := o.envs.Get(ctx, t.EnvironmentID); err == nil && e.Type == environment.Ephemeral {
		isFwd := func(l string) bool { _, p := hostgrant.Split(l); return strings.HasPrefix(p, hostgrant.FwdAuth) }
		g.Lines = slices.DeleteFunc(g.Lines, isFwd)
		g.Pending = slices.DeleteFunc(g.Pending, isFwd)
	}
	return g, nil
}

// ApproveHostGrant (server admin) grants the stack what its waiting jobs ask
// for, adding to what it already has, and requeues those jobs. shown is the
// pending set the admin was shown (HostGrant.Pending); when the current one
// differs, nothing is granted and it is a Conflict, so an ask parked after
// the look is never approved unseen. grant narrows it: empty is all of
// shown, else the subset to approve (a line that was not asked is refused).
// A job whose ask is not fully granted parks again with the remainder.
// Nothing waiting is a Conflict too.
func (o *Orchestrator) ApproveHostGrant(ctx context.Context, stackID, userID string, shown, grant []string) (HostGrant, error) {
	g, err := o.HostGrant(ctx, stackID)
	if err != nil {
		return HostGrant{}, err
	}
	if len(g.Pending) == 0 {
		return HostGrant{}, errs.Conflictf("no job waits on elevated access for this stack")
	}
	if !slices.Equal(g.Pending, slices.Compact(slices.Sorted(slices.Values(shown)))) {
		return HostGrant{}, errs.Conflictf("the ask changed; review it again")
	}
	ask := hostgrant.Set{Lines: g.Pending}
	if len(grant) > 0 {
		for _, l := range grant {
			if !slices.Contains(g.Pending, l) {
				return HostGrant{}, errs.Invalidf("grant", "%q was not asked for", l)
			}
		}
		ask = hostgrant.Set{Lines: grant}.Norm()
		// A tile's source line goes with any of its lines: access granted
		// to an image nobody approved would never cover the deploy.
		for _, l := range g.Pending {
			if slug, perm := hostgrant.Split(l); strings.HasPrefix(perm, hostgrant.Source) && len(ask.ForTile(slug).Lines) > 0 {
				ask.Lines = append(ask.Lines, l)
			}
		}
		ask = ask.Norm()
	}
	if err := o.grantLines(ctx, stackID, userID, ask); err != nil {
		return HostGrant{}, err
	}
	waiting, _, err := o.asks(ctx, stackID)
	if err != nil {
		return HostGrant{}, err
	}
	for _, j := range waiting {
		if err := o.jobRows.Requeue(ctx, j); err != nil {
			return HostGrant{}, err
		}
	}
	return o.HostGrant(ctx, stackID)
}

// grantLines adds ask to the stack's grant in userID's name and logs it.
func (o *Orchestrator) grantLines(ctx context.Context, stackID, userID string, ask hostgrant.Set) error {
	err := o.store.Tx(ctx, func(tx store.Tx) error {
		if _, err := hostgrant.New(tx.HostGrants).Approve(ctx, stackID, userID, ask); err != nil {
			return err
		}
		return audit(tx).Append(ctx, securitylog.Event{
			Action: securitylog.GrantApprove, ActorID: userID, TargetKind: "stack", TargetID: stackID,
			Detail: strings.Join(ask.Lines, "\n"),
		})
	})
	if err == nil {
		_ = o.grantTook(ctx) // a loosening: the next sync repairs a failed push
	}
	return err
}

// grantTook pushes what a grant or a revoke changes: the host rules (lan and
// internet lines) and the proxy (direct domains), now and not at the next
// deploy. The proxy sync error is returned (and logged): the grant change
// stays stored and the next sync repairs it, but a tightening caller must not
// report success while the proxy still serves the old rules.
func (o *Orchestrator) grantTook(ctx context.Context) error {
	o.rerouteVIPsAsync(ctx)
	if err := o.sync.Sync(ctx); err != nil {
		slog.Warn("proxy sync after a grant change", "error", err.Error())
		return fmt.Errorf("the grant changed but the proxy was not updated: %w", err)
	}
	return nil
}

// adminActor reports whether the user (and API key, "" for a session) is a
// live server admin acting for themself: a key bound to an org, a stack or
// a ceiling below admin is not.
func (o *Orchestrator) adminActor(ctx context.Context, userID, keyID string) bool {
	if userID == "" {
		return false
	}
	u, err := o.users.Get(ctx, userID)
	if err != nil || !u.Admin() || !u.Active {
		return false
	}
	if keyID == "" {
		return true
	}
	k, err := o.users.KeyOf(ctx, keyID)
	return err == nil && k.OrgID == nil && k.StackID == nil && (k.Level == "" || k.Level == "admin")
}

// RevokeHostGrant (server admin) removes one tile's lines from the stack's
// grant, or the whole grant when tileSlug is "". Running tiles stay up; the
// next deploy or promote that needs the access parks again. actorID is the
// admin revoking, for the security log.
func (o *Orchestrator) RevokeHostGrant(ctx context.Context, stackID, tileSlug, actorID string) error {
	ts, err := o.tiles.ListByStack(ctx, stackID)
	if err != nil {
		return err
	}
	before, err := o.closedMap(ctx, ts)
	if err != nil {
		return err
	}
	err = o.store.Tx(ctx, func(tx store.Tx) error {
		if err := hostgrant.New(tx.HostGrants).Revoke(ctx, stackID, tileSlug); err != nil {
			return err
		}
		return audit(tx).Append(ctx, securitylog.Event{
			Action: securitylog.GrantRevoke, ActorID: actorID, TargetKind: "stack", TargetID: stackID, Detail: tileSlug,
		})
	})
	if err != nil {
		return err
	}
	// A tile whose effective value is none now is replaced stop-first, so it
	// does not keep its internet until the next deploy.
	var moved []Tile
	for _, t := range ts {
		if c, cerr := o.tileClosed(ctx, t.ID); cerr != nil {
			return errors.Join(cerr, o.grantTook(ctx))
		} else if c && !before[t.ID] {
			moved = append(moved, t)
		}
	}
	return errors.Join(o.grantTook(ctx), o.redeployRunning(ctx, moved)) // cut access now, not at the next deploy
}

// ListHostGrants (server admin) is every stack's grant, with what its waiting
// jobs still ask for; stacks with neither are left out.
func (o *Orchestrator) ListHostGrants(ctx context.Context) ([]HostGrant, error) {
	rows, err := o.hostgrant.All(ctx)
	if err != nil {
		return nil, err
	}
	out := []HostGrant{}
	seen := map[string]bool{}
	for _, r := range rows {
		if o.stackGone(ctx, r.StackID) {
			continue
		}
		g, err := o.HostGrant(ctx, r.StackID)
		if err != nil {
			return nil, err
		}
		out, seen[r.StackID] = append(out, g), true
	}
	waiting, err := o.jobRows.List(ctx, job.Waiting)
	if err != nil {
		return nil, err
	}
	for _, j := range waiting {
		var p struct {
			HostAccess *hostAccess `json:"host_access"`
		}
		if json.Unmarshal([]byte(j.Payload), &p) != nil || p.HostAccess == nil || seen[p.HostAccess.Stack] ||
			o.stackGone(ctx, p.HostAccess.Stack) {
			continue
		}
		g, err := o.HostGrant(ctx, p.HostAccess.Stack)
		if err != nil {
			return nil, err
		}
		out, seen[p.HostAccess.Stack] = append(out, g), true
	}
	return out, nil
}

// HostAddrs are the server's own IPv4 addresses and the panel's, for the
// approve screen's range warnings.
func (o *Orchestrator) HostAddrs() (addrs []string, panel string) {
	as, _ := net.InterfaceAddrs()
	for _, a := range as {
		if p, ok := a.(*net.IPNet); ok && p.IP.To4() != nil {
			addrs = append(addrs, p.IP.String())
		}
	}
	return addrs, o.cfg.PanelBind
}
