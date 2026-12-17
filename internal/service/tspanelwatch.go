package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/tsapi"
)

// tspanelwatch.go keeps the panel's name from being stranded. With
// panel_tailscale on, the tailnet's split DNS sends the panel host to the
// connector's DNS server. When the connector is dead nobody answers, so after
// a silence stackr removes that one split DNS entry itself (Tailscale mode)
// or says what to remove by hand (Headscale). The panel is paused until a
// probe posted after the pause reached it over the private path.

const (
	tsPauseKey    = "tailscale.panel_pause"
	tsSilence     = 3*time.Minute + 20*time.Second // no contact from the bound install for this long: 3 min, plus the gap between its polls
	tsJobCap      = 15 * time.Minute               // one continuous job blocks the pause for at most this
	tsPauseRetry  = 2 * time.Minute                // between tries of a failed removal
	tsPauseBudget = 20 * time.Second               // one removal attempt
	tsForceBudget = 10 * time.Second               // the force uninstall's cleanup
	tsPausedWord  = "Panel over Tailscale is paused, the connector is not answering."
	// tsPausedOff is the word when the connector answers but its device is not on the tailnet
	// (logged out, deleted, or waiting for approval).
	tsPausedOff = "Panel over Tailscale is paused, the Tailscale device is not on the tailnet."
	tsOffHint   = " Join it again, or approve it in Tailscale."
)

// tsPause is the persisted pause, bound to the install, connection and host it was made for.
type tsPause struct {
	InstallID    string    `json:"install_id"`
	ConnectionID string    `json:"connection_id"`
	Host         string    `json:"host"`
	At           time.Time `json:"at"`      // probes posted after this can resume it
	Tried        time.Time `json:"tried"`   // the last removal attempt
	Done         bool      `json:"done"`    // the entry is gone, was never there, or is not ours
	Foreign      bool      `json:"foreign"` // the live entry is someone else's
	Failed       bool      `json:"failed"`  // the removal failed: delete it by hand
	Off          bool      `json:"-"`       // the connector answers, its device is not on the tailnet: only the words differ, read live
}

// lead is the first words of the pause: what is true now.
func (m tsPause) lead() string {
	if m.Off {
		return tsPausedOff
	}
	return tsPausedWord
}

// tsWatch is what the beat knows of the bound connection.
type tsWatch struct {
	b      tsBinding
	host   string
	mode   string
	id     string // OAuth client
	secret string
}

// tsWatchOf reads the facts the pause rests on; ok false when it does not apply
// (the switch is off, nothing is bound, active and connected, or no panel host).
func (o *Orchestrator) tsWatchOf(ctx context.Context) (tsWatch, bool) {
	on, err := o.settings.Get(ctx, "panel_tailscale")
	if err != nil || on != "true" {
		return tsWatch{}, false
	}
	host, err := o.settings.Get(ctx, "panel_domain")
	if err != nil || canonHost(host) == "" {
		return tsWatch{}, false
	}
	b, bound, err := o.tsBindingOf(ctx)
	// a connection being removed still has its entry: a removal that failed must not strand the panel's name
	if err != nil || !bound || (b.State != tsActive && b.State != tsRemoving) || b.ConnectorID == "" {
		return tsWatch{}, false
	}
	w := tsWatch{b: b, host: canonHost(host)}
	w.mode, w.id, w.secret = o.tsConnCreds(ctx, b)
	return w, true
}

// tsConnCreds is the connection's mode and OAuth client; never log them.
func (o *Orchestrator) tsConnCreds(ctx context.Context, b tsBinding) (mode, id, secret string) {
	c, err := o.conns.Of(ctx, nil, b.ConnectorID)
	if err != nil {
		return "", "", ""
	}
	var st struct {
		Settings struct {
			Mode   string `json:"mode"`
			ID     string `json:"oauth_client_id"`
			Secret string `json:"oauth_secret"`
		} `json:"settings"`
	}
	_ = json.Unmarshal([]byte(c.Settings), &st)
	return st.Settings.Mode, st.Settings.ID, st.Settings.Secret
}

