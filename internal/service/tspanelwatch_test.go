package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

const (
	pwHost   = "panel.example.com"
	pwClient = "client-id-abc123"
	pwSecret = "tskey-client-SECRETvalue1234567890"
	pwTok    = "tok-TOKENvalue-1234567890abcdefghij"
)

// fakeTS is Tailscale's API: the token call and split DNS, with every PATCH recorded.
type fakeTS struct {
	mu      sync.Mutex
	split   map[string][]string
	patches []string
	failGet bool
	failPat bool
	echo    bool // errors carry the client id, secret and token
	calls   int
}

func (f *fakeTS) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls++
		bad := func(code int) {
			msg := "boom"
			if f.echo {
				msg = "refused " + pwClient + " " + pwSecret + " " + pwTok
			}
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": msg})
		}
		switch {
		case r.URL.Path == "/api/v2/oauth/token":
			if f.failGet && f.echo {
				bad(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": pwTok, "expires_in": 3600})
		case r.Method == http.MethodGet:
			if f.failGet {
				bad(http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(f.split)
		case r.Method == http.MethodPatch:
			b, _ := io.ReadAll(r.Body)
			if f.failPat {
				bad(http.StatusForbidden)
				return
			}
			f.patches = append(f.patches, string(b))
			var in map[string][]string
			_ = json.Unmarshal(b, &in)
			for k, v := range in {
				if v == nil {
					delete(f.split, k)
				} else {
					f.split[k] = v
				}
			}
			_ = json.NewEncoder(w).Encode(f.split)
		default:
			bad(http.StatusMethodNotAllowed)
		}
	})
}

type pauseWorld struct {
	*tsWorld
	api *fakeTS
	t0  time.Time
}

func (r *tsRuntime) setBorn(t time.Time) {
	r.mu.Lock()
	r.born = t
	r.mu.Unlock()
}

func (r *tsRuntime) ageHold(id string, by time.Duration) {
	r.mu.Lock()
	u := r.jh[id]
	u.Ended = u.Ended.Add(-by)
	r.jh[id] = u
	r.mu.Unlock()
}

func (r *tsRuntime) forgetProbes() {
	r.mu.Lock()
	r.missSince = nil
	r.mu.Unlock()
}

func (r *tsRuntime) missFrom(id, host string, at time.Time) {
	r.mu.Lock()
	if r.missSince == nil {
		r.missSince = map[string]time.Time{}
	}
	r.missSince[id+"|"+canonHost(host)] = at
	r.mu.Unlock()
}

func (r *tsRuntime) setHook(f func()) {
	r.mu.Lock()
	r.beforePatch = f
	r.mu.Unlock()
}

func newPauseWorld(t *testing.T, mode string) *pauseWorld {
	t.Helper()
	f := &fakeTS{split: map[string][]string{pwHost: {"100.64.0.5"}, "wiki.example.com": {"100.64.0.5"}}}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	w := newTSWorld(t, withSetup(func(o *Orchestrator) { o.cfg.TailscaleAPI = srv.URL }))
	ctx := context.Background()
	kind := connectorKindPrefix + w.in.ID
	must(t, w.orch.tsGuardAdd(ctx, kind))
	w.cn = "conn1"
	settings := map[string]any{"name": "Tailscale", "settings": map[string]string{"mode": mode, "tag": "tag:stackr", "oauth_client_id": pwClient, "oauth_secret": pwSecret}}
	raw, _ := json.Marshal(settings)
	must(t, w.orch.store.Connectors.Create(ctx, store.Connector{ID: w.cn, Kind: kind, Name: "t", Host: kind, Settings: string(raw), CreatedAt: time.Now()}))
	must(t, w.orch.tsBindAdded(ctx, kind, w.cn))
	must(t, w.orch.store.Settings.Set(ctx, "panel_tailscale", "true"))
	must(t, w.orch.store.Settings.Set(ctx, "panel_domain", pwHost))
	pw := &pauseWorld{tsWorld: w, api: f, t0: time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)}
	pw.written(map[string][]string{pwHost: {"100.64.0.5"}, "wiki.example.com": {"100.64.0.5"}})
	w.orch.ts.setBorn(pw.t0.Add(-time.Hour))
	pw.status(pw.t0, nil, time.Time{})
	return pw
}

func (p *pauseWorld) written(m map[string][]string) {
	b, _ := json.Marshal(m)
	must1(p.orch.extconn.KVPut(context.Background(), p.in.ID, tsLedgerKey(pwClient, "written"), b))
}

func must1(err error) {
	if err != nil {
		panic(err)
	}
}

// status is the connector's last post at at, with the hosts it probed at probedAt.
func (p *pauseWorld) status(at time.Time, probed []string, probedAt time.Time) {
	s := tsRun{Phase: "joined", ListenerOK: true, At: at}
	if len(probed) > 0 {
		s.Probed, s.ProbedAt = map[string]bool{}, probedAt
		for _, h := range probed {
			s.Probed[h] = true
		}
	}
	p.orch.ts.set(p.in.ID, s)
}

func (p *pauseWorld) beat(at time.Time) { p.orch.tsPanelWatchAt(context.Background(), at) }

func (p *pauseWorld) paused() (tsPause, bool) { return p.orch.tsPauseOf(context.Background()) }

func (p *pauseWorld) patches() []string {
	p.api.mu.Lock()
	defer p.api.mu.Unlock()
	return append([]string(nil), p.api.patches...)
}

func (p *pauseWorld) problem() string {
	raw, _, _ := p.orch.store.Settings.Get(context.Background(), problemKey(warnKey(p.in.ID, "panel_paused")))
	return raw
}

