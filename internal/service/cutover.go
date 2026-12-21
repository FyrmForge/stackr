package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// cutover.go is the state machine of a host's move between the public and
// the private ingress. Each switch is a durable row (ingress_cutovers); the
// row's step overrides the plan's flags of that host, so the proxy, public
// DNS and the connector inventory all read the same per step result
// (ingressPlan applies it). The order is the point:
//
//	to_private: public closed-host answer acked by every serving proxy, then the stackr
//	  A/AAAA go, then the private route renders and the connector is ready
//	  (the probe), then split DNS is published and the connector confirms it.
//	to_public: public route and records ready while the private path still
//	  serves, then split DNS goes (connector confirms), then the private route.
//
// A host not in the plan, or an incomplete plan, never moves a step.

const (
	cutToPrivate = "to_private"
	cutToPublic  = "to_public"

	stepRoutes  = "routes"
	stepRecords = "records"
	stepSplit   = "split"
	stepRetire  = "retire"

	// livePrivateKey is the settings key of the hosts whose move to the
	// private ingress finished: their live mode. A host whose plan differs
	// from its live mode is in a cutover, started here or by a verb.
	livePrivateKey = "ingress.private_live"

	cutPublished = "published" // to_private split: the probe passed, the split entry is out
	cutParked    = "parked"    // to_private split: published once, then parked; the entry may still be out, a new probe has to pass before it is published again
)

// cutoverEvery is the pause between two looks at a cutover that waits.
var cutoverEvery = 30 * time.Second

// cutoverState is the driver's in memory part (a restart rebases it).
type cutoverState struct {
	run     sync.Mutex           // one pass at a time
	mu      sync.Mutex           // guards the fields below
	base    map[string]uint64    // proxy run count when a wait began, by host and step
	pushed  map[string]time.Time // when a wait last pushed, by host and step
	retries map[string]int       // pushes made again after a failed probe, by host and step: each waits twice as long
	active  bool                 // a background pass is going
	again   bool                 // a kick landed during it
	armed   bool                 // the 30 s timer is set
	manual  bool                 // tests: no background passes
}

// cutoverFacts is what the plan needs besides the wants.
type cutoverFacts struct {
	rows  map[string]store.IngressCutover
	live  map[string]bool
	ready bool // the connector is joined and its listener answers
}

func (o *Orchestrator) cutoverFacts(ctx context.Context) (cutoverFacts, error) {
	var f cutoverFacts
	rows, err := o.cutovers.List(ctx)
	if err != nil {
		return f, err
	}
	f.rows = make(map[string]store.IngressCutover, len(rows))
	for _, r := range rows {
		f.rows[r.Host] = r
	}
	if f.live, err = o.livePrivate(ctx); err != nil {
		return f, err
	}
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil {
		return f, err
	}
	if bound && b.State == tsActive {
		s, ok := o.tsRuntimeOf(b.InstallID)
		f.ready = ok && s.Ready()
	}
	return f, nil
}

func (o *Orchestrator) livePrivate(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}
	raw, ok, err := o.store.Settings.Get(ctx, livePrivateKey)
	if err != nil || !ok || raw == "" {
		return out, err
	}
	var hs []string
	if err := json.Unmarshal([]byte(raw), &hs); err != nil {
		return nil, fmt.Errorf("private hosts: %w", err)
	}
	for _, h := range hs {
		out[h] = true
	}
	return out, nil
}

func (o *Orchestrator) saveLivePrivate(ctx context.Context, live map[string]bool) error {
	b, _ := json.Marshal(slices.Sorted(maps.Keys(live)))
	return o.store.Settings.Set(ctx, livePrivateKey, string(b))
}

// cutoverOf is the cutover that governs host now, given what the plan wants
// of it. A stored row of the wanted direction is followed; a row of the other
// direction, or no row while the wanted mode is not the live one, starts the
// wanted direction afresh. ok is false when nothing is in flight.
func cutoverOf(p HostPolicy, f cutoverFacts) (r store.IngressCutover, ok bool) {
	dir := cutToPublic
	if p.Private {
		dir = cutToPrivate
	}
	if r, have := f.rows[p.Host]; have && r.Direction == dir {
		return r, true
	}
	cur, have := f.rows[p.Host]
	if !have && f.live[p.Host] == p.Private {
		return r, false
	}
	r = store.IngressCutover{Host: p.Host, Direction: dir, Step: stepRoutes, Acks: "[]"}
	if have && cur.Direction == cutToPrivate && cur.Step == stepSplit && splitMaybeOut(cur) {
		// turned back with the split entry out: it may be published until the
		// connector confirms it is gone, so public has to be ready first
		r.Generation = cutPublished
	}
	return r, true
}

