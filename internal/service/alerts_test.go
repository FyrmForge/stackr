package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/orgplan"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
	"github.com/FyrmForge/stackr/internal/worker"
)

type hookHit struct {
	a   Alert
	sig string
	raw []byte
}

// hook is a webhook receiver; codes answers the first posts in order, 200 after.
type hook struct {
	srv   *httptest.Server
	got   chan hookHit
	mu    sync.Mutex
	codes []int
}

func newHook(t *testing.T, codes ...int) *hook {
	t.Helper()
	h := &hook{got: make(chan hookHit, 32), codes: codes}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var a Alert
		_ = json.Unmarshal(b, &a)
		h.got <- hookHit{a, r.Header.Get(AlertSignatureHeader), b}
		h.mu.Lock()
		code := http.StatusOK
		if len(h.codes) > 0 {
			code, h.codes = h.codes[0], h.codes[1:]
		}
		h.mu.Unlock()
		w.WriteHeader(code)
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *hook) next(t *testing.T) hookHit {
	t.Helper()
	select {
	case x := <-h.got:
		return x
	case <-time.After(5 * time.Second):
		t.Fatal("no alert arrived")
	}
	return hookHit{}
}

// events are the alerts that arrive before a sentinel queued now: the queue
// is FIFO, so the sentinel proves nothing else is on the way.
func (h *hook) events(t *testing.T, o *Orchestrator) []string {
	t.Helper()
	o.alert(Alert{Event: "sentinel"})
	var out []string
	for {
		x := h.next(t)
		if x.a.Event == "sentinel" {
			return out
		}
		out = append(out, x.a.Event+":"+x.a.Severity)
	}
}

func alertsTo(t *testing.T, o *Orchestrator, h *hook, secret string) {
	t.Helper()
	s := secret
	must(t, o.SetAlerts(context.Background(), h.srv.URL+"/hook/token", &s))
}

// The test send arrives signed with the stored secret; the secret is sealed
// at rest, the URL masked and the delivery recorded.
func TestAlertTestSendIsSigned(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	o := w.orch
	if err := o.TestAlert(ctx); err != errAlertsOff {
		t.Fatalf("test with no URL = %v", err)
	}
	h := newHook(t)
	alertsTo(t, o, h, "s3cret")
	must(t, o.TestAlert(ctx))
	x := h.next(t)
	if x.a.Event != AlertTest || x.sig != alertSig("s3cret", x.raw) || !strings.HasPrefix(x.sig, "sha256=") {
		t.Errorf("test alert = %+v sig %q", x.a, x.sig)
	}
	if _, err := time.Parse(time.RFC3339, x.a.At); err != nil {
		t.Errorf("at = %q", x.a.At)
	}
	raw, _, _ := o.store.Settings.Get(ctx, alertSecretKey)
	if !strings.HasPrefix(raw, "enc2:") {
		t.Errorf("secret stored as %q", raw)
	}
	s, err := o.AlertSettings(ctx)
	must(t, err)
	if s.URL != h.srv.URL+"/…" || !s.SecretSet || s.Last == nil || !s.Last.OK {
		t.Errorf("settings = %+v", s)
	}
	// a blank URL keeps the stored one; nil keeps the secret; "" clears it
	must(t, o.SetAlerts(ctx, "", nil))
	empty := ""
	must(t, o.SetAlerts(ctx, "", &empty))
	must(t, o.TestAlert(ctx))
	if x := h.next(t); x.sig != "" {
		t.Errorf("unsigned alert has %q", x.sig)
	}
	if err := o.SetAlerts(ctx, "ftp://x", nil); err == nil {
		t.Error("ftp URL taken")
	}
	must(t, o.ClearAlerts(ctx))
	if s, _ := o.AlertSettings(ctx); s.URL != "" || s.SecretSet || s.Last != nil {
		t.Errorf("after clear = %+v", s)
	}
}

