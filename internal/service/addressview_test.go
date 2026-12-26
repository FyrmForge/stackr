package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func (r *addrRig) hold(t *testing.T, c AddressChange) {
	t.Helper()
	must(t, r.o.updateAddressChanges(context.Background(), func(cs []AddressChange) ([]AddressChange, error) { return append(cs, c), nil }))
}

// The save says when the plan must come first, and saves nothing until it
// is confirmed.
func TestSaveNodeAddressAsksBeforeLeavingTyped(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	_, err := r.o.SaveNodeAddress(ctx, r.admin, "w1", "fixed", ipX, false)
	must(t, err)
	save, err := r.o.SaveNodeAddress(ctx, r.admin, "w1", "automatic", "", false)
	must(t, err)
	if n, _ := r.o.store.Nodes.Get(ctx, "w1"); !save.NeedsPlan || n.PublicIP != ipX {
		t.Fatalf("unconfirmed: %+v, typed %q", save, n.PublicIP)
	}
	// an old caller that sends only the address and no mode
	save, err = r.o.SaveNodeAddress(ctx, r.admin, "w1", "", "", false)
	must(t, err)
	if !save.NeedsPlan {
		t.Error("no mode and no address did not ask")
	}
	save, err = r.o.SaveNodeAddress(ctx, r.admin, "w1", "automatic", "", true)
	must(t, err)
	if n, _ := r.o.store.Nodes.Get(ctx, "w1"); save.NeedsPlan || n.PublicIP != "" {
		t.Fatalf("confirmed: %+v, typed %q", save, n.PublicIP)
	}
	// Automatic on an Automatic node asks nothing
	if save, err = r.o.SaveNodeAddress(ctx, r.admin, "w1", "automatic", "", false); err != nil || save.NeedsPlan {
		t.Errorf("automatic again: %+v %v", save, err)
	}
	// Fixed without an address is refused on its field, not turned into Automatic
	_, err = r.o.SaveNodeAddress(ctx, r.admin, "w1", "fixed", " ", false)
	if bad, ok := errs.IsInvalid(err); !ok || bad.Field != "public_ip" || bad.Msg != "Enter a public IPv4 or IPv6 address." {
		t.Errorf("fixed without address: %v", err)
	}
	if _, err = r.o.SaveNodeAddress(ctx, nil, "w1", "automatic", "", true); !errors.Is(err, errs.ErrRefused) {
		t.Errorf("no principal: %v", err)
	}
}

// A node's facts: since when, whether its records are being updated, and the
// notes with what can be done.
func TestNodeDetailAddressFacts(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.seed(t, "w1", ipY)
	d, err := r.o.NodeDetail(ctx, "w1")
	must(t, err)
	if d.AddressSince == nil || d.EffectiveIP != ipY || d.AddressBusy || len(d.AddressNotes) != 0 {
		t.Fatalf("automatic: %+v", d)
	}
	release := r.o.HoldDNSKicks() // the sync waits, so the look is of the moment after the save
	_, err = r.o.SaveNodeAddress(ctx, r.admin, "w1", "fixed", ipX, false)
	must(t, err)
	d, err = r.o.NodeDetail(ctx, "w1")
	must(t, err)
	if d.AddressSince != nil || !d.AddressBusy {
		t.Errorf("fixed, just saved: since %v, busy %v", d.AddressSince, d.AddressBusy)
	}
	release()
	r.o.SettleForTest()
	if d, _ = r.o.NodeDetail(ctx, "w1"); d.AddressBusy {
		t.Error("still busy after the sync")
	}
	// the typed address differs from the found one: the watch opened it red
	d, _ = r.o.NodeDetail(ctx, "w1")
	if len(d.AddressNotes) != 1 || !d.AddressNotes[0].CanSwitch || !d.AddressNotes[0].CanKeep || d.AddressNotes[0].Severity != SevCritical {
		t.Fatalf("notes = %+v", d.AddressNotes)
	}
	// a closed-port note is read only: nothing to switch or keep
	r.o.SettleForTest() // no background notices sweep may run between the open and the look
	r.o.openProblem(ctx, addrClosedAlert("w2"), SevWarning, "nothing answers")
	r.seed(t, "w2", ipY)
	d, _ = r.o.NodeDetail(ctx, "w2")
	if len(d.AddressNotes) != 1 || d.AddressNotes[0].CanSwitch || d.AddressNotes[0].CanKeep {
		t.Fatalf("closed notes = %+v", d.AddressNotes)
	}
	out, err := r.o.nodeOut(ctx, rigNode(t, r, "w1"))
	must(t, err)
	if out.AddressRecords != "" || out.AddressFailed != "" {
		t.Errorf("api facts = %q %q", out.AddressRecords, out.AddressFailed)
	}
}

