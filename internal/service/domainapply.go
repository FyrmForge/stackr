package service

import (
	"context"
	"errors"
	"log/slog"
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

// domainApply is which domains still wait on a proxy push: a domain is
// applying from its save until a push that started after it succeeds, and
// failed (with a short reason) if that push did not. A failure ends with the
// next run that starts after it and pushes every node cleanly. Kept in
// memory: a panel restart pushes at boot.
type domainApply struct {
	inline bool // tests: the add waits for its push (WithInlineDomainApply)
	mu     sync.Mutex
	state  map[string]applyState
	wg     sync.WaitGroup
}

// applyState is one domain's: applying while why is "", else the failure.
// gen is the number of runs started before its update began. push marks a
// state a clean run ends: a failed push, or an update whose push left a Soft
// node unpushed (still applying). A DNS failure is not push.
type applyState struct {
	why  string
	gen  uint64
	push bool
}

func (a *domainApply) set(id, why string, gen uint64, push bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state == nil {
		a.state = map[string]applyState{}
	}
	a.state[id] = applyState{why, gen, push}
}

func (a *domainApply) clear(id string) {
	a.mu.Lock()
	delete(a.state, id)
	a.mu.Unlock()
}

// settled is the Syncer's Done: a clean run that started after the update
// began carries the row, so it ends a push failure or a retry wait. A run
// already going then, or one that left a node unpushed, does not; a DNS
// failure only ends with the next add.
func (a *domainApply) settled(run uint64, clean bool) {
	if !clean {
		return
	}
	a.mu.Lock()
	for id, st := range a.state {
		if st.push && run > st.gen {
			delete(a.state, id)
		}
	}
	a.mu.Unlock()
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
func (o *Orchestrator) DomainApply(id string) (applying bool, failed string) {
	o.domApply.mu.Lock()
	defer o.domApply.mu.Unlock()
	st, ok := o.domApply.state[id]
	return ok && st.why == "", st.why
}

func (o *Orchestrator) viewDomain(d Domain) DomainView {
	v := DomainView{Domain: d, Status: DomainOK}
	switch applying, failed := o.DomainApply(d.ID); {
	case failed != "":
		v.Status, v.Reason = DomainFailed, failed
	case applying:
		v.Status = DomainApplying
	}
	return v
}

// DomainViews is the tile's domains with their proxy update state.
func (o *Orchestrator) DomainViews(ctx context.Context, tileID string) ([]DomainView, error) {
	ds, err := o.Domains(ctx, tileID)
	out := make([]DomainView, 0, len(ds))
	for _, d := range ds {
		out = append(out, o.viewDomain(d))
	}
	return out, err
}

// AttachDomainView is AttachDomainReplace answering with the domain's state.
func (o *Orchestrator) AttachDomainView(ctx context.Context, tileID string, s DomainSpec, replace bool) (DomainView, error) {
	d, err := o.AttachDomainReplace(ctx, tileID, s, replace)
	return o.viewDomain(d), err
}

// WaitDomainApply returns once no domain push started by an add or remove
// is running: tests read the result after it.
func (o *Orchestrator) WaitDomainApply() { o.domApply.wg.Wait() }

// applyAsync runs f, a domain's records and proxy push, off the request
// (inline in tests, or on a ctx from WithDomainWait, which get its error
// back). A domain id marks that row applying until f ends; "" is a removal,
// which has no row to mark.
func (o *Orchestrator) applyAsync(ctx context.Context, id string, f func(context.Context) error) error {
	gen := o.sync.Runs() // before the push: a clean run started after this carries the row
	if id != "" {
		o.domApply.set(id, "", gen, false)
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
		switch {
		case id == "":
		case err == nil && o.sync.Clean():
			o.domApply.clear(id)
		case err == nil: // a Soft node's push failed: applying until a clean run
			o.domApply.set(id, "", gen, true)
		default:
			o.domApply.set(id, o.shortWhy(ctx, err), gen, !isDNSErr(err))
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
