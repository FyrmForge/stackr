package service

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/s3"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// The forward auth watch: a forward auth host's address is approved once and
// the proxy keeps dialling that address (a changed one is a new approval, asked
// for at the next deploy). Two things here need nobody to deploy:
//   - a name that moved off its approved address says so in a problem, so the
//     admin knows the site runs on the old one;
//   - a tile left out because its auth host did not resolve (or answered an
//     address not allowed yet) has nothing that rebuilds it, so the watch
//     pushes once when the host answers again;
//   - old data may hold two approved addresses for one host and port: the
//     build dials the one DNS names (domain.FwdPick), the watch pushes when
//     that one changes, and cuts the others once one address has been the only
//     one named on fwdCutTicks ticks in a row (5 minutes).

// fwdAddrKey is the problem of a tile whose forward auth name moved.
func fwdAddrKey(tileID string) string { return "alert.fwdaddr." + tileID }

// fwdCutTicks is how many ticks in a row (one every 30 s) must name the same
// single approved address before the other approvals of that host and port
// are cut.
const fwdCutTicks = 10

// fwdPin is what the ticks saw of one stack, tile name, host and port that
// holds several approved addresses. In memory: a restart counts again.
type fwdPin struct {
	one    netip.Addr // the only approved address the last tick's answer named, invalid when none or several
	streak int        // ticks in a row that named one
}

// fwdWatcher runs the watch one at a time: a call that arrives during a run
// folds into one more run after it.
type fwdWatcher struct {
	mu      sync.Mutex
	running bool
	again   bool
	recover bool // the folded run is a tick, which may push

	pins map[string]*fwdPin // only the tick's pass touches it, and passes run one at a time
}

// tick is the run every 30 s: it also brings back a tile left out on a
// host that resolves again.
func (w *fwdWatcher) tick(ctx context.Context, o *Orchestrator) { w.run(ctx, o, true) }

// kick is a run after a proxy build (an approval just landed), only while an
// address problem is open: that is the one it can end. Addresses only, it
// never pushes, so a host the build cannot resolve but the watch can never
// makes build and watch feed each other.
func (w *fwdWatcher) kick(ctx context.Context, o *Orchestrator) {
	if rows, err := o.store.Settings.ListPrefix(ctx, problemPrefix+"fwdaddr."); err == nil && len(rows) > 0 {
		w.run(ctx, o, false)
	}
}

func (w *fwdWatcher) run(ctx context.Context, o *Orchestrator, recover bool) {
	w.mu.Lock()
	if w.running {
		w.again, w.recover = true, w.recover || recover
		w.mu.Unlock()
		return
	}
	w.running = true
	w.mu.Unlock()
	o.detach(ctx, func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		for {
			o.fwdWatch(ctx, recover)
			w.mu.Lock()
			if !w.again {
				w.running = false
				w.mu.Unlock()
				return
			}
			w.again, recover, w.recover = false, w.recover, false
			w.mu.Unlock()
		}
	})
}

// fwdWatch is one pass. A failed lookup changes nothing: a name that does
// not answer is not a moved one.
func (o *Orchestrator) fwdWatch(ctx context.Context, recover bool) {
	ctx = o.deploy.FwdCtx(ctx) // one lookup per host for the pass
	checks, err := o.deploy.FwdChecks(ctx)
	if err != nil {
		slog.Warn("forward auth: pins not read", "err", err)
	} else {
		hosts := make([]string, len(checks))
		for i, c := range checks {
			hosts[i] = c.Host
		}
		o.deploy.FwdPrefetch(ctx, hosts)
		moved := map[string]string{} // tile id -> the problem text
		unsure := map[string]bool{}  // a lookup failed
		tiles := map[string]bool{}
		for _, c := range checks {
			tiles[c.TileID] = true
			as := domain.FwdLookup(ctx, c.Host)
			switch {
			case len(as) == 0:
				unsure[c.TileID] = true
			case slices.ContainsFunc(as, func(a netip.Addr) bool { return slices.Contains(c.Approved, a) }):
			case moved[c.TileID] == "":
				moved[c.TileID] = fwdMovedText(c, as)
			}
		}
		for id := range tiles {
			switch {
			case moved[id] != "":
				o.openProblem(ctx, fwdAddrKey(id), SevWarning, o.tileLabel(ctx, id)+moved[id])
			case !unsure[id]:
				o.clearProblem(ctx, fwdAddrKey(id))
			}
		}
		o.sweep(ctx, "fwdaddr.", func(rest string) bool { return tiles[rest] })
		if recover {
			o.fwdPins(ctx, checks)
		}
	}
	if recover {
		o.fwdRecover(ctx)
	}
}

func fwdMovedText(c deploy.FwdCheck, now []netip.Addr) string {
	old := make([]string, len(c.Approved))
	for i, a := range c.Approved {
		old[i] = a.String()
	}
	cur := make([]string, len(now))
	for i, a := range now {
		cur[i] = a.String()
	}
	was, is := strings.Join(old, ", "), strings.Join(cur, ", ")
	dialled := was // with several approved, the build dials one of them
	if a := domain.FwdPick(c.Approved, now, c.Last); a.IsValid() {
		dialled = a.String()
	}
	// Only the advice that applies: a public address is followed once the
	// approval is gone, a private one needs a deploy that approves it.
	todo := "deploy the tile and approve the new address"
	if !slices.ContainsFunc(now, func(a netip.Addr) bool { return !s3.PublicIP(a) }) {
		todo = "revoke the approval"
	}
	cookies := ""
	if c.Plain { // over https the certificate refuses whoever took the address
		cookies = " Visitors' login cookies go to that address."
	}
	return "The forward auth host " + c.Host + " moved from " + was + " to " + is + ". The site still uses " + dialled +
		"." + cookies + " To follow it, " + todo + "."
}

