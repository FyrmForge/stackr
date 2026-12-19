package service

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
)

// Domain statuses: where a domain's proxy update stands.
const (
	DomainApplying = "applying"
	DomainOK       = "ok"
	DomainFailed   = "failed"
)

// DomainView is a domain with where its proxy update stands: Status is
// applying, ok or failed, and Reason says why when it failed.
type DomainView struct {
	Domain
	Status string `json:"status" enum:"applying,ok,failed"`
	Reason string `json:"reason,omitempty"`
	// Move is where the host stands in a move between the public and the
	// private ingress ("Going private, 2 of 4: waiting for the proxy to apply the
	// change."); empty when it is not moving.
	Move string `json:"move,omitempty"`
	// Held: the proxy holds this row closed (Reason is its why), as apart from
	// a push that failed.
	Held bool `json:"-"`
}

// domainApply is which domains still wait on a proxy push. A domain is
// applying from its save until every node serving it has applied a config
// built by a run that started after the save, and failed (with a short
// reason) if its update did not go through; a failure ends once every serving
// node applied a run newer than the failure. Whether that has happened is
// worked out when the row is read, from the Syncer's node states, so a
// changed ingress pick or a removed node never leaves a row stuck. Kept in
// memory: a panel restart pushes at boot.
type domainApply struct {
	inline bool // tests: the add waits for its push (WithInlineDomainApply)
	mu     sync.Mutex
	state  map[string]applyState
	left   map[string][]domain.Held // tile id -> the rows the proxy holds (leftOutBuilt)
	freed  map[string][]freedHeld   // tile id -> rows the last builds freed, not yet applied by the proxy that answers
	wg     sync.WaitGroup
	cut    cutoverState // the ingress cutover driver (cutover.go)
}

// HeldAddress is a host and path the proxy holds (answers 503) because its
// route cannot be built, with one plain sentence why. NeedsApproval is set
// when a server admin's approval of a forward auth address would free it.
type HeldAddress struct {
	Addr          string
	Why           string
	NeedsApproval bool
	// Target is "Forward auth to <ip:port> (<host>)" when NeedsApproval; else "".
	Target string
	// Asked: a request for exactly this address (host, port and ip) waits for
	// a server admin. Offer is what the viewer who may act is offered:
	// "review" when Asked, "deploy" when not (a deploy by an admin approves it
	// on the spot), "" for a row no approval frees.
	Asked bool
	Offer string
	// Applying: the build no longer holds it, the proxy has not taken that
	// config yet, so visitors may still get the 503.
	Applying bool
}

// heldApplying is what a freed row says until the proxy that answers has
// taken the config that frees it.
const heldApplying = "Waiting for the proxy to take the change."

// freedHeld is a row a build stopped holding, still shown closed until every
// node serving the tile has applied the run (gen) that freed it: the
// controller's verdict is ahead of the proxy that answers visitors.
type freedHeld struct {
	addr  string
	gen   uint64
	nodes []string
}

// HeldAddresses are the held addresses of the tile as the last proxy build
// judged them, sorted by address, and the rows it freed that the proxy has
// not applied yet. The forward auth ones say whether a request for exactly
// their address waits and what the viewer who may approve is offered. It
// reads the host access of the tile's stack, so a card list uses HeldCount.
func (o *Orchestrator) HeldAddresses(ctx context.Context, t Tile) ([]HeldAddress, error) {
	var pending []hostgrant.Fwd
	rows := o.heldOf(t.ID)
	if slices.ContainsFunc(rows, func(h domain.Held) bool { return errors.As(h.Err, new(*domain.FwdApprovalError)) }) {
		g, err := o.HostGrantOf(ctx, t)
		if err != nil {
			return nil, err
		}
		for _, l := range g.Pending {
			if slug, p := hostgrant.Split(l); slug == t.Slug {
				if f, ok := hostgrant.ParseFwd(p); ok {
					pending = append(pending, f)
				}
			}
		}
	}
	var out []HeldAddress
	for _, h := range rows {
		x := HeldAddress{Addr: h.Addr, Why: h.Why, Applying: h.Why == heldApplying}
		var fa *domain.FwdApprovalError
		if errors.As(h.Err, &fa) {
			x.NeedsApproval, x.Target = true, "Forward auth to "+fa.Addr+" ("+fa.Host+")"
			ap, err := netip.ParseAddrPort(fa.Addr)
			x.Asked = err == nil && slices.ContainsFunc(pending, func(f hostgrant.Fwd) bool {
				return f.Host == fa.Host && f.Port == strconv.Itoa(int(ap.Port())) && f.IP == ap.Addr().Unmap()
			})
			x.Offer = "deploy"
			if x.Asked {
				x.Offer = "review"
			}
		}
		out = append(out, x)
	}
	return out, nil
}

