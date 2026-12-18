package service

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// tsruntime.go is the stackr side of the Tailscale connector's lifecycle: the
// handoff it polls, the status it posts, the fenced move and the disconnect.

const (
	// tsLeftoverKey is the setting that holds the note of what is left to delete by hand
	// after a disconnect, until the admin dismisses it or a new Tailscale add starts.
	tsLeftoverKey = "tailscale.leftover"

	tsCleanupDone   = "done"
	tsCleanupFailed = "failed"
)

// How long a disconnect waits for the connector's cleanup, and the pause
// between looks (tsRuntime.wait and .poll override them, for tests).
const (
	tsCleanupWait = 60 * time.Second
	tsCleanupPoll = 250 * time.Millisecond
)

// tsFollow is the last try of the connector to follow the default ingress, and why it failed.
type tsFollow struct {
	Tried time.Time
	Err   string
}

// tsRun is what the connector last said of itself.
type tsRun struct {
	Phase      string // joining | joined | failed
	TailnetIP  string
	ListenerOK bool
	DNSGen     string // the plan generation its split DNS applied
	// DNSForeign are the hosts of that generation whose split DNS entry is someone else's: left alone, not applied.
	DNSForeign map[string]bool
	Cleanup    string // none | done | failed
	LoggedOut  bool   // the cleanup logged the device out of the tailnet
	// DeviceDeleted: the connector deleted the machine through the API.
	// DeviceName is the name the tailnet gave the device.
	DeviceDeleted bool
	DeviceName    string
	DeviceID      string // the device's stable id: another one means a new join took over
	Error         string
	At            time.Time
	// Probed are the hosts that passed the connector's last probe (verified
	// TLS and an HTTP answer through the private listener); ProbedGen is the
	// addresses generation it ran against, ProbedAt when it was posted. A
	// connector that posts no list has probed nothing.
	Probed    map[string]bool
	ProbedGen string
	ProbedAt  time.Time
	// ProbeFailed is why a host failed the probe of ProbedGen, in the connector's plain words.
	ProbeFailed map[string]string
}

// Ready is joined and the private listener answering.
func (s tsRun) Ready() bool { return s.Phase == "joined" && s.ListenerOK }

// probedFresh is how long a probe result counts.
const probedFresh = 2 * time.Minute

// ProbedOK says whether host passed the connector's probe and the result is
// still fresh at now.
func (s tsRun) ProbedOK(host string, now time.Time) bool {
	return s.Probed[canonHost(host)] && now.Sub(s.ProbedAt) < probedFresh
}

// tsRuntime is the in-memory status per install.
// ponytail: in memory, per process; the connector posts again within a minute after a panel restart.
type tsRuntime struct {
	mu         sync.Mutex
	by         map[string]tsRun
	contact    map[string]time.Time // install: its last authenticated connector API call
	upd        map[string]tsUpd     // the update of an install: running now, or why the last one failed
	join       map[string]tsUpd     // its connection's join
	rm         map[string]tsUpd     // its removal's retry or force
	inst       map[string]tsUpd     // the pick's install, under the one key ""
	addMu      sync.Mutex           // one connection is added at a time (guard, save, bind)
	remMu      sync.Mutex           // one disconnect at a time
	keyMu      sync.Mutex           // one state key is made at a time
	wait, poll time.Duration
	hosts      func(context.Context) ([]string, bool, error) // a test's fixed host list

	// the panel pause (tspanelwatch.go)
	pauseMu     sync.Mutex
	mv          map[string]tsUpd // the install's move to another node
	jh          map[string]tsUpd // the hold after a first join: until the connector's first report newer than the save
	born        time.Time        // when this process started
	trackID     string
	busySince   time.Time            // a job has blocked without a break since
	lastBusy    time.Time            // the last beat a job blocked
	missSince   map[string]time.Time // install|host: the first status without it after a good probe
	followMu    sync.Mutex           // one look at the default ingress at a time
	follow      map[string]tsFollow  // install: the connector is not on the default ingress; the last try
	offSince    map[string]time.Time // install: the first status of the run of reports that are not "joined"
	beforePatch func()               // a test's hook just before the pause's PATCH
}

func (r *tsRuntime) set(id string, s tsRun) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.by == nil {
		r.by = map[string]tsRun{}
	}
	r.by[id] = s
	if s.Phase == "joined" {
		delete(r.offSince, id)
	} else if _, ok := r.offSince[id]; !ok {
		if r.offSince == nil {
			r.offSince = map[string]time.Time{}
		}
		r.offSince[id] = s.At
	}
}

// touch notes an authenticated call of install id at at.
func (r *tsRuntime) touch(id string, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.contact == nil {
		r.contact = map[string]time.Time{}
	}
	r.contact[id] = at
}

func (r *tsRuntime) get(id string) (tsRun, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.by[id]
	return s, ok
}

// resetCleanup drops what the connector last said of its cleanup, so the next
// answer is the one a removal waits for.
func (r *tsRuntime) resetCleanup(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.by == nil {
		r.by = map[string]tsRun{}
	}
	s := r.by[id]
	s.Cleanup, s.Error = "none", ""
	r.by[id] = s
}

func (r *tsRuntime) forget(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.by, id)
	delete(r.upd, id)
	delete(r.jh, id)
}

