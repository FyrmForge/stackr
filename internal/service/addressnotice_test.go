package service

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FyrmForge/hamr/pkg/email"
	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

// noticeBox is a mail transport that keeps what was sent.
type noticeBox struct {
	mu   sync.Mutex
	sent []email.Message
}

func (b *noticeBox) Send(_ context.Context, m email.Message) (*email.Result, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sent = append(b.sent, m)
	return &email.Result{}, nil
}

func (b *noticeBox) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.sent)
}

// reboot restarts the rig's panel with mail transport box and a base URL.
func (r *addrRig) reboot(t *testing.T, box *noticeBox, opts ...Option) { r.rebootWith(t, box, opts...) }

// rebootWith is reboot with any mail transport.
func (r *addrRig) rebootWith(t *testing.T, box email.Sender, opts ...Option) {
	t.Helper()
	must(t, r.o.Close())
	ifaces := []worker.Iface{{Name: "eth0", Prefixes: []string{"192.168.1.5/24"}}}
	opts = append([]Option{WithDocker(dockerfake.New()), WithVIP(vipStub{}), WithProxy(func(context.Context, json.RawMessage) error { return nil }),
		WithHostInterfaces(func() []worker.Iface { return ifaces }), r.seams()}, opts...)
	o, err := New(Config{DataDir: r.dir, SecretsKey: testKey, Conntrack: r.dir + "/nf_conntrack", MailTransport: box, BaseURL: "https://panel.example.com"}, opts...)
	must(t, err)
	t.Cleanup(func() { _ = o.Close() })
	o.trustAsync.Wait()
	r.o = o
}

// mailOn adds an admin and an SMTP connector with account mail on.
func (r *addrRig) mailOn(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	_, err := r.o.users.CreateAdmin(ctx, "adm@x.test", pwHash(t, "correct horse battery"), "Adm")
	must(t, err)
	_, err = r.o.AddConnector(ctx, ConnectorAdd{Kind: "smtp", Values: map[string]string{
		"host": "smtp.example.com", "port": "587", "tls": "starttls", "from_name": "stackr", "from_address": "panel@example.com", "account_mail": "true",
	}})
	must(t, err)
	if !r.o.MailOn(ctx) {
		t.Fatal("mail is not on")
	}
}

// finish records a finished change that moved n records (and left one).
func (r *addrRig) finish(t *testing.T, id string, n int, doneAt time.Time) {
	t.Helper()
	var moved []dnscap.MovedRecord
	for range n {
		moved = append(moved, dnscap.MovedRecord{Name: "app", Type: "A"})
	}
	must(t, r.o.updateAddressChanges(context.Background(), func(cs []AddressChange) ([]AddressChange, error) {
		return append(cs, AddressChange{
			ID: id, Old: ipX, New: ipY, At: doneAt, DoneAt: &doneAt,
			Done: []dnscap.ZoneMoved{{Zone: "home.dev", Old: ipX, New: ipY, Moved: moved, Left: []dnscap.MovedRecord{{Name: "mx", Type: "A"}}}},
		}), nil
	}))
}

func (r *addrRig) at(t time.Time) { r.mu.Lock(); r.now = t; r.mu.Unlock() }

func problemText(t *testing.T, o *Orchestrator, key string) (sev, msg string, ok bool) {
	t.Helper()
	v, ok, err := o.store.Settings.Get(context.Background(), problemKey(key))
	must(t, err)
	if !ok {
		return "", "", false
	}
	var p problemRow
	must(t, json.Unmarshal([]byte(v), &p))
	return p.Severity, p.Message, true
}