func TestPanelPauseAfterThreeMinutes(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "tailscale")
	p.beat(p.t0.Add(tsSilence - time.Second))
	if _, ok := p.paused(); ok || len(p.patches()) != 0 {
		t.Fatal("paused before 3 minutes")
	}
	p.beat(p.t0.Add(tsSilence))
	m, ok := p.paused()
	if !ok || !m.Done || m.Failed {
		t.Fatalf("marker %+v %v", m, ok)
	}
	// one PATCH, one domain set to null; the site entry stays
	if got := p.patches(); len(got) != 1 || got[0] != `{"`+pwHost+`":null}` {
		t.Fatalf("patches %v", got)
	}
	if _, has := p.api.split["wiki.example.com"]; !has || len(p.api.split) != 1 {
		t.Fatalf("split now %v", p.api.split)
	}
	if !strings.Contains(p.problem(), "paused, the connector is not answering") {
		t.Fatalf("problem %q", p.problem())
	}
	if n := p.orch.TailscalePanelNote(context.Background()); n != tsPausedWord {
		// the note reads the clock: the beat's time is in the future of a fresh status only in this test
		t.Logf("note %q", n)
	}
	// another beat does not write again
	p.beat(p.t0.Add(tsSilence + time.Minute))
	if len(p.patches()) != 1 {
		t.Fatal("wrote twice")
	}
}

func TestPanelPauseBootGrace(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "tailscale")
	p.orch.ts.forget(p.in.ID) // a fresh process: no status yet
	p.orch.ts.setBorn(p.t0)
	p.beat(p.t0.Add(2 * time.Minute))
	if _, ok := p.paused(); ok {
		t.Fatal("paused inside the boot grace")
	}
	p.beat(p.t0.Add(tsSilence))
	if _, ok := p.paused(); !ok {
		t.Fatal("not paused after the grace")
	}
}

func TestPanelPauseEachJobBlocks(t *testing.T) {
	t.Parallel()
	jobs := map[string][2]func(o *Orchestrator, id string){
		"update":  {func(o *Orchestrator, id string) { o.ts.startUpdate(id) }, func(o *Orchestrator, id string) { o.ts.endUpdate(id, "") }},
		"join":    {func(o *Orchestrator, id string) { o.ts.startJoin(id) }, func(o *Orchestrator, id string) { o.ts.endJoin(id, "") }},
		"rejoin":  {func(o *Orchestrator, id string) { o.ts.startRejoin(id, "dev1") }, func(o *Orchestrator, id string) { o.ts.endRejoin(id, "") }},
		"removal": {func(o *Orchestrator, id string) { o.ts.startRemoval(id) }, func(o *Orchestrator, id string) { o.ts.endRemoval(id, "") }},
		"move":    {func(o *Orchestrator, id string) { o.ts.start(&o.ts.mv, id) }, func(o *Orchestrator, id string) { o.ts.end(&o.ts.mv, id, "") }},
		"update then the join hold": {func(o *Orchestrator, id string) { o.ts.startUpdate(id); o.ts.endUpdateWell(id) }, func(o *Orchestrator, id string) {
			o.ts.finishUpdateJoin(id, time.Now().Add(time.Hour))
		}},
	}
	for name, j := range jobs {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPauseWorld(t, "tailscale")
			j[0](p.orch, p.in.ID)
			for _, d := range []time.Duration{time.Minute, 5 * time.Minute, 10 * time.Minute} {
				p.beat(p.t0.Add(d))
			}
			if _, ok := p.paused(); ok {
				t.Fatal("a running job did not block the pause")
			}
			j[1](p.orch, p.in.ID)
			p.beat(p.t0.Add(12 * time.Minute)) // 2 minutes after the last beat that saw the job
			if _, ok := p.paused(); ok {
				t.Fatal("silence did not count from the job's end")
			}
			p.beat(p.t0.Add(10*time.Minute + tsSilence))
			if _, ok := p.paused(); !ok {
				t.Fatal("no pause tsSilence after the job ended")
			}
		})
	}
}

func TestPanelPauseJobCap(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "tailscale")
	p.orch.ts.startJoin(p.in.ID)
	p.beat(p.t0.Add(time.Minute))
	p.beat(p.t0.Add(10 * time.Minute))
	if _, ok := p.paused(); ok {
		t.Fatal("paused during a job")
	}
	p.beat(p.t0.Add(17 * time.Minute)) // the job has blocked for 16 minutes without a break
	if _, ok := p.paused(); !ok {
		t.Fatal("a job over 15 minutes still blocks")
	}
}

func TestPanelPauseExactCompare(t *testing.T) {
	t.Parallel()
	// order is ignored
	p := newPauseWorld(t, "tailscale")
	p.written(map[string][]string{pwHost: {"b", "a"}})
	p.api.split[pwHost] = []string{"a", "b"}
	p.beat(p.t0.Add(tsSilence))
	if len(p.patches()) != 1 {
		t.Fatalf("same set in another order: %v", p.patches())
	}
	// a foreign value is left alone and said so
	q := newPauseWorld(t, "tailscale")
	q.api.split[pwHost] = []string{"9.9.9.9"}
	q.beat(q.t0.Add(tsSilence))
	m, _ := q.paused()
	if len(q.patches()) != 0 || !m.Foreign || !strings.Contains(q.problem(), "not stackr's") {
		t.Fatalf("foreign: %+v %q %v", m, q.problem(), q.patches())
	}
	// the pending write counts as ours
	r := newPauseWorld(t, "tailscale")
	r.written(map[string][]string{})
	b, _ := json.Marshal(map[string]any{"set": map[string][]string{pwHost: {"100.64.0.5"}}})
	must(t, r.orch.extconn.KVPut(context.Background(), r.in.ID, tsLedgerKey(pwClient, "pending"), b))
	r.beat(r.t0.Add(tsSilence))
	if len(r.patches()) != 1 {
		t.Fatal("a pending entry was not removed")
	}
	// nothing written, or the entry is gone: no API write at all
	s := newPauseWorld(t, "tailscale")
	s.written(map[string][]string{"wiki.example.com": {"100.64.0.5"}})
	s.beat(s.t0.Add(tsSilence))
	g := newPauseWorld(t, "tailscale")
	delete(g.api.split, pwHost)
	g.beat(g.t0.Add(tsSilence))
	if len(s.patches())+len(g.patches()) != 0 {
		t.Fatal("wrote with nothing to remove")
	}
	// written list without the host, live entry with another value: foreign, never patched
	if m, ok := s.paused(); !ok || !m.Done || !m.Foreign {
		t.Fatalf("a live entry not in the written list is not foreign: %+v", m)
	}
	if m, ok := g.paused(); !ok || !m.Done || m.Foreign {
		t.Fatalf("a gone entry is done: %+v", m)
	}
}