// 5xx is retried with backoff; other 4xx is not, and the failure is recorded.
func TestAlertRetries(t *testing.T) {
	ctx := context.Background()
	alertBackoff = time.Millisecond
	t.Cleanup(func() { alertBackoff = 2 * time.Second })
	o := newWorld(t).orch
	h := newHook(t, 500, 503)
	alertsTo(t, o, h, "")
	must(t, o.sendAlert(ctx, Alert{Event: "x"}, 4))
	if n := len(h.got); n != 3 {
		t.Errorf("%d posts for two 5xx, want 3", n)
	}
	for len(h.got) > 0 {
		<-h.got
	}
	h.codes = []int{400}
	if err := o.sendAlert(ctx, Alert{Event: "x"}, 4); err == nil {
		t.Fatal("400 = nil")
	}
	if n := len(h.got); n != 1 {
		t.Errorf("%d posts for a 400, want 1", n)
	}
	s, _ := o.AlertSettings(ctx)
	if s.Last == nil || s.Last.OK || s.Last.Reason != "HTTP 400" {
		t.Errorf("last = %+v", s.Last)
	}
	if err := o.TestAlert(ctx); err != nil {
		t.Errorf("test after = %v", err)
	}
}

// An alert the webhook refused is held and goes out on the next retry; a
// held queue past its cap drops the oldest and says so.
func TestHeldAlertsAreSentAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o := newWorld(t).orch
	h := newHook(t, 500)
	alertsTo(t, o, h, "")
	o.alertHold.add(Alert{Event: "node.offline"})
	o.retryHeld(ctx) // 500: stays held
	if x := h.next(t); x.a.Event != "node.offline" {
		t.Fatalf("first post = %s", x.a.Event)
	}
	o.retryHeld(ctx)
	if x := h.next(t); x.a.Event != "node.offline" {
		t.Fatalf("retry post = %s", x.a.Event)
	}
	if n := len(o.alertHold.take()); n != 0 {
		t.Errorf("%d still held after delivery", n)
	}
	for range alertHoldMax + 2 {
		o.alertHold.add(Alert{Event: "x"})
	}
	if o.alertHold.dropped != 2 {
		t.Errorf("dropped = %d, want 2", o.alertHold.dropped)
	}
}

// A worker that drops alerts once as it goes offline; its first join says
// nothing.
func TestNodeOfflineAlertsOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o := newClusterPanel(t)
	h := newHook(t)
	alertsTo(t, o, h, "")
	_, srv, _ := workerNodeWith(t, o, "w1", node.StatusJoined, worker.Config{})
	must(t, o.refreshNodeClients(ctx))
	srv.Close()
	for range 4 {
		must(t, o.refreshNodeClients(ctx))
	}
	got := h.events(t, o)
	if len(got) != 1 || got[0] != AlertNodeOffline+":"+SevCritical {
		t.Errorf("events = %v", got)
	}
}

func TestNodeEvent(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		prev, next, want string
	}{
		{node.StatusOnline, node.StatusOffline, AlertNodeOffline},
		{node.StatusOffline, node.StatusOnline, AlertNodeOnline},
		{node.StatusJoined, node.StatusOnline, ""},
		{node.StatusOffline, node.StatusOffline, ""},
	} {
		a, ok := nodeEvent("w1", c.prev, c.next)
		if ok != (c.want != "") || a.Event != c.want {
			t.Errorf("%s -> %s = %q %v", c.prev, c.next, a.Event, ok)
		}
	}
}

// Disk low fires once per crossing and resets on recovery; a disk the node
// does not report changes nothing.
func TestDiskAlertOncePerCrossing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o := newWorld(t).orch
	h := newHook(t)
	alertsTo(t, o, h, "")
	n := store.Node{ID: "n1", Name: "n1"}
	const g = 1 << 30
	steps := []struct {
		free, total uint64
		fires       int
	}{
		{50 * g, 100 * g, 0},
		{5 * g, 100 * g, 1}, // under 10%
		{4 * g, 100 * g, 0},
		{0, 0, 0}, // not reported
		{3 * g, 100 * g, 0},
		{50 * g, 100 * g, 0}, // recovered
		{g / 2, 2 * g, 1},    // under 1 GB
	}
	for i, s := range steps {
		o.diskAlert(ctx, n, s.free, s.total)
		if got := h.events(t, o); len(got) != s.fires {
			t.Errorf("step %d: %v", i, got)
		}
	}
}

