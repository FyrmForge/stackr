package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Runtime follows stackr's handoff and keeps the node, listeners, DNS and warnings in line.
// listenerGrace is how long after start a failed listener probe stays quiet.
var listenerGrace = time.Minute

type Runtime struct {
	started time.Time
	St      Stackr
	API     *TSAPI
	Log     *slog.Logger
	Warn    *warner

	// Joiner is swapped in tests; it joins with authKey and returns the node, up or waiting for approval.
	Joiner func(ctx context.Context, s Settings, authKey string) (*Node, error)
	// NewNode builds a node over a state store; swapped in tests.
	NewNode func(s Settings, st *SealedStore) *Node

	mu               sync.Mutex
	pending          *Node
	pendAt           time.Time
	pendID, pendName string
	adoptingKey      string
	node             *Node
	loggedOut        bool
	// the device's identity, read before logout (the node forgets it after) and kept for the retries
	devID, devName string
	devDeleted     bool
	lastPost       Status
	lastAt         time.Time
	// a node replaced by a new join waits here, off the air, until the new one is confirmed joined
	retiring *Node
	// the handoff failed since the last good answer: the next report goes out at once
	gap bool
	// cleanup already tried to bring the saved node up
	cleanTried bool
	// the last tailnet-only panel host, held during incomplete inventory and cleanup
	panelHost string
	// the device retire last settled, so reapDevices leaves it alone
	retiredID string
	// the device record last written (current), to write only changes
	devWritten deviceRec
	// the replaced device, reported until a status post lands
	retired retiredDevice
	// the Headscale hosts last published (records file), for the note when the connection moves to Tailscale
	hsHosts []string
	// the last complete host list (rememberHosts); hostsKnown says it was read or written
	lastHosts            []string
	hostsKnown           bool
	privateKnown         bool
	lastPrivateInventory privateDNSCache
	// failed private listener probes in a row
	probeFails int
	// a replaced client's ledger is still in the box although its tailnet is clean (ledgerID)
	staleLedger string
	// the ledgers of other clients were looked at once in this process
	orphanDone bool
	// when the control server was first seen unreachable; zero while it answers
	ctrlDown time.Time
	// the warning text while it has been unreachable for over controlGrace, "" otherwise
	ctrlMu  sync.Mutex
	ctrlMsg string
}

// retiredDevice is what retire did to a replaced device, for the status.
type retiredDevice struct {
	name, mode         string
	loggedOut, deleted bool
	note               string               // what is left besides the device (see cleanOldSplit)
	dropLedgers        []string             // the note names our split DNS entries: forget these ledgers once it landed
	dropDevices        map[string]deviceRec // these records were covered by the note
}

// controlGrace is how long the control server may be unreachable before it is a warning.
var controlGrace = time.Minute

// ControlLost is the warning text while the control server has been
// unreachable for over controlGrace, "" otherwise.
func (r *Runtime) ControlLost() string {
	if r == nil {
		return ""
	}
	r.ctrlMu.Lock()
	defer r.ctrlMu.Unlock()
	return r.ctrlMsg
}

// dropControl forgets an outage: no clock, no warning text.
func (r *Runtime) dropControl() {
	r.ctrlDown = time.Time{}
	r.ctrlMu.Lock()
	r.ctrlMsg = ""
	r.ctrlMu.Unlock()
}

// watchControl keeps the control server's reachability: the returned text
// is the warning once it has been unreachable for over controlGrace.
func (r *Runtime) watchControl(ctx context.Context, nd *Node, s Settings) string {
	msg := ""
	if online, known := nd.ControlOnline(ctx); !known || online {
		r.ctrlDown = time.Time{}
	} else {
		if r.ctrlDown.IsZero() {
			r.ctrlDown = time.Now()
		}
		if time.Since(r.ctrlDown) > controlGrace {
			msg = "Can't reach " + displayName(s) + ". Private sites keep working for devices already connected; changes wait."
		}
	}
	r.ctrlMu.Lock()
	r.ctrlMsg = msg
	r.ctrlMu.Unlock()
	return msg
}

func NewRuntime(st Stackr, api *TSAPI, log *slog.Logger) *Runtime {
	r := &Runtime{St: st, API: api, Log: log, Warn: newWarner(st), started: time.Now()}
	r.Joiner = r.join
	r.NewNode = func(s Settings, store *SealedStore) *Node { return newNode(s, store, "", nodeDir(), log) }
	return r
}

const joinWait = 25 * time.Second

// join is the real Joiner: a memory-only store, so nothing is kept until stackr binds us.
func (r *Runtime) join(ctx context.Context, s Settings, authKey string) (*Node, error) {
	return r.upNode(ctx, s, newNode(s, NewSealedStore(r.St, time.Second), authKey, nodeDir(), r.Log))
}

// upNode brings a new node up within joinWait.
func (r *Runtime) upNode(ctx context.Context, s Settings, n *Node) (*Node, error) {
	ctx, cancel := context.WithTimeout(ctx, joinWait)
	defer cancel()
	if err := n.Up(ctx); err != nil {
		bs := n.Backend(context.Background())
		if bs == "NeedsMachineAuth" {
			return n, nil
		}
		// a join that ran out of time may have registered the device: it is taken off, or named if it cannot be
		sctx, sc := context.WithTimeout(context.Background(), 3*time.Second)
		id, name := n.Self(sctx)
		sc()
		if id == "" {
			n.Close()
		} else if !r.discard(context.Background(), n) {
			r.mu.Lock()
			r.leftNote(s.Mode, cmp.Or(name, s.DeviceName))
			r.mu.Unlock()
		}
		r.Log.Warn("join failed", "mode", s.Mode, "err", errText(err))
		return nil, err
	}
	return n, nil
}