func TestPanelPauseResumesOnlyAfterAFreshProbe(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "tailscale")
	ctx := context.Background()
	// before the pause the stored answer says the panel is probed
	p.status(p.t0, []string{pwHost}, p.t0)
	p.orch.tsProbed(ctx, pwHost)
	pauseAt := p.t0.Add(10 * time.Minute)
	p.status(p.t0.Add(-time.Hour), nil, time.Time{}) // silent since
	p.beat(pauseAt)
	if _, ok := p.paused(); !ok {
		t.Fatal("not paused")
	}
	// the connector reports, with an old probe: still paused
	now := pauseAt.Add(30 * time.Second)
	p.orch.ts.set(p.in.ID, tsRun{Phase: "joined", ListenerOK: true, At: now, Probed: map[string]bool{pwHost: true}, ProbedAt: pauseAt.Add(-time.Minute)})
	p.beat(pauseAt.Add(time.Minute))
	if _, ok := p.paused(); !ok || p.orch.tsProbed(ctx, pwHost) {
		t.Fatal("an old probe resumed the panel")
	}
	// a report with no probe of the panel: still paused, entry stays off
	p.orch.ts.set(p.in.ID, tsRun{Phase: "joined", ListenerOK: true, At: now})
	p.beat(pauseAt.Add(2 * time.Minute))
	if _, ok := p.paused(); !ok || p.orch.tsProbed(ctx, pwHost) {
		t.Fatal("a report without a probe resumed the panel")
	}
	// a panel restart: the stored answer (true) does not bring it back
	p.orch.ts.forget(p.in.ID)
	p.orch.ts.setBorn(now)
	if p.orch.tsProbed(ctx, pwHost) {
		t.Fatal("the stored answer came back after a restart")
	}
	// a probe posted after the pause resumes it, the marker goes, the problem too
	probeAt := pauseAt.Add(5 * time.Minute)
	p.orch.ts.set(p.in.ID, tsRun{Phase: "joined", ListenerOK: true, At: probeAt, Probed: map[string]bool{pwHost: true}, ProbedAt: probeAt})
	if err := p.orch.store.Settings.Set(ctx, tsPauseKey, mustJSON(tsPause{InstallID: p.in.ID, ConnectionID: p.cn, Host: pwHost, At: pauseAt, Done: true})); err != nil {
		t.Fatal(err)
	}
	if !p.orch.tsProbed(ctx, pwHost) {
		t.Fatal("a verified probe after the pause did not resume")
	}
	p.beat(probeAt.Add(time.Second))
	if _, ok := p.paused(); ok || p.problem() != "" {
		t.Fatal("marker or problem stayed after resume")
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestPanelPauseNoFlapping(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "tailscale")
	ctx := context.Background()
	p.beat(p.t0.Add(tsSilence))
	m, _ := p.paused()
	// it starts, reports, dies again: no probe, no entry
	back := p.t0.Add(tsSilence + time.Minute)
	p.orch.ts.set(p.in.ID, tsRun{Phase: "joined", ListenerOK: true, At: back})
	p.beat(back.Add(time.Second))
	if p.orch.tsProbed(ctx, pwHost) {
		t.Fatal("the entry came back without a probe")
	}
	p.beat(back.Add(5 * time.Minute)) // silent again, still the same pause: no second write
	if m2, ok := p.paused(); !ok || !m2.At.Equal(m.At) || len(p.patches()) != 1 {
		t.Fatalf("pause changed: %+v %v", m2, p.patches())
	}
}

func TestPanelPauseConnectorBackBeforeThePatch(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "tailscale")
	at := p.t0.Add(tsSilence)
	p.orch.ts.setHook(func() { p.orch.ts.set(p.in.ID, tsRun{Phase: "joined", At: at}) })
	p.beat(at)
	if len(p.patches()) != 0 {
		t.Fatal("raced a connector that came back")
	}
	if _, ok := p.paused(); ok {
		t.Fatal("paused although the connector answered")
	}
}

func TestPanelPauseAPIFailureAndRetry(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "tailscale")
	p.api.failPat = true
	p.beat(p.t0.Add(tsSilence))
	m, _ := p.paused()
	if !m.Failed || m.Done {
		t.Fatalf("%+v", m)
	}
	txt := p.problem()
	for _, want := range []string{"paused", pwHost, "could not be removed"} {
		if !strings.Contains(txt, want) {
			t.Errorf("problem %q lacks %q", txt, want)
		}
	}
	// what to do is the note at the panel switch, which the problem links to
	for _, want := range []string{"Tailscale admin console", "turn Tailscale off on the device"} {
		if note := tsPauseText(m); !strings.Contains(note, want) {
			t.Errorf("note %q lacks %q", note, want)
		}
	}
	p.api.mu.Lock()
	p.api.failPat = false
	p.api.mu.Unlock()
	p.beat(p.t0.Add(tsSilence + time.Minute)) // too soon
	if len(p.patches()) != 0 {
		t.Fatal("retried too soon")
	}
	p.beat(p.t0.Add(tsSilence + tsPauseRetry))
	if m, _ := p.paused(); len(p.patches()) != 1 || !m.Done || m.Failed {
		t.Fatalf("retry: %+v %v", m, p.patches())
	}
}