// A cert fires once at 14 days, once at 3, and again after a renewal.
func TestCertAlertStages(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o := newWorld(t).orch
	h := newHook(t)
	alertsTo(t, o, h, "")
	now := time.Now()
	day := 24 * time.Hour
	for i, s := range []struct {
		left time.Duration
		want string
	}{
		{20 * day, ""},
		{10 * day, SevWarning},
		{9 * day, ""},
		{2 * day, SevCritical},
		{-day, ""}, // expired: still the 3 day stage
		{90 * day, ""},
		{10 * day, SevWarning},
	} {
		o.certAlert(ctx, "x", "ctl", "test certificate", now.Add(s.left), now)
		got := h.events(t, o)
		want := 0
		if s.want != "" {
			want = 1
		}
		if len(got) != want || (want == 1 && got[0] != AlertCertExpiring+":"+s.want) {
			t.Errorf("step %d: %v", i, got)
		}
	}
}

// A failed panel backup opens its problem, manual or scheduled; a later good
// run of either kind clears it.
func TestPanelBackupFailureOpensProblem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	o := w.orch
	_, srv := newFakeS3(t)
	good := w.globalS3(t, srv.URL)
	dead, err := o.CreateBackupDest(ctx, nil, BackupDestSpec{Name: "dead", Endpoint: "http://127.0.0.1:1", Bucket: "b", AccessKey: "a", SecretKey: "s"})
	must(t, err)
	run := func(scheduled bool, d BackupDest) {
		must(t, o.SetSettings(ctx, map[string]string{"panel_backup_dest": d.ID}))
		b, _ := json.Marshal(panelBackupJob{Scheduled: scheduled, DestID: d.ID})
		_ = o.handlers()[kindPanelBackup](ctx, &jobs.Run{Job: store.Job{Payload: string(b)}, Log: io.Discard})
	}
	open := func() bool {
		ps, err := o.Problems(ctx)
		must(t, err)
		return slices.ContainsFunc(ps, func(p Problem) bool { return p.Key == "backup.panel" })
	}
	for _, tt := range []struct{ fail, clear bool }{{false, true}, {true, false}} {
		run(tt.fail, dead)
		if !open() {
			t.Fatalf("a failed run (scheduled %v) opened no problem", tt.fail)
		}
		run(tt.clear, good)
		if tt.clear && open() {
			t.Errorf("a good scheduled run kept the problem")
		}
		if !tt.clear {
			// a manual run to another destination says nothing about the problem
			if !open() {
				t.Errorf("a good manual run elsewhere cleared the problem")
			}
			run(true, good)
			if open() {
				t.Errorf("a good scheduled run kept the problem")
			}
		}
	}
}

// A scheduled backup that fails alerts; a manual one and a skip do not.
func TestScheduledBackupFailureAlerts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o := newWorld(t).orch
	h := newHook(t)
	alertsTo(t, o, h, "")
	run := func(p backupJob) {
		b, _ := json.Marshal(p)
		_ = o.handlers()[kindBackup](ctx, &jobs.Run{Job: store.Job{Payload: string(b)}, Log: io.Discard})
	}
	run(backupJob{VolumeID: "gone"})
	if got := h.events(t, o); len(got) != 0 {
		t.Errorf("manual: %v", got)
	}
	run(backupJob{VolumeID: "gone", ScheduleID: "s1"})
	if got := h.events(t, o); len(got) != 1 || got[0] != AlertBackupFailed+":"+SevCritical {
		t.Errorf("scheduled: %v", got)
	}
	o.backupResult(ctx, "x", "", "volume x", fmt.Errorf("%w: node offline", jobs.ErrSkipped))
	o.backupResult(cancelledCtx(jobs.ErrCancelled), "x", "", "volume x", context.Canceled)
	if got := h.events(t, o); len(got) != 0 {
		t.Errorf("skipped: %v", got)
	}
}

// A failing schedule alerts once, then after backupRemind; a success resets
// it and a skip changes nothing. The state is a row, so a restart keeps it.
func TestBackupFailedDebounce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o := newWorld(t).orch
	h := newHook(t)
	alertsTo(t, o, h, "")
	fail := errors.New("s3 down")
	step := func(name string, err error, want int) {
		t.Helper()
		o.backupResult(ctx, "schedule.s1", "", "volume x", err)
		if got := h.events(t, o); len(got) != want {
			t.Errorf("%s: %v, want %d", name, got, want)
		}
	}
	step("first failure", fail, 1)
	step("again", fail, 0)
	step("skip", fmt.Errorf("%w: offline", jobs.ErrSkipped), 0)
	step("still", fail, 0)
	o.backupResult(ctx, "schedule.s2", "", "volume y", fail) // another schedule has its own state
	if got := h.events(t, o); len(got) != 1 {
		t.Errorf("other schedule: %v", got)
	}
	step("success", nil, 0)
	step("fails again", fail, 1)
	must(t, o.store.Settings.Set(ctx, "alert.backup.schedule.s1", time.Now().Add(-backupRemind-time.Hour).UTC().Format(time.RFC3339)))
	o.backupResult(ctx, "schedule.s1", "", "volume x", fail)
	if x := h.next(t); x.a.Event != AlertBackupFailed || !strings.Contains(x.a.Message, "still fails") {
		t.Errorf("reminder: %+v", x.a)
	}
	step("after reminder", fail, 0)
}