func (o *Orchestrator) tsPauseOf(ctx context.Context) (tsPause, bool) {
	raw, ok, err := o.store.Settings.Get(ctx, tsPauseKey)
	var m tsPause
	if err != nil || !ok || raw == "" || json.Unmarshal([]byte(raw), &m) != nil {
		return tsPause{}, false
	}
	return m, true
}

func (o *Orchestrator) saveTSPause(ctx context.Context, m tsPause) {
	raw, _ := json.Marshal(m)
	if err := o.store.Settings.Set(ctx, tsPauseKey, string(raw)); err != nil {
		slog.Warn("tailscale: pause not kept", "err", err)
	}
}

func (m tsPause) of(w tsWatch) bool {
	return m.InstallID == w.b.InstallID && m.ConnectionID == w.b.ConnectorID && m.Host == w.host
}

// verifiedSince says a probe posted after the pause reached the panel host.
func (m tsPause) verifiedSince(s tsRun, ok bool, now time.Time) bool {
	return ok && s.ProbedOK(m.Host, now) && s.ProbedAt.After(m.At)
}

// ---- silence ----

// tsBusyNow is whether a server-held job runs for install id: an update (with
// the join hold after it), a join or rejoin, a removal, or the move of the
// connector to another node.
func (o *Orchestrator) tsBusyNow(id string) bool {
	return o.ts.updating(id) || o.ts.joinOf(id).Running || o.ts.removalOf(id).Running || o.ts.jobOf(o.ts.mv, id).Running || o.ts.joinHeld(id)
}

// tsTrack is called once a beat: it notes while a job blocks, and for how
// long without a break, so a stuck job stops blocking after tsJobCap.
func (o *Orchestrator) tsTrack(id string, now time.Time) {
	t := &o.ts
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.trackID != id {
		t.trackID, t.busySince, t.lastBusy = id, time.Time{}, time.Time{}
	}
	if !o.tsBusyLocked(id) {
		t.busySince = time.Time{}
		return
	}
	if t.busySince.IsZero() {
		t.busySince = now
	}
	if now.Sub(t.busySince) <= tsJobCap {
		t.lastBusy = now
	}
}

// tsBusyLocked is tsBusyNow with ts.mu held.
func (o *Orchestrator) tsBusyLocked(id string) bool {
	t := &o.ts
	u := t.upd[id]
	return u.Running || (u.Again && time.Since(u.Ended) < tsRejoinMax) || t.join[id].Running || t.rm[id].Running || t.mv[id].Running || t.joinHeldLocked(id)
}

// noteProbeOK ends the count of a loss: host passed a probe.
func (r *tsRuntime) noteProbeOK(id, host string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.missSince, id+"|"+canonHost(host))
}

// tsHoldProbe says the stored "probed" answer for host still stands: a job runs,
// or less than tsSilence passed since the first status that came without host
// after a good probe (or since the end of the last job). A status that is only
// old is no miss: a dead connector is the pause's job, and a pause of the
// connector must not eat the time. s is the install's latest status.
func (o *Orchestrator) tsHoldProbe(id, host string, s tsRun, now time.Time) bool {
	t := &o.ts
	t.mu.Lock()
	defer t.mu.Unlock()
	if o.tsBusyLocked(id) && (t.busySince.IsZero() || now.Sub(t.busySince) <= tsJobCap) {
		return true
	}
	if s.Probed[canonHost(host)] {
		return true // a good status that went stale
	}
	k := id + "|" + canonHost(host)
	since, ok := t.missSince[k]
	if !ok {
		if t.missSince == nil {
			t.missSince = map[string]time.Time{}
		}
		since = s.At
		t.missSince[k] = since
	}
	if t.lastBusy.After(since) {
		since = t.lastBusy
	}
	return now.Sub(since) < tsSilence
}