// Enrol joins with a fresh key and holds the node until the first handoff adopts it.
func (r *Runtime) Enrol(ctx context.Context, s Settings, authKey string) error {
	n, err := r.Joiner(ctx, s, authKey)
	if err != nil {
		return err
	}
	// the local reads below need no part of the caller's budget: a join that used it up still has its node to ask
	lctx, lcancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer lcancel()
	// A node waiting for approval stays pending (closing it would burn the one-use key).
	if s.Mode == modeHeadscale && n != nil && n.Backend(lctx) != "NeedsMachineAuth" && !n.hasTag(lctx, s.Tag) {
		n.Close()
		return errNoTag
	}
	r.mu.Lock()
	// a device an earlier process left unadopted goes first (a fresh process has no pending node)
	r.reapDevices(lctx, s, "", "", true)
	old := r.pending
	r.pending, r.pendAt, r.adoptingKey = n, time.Now(), ""
	r.pendID, r.pendName = "", ""
	// written as soon as the device is known: a restart before adoption still knows it
	if n != nil {
		r.pendID, r.pendName = n.Self(lctx)
		_ = r.saveDevice(lctx, keyDevPending, s, r.pendID, cmp.Or(r.pendName, s.DeviceName))
	}
	r.mu.Unlock()
	if old != nil { // the note is the runtime's: written under the lock, the device calls are not
		name := cmp.Or(selfName(lctx, old), old.S.DeviceName)
		if !r.discard(lctx, old) {
			r.mu.Lock()
			r.leftNote(old.S.Mode, name)
			r.mu.Unlock()
		}
	}
	return nil
}

// discard takes a device that joined and was never adopted off the tailnet
// (logout, then delete with its own credentials), then closes the node. Best
// effort, as retire.
func (r *Runtime) discard(ctx context.Context, n *Node) (deleted bool) {
	id, _ := n.Self(ctx)
	lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	_ = n.Logout(lctx)
	cancel()
	deleted = r.apiDelete(ctx, n.S, id)
	n.Close()
	return deleted
}

// discardNamed is discard, and a device that stays is named in the note.
func (r *Runtime) discardNamed(ctx context.Context, n *Node) {
	name := cmp.Or(selfName(ctx, n), n.S.DeviceName)
	if !r.discard(ctx, n) {
		r.leftNote(n.S.Mode, name)
	}
}

// leftNote adds the device to the note of what the owner still deletes by hand.
func (r *Runtime) leftNote(mode, name string) {
	text := "The device " + name + " may still be in your tailnet. Delete it in the Tailscale admin console, under Machines."
	if mode == modeHeadscale {
		text = "The node " + name + " may still be in Headscale. Delete it there (headscale nodes delete)."
	}
	if !strings.Contains(r.retired.note, text) {
		r.retired.note = strings.TrimSpace(r.retired.note + " " + text)
	}
}

func noTagMsg(tag string) string {
	return "Delete the stackr node in Headscale, make a new key with --tags " + tag + ", then Connect."
}

var errNoTag = errors.New("the node did not get the requested tag")

// Run polls the handoff until ctx ends.
func (r *Runtime) Run(ctx context.Context) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		r.Tick(ctx)
		select {
		case <-ctx.Done():
			r.shutdown()
			return
		case <-t.C:
		}
	}
}

func (r *Runtime) shutdown() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.node != nil {
		r.node.Close()
		r.node = nil
	}
	if r.pending != nil {
		r.pending.Close()
		r.pending = nil
	}
	if r.retiring != nil {
		r.retiring.Close()
		r.retiring = nil
	}
}

// Tick is one handoff poll.
func (r *Runtime) Tick(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending != nil && time.Since(r.pendAt) > 15*time.Minute {
		r.discardNamed(ctx, r.pending)
		r.pending = nil
		_ = r.St.Delete(ctx, keyDevPending)
	}
	h, err := r.St.Handoff(ctx)
	if err != nil {
		r.Log.Warn("handoff failed", "err", errText(err))
		r.gap = true
		if r.node != nil && r.node.DNS != nil {
			r.node.DNS.PanelNotReady()
		}
		return
	}
	if r.gap {
		// the panel was out of reach: it may have restarted, so report again at once
		r.gap, r.lastAt = false, time.Time{}
	}
	if h == nil {
		r.stopNode()
		return
	}
	switch h.State {
	case "cleanup":
		// This connector only changes provider state via removal lifecycle jobs.
		r.stopNode()
	case "run":
		r.run(ctx, h)
	}
}

func (r *Runtime) stopNode() {
	if r.node != nil {
		r.node.Close()
		r.node = nil
	}
	r.forgetDevice()
}

// forgetDevice drops what was learned about the replaced node, so the next one is removed on its own facts.
func (r *Runtime) forgetDevice() {
	r.loggedOut, r.devDeleted, r.devID, r.devName, r.cleanTried = false, false, "", "", false
}

func (r *Runtime) post(ctx context.Context, st Status) {
	if d := r.retired; d.name != "" || d.note != "" {
		st.RetiredName, st.RetiredMode, st.RetiredLoggedOut, st.RetiredDeleted, st.RetiredNote = d.name, d.mode, d.loggedOut, d.deleted, d.note
	}
	if reflect.DeepEqual(st, r.lastPost) && time.Since(r.lastAt) < 60*time.Second {
		return
	}
	if err := r.St.PostStatus(ctx, st); err != nil {
		r.Log.Warn("status failed", "err", errText(err))
		return
	}
	r.lastPost, r.lastAt = st, time.Now()
	if (st.RetiredName != "" || st.RetiredNote != "") && st.RetiredName == r.retired.name && st.RetiredNote == r.retired.note {
		for _, id := range r.retired.dropLedgers {
			dropLedger(ctx, r.St, id)
		}
		for key, expected := range r.retired.dropDevices {
			if rec, found, err := loadJSON[deviceRec](ctx, r.St, key); err == nil && found && rec == expected {
				_ = r.St.Delete(ctx, key)
			}
		}
		r.retired = retiredDevice{}
	}
}

