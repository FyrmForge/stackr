package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

const pwHost = "panel.example.com"

type pauseWorld struct {
	*tsWorld
	t0 time.Time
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

func newPauseWorld(t *testing.T, mode string) *pauseWorld {
	t.Helper()
	w := newTSWorld(t)
	ctx := context.Background()
	kind := connectorKindPrefix + w.in.ID
	must(t, w.orch.tsGuardAdd(ctx, kind))
	w.cn = "conn1"
	settings := map[string]any{"name": "Tailscale", "settings": map[string]string{"mode": mode, "tag": "tag:stackr"}}
	raw, _ := json.Marshal(settings)
	must(t, w.orch.store.Connectors.Create(ctx, store.Connector{ID: w.cn, Kind: kind, Name: "t", Host: kind, Settings: string(raw), CreatedAt: time.Now()}))
	must(t, w.orch.tsBindAdded(ctx, kind, w.cn))
	must(t, w.orch.store.Settings.Set(ctx, "panel_tailscale", "true"))
	must(t, w.orch.store.Settings.Set(ctx, "panel_domain", pwHost))
	pw := &pauseWorld{tsWorld: w, t0: time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)}
	w.orch.ts.setBorn(pw.t0.Add(-time.Hour))
	pw.status(pw.t0, nil, time.Time{})
	return pw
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

// An update and a join, rejoin or move exclude each other, on both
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
		"join":   {func() { w.orch.ts.startJoin(id) }, func() { w.orch.ts.endJoin(id, "") }, "still joining"},
		"rejoin": {func() { w.orch.ts.startRejoin(id, "d1") }, func() { w.orch.ts.endRejoin(id, ""); w.orch.ts.seenRejoin(id) }, "still joining"},
		"move":   {func() { w.orch.ts.start(&w.orch.ts.mv, id) }, func() { w.orch.ts.end(&w.orch.ts.mv, id, "") }, "still moving"},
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

// A saved join blocks updates until the connector reports its result or the hold expires.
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