// A long message keeps its head and its tail, at most 300 characters.
func TestOneLineCutsTheMiddle(t *testing.T) {
	t.Parallel()
	s := "HEAD " + strings.Repeat("x ", 400) + "\n the real cause TAIL"
	got := oneLine(s)
	if n := len([]rune(got)); n > 300 {
		t.Errorf("%d runes", n)
	}
	if !strings.HasPrefix(got, "HEAD ") || !strings.HasSuffix(got, "the real cause TAIL") || !strings.Contains(got, "…") {
		t.Errorf("%q", got)
	}
	if short := "a\nb"; oneLine(short) != "a b" {
		t.Errorf("short: %q", oneLine(short))
	}
}

// Three restarts inside ten minutes fire container.crashloop once; it
// clears with container.recovered when the window passes quietly.
func TestCrashloopAlertFiresAndClears(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	h := newHook(t)
	alertsTo(t, w.orch, h, "")
	w.tile(t, "worker", true)
	now := time.Now()
	steps := []struct {
		at       time.Duration
		restarts int
		want     []string
	}{
		{0, 1, nil},
		{time.Minute, 2, nil},
		{2 * time.Minute, 4, []string{AlertCrashloop + ":" + SevCritical}},
		{3 * time.Minute, 5, nil}, // still looping: no repeat
		{20 * time.Minute, 5, []string{AlertCrashOK + ":" + SevInfo}},
	}
	for i, s := range steps {
		w.fake.Details = map[string]docker.Detail{"c-worker": {ID: "c-worker", Running: true, RestartCount: s.restarts}}
		w.orch.containerAlerts(ctx, now.Add(s.at))
		if got := h.events(t, w.orch); !slices.Equal(got, s.want) {
			t.Errorf("step %d: %v, want %v", i, got, s.want)
		}
	}
}

// An OOM kill fires memory.low once per kill.
func TestOOMKillAlerts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	h := newHook(t)
	alertsTo(t, w.orch, h, "")
	w.tile(t, "api", true)
	for i, s := range []struct {
		oom      bool
		restarts int
		fires    int
	}{{false, 0, 0}, {true, 1, 1}, {true, 1, 0}, {false, 1, 0}, {true, 2, 1}} {
		w.fake.Details = map[string]docker.Detail{"c-api": {ID: "c-api", Running: true, OOMKilled: s.oom, RestartCount: s.restarts}}
		w.orch.containerAlerts(ctx, time.Now())
		got := h.events(t, w.orch)
		if len(got) != s.fires || (s.fires == 1 && got[0] != AlertMemoryLow+":"+SevCritical) {
			t.Errorf("step %d: %v", i, got)
		}
	}
}

// Low memory must hold for five minutes before memory.low; recovery says so.
func TestMemoryAlertNeedsFiveMinutes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o := newWorld(t).orch
	h := newHook(t)
	alertsTo(t, o, h, "")
	n := store.Node{ID: "n1", Name: "n1"}
	const g = 1 << 30
	now := time.Now()
	for i, s := range []struct {
		at    time.Duration
		free  uint64
		fires []string
	}{
		{0, 5 * g, nil}, // 5% of 100
		{4 * time.Minute, 5 * g, nil},
		{6 * time.Minute, 5 * g, []string{AlertMemoryLow + ":" + SevWarning}},
		{7 * time.Minute, 4 * g, nil},
		{8 * time.Minute, 50 * g, []string{AlertMemoryOK + ":" + SevInfo}},
		{9 * time.Minute, 5 * g, nil}, // the clock restarts
		{10 * time.Minute, 0, nil},    // not reported
	} {
		o.memAlert(ctx, n, s.free, 100*g, now.Add(s.at))
		if got := h.events(t, o); !slices.Equal(got, s.fires) {
			t.Errorf("step %d: %v, want %v", i, got, s.fires)
		}
	}
}