func (r *Runtime) cleanup(ctx context.Context, h *Handoff) {
	st := Status{Phase: "joined", Cleanup: "done"}
	s, ok := parseSettings(h.Settings)
	// Keep answering DNS until our split entries are removed. The panel
	// returns an empty answer while its private ingress is being removed.
	if r.node != nil {
		r.node.DNS.PanelNotReady()
	}
	if ok && s.Mode == modeTailscale {
		err := r.cleanupSplit(ctx, s)
		if err != nil {
			st.Cleanup, st.Error = "failed", errText(err)
			if r.node == nil { // no device answers DNS after a restart
				st.Phase = "failed"
			}
		}
	} else if !ok && r.node != nil && r.node.S.Mode == modeTailscale {
		st.Cleanup, st.Error = "failed", "no credentials to remove the split DNS entries"
	}
	if st.Cleanup == "done" {
		if r.node != nil {
			r.node.StopServing()
		}
		// a device that joined and was never adopted, or a replaced one not settled yet, is on the tailnet too:
		// each is taken off, and one that stays is named in the note, never the settings' name for it
		if p := r.pending; p != nil {
			r.pending = nil
			r.discardNamed(ctx, p)
			_ = r.St.Delete(ctx, keyDevPending)
		}
		// one an earlier process left (its record is all that is known)
		if rec, found, err := loadJSON[deviceRec](ctx, r.St, keyDevPending); err == nil && found && ok {
			if !r.removeStranded(ctx, s, rec) {
				r.leftNote(rec.Mode, rec.Name)
			}
			_ = r.St.Delete(ctx, keyDevPending)
		}
		r.retire(ctx)
		if r.node == nil && ok && !r.cleanTried {
			r.cleanTried = true
			r.node = r.loadForCleanup(ctx, h, s)
		}
		if r.node != nil && r.devID == "" {
			r.devID, r.devName = r.node.Self(ctx)
		}
		if r.devID == "" { // no node to ask (a restart): the device written down when it was adopted
			if rec, found, err := loadJSON[deviceRec](ctx, r.St, keyDevCurrent); err == nil && found {
				r.devID, r.devName = rec.ID, rec.Name
			}
		}
		st.LoggedOut, st.Error = r.logout(ctx)
		if ok {
			st.DeviceDeleted = r.deleteDevice(ctx, s)
		}
		if st.DeviceDeleted {
			st.Error = ""
			_ = r.St.Delete(ctx, keyDevCurrent)
		}
		st.DeviceName, st.DeviceID = r.devName, r.devID
	}
	r.post(ctx, st)
}

// loadForCleanup brings the saved node up for a moment (after a connector
// restart there is none), so it can be logged out and deleted. nil on any failure.
func (r *Runtime) loadForCleanup(ctx context.Context, h *Handoff, s Settings) *Node {
	key, err := base64.StdEncoding.DecodeString(h.StateKey)
	if err != nil || len(key) != 32 {
		return nil
	}
	store := NewSealedStore(r.St, time.Second)
	if n, err := store.Load(ctx, key, aadFor(s)); err != nil || n == 0 {
		return nil
	}
	nd := r.NewNode(s, store)
	upCtx, cancel := context.WithTimeout(ctx, joinWait)
	defer cancel()
	if err := nd.Up(upCtx); err != nil {
		r.Log.Warn("cleanup could not bring the device up", "err", errText(err))
		nd.Close()
		return nil
	}
	return nd
}

// deleteDevice removes the machine through the API, best effort: logout only
// expires the node key. Without the devices:core scope, or in Headscale mode,
// or on any failure it is false and the owner deletes the machine by hand.
func (r *Runtime) deleteDevice(ctx context.Context, s Settings) bool {
	if r.devDeleted {
		return true
	}
	r.devDeleted = r.apiDelete(ctx, s, r.devID)
	return r.devDeleted
}

func (r *Runtime) apiDelete(ctx context.Context, s Settings, id string) bool {
	if s.Mode != modeTailscale || id == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tok, err := r.API.Token(ctx, s.OAuthClientID, s.OAuthSecret)
	return err == nil && r.API.DeleteDevice(ctx, tok, id) == nil
}

// retire takes a replaced node off the tailnet (logout, and delete in Tailscale
// mode, with its own credentials), then closes it. Best effort: the owner can
// still delete a leftover device by hand.
func (r *Runtime) retire(ctx context.Context) {
	old := r.retiring
	if old == nil {
		return
	}
	r.retiring = nil
	id, name := old.Self(ctx)
	// the entries first: the proof that a dead old client is this tailnet is its device, which goes below
	prev := r.retired
	note, drop := r.cleanOldSplit(ctx, old.S, r.node, id)
	lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err := old.Logout(lctx)
	if err != nil {
		r.Log.Warn("the replaced device could not be logged out", "err", errText(err))
	}
	cancel()
	deleted := r.apiDelete(ctx, old.S, id)
	if !deleted && old.S.Mode == modeTailscale && r.node != nil && r.sameTailnet(ctx, r.node.S, id) {
		deleted = r.deleteWith(ctx, r.node.S, id) // the old client is dead, the new one proved to be in the same tailnet
	}
	if !deleted && old.S.Mode == modeTailscale {
		r.Log.Warn("the replaced device was not deleted", "id", id)
	}
	old.Close()
	r.retiredID = id // its device record is settled here: reapDevices does not look at it again
	r.retired = retiredDevice{name: cmp.Or(name, old.S.DeviceName), mode: old.S.Mode, loggedOut: err == nil, deleted: deleted,
		note: strings.TrimSpace(prev.note + " " + note), dropLedgers: append(prev.dropLedgers, drop...), dropDevices: prev.dropDevices}
}