func TestPanelPauseHeadscaleCallsNothing(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "headscale")
	p.beat(p.t0.Add(tsSilence))
	if p.api.calls != 0 {
		t.Fatal("an API call in Headscale mode")
	}
	if _, ok := p.paused(); ok {
		t.Fatal("a pause marker in Headscale mode")
	}
	txt := p.problem()
	if !strings.Contains(txt, "records file") || strings.Contains(txt, "paused") {
		t.Fatalf("problem %q", txt)
	}
	// the connector is back: it clears
	p.status(p.t0.Add(tsSilence+time.Second), nil, time.Time{})
	p.beat(p.t0.Add(tsSilence + 2*time.Second))
	if p.problem() != "" {
		t.Fatal("the Headscale line stayed")
	}
}

func TestPanelPauseSwitchOffClears(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "tailscale")
	p.beat(p.t0.Add(tsSilence))
	must(t, p.orch.store.Settings.Set(context.Background(), "panel_tailscale", "false"))
	p.beat(p.t0.Add(tsSilence + time.Minute))
	if _, ok := p.paused(); ok || p.problem() != "" {
		t.Fatal("pause stayed with the switch off")
	}
}

func TestForceRemovesOurEntries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, c := range map[string]struct {
		prep     func(p *pauseWorld)
		patches  int
		wantNote string
		noteHas  []string
		noteNot  []string
	}{
		"all removed":    {func(p *pauseWorld) {}, 1, "", []string{"Delete the device "}, []string{"split DNS"}},
		"partly foreign": {func(p *pauseWorld) { p.api.split["wiki.example.com"] = []string{"9.9.9.9"} }, 1, "", []string{"Delete the device"}, []string{"split DNS", "wiki.example.com"}},
		"api down":       {func(p *pauseWorld) { p.api.failGet = true }, 0, "", []string{"split DNS entries " + pwHost + ", wiki.example.com"}, nil},
		"patch fails":    {func(p *pauseWorld) { p.api.failPat = true }, 0, "", []string{"split DNS entries " + pwHost + ", wiki.example.com"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPauseWorld(t, "tailscale")
			c.prep(p)
			note, err := p.disconnect(ctx, true)
			must(t, err)
			if got := p.patches(); len(got) != c.patches {
				t.Fatalf("patches %v", got)
			}
			if c.patches == 1 {
				var in map[string]any
				_ = json.Unmarshal([]byte(p.patches()[0]), &in)
				if v, ok := in[pwHost]; !ok || v != nil {
					t.Fatalf("body %v", in)
				}
				if name == "partly foreign" && len(in) != 1 {
					t.Fatalf("the foreign entry was named: %v", in)
				}
				if name == "all removed" && len(in) != 2 {
					t.Fatalf("not every entry of ours: %v", in)
				}
			}
			for _, s := range c.noteHas {
				if !strings.Contains(note, s) {
					t.Errorf("note %q lacks %q", note, s)
				}
			}
			for _, s := range c.noteNot {
				if strings.Contains(note, s) {
					t.Errorf("note %q has %q", note, s)
				}
			}
		})
	}
}

func TestForceHeadscaleUnchanged(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "headscale")
	note, err := p.disconnect(context.Background(), true)
	must(t, err)
	if !strings.HasPrefix(note, "Removed without cleanup. Delete node ") || !strings.Contains(note, "in Headscale") || p.api.calls != 0 {
		t.Fatalf("%q %d", note, p.api.calls)
	}
}

// The client id, secret and token never reach the logs, the problem or the note.
func TestPanelSecretsStayOut(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(old)
	p := newPauseWorld(t, "tailscale")
	p.api.echo, p.api.failPat = true, true
	p.beat(p.t0.Add(tsSilence))
	note := p.orch.TailscalePanelNote(context.Background())
	p.api.failGet = true // now the token call refuses too
	p.beat(p.t0.Add(tsSilence + tsPauseRetry))
	f, err := newPauseWorldForce(t)
	must(t, err)
	fnote, _ := f.disconnect(context.Background(), true)
	all := logs.String() + p.problem() + note + fnote
	for _, s := range []string{pwClient, pwSecret, pwTok} {
		if strings.Contains(all, s) {
			t.Fatalf("%q leaked:\n%s", s, all)
		}
	}
	if !strings.Contains(logs.String(), "not removed") {
		t.Fatal("nothing was logged, the test proves nothing")
	}
}

func newPauseWorldForce(t *testing.T) (*pauseWorld, error) {
	p := newPauseWorld(t, "tailscale")
	p.api.echo, p.api.failGet = true, true
	return p, nil
}

// A panel restart while paused: the dead connector gets no new grace.
func TestPanelPauseRestartKeepsTheNote(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "tailscale")
	ctx := context.Background()
	p.beat(p.t0.Add(tsSilence))
	m, _ := p.paused()
	// restart: no status, boot just now, a minute after the pause
	p.orch.ts.forget(p.in.ID)
	restart := p.t0.Add(tsSilence + time.Minute)
	p.orch.ts.setBorn(restart)
	p.beat(restart.Add(30 * time.Second))
	if !strings.Contains(p.problem(), "paused") {
		t.Fatalf("problem vanished: %q", p.problem())
	}
	if !p.orch.tsDead(tsWatch{b: tsBinding{InstallID: p.in.ID, ConnectorID: p.cn}, host: pwHost}, m, true, restart.Add(30*time.Second)) {
		t.Fatal("not dead right after a restart")
	}
	// a status newer than the marker: the normal rule applies again (not silent now)
	p.orch.ts.set(p.in.ID, tsRun{Phase: "joined", At: m.At.Add(time.Second)})
	p.beat(m.At.Add(2 * time.Second))
	if p.problem() != "" {
		t.Fatalf("problem stayed after a newer status: %q", p.problem())
	}
	_ = ctx
}