func TestNoticeChangedOpensAndExpires(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	done := r.now
	r.finish(t, "c1", 21, done)
	r.o.noticesForTest(ctx)
	sev, msg, ok := problemText(t, r.o, addrChangedAlert("c1"))
	if !ok || sev != SevInfo || msg != "Address changed from "+ipX+" to "+ipY+". 21 records moved, 1 not moved." {
		t.Fatalf("notice = %v %q %q", ok, sev, msg)
	}
	r.at(done.Add(23 * time.Hour))
	r.o.noticesForTest(ctx)
	if !r.o.hasProblem(ctx, addrChangedAlert("c1")) {
		t.Fatal("notice gone before 24 hours")
	}
	r.at(done.Add(25 * time.Hour))
	r.o.noticesForTest(ctx)
	if r.o.hasProblem(ctx, addrChangedAlert("c1")) {
		t.Fatal("notice still there after 24 hours")
	}
}

func TestNoticeChangedNeedsAMovedRecordAndGoesOnDismiss(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.finish(t, "none", 0, r.now)
	r.finish(t, "some", 1, r.now)
	r.o.noticesForTest(ctx)
	if r.o.hasProblem(ctx, addrChangedAlert("none")) {
		t.Fatal("a notice for a change that moved nothing")
	}
	if _, msg, ok := problemText(t, r.o, addrChangedAlert("some")); !ok || !strings.Contains(msg, "1 record moved") {
		t.Fatalf("notice = %v %q", ok, msg)
	}
	must(t, r.o.DismissAddressChange(ctx, r.admin, "some"))
	r.o.noticesForTest(ctx)
	if r.o.hasProblem(ctx, addrChangedAlert("some")) {
		t.Fatal("notice survived the dismiss")
	}
}

func TestNoticeMailOncePerChangeAcrossRestart(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	box := &noticeBox{}
	r.reboot(t, box)
	r.finish(t, "c1", 3, r.now)
	r.o.noticesForTest(ctx) // no mail connector yet
	r.o.WaitMail()
	if box.count() != 0 {
		t.Fatal("mail sent with mail off")
	}
	r.mailOn(t)
	r.o.noticesForTest(ctx)
	r.o.noticesForTest(ctx)
	r.o.WaitMail()
	if box.count() != 1 || box.sent[0].To[0].Email != "adm@x.test" || !strings.Contains(box.sent[0].Text, "3 records moved") {
		t.Fatalf("sent %d: %+v", box.count(), box.sent)
	}
	r.reboot(t, box)
	r.o.noticesForTest(ctx)
	r.o.WaitMail()
	if box.count() != 1 {
		t.Fatalf("a restart sent it again: %d", box.count())
	}
}

func TestNoticeNoMailForAnOldChange(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	box := &noticeBox{}
	r.reboot(t, box)
	r.mailOn(t)
	r.finish(t, "old", 3, r.now.Add(-48*time.Hour))
	r.o.noticesForTest(ctx)
	r.o.WaitMail()
	if box.count() != 0 {
		t.Fatal("mail for a change that finished two days ago")
	}
}

func TestNoticeHeldChangeMailsOnce(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	box := &noticeBox{}
	r.reboot(t, box)
	r.mailOn(t)
	r.zone(t)
	r.seed(t, "w1", ipX)
	r.see("w1", ipY, "w2")
	r.passes(2)
	cs := r.changes(t)
	if len(cs) != 1 || cs[0].Hold != HoldOneSource {
		t.Fatalf("changes = %+v", cs)
	}
	r.at(r.now.Add(heldMailAfter))
	r.o.noticesForTest(ctx)
	r.o.noticesForTest(ctx)
	r.o.WaitMail()
	if box.count() != 1 || !strings.Contains(box.sent[0].Text, "Move now") {
		t.Fatalf("held mail: %d %+v", box.count(), box.sent)
	}
}