// cleanOldSplit takes our split DNS entries out of the tailnet a replaced
// Tailscale node was in, with its own credentials, when the new node is on
// Headscale or uses another OAuth client (CleanupSplit: only entries of that
// client's ledger that still hold our value). A client is one tailnet, and the
// ledger is the client's, so nothing the new tailnet holds is ever touched;
// the new node's sync writes its own entries. A replaced Headscale node leaves
// its records file lines. The note is "" when nothing is left; drop names the
// ledgers to forget once the note landed.
func (r *Runtime) cleanOldSplit(ctx context.Context, old Settings, cur *Node, oldDevID string) (note string, drop []string) {
	if cur == nil {
		return "", nil
	}
	if old.Mode == modeHeadscale {
		hosts := r.hsHosts
		r.hsHosts = nil
		if cur.S.Mode == modeTailscale && len(hosts) > 0 {
			return "The lines for " + nameList(hosts) + " in Headscale's records file are left. Remove them there.", nil
		}
		return "", nil
	}
	if old.Mode != modeTailscale || (cur.S.Mode == modeTailscale && cur.S.OAuthClientID == old.OAuthClientID) {
		return "", nil
	}
	id := ledgerID(old.OAuthClientID)
	written, _, err := loadJSON[map[string][]string](ctx, ledger(r.St, old.OAuthClientID), keyWritten)
	pend, _, err2 := loadJSON[Pending](ctx, ledger(r.St, old.OAuthClientID), keyPending)
	if err != nil || err2 != nil {
		return splitMaybe(nil), nil
	}
	names := splitLedgerNames(written, pend)
	if len(names) == 0 {
		return "", nil
	}
	var be *bookErr
	if err := r.cleanupSplit(ctx, old); errors.As(err, &be) {
		// the tailnet is clean, only our lists stay: forget them on a later pass, with no note
		r.Log.Warn("the replaced connection's split DNS lists were not forgotten, retried", "err", errText(err))
		r.staleLedger = id
		return "", nil
	} else if errors.Is(err, errUnverifiedSplit) {
		return splitMaybe(names), nil
	} else if err != nil {
		r.Log.Warn("the replaced connection's split DNS entries were not removed", "err", errText(err))
		if r.cleanLedgerAsCurrent(ctx, cur.S, id, oldDevID) {
			return "", nil
		}
		note := "Split DNS entries " + nameList(names) + " could not be removed. Check them in the Tailscale admin console, under DNS." + scopeHint
		if len(pend.Set) != 0 {
			return note, nil // an unresolved attempt still needs ownership review
		}
		return note, []string{id}
	}
	return "", nil
}

// dropLedger forgets one ledger's lists.
func dropLedger(ctx context.Context, b Box, id string) bool {
	l := ledgerBox{b, id}
	return l.Delete(ctx, keyWritten) == nil && l.Delete(ctx, keyPending) == nil
}

// keepActiveLedger cancels local deletions queued before a client was reactivated.
func (r *Runtime) keepActiveLedger(s Settings) {
	if s.Mode != modeTailscale {
		return
	}
	id := ledgerID(s.OAuthClientID)
	if r.staleLedger == id {
		r.staleLedger = ""
	}
	r.retired.dropLedgers = slices.DeleteFunc(r.retired.dropLedgers, func(queued string) bool {
		return queued == id
	})
}

// orphanSplit, once per process, tells of split DNS entries in the ledger of
// another OAuth client than the current one: a connection was replaced and the
// connector restarted before it could clean them (the old credentials are gone).
func (r *Runtime) orphanSplit(ctx context.Context, cur Settings) {
	r.keepActiveLedger(cur)
	if r.staleLedger != "" {
		if dropLedger(ctx, r.St, r.staleLedger) {
			r.staleLedger = ""
		}
		return
	}
	if r.orphanDone || r.retired.note != "" {
		return
	}
	ids, err := ledgerIDs(ctx, r.St)
	if err != nil {
		return
	}
	var names, drop []string
	for _, id := range ids {
		if cur.Mode == modeTailscale && id == ledgerID(cur.OAuthClientID) {
			continue
		}
		l := ledgerBox{r.St, id}
		written, _, err := loadJSON[map[string][]string](ctx, l, keyWritten)
		pend, _, err2 := loadJSON[Pending](ctx, l, keyPending)
		if err != nil || err2 != nil {
			return
		}
		if n := splitLedgerNames(written, pend); len(n) > 0 {
			if r.cleanLedgerAsCurrent(ctx, cur, id, r.deviceOfLedger(ctx, id)) {
				continue // the old client is dead but its device is in this tailnet: the entries went
			}
			names = append(names, n...)
			if len(pend.Set) == 0 {
				drop = append(drop, id)
			}
		}
	}
	r.orphanDone = true
	if len(names) > 0 {
		slices.Sort(names)
		r.retired.note, r.retired.dropLedgers = splitMaybe(slices.Compact(names)), drop
	}
}

func splitLedgerNames(written map[string][]string, pend Pending) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range []map[string][]string{written, pend.Set} {
		for n := range m {
			if !seen[n] {
				seen[n] = true
				out = append(out, n)
			}
		}
	}
	sort.Strings(out)
	return out
}

func splitMaybe(names []string) string {
	if len(names) == 0 {
		return "Split DNS entries of the old connection may be left. Check the Tailscale admin console, under DNS." + scopeHint
	}
	return "Split DNS entries " + nameList(names) + " may be left in the old tailnet. Check them in the Tailscale admin console, under DNS." + scopeHint
}