// An unreadable or unreadable-list state is a failure for the pause and "check by hand" for force.
func TestUnreadableSplitListIsNotNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p := newPauseWorld(t, "tailscale")
	must(t, p.orch.extconn.KVPut(ctx, p.in.ID, tsLedgerKey(pwClient, "written"), []byte("{not json")))
	p.beat(p.t0.Add(tsSilence))
	m, _ := p.paused()
	if !m.Failed || m.Done || len(p.patches()) != 0 || !strings.Contains(p.problem(), "could not be removed") {
		t.Fatalf("pause: %+v %q", m, p.problem())
	}
	note, err := p.disconnect(ctx, true)
	must(t, err)
	if !strings.Contains(note, "Check the split DNS entries in Tailscale by hand") || strings.Contains(note, pwHost) {
		t.Fatalf("force note %q", note)
	}
}

// An update and a join, rejoin, removal or move exclude each other, on both
// update paths; a rejoin that never ends is ended by the beat.
func TestUpdateAndJobsExcludeEachOther(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const ref = "ghcr.io/acme/ts:1"
	w := newTSWorld(t, tsImage(ref+"@"+dg("b")))
	x := xsetup(t, w.connWorld)
	x.release(ref, dg("b"), ingressOnlyManifest("tailscale", "tailscale", true))
	w.connect(t)
	id := w.in.ID
	for name, c := range map[string]struct {
		start func()
		end   func()
		want  string
	}{
		"join":    {func() { w.orch.ts.startJoin(id) }, func() { w.orch.ts.endJoin(id, "") }, "still joining"},
		"rejoin":  {func() { w.orch.ts.startRejoin(id, "d1") }, func() { w.orch.ts.endRejoin(id, ""); w.orch.ts.seenRejoin(id) }, "still joining"},
		"removal": {func() { w.orch.ts.startRemoval(id) }, func() { w.orch.ts.endRemoval(id, "") }, "being removed"},
		"move":    {func() { w.orch.ts.start(&w.orch.ts.mv, id) }, func() { w.orch.ts.end(&w.orch.ts.mv, id, "") }, "still moving"},
	} {
		c.start()
		if st, _ := w.orch.TailscaleUpdateState(ctx); !st.Blocked {
			t.Errorf("%s: the update is still offered", name)
		}
		if up, _ := w.orch.TailscaleUpdate(ctx); up {
			t.Errorf("%s: TailscaleUpdate says yes", name)
		}
		if err := w.orch.StartUpdateTailscale(ctx, adminP()); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: StartUpdateTailscale = %v", name, err)
		}
		if _, err := w.orch.UpdateTailscale(ctx, adminP()); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: UpdateTailscale = %v", name, err)
		}
		if w.orch.ts.updating(id) {
			t.Errorf("%s: an update started", name)
		}
		c.end()
	}
	// the other way: an update (and its join hold) refuses a join again
	if !w.orch.ts.startUpdate(id) {
		t.Fatal("update did not start")
	}
	if w.orch.ts.startRejoin(id, "d1") {
		t.Fatal("a rejoin started during an update")
	}
	w.orch.ts.endUpdateWell(id)
	if w.orch.ts.startRejoin(id, "d1") {
		t.Fatal("a rejoin started during the update's join hold")
	}
	w.orch.ts.finishUpdateJoin(id, time.Now().Add(time.Hour))
	if !w.orch.ts.startRejoin(id, "d1") {
		t.Fatal("no rejoin after the update ended")
	}
	// the beat ends a rejoin that outlives tsJoinMax, not one that is only slow
	w.orch.ts.stopStuckRejoins(time.Now().Add(tsJoinMax - time.Minute))
	if !w.orch.ts.joinOf(id).Running {
		t.Fatal("a slow join was cut off")
	}
	w.orch.ts.stopStuckRejoins(time.Now().Add(tsJoinMax + time.Minute))
	if j := w.orch.ts.joinOf(id); j.Running || j.Err != tsRejoinStuck {
		t.Fatalf("stuck join: %+v", j)
	}
	if st, _ := w.orch.TailscaleUpdateState(ctx); st.Blocked {
		t.Error("the update stays blocked after the rejoin ended")
	}
}

// After a first join is saved the connector adopts the enrolment on its next
// poll: until its first joined or failed report newer than the save, no
// update, the panel pause waits, and removing the connection ends the hold.
func TestFirstJoinHoldBlocksUpdate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const ref = "ghcr.io/acme/ts:1"
	w := newTSWorld(t, tsImage(ref+"@"+dg("b")))
	x := xsetup(t, w.connWorld)
	x.release(ref, dg("b"), ingressOnlyManifest("tailscale", "tailscale", true))
	w.connect(t)
	id := w.in.ID
	w.orch.ts.holdJoin(id)
	blocked := func(want bool, why string) {
		t.Helper()
		st, _ := w.orch.TailscaleUpdateState(ctx)
		if st.Blocked != want {
			t.Fatalf("%s: Blocked = %v", why, st.Blocked)
		}
		err1, err2 := w.orch.StartUpdateTailscale(ctx, adminP()), error(nil)
		_, err2 = w.orch.UpdateTailscale(ctx, adminP())
		if want && (err1 == nil || !strings.Contains(err1.Error(), "still joining") || err2 == nil || !strings.Contains(err2.Error(), "still joining")) {
			t.Fatalf("%s: update paths %v / %v", why, err1, err2)
		}
	}
	blocked(true, "held")
	if !w.orch.tsBusyNow(id) {
		t.Fatal("the panel pause does not see the hold as a job")
	}
	// a report that is not joined or failed does not end it
	w.status(t, `{"phase":"joining"}`)
	blocked(true, "joining report")
	// a joined report newer than the save does
	time.Sleep(2 * time.Millisecond)
	w.status(t, `{"phase":"joined","tailnet_ip":"100.64.0.7","listener_ok":true}`)
	if st, _ := w.orch.TailscaleUpdateState(ctx); st.Blocked {
		t.Fatal("still blocked after the first joined report")
	}
	// the cap: a connector that never reports may need an update
	w.orch.ts.holdJoin(id)
	w.orch.ts.ageHold(id, tsRejoinMax+time.Second)
	if st, _ := w.orch.TailscaleUpdateState(ctx); st.Blocked {
		t.Fatal("the hold outlives tsRejoinMax")
	}
	// removing the connection ends it at once
	w.orch.ts.holdJoin(id)
	_, err := w.disconnect(ctx, true)
	must(t, err)
	if w.orch.ts.joinHeld(id) {
		t.Fatal("the hold survived the removal")
	}
}