func TestNoticeTypedHintAndKeep(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	_, err := r.o.SetNodePublicIP(ctx, r.admin, "w1", ipX)
	must(t, err)
	r.o.noticesForTest(ctx) // nothing found yet
	sev, msg, ok := problemText(t, r.o, addrTypedAlert("w1"))
	if !ok || sev != SevInfo || msg != "w1's address is typed in. Switch to Automatic so stackr follows changes." {
		t.Fatalf("hint = %v %q %q", ok, sev, msg)
	}
	r.seed(t, "w1", ipX) // the same as found
	r.o.noticesForTest(ctx)
	if sev, _, _ := problemText(t, r.o, addrTypedAlert("w1")); sev != SevInfo {
		t.Fatalf("same as found: %q", sev)
	}
	must(t, r.o.KeepTypedAddress(ctx, r.admin, "w1"))
	r.o.noticesForTest(ctx)
	if r.o.hasProblem(ctx, addrTypedAlert("w1")) {
		t.Fatal("hint back after keep")
	}
	// another typed value is a new question
	_, err = r.o.SetNodePublicIP(ctx, r.admin, "w1", ipZ)
	must(t, err)
	r.seed(t, "w1", ipZ)
	r.o.noticesForTest(ctx)
	if !r.o.hasProblem(ctx, addrTypedAlert("w1")) {
		t.Fatal("no hint for a new typed value")
	}
	// back to Automatic: gone
	_, err = r.o.SetNodePublicIP(ctx, r.admin, "w1", "")
	must(t, err)
	r.o.noticesForTest(ctx)
	if r.o.hasProblem(ctx, addrTypedAlert("w1")) {
		t.Fatal("hint on an Automatic node")
	}
	if err := r.o.KeepTypedAddress(ctx, r.admin, "w1"); err == nil {
		t.Fatal("kept a typed address on an Automatic node")
	}
}

func TestNoticeTypedDiffersIsRedMailsOnceAndCanBeKept(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	box := &noticeBox{}
	r.reboot(t, box)
	r.mailOn(t)
	_, err := r.o.SetNodePublicIP(ctx, r.admin, "w1", ipX)
	must(t, err)
	r.seed(t, "w1", ipY)
	r.o.noticesForTest(ctx)
	r.o.noticesForTest(ctx)
	r.o.WaitMail()
	sev, msg, ok := problemText(t, r.o, addrTypedAlert("w1"))
	if !ok || sev != SevCritical || msg != "w1's typed address is "+ipX+", but the internet sees "+ipY+"." {
		t.Fatalf("problem = %v %q %q", ok, sev, msg)
	}
	if box.count() != 1 || !strings.Contains(box.sent[0].Text, "load balancer or a relay") || !strings.Contains(box.sent[0].Text, "/-/admin/nodes?drawer=node:w1&tab=network") {
		t.Fatalf("mails = %d %+v", box.count(), box.sent)
	}
	// a load balancer in front: kept while they differ, the red goes
	must(t, r.o.KeepTypedAddress(ctx, r.admin, "w1"))
	r.o.noticesForTest(ctx)
	if r.o.hasProblem(ctx, addrTypedAlert("w1")) {
		t.Fatal("red problem after keep")
	}
	// another typed value is a new question
	_, err = r.o.SetNodePublicIP(ctx, r.admin, "w1", ipZ)
	must(t, err)
	r.o.noticesForTest(ctx)
	if sev, _, _ := problemText(t, r.o, addrTypedAlert("w1")); sev != SevCritical {
		t.Fatalf("new value: %q", sev)
	}
}

func TestNoticeKeptWhileMatchingStillGoesRed(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	_, err := r.o.SetNodePublicIP(ctx, r.admin, "w1", ipX)
	must(t, err)
	r.seed(t, "w1", ipX)
	must(t, r.o.KeepTypedAddress(ctx, r.admin, "w1"))
	r.o.noticesForTest(ctx)
	if r.o.hasProblem(ctx, addrTypedAlert("w1")) {
		t.Fatal("hint after keep")
	}
	r.seed(t, "w1", ipY) // it stops matching
	r.o.noticesForTest(ctx)
	if sev, _, _ := problemText(t, r.o, addrTypedAlert("w1")); sev != SevCritical {
		t.Fatalf("after the match is lost: %q", sev)
	}
}