// splitMaybeOut says whether the split entry of a to_private row may be live.
func splitMaybeOut(r store.IngressCutover) bool {
	return r.Generation == cutPublished || r.Generation == cutParked
}

// cutoverFlags is p with the consumer flags of cutover step r.
func cutoverFlags(p HostPolicy, r store.IngressCutover, live bool) HostPolicy {
	open := p.Blocked == ""
	switch r.Direction {
	case cutToPrivate:
		p.PublicRoute, p.PublicRecords, p.PrivateRoute, p.SplitDNS = false, false, false, false
		switch r.Step {
		case stepRoutes:
			p.PublicRecords = open // a host that cannot be served privately goes straight to closed
		case stepSplit:
			p.PrivateRoute = open
			p.SplitDNS = open && r.Generation == cutPublished
		}
	default:
		p.PublicRoute, p.PublicRecords, p.PrivateRoute, p.SplitDNS = true, true, false, false
		switch r.Step {
		case stepRoutes:
			// a host that finished going private, or whose entry may be out, still holds it
			p.PrivateRoute, p.SplitDNS = true, live || r.Generation == cutPublished
		case stepSplit:
			p.PrivateRoute = true
		}
	}
	return p
}

// applyCutovers lays the cutover steps over the wanted flags of plan.
func applyCutovers(plan HostPlan, f cutoverFacts) HostPlan {
	hosts := make(map[string]HostPolicy, len(plan.Hosts))
	for h, p := range plan.Hosts {
		if r, ok := cutoverOf(p, f); ok {
			p = cutoverFlags(p, r, f.live[h])
		}
		hosts[h] = p
	}
	plan.Hosts = hosts
	plan.Generation = generation(plan)
	return plan
}

// ---- the driver ----

// cutoverKick runs a pass off the caller: after every records sync (so on
// every proxy push) and on the 30 s timer a waiting pass sets.
func (o *Orchestrator) cutoverKick(ctx context.Context) {
	st := &o.domApply.cut
	st.mu.Lock()
	if st.manual {
		st.mu.Unlock()
		return
	}
	if o.cutoverIdle(ctx) {
		st.mu.Unlock()
		return
	}
	if st.active {
		st.again = true
		st.mu.Unlock()
		return
	}
	st.active = true
	st.mu.Unlock()
	o.detach(ctx, func(ctx context.Context) {
		for {
			o.cutoverDrive(ctx)
			st.mu.Lock()
			if !st.again {
				st.active = false
				st.mu.Unlock()
				return
			}
			st.again = false
			st.mu.Unlock()
		}
	})
}

// cutoverIdle is true when no host can be in a cutover: nothing bound, no
// row, nothing live (a private host with no binding is closed, and needs no
// state until a binding exists).
func (o *Orchestrator) cutoverIdle(ctx context.Context) bool {
	if _, bound, err := o.tsBindingOf(ctx); err != nil || bound {
		return false
	}
	rows, err := o.cutovers.List(ctx)
	if err != nil || len(rows) > 0 {
		return false
	}
	live, err := o.livePrivate(ctx)
	return err == nil && len(live) == 0
}

// cutoverRearm sets the 30 s timer of a pass that left work waiting.
func (o *Orchestrator) cutoverRearm(ctx context.Context) {
	st := &o.domApply.cut
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.armed || st.manual {
		return
	}
	st.armed = true
	time.AfterFunc(cutoverEvery, func() {
		st.mu.Lock()
		st.armed = false
		st.mu.Unlock()
		select {
		case <-o.stopNodes:
			return
		default:
		}
		o.cutoverKick(context.WithoutCancel(ctx))
	})
}