// holdJoin marks a first join that was saved: the connector adopts the new
// enrolment on its next poll, and an update before that would lose the device.
// The hold lasts until its first joined or failed report after now, at most
// tsRejoinMax. It is memory only, so a panel restart cannot leave it stuck.
func (r *tsRuntime) holdJoin(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.jh == nil {
		r.jh = map[string]tsUpd{}
	}
	r.jh[id] = tsUpd{Again: true, Ended: time.Now()}
}

// joinHeldLocked says the first join's hold is on; r.mu is held.
func (r *tsRuntime) joinHeldLocked(id string) bool {
	u := r.jh[id]
	return u.Again && time.Since(u.Ended) < tsRejoinMax
}

// finishJoinHold ends the hold when a joined or failed report taken at at is newer than the save.
func (r *tsRuntime) finishJoinHold(id string, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if u := r.jh[id]; u.Again && at.After(u.Ended) {
		delete(r.jh, id)
	}
}

// tsUpd is the server-held state of a job on an install (its update, a join,
// a removal): running, or the refusal of the last try (cleared when the next
// one starts).
type tsUpd struct {
	Running bool
	Err     string
	// Again: the job is a join again of the connected device (new credentials), held
	// until the connector reports another device than Was; Done: that happened.
	Again, Done bool
	Was         string
	// Ended: an update's install move ended well at this time and its new device
	// has not reported yet (Again): the job still owns the row until it does.
	Ended time.Time
	// Started: when a join again began; one that outlives tsJoinMax is ended with an error.
	Started time.Time
}

// tsJoinMax is how long a join again may run before the beat ends it: the
// connector keeps an enrolment waiting for approval for 15 minutes (pendAt),
// so a slower join is dead, with a minute over for the beat and the report.
const tsJoinMax = 16 * time.Minute

const tsRejoinStuck = "The new device did not join. Try again with a new key."

// tsRejoinMax is how long an ended update keeps owning the row while the new device has not reported.
const tsRejoinMax = 5 * time.Minute

// start marks the job in m of install id running; false when one already runs.
func (r *tsRuntime) start(m *map[string]tsUpd, id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if (*m)[id].Running {
		return false
	}
	if *m == nil {
		*m = map[string]tsUpd{}
	}
	(*m)[id] = tsUpd{Running: true}
	return true
}

// end ends the job in m of id, keeping why it failed.
func (r *tsRuntime) end(m *map[string]tsUpd, id, why string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if *m == nil {
		*m = map[string]tsUpd{}
	}
	(*m)[id] = tsUpd{Err: why}
}

func (r *tsRuntime) jobOf(m map[string]tsUpd, id string) tsUpd {
	r.mu.Lock()
	defer r.mu.Unlock()
	return m[id]
}

// startUpdate marks install id updating; false when one already runs.
// It refuses while a join, rejoin, removal or move runs; the check and the
// start are one step under the lock. updateBlock says why.
func (r *tsRuntime) startUpdate(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.upd[id].Running || r.updateBlockLocked(id) != "" {
		return false
	}
	if r.upd == nil {
		r.upd = map[string]tsUpd{}
	}
	r.upd[id] = tsUpd{Running: true}
	return true
}

// updateBlockLocked is the words for the job that keeps an update from
// starting, "" when none does. r.mu is held.
func (r *tsRuntime) updateBlockLocked(id string) string {
	switch {
	case r.join[id].Running, r.joinHeldLocked(id):
		return "Tailscale is still joining. Update it after that."
	case r.rm[id].Running:
		return "Tailscale is being removed."
	case r.mv[id].Running:
		return "Tailscale is still moving. Update it after that."
	}
	return ""
}

// updateBlock is why an update cannot start now, "" when it can.
func (r *tsRuntime) updateBlock(id string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.updateBlockLocked(id)
}

// stopStuckRejoins ends each join again that has run longer than tsJoinMax.
func (r *tsRuntime) stopStuckRejoins(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, j := range r.join {
		if j.Running && j.Again && !j.Started.IsZero() && now.Sub(j.Started) > tsJoinMax {
			r.join[id] = tsUpd{Again: true, Err: tsRejoinStuck}
		}
	}
}

// endUpdate ends the update of id, keeping why it failed.
func (r *tsRuntime) endUpdate(id, why string) { r.end(&r.upd, id, why) }

func (r *tsRuntime) updateOf(id string) tsUpd { return r.jobOf(r.upd, id) }

// updating: the update runs, or it ended and the new device has yet to report.
func (r *tsRuntime) updating(id string) bool {
	u := r.updateOf(id)
	return u.Running || (u.Again && time.Since(u.Ended) < tsRejoinMax)
}

// endUpdateWell ends the update of id that moved the install: the job goes on
// owning the row until the new device reports (finishUpdateJoin).
func (r *tsRuntime) endUpdateWell(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.upd[id] = tsUpd{Again: true, Ended: time.Now()}
}

// finishUpdateJoin ends that wait when a report taken at at says joined or failed.
func (r *tsRuntime) finishUpdateJoin(id string, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if u := r.upd[id]; u.Again && !u.Running && at.After(u.Ended) {
		delete(r.upd, id)
	}
}