// fwdPins looks after, on every tick, a tile that holds several approved
// addresses for one host and port (old data). It never cuts on one answer: a
// lookup that fails or names none, or names more than one of them, or another
// one, starts the count again. It pushes once when the single approved address
// the answer names changed since the last tick (or is named again after a tick
// that named none), so a build that ran while DNS was down is corrected, and
// once after a cut. The kick does not count: only ticks come here.
func (o *Orchestrator) fwdPins(ctx context.Context, checks []deploy.FwdCheck) {
	type cut struct {
		c    deploy.FwdCheck
		keep netip.Addr
	}
	var cuts []cut
	push := false
	w := &o.fwdw
	if w.pins == nil {
		w.pins = map[string]*fwdPin{}
	}
	seen := map[string]bool{}
	for _, c := range checks {
		key := strings.Join([]string{c.StackID, c.Slug, c.Host, c.Port}, "\x00")
		approved := domain.FwdUsable(c.Approved) // a loopback or link-local line is never dialled
		if len(approved) < 2 || seen[key] {
			continue
		}
		seen[key] = true
		answer := domain.FwdLookup(ctx, c.Host)
		var named []netip.Addr
		for _, a := range approved {
			if slices.Contains(answer, a) {
				named = append(named, a)
			}
		}
		var one netip.Addr
		if len(named) == 1 {
			one = named[0]
		}
		p, known := w.pins[key]
		if !known {
			p = &fwdPin{}
			w.pins[key] = p
		}
		switch {
		case !one.IsValid():
			p.streak = 0
		case p.one == one:
			p.streak++
		default:
			p.streak = 1
			push = push || known
		}
		p.one = one
		if p.streak >= fwdCutTicks {
			cuts = append(cuts, cut{c, one})
		}
	}
	for k := range w.pins {
		if !seen[k] {
			delete(w.pins, k)
		}
	}
	for _, x := range cuts {
		push = o.fwdCut(ctx, x.c, x.keep) || push
	}
	if push {
		if err := o.sync.Sync(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("forward auth: push after the pick changed", "err", err)
		}
	}
}

// fwdCut keeps only the line at keep among the stack's approvals of the
// check's tile name, host and port, on a fresh read in one transaction (an
// approval may land at the same time), and logs it. It says whether it cut.
func (o *Orchestrator) fwdCut(ctx context.Context, c deploy.FwdCheck, keep netip.Addr) bool {
	var cut []string
	err := o.store.Tx(ctx, func(tx store.Tx) error {
		var err error
		if cut, err = hostgrant.New(tx.HostGrants).KeepFwd(ctx, c.StackID, c.Slug, c.Host, c.Port, keep); err != nil || len(cut) == 0 {
			return err
		}
		return audit(tx).Append(ctx, securitylog.Event{
			Action: securitylog.GrantFwdCut, TargetKind: "stack", TargetID: c.StackID,
			Detail: "kept " + c.Slug + " fwdauth:" + c.Host + "@" + net.JoinHostPort(keep.String(), c.Port) + "; cut " + strings.Join(cut, ", "),
		})
	})
	if err != nil {
		slog.Warn("forward auth: cut extra approvals", "stack", c.StackID, "err", err)
		return false
	}
	if len(cut) > 0 {
		slog.Info("forward auth: cut extra approvals", "stack", c.StackID, "tile", c.Slug, "host", c.Host, "kept", keep.String(), "cut", cut)
	}
	return len(cut) > 0
}

// fwdRecover pushes the proxy config once when an auth host that left a tile
// out can now be served: one that did not resolve answers at all, one that was
// private, never allowed or refused in a preview env answers only public
// addresses. A host that stays as it was costs nothing, and never a push.
func (o *Orchestrator) fwdRecover(ctx context.Context) {
	dead := o.domApply.deadAuthHosts()
	hosts := slices.Sorted(maps.Keys(dead))
	o.deploy.FwdPrefetch(ctx, hosts)
	for _, h := range hosts {
		as := domain.FwdLookup(ctx, h)
		if len(as) == 0 || (dead[h] && slices.ContainsFunc(as, func(a netip.Addr) bool { return !s3.PublicIP(a) })) {
			continue
		}
		if err := o.sync.Sync(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("forward auth: push after the host resolved", "host", h, "err", err)
		}
		return
	}
}

// deadAuthHosts are the auth hosts of the rows the last build held, each
// with whether it needs every address public to come back (false: it did not
// resolve, any answer will do).
func (a *domainApply) deadAuthHosts() map[string]bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := map[string]bool{}
	for _, hs := range a.left {
		for _, h := range hs {
			var lk *domain.FwdLookupError
			var ap *domain.FwdApprovalError
			var bl *domain.FwdBlockedError
			var pr *domain.FwdPRError
			switch {
			case errors.As(h.Err, &lk):
				if _, ok := out[lk.Host]; !ok {
					out[lk.Host] = false
				}
			case errors.As(h.Err, &ap):
				out[ap.Host] = true
			case errors.As(h.Err, &bl):
				out[bl.Host] = true
			case errors.As(h.Err, &pr):
				out[pr.Host] = true
			}
		}
	}
	return out
}