// cutoverDrive is one pass over every host in a cutover. It is resumable
// from the table alone: the proxy wait begins again after a restart.
func (o *Orchestrator) cutoverDrive(ctx context.Context) {
	st := &o.domApply.cut
	st.run.Lock()
	defer st.run.Unlock()
	pctx, cancel := context.WithTimeout(withCutoverPass(ctx), domain.Timeout)
	defer cancel()
	waiting, err := o.cutoverPass(pctx)
	select {
	case <-o.stopNodes:
		return
	default:
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		slog.Warn("cutover: pass failed", "err", err)
	}
	if waiting || err != nil {
		o.cutoverRearm(ctx)
	}
}

type cutoverPassKey struct{}

// withCutoverPass marks ctx as inside a pass (the pass's own records sync
// does not start another).
func withCutoverPass(ctx context.Context) context.Context {
	return context.WithValue(ctx, cutoverPassKey{}, true)
}

func inCutoverPass(ctx context.Context) bool { b, _ := ctx.Value(cutoverPassKey{}).(bool); return b }

// cutoverPass advances every cutover as far as its conditions allow.
// waiting is true while any is left.
func (o *Orchestrator) cutoverPass(ctx context.Context) (waiting bool, err error) {
	raw, err := o.rawHostPlan(ctx)
	if err != nil {
		return false, err
	}
	f, err := o.cutoverFacts(ctx)
	if err != nil {
		return false, err
	}
	if raw.Complete { // a host that is gone takes its cutover and live mode with it
		for h := range f.rows {
			if _, ok := raw.Hosts[h]; !ok {
				if err := o.cutovers.Delete(ctx, h); err != nil {
					return false, err
				}
				delete(f.rows, h)
				o.forgetCutoverBase(h)
			}
		}
		pruned := false
		for h := range f.live {
			if _, ok := raw.Hosts[h]; !ok {
				delete(f.live, h)
				pruned = true
			}
		}
		if pruned {
			if err := o.saveLivePrivate(ctx, f.live); err != nil {
				return false, err
			}
		}
	}
	moved := false
	for h := range f.live { // a private host that can no longer be served is closed; serving it again starts over, probe first
		if p, ok := raw.Hosts[h]; ok && p.Private && p.Blocked != "" {
			delete(f.live, h)
			moved = true
		}
	}
	if moved {
		if err := o.saveLivePrivate(ctx, f.live); err != nil {
			return false, err
		}
	}
	// one generation for the whole pass: publishing a host must not make the
	// next host's probe look stale
	passGen := applyCutovers(raw, f).Generation
	var errList []error
	for _, h := range slices.Sorted(maps.Keys(raw.Hosts)) {
		p := raw.Hosts[h]
		r, ok := cutoverOf(p, f)
		if !ok {
			continue
		}
		if cur, have := f.rows[h]; !have || cur.Direction != r.Direction {
			r.StartedAt = time.Now()
			if err := o.saveCutover(ctx, &r); err != nil {
				return false, err
			}
			o.forgetCutoverBase(h)
			if r.Direction == cutToPublic {
				o.clearProblem(ctx, "alert.cutover."+h)
			}
			f.rows[h] = r
		}
		done, err := o.cutoverHost(ctx, raw, passGen, &f, p, r)
		if err != nil {
			errList = append(errList, fmt.Errorf("%s: %w", h, err))
		}
		if !done {
			waiting = true
		}
	}
	o.sweep(ctx, "cutover.", func(rest string) bool { return f.live[rest] || f.rows[rest].Report != "" })
	return waiting, errors.Join(errList...)
}

func (o *Orchestrator) saveCutover(ctx context.Context, r *store.IngressCutover) error {
	r.UpdatedAt = time.Now()
	if r.StartedAt.IsZero() {
		r.StartedAt = r.UpdatedAt
	}
	return o.cutovers.Upsert(ctx, *r)
}