// The join of the connection (set before the device joins, cleared when the
// connection is saved or refused) and the removal's retry or force.
func (r *tsRuntime) startJoin(id string) bool    { return r.start(&r.join, id) }
func (r *tsRuntime) endJoin(id, why string)      { r.end(&r.join, id, why) }
func (r *tsRuntime) joinOf(id string) tsUpd      { return r.jobOf(r.join, id) }
func (r *tsRuntime) startInstall() bool          { return r.start(&r.inst, "") }
func (r *tsRuntime) endInstall()                 { r.end(&r.inst, "", "") }
func (r *tsRuntime) installing() bool            { return r.jobOf(r.inst, "").Running }
func (r *tsRuntime) startRemoval(id string) bool { return r.start(&r.rm, id) }
func (r *tsRuntime) endRemoval(id, why string)   { r.end(&r.rm, id, why) }
func (r *tsRuntime) removalOf(id string) tsUpd   { return r.jobOf(r.rm, id) }

// startRejoin marks the connection of install id joining again, from the
// device was; false when a join already runs.
func (r *tsRuntime) startRejoin(id, was string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.join[id].Running {
		return false
	}
	u := r.upd[id]
	if u.Running || (u.Again && time.Since(u.Ended) < tsRejoinMax) { // an update and its join hold exclude it
		return false
	}
	if r.join == nil {
		r.join = map[string]tsUpd{}
	}
	r.join[id] = tsUpd{Running: true, Again: true, Was: was, Started: time.Now()}
	return true
}

// endRejoin ends a join again: why it failed, "" when the new device is up.
func (r *tsRuntime) endRejoin(id, why string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.join[id].Again {
		r.join[id] = tsUpd{Again: true, Done: why == "", Err: why}
	}
}

// seenRejoin forgets how a join again ended (well, or why not): the dialog
// that opens shows no old answer.
func (r *tsRuntime) seenRejoin(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if j := r.join[id]; j.Again && !j.Running {
		delete(r.join, id)
	}
}

// dropRejoin forgets a join again that was refused before it began.
func (r *tsRuntime) dropRejoin(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.join[id].Running && r.join[id].Again {
		delete(r.join, id)
	}
}

// tsWhy is what to tell the admin of err, a job's refusal in plain words;
// generic when err is not one the admin can act on.
func tsWhy(err error, generic string) string {
	if err == nil {
		return ""
	}
	var cf errs.Conflict
	var rf errs.Refused
	if inv, ok := errs.IsInvalid(err); ok {
		return inv.Msg
	} else if errors.As(err, &cf) || errors.As(err, &rf) {
		return err.Error()
	}
	return generic
}

// tsRuntimeOf is the last status of install id; ok false when none came yet.
func (o *Orchestrator) tsRuntimeOf(id string) (tsRun, bool) { return o.ts.get(id) }