// The heartbeat URL is GET once a minute while set, and not when empty.
func TestHeartbeatPingsOnSchedule(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o := newWorld(t).orch
	var mu sync.Mutex
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet {
			hits++
		}
	}))
	t.Cleanup(srv.Close)
	now := time.Now()
	o.heartbeat(ctx, now) // off
	must(t, o.SetHeartbeat(ctx, srv.URL+"/ping/token"))
	for _, d := range []time.Duration{0, 30 * time.Second, time.Minute, 90 * time.Second, 2 * time.Minute} {
		o.heartbeat(ctx, now.Add(d))
	}
	if hits != 3 { // 0, 1m, 2m
		t.Errorf("pings = %d, want 3", hits)
	}
	if s, err := o.AlertSettings(ctx); err != nil || strings.Contains(s.Heartbeat, "token") || s.Heartbeat == "" {
		t.Errorf("settings = %q, %v", s.Heartbeat, err)
	}
	if err := o.SetHeartbeat(ctx, "ftp://x"); err == nil {
		t.Error("a non-http URL was accepted")
	}
}

// An invalid config file opens a problem and alerts once; a plan that
// parses again clears it, and waiting changes read as a drift problem.
func TestConfigStateAlertsOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o := newClusterPanel(t)
	h := newHook(t)
	alertsTo(t, o, h, "")
	for range 3 {
		o.configState(ctx, "server", "The server config file", orgplan.Error, "bad key", "")
	}
	if !o.hasProblem(ctx, "alert.config.invalid.server") {
		t.Error("no invalid problem")
	}
	if got := h.events(t, o); len(got) != 1 || got[0] != AlertConfigBad+":"+SevWarning {
		t.Errorf("events = %v", got)
	}
	o.configState(ctx, "server", "The server config file", orgplan.Pending, "", "2 changes")
	if o.hasProblem(ctx, "alert.config.invalid.server") || !o.hasProblem(ctx, "alert.config.drift.server") {
		t.Error("pending should swap invalid for drift")
	}
	o.configState(ctx, "server", "The server config file", orgplan.Clean, "", "")
	if o.hasProblem(ctx, "alert.config.drift.server") {
		t.Error("clean left the drift problem")
	}
}

// An org's config problem links to that org's Config as code tab, not to a
// page that loops back to the problem.
func TestOrgConfigProblemLinksToConfigTab(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o := newClusterPanel(t)
	must(t, o.store.Orgs.Create(ctx, store.Org{ID: "o1", Name: "acme", Slug: "acme", EnvColors: "{}", Settings: "{}", CreatedAt: time.Now()}))
	href, text, ok := o.problemLink(ctx, "config.drift.o1", map[string]bool{})
	if !ok || text != "Open config" || href != "/acme?drawer=org:o1&tab=config" {
		t.Errorf("link = %q %q %v", href, text, ok)
	}
}

// The alert tick and the connector run loop both sample restarts.
func TestCrashSampleConcurrent(t *testing.T) {
	o := &Orchestrator{alertMem: &alertState{restarts: map[string][]restartSample{}}}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 200 {
				o.crashSample(fmt.Sprint("c", i, j%5), j, time.Now())
			}
		}()
	}
	wg.Wait()
}

func u64(v uint64) *uint64 { return &v }

// problemMsg is the open problem's text behind an alert key, "" if none.
func problemMsg(t *testing.T, o *Orchestrator, key string) string {
	t.Helper()
	v, ok, _ := o.store.Settings.Get(context.Background(), problemKey(key))
	if !ok {
		return ""
	}
	var r problemRow
	must(t, json.Unmarshal([]byte(v), &r))
	if r.Severity != SevCritical {
		t.Errorf("severity %q", r.Severity)
	}
	return r.Message
}