// cutoverHost runs host p's cutover r forward; done when the row is gone.
func (o *Orchestrator) cutoverHost(ctx context.Context, raw HostPlan, passGen string, f *cutoverFacts, p HostPolicy, r store.IngressCutover) (bool, error) {
	advanced := false // a host that changed step this pass has no probe of the new plan yet
	advance := func(step string) error {
		advanced = true
		r.Step, r.Generation, r.Acks, r.Error = step, "", "[]", ""
		o.forgetCutoverBase(p.Host)
		f.rows[p.Host] = r
		return o.saveCutover(ctx, &r)
	}
	// the generation the connector has to have applied: the pass's own for a
	// host that did not move in this pass, so one host's step does not make
	// the next host's wait look stale
	genOf := func() string {
		if advanced {
			return applyCutovers(raw, *f).Generation
		}
		return passGen
	}
	finish := func() (bool, error) {
		if r.Direction == cutToPrivate {
			f.live[p.Host] = true
		} else {
			delete(f.live, p.Host)
		}
		if err := o.saveLivePrivate(ctx, f.live); err != nil {
			return false, err
		}
		if err := o.cutovers.Delete(ctx, p.Host); err != nil {
			return false, err
		}
		delete(f.rows, p.Host)
		o.forgetCutoverBase(p.Host)
		return true, nil
	}
	for {
		switch r.Direction + "/" + r.Step {
		case cutToPrivate + "/" + stepRoutes:
			if ok, why, err := o.cutoverRoutesAcked(ctx, p.Host, &r); err != nil || !ok {
				return o.cutoverWaitSave(ctx, f, &r, why, err)
			}
			if err := advance(stepRecords); err != nil {
				return false, err
			}
		case cutToPrivate + "/" + stepRecords:
			report, why, err := o.cutoverRecordsGone(ctx, p.Host)
			if err != nil || why != "" {
				return o.cutoverWaitSave(ctx, f, &r, why, err)
			}
			if report != "" {
				r.Report = report
				msg := cutoverReportLine(p.Host, report)
				o.updateProblem(ctx, "alert.cutover."+p.Host, SevWarning, msg, func(row *problemRow) {
					// The normal 300-character summary could hide whole records.
					row.Message = strings.Join(strings.Fields(msg), " ")
				})
			} else {
				r.Report = ""
				o.clearProblem(ctx, "alert.cutover."+p.Host)
			}
			if err := advance(stepSplit); err != nil {
				return false, err
			}
		case cutToPrivate + "/" + stepSplit:
			if p.Blocked != "" { // closed, with no private path to wait for: parked until it can be served
				if r.Generation != cutParked { // the probe is void: it republishes only after a new one, but the entry may still be out
					r.Generation = cutParked
					f.rows[p.Host] = r
					if err := o.saveCutover(ctx, &r); err != nil {
						return false, err
					}
				}
				return true, nil
			}
			if r.Generation != cutPublished {
				if !f.ready {
					return o.cutoverWaitSave(ctx, f, &r, "Waiting for the Tailscale connector to answer on its private listener.", nil)
				}
				dn, err := o.DefaultIngress(ctx)
				if err != nil {
					return false, err
				}
				gen := genOf()
				if ok, why, err := o.cutoverPushAcked(ctx, p.Host+"/private", []string{dn}, o.cutoverProbeFailed(ctx, p.Host, gen)); err != nil || !ok {
					return o.cutoverWaitSave(ctx, f, &r, why, err)
				}
				if ok, why := o.cutoverProbed(ctx, p.Host, gen); !ok {
					return o.cutoverWaitSave(ctx, f, &r, why, nil)
				}
				r.Generation, r.Error = cutPublished, ""
				f.rows[p.Host] = r
				if err := o.saveCutover(ctx, &r); err != nil {
					return false, err
				}
				advanced = true // the plan changed under this host: judge by the new generation
				continue        // the plan now carries the split entry: wait for the connector
			}
			if ok, why := o.cutoverSplitApplied(ctx, genOf(), p.Host, true); !ok {
				return o.cutoverWaitSave(ctx, f, &r, why, nil)
			}
			return finish()
		case cutToPublic + "/" + stepRoutes:
			if ok, why, err := o.cutoverRoutesAcked(ctx, p.Host, &r); err != nil || !ok {
				return o.cutoverWaitSave(ctx, f, &r, why, err)
			}
			if why, err := o.cutoverRecordsWritten(ctx, p.Host); err != nil || why != "" {
				return o.cutoverWaitSave(ctx, f, &r, why, err)
			}
			if err := advance(stepSplit); err != nil {
				return false, err
			}
		case cutToPublic + "/" + stepSplit:
			if ok, why := o.cutoverSplitApplied(ctx, genOf(), p.Host, false); !ok {
				return o.cutoverWaitSave(ctx, f, &r, why, nil)
			}
			if err := advance(stepRetire); err != nil {
				return false, err
			}
		case cutToPublic + "/" + stepRetire:
			dn, err := o.DefaultIngress(ctx)
			if err != nil {
				return false, err
			}
			if ok, why, err := o.cutoverPushAcked(ctx, p.Host+"/retire", []string{dn}); err != nil || !ok {
				return o.cutoverWaitSave(ctx, f, &r, why, err)
			}
			return finish()
		default:
			return finish() // an unknown step (a done row): nothing left to do
		}
	}
}