func TestNodeOutSaysRecordsAreUpdatingRightAfterTheSave(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	release := r.o.HoldDNSKicks()
	out, err := r.o.SetNodePublicIP(context.Background(), r.admin, "w1", ipX)
	must(t, err)
	if out.AddressRecords != RecordsUpdating {
		t.Errorf("address_records = %q, want updating", out.AddressRecords)
	}
	release()
	r.o.SettleForTest()
	if out, _ = r.o.nodeOut(context.Background(), rigNode(t, r, "w1")); out.AddressRecords != "" {
		t.Errorf("after the sync: %q", out.AddressRecords)
	}
}

func rigNode(t *testing.T, r *addrRig, id string) (n store.Node) {
	t.Helper()
	n, err := r.o.store.Nodes.Get(context.Background(), id)
	must(t, err)
	return n
}

// A change is said as a state with a reason, and what can be done.
func TestListAddressChangesFacts(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.o.dnsKick.Close() // no sync of its own: the facts below are set by hand
	now := time.Now().UTC()
	done := now.Add(-time.Hour)
	r.hold(t, AddressChange{ID: "one", Old: ipX, New: ipY, At: now, Nodes: []string{"w1"}, Hold: HoldOneSource})
	r.hold(t, AddressChange{ID: "sh", Old: ipX, New: ipY, At: now, Nodes: []string{"w1"}, Hold: HoldShared, HoldNode: "w2"})
	r.hold(t, AddressChange{ID: "un", Old: ipX, New: ipY, At: now, Nodes: []string{"w1"}, Hold: HoldUnverified, Reason: ReasonNoAnswer})
	r.hold(t, AddressChange{ID: "mv", Old: ipX, New: ipY, At: now, Nodes: []string{"w1"}, Zones: []string{"home.dev"}})
	r.hold(t, AddressChange{ID: "dn", Old: ipX, New: ipY, At: now, Nodes: []string{"w1"}, DoneAt: &done})
	out, err := r.o.ListAddressChanges(ctx, r.admin)
	must(t, err)
	by := map[string]AddressChangeOut{}
	for _, c := range out {
		by[c.ID] = c
	}
	for id, want := range map[string]struct {
		state           string
		move, abandons  bool
		whySub, warnSub string
	}{
		"one": {"waits_you", true, true, "Only one source", "This repoints managed A records to " + ipY + "."},
		"sh":  {"waits_node", true, true, "w2 still uses", "w2 still uses one of the two addresses"},
		"un":  {"waits_you", true, true, "did not answer", "managed A records"},
		"mv":  {"moving", false, true, "Updating the DNS records.", ""},
		"dn":  {"done", false, false, "", ""},
	} {
		c := by[id]
		if c.State != want.state || c.CanMove != want.move || c.Abandons != want.abandons || c.CanDismiss != (id != "mv") ||
			!strings.Contains(c.Why, want.whySub) || !strings.Contains(c.MoveWarn, want.warnSub) {
			t.Errorf("%s = %+v, want %+v", id, c, want)
		}
	}
	if by["un"].Why != (AddressChange{New: ipY, Reason: ReasonNoAnswer}).ProbeText() {
		t.Errorf("the unverified reason is not the change's own text: %q", by["un"].Why)
	}
	if by["mv"].Error != "" {
		t.Errorf("moving carries an error: %q", by["mv"].Error)
	}
	r.o.WaitDNS()
	state := func() AddressChangeOut {
		out, err := r.o.ListAddressChanges(ctx, r.admin)
		must(t, err)
		for _, c := range out {
			if c.ID == "mv" {
				return c
			}
		}
		t.Fatal("no mv")
		return AddressChangeOut{}
	}
	// a broken domain that is not this change's zone is not its failure
	r.o.dnsSync.mu.Lock()
	r.o.dnsSync.err = errors.New("other.dev: provider said no")
	r.o.dnsSync.mu.Unlock()
	if c := state(); c.State != "moving" || c.Error != "" {
		t.Errorf("unrelated failure = %+v", c)
	}
	// its own red problem is the failure, with its text as the reason
	r.o.openProblem(ctx, addrMoveAlert+"mv", SevCritical, "home.dev: no key")
	if c := state(); c.State != "failed" || c.Error != "home.dev: no key" || !strings.Contains(c.Why, "tries again every 5 minutes") {
		t.Errorf("own failure = %+v", c)
	}
	// the retry running is moving, whatever the last try said
	r.o.dnsKick.mu.Lock()
	r.o.dnsKick.busy = true
	r.o.dnsKick.mu.Unlock()
	if c := state(); c.State != "moving" || c.Error != "" {
		t.Errorf("retry running = %+v", c)
	}
	r.o.dnsKick.mu.Lock()
	r.o.dnsKick.busy = false
	r.o.dnsKick.mu.Unlock()
	if w := by["un"].MoveWarn; w != "The new address "+ipY+" did not answer. Moves managed A records at "+ipX+" to "+ipY+"." {
		t.Errorf("unverified move warn = %q", w)
	}
}