// HeldCount is how many addresses of the tile are closed, memory only, so a
// screen may ask for every card of a canvas.
func (o *Orchestrator) HeldCount(tileID string) int { return len(o.heldOf(tileID)) }

// heldOf is the tile's closed rows sorted by address: the last build's, and
// each row an earlier build freed while a serving node has not applied that
// run (shown applying), so no screen says recovered before the proxy has.
func (o *Orchestrator) heldOf(tileID string) []domain.Held {
	rows := o.domApply.leftHeld(tileID)
	known := map[string]domain.NodeState{}
	for _, n := range o.sync.Nodes() {
		known[n.Node] = n
	}
	for _, f := range o.domApply.freedOf(tileID) {
		if slices.ContainsFunc(rows, func(h domain.Held) bool { return h.Addr == f.addr }) || f.landed(known) {
			continue
		}
		rows = append(rows, domain.Held{Addr: f.addr, Why: heldApplying})
	}
	slices.SortFunc(rows, func(a, b domain.Held) int { return strings.Compare(a.Addr, b.Addr) })
	return rows
}

// landed says whether every serving node the Syncer knows applied the run
// that freed the row; a node it does not know (lost ingress) does not block.
func (f freedHeld) landed(known map[string]domain.NodeState) bool {
	for _, n := range f.nodes {
		if s, ok := known[n]; ok && s.Applied < f.gen {
			return false
		}
	}
	return true
}

// settleFreed forgets the freed rows the serving nodes have applied and ends
// the route problem of each tile left with none.
func (o *Orchestrator) settleFreed(ctx context.Context) {
	for _, id := range o.domApply.pruneFreed(o) {
		o.clearProblem(ctx, routeAlertKey(id))
	}
}

func (a *domainApply) freedOf(tileID string) []freedHeld {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.freed[tileID])
}

// pruneFreed forgets freed rows every serving node has applied and returns the
// tiles that have none left.
func (a *domainApply) pruneFreed(o *Orchestrator) (done []string) {
	known := map[string]domain.NodeState{}
	for _, n := range o.sync.Nodes() {
		known[n.Node] = n
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, fs := range a.freed {
		fs = slices.DeleteFunc(fs, func(f freedHeld) bool { return f.landed(known) })
		if len(fs) == 0 {
			delete(a.freed, id)
			done = append(done, id)
		} else {
			a.freed[id] = fs
		}
	}
	return done
}

// leftHeld is the tile's held rows (Why already a sentence), none when the
// proxy serves every row of it.
func (a *domainApply) leftHeld(tileID string) []domain.Held {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.left[tileID])
}

// judged records a build's verdicts: a tile with no held row leaves the
// record, one with held rows enters it. whole (the build finished, so it
// judged every tile) also drops the tiles it did not judge: a deleted tile
// never lingers. freed are the rows these verdicts stopped holding, per tile.
func (a *domainApply) judged(verdict map[string][]domain.Held, whole bool, freed map[string][]freedHeld) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if whole || a.left == nil {
		a.left = map[string][]domain.Held{}
	}
	if a.freed == nil {
		a.freed = map[string][]freedHeld{}
	}
	for id, hs := range verdict {
		if len(hs) == 0 {
			delete(a.left, id)
		} else {
			a.left[id] = hs
		}
		a.freed[id] = slices.DeleteFunc(a.freed[id], func(f freedHeld) bool {
			return slices.ContainsFunc(hs, func(h domain.Held) bool { return h.Addr == f.addr })
		})
	}
	for id, fs := range freed {
		a.freed[id] = append(a.freed[id], fs...)
	}
	for id, fs := range a.freed {
		if len(fs) == 0 {
			delete(a.freed, id)
		}
	}
}