// cutoverWaitSave records why a step waits (an error is its text) and says
// it is not done.
func (o *Orchestrator) cutoverWaitSave(ctx context.Context, f *cutoverFacts, r *store.IngressCutover, why string, err error) (bool, error) {
	if err != nil {
		why = oneLine(err.Error())
	}
	if why != r.Error {
		r.Error = why
		f.rows[r.Host] = *r
		if serr := o.saveCutover(ctx, r); serr != nil {
			return false, serr
		}
	}
	return false, nil
}

// ---- waits ----

func (o *Orchestrator) cutoverBase(key string) (uint64, bool) {
	st := &o.domApply.cut
	st.mu.Lock()
	defer st.mu.Unlock()
	b, ok := st.base[key]
	return b, ok
}

func (o *Orchestrator) setCutoverBase(key string, b uint64) {
	st := &o.domApply.cut
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.base == nil {
		st.base = map[string]uint64{}
	}
	st.base[key] = b
}

// forgetCutoverBase drops the waits of host (all its steps).
func (o *Orchestrator) forgetCutoverBase(host string) {
	st := &o.domApply.cut
	st.mu.Lock()
	defer st.mu.Unlock()
	for k := range st.base {
		if k == host || strings.HasPrefix(k, host+"/") {
			delete(st.base, k)
			delete(st.pushed, k)
			delete(st.retries, k)
		}
	}
}

// cutoverPushAcked pushes the proxy config (the row of the step is saved, so
// the build carries its flags) and says whether every node that runs a proxy
// applied a run that began after the wait did: the closed hosts and private
// routes ride every node's config, not only the serving ones'. The wait
// begins at the first look after a start or a restart, and is kept when a
// push fails: only what each node applied counts, never the error of a run.
// A node the last build left out (its config failed) has applied nothing.
func (o *Orchestrator) cutoverPushAcked(ctx context.Context, key string, nodes []string, again ...bool) (ok bool, why string, err error) {
	retry := len(again) > 0 && again[0] // the last probe failed: the config it hit may be stale, push once more per look
	if o.sync == nil {
		return true, "", nil
	}
	base, have := o.cutoverBase(key)
	if !have {
		base = o.sync.Runs()
		o.setCutoverBase(key, base)
	}
	need, nerr := o.proxyNodes(ctx, nodes)
	if nerr != nil {
		return false, "", nerr
	}
	behind := func() string {
		known := map[string]uint64{}
		for _, n := range o.sync.Nodes() {
			known[n.Node] = n.Applied
		}
		if o.sync.BuildAll == nil { // one config for one proxy: a finished run is applied
			if o.sync.Runs() <= base {
				return "Waiting for the proxy to apply the change."
			}
			return ""
		}
		for _, n := range need {
			if applied, in := known[n]; !in || applied <= base {
				return "Waiting for the proxy on " + o.nodeLabel(ctx, n) + " to apply the change."
			}
		}
		return ""
	}
	if behind() == "" && have && !retry {
		return true, "", nil
	}
	st := &o.domApply.cut
	st.mu.Lock()
	last, pushedBefore := st.pushed[key]
	gap := cutoverEvery
	if retry { // a probe that keeps failing is not worth a build every look: twice as long each time, ten minutes at most
		gap = min(cutoverEvery<<min(st.retries[key], 5), 10*time.Minute)
	}
	if have && pushedBefore && time.Since(last) < gap {
		st.mu.Unlock()
		if w := behind(); w != "" || !retry {
			return false, w, nil
		}
		return true, "", nil // a push is out: the kicks of a records sync do not repeat it
	}
	if st.pushed == nil {
		st.pushed = map[string]time.Time{}
	}
	st.pushed[key] = time.Now()
	if retry {
		if st.retries == nil {
			st.retries = map[string]int{}
		}
		st.retries[key]++
	}
	st.mu.Unlock()
	serr := o.sync.Sync(ctx) // the first look, or a node still behind after a pause: push again
	if w := behind(); w != "" {
		if serr != nil {
			w += " " + oneLine(serr.Error())
		}
		return false, w, nil
	}
	return true, "", nil
}