// An info notice says what can be done about it, so no screen reads its key.
func TestProblemsSayWhatCanBeDone(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.o.SettleForTest()                                                          // the boot's own notices pass must be over
	r.hold(t, AddressChange{ID: "c9", Old: ipX, New: ipY, At: time.Now().UTC()}) // first: a sweep drops a note with no change
	r.o.openProblem(ctx, addrChangedAlert("c9"), SevInfo, "Address changed.")
	ps, err := r.o.Problems(ctx)
	must(t, err)
	got := map[string][2]string{}
	for _, p := range ps {
		got[p.Key] = [2]string{p.Do, p.On}
	}
	if d, on := addressDo("address.typed.w1"); d != "keep" || on != "w1" {
		t.Errorf("typed do = %q %q", d, on)
	}
	if got["address.changed.c9"] != [2]string{"dismiss", "c9"} || got["address.lookup"] != [2]string{} {
		t.Errorf("do = %+v", got)
	}
}

// The mail for a held change waits 15 minutes (short holds are normal), has
// a Move now button that only opens the domains page at that change, and
// starts with the change before the reason.
func TestHeldMailButtonOpensTheChange(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	box := &noticeBox{}
	r.reboot(t, box)
	r.mailOn(t)
	r.hold(t, AddressChange{ID: "un1", Old: ipX, New: ipY, At: r.now, Nodes: []string{"w1"}, Hold: HoldUnverified, Reason: ReasonCannotTest, Inside: true})
	r.o.noticesForTest(ctx)
	r.at(r.now.Add(5 * time.Minute))
	r.o.noticesForTest(ctx)
	r.o.WaitMail()
	if box.count() != 0 {
		t.Fatalf("mail after 5 minutes: %d", box.count())
	}
	r.at(r.now.Add(10 * time.Minute))
	r.o.noticesForTest(ctx)
	r.o.noticesForTest(ctx)
	r.o.WaitMail()
	if box.count() != 1 {
		t.Fatalf("mails after 15 minutes = %d", box.count())
	}
	m := box.sent[0]
	for _, w := range []string{"The address changed from " + ipX + " to " + ipY + ". " + (AddressChange{New: ipY, Reason: ReasonCannotTest, Inside: true}).ProbeText(), "Move now", "/-/admin/domains?change=un1"} {
		if !strings.Contains(m.Text, w) {
			t.Errorf("mail lacks %q:\n%s", w, m.Text)
		}
	}
	b, _ := json.Marshal(m.HTML)
	if !strings.Contains(string(b), "Move now") {
		t.Error("the HTML mail has no Move now button")
	}
}