// tsSilent says the bound install was not heard for tsSilence, counted from
// the latest of its last status, its last call on the connector API (it polls
// every 15 s though a status comes every 60 s), this process's start and the
// end of the last job, and that no job blocks now. A connector that polls but
// posts no status is alive, so it is not silent.
func (o *Orchestrator) tsSilent(id string, now time.Time) bool {
	t := &o.ts
	t.mu.Lock()
	since, capped := t.lastBusy, !t.busySince.IsZero() && now.Sub(t.busySince) > tsJobCap
	born := t.born
	s, heard := t.by[id], t.contact[id]
	busy := o.tsBusyLocked(id) && !capped
	t.mu.Unlock()
	if busy {
		return false
	}
	for _, x := range []time.Time{s.At, heard, born} {
		if x.After(since) {
			since = x
		}
	}
	return now.Sub(since) >= tsSilence
}

// tsOffTailnet says the bound install keeps reporting, but not "joined" (its device was logged out,
// deleted or waits for approval), for tsSilence without a break: counted from the latest of the first
// such report, the end of the last job and this process's start, and no job blocks now.
func (o *Orchestrator) tsOffTailnet(id string, now time.Time) bool {
	t := &o.ts
	t.mu.Lock()
	since, capped := t.offSince[id], !t.busySince.IsZero() && now.Sub(t.busySince) > tsJobCap
	last, born := t.lastBusy, t.born
	busy := o.tsBusyLocked(id) && !capped
	t.mu.Unlock()
	if since.IsZero() || busy {
		return false
	}
	for _, x := range []time.Time{last, born} {
		if x.After(since) {
			since = x
		}
	}
	return now.Sub(since) >= tsSilence
}

// tsOffNow is the live reason: the install reports, fresh, and is not joined. Only words depend on it.
func (o *Orchestrator) tsOffNow(id string, now time.Time) bool {
	s, ok := o.ts.get(id)
	return ok && s.Phase != "joined" && now.Sub(s.At) < tsSilence
}

// tsQuiet is silence or a device that is off the tailnet: either way nothing answers the panel's name.
func (o *Orchestrator) tsQuiet(id string, now time.Time) bool {
	return o.tsSilent(id, now) || o.tsOffTailnet(id, now)
}

// tsDead says the connector is not answering for the panel: a marker of this
// install, connection and host holds until a status newer than the marker
// arrives (a panel restart does not give the dead connector a new grace),
// else the plain silence rule.
func (o *Orchestrator) tsDead(w tsWatch, m tsPause, hasM bool, now time.Time) bool {
	if hasM && m.of(w) {
		// a newer status ends it, unless that status is still not "joined"
		if s, ok := o.ts.get(w.b.InstallID); !ok || !s.At.After(m.At) || s.Phase != "joined" {
			return true
		}
	}
	return o.tsQuiet(w.b.InstallID, now)
}

// ---- the beat ----

// tsPanelWatch is the reconcile loop's look at the panel's name.
func (o *Orchestrator) tsPanelWatch(ctx context.Context) { o.tsPanelWatchAt(ctx, time.Now()) }