// proxyNodes are nodes plus every node that runs a proxy (the default
// ingress node and the ones tagged ingress), those that still exist.
func (o *Orchestrator) proxyNodes(ctx context.Context, nodes []string) ([]string, error) {
	out := slices.Clone(nodes)
	dn, err := o.DefaultIngress(ctx)
	if err != nil {
		return nil, err
	}
	out = append(out, dn)
	ing, err := o.listIngressNodes(ctx)
	if err != nil {
		return nil, err // a shorter ack set would pass early
	}
	out = append(out, ing...)
	slices.Sort(out)
	var rerr error
	out = slices.DeleteFunc(slices.Compact(out), func(id string) bool {
		_, err := o.store.Nodes.Get(ctx, id)
		if err != nil && !errors.Is(err, errs.ErrNotFound) {
			rerr = err
		}
		return errors.Is(err, errs.ErrNotFound)
	})
	return out, rerr
}

// nodeLabel is the node's name for a message.
func (o *Orchestrator) nodeLabel(ctx context.Context, id string) string {
	if n, err := o.store.Nodes.Get(ctx, id); err == nil && n.Name != "" {
		return n.Name
	}
	return id
}

// cutoverRoutesAcked is the push wait of the host's serving nodes; the acks
// are kept on the row.
func (o *Orchestrator) cutoverRoutesAcked(ctx context.Context, host string, r *store.IngressCutover) (bool, string, error) {
	nodes, ok, err := o.hostServingNodes(ctx, host)
	if err != nil {
		return false, "", err
	}
	if !ok {
		return false, "Waiting for the serving node to be known.", nil
	}
	done, why, err := o.cutoverPushAcked(ctx, host, nodes)
	if done {
		b, _ := json.Marshal(nodes)
		r.Acks = string(b)
	}
	return done, why, err
}

// hostServingNodes are the nodes whose proxy carries any row of host.
func (o *Orchestrator) hostServingNodes(ctx context.Context, host string) ([]string, bool, error) {
	ds, err := o.domains.List(ctx)
	if err != nil {
		return nil, false, err
	}
	var out []string
	for _, d := range ds {
		if canonHost(d.Host) != host {
			continue
		}
		ns, ok := o.servingNodes(ctx, d.TileID)
		if !ok {
			return nil, false, nil
		}
		out = append(out, ns...)
	}
	slices.Sort(out)
	return slices.Compact(out), true, nil
}

// cutoverProbeFailed says the connector's last probe of host, against gen,
// reached the listener and was not served.
func (o *Orchestrator) cutoverProbeFailed(ctx context.Context, host, gen string) bool {
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil || !bound || b.State != tsActive {
		return false
	}
	s, ok := o.tsRuntimeOf(b.InstallID)
	return ok && s.ProbedGen == gen && s.ProbeFailed[canonHost(host)] != "" && !s.Probed[canonHost(host)]
}

// cutoverProbed says whether the connector reached host through the private
// listener, with verified TLS, after the private route was pushed: its last
// probe is fresh, passed for host, and ran against the plan of this step.
func (o *Orchestrator) cutoverProbed(ctx context.Context, host, gen string) (bool, string) {
	wait := "Waiting for the Tailscale connector to reach " + host + " on its private listener."
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil || !bound || b.State != tsActive {
		return false, wait
	}
	s, ok := o.tsRuntimeOf(b.InstallID)
	if !ok || !s.ProbedOK(host, time.Now()) || s.ProbedGen != gen {
		if why := s.ProbeFailed[canonHost(host)]; ok && why != "" && s.ProbedGen == gen && !s.Probed[canonHost(host)] {
			return false, "Waiting because " + why + "."
		}
		return false, wait
	}
	return true, ""
}