// A hold released before 15 minutes never mails.
func TestHeldMailNotSentWhenReleasedEarly(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	box := &noticeBox{}
	r.reboot(t, box)
	r.mailOn(t)
	r.hold(t, AddressChange{ID: "h1", Old: ipX, New: ipY, At: r.now, Nodes: []string{"w1"}, Hold: HoldOneSource})
	r.at(r.now.Add(10 * time.Minute))
	r.o.noticesForTest(ctx)
	must(t, r.o.updateAddressChanges(ctx, func(cs []AddressChange) ([]AddressChange, error) {
		cs[0].Hold = ""
		return cs, nil
	}))
	r.at(r.now.Add(30 * time.Minute))
	r.o.noticesForTest(ctx)
	r.o.WaitMail()
	if box.count() != 0 {
		t.Errorf("mails = %d", box.count())
	}
}

// The problem starts with the change, then the reason.
func TestUnverifiedProblemStartsWithTheChange(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	c := AddressChange{ID: "u", Old: ipX, New: ipY, Hold: HoldUnverified, Reason: ReasonNoAnswer}
	want := "The address changed from " + ipX + " to " + ipY + ". " + c.ProbeText()
	if got := r.o.holdText(context.Background(), c); got != want {
		t.Errorf("holdText = %q", got)
	}
}

// Some zones done and one that could not be read: partly moved, never
// "failed", since stackr cannot know whether that zone has a record at the
// old address. A shared hold on an offline node says so.
func TestAddressStatePartlyAndOffline(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.o.dnsKick.Close() // the boot's own sync would finish the changes scripted here
	now := time.Now().UTC()
	r.hold(t, AddressChange{ID: "p", Old: ipX, New: ipY, At: now, Nodes: []string{"w1"}, Zones: []string{"broken.test"},
		Done: []dnscap.ZoneMoved{{Zone: "home.dev", Old: ipX, New: ipY, Moved: []dnscap.MovedRecord{{Name: "app", Type: "A"}}}}})
	r.hold(t, AddressChange{ID: "s", Old: ipX, New: ipY, At: now, Nodes: []string{"w1"}, Hold: HoldShared, HoldNode: "w2"})
	r.o.openProblem(ctx, addrMoveAlert+"p", SevCritical, "broken.test: no key")
	w2 := rigNode(t, r, "w2")
	w2.Status = node.StatusOffline
	must(t, r.o.store.Nodes.Update(ctx, w2))
	out, err := r.o.ListAddressChanges(ctx, r.admin)
	must(t, err)
	for _, c := range out {
		switch c.ID {
		case "p":
			if c.State != "partly" || c.Why != "Could not update broken.test. stackr tries again every 5 minutes." || c.Error != "broken.test: no key" {
				t.Errorf("partly = %+v", c)
			}
		case "s":
			if c.Why != "w2 is offline and may still use the old address. After 24 hours it no longer counts." {
				t.Errorf("offline = %q", c.Why)
			}
		}
	}
}