// The node's kernel kill counter: the first rise opens a critical problem and
// sends one alert, later rises only count; a drop (reboot) counts the new
// kills from zero; 24 hours without a kill clears, even with no count coming.
func TestNodeOOMKillCounter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o := newWorld(t).orch
	h := newHook(t)
	alertsTo(t, o, h, "")
	n := store.Node{ID: "n1", Name: "n1"}
	now := time.Now()
	one := "n1: 1 process was killed for running out of memory."
	for i, s := range []struct {
		at    time.Duration
		count *uint64
		fires int
		line  string // "" = no problem open
	}{
		{0, nil, 0, ""},
		{0, u64(5), 0, ""}, // first sight: old kills are not news
		{time.Minute, u64(5), 0, ""},
		{2 * time.Minute, u64(6), 1, one},
		{3 * time.Minute, u64(8), 0, "n1: 3 processes were killed for running out of memory."}, // no second alert
		{4 * time.Minute, u64(0), 0, "n1: 3 processes were killed for running out of memory."}, // rebooted
		{5 * time.Minute, nil, 0, "n1: 3 processes were killed for running out of memory."},
		{6 * time.Minute, u64(2), 0, "n1: 5 processes were killed for running out of memory."}, // all of 2 are new
		{6*time.Minute + 24*time.Hour, nil, 0, ""},                                             // no count, still clears
		{7*time.Minute + 24*time.Hour, u64(2), 0, ""},
		{8*time.Minute + 24*time.Hour, u64(3), 1, one},                                                      // a new line, a new alert
		{9*time.Minute + 24*time.Hour, u64(1), 0, "n1: 2 processes were killed for running out of memory."}, // drop to non-zero
	} {
		o.oomNodeAlert(ctx, n, s.count, now.Add(s.at))
		got := h.events(t, o)
		if len(got) != s.fires || (s.fires == 1 && got[0] != AlertMemoryLow+":"+SevCritical) {
			t.Errorf("step %d: %v", i, got)
		}
		if m := problemMsg(t, o, "alert.oomkill.n1"); m != s.line {
			t.Errorf("step %d: problem %q, want %q", i, m, s.line)
		}
	}
}

// The webhook says how many were killed, in the singular for one.
func TestNodeOOMKillAlertText(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o := newWorld(t).orch
	h := newHook(t)
	alertsTo(t, o, h, "")
	now := time.Now()
	for _, c := range []struct {
		id    string
		delta uint64
		want  string
	}{{"a", 1, "a: 1 process killed for running out of memory."}, {"b", 3, "b: 3 processes killed for running out of memory."}} {
		n := store.Node{ID: c.id, Name: c.id}
		o.oomNodeAlert(ctx, n, u64(10), now)
		o.oomNodeAlert(ctx, n, u64(10+c.delta), now)
		if got := h.next(t).a; got.Message != c.want || got.Node != c.id || got.Subject != c.id {
			t.Errorf("%+v, want %q", got, c.want)
		}
	}
}

// A row that does not parse is a first sight: no replay of every kill.
func TestNodeOOMKillUnreadableRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o := newWorld(t).orch
	h := newHook(t)
	alertsTo(t, o, h, "")
	n := store.Node{ID: "n1", Name: "n1"}
	must(t, o.store.Settings.Set(ctx, "alert.oomkill.n1", "junk"))
	o.openProblem(ctx, "alert.oomkill.n1", SevCritical, "n1: 2 processes were killed for running out of memory.")
	o.oomNodeAlert(ctx, n, u64(900), time.Now())
	if got := h.events(t, o); len(got) != 0 || problemMsg(t, o, "alert.oomkill.n1") != "" {
		t.Errorf("%v", got)
	}
	if v, _, _ := o.store.Settings.Get(ctx, "alert.oomkill.n1"); !strings.HasPrefix(v, "900 ") {
		t.Errorf("row %q", v)
	}
}

// The tick reads the mesh's facts: a rise in a worker's count opens its line.
func TestMemoryAlertsTickOpensNodeLine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := quietWorld(t)
	o := w.orch
	must(t, o.store.Nodes.Create(ctx, store.Node{ID: "w1", Name: "h3", Slug: "h3", Role: node.Worker, Tags: "[]",
		Status: node.StatusOnline, CreatedAt: time.Now()}))
	set := func(k uint64) {
		o.mesh.mu.Lock()
		o.mesh.facts["w1"] = worker.Facts{OOMKills: u64(k)}
		o.mesh.mu.Unlock()
	}
	set(1)
	o.memoryAlerts(ctx, time.Now())
	set(2)
	o.memoryAlerts(ctx, time.Now())
	if m := problemMsg(t, o, "alert.oomkill.w1"); m != "h3: 1 process was killed for running out of memory." {
		t.Errorf("%q", m)
	}
	ps, err := o.Problems(ctx)
	must(t, err)
	if len(ps) != 1 || ps[0].Link != "?drawer=node:w1" {
		t.Errorf("%+v", ps)
	}
}