// scopeHint is the one line that says why they were not removed here and what makes it work next time.
const scopeHint = " The new OAuth client needs the Devices Core scope to remove the old device and entries."

// nameList is names for a note: the first few, then how many more.
func nameList(names []string) string {
	if len(names) > 8 {
		return strings.Join(names[:8], ", ") + " and " + fmt.Sprint(len(names)-8) + " more"
	}
	return strings.Join(names, ", ")
}

// replace parks the running node after the new one's state is saved. It stops
// serving and its store goes quiet (the old generation is gone), but it is not
// logged out until the new node is confirmed joined.
func (r *Runtime) replace() {
	old := r.node
	r.node = nil
	if old == nil {
		return
	}
	old.StopServing()
	old.Store.Discard()
	if r.retiring != nil {
		r.retiring.Close()
	}
	r.retiring = old
}

// logout takes the device off the tailnet, best effort: a failure is the
// returned text and the removal goes on. Once done it is not asked again.
func (r *Runtime) logout(ctx context.Context) (bool, string) {
	if r.node == nil || r.loggedOut {
		return r.loggedOut, ""
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := r.node.Logout(ctx); err != nil {
		return false, "The device could not be logged out: " + errText(err)
	}
	r.loggedOut = true
	return true, ""
}

func (r *Runtime) cleanupSplit(ctx context.Context, s Settings) error {
	tok, err := r.API.Token(ctx, s.OAuthClientID, s.OAuthSecret)
	if err != nil {
		return err
	}
	return CleanupSplit(ctx, r.API, tok, ledger(r.St, s.OAuthClientID))
}

// errText is an error as shown or logged: secrets masked, at most 400 bytes.
func errText(err error) string {
	m := maskSecrets(err.Error())
	if len(m) > 400 {
		m = m[:400]
	}
	return m
}

// plainErr is errText for the screen: a network error says only that the network did not answer.
func plainErr(err error) string {
	m := strings.ToLower(err.Error())
	for _, x := range []string{"dial tcp", "i/o timeout", "connection refused", "connection reset", "no such host", "network is unreachable"} {
		if strings.Contains(m, x) {
			return "the network did not answer."
		}
	}
	return errText(err)
}

// RecordsHash names the exact record list of Headscale's extra records file.
func RecordsHash(hosts []string, ip netip.Addr) string {
	h := append([]string(nil), hosts...)
	sort.Strings(h)
	var b strings.Builder
	for _, x := range h {
		fmt.Fprintf(&b, "%s A %s\n", x, ip)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// adopt swaps the pending enrolment in. The old node stops first, so its last
// flush lands before the new state is switched live and nothing of it can follow.
func (r *Runtime) adopt(ctx context.Context, key []byte, s Settings) error {
	if r.node != nil {
		_ = r.node.Store.Flush(ctx)
	}
	// The active state pointer can switch before this process records a running
	// device. Persist the candidate separately from the previous current device.
	if r.adoptingKey == "" {
		r.adoptingKey = keyDevAdopted + newGen()
	}
	id, name := r.pending.Self(ctx)
	r.pendID, r.pendName = cmp.Or(id, r.pendID), cmp.Or(name, r.pendName)
	if err := r.saveDevice(ctx, r.adoptingKey, s, r.pendID, cmp.Or(r.pendName, s.DeviceName)); err != nil {
		return err
	}
	if err := r.pending.Store.Adopt(ctx, key, aadFor(s)); err != nil {
		return err
	}
	_ = r.St.Delete(ctx, keyDevPending) // adopted: no longer a stranded candidate
	r.retire(ctx)                       // a replaced node still waiting for its turn goes off the tailnet first, not just closed
	r.replace()
	r.node, r.pending = r.pending, nil
	r.adoptingKey, r.pendID, r.pendName = "", "", ""
	r.forgetDevice()
	return nil
}

func (r *Runtime) run(ctx context.Context, h *Handoff) {
	warn := map[string]string{}
	defer func() { r.Warn.apply(ctx, warn) }()
	// a pass that ends before it looks at the control server has no verdict on it: the warning
	// is cleared above, so the stale text must not keep refusing checks, nor the old outage's clock run on
	watched := false
	defer func() {
		if !watched {
			r.dropControl()
		}
	}()
	s, ok := parseSettings(h.Settings)
	if !ok {
		return
	}
	key, kerr := base64.StdEncoding.DecodeString(h.StateKey)
	if kerr != nil || len(key) != 32 {
		warn[wState] = "stackr gave no usable state key"
		return
	}
	r.keepActiveLedger(s)
	st := Status{Phase: "joining", Cleanup: "none", Probed: []string{}}
	if r.lastAt.IsZero() {
		// the first report of this process goes out now, not after a slow rejoin
		r.post(ctx, st)
	}
	defer func() {
		r.keepActiveLedger(s)
		r.post(ctx, st)
	}()

	// adopt a pending enrolment, else load the sealed state
	if r.pending != nil && r.pending.S.identity() == s.identity() {
		if s.Mode == modeHeadscale && r.pending.Backend(ctx) == "Running" && !r.pending.hasTag(ctx, s.Tag) {
			warn[wJoin] = noTagMsg(s.Tag)
			st.Phase, st.Error = "failed", "no tag"
			return
		}
		if err := r.adopt(ctx, key, s); err != nil {
			warn[wState] = "The device state could not be saved: " + errText(err)
			st.Phase, st.Error = "failed", "state not saved"
			return
		}
		r.node.Fwd.SetTarget(h.Listener)
	}
	if r.node == nil || r.node.S.identity() != s.identity() {
		// not retired: this state may well be the same device
		if r.node != nil {
			r.node.Close()
			r.node = nil
		}
		r.forgetDevice()
		store := NewSealedStore(r.St, time.Second)
		n, err := store.Load(ctx, key, aadFor(s))
		switch {
		case err != nil:
			warn[wState] = "The saved device state cannot be used: " + errText(err) + " Set Tailscale up again with re-enrol on."
			st.Phase, st.Error = "failed", "state unreadable"
			return
		case n == 0:
			warn[wState] = "There is no saved device state. Set Tailscale up again."
			st.Phase, st.Error = "failed", "no device state"
			return
		}
		nd := r.NewNode(s, store)
		upCtx, cancel := context.WithTimeout(ctx, joinWait)
		err = nd.Up(upCtx)
		cancel()
		if err != nil {
			bs := nd.Backend(ctx)
			nd.Close()
			r.Log.Warn("rejoin failed", "mode", s.Mode, "err", errText(err))
			r.joinWarn(warn, err, bs)
			st.Phase, st.Error = "failed", errText(err)
			return
		}
		r.node = nd
	}
	nd := r.node
	nd.S = s // the same device with a rotated secret: every later cleanup uses the current one
	nd.Fwd.SetTarget(h.Listener)
	bs := nd.Settle(ctx)
	if id, name := nd.Self(ctx); name != "" {
		st.DeviceName, st.DeviceID = name, id
	}
	if nd.IP4.IsValid() {
		st.TailnetIP = nd.IP4.String()
	}
	if s.Mode == modeHeadscale && bs == "Running" && !nd.hasTag(ctx, s.Tag) {
		nd.StopServing()
		warn[wJoin] = noTagMsg(s.Tag)
		st.Phase, st.Error = "failed", "no tag"
		return
	}
	watched = true
	if msg := r.watchControl(ctx, nd, s); msg != "" {
		warn[wControl] = msg
	}
	if nd.Store.Err() != nil {
		warn[wState] = "The device state could not be written to stackr: " + errText(nd.Store.Err())
	}
	if bs == "NeedsMachineAuth" {
		warn[wApproval] = "The device waits for approval (device approval or Tailnet Lock). Approve it in Tailscale."
		return
	}
	if bs == "" && r.lastPost.Phase == "failed" {
		// status unreadable: no verdict, so a failed node stays failed and a serving one is left alone
		st.Phase, st.Error = "failed", r.lastPost.Error
		return
	}
	if bs != "" && bs != "Running" {
		nd.StopServing()
		warn[wJoin] = notRunningMsg(s, bs)
		st.Phase, st.Error = "failed", "not running"
		return
	}
	if err := nd.Serve(); err != nil {
		r.Log.Warn("the tailnet listeners could not open", "err", errText(err))
		warn[wListener] = "The tailnet listeners could not open."
		st.Phase, st.Error = "failed", "listeners"
		return
	}
	st.Phase = "joined"
	nd.DNS.SeedPanel(r.panelHost)
	r.retire(ctx)
	r.orphanSplit(ctx, s) // before the device records: its proof is the old device's id
	r.reapDevices(ctx, s, st.DeviceID, st.DeviceName, false)
	if ok, known := nd.Traffic(ctx); known && !ok {
		warn[wTraffic] = "Your access rules let nobody reach this device on port 443. Allow ports 80, 443 and 53 to " + s.Tag + "."
	}

	inv, err := r.St.Addresses(ctx)
	hosts := []string(nil)
	if err == nil {
		// before the split DNS sync: names are only published for hosts that answer
		st.Probed, st.ProbeFailed = nd.ProbeAll(ctx, inv.ProbeHosts())
		st.ProbedGeneration = inv.Generation
		if nd.probePanel(ctx, inv.PanelPreflight) {
			st.PanelPreflight = inv.PanelPreflight
		}
		r.setPanel(nd, inv, st.Probed)
	}
	var named map[string]bool // nil: the list is complete
	if err != nil {
		// stackr unreachable: the last good list keeps answering, also after a restart,
		// so names that were private are not refused meanwhile
		cached := r.privateInventory(ctx)
		nd.DNS.SetInventory(r.knownHosts(ctx), cached.Held, cached.Records)
	}
	if err == nil {
		hosts = inv.Hosts()
		served := hosts
		if !inv.Complete {
			// a broken org: hosts the list names are decided by it (a host gone public leaves), a host it
			// does not name keeps its last state, and a name never served stays refused
			named = inv.Named()
			for _, h := range r.knownHosts(ctx) {
				if !named[h] {
					served = append(served, h)
				}
			}
		}
		cached := r.updatePrivateInventory(ctx, inv)
		nd.DNS.SetInventory(served, cached.Held, cached.Records)
		r.rememberHosts(ctx, served)
		want := map[string][]string{}
		for _, x := range hosts {
			want[x] = []string{nd.IP4.String()}
		}
		switch s.Mode {
		case modeTailscale:
			r.syncSplit(ctx, s, nd, want, named, inv, warn, &st)
		case modeHeadscale:
			if !inv.Complete {
				break // the file is replaced whole: a partial list is not confirmed
			}
			r.hsHosts = hosts
			// nothing was ever applied and no host wants a record: there is no file to replace, so nothing to wait for;
			// with a file applied before, the owner confirms the new (empty) one like any other
			if (h.HeadscaleApplied == "" && len(hosts) == 0) ||
				(h.HeadscaleApplied != "" && (h.HeadscaleApplied == RecordsHash(hosts, nd.IP4) || h.HeadscaleApplied == inv.Generation)) {
				st.DNSGeneration = inv.Generation
			}
		}
	}
	if len(hosts) == 0 && err == nil {
		hosts = nil
	}
	sni := ""
	if len(hosts) > 0 {
		sni = hosts[0]
	} else if st.PanelPreflight != nil {
		sni = st.PanelPreflight.Host
	}
	if perr := nd.Probe(ctx, sni); perr != nil {
		// a fresh container may dial before its firewall allow rule is in
		if time.Since(r.started) < listenerGrace {
			return
		}
		r.Log.Warn("stackr's private listener did not answer", "err", errText(perr))
		if r.probeFails++; r.probeFails < 2 {
			st.ListenerOK = r.lastPost.ListenerOK // one failed pass is no verdict (a blip after an update or a recovery)
			return
		}
		warn[wListener] = "the private listener is not answering." // the words stackr's own check uses: one problem
	} else {
		r.probeFails = 0
		st.ListenerOK = true
	}
}

// keyHosts is the box key of the last complete host list.
const keyHosts = "inventory/hosts"

// rememberHosts keeps hosts as the last good list, in the box (plain: the names
// are no secret from stackr, who holds the box) and in memory; unchanged lists write nothing.
func (r *Runtime) rememberHosts(ctx context.Context, hosts []string) {
	h := slices.Sorted(slices.Values(hosts))
	if r.hostsKnown && slices.Equal(h, r.lastHosts) {
		return
	}
	if err := saveJSON(ctx, r.St, keyHosts, h); err != nil {
		r.Log.Warn("the host list was not kept", "err", errText(err))
		return
	}
	r.lastHosts, r.hostsKnown = h, true
}

// knownHosts is the last good list: from memory, else from the box once.
func (r *Runtime) knownHosts(ctx context.Context) []string {
	if !r.hostsKnown {
		h, ok, err := loadJSON[[]string](ctx, r.St, keyHosts)
		if err != nil {
			return nil
		}
		if ok {
			r.lastHosts = h
		}
		r.hostsKnown = true
	}
	return r.lastHosts
}

// setPanel tells the node's DNS whether the panel's private path is ready: the
// panel asks for private DNS and this pass probed its host. A panel that left
// the inventory stays held until the old split DNS entry is removed.
func (r *Runtime) setPanel(nd *Node, inv Inventory, probed []string) {
	ready := false
	if inv.Panel != nil {
		r.panelHost = normHost(inv.Panel.Host)
		ready = inv.Panel.PrivateDNS && slices.Contains(probed, r.panelHost)
	}
	nd.DNS.SetPanel(r.panelHost, ready)
}

func (r *Runtime) syncSplit(ctx context.Context, s Settings, nd *Node, want map[string][]string, named map[string]bool, inv Inventory, warn map[string]string, st *Status) {
	r.keepActiveLedger(s)
	tok, err := r.API.Token(ctx, s.OAuthClientID, s.OAuthSecret)
	if err != nil {
		warn[wOAuth] = "The OAuth client was refused: " + errText(err)
		return
	}
	res, err := SyncSplit(ctx, r.API, tok, ledger(r.St, s.OAuthClientID), want, named)
	var ae *APIError
	if errors.As(err, &ae) && (ae.Status == 401 || ae.Status == 403) {
		warn[wOAuth] = "The OAuth client was refused: " + errText(err)
		return
	}
	if err != nil {
		warn[wSplitDNS] = "Split DNS could not be written: " + errText(err)
		return
	}
	if len(res.Foreign) > 0 {
		warn[wForeign] = "These names already have split DNS that stackr did not write, so they are left alone: " + strings.Join(res.Foreign, ", ")
		st.DNSForeign = res.Foreign // reported per name: the others are applied
	}
	st.DNSGeneration = inv.Generation
}

func notRunningMsg(s Settings, bs string) string {
	if bs == "NeedsLogin" {
		return "The device was logged out or deleted in " + displayName(s) + ". Join again with new credentials."
	}
	if bs == "" {
		bs = "unknown"
	}
	return "The device is not connected to " + displayName(s) + " (state: " + bs + ")."
}

func (r *Runtime) joinWarn(warn map[string]string, err error, backend string) {
	m := strings.ToLower(err.Error())
	switch {
	case backend == "NeedsMachineAuth":
		warn[wApproval] = "The device waits for approval (device approval or Tailnet Lock). Approve it in Tailscale."
	case strings.Contains(m, "client version") || strings.Contains(m, "too old") || strings.Contains(m, "unsupported"):
		warn[wClientTooOld] = "The control server refused this Tailscale client as too old. Update stackr to get a newer connector."
	default:
		warn[wJoin] = "The device could not join: " + plainErr(err)
	}
}

// Device records: the connector writes down every device it joins, so a restart never
// leaves one behind unknown. keyDevPending is a device that joined and waits for stackr
// to adopt it. Adopted devices keep separate records until the live device is
// recorded as current and the replaced devices have been reconciled.
const (
	keyDevPending = "device/pending"
	keyDevCurrent = "device/current"
	keyDevAdopted = "device/adopted/"
)

type deviceRec struct {
	Mode    string `json:"mode"`
	Client  string `json:"client,omitempty"` // ledgerID of the OAuth client, Tailscale only
	ID      string `json:"id,omitempty"`
	Name    string `json:"name"`
	Attempt string `json:"attempt,omitempty"` // distinguishes successive uses of the pending key
}

func (r *Runtime) saveDevice(ctx context.Context, key string, s Settings, id, name string) error {
	rec := deviceRec{Mode: s.Mode, ID: id, Name: name}
	if key == keyDevPending {
		rec.Attempt = newGen()
	}
	if s.Mode == modeTailscale {
		rec.Client = ledgerID(s.OAuthClientID)
	}
	if key == keyDevCurrent {
		if rec == r.devWritten {
			return nil
		}
	}
	if err := saveJSON(ctx, r.St, key, rec); err != nil {
		r.Log.Warn("the device record was not kept", "err", errText(err))
		return err
	}
	if key == keyDevCurrent {
		r.devWritten = rec
	}
	return nil
}

// reapDevices settles the device records against the device that is live now
// (curID, curName): an unadopted or replaced device is deleted when s is the
// client it joined with, else it is named in a note, so nothing stays silently.
// pendingOnly looks at the unadopted record alone (a new enrolment). The live
// device is written down as the current one.
func (r *Runtime) reapDevices(ctx context.Context, s Settings, curID, curName string, pendingOnly bool) {
	if curID == "" && !pendingOnly {
		return // no known live device (a failed status read): nothing can be judged stranded
	}
	keys := []string{keyDevPending}
	if !pendingOnly {
		adopted, err := r.St.Keys(ctx, keyDevAdopted)
		if err != nil {
			return
		}
		keys = append(keys, adopted...)
		keys = append(keys, keyDevCurrent)
	}
	var liveRecords []string
	for _, key := range keys {
		if r.pending != nil && (key == keyDevPending || key == r.adoptingKey) {
			continue
		}
		rec, ok, err := loadJSON[deviceRec](ctx, r.St, key)
		if err != nil || !ok {
			continue
		}
		live := (curID != "" && rec.ID == curID) || (rec.ID == "" && curName != "" && rec.Name == curName)
		if live {
			if key != keyDevCurrent {
				liveRecords = append(liveRecords, key)
			}
			continue
		}
		if rec.ID != "" && rec.ID == r.retiredID {
			_ = r.St.Delete(ctx, key)
			continue
		}
		if r.removeStranded(ctx, s, rec) {
			_ = r.St.Delete(ctx, key)
			if key == keyDevCurrent {
				r.devWritten = deviceRec{}
			}
			continue
		}
		var text string
		if rec.Mode == modeHeadscale {
			text = "The node " + rec.Name + " may still be in Headscale. Delete it there (headscale nodes delete)."
		} else {
			text = "The device " + rec.Name + " may still be in your tailnet. Delete it in the Tailscale admin console, under Machines."
		}
		if !strings.Contains(r.retired.note, text) {
			r.retired.note = strings.TrimSpace(r.retired.note + " " + text)
		}
		if key != keyDevCurrent {
			if r.retired.dropDevices == nil {
				r.retired.dropDevices = map[string]deviceRec{}
			}
			r.retired.dropDevices[key] = rec
		}
	}
	if curID != "" && !pendingOnly {
		if err := r.saveDevice(ctx, keyDevCurrent, s, curID, curName); err != nil {
			return
		}
		for _, key := range liveRecords {
			_ = r.St.Delete(ctx, key)
		}
	}
}

// removeStranded deletes the device when it joined with the client s holds (gone counts); false when it cannot be proven ours to delete here.
func (r *Runtime) removeStranded(ctx context.Context, s Settings, rec deviceRec) bool {
	if rec.ID == "" || rec.Mode != modeTailscale || s.Mode != modeTailscale {
		return false
	}
	// its own client, or another client that proves to be in the same tailnet (the device is visible to it)
	if rec.Client != ledgerID(s.OAuthClientID) && !r.sameTailnet(ctx, s, rec.ID) {
		return false
	}
	return r.deleteWith(ctx, s, rec.ID)
}

// deleteWith deletes a device with client s's token; a device that is gone counts as deleted.
func (r *Runtime) deleteWith(ctx context.Context, s Settings, id string) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tok, err := r.API.Token(ctx, s.OAuthClientID, s.OAuthSecret)
	if err != nil {
		return false
	}
	err = r.API.DeleteDevice(ctx, tok, id)
	var ae *APIError
	return err == nil || (errors.As(err, &ae) && ae.Status == 404)
}

// sameTailnet says the device id, which an earlier OAuth client's node held, is visible to client s:
// one device cannot be in two tailnets, so this is the proof that both clients are one tailnet. It
// never guesses: an unknown id, a device that is not found, a missing devices scope or a failed
// read all say no, and nothing is touched on that.
func (r *Runtime) sameTailnet(ctx context.Context, s Settings, id string) bool {
	if id == "" || s.Mode != modeTailscale {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tok, err := r.API.Token(ctx, s.OAuthClientID, s.OAuthSecret)
	return err == nil && r.API.GetDevice(ctx, tok, id) == nil
}

// cleanLedgerAsCurrent removes the entries of an earlier client's ledger with client s's token, when
// the old client's own credentials no longer work and s is proved to be in the same tailnet. Only
// entries that still hold what that ledger wrote go (CleanupSplit); the ledger is forgotten with them.
func (r *Runtime) cleanLedgerAsCurrent(ctx context.Context, s Settings, ledgerHash, devID string) bool {
	if !r.sameTailnet(ctx, s, devID) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	tok, err := r.API.Token(ctx, s.OAuthClientID, s.OAuthSecret)
	if err != nil {
		return false
	}
	err = CleanupSplit(ctx, r.API, tok, ledgerBox{r.St, ledgerHash})
	var be *bookErr
	if err != nil && !errors.As(err, &be) {
		return false
	}
	if be != nil {
		r.staleLedger = ledgerHash // the tailnet is clean, the lists go on a later pass
	}
	return true
}

// deviceOfLedger is the id of the device a client's ledger belongs to, from the device records, "" when unknown.
func (r *Runtime) deviceOfLedger(ctx context.Context, ledger string) string {
	adopted, _ := r.St.Keys(ctx, keyDevAdopted)
	for _, k := range append([]string{keyDevCurrent, keyDevPending}, adopted...) {
		if rec, ok, err := loadJSON[deviceRec](ctx, r.St, k); err == nil && ok && rec.Client == ledger && rec.ID != "" {
			return rec.ID
		}
	}
	return ""
}

// selfName is the name the tailnet gave the node, "" when it cannot be read.
func selfName(ctx context.Context, n *Node) string {
	_, name := n.Self(ctx)
	return name
}