// Two passes overlap: the first read the node before its address stopped
// matching and writes last. The second does not wait for it (the address
// watch would stand still behind a slow node), and its red problem stays.
func TestNoticeOldPassNeverClearsANewerProblem(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.typed(t, ipX)
	r.seed(t, "w1", ipX)
	must(t, r.o.KeepTypedAddress(ctx, r.admin, "w1"))
	r.o.SettleForTest() // no other pass reads the clock

	read, write := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	r.o.addr.seam.now = func() time.Time { // a pass asks the time after its reads, before its writes
		if first.CompareAndSwap(false, true) {
			close(read)
			<-write
		}
		return r.now
	}
	ended, second := make(chan struct{}), make(chan struct{})
	go func() { r.o.addressNotices(ctx); close(ended) }()
	<-read
	r.seed(t, "w1", ipY) // it stops matching
	go func() { r.o.addressNotices(ctx); close(second) }()
	select {
	case <-second:
	case <-time.After(20 * time.Second):
		t.Error("the second pass waits for the first")
	}
	close(write)
	<-ended
	<-second
	if sev, _, _ := problemText(t, r.o, addrTypedAlert("w1")); sev != SevCritical {
		t.Fatalf("after both passes: %q", sev)
	}
}

// notesGate holds the first read of the notices row until write closes.
type notesGate struct {
	store.SettingStore
	once        *sync.Once
	read, write chan struct{}
}

func (g notesGate) Get(ctx context.Context, key string) (string, bool, error) {
	if key == addressNotesKey {
		g.once.Do(func() { close(g.read); <-g.write })
	}
	return g.SettingStore.Get(ctx, key)
}

// The address watch does not wait for its notice pass: one stuck on a slow
// node would make every later look at the addresses skip.
func TestNoticeStuckPassNeverHoldsTheWatch(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	r.o.SettleForTest()
	g := notesGate{r.o.store.Settings, new(sync.Once), make(chan struct{}), make(chan struct{})}
	r.o.store.Settings = g
	ended := make(chan struct{})
	go func() { r.o.CheckAddresses(context.Background()); close(ended) }()
	<-g.read
	select {
	case <-ended:
	case <-time.After(20 * time.Second):
		t.Error("the watch waits for its notice pass")
	}
	close(g.write)
	<-ended
}

// auditHook runs f when an audit entry is written.
type auditHook struct {
	store.SecurityEventStore
	f func()
}

func (h auditHook) Create(ctx context.Context, e store.SecurityEvent) error {
	h.f()
	return h.SecurityEventStore.Create(ctx, e)
}

// The address stops matching while Keep runs and a pass opens the red
// problem: Keep was pressed for the match, so the problem comes back.
func TestNoticeKeepNeverHidesAProblemOpenedMeanwhile(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.typed(t, ipX)
	r.seed(t, "w1", ipX)
	r.o.SettleForTest()
	r.o.store.SecurityEvents = auditHook{r.o.store.SecurityEvents, func() { // after Keep's reads, before its clear
		r.seed(t, "w1", ipY)
		r.o.noticesForTest(ctx)
	}}
	must(t, r.o.KeepTypedAddress(ctx, r.admin, "w1"))
	r.o.SettleForTest()
	if sev, _, _ := problemText(t, r.o, addrTypedAlert("w1")); sev != SevCritical {
		t.Fatalf("after Keep: %q", sev)
	}
}

// settingGate holds the first read of one settings key until write closes.
// A flag, not a sync.Once: a second read while the first waits must go on.
type settingGate struct {
	store.SettingStore
	key         string
	first       *atomic.Bool
	read, write chan struct{}
}

func (g settingGate) Get(ctx context.Context, key string) (string, bool, error) {
	if key == g.key && g.first.CompareAndSwap(false, true) {
		close(g.read)
		<-g.write
	}
	return g.SettingStore.Get(ctx, key)
}

// A pass has read the finished change, then an admin dismisses it while the
// pass goes on: the pass must not open the notice for it.
func TestNoticeDismissedWhilePassRunsNeverOpensTheNotice(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.finish(t, "c1", 1, r.now)
	r.o.SettleForTest()

	read, write := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	r.o.addr.seam.now = func() time.Time { // a pass asks the time after its reads, before its writes
		if first.CompareAndSwap(false, true) {
			close(read)
			<-write
		}
		return r.now
	}
	ended := make(chan struct{})
	go func() { r.o.noticePass(ctx); close(ended) }()
	<-read
	must(t, r.o.DismissAddressChange(ctx, r.admin, "c1"))
	r.o.SettleForTest() // the pass that a dismiss starts ends before the old one goes on
	close(write)
	<-ended
	if r.o.hasProblem(ctx, addrChangedAlert("c1")) {
		t.Fatal("the notice opened for a change dismissed during the pass")
	}
}