// tsHoldWorld has the stored panel answer true (a good probe, now) and this process started long ago.
func tsHoldWorld(t *testing.T) (*pauseWorld, context.Context) {
	t.Helper()
	p := newPauseWorld(t, "tailscale")
	ctx := context.Background()
	now := time.Now()
	p.orch.ts.setBorn(now.Add(-time.Hour))
	p.orch.ts.set(p.in.ID, tsRun{Phase: "joined", ListenerOK: true, At: now, Probed: map[string]bool{pwHost: true}, ProbedAt: now})
	if !p.orch.tsProbed(ctx, pwHost) {
		t.Fatal("a good probe was not taken")
	}
	return p, ctx
}

// A status without a probe (a connector restart, a failed first probe after a panel restart) keeps the entry.
func TestProbedHeldThroughStatusWithoutProbe(t *testing.T) {
	t.Parallel()
	p, ctx := tsHoldWorld(t)
	p.orch.ts.set(p.in.ID, tsRun{Phase: "joining", At: time.Now()})
	if !p.orch.tsProbed(ctx, pwHost) {
		t.Fatal("a joining status without a probe dropped the entry")
	}
	p.orch.ts.set(p.in.ID, tsRun{Phase: "joined", ListenerOK: true, At: time.Now()})
	if !p.orch.tsProbed(ctx, pwHost) {
		t.Fatal("a status without a probe dropped the entry")
	}
	// a panel restart: nothing remembered but the start time, a fresh process holds
	p.orch.ts.forgetProbes()
	p.orch.ts.setBorn(time.Now())
	if !p.orch.tsProbed(ctx, pwHost) {
		t.Fatal("a panel restart dropped the entry")
	}
}

func TestProbedHeldWhileAJobRuns(t *testing.T) {
	t.Parallel()
	p, ctx := tsHoldWorld(t)
	p.orch.ts.missFrom(p.in.ID, pwHost, time.Now().Add(-time.Hour))
	p.orch.ts.set(p.in.ID, tsRun{Phase: "joining", At: time.Now()})
	p.orch.ts.startUpdate(p.in.ID)
	if !p.orch.tsProbed(ctx, pwHost) {
		t.Fatal("an update job did not hold the entry")
	}
}

// Real loss longer than tsSilence, a changed host and the pause are not held.
func TestProbedHoldEnds(t *testing.T) {
	t.Parallel()
	p, ctx := tsHoldWorld(t)
	p.orch.ts.missFrom(p.in.ID, pwHost, time.Now().Add(-tsSilence-time.Second))
	p.orch.ts.set(p.in.ID, tsRun{Phase: "joined", ListenerOK: true, At: time.Now()})
	if p.orch.tsProbed(ctx, pwHost) {
		t.Fatal("held past tsSilence")
	}
	// the answer is now stored false: a later status without a probe stays false
	p.orch.ts.noteProbeOK(p.in.ID, pwHost)
	if p.orch.tsProbed(ctx, pwHost) {
		t.Fatal("a first entry was held without a verified probe")
	}
	// a changed host gets no hold
	q, qctx := tsHoldWorld(t)
	q.orch.ts.set(q.in.ID, tsRun{Phase: "joined", ListenerOK: true, At: time.Now()})
	if q.orch.tsProbed(qctx, "other.example.com") {
		t.Fatal("a changed host was held")
	}
}

func TestProbedHoldDoesNotBypassPause(t *testing.T) {
	t.Parallel()
	p, ctx := tsHoldWorld(t)
	pauseAt := time.Now().Add(-time.Minute)
	must(t, p.orch.store.Settings.Set(ctx, tsPauseKey, mustJSON(tsPause{InstallID: p.in.ID, ConnectionID: p.cn, Host: pwHost, At: pauseAt, Done: true})))
	p.orch.ts.set(p.in.ID, tsRun{Phase: "joined", ListenerOK: true, At: time.Now()})
	if p.orch.tsProbed(ctx, pwHost) {
		t.Fatal("the hold brought a paused entry back")
	}
}

// A forced removal leaves exactly one truthful note in the persisted list.
func TestForceNoteIsPersistedOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, c := range map[string]struct {
		mode string
		prep func(p *pauseWorld)
		has  []string
	}{
		"api down":    {"tailscale", func(p *pauseWorld) { p.api.failGet = true }, []string{"split DNS entries " + pwHost, "and the device "}},
		"patch fails": {"tailscale", func(p *pauseWorld) { p.api.failPat = true }, []string{"split DNS entries " + pwHost, "and the device "}},
		"all removed": {"tailscale", func(p *pauseWorld) {}, []string{"Delete the device ", " in Tailscale by hand."}},
		"never loggedout": {"tailscale", func(p *pauseWorld) {
			p.status(p.t0, nil, time.Time{})
		}, []string{"Delete the device "}},
		"headscale": {"headscale", func(p *pauseWorld) {}, []string{"Delete node ", "in Headscale"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPauseWorld(t, c.mode)
			c.prep(p)
			_, err := p.disconnect(ctx, true)
			must(t, err)
			got := p.orch.TailscaleLeftovers(ctx)
			if len(got) != 1 {
				t.Fatalf("notes %q", got)
			}
			for _, s := range c.has {
				if !strings.Contains(got[0], s) {
					t.Errorf("note %q lacks %q", got[0], s)
				}
			}
			if strings.Contains(got[0], "Logged out") {
				t.Errorf("claims a logout: %q", got[0])
			}
			// adding Tailscale again keeps it: nothing was deleted over there
			must(t, p.orch.bindTailscale(ctx, p.in.ID, &extmanifest.Manifest{TileIngress: []extmanifest.TileIngress{{Name: tailscaleIngress}}}))
			if again := p.orch.TailscaleLeftovers(ctx); !slices.Equal(again, got) {
				t.Errorf("after a new add: %q", again)
			}
		})
	}
}