// tsStateKey is the install's state encryption key: 32 random bytes made
// once, kept sealed in the settings (a master key rotation re-seals it), so
// it is stable across moves and rotations. Never log it.
func (o *Orchestrator) tsStateKey(ctx context.Context, installID string) (string, error) {
	o.ts.keyMu.Lock()
	defer o.ts.keyMu.Unlock()
	k := tsStateKeyPrefix + installID
	if v, err := o.store.Settings.GetSealed(ctx, k); err != nil || v != "" {
		return v, err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	v := base64.StdEncoding.EncodeToString(raw)
	return v, o.store.Settings.SetSealed(ctx, k, v)
}

// tsBoundTo is the binding when install id is the bound install.
func (o *Orchestrator) tsBoundTo(ctx context.Context, id string) (tsBinding, bool, error) {
	b, ok, err := o.tsBindingOf(ctx)
	if err != nil || !ok || b.InstallID != id {
		return tsBinding{}, false, err
	}
	return b, true, nil
}

// ---- the connector's calls ----

// handoff is GET /v1/handoff: what the connector runs on. Only the bound
// install with its connection gets one; anything else is a 404.
func (a *connAPI) handoff(w http.ResponseWriter, r *http.Request, in store.ConnectorInstall) {
	ctx, o := r.Context(), a.o
	b, bound, err := o.tsBoundTo(ctx, in.ID)
	if err != nil {
		apiFail(w, err)
		return
	}
	if !bound || b.ConnectorID == "" {
		apiErr(w, http.StatusNotFound, "No such call.")
		return
	}
	c, err := o.conns.Of(ctx, nil, b.ConnectorID)
	if err != nil {
		apiFail(w, err)
		return
	}
	var stored struct {
		Settings json.RawMessage `json:"settings"`
	}
	if json.Unmarshal([]byte(c.Settings), &stored) != nil {
		apiFail(w, errors.New("the connection settings are not readable"))
		return
	}
	listener := ""
	if def, err := o.DefaultIngress(ctx); err != nil {
		apiFail(w, err)
		return
	} else if ctl, err := o.controllerID(ctx); err != nil {
		apiFail(w, err)
		return
	} else if ap := privateListenAddr(in, def != ctl); ap.IsValid() {
		listener = ap.String()
	}
	stateKey, err := o.tsStateKey(ctx, in.ID)
	if err != nil {
		apiFail(w, err)
		return
	}
	state := "run"
	if b.State == tsRemoving && b.Detached {
		state = "cleanup"
	}
	if len(stored.Settings) == 0 {
		stored.Settings = json.RawMessage("null")
	}
	apiJSON(w, http.StatusOK, map[string]any{
		"state": state, "connection_id": b.ConnectorID, "settings": stored.Settings, "listener": listener,
		"state_key": stateKey, "headscale_applied": b.HeadscaleApplied,
	})
}

type tsStatusBody struct {
	DeviceID string `json:"device_id"`
	// Retired*: a replaced device was taken off the tailnet (see tsRetiredNote).
	RetiredName      string   `json:"retired_name"`
	RetiredMode      string   `json:"retired_mode"`
	RetiredLoggedOut bool     `json:"retired_logged_out"`
	RetiredDeleted   bool     `json:"retired_deleted"`
	RetiredNote      string   `json:"retired_note"` // what the replaced connection left beyond the device
	Phase            string   `json:"phase"`
	TailnetIP        string   `json:"tailnet_ip"`
	ListenerOK       bool     `json:"listener_ok"`
	DNSGeneration    string   `json:"dns_generation"`
	DNSForeign       []string `json:"dns_foreign"`
	Cleanup          string   `json:"cleanup"`
	LoggedOut        bool     `json:"logged_out"`
	DeviceDeleted    bool     `json:"device_deleted"`
	DeviceName       string   `json:"device_name"`
	Error            string   `json:"error"`
	// Probed and ProbedGeneration: see tsRun.
	Probed           []string `json:"probed"`
	ProbedGeneration string   `json:"probed_generation"`
	// ProbeFailed: host to why its probe failed ("the site answers 502").
	ProbeFailed map[string]string `json:"probe_failed"`
}

// status is POST /v1/status, for the bound install only.
func (a *connAPI) status(w http.ResponseWriter, r *http.Request, in store.ConnectorInstall) {
	ctx, o := r.Context(), a.o
	b, bound, err := o.tsBoundTo(ctx, in.ID)
	if err != nil {
		apiFail(w, err)
		return
	}
	if !bound {
		apiErr(w, http.StatusNotFound, "No such call.")
		return
	}
	var body tsStatusBody
	raw, err := io.ReadAll(r.Body)
	if err == nil && !a.allowWrite(in.ID, len(raw)) {
		apiErr(w, http.StatusTooManyRequests, "Too much written. Try again shortly.")
		return
	}
	if err == nil && len(raw) > 0 && json.Unmarshal(raw, &body) != nil {
		err = errs.Invalidf("body", "The body is not valid JSON.")
	}
	if err == nil {
		err = body.check()
	}
	if err != nil {
		apiFail(w, err)
		return
	}
	if body.Cleanup == "" {
		body.Cleanup = "none"
	}
	s := tsRun{Phase: body.Phase, TailnetIP: body.TailnetIP, ListenerOK: body.ListenerOK, DNSGen: body.DNSGeneration,
		Cleanup: body.Cleanup, LoggedOut: body.LoggedOut,
		DeviceDeleted: body.DeviceDeleted, DeviceName: connectors.PlainText(connectorsTrunc(body.DeviceName)), DeviceID: connectors.PlainText(connectorsTrunc(body.DeviceID)), Error: connectors.PlainText(connectorsTrunc(body.Error)), At: time.Now()}
	if len(body.Probed) > 0 || body.ProbedGeneration != "" { // a probe where nothing passed still ran against its generation
		s.Probed, s.ProbedGen, s.ProbedAt = make(map[string]bool, len(body.Probed)), body.ProbedGeneration, s.At
		for _, h := range body.Probed {
			s.Probed[canonHost(h)] = true
		}
	}
	if len(body.ProbeFailed) > 0 && len(body.ProbeFailed) <= 1000 {
		s.ProbeFailed = make(map[string]string, len(body.ProbeFailed))
		for h, why := range body.ProbeFailed {
			if why = connectors.PlainText(connectorsTrunc(why)); len(why) > 80 {
				why = why[:80]
			}
			s.ProbeFailed[canonHost(h)] = strings.TrimRight(why, ".")
		}
	}
	if len(body.DNSForeign) > 0 {
		s.DNSForeign = make(map[string]bool, len(body.DNSForeign))
		for _, h := range body.DNSForeign {
			s.DNSForeign[canonHost(h)] = true
		}
	}
	prev, _ := o.ts.get(in.ID)
	o.ts.set(in.ID, s)
	if prev.ProbedGen != s.ProbedGen || prev.DNSGen != s.DNSGen || !maps.Equal(prev.Probed, s.Probed) || !maps.Equal(prev.DNSForeign, s.DNSForeign) || !maps.Equal(prev.ProbeFailed, s.ProbeFailed) {
		o.cutoverKick(ctx) // a waiting cutover need not sit out its timer
	}
	o.tsListenerProblem(ctx, in, s, prev)
	if s.Phase == "joined" {
		o.tsRecheck(ctx, b)
	}
	if _, paused := o.tsPauseOf(ctx); paused || o.hasProblem(ctx, warnKey(in.ID, "panel_paused")) {
		// a report while the panel's pause is open: look now, not at the next beat (the watch takes its own lock)
		o.detach(ctx, o.tsPanelWatch)
	}
	if err := o.tsStatusEffects(ctx, b, s, body); err != nil {
		apiFail(w, err)
		return
	}
	if b.State == tsRemoving && b.ConnectorID != "" && s.Cleanup == tsCleanupFailed && b.CleanupError != s.Error {
		_, _ = o.updateRemovingTSBinding(ctx, b.InstallID, b.ConnectorID, func(cur *tsBinding) { cur.CleanupError = s.Error })
	}
	apiOK(w)
}

func connectorsTrunc(s string) string {
	if len(s) > 400 {
		s = s[:400]
	}
	return s
}

func (b tsStatusBody) check() error {
	switch b.Phase {
	case "joining", "joined", "failed":
	default:
		return errs.Invalidf("phase", "The phase is joining, joined or failed.")
	}
	switch b.Cleanup {
	case "", "none", tsCleanupDone, tsCleanupFailed:
	default:
		return errs.Invalidf("cleanup", "The cleanup is none, done or failed.")
	}
	if b.TailnetIP != "" {
		if _, err := netip.ParseAddr(b.TailnetIP); err != nil {
			return errs.Invalidf("tailnet_ip", "The tailnet address is not an IP address.")
		}
	}
	return nil
}

// tsStatusEffects is what a status changes beyond its own state: a join again
// ends when the connector reports another device than the one it replaced (or
// fails), and a replaced device the connector could not delete leaves the
// owner the note of what to delete by hand.
func (o *Orchestrator) tsStatusEffects(ctx context.Context, b tsBinding, s tsRun, body tsStatusBody) error {
	if s.Phase == "joined" || s.Phase == "failed" {
		o.ts.finishUpdateJoin(b.InstallID, s.At)
		o.ts.finishJoinHold(b.InstallID, s.At)
	}
	if j := o.ts.joinOf(b.InstallID); j.Running && j.Again {
		switch {
		case s.Phase == "joined" && s.DeviceID != "" && s.DeviceID != j.Was:
			o.ts.endRejoin(b.InstallID, "")
		case s.Phase == "failed":
			o.ts.endRejoin(b.InstallID, "The new device did not join. Check the connector's warnings.")
		}
	}
	if body.RetiredNote != "" {
		if err := o.addTSLeftover(ctx, connectors.PlainText(connectorsTrunc(body.RetiredNote))); err != nil {
			return err
		}
	}
	if body.RetiredName != "" && !body.RetiredDeleted {
		name := connectors.PlainText(connectorsTrunc(body.RetiredName))
		return o.addTSLeftover(ctx, tsLeftoverText(body.RetiredMode, name, body.RetiredLoggedOut))
	}
	return nil
}

// tsListenerProblem raises xconn.<id>.listener while the connector is joined
// and its private listener is not answering, and clears it when it is. A
// message the connector set itself (it says why) is not overwritten. One
// failed report is no verdict (a blip after an update or a recovery): the
// report before must have failed too.
func (o *Orchestrator) tsListenerProblem(ctx context.Context, in store.ConnectorInstall, s, prev tsRun) {
	key := warnKey(in.ID, "listener")
	switch {
	case s.Ready():
		o.clearProblem(ctx, key)
	case s.Phase == "joined" && prev.Phase == "joined" && !prev.ListenerOK && !o.hasProblem(ctx, key):
		o.openProblem(ctx, key, SevWarning, cmpLabel(in)+": the private listener is not answering.")
	}
}

// ---- move fence ----

// fenceConnector stops the install's containers on nodeID and confirms none
// is left, so a move never runs one identity twice. A node that cannot be
// asked refuses. A missing node record is no proof it stopped: only a node
// that was forgotten on purpose has nothing to stop.
func (o *Orchestrator) fenceConnector(ctx context.Context, id, nodeID string) error {
	if _, err := o.store.Nodes.Get(ctx, nodeID); errors.Is(err, errs.ErrNotFound) {
		fs, err := o.store.ForgottenNodes.List(ctx)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(fs, func(f store.ForgottenNode) bool { return f.ID == nodeID }) {
			return nil
		}
		return errs.Conflictf("Its old server is not in the cluster and was not forgotten, so the Tailscale connector cannot be shown stopped there. Starting it elsewhere would run the same device twice. Forget that server first, then try again.")
	} else if err != nil {
		return err
	}
	if ok, err := o.nodeAskable(ctx, nodeID); err != nil {
		return err
	} else if !ok {
		return errs.Conflictf("Its old server is not reachable, so the Tailscale connector cannot be stopped there first. Starting it elsewhere would run the same device twice. Bring that server back, or forget it, then try again.")
	}
	nctx := WithNode(ctx, nodeID)
	cs, err := o.connectorContainers(ctx, id, nodeID)
	if err != nil {
		return err
	}
	for _, c := range cs {
		if err := o.docker.StopRemove(nctx, c.ID); err != nil && !errors.Is(err, docker.ErrNotFound) {
			return err
		}
	}
	left, err := o.connectorContainers(ctx, id, nodeID)
	if err != nil {
		return err
	}
	if len(left) > 0 {
		return errs.Conflictf("The Tailscale connector is still running on its old server. Try again.")
	}
	return nil
}

// tsFollowDefault moves the bound install to the (new) default ingress node,
// connected or not: a later connection finds it in place.
//
// It is tried at once by the click that changed the default (by is that admin),
// and again by the reconcile beat (tsFollowWatch) with a gap until it works.
func (o *Orchestrator) tsFollowDefault(ctx context.Context, by *Principal) error {
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil || !bound || b.State != tsActive {
		return err
	}
	def, err := o.DefaultIngress(ctx)
	if err != nil {
		return err
	}
	in, err := o.extconn.Get(ctx, b.InstallID)
	if err != nil || in.NodeID == def {
		return err
	}
	return o.tsMoveToDefault(ctx, by, in, def, time.Now())
}

// tsMoveToDefault is one try of the move, kept in the follow state: its time and reason.
func (o *Orchestrator) tsMoveToDefault(ctx context.Context, by *Principal, in store.ConnectorInstall, def string, now time.Time) error {
	_, err := o.moveConnector(ctx, by, nil, in.ID, def)
	if cur, gerr := o.extconn.Get(ctx, in.ID); err != nil && gerr == nil && cur.NodeID == def {
		err = nil // the click and the beat tried at once: the other one moved it
	}
	o.ts.mu.Lock()
	if o.ts.follow == nil {
		o.ts.follow = map[string]tsFollow{}
	}
	f := tsFollow{Tried: now}
	if err != nil {
		f.Err = oneLine(err.Error())
	}
	o.ts.follow[in.ID] = f
	o.ts.mu.Unlock()
	if err != nil {
		o.tsFollowProblem(ctx, in, def, f.Err)
		return errs.Conflictf("The default ingress moved, but the Tailscale connector did not follow: %s", oneLine(err.Error()))
	}
	o.clearProblem(ctx, warnKey(in.ID, "follow_default"))
	return nil
}

// tsFollowProblem says which server the connector is still on and that private sites stay closed.
func (o *Orchestrator) tsFollowProblem(ctx context.Context, in store.ConnectorInstall, def, why string) {
	o.openProblem(ctx, warnKey(in.ID, "follow_default"), SevWarning,
		"The Tailscale connector is still on "+o.nodeName(ctx, in.NodeID)+", not on the default ingress "+o.nodeName(ctx, def)+", so private sites stay closed. Last try: "+why)
}

// tsFollowWatch is the reconcile beat's look at the connector's server: while it differs from the
// default ingress and no job runs on it, the move is tried again every tsPauseRetry. A restart
// of the panel between the switch and the move finds the difference here. It never touches a
// connection that is being removed, nor an install a job works on; it clears by itself when the
// connector is on the default ingress (it followed, or the default moved back).
func (o *Orchestrator) tsFollowWatch(ctx context.Context) { o.tsFollowWatchAt(ctx, time.Now()) }

func (o *Orchestrator) tsFollowWatchAt(ctx context.Context, now time.Time) {
	if !o.ts.followMu.TryLock() {
		return
	}
	defer o.ts.followMu.Unlock()
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil {
		return
	}
	o.ts.mu.Lock()
	known := make([]string, 0, len(o.ts.follow))
	for id := range o.ts.follow {
		known = append(known, id)
	}
	o.ts.mu.Unlock()
	if !bound || b.State != tsActive {
		for _, id := range known { // the connection is gone or being removed: nothing to follow
			o.forgetFollow(ctx, id)
		}
		if bound { // after a restart nothing is known, the problem is still there
			o.forgetFollow(ctx, b.InstallID)
		}
		return
	}
	def, err := o.DefaultIngress(ctx)
	if err != nil {
		return
	}
	in, err := o.extconn.Get(ctx, b.InstallID)
	if err != nil {
		return
	}
	if in.NodeID == def {
		o.forgetFollow(ctx, in.ID)
		return
	}
	if o.tsBusyNow(in.ID) {
		return // an update, join, removal or move runs: not fought
	}
	o.ts.mu.Lock()
	f, tried := o.ts.follow[in.ID]
	o.ts.mu.Unlock()
	if tried && now.Sub(f.Tried) < tsPauseRetry {
		return
	}
	_ = o.tsMoveToDefault(ctx, nil, in, def, now)
}

func (o *Orchestrator) forgetFollow(ctx context.Context, id string) {
	o.ts.mu.Lock()
	delete(o.ts.follow, id)
	o.ts.mu.Unlock()
	o.clearProblem(ctx, warnKey(id, "follow_default"))
}

// tsApplyLimits sets the install's memory (MB) and CPU when they differ from
// its own (zero keeps its own). undo puts the old ones back.
func (o *Orchestrator) tsApplyLimits(ctx context.Context, installID string, memMB int, cpu float64) (undo func(), err error) {
	in, err := o.extconn.Get(ctx, installID)
	if err != nil {
		return nil, err
	}
	mem, cores := cmp.Or(memMB, in.MemoryMB), cmp.Or(cpu, in.CPULimit)
	if mem == in.MemoryMB && cores == in.CPULimit {
		return func() {}, nil
	}
	if _, err := o.setConnectorLimits(ctx, nil, nil, installID, mem, cores); err != nil {
		return nil, err
	}
	return func() {
		_, _ = o.setConnectorLimits(context.WithoutCancel(ctx), nil, nil, installID, in.MemoryMB, in.CPULimit)
	}, nil
}

// ---- disconnect ----

// RemoveConnectorNote is RemoveConnector with a force flag (an admin finishes
// without the connector's cleanup) and the words to show afterwards.
func (o *Orchestrator) RemoveConnectorNote(ctx context.Context, orgID *string, id string, force bool) (string, error) {
	return o.removeConnector(ctx, orgID, id, force)
}

// tsDisconnect removes the bound connection: private serving closes (the
// binding is "removing", so the plan blocks every private host), the
// connector cleans up at the provider while its credentials still exist, and
// only then does the connection go. A failure keeps the row for a retry.
func (o *Orchestrator) tsDisconnect(ctx context.Context, orgID *string, b tsBinding, force bool) (string, error) {
	o.ts.remMu.Lock()
	defer o.ts.remMu.Unlock()
	// another disconnect may have finished while this waited
	id := b.ConnectorID
	cur, bound, err := o.tsBindingOf(ctx)
	if err != nil {
		return "", err
	}
	if !bound || cur.ConnectorID != id {
		return "", nil
	}
	b = cur
	if b.State != tsRemoving {
		b.State, b.CleanupError = tsRemoving, ""
		if err := o.saveTSBinding(ctx, b); err != nil {
			return "", err
		}
		o.ts.resetCleanup(b.InstallID)
	}
	// private serving closes first: the proxy renders without the listener, then leaves the
	// network. The connector's provider cleanup is authorized only once that is confirmed.
	if err := o.detachProxyPrivate(ctx, b.InstallID); err != nil && !force {
		return "", errs.Conflictf("Private serving could not be closed: %s The connection is kept and the removal can be retried.", oneLine(err.Error()))
	} else if err == nil && !b.Detached {
		b.Detached = true
		if err := o.saveTSBinding(ctx, b); err != nil {
			return "", err
		}
	}
	if !force {
		if err := o.tsWaitCleanup(ctx, b.InstallID); err != nil {
			b.CleanupError = err.Error()
			_ = o.saveTSBinding(context.WithoutCancel(ctx), b)
			o.openProblem(ctx, warnKey(b.InstallID, "cleanup"), SevWarning, "Tailscale could not be cleaned up: "+err.Error()+" It is retried.")
			return "", errs.Conflictf("Tailscale could not be cleaned up: %s The connection is kept and the removal is retried.", err.Error())
		}
	}
	note := o.tsLeftoverNote(ctx, b) // before the finish forgets the connector's report
	if force {                       // the connection's credentials are still here: take our split DNS entries off first
		mode, left, unknown := o.tsForceCleanup(ctx, b)
		// the one note: what the connector's own finished cleanup says, unless entries may be left
		if s, _ := o.ts.get(b.InstallID); s.Cleanup != tsCleanupDone || len(left) > 0 || unknown {
			note = tsForceText(mode, o.tsDeviceName(ctx, b, s), left, unknown)
		}
	}
	if err := o.tsFinishRemoval(ctx, orgID, b, note); err != nil {
		return "", err
	}
	return note, nil
}

// tsWaitCleanup waits for the connector to report its cleanup done.
func (o *Orchestrator) tsWaitCleanup(ctx context.Context, installID string) error {
	deadline := time.NewTimer(cmp.Or(o.ts.wait, tsCleanupWait))
	defer deadline.Stop()
	tick := time.NewTicker(cmp.Or(o.ts.poll, tsCleanupPoll))
	defer tick.Stop()
	for {
		if s, ok := o.ts.get(installID); ok {
			if s.Cleanup == tsCleanupDone {
				return nil
			}
			if s.Cleanup == tsCleanupFailed {
				// the connector goes on retrying and the retry loop finishes the removal when it
				// lands; waiting out the minute for a failure only hides it
				return errors.New(strings.TrimRight(s.Error, ".") + ".")
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return errors.New("The connector did not confirm the cleanup in time.") //nolint:staticcheck // shown as is
		case <-tick.C:
		}
	}
}

// tsFinishRemoval deletes the connection and frees the binding of it; note is what is left to delete by hand.
func (o *Orchestrator) tsFinishRemoval(ctx context.Context, orgID *string, b tsBinding, note string) error {
	ctx = context.WithoutCancel(ctx)
	if err := o.conns.Remove(ctx, orgID, b.ConnectorID); err != nil && !errors.Is(err, errs.ErrNotFound) {
		return err
	}
	if note != "" {
		if err := o.addTSLeftover(ctx, note); err != nil {
			return err
		}
	}
	if err := o.saveTSBinding(ctx, tsBinding{InstallID: b.InstallID, State: tsActive, HeadscaleApplied: b.HeadscaleApplied, Uninstalling: b.Uninstalling}); err != nil {
		return err
	}
	o.clearProblem(ctx, warnKey(b.InstallID, "cleanup"))
	o.clearProblem(ctx, warnKey(b.InstallID, "listener"))
	o.clearProblem(ctx, warnKey(b.InstallID, "panel_paused"))
	_ = o.store.Settings.Delete(ctx, tsPauseKey)
	o.ts.forget(b.InstallID)
	o.refreshBlocked(ctx)
	return nil
}

// tsRetryCleanup is the reconcile loop's look at a removal that did not
// finish: the connector keeps retrying its cleanup, and once it says done the
// connection goes and, as the Remove button does, the install with it.
func (o *Orchestrator) tsRetryCleanup(ctx context.Context) {
	id := o.tsRetryConnection(ctx)
	if id == "" {
		return
	}
	// after the removal lock is let go: removeConnectorInstall takes the install's own first
	if _, err := o.removeConnectorInstall(context.WithValue(ctx, resumeKey{}, true), nil, nil, id, false, true); err != nil {
		slog.Warn("tailscale: removal retry: install not removed", "err", err)
	}
}

// tsRetryConnection looks once at a removing connection; it returns the
// install id when the connection is gone and the install is left to remove.
func (o *Orchestrator) tsRetryConnection(ctx context.Context) string {
	if !o.ts.remMu.TryLock() {
		return ""
	}
	defer o.ts.remMu.Unlock()
	b, bound, err := o.tsBindingOf(ctx)
	if err == nil && !bound {
		// the binding went with an uninstall that did not finish: its install goes now
		if id, ok, _ := o.store.Settings.Get(ctx, tsUninstallKey); ok && id != "" {
			if _, gerr := o.extconn.Get(ctx, id); gerr == nil {
				return id
			} else if errors.Is(gerr, errs.ErrNotFound) {
				_ = o.store.Settings.Delete(ctx, tsUninstallKey)
			}
		}
		return ""
	}
	if err == nil && bound && b.State == tsActive && b.ConnectorID == "" && b.Uninstalling {
		return b.InstallID // the connection is gone, the uninstall that asked for it did not finish: the install goes now
	}
	if err != nil || !bound || b.State != tsRemoving || b.ConnectorID == "" {
		return ""
	}
	if !b.Uninstalling { // a removal an earlier version began: only an uninstall ever reached the removing state
		b.Uninstalling = true
		if err := o.saveTSBinding(ctx, b); err != nil {
			return ""
		}
	}
	// a crash between the connection's delete and the binding's save: the row is gone, finish
	if _, err := o.conns.Of(ctx, nil, b.ConnectorID); errors.Is(err, errs.ErrNotFound) {
		if err := o.tsFinishRemoval(ctx, nil, b, o.tsLeftoverNote(ctx, b)); err != nil {
			slog.Warn("tailscale: removal retry", "err", err)
			return ""
		}
		return b.InstallID
	}
	if !b.Detached {
		if err := o.detachProxyPrivate(ctx, b.InstallID); err != nil {
			slog.Warn("tailscale: removal retry: private serving not closed", "err", err)
			return ""
		}
		b.Detached = true
		if err := o.saveTSBinding(ctx, b); err != nil {
			return ""
		}
	}
	s, _ := o.ts.get(b.InstallID)
	switch s.Cleanup {
	case tsCleanupDone:
		if err := o.tsFinishRemoval(ctx, nil, b, o.tsLeftoverNote(ctx, b)); err != nil {
			slog.Warn("tailscale: removal retry", "err", err)
			return ""
		}
		return b.InstallID
	case tsCleanupFailed:
		if b.CleanupError != s.Error {
			b.CleanupError = s.Error
			_ = o.saveTSBinding(ctx, b)
		}
	}
	return ""
}

// RetryTailscaleCleanup is the admin's explicit retry of a removal whose
// cleanup failed: the connector's last answer is dropped and its next one
// waited for, as the first try did. The retry is held on the server while it
// runs, so any screen that draws meanwhile shows it. It ends as the Remove
// button does: connection, binding and install gone, the leftover note
// written; the note comes back.
func (o *Orchestrator) RetryTailscaleCleanup(ctx context.Context, by *Principal) (string, error) {
	if err := o.connAuth(by, nil); err != nil {
		return "", err
	}
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil {
		return "", err
	}
	if !bound || b.State != tsRemoving || b.ConnectorID == "" {
		return "", errs.Conflictf("Tailscale is not being removed.")
	}
	if !o.ts.startRemoval(b.InstallID) {
		return "", errs.Conflictf("Tailscale is already being removed.")
	}
	note, err := o.retryCleanup(ctx, b)
	o.ts.endRemoval(b.InstallID, tsWhy(err, "The retry failed. Check the server log."))
	return note, err
}

func (o *Orchestrator) retryCleanup(ctx context.Context, b tsBinding) (string, error) {
	o.ts.remMu.Lock()
	if cur, bound, err := o.tsBindingOf(ctx); err == nil && bound && cur.ConnectorID == b.ConnectorID {
		cur.CleanupError = ""
		_ = o.saveTSBinding(ctx, cur)
	}
	o.ts.resetCleanup(b.InstallID)
	o.ts.remMu.Unlock()
	return o.removeConnectorInstall(ctx, nil, nil, b.InstallID, false, true)
}

// removeConnector is RemoveConnector; the bound Tailscale connection goes
// through tsDisconnect.
func (o *Orchestrator) removeConnector(ctx context.Context, orgID *string, id string, force bool) (string, error) {
	c, err := o.conns.Of(ctx, orgID, id)
	if err != nil {
		return "", err
	}
	if b, bound, err := o.tsBindingOf(ctx); err != nil {
		return "", err
	} else if bound && b.ConnectorID == id {
		return o.removeConnectorInstall(ctx, nil, nil, b.InstallID, force, true)
	}
	return "", o.removeConnectorPlain(ctx, orgID, id, c)
}

// joinHeld says a saved first join waits for the connector's first report.
func (r *tsRuntime) joinHeld(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.joinHeldLocked(id)
}