func (o *Orchestrator) tsPanelWatchAt(ctx context.Context, now time.Time) {
	if !o.ts.pauseMu.TryLock() {
		return
	}
	defer o.ts.pauseMu.Unlock()
	if b, bound, _ := o.tsBindingOf(ctx); bound && (b.State == tsActive || b.State == tsRemoving) {
		o.tsTrack(b.InstallID, now) // also with the panel switch off: the row says "not answering" by it
	}
	m, hasM := o.tsPauseOf(ctx)
	w, ok := o.tsWatchOf(ctx)
	if !ok || (hasM && !m.of(w)) {
		if hasM {
			o.dropTSPause(ctx)
			o.clearProblem(ctx, warnKey(m.InstallID, "panel_paused"))
		}
		if b, bound, _ := o.tsBindingOf(ctx); bound {
			o.clearProblem(ctx, warnKey(b.InstallID, "panel_paused"))
		}
		if !ok {
			return
		}
		hasM = false
	}
	key := warnKey(w.b.InstallID, "panel_paused")
	s, haveS := o.ts.get(w.b.InstallID)
	silent := o.tsDead(w, m, hasM, now)
	m.Off = o.tsOffNow(w.b.InstallID, now)
	switch {
	case hasM && m.verifiedSince(s, haveS, now):
		// the connector is back and reached the panel: it writes its entry through its normal sync
		o.dropTSPause(ctx)
		o.clearProblem(ctx, key)
	case hasM:
		if silent && !m.Done && now.Sub(m.Tried) >= tsPauseRetry {
			o.tsRemoveEntry(ctx, w, &m, now)
			silent = o.tsDead(w, m, true, now)
		}
		o.tsPauseProblem(ctx, m, silent, key)
	case !silent:
		o.clearProblem(ctx, key)
	case w.mode == "headscale":
		o.openProblem(ctx, key, SevWarning, tsHeadscaleText(o.tsOffNow(w.b.InstallID, now)))
	case w.mode == "tailscale":
		m = tsPause{InstallID: w.b.InstallID, ConnectionID: w.b.ConnectorID, Host: w.host, At: now, Tried: now, Off: m.Off}
		// the plan holds the panel's entry back first, then the entry goes
		o.saveTSPause(ctx, m)
		o.keepPanelSplitOff(ctx, w)
		if o.tsRemoveEntry(ctx, w, &m, now) {
			o.dropTSPause(ctx) // the connector answered while we looked: no pause
			return
		}
		o.tsPauseProblem(ctx, m, true, key)
	}
}

// keepPanelSplitOff stores "no split" for the panel host, so a restart does not bring the stored answer back.
func (o *Orchestrator) keepPanelSplitOff(ctx context.Context, w tsWatch) {
	raw, _ := json.Marshal(panelSplit{InstallID: w.b.InstallID, ConnectionID: w.b.ConnectorID, Host: w.host})
	_ = o.store.Settings.Set(ctx, panelSplitKey, string(raw))
}

const tsHeadscaleDead = "The connector is not answering. Remove the panel's line from Headscale's records file."
const tsHeadscaleOff = "The Headscale device is not on the tailnet. Remove the panel's line from Headscale's records file."

func tsHeadscaleText(off bool) string {
	if off {
		return tsHeadscaleOff
	}
	return tsHeadscaleDead
}

// tsPauseText is what the pause says, "" while the connector is not silent.
func tsPauseText(m tsPause) string {
	switch {
	case m.Foreign:
		return m.lead() + " Its split DNS entry for " + m.Host + " is not stackr's, so it stays. Delete it in the Tailscale admin console under DNS, or turn Tailscale off on the device to open the panel."
	case m.Failed:
		return m.lead() + " Delete the split DNS entry for " + m.Host + " in the Tailscale admin console under DNS, or turn Tailscale off on the device to open the panel."
	}
	if m.Off {
		return tsPausedOff + tsOffHint
	}
	return tsPausedWord
}

// tsPauseLine is tsPauseText as one problem line. What to do is on the panel
// switch's note (TailscalePanelNote), which the problem links to.
func tsPauseLine(m tsPause) string {
	switch {
	case m.Foreign:
		return "Panel over Tailscale is paused. The split DNS entry for " + m.Host + " is not stackr's, so it stays."
	case m.Failed:
		return "Panel over Tailscale is paused. Its split DNS entry for " + m.Host + " could not be removed."
	}
	return m.lead()
}

func (o *Orchestrator) tsPauseProblem(ctx context.Context, m tsPause, silent bool, key string) {
	if silent {
		o.openProblem(ctx, key, SevWarning, tsPauseLine(m))
		return
	}
	o.clearProblem(ctx, key)
}