// A typed address is kept while the pass is in typedDiffers for that node:
// the pass must not open the red problem that the keep has just closed.
func TestNoticeKeptWhileTypedDiffersRunsNeverOpensTheRed(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	_, err := r.o.SetNodePublicIP(ctx, r.admin, "w1", ipX)
	must(t, err)
	r.seed(t, "w1", ipY)
	r.o.SettleForTest()
	g := settingGate{SettingStore: r.o.store.Settings, key: publicKey("w1"), first: new(atomic.Bool), read: make(chan struct{}), write: make(chan struct{})}
	r.o.store.Settings = g
	ended := make(chan struct{})
	go func() { r.o.noticePass(ctx); close(ended) }()
	select {
	case <-g.read:
	case <-time.After(20 * time.Second):
		t.Fatal("the pass never reached typedDiffers")
	}
	must(t, r.o.KeepTypedAddress(ctx, r.admin, "w1")) // kept while the pass waits in typedDiffers
	r.o.SettleForTest()
	close(g.write)
	<-ended
	if sev, _, _ := problemText(t, r.o, addrTypedAlert("w1")); sev == SevCritical {
		t.Fatal("the red problem opened after the typed address was kept")
	}
}

// typed puts a typed address on w1 straight in the store: no pass starts.
func (r *addrRig) typed(t *testing.T, ip string) {
	t.Helper()
	n, err := r.o.store.Nodes.Get(context.Background(), "w1")
	must(t, err)
	n.PublicIP = ip
	must(t, r.o.store.Nodes.Update(context.Background(), n))
}

// blockBox holds every send until released.
type blockBox struct {
	noticeBox
	release chan struct{}
}

func (b *blockBox) Send(ctx context.Context, m email.Message) (*email.Result, error) {
	<-b.release
	return b.noticeBox.Send(ctx, m)
}