// applyState is one domain's: why is the failure ("" = none), gen the number
// of runs started when the save (or the failure) was recorded, fin that the
// update ended.
type applyState struct {
	why  string
	gen  uint64
	tile string
	fin  bool
	dns  bool // the failure is a DNS one: only a later apply of the domain ends it
}

func (a *domainApply) set(id string, st applyState) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state == nil {
		a.state = map[string]applyState{}
	}
	a.state[id] = st
}

func (a *domainApply) clear(id string) {
	a.mu.Lock()
	delete(a.state, id)
	a.mu.Unlock()
}

// servingNodes are the nodes whose proxy config carries the tile's hosts:
// the tile's ingress pick, else the default ingress node (domain.BuildNode
// keeps a tile only on its ingress node; only the panel's own host rides the
// default ingress besides). ok is false when that cannot be read.
func (o *Orchestrator) servingNodes(ctx context.Context, tileID string) (nodes []string, ok bool) {
	if tileID == "" {
		return nil, true
	}
	ing, err := o.IngressFor(ctx, tileID)
	if err != nil {
		return nil, false
	}
	if ing == "" {
		if ing, err = o.DefaultIngress(ctx); err != nil {
			return nil, false
		}
	}
	return []string{ing}, true
}

// applyDone says whether the proxy has taken the row: every serving node the
// Syncer knows applied a run newer than gen. A serving node it does not know
// (lost ingress, deleted) does not block.
func (o *Orchestrator) applyDone(ctx context.Context, st applyState) bool {
	if !st.fin || st.dns {
		return false
	}
	serving, ok := o.servingNodes(ctx, st.tile)
	if !ok {
		return false
	}
	known := map[string]domain.NodeState{}
	for _, n := range o.sync.Nodes() {
		known[n.Node] = n
	}
	present := false
	for _, n := range serving {
		s, in := known[n]
		if !in {
			continue
		}
		present = true
		if s.Applied <= st.gen {
			return false
		}
	}
	// ponytail: with no serving node known (legacy single push, a lost
	// ingress) a failure ends when any later run started, clean or not.
	return present || st.why == "" || o.sync.Runs() > st.gen
}

// pruneDone forgets rows the proxy has taken (keeps the map small).
func (a *domainApply) pruneDone(ctx context.Context, o *Orchestrator) {
	a.mu.Lock()
	snap := maps.Clone(a.state)
	a.mu.Unlock()
	for id, st := range snap {
		if !o.applyDone(ctx, st) {
			continue
		}
		a.mu.Lock()
		if a.state[id] == st {
			delete(a.state, id)
		}
		a.mu.Unlock()
	}
}

// prune forgets domains that no longer exist (a tile or env went with them).
// The lock is held over the read: a row saved after it marks itself after.
func (a *domainApply) prune(read func() (map[string]bool, bool)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	live, ok := read()
	if !ok {
		return
	}
	for id := range a.state {
		if !live[id] {
			delete(a.state, id)
		}
	}
}

type waitKey struct{}

// WithDomainWait makes a domain add or remove on ctx wait for its proxy push
// and return the push or DNS error, as the call did before it went async.
func WithDomainWait(ctx context.Context) context.Context {
	return context.WithValue(ctx, waitKey{}, true)
}

func domainWaited(ctx context.Context) bool { b, _ := ctx.Value(waitKey{}).(bool); return b }

// DomainApply says whether the domain's route still waits on a proxy push
// and, when the last push that covered it failed, why.
func (o *Orchestrator) DomainApply(ctx context.Context, id string) (applying bool, failed string) {
	o.domApply.mu.Lock()
	st, ok := o.domApply.state[id]
	o.domApply.mu.Unlock()
	if !ok || o.applyDone(ctx, st) {
		return false, ""
	}
	return st.why == "", st.why
}

func (o *Orchestrator) viewDomain(ctx context.Context, d Domain) DomainView {
	v := DomainView{Domain: d, Status: DomainOK}
	switch applying, failed := o.DomainApply(ctx, d.ID); {
	case failed != "":
		v.Status, v.Reason = DomainFailed, failed
	case applying:
		v.Status = DomainApplying
	default:
		// Only the row the proxy holds fails, whatever its own save said;
		// the tile's other rows are served.
		for _, h := range o.heldOf(d.TileID) {
			if h.Addr == d.Host+d.Path {
				v.Status, v.Reason, v.Held = DomainFailed, h.Why, true
				if h.Why == heldApplying {
					v.Status, v.Reason = DomainApplying, ""
				}
			}
		}
	}
	return v
}