// TailscalePanelNote is the line at the panel switch while the panel's tailnet
// way is paused (Tailscale) or its records line is stale (Headscale), "" when not.
func (o *Orchestrator) TailscalePanelNote(ctx context.Context) string {
	w, ok := o.tsWatchOf(ctx)
	if !ok {
		return ""
	}
	m, has := o.tsPauseOf(ctx)
	now := time.Now()
	if !o.tsDead(w, m, has, now) {
		return ""
	}
	off := o.tsOffNow(w.b.InstallID, now)
	if has && m.of(w) {
		m.Off = off
		return tsPauseText(m)
	}
	if w.mode == "headscale" {
		return tsHeadscaleText(off)
	}
	return ""
}

// TailscalePanelLine is the line under the panel switch on the Admin row: the
// pause or Headscale note, else the held note, else "". The row and its live
// stream both read it, so a change in either shows at once.
func (o *Orchestrator) TailscalePanelLine(ctx context.Context) (string, error) {
	if n := o.TailscalePanelNote(ctx); n != "" {
		return n, nil
	}
	held, err := o.PanelSplitHeldBack(ctx)
	if err != nil || !held {
		return "", err
	}
	return PanelHeldNote, nil
}

// ---- the removal ----

// tsLedgerKey is the connector's key of one list (written, pending) of the
// OAuth client's ledger: splitdns/<first 8 bytes of sha256(client) in hex>/<list>.
// The connector keeps one ledger per client, as a client is one tailnet.
func tsLedgerKey(client, list string) string {
	sum := sha256.Sum256([]byte(client))
	return "splitdns/" + hex.EncodeToString(sum[:8]) + "/" + list
}

// tsSplitOwned is what the connector says it wrote for name: the values in its
// written list and its pending write, in the ledger of the OAuth client.
func (o *Orchestrator) tsSplitOwned(ctx context.Context, installID, client string) (map[string][][]string, error) {
	out := map[string][][]string{}
	if raw, err := o.extconn.KVGet(ctx, installID, tsLedgerKey(client, "written")); err == nil {
		var written map[string][]string
		if err := json.Unmarshal(raw, &written); err != nil {
			return nil, errors.New("the connector's written list is not readable")
		}
		for n, v := range written {
			out[n] = append(out[n], v)
		}
	} else if !errors.Is(err, errs.ErrNotFound) {
		return nil, err
	}
	if raw, err := o.extconn.KVGet(ctx, installID, tsLedgerKey(client, "pending")); err == nil {
		var pend struct {
			Set map[string][]string `json:"set"`
		}
		if err := json.Unmarshal(raw, &pend); err != nil {
			return nil, errors.New("the connector's pending list is not readable")
		}
		for n, v := range pend.Set {
			out[n] = append(out[n], v)
		}
	} else if !errors.Is(err, errs.ErrNotFound) {
		return nil, err
	}
	return out, nil
}

func sameSet(a, b []string) bool {
	x, y := slices.Clone(a), slices.Clone(b)
	sort.Strings(x)
	sort.Strings(y)
	return slices.Equal(x, y)
}

// ours says cur is exactly a value the connector wrote or was about to write.
func ours(cands [][]string, cur []string) bool {
	return slices.ContainsFunc(cands, func(c []string) bool { return sameSet(c, cur) })
}

func (o *Orchestrator) tsAPI() *tsapi.Client { return tsapi.New(o.cfg.TailscaleAPI) }