// A node's facts carry a waiting change as a note with its link, and a
// failed change of the node as the failure.
func TestNodeFactsCarryItsChanges(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.o.dnsKick.Close() // the boot's own sync would finish the changes scripted here
	r.hold(t, AddressChange{ID: "h", Old: ipX, New: ipY, At: time.Now().UTC(), Nodes: []string{"w1"}, Hold: HoldOneSource})
	d, err := r.o.NodeDetail(ctx, "w1")
	must(t, err)
	if len(d.AddressNotes) != 1 || d.AddressNotes[0].Message != "New address "+ipY+" is waiting for you." || d.AddressNotes[0].Link != "/-/admin/domains?change=h" {
		t.Fatalf("waiting = %+v", d.AddressNotes)
	}
	r.hold(t, AddressChange{ID: "m", Old: ipX, New: ipY, At: time.Now().UTC(), Nodes: []string{"w2"}, Zones: []string{"home.dev"}})
	r.o.openProblem(ctx, addrMoveAlert+"m", SevCritical, "home.dev: no key")
	if d, _ = r.o.NodeDetail(ctx, "w2"); d.AddressFailed != "home.dev: no key" {
		t.Errorf("failed = %q", d.AddressFailed)
	}
}

// A finished change that moved nothing and left nothing is quiet (its row
// stays); one that moved nothing but left records at the old address still
// mails, since those are what the admin must hear about.
func TestFinishedChangeThatMovedNothingIsQuiet(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	box := &noticeBox{}
	r.reboot(t, box)
	r.mailOn(t)
	done := r.now
	r.hold(t, AddressChange{ID: "z", Old: ipX, New: ipY, At: done, DoneAt: &done, Nodes: []string{"w1"},
		Done: []dnscap.ZoneMoved{{Zone: "home.dev", Old: ipX, New: ipY}}})
	r.o.noticesForTest(ctx)
	r.o.WaitMail()
	if r.o.hasProblem(ctx, addrChangedAlert("z")) || box.count() != 0 {
		t.Errorf("notice %v, mails %d", r.o.hasProblem(ctx, addrChangedAlert("z")), box.count())
	}
	out, err := r.o.ListAddressChanges(ctx, r.admin)
	must(t, err)
	if len(out) != 1 || out[0].State != "done" {
		t.Errorf("rows = %+v", out)
	}
	r.finish(t, "l", 0, done) // moved 0, left 1
	r.o.noticesForTest(ctx)
	r.o.WaitMail()
	if box.count() != 1 || r.o.hasProblem(ctx, addrChangedAlert("l")) {
		t.Errorf("left behind: mails %d, notice %v", box.count(), r.o.hasProblem(ctx, addrChangedAlert("l")))
	}
}

// While a change's records are being updated there is no Dismiss, and the
// service refuses it for a stale tab; held, partly moved, failed and done keep it.
func TestDismissRefusedWhileMoving(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.o.dnsKick.Close() // the boot's own sync would finish the change scripted here
	r.hold(t, AddressChange{ID: "mv", Old: ipX, New: ipY, At: time.Now().UTC(), Nodes: []string{"w1"}, Zones: []string{"home.dev"}})
	err := r.o.DismissAddressChange(ctx, r.admin, "mv")
	if c, ok := errs.IsConflict(err); !ok || c.Msg != "This change is being moved." {
		t.Fatalf("dismiss while moving = %v", err)
	}
	if cs := r.changes(t); cs[0].Dismissed {
		t.Error("dismissed while moving")
	}
	r.o.openProblem(ctx, addrMoveAlert+"mv", SevCritical, "home.dev: no key") // failed: the retry is not running
	must(t, r.o.DismissAddressChange(ctx, r.admin, "mv"))
}

// The retry wait is said as the constant it is.
func TestRetryTextMatchesTheRetryInterval(t *testing.T) {
	if retryText != "stackr tries again every 5 minutes." || dnsRetryEvery != 5*time.Minute {
		t.Errorf("%q vs %v", retryText, dnsRetryEvery)
	}
}