// A single node install has no mesh facts for the controller: the tick takes
// them from its local worker (read under HostRoot).
func TestMemoryAlertsOneNodeInstall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	vm := filepath.Join(root, "proc", "vmstat")
	must(t, os.MkdirAll(filepath.Dir(vm), 0o755))
	must(t, os.MkdirAll(filepath.Join(root, "sys/fs/cgroup"), 0o755))
	must(t, os.WriteFile(filepath.Join(root, "sys/fs/cgroup/cgroup.controllers"), []byte("memory\n"), 0o644))
	lw := worker.New(worker.Config{StateDir: t.TempDir(), HostRoot: root, DockerSock: "/nonexistent"})
	t.Cleanup(lw.Stop)
	w := newWorld(t, withoutHostBoot(), withSetup(func(o *Orchestrator) {
		o.localWorker = lw
		o.mesh = nil // no mesh at all
	}))
	o := w.orch
	ctl := storetest.Controller(t, w.st)
	for _, k := range []string{"4", "6"} {
		must(t, os.WriteFile(vm, []byte("oom_kill "+k+"\n"), 0o644))
		o.ctlFacts.mu.Lock()
		o.ctlFacts.f = nil // the 15 s cache
		o.ctlFacts.mu.Unlock()
		o.memoryAlerts(ctx, time.Now())
	}
	if m := problemMsg(t, o, "alert.oomkill."+ctl.ID); !strings.HasSuffix(m, ": 2 processes were killed for running out of memory.") {
		t.Errorf("%q", m)
	}
}

// Node and app kill lines link to their node and app and go with them.
func TestOOMKillLinesLinkAndGo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := quietWorld(t)
	o := w.orch
	must(t, o.store.Nodes.Create(ctx, store.Node{ID: "w1", Name: "h3", Slug: "h3", Role: node.Worker, Tags: "[]",
		Status: node.StatusOnline, CreatedAt: time.Now()}))
	tl := w.tile(t, "web", false)
	o.openProblem(ctx, "alert.oomkill.w1", SevCritical, "h3: 1 process was killed for running out of memory.")
	o.openProblem(ctx, "alert.oomapp."+tl.ID, SevCritical, "web on h3 was killed for running out of memory.")
	links := map[string]string{}
	ps, err := o.Problems(ctx)
	must(t, err)
	for _, p := range ps {
		links[p.Key] = p.Link
	}
	if links["oomkill.w1"] != "?drawer=node:w1" || links["oomapp."+tl.ID] != "/acme/shop/dev?drawer="+tl.ID+"&tab=status" {
		t.Errorf("%v", links)
	}
	must(t, o.store.Nodes.Delete(ctx, "w1"))
	must(t, o.store.Tiles.Delete(ctx, tl.ID))
	if ps, _ = o.Problems(ctx); len(ps) != 0 {
		t.Errorf("left behind: %+v", ps)
	}
}

// An app kill opens a problem line that a false flag does not clear, that a
// later kill moves, and that goes 24 hours after the last kill.
func TestOOMKillLineStaysFor24Hours(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	tl := w.tile(t, "api", true)
	key := "alert.oomapp." + tl.ID
	now := time.Now()
	for i, s := range []struct {
		at       time.Duration
		oom      bool
		restarts int
		open     bool
	}{
		{0, false, 0, false}, {time.Minute, true, 1, true}, {2 * time.Minute, false, 1, true},
		{10 * time.Hour, true, 2, true}, // a second kill moves the 24 hours
		{25 * time.Hour, false, 2, true},
		{35 * time.Hour, false, 2, false},
	} {
		w.fake.Details = map[string]docker.Detail{"c-api": {ID: "c-api", Running: true, OOMKilled: s.oom, RestartCount: s.restarts}}
		w.orch.containerAlerts(ctx, now.Add(s.at))
		if got := w.orch.hasProblem(ctx, key); got != s.open {
			t.Errorf("step %d: problem open = %v, want %v", i, got, s.open)
		}
	}
	if _, ok, _ := w.orch.store.Settings.Get(ctx, key); ok {
		t.Error("the kill time row is left behind")
	}
}