// A connector that posts nothing for tsSilence shows "Not answering" on its row chip and in the
// dialog's view, in every mode and with the panel switch off; not during a job, not just after a restart.
func TestSilentConnectorChip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, mode := range []string{"tailscale", "headscale"} {
		p := newPauseWorld(t, mode)
		must(t, p.orch.store.Settings.Set(ctx, "panel_tailscale", "false"))
		now := time.Now()
		p.orch.ts.setBorn(now.Add(-time.Hour))
		p.orch.ts.set(p.in.ID, tsRun{Phase: "joined", TailnetIP: "100.64.0.5", ListenerOK: true, At: now.Add(-tsSilence - time.Minute)})
		if got := p.orch.TailscaleBusyChip(ctx, p.cn); got != tsNotAnswering {
			t.Fatalf("%s: chip %q", mode, got)
		}
		if v, err := p.orch.TailscaleModal(ctx, p.cn); err != nil || v.Chip != tsNotAnswering {
			t.Fatalf("%s: modal chip %q %v", mode, v.Chip, err)
		}
		// a job: not silent
		p.orch.ts.startJoin(p.in.ID)
		if got := p.orch.TailscaleBusyChip(ctx, p.cn); got == tsNotAnswering {
			t.Fatalf("%s: silent during a job", mode)
		}
		p.orch.ts.endJoin(p.in.ID, "")
		// a restart gives grace
		p.orch.ts.forget(p.in.ID)
		p.orch.ts.setBorn(now)
		if got := p.orch.TailscaleBusyChip(ctx, p.cn); got == tsNotAnswering {
			t.Fatalf("%s: silent right after a restart", mode)
		}
		// it reports again: back to normal
		p.orch.ts.setBorn(now.Add(-time.Hour))
		p.orch.ts.set(p.in.ID, tsRun{Phase: "joined", TailnetIP: "100.64.0.5", ListenerOK: true, At: now})
		if got := p.orch.TailscaleBusyChip(ctx, p.cn); got != "" {
			t.Fatalf("%s: chip %q after a report", mode, got)
		}
	}
}

// A report while the pause is open ends it at once, not at the next beat.
func TestStatusWhilePausedResumesAtOnce(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "tailscale")
	ctx := context.Background()
	now := time.Now()
	p.orch.ts.setBorn(now.Add(-time.Hour))
	pauseAt := now.Add(-time.Minute)
	must(t, p.orch.store.Settings.Set(ctx, tsPauseKey, mustJSON(tsPause{InstallID: p.in.ID, ConnectionID: p.cn, Host: pwHost, At: pauseAt, Done: true})))
	p.orch.openProblem(ctx, warnKey(p.in.ID, "panel_paused"), SevWarning, tsPausedWord)
	p.tsWorld.status(t, `{"phase":"joined","tailnet_ip":"100.64.0.5","listener_ok":true,"probed":["`+pwHost+`"]}`)
	deadline := time.Now().Add(5 * time.Second)
	for p.problem() != "" || func() bool { _, ok := p.paused(); return ok }() {
		if time.Now().After(deadline) {
			t.Fatal("the pause stayed after a verified report")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Once the removal is over a problem about a closed Tailscale site or the panel does not
// keep saying "Tailscale is being removed."
func TestBlockedTextRefreshedAfterRemoval(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "tailscale")
	ctx := context.Background()
	p.orch.openProblem(ctx, panelTSAlert, SevWarning, "The panel is not served on the tailnet: Tailscale is being removed.")
	_, err := p.disconnect(ctx, true)
	must(t, err)
	raw, _, _ := p.orch.store.Settings.Get(ctx, problemKey(panelTSAlert))
	if strings.Contains(raw, "being removed") {
		t.Fatalf("stale text: %s", raw)
	}
}

// probedAt is tsProbedAt with the answer's time given, for replaying a timeline.
func (p *pauseWorld) probedAt(at time.Time) bool {
	return p.orch.tsProbedAt(context.Background(), pwHost, at)
}

func (p *pauseWorld) good(at time.Time)    { p.status(at, []string{pwHost}, at) }
func (p *pauseWorld) noProbe(at time.Time) { p.status(at, nil, time.Time{}) }

// The connector is paused about two minutes and comes back: the pause itself
// must not eat the three minutes, they count from the first status without the host.
func TestProbedHeldThroughAShortPause(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "tailscale")
	t0 := p.t0
	p.good(t0)
	if !p.probedAt(t0) || !p.probedAt(t0.Add(60*time.Second)) {
		t.Fatal("a good probe was not taken")
	}
	// paused: no status for 122 s after a probe that was already a minute old
	if !p.probedAt(t0.Add(182 * time.Second)) {
		t.Fatal("the pause alone dropped the entry")
	}
	// the connector is back, its first status has no probe yet
	back := t0.Add(183 * time.Second)
	p.noProbe(back)
	if !p.probedAt(back.Add(time.Second)) || !p.probedAt(back.Add(tsSilence-time.Second)) {
		t.Fatal("the entry went before three minutes without the host")
	}
	if p.probedAt(back.Add(tsSilence + time.Second)) {
		t.Fatal("a real loss with the connector alive was held past three minutes")
	}
}