// cutoverSplitApplied says whether the connector holds the plan's split DNS
// state: it reports the generation it applied (Headscale: once the owner
// applied the records). With no connection left to ask (none bound, or it is
// being removed) there is nothing to wait for. A host whose split DNS entry is
// someone else's is blocked by name when it goes private; the other hosts of
// the generation are confirmed (going public there is nothing of ours to remove).
func (o *Orchestrator) cutoverSplitApplied(ctx context.Context, gen, host string, toPrivate bool) (bool, string) {
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil {
		return false, "Waiting for the Tailscale binding to be readable."
	}
	if !bound || b.State != tsActive || b.ConnectorID == "" {
		return true, ""
	}
	s, ok := o.tsRuntimeOf(b.InstallID)
	if !ok || gen == "" || s.DNSGen != gen || (s.DNSChecked != nil && !s.DNSChecked[canonHost(host)]) {
		return false, "Waiting for the Tailscale connector to apply the DNS change."
	}
	if s.DNSWithdrawals[canonHost(host)] {
		return false, "Waiting for review of the interrupted split DNS removal for " + host + ". Check the rule in the Tailscale admin console."
	}
	if toPrivate && s.DNSForeign[canonHost(host)] {
		return false, "Waiting for you to delete the split DNS entry for " + host + " in the Tailscale admin console, under DNS. stackr did not write it."
	}
	return true, ""
}

// ---- public DNS ----

func (o *Orchestrator) cutoverLiveDNS(ctx context.Context, z store.DNSDomain) ([]libdns.RR, error) {
	a, err := o.dnsAccounts(ctx, z.ConnectorID, z.OrgID)
	if err != nil {
		return nil, err
	}
	return o.dns.Live(ctx, z.ConnectorID, a, z.Name)
}

// cutoverRecordsGone runs the records sync and checks that no record stackr
// made is left for host. report is a JSON list of the answers that survive
// (adopted or foreign addresses, CNAMEs, redirects and wildcards): reported,
// never deleted. why is set while stackr's own are still there.
func (o *Orchestrator) cutoverRecordsGone(ctx context.Context, host string) (report, why string, err error) {
	_ = o.reconcileDNS(ctx, nil) // its error is about the zones as a whole; the check below is about this host
	zones, err := o.dns.All(ctx)
	if err != nil {
		return "", "", err
	}
	z, ok := dnscap.ZoneOf(host, zones)
	if !ok {
		return "", "", nil
	}
	name := dnscap.Name(host, z.Name)
	rows, err := o.dns.Records(ctx)
	if err != nil {
		return "", "", err
	}
	for _, r := range rows {
		if r.Zone == z.Name && strings.EqualFold(r.Name, name) && !r.Adopted && r.Kind != store.RecordCustom && (r.Type == "A" || r.Type == "AAAA") {
			return "", "Waiting for the public DNS records to be removed.", nil
		}
	}
	live, err := o.cutoverLiveDNS(ctx, z)
	if err != nil {
		return "", "", err
	}
	var left []dnscap.Ref
	for _, rr := range live {
		if !answers(rr.Name, name) {
			continue
		}
		if answer, ok := dnscap.PublicAnswer(rr); ok {
			left = append(left, answer)
		}
	}
	if len(left) == 0 {
		return "", "", nil
	}
	b, _ := json.Marshal(left)
	return string(b), "", nil
}