func TestNoticeSlowMailServerBlocksNothing(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	box := &blockBox{release: make(chan struct{})}
	r.rebootWith(t, box)
	r.mailOn(t)
	_, err := r.o.SetNodePublicIP(ctx, r.admin, "w1", ipX)
	must(t, err)
	r.finish(t, "c1", 2, r.now)
	r.o.noticesForTest(ctx) // a send is stuck now
	done := make(chan error, 1)
	go func() { done <- r.o.KeepTypedAddress(ctx, r.admin, "w1") }()
	select {
	case err := <-done:
		must(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("KeepTypedAddress waits for the mail server")
	}
	close(box.release)
	r.o.WaitMail()
	if box.count() != 1 {
		t.Fatalf("mails = %d", box.count())
	}
}

func TestNoticeMailFlagIsGivenBackWhenNobodyWasMailed(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	box := &noticeBox{}
	r.reboot(t, box)
	r.mailOn(t)
	// the only admin is disabled: the flag must not stay claimed
	us, _ := r.o.users.List(ctx)
	for _, u := range us {
		must(t, r.o.store.Users.SetColumn(ctx, u.ID, "active", false, time.Now()))
	}
	r.finish(t, "c1", 2, r.now)
	r.o.noticesForTest(ctx)
	if n, _ := r.o.loadNotes(ctx); len(n.Mailed) != 0 {
		t.Fatalf("flag kept with nobody mailed: %v", n.Mailed)
	}
	for _, u := range us {
		must(t, r.o.store.Users.SetColumn(ctx, u.ID, "active", true, time.Now()))
	}
	r.o.noticesForTest(ctx)
	r.o.WaitMail()
	if box.count() != 1 {
		t.Fatalf("mails = %d, want 1 once an admin is back", box.count())
	}
}

func TestNoticeClosedWarnsOnlyForFoundNodesTheProbeMissed(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.seed(t, "w1", ipX)
	r.seed(t, "w2", ipY)
	ns, _ := r.o.store.Nodes.List(ctx)
	cand := map[string]string{"w1": ipX, "w2": ipY}
	m := ClusterMap{Nodes: []ClusterNode{
		{ID: "w1", Name: "w1", Net: "n1", NoForward: true},
		{ID: "w2", Name: "w2", Net: "n1"},
		{ID: "w3", Name: "w3", Net: "n1", NoForward: true}, // typed or own address: not a candidate
	}, Networks: []ClusterNet{{ID: "n1", Router: true}}}
	r.o.applyClosed(ctx, m, cand)
	if sev, msg, ok := problemText(t, r.o, addrClosedAlert("w1")); !ok || sev != SevWarning || msg != "w1 was found at "+ipX+", but nothing answers there from outside." {
		t.Fatalf("closed = %v %q %q", ok, sev, msg)
	}
	if r.o.hasProblem(ctx, addrClosedAlert("w2")) || r.o.hasProblem(ctx, addrClosedAlert("w3")) {
		t.Fatal("a claim for a node the probe reached or that is no candidate")
	}
	// an unsure probe that another node answered, and a router forwarding to
	// another node, are not "nothing answers"
	m.Networks[0].Unsure, m.Networks[0].Forward = true, "w2"
	r.o.applyClosed(ctx, m, cand)
	if r.o.hasProblem(ctx, addrClosedAlert("w1")) {
		t.Fatal("a claim from an unsure probe")
	}
	m.Networks[0].Unsure = false
	r.o.applyClosed(ctx, m, cand)
	if r.o.hasProblem(ctx, addrClosedAlert("w1")) {
		t.Fatal("a claim for a router that forwards to another node")
	}
	m.Networks[0].Forward = ""
	r.o.applyClosed(ctx, m, cand)
	if !r.o.hasProblem(ctx, addrClosedAlert("w1")) {
		t.Fatal("no claim from a sure probe nobody answered")
	}
	m.Nodes[0].NoForward = false // forwarded now
	r.o.applyClosed(ctx, m, cand)
	if r.o.hasProblem(ctx, addrClosedAlert("w1")) {
		t.Fatal("claim stays after the port opens")
	}
	// the pass itself: w1 and w2 are found nodes but have no ingress on this map
	r.o.closedNotices(ctx, ns, r.now)
}

func TestNoticeProblemLink(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.finish(t, "c1", 1, r.now)
	nodes := map[string]bool{"w1": true}
	for key, want := range map[string]string{
		"address.typed.w1":    "?drawer=node:w1&tab=network",
		"address.closed.w1":   "?drawer=node:w1&tab=network",
		"address.disagree.w1": "?drawer=node:w1&tab=network",
		"address.changed.c1":  "/-/admin/domains",
		"address.move.c1":     "/-/admin/domains",
		"address.lookup":      "/-/admin/domains",
	} {
		if href, _, ok := r.o.problemLink(ctx, key, nodes); !ok || href != want {
			t.Errorf("%s: %q %v, want %q", key, href, ok, want)
		}
	}
	for _, key := range []string{"address.typed.gone", "address.closed.gone", "address.changed.gone", "address.hold.gone"} {
		if _, _, ok := r.o.problemLink(ctx, key, nodes); ok {
			t.Errorf("%s: link kept for something gone", key)
		}
	}
}

func TestSeverityRankInfoIsLowest(t *testing.T) {
	t.Parallel()
	if sevRank(SevCritical) <= sevRank(SevWarning) || sevRank(SevWarning) <= sevRank(SevInfo) {
		t.Fatal("rank order")
	}
	if !(Problem{Severity: SevInfo}).Info() || (Problem{Severity: SevWarning}).Info() {
		t.Fatal("Info")
	}
}

func TestNoticeProblemsListInfoLast(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.o.openProblem(ctx, "alert.address.changed.c1", SevInfo, "info")
	r.o.openProblem(ctx, "alert.address.lookup", SevWarning, "warn")
	r.finish(t, "c1", 1, r.now)
	ps, err := r.o.Problems(ctx)
	must(t, err)
	var got []string
	for _, p := range ps {
		if strings.HasPrefix(p.Key, "address.") {
			got = append(got, p.Severity)
		}
	}
	if !slices.Equal(got, []string{SevWarning, SevInfo}) {
		t.Fatalf("problems = %v", got)
	}
}

func TestAddressChangesForShowsOnlyTheOrgsZones(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	acme := store.Org{ID: "o-acme", Slug: "acme", Name: "Acme", CreatedAt: time.Now()}
	must(t, r.o.store.Orgs.Create(ctx, acme))
	for _, z := range []store.DNSDomain{
		{ID: "z-a", ConnectorID: "c", OrgID: &acme.ID, Name: "acme.dev"},
		{ID: "z-s", ConnectorID: "c", Name: "home.dev"},
	} {
		z.CreatedAt = time.Now()
		must(t, r.o.store.Connectors.Create(ctx, store.Connector{ID: "c" + z.ID, Kind: "x", Name: z.ID, Host: "x", Settings: "{}", Capabilities: store.StringList{"dns"}, CreatedAt: time.Now()}))
		z.ConnectorID = "c" + z.ID
		must(t, r.o.store.DNSDomains.Create(ctx, z))
	}
	now := time.Now()
	must(t, r.o.updateAddressChanges(ctx, func(cs []AddressChange) ([]AddressChange, error) {
		return []AddressChange{
			{ID: "mixed", Old: ipX, New: ipY, At: now, Nodes: []string{"w1"}, Zones: []string{"acme.dev", "home.dev"}, Files: []string{"secret.home.dev A (f.yml)"},
				Done: []dnscap.ZoneMoved{
					{Zone: "acme.dev", Moved: []dnscap.MovedRecord{{Name: "shop", Type: "A"}}},
					{Zone: "home.dev", Moved: []dnscap.MovedRecord{{Name: "vault", Type: "A"}}},
				}},
			{ID: "other", Old: ipX, New: ipY, At: now, Done: []dnscap.ZoneMoved{{Zone: "home.dev", Moved: []dnscap.MovedRecord{{Name: "vault", Type: "A"}}}}},
		}, nil
	}))
	got, err := r.o.AddressChangesFor(ctx, &acme.ID)
	must(t, err)
	if len(got) != 1 || got[0].ID != "mixed" || len(got[0].Done) != 1 || got[0].Done[0].Zone != "acme.dev" ||
		!slices.Equal(got[0].Zones, []string{"acme.dev"}) || len(got[0].Files) != 0 || len(got[0].Nodes) != 0 {
		t.Fatalf("org view = %+v", got)
	}
	all, err := r.o.AddressChangesFor(ctx, nil)
	must(t, err)
	if len(all) != 2 {
		t.Fatalf("server view = %d", len(all))
	}
}

func TestNodeOutAddressFieldsAndRedaction(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.seed(t, "w1", ipY)
	n, _ := r.o.store.Nodes.Get(ctx, "w1")
	out, err := r.o.nodeOut(ctx, n)
	must(t, err)
	if out.AddressMode != AddressAutomatic || out.FoundIP != ipY || out.FoundAt == nil || out.EffectiveIP != ipY {
		t.Fatalf("automatic: %+v", out)
	}
	out, err = r.o.SetNodePublicIP(ctx, r.admin, "w1", ipX)
	must(t, err)
	if out.AddressMode != AddressFixed || out.PublicIP != ipX || out.EffectiveIP != ipX || out.FoundIP != ipY {
		t.Fatalf("fixed: %+v", out)
	}
	d, err := r.o.NodeDetail(ctx, "w1")
	must(t, err)
	if d.AddressMode != AddressFixed || d.EffectiveIP != ipX || d.FoundIP != ipY {
		t.Fatalf("detail: %+v", d)
	}
	red := out.Redacted()
	if red.PublicIP != "" || red.FoundIP != "" || red.FoundAt != nil || red.EffectiveIP != "" {
		t.Fatalf("redacted: %+v", red)
	}
}

func TestPlanAutomaticAddress(t *testing.T) {
	t.Parallel()
	f := &zoneFake{rs: []libdns.RR{
		{Name: "shop", Type: "A", Data: ipX, TTL: 300 * time.Second},
		{Name: "blog", Type: "A", Data: ipX, TTL: 300 * time.Second},
		{Name: "other", Type: "A", Data: ipZ, TTL: 300 * time.Second},
		{Name: "deep.stackr", Type: "A", Data: ipX, TTL: 300 * time.Second},
		{Name: "@", Type: "TXT", Data: ipX},
	}}
	r := newAddrRig(t)
	ctx := context.Background()
	must(t, r.o.Close())
	ifaces := []worker.Iface{{Name: "eth0", Prefixes: []string{"192.168.1.5/24"}}}
	o, err := New(Config{DataDir: r.dir, SecretsKey: testKey, Conntrack: r.dir + "/nf_conntrack"},
		WithDocker(dockerfake.New()), WithVIP(vipStub{}), WithProxy(func(context.Context, json.RawMessage) error { return nil }),
		WithHostInterfaces(func() []worker.Iface { return ifaces }), r.seams(),
		WithDNS(func(string, DNSCreds) (DNSProvider, error) { return f, nil }))
	must(t, err)
	t.Cleanup(func() { _ = o.Close() })
	o.trustAsync.Wait()
	r.o = o
	c, err := o.AddConnector(ctx, ConnectorAdd{Kind: "namecheap", Values: map[string]string{"user": "u", "key": "k", "client_ip": "203.0.113.7"}})
	must(t, err)
	_, err = o.ManageDNSDomain(ctx, nil, c.Connector.ID, "acme.dev", []string{})
	must(t, err)
	o.WaitDNS() // the sync of the new zone is done before the rows are made by hand

	if _, err := o.PlanAutomaticAddress(ctx, &Principal{}, "w1"); err == nil {
		t.Fatal("a non admin planned")
	}
	p, err := o.PlanAutomaticAddress(ctx, r.admin, "w1") // Automatic already
	must(t, err)
	if p.Typed != "" || len(p.Zones) != 0 {
		t.Fatalf("automatic node: %+v", p)
	}
	_, err = o.SetNodePublicIP(ctx, r.admin, "w1", ipX)
	must(t, err)
	o.WaitDNS()
	// stackr made blog on this domain; shop and deep.stackr are foreign: the
	// same address gives no right to them, so they are listed as left
	zs, err := o.dns.All(ctx)
	must(t, err)
	must(t, o.store.DNSRecords.Create(ctx, store.DNSRecord{ID: "r1", Zone: "acme.dev", DNSDomainID: &zs[0].ID, Name: "blog", Type: "A", Value: ipX, CreatedAt: time.Now()}))
	p, err = o.PlanAutomaticAddress(ctx, r.admin, "w1")
	must(t, err)
	if p.Typed != ipX || p.Found != "" || len(p.Zones) != 1 || p.Zones[0].Zone != "acme.dev" ||
		len(p.Zones[0].Records) != 1 || p.Zones[0].Records[0].Host != "blog.acme.dev" || p.Zones[0].Records[0].Foreign {
		t.Fatalf("plan = %+v", p)
	}
	left := map[string]bool{}
	for _, rec := range p.Left {
		left[rec.Host] = rec.Foreign
	}
	if len(left) != 2 || !left["shop.acme.dev"] || !left["deep.stackr.acme.dev"] {
		t.Fatalf("left = %+v", p.Left)
	}
	must(t, o.store.Nodes.SetFound(ctx, "w1", ipY, time.Now()))
	if p, _ = o.PlanAutomaticAddress(ctx, r.admin, "w1"); p.Found != ipY {
		t.Fatalf("found = %q", p.Found)
	}
}