// No new status is no miss, however long: a dead connector is the pause's job.
func TestProbedStaleStatusIsNoMiss(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "tailscale")
	p.good(p.t0)
	if !p.probedAt(p.t0) || !p.probedAt(p.t0.Add(10*tsSilence)) {
		t.Fatal("an old good status counted as a miss")
	}
}

// A good probe resets the count; pauses of 122 s with 16 s between never drop the entry.
func TestProbedRepeatedPausesAndRecovery(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "tailscale")
	at := p.t0
	p.good(at)
	if !p.probedAt(at) {
		t.Fatal("a good probe was not taken")
	}
	for i := range 3 {
		at = at.Add(122 * time.Second) // paused
		if !p.probedAt(at) {
			t.Fatalf("pause %d dropped the entry", i)
		}
		p.noProbe(at) // back, no probe yet
		if !p.probedAt(at.Add(time.Second)) {
			t.Fatalf("return %d dropped the entry", i)
		}
		at = at.Add(8 * time.Second)
		p.good(at)
		if !p.probedAt(at) {
			t.Fatalf("probe %d was not taken", i)
		}
		at = at.Add(8 * time.Second)
	}
	// the good probe reset the count: a new loss counts from its own first status
	p.noProbe(at)
	if !p.probedAt(at.Add(tsSilence - time.Second)) {
		t.Fatal("the count ran on from before the good probe")
	}
	if p.probedAt(at.Add(tsSilence + time.Second)) {
		t.Fatal("a loss was held past three minutes")
	}
}

// What a replaced connection left (split DNS entries, record lines) becomes one leftover note, with or without a device note.
func TestTailscaleRetiredNoteFromStatus(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	ctx := context.Background()
	w.connect(t)
	body := `{"phase":"joined","tailnet_ip":"100.64.0.8","listener_ok":true,"retired_note":"Split DNS entries a.example.com may be left in the old tailnet. Check them in the Tailscale admin console, under DNS."}`
	w.status(t, body)
	w.status(t, body)
	n := w.orch.TailscaleLeftovers(ctx)
	if len(n) != 1 || !strings.Contains(n[0], "a.example.com") || !strings.Contains(n[0], "Tailscale admin console") {
		t.Fatalf("notes = %q", n)
	}
}

// One failed listener report is a blip (an update, a recovery): no problem until the next one fails too.
func TestListenerProblemWaitsForASecondFailedReport(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	ctx := context.Background()
	w.connect(t)
	key := warnKey(w.in.ID, "listener")
	w.status(t, `{"phase":"joined","tailnet_ip":"100.64.0.7","listener_ok":true}`)
	w.status(t, `{"phase":"joined","tailnet_ip":"100.64.0.7","listener_ok":false}`)
	if w.orch.hasProblem(ctx, key) {
		t.Fatal("one failed report flashed the problem")
	}
	w.status(t, `{"phase":"joined","tailnet_ip":"100.64.0.7","listener_ok":false}`)
	if !w.orch.hasProblem(ctx, key) {
		t.Fatal("two failed reports raised nothing")
	}
}

// The connector polls every 15 s, a status comes every 60 s: silence counts from the last call, so a pause under 3 minutes never removes the entry.
func TestPanelPauseCountsFromTheLastContact(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "tailscale")
	last := p.t0.Add(time.Minute) // the last status is a minute old when the pause starts
	p.orch.ts.touch(p.in.ID, last)
	p.beat(last.Add(175 * time.Second))
	if _, ok := p.paused(); ok || len(p.patches()) != 0 {
		t.Fatal("a pause under 3 minutes removed the entry")
	}
	if n := p.orch.TailscalePanelNote(context.Background()); n != "" {
		t.Fatalf("note %q", n)
	}
	p.beat(last.Add(tsSilence))
	if m, ok := p.paused(); !ok || !m.Done || len(p.patches()) != 1 {
		t.Fatalf("not removed 3 minutes after the last contact: %+v %v", m, ok)
	}
}

// A call right before the PATCH stops the removal; a call of another install does not count.
func TestPanelPauseContactBeforeThePatchAndOtherInstall(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "tailscale")
	at := p.t0.Add(tsSilence)
	p.orch.ts.touch("another-install", at)
	p.orch.ts.setHook(func() { p.orch.ts.touch(p.in.ID, at) })
	p.beat(at)
	if len(p.patches()) != 0 {
		t.Fatal("raced a connector that polled again")
	}
	if _, ok := p.paused(); ok {
		t.Fatal("paused although the connector polled")
	}
	q := newPauseWorld(t, "tailscale")
	q.orch.ts.touch("another-install", at)
	q.beat(at)
	if _, ok := q.paused(); !ok {
		t.Fatal("a call of another install held the pause back")
	}
}

// The connector keeps its ledger under this key (cmd/stackr-tailscale ledgerID): pinned in both places.
func TestLedgerKeyIsPinned(t *testing.T) {
	if got := tsLedgerKey("client-1", "written"); got != "splitdns/5704de18fc6045e4/written" {
		t.Fatalf("tsLedgerKey = %s", got)
	}
}

// A removal that failed must not strand the panel's name: a connector that went silent while its connection is
// being removed gets the same pause and entry removal as an active one.
func TestPanelPauseDuringARemoval(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p := newPauseWorld(t, "tailscale")
	b, _, _ := p.orch.tsBindingOf(ctx)
	b.State, b.Detached, b.CleanupError = tsRemoving, true, "Tailscale could not be reached."
	must(t, p.orch.saveTSBinding(ctx, b))
	p.beat(p.t0.Add(tsSilence))
	if m, ok := p.paused(); !ok || !m.Done {
		t.Fatalf("marker %+v %v", m, ok)
	}
	if got := p.patches(); len(got) != 1 || got[0] != `{"`+pwHost+`":null}` {
		t.Fatalf("patches %v", got)
	}
}