// cutoverRecordsWritten runs the records sync and checks that host has the
// records stackr wants for it, with those values (a host outside every
// managed domain has none to check). A conflicting live answer blocks the switch.
func (o *Orchestrator) cutoverRecordsWritten(ctx context.Context, host string) (why string, err error) {
	rerr := o.reconcileDNS(ctx, nil)
	zones, err := o.dns.All(ctx)
	if err != nil {
		return "", err
	}
	z, ok := dnscap.ZoneOf(host, zones)
	if !ok || strings.HasPrefix(host, "*.") {
		return "", nil
	}
	name := dnscap.Name(host, z.Name)
	wants, werr := o.dnsWants(ctx) // partial wants come with an error: a lookup that failed leaves its host held, judged below
	if wants == nil && werr != nil {
		return "", werr // nothing could be worked out: never ready
	}
	held := false
	var need []dnscap.Want
	rows, err := o.dns.Records(ctx)
	if err != nil {
		return "", err
	}
	for _, w := range wants {
		if w.Zone != z.Name || !strings.EqualFold(w.Name, name) {
			continue
		}
		if w.Hold {
			held = true
			continue
		}
		if w.Type != "A" && w.Type != "AAAA" {
			continue
		}
		need = append(need, w)
		if !slices.ContainsFunc(rows, func(r store.DNSRecord) bool {
			return r.Zone == z.Name && strings.EqualFold(r.Name, name) && r.Type == w.Type && dnscap.SameValue(w.Type, r.Value, w.Value)
		}) {
			if rerr != nil {
				return "", rerr
			}
			return "Waiting for the public DNS records to be written.", nil
		}
	}
	if len(need) == 0 {
		if !held {
			return "", nil
		}
		if rerr != nil {
			return "", rerr
		}
		return "Waiting for the public DNS records to be written.", nil
	}
	// Reconciliation may skip unchanged rows. Read the zone once for all
	// addresses of this host before telling the connector to withdraw split DNS.
	live, err := o.cutoverLiveDNS(ctx, z)
	if err != nil {
		return "Waiting for the DNS provider to respond. Private access stays active while Stackr retries.", nil
	}
	// An expected address alongside another public answer can still send
	// visitors elsewhere. Leave provider changes to the zone owner.
	for _, rr := range live {
		if !strings.EqualFold(rr.Name, name) {
			continue
		}
		if _, ok := dnscap.PublicAnswer(rr); !ok {
			continue
		}
		if !slices.ContainsFunc(need, func(w dnscap.Want) bool {
			return strings.EqualFold(rr.Type, w.Type) && dnscap.SameValue(w.Type, rr.Data, w.Value)
		}) {
			return fmt.Sprintf("Waiting for public DNS. Review the unexpected %s record for %s at your DNS provider. Private access stays active while Stackr rechecks the records.", rr.Type, host), nil
		}
	}
	for _, w := range need {
		if !slices.ContainsFunc(live, func(rr libdns.RR) bool {
			return strings.EqualFold(rr.Name, name) && strings.EqualFold(rr.Type, w.Type) && dnscap.SameValue(w.Type, rr.Data, w.Value)
		}) {
			return fmt.Sprintf("Waiting for public DNS. Restore the %s record for %s to %s at your DNS provider. Private access stays active while Stackr rechecks the records.", w.Type, host, w.Value), nil
		}
	}
	return "", nil
}

// answers says whether a record named rname answers for name: itself, or a
// wildcard that covers it. Both are relative to the zone, "@" the apex.
func answers(rname, name string) bool {
	rname, name = strings.ToLower(rname), strings.ToLower(name)
	switch {
	case rname == name:
		return true
	case rname == "*":
		return name != "@"
	case strings.HasPrefix(rname, "*."):
		return strings.HasSuffix(name, rname[1:])
	}
	return false
}

func cutoverReportLine(host, report string) string {
	var as []dnscap.Ref
	_ = json.Unmarshal([]byte(report), &as)
	parts := make([]string, len(as))
	for i, a := range as {
		parts[i] = a.Type + " " + a.Name + " " + a.Value
	}
	return "Review the public DNS records left in place for " + host + " (" + strings.Join(parts, ", ") + ")."
}

// ---- verbs ----

// enqueueFlips starts a cutover for each flipped host, inside the tx of the
// change that flipped it. A host already moving the same way keeps its row.
func enqueueFlips(ctx context.Context, tx store.Tx, flips []IngressFlip) error {
	now := time.Now()
	for _, fl := range flips {
		dir := cutToPublic
		if fl.ToPrivate {
			dir = cutToPrivate
		}
		cur, err := tx.IngressCutovers.Get(ctx, canonHost(fl.Host))
		if err == nil && cur.Direction == dir {
			continue
		} else if err != nil && !errors.Is(err, errs.ErrNotFound) {
			return err
		}
		row := store.IngressCutover{
			Host: canonHost(fl.Host), Direction: dir, Step: stepRoutes, Acks: "[]", StartedAt: now, UpdatedAt: now,
		}
		if err == nil && cur.Direction == cutToPrivate && cur.Step == stepSplit && splitMaybeOut(cur) {
			row.Generation = cutPublished // as cutoverOf: the split entry may still be out
		}
		if err := tx.IngressCutovers.Upsert(ctx, row); err != nil {
			return err
		}
	}
	return nil
}