// A line expires on its own time when the read is incomplete (a failed inspect).
func TestOOMKillLineExpiresUnseen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	tl := w.tile(t, "api", true)
	w.fake.Err = map[string]error{"Inspect": errors.New("daemon busy")} // an incomplete read: the sweep must not run
	key := "alert.oomapp." + tl.ID
	now := time.Now()
	must(t, w.st.Settings.Set(ctx, key, strconv.FormatInt(now.Add(-25*time.Hour).Unix(), 10)))
	w.orch.openProblem(ctx, key, SevCritical, "api was killed for running out of memory.")
	w.orch.containerAlerts(ctx, now)
	if w.orch.hasProblem(ctx, key) {
		t.Error("the line is still open")
	}
}

// A facts body from an older worker has no oom_kills: nil, so nothing changes.
func TestOldFactsHaveNoOOMKills(t *testing.T) {
	t.Parallel()
	var f worker.Facts
	must(t, json.Unmarshal([]byte(`{"mem_bytes":100,"mem_free":50}`), &f))
	if f.OOMKills != nil {
		t.Fatalf("OOMKills = %d", *f.OOMKills)
	}
	n := store.Node{ID: "n1", Name: "n1"}
	o := newWorld(t).orch
	o.oomNodeAlert(context.Background(), n, f.OOMKills, time.Now())
	if _, ok, _ := o.store.Settings.Get(context.Background(), "alert.oomkill.n1"); ok {
		t.Error("a row was written")
	}
}

// A node with a line and no facts any more (offline) still clears it 24 hours on.
func TestMemoryAlertsExpireLineOfNodeWithoutFacts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o := quietWorld(t).orch
	must(t, o.store.Nodes.Create(ctx, store.Node{ID: "w1", Name: "h3", Slug: "h3", Role: node.Worker, Tags: "[]",
		Status: node.StatusOffline, CreatedAt: time.Now()}))
	now := time.Now()
	key := "alert.oomkill.w1"
	must(t, o.store.Settings.Set(ctx, key, fmt.Sprintf("5 %d 2", now.Add(-25*time.Hour).Unix())))
	o.openProblem(ctx, key, SevCritical, "h3: 2 processes were killed for running out of memory.")
	o.memoryAlerts(ctx, now)
	if o.hasProblem(ctx, key) {
		t.Error("the line is still open")
	}
}

// A one node install's mesh copy of the controller's facts is never refreshed:
// old, it is not used and the local worker's reading is.
func TestMemoryAlertsIgnoreStaleMeshFactsOfController(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	vm := filepath.Join(root, "proc", "vmstat")
	must(t, os.MkdirAll(filepath.Dir(vm), 0o755))
	must(t, os.MkdirAll(filepath.Join(root, "sys/fs/cgroup"), 0o755))
	must(t, os.WriteFile(filepath.Join(root, "sys/fs/cgroup/cgroup.controllers"), []byte("memory\n"), 0o644))
	lw := worker.New(worker.Config{StateDir: t.TempDir(), HostRoot: root, DockerSock: "/nonexistent"})
	t.Cleanup(lw.Stop)
	w := newQuietWorld(t, withoutHostBoot(), withSetup(func(o *Orchestrator) { o.localWorker = lw }))
	o := w.orch
	ctl := storetest.Controller(t, w.st)
	o.mesh.mu.Lock()
	o.mesh.facts[ctl.ID], o.mesh.at[ctl.ID] = worker.Facts{OOMKills: u64(4)}, time.Now().Add(-48*time.Hour)
	o.mesh.mu.Unlock()
	for _, k := range []string{"4", "9"} {
		must(t, os.WriteFile(vm, []byte("oom_kill "+k+"\n"), 0o644))
		o.ctlFacts.mu.Lock()
		o.ctlFacts.f = nil
		o.ctlFacts.mu.Unlock()
		o.memoryAlerts(ctx, time.Now())
	}
	if m := problemMsg(t, o, "alert.oomkill."+ctl.ID); !strings.HasSuffix(m, ": 5 processes were killed for running out of memory.") {
		t.Errorf("%q", m)
	}
}