// DomainViews is the tile's domains with their proxy update state.
func (o *Orchestrator) DomainViews(ctx context.Context, tileID string) ([]DomainView, error) {
	ds, err := o.Domains(ctx, tileID)
	moves, _ := o.HostMoves(ctx) // a failed read leaves the rows without the line
	out := make([]DomainView, 0, len(ds))
	for _, d := range ds {
		v := o.viewDomain(ctx, d)
		v.Move = moves[canonHost(d.Host)].Text
		out = append(out, v)
	}
	return out, err
}

// AttachDomainView is AttachDomainReplace answering with the domain's state.
func (o *Orchestrator) AttachDomainView(ctx context.Context, tileID string, s DomainSpec, replace bool) (DomainView, error) {
	d, err := o.AttachDomainReplace(ctx, tileID, s, replace)
	return o.viewDomain(ctx, d), err
}

// WaitDomainApply returns once no domain push started by an add or remove
// is running: tests read the result after it.
func (o *Orchestrator) WaitDomainApply() { o.domApply.wg.Wait() }

// applyAsync runs f, a domain's records and proxy push, off the request
// (inline in tests, or on a ctx from WithDomainWait, which get its error
// back). A domain id marks that row applying until f ends; "" is a removal,
// which has no row to mark.
func (o *Orchestrator) applyAsync(ctx context.Context, id string, f func(context.Context) error) error {
	var st applyState
	if id != "" {
		st = applyState{gen: o.sync.Runs()}
		if d, err := o.domains.Get(ctx, id); err == nil {
			st.tile = d.TileID
		}
		o.domApply.set(id, st)
	}
	done, res := make(chan struct{}), error(nil)
	o.domApply.wg.Add(1)
	o.detach(ctx, func(ctx context.Context) {
		defer close(done)
		defer o.domApply.wg.Done()
		err := f(ctx)
		res = err
		if err != nil {
			slog.Warn("domain: update failed", "domain", id, "err", err)
		}
		if id != "" {
			st.fin = true
			if err != nil {
				st.why, st.gen, st.dns = o.shortWhy(ctx, err), o.sync.Runs(), isDNSErr(err)
			}
			o.domApply.set(id, st)
		}
		o.domApply.prune(func() (map[string]bool, bool) {
			ds, err := o.domains.List(ctx)
			live := make(map[string]bool, len(ds))
			for _, d := range ds {
				live[d.ID] = true
			}
			return live, err == nil
		})
	})
	if o.domApply.inline || domainWaited(ctx) {
		<-done
		if res != nil && domainWaited(ctx) {
			return o.waitErr(ctx, res)
		}
		return res
	}
	return nil
}

func isDNSErr(err error) bool {
	return errors.As(err, new(*RecordTaken)) || errors.As(err, new(*NoPublicIP)) || errors.As(err, new(*dnscap.ZoneError))
}

// waitErr is what a waiting caller hears: a typed DNS error as it is, any
// other failure as a conflict carrying the row's short line (the log has the
// raw error).
func (o *Orchestrator) waitErr(ctx context.Context, err error) error {
	if isDNSErr(err) {
		return err
	}
	return errs.Conflictf("%s", o.shortWhy(ctx, err))
}

// shortWhy is the row's one line. A DNS error keeps its own short text; a
// failed push names the node, never the raw error (the log has it).
func (o *Orchestrator) shortWhy(ctx context.Context, err error) string {
	var (
		rt *RecordTaken
		np *NoPublicIP
		ze *dnscap.ZoneError
		pe *domain.NodePushError
	)
	switch {
	case errors.As(err, &rt), errors.As(err, &np), errors.As(err, &ze):
		s, _, _ := strings.Cut(err.Error(), "\n")
		return s
	case errors.As(err, &pe):
		name := "a node"
		if n, gerr := o.store.Nodes.Get(ctx, pe.Node); gerr == nil && n.Name != "" {
			name = n.Name
		}
		return "Proxy update failed on " + name + "."
	}
	return "Update failed."
}