// tsRemoveEntry removes the panel host's split DNS entry when its live value
// is exactly what the connector wrote, with one PATCH that names only that
// domain. m is updated and kept. back is true when the connector answered
// again before the PATCH: nothing was changed.
func (o *Orchestrator) tsRemoveEntry(ctx context.Context, w tsWatch, m *tsPause, now time.Time) (back bool) {
	ctx, cancel := context.WithTimeout(ctx, tsPauseBudget)
	defer cancel()
	m.Tried, m.Failed = now, false
	defer func() {
		if !back {
			o.saveTSPause(context.WithoutCancel(ctx), *m)
		}
	}()
	fail := func(err error) {
		m.Failed = true
		slog.Warn("tailscale: the panel's split DNS entry was not removed", "err", tsapi.Clean(err.Error(), w.id, w.secret))
	}
	owned, err := o.tsSplitOwned(ctx, w.b.InstallID, w.id)
	if err != nil {
		fail(err)
		return false
	}
	cands := owned[w.host] // may be empty: the connector's sync drops a drifted name, a foreign entry is still read
	api := o.tsAPI()
	tok, err := api.Token(ctx, w.id, w.secret)
	if err != nil {
		fail(err)
		return false
	}
	live, err := api.GetSplit(ctx, tok)
	if err != nil {
		fail(err)
		return false
	}
	cur, exists := live[w.host]
	switch {
	case !exists:
		m.Done = true
		return false
	case !ours(cands, cur):
		m.Done, m.Foreign = true, true
		return false
	}
	if o.ts.beforePatch != nil {
		o.ts.beforePatch()
	}
	if !o.tsQuiet(w.b.InstallID, now) { // the connector is back: it is not raced
		return true
	}
	if err := api.DeleteSplit(ctx, tok, []string{w.host}); err != nil {
		fail(err)
		return false
	}
	m.Done = true
	return false
}

// ---- force uninstall ----

// tsForceCleanup removes every split DNS entry the connector wrote that still
// holds exactly its value, in one PATCH naming only those domains, within
// tsForceBudget. It returns the entries left that we know are ours (or, when
// the API could not be asked, every name written). Best effort, never blocks.
func (o *Orchestrator) tsForceCleanup(ctx context.Context, b tsBinding) (mode string, left []string, unknown bool) {
	mode, id, secret := o.tsConnCreds(ctx, b)
	if mode != "tailscale" {
		return mode, nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, tsForceBudget)
	defer cancel()
	owned, err := o.tsSplitOwned(ctx, b.InstallID, id)
	if err != nil { // what we wrote is unknown: the note says to look
		slog.Warn("tailscale: force: the written split DNS list was not read", "err", tsapi.Clean(err.Error(), id, secret))
		return mode, nil, true
	}
	if len(owned) == 0 {
		return mode, nil, false
	}
	all := make([]string, 0, len(owned))
	for n := range owned {
		all = append(all, n)
	}
	sort.Strings(all)
	api := o.tsAPI()
	fail := func(err error) (string, []string, bool) {
		slog.Warn("tailscale: force: split DNS entries not removed", "err", tsapi.Clean(err.Error(), id, secret))
		return mode, all, false
	}
	tok, err := api.Token(ctx, id, secret)
	if err != nil {
		return fail(err)
	}
	live, err := api.GetSplit(ctx, tok)
	if err != nil {
		return fail(err)
	}
	var del []string
	for _, n := range all {
		if cur, ok := live[n]; ok && ours(owned[n], cur) {
			del = append(del, n)
		}
	}
	if len(del) == 0 {
		return mode, nil, false
	}
	if err := api.DeleteSplit(ctx, tok, del); err != nil {
		left = del
		slog.Warn("tailscale: force: split DNS entries not removed", "err", tsapi.Clean(err.Error(), id, secret))
		return mode, left, false
	}
	return mode, nil, false
}

// tsForceText is the note of a removal without cleanup: the split DNS entries
// that are really left, and the device by name.
func tsForceText(mode, name string, left []string, unknown bool) string {
	if mode != "tailscale" {
		return "Removed without cleanup. Delete node " + name + " in Headscale (headscale nodes delete)."
	}
	if unknown {
		return "Removed without cleanup. Check the split DNS entries in Tailscale by hand, and delete the device " + name + "."
	}
	if len(left) == 0 {
		return "Removed without cleanup. Delete the device " + name + " in Tailscale by hand."
	}
	return "Removed without cleanup. Delete the split DNS entries " + strings.Join(left, ", ") + ", and the device " + name + " in Tailscale, by hand."
}

// dropTSPause removes the pause marker. A failed delete leaves it, and the next beat tries again.
func (o *Orchestrator) dropTSPause(ctx context.Context) {
	if err := o.store.Settings.Delete(ctx, tsPauseKey); err != nil {
		slog.Warn("tailscale: pause marker not removed, retried next beat", "err", err)
	}
}
