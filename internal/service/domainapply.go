package service

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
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
	// Target is "Forward auth to <ip:port> (<host>)" and Auth "<host>:<port>"
	// (the key an approval request carries) when NeedsApproval; else "".
	Target, Auth string
}

// HeldAddresses are the held addresses of the tile as the last proxy build
// judged them, sorted by address. It reads memory only, so a screen may ask
// for every card of a canvas.
func (o *Orchestrator) HeldAddresses(tileID string) []HeldAddress {
	var out []HeldAddress
	for _, h := range o.domApply.leftHeld(tileID) {
		x := HeldAddress{Addr: h.Addr, Why: h.Why}
		var fa *domain.FwdApprovalError
		if errors.As(h.Err, &fa) {
			_, port, _ := net.SplitHostPort(fa.Addr)
			x.NeedsApproval, x.Target, x.Auth = true, "Forward auth to "+fa.Addr+" ("+fa.Host+")", fa.Host+":"+port
		}
		out = append(out, x)
	}
	slices.SortFunc(out, func(a, b HeldAddress) int { return strings.Compare(a.Addr, b.Addr) })
	return out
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
// never lingers.
func (a *domainApply) judged(verdict map[string][]domain.Held, whole bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if whole || a.left == nil {
		a.left = map[string][]domain.Held{}
	}
	for id, hs := range verdict {
		if len(hs) == 0 {
			delete(a.left, id)
		} else {
			a.left[id] = hs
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
		for _, h := range o.domApply.leftHeld(d.TileID) {
			if h.Addr == d.Host+d.Path {
				v.Status, v.Reason = DomainFailed, h.Why
			}
		}
	}
	return v
}

// DomainViews is the tile's domains with their proxy update state.
func (o *Orchestrator) DomainViews(ctx context.Context, tileID string) ([]DomainView, error) {
	ds, err := o.Domains(ctx, tileID)
	out := make([]DomainView, 0, len(ds))
	for _, d := range ds {
		out = append(out, o.viewDomain(ctx, d))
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
