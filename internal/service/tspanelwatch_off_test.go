package service

import (
	"context"
	"strings"
	"testing"
	"time"
)

// offStatus is a report of a device that is not on the tailnet (logged out, deleted, or waiting for approval).
func (p *pauseWorld) offStatus(at time.Time, phase string) {
	p.orch.ts.set(p.in.ID, tsRun{Phase: phase, At: at, Error: "needs login"})
}

// A connector that keeps reporting "failed" has no device on the tailnet: the panel's entry goes like on a silence, and the
// words say what is true. A normal first join (reports of "joining" for a short while) does not pause anything.
func TestPanelPauseDeviceOffTheTailnet(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"failed", "joining"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			p := newPauseWorld(t, "tailscale")
			// reports every minute from t0
			for i := 0; i <= 3; i++ {
				at := p.t0.Add(time.Duration(i) * time.Minute)
				p.offStatus(at, phase)
				p.beat(at)
			}
			if _, ok := p.paused(); ok || len(p.patches()) != 0 {
				t.Fatal("paused inside the first join")
			}
			at := p.t0.Add(tsSilence)
			p.offStatus(at, phase)
			p.beat(at)
			m, ok := p.paused()
			if !ok || !m.Done || len(p.patches()) != 1 {
				t.Fatalf("not paused: %+v %v %v", m, ok, p.patches())
			}
			if !strings.Contains(p.problem(), "the Tailscale device is not on the tailnet") || strings.Contains(p.problem(), "not answering") {
				t.Fatalf("problem %q", p.problem())
			}
			// a newer report that is still not joined does not end it, and the beat does not write again
			p.offStatus(at.Add(time.Minute), phase)
			p.beat(at.Add(time.Minute))
			if _, ok := p.paused(); !ok || len(p.patches()) != 1 || p.problem() == "" {
				t.Fatalf("a report that is still not joined ended the pause: %v %q", ok, p.problem())
			}
			// joined again with a probe after the pause: it resumes by the probe only
			back := at.Add(2 * time.Minute)
			p.orch.ts.set(p.in.ID, tsRun{Phase: "joined", ListenerOK: true, At: back})
			p.beat(back)
			if _, ok := p.paused(); !ok {
				t.Fatal("joined without a probe resumed the panel")
			}
			p.orch.ts.set(p.in.ID, tsRun{Phase: "joined", ListenerOK: true, At: back.Add(time.Minute), Probed: map[string]bool{pwHost: true}, ProbedAt: back.Add(time.Minute)})
			p.beat(back.Add(time.Minute))
			if _, ok := p.paused(); ok || p.problem() != "" {
				t.Fatal("a verified probe did not resume")
			}
		})
	}
}

// A joined report in between is a break: the count starts again.
func TestPanelPauseOffCountBreaksOnJoined(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "tailscale")
	p.offStatus(p.t0, "failed")
	p.beat(p.t0)
	p.status(p.t0.Add(2*time.Minute), nil, time.Time{})
	p.offStatus(p.t0.Add(3*time.Minute), "failed")
	p.beat(p.t0.Add(tsSilence + time.Minute))
	if _, ok := p.paused(); ok {
		t.Fatal("the count went on across a joined report")
	}
	p.offStatus(p.t0.Add(tsSilence+3*time.Minute), "failed")
	p.beat(p.t0.Add(3*time.Minute + tsSilence))
	if _, ok := p.paused(); !ok {
		t.Fatal("no pause after tsSilence of not joined")
	}
}

// A job (a join with new credentials) blocks it, and the count starts at the job's end.
func TestPanelPauseOffWaitsForAJob(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "tailscale")
	p.offStatus(p.t0, "failed")
	p.orch.ts.startRejoin(p.in.ID, "dev1")
	for _, d := range []time.Duration{time.Minute, 5 * time.Minute, 10 * time.Minute} {
		p.offStatus(p.t0.Add(d), "joining")
		p.beat(p.t0.Add(d))
	}
	if _, ok := p.paused(); ok {
		t.Fatal("paused during a join")
	}
	p.orch.ts.endRejoin(p.in.ID, "")
	p.offStatus(p.t0.Add(11*time.Minute), "failed")
	p.beat(p.t0.Add(12 * time.Minute))
	if _, ok := p.paused(); ok {
		t.Fatal("the count did not start at the job's end")
	}
}

// The connector reported joined while we looked at the entry: nothing is deleted.
func TestPanelPauseOffBackBeforeThePatch(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "tailscale")
	p.offStatus(p.t0, "failed")
	p.beat(p.t0)
	at := p.t0.Add(tsSilence)
	p.offStatus(at, "failed")
	p.orch.ts.setHook(func() { p.orch.ts.set(p.in.ID, tsRun{Phase: "joined", At: at}) })
	p.beat(at)
	if len(p.patches()) != 0 {
		t.Fatal("raced a device that came back")
	}
	if _, ok := p.paused(); ok {
		t.Fatal("paused although the device was back")
	}
}

// Headscale: the line says why, and no API call is made.
func TestPanelPauseOffHeadscale(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "headscale")
	p.offStatus(p.t0, "failed")
	p.beat(p.t0)
	at := p.t0.Add(tsSilence)
	p.offStatus(at, "failed")
	p.beat(at)
	if txt := p.problem(); !strings.Contains(txt, "not on the tailnet") || !strings.Contains(txt, "records file") || p.api.calls != 0 {
		t.Fatalf("problem %q calls %d", txt, p.api.calls)
	}
}

// A removal whose cleanup keeps failing on a connector with no node reports "failed": the panel's name is paused like for any device off the tailnet.
func TestPanelPauseRemovalWithAFailedCleanupAndNoNode(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "tailscale")
	ctx := context.Background()
	b, _, _ := p.orch.tsBindingOf(ctx)
	b.State = tsRemoving
	must(t, p.orch.saveTSBinding(ctx, b))
	for _, d := range []time.Duration{0, time.Minute, 2 * time.Minute, tsSilence} {
		p.orch.ts.set(p.in.ID, tsRun{Phase: "failed", Cleanup: tsCleanupFailed, Error: "boom", At: p.t0.Add(d)})
		p.beat(p.t0.Add(d))
	}
	if m, ok := p.paused(); !ok || !m.Done || len(p.patches()) != 1 {
		t.Fatalf("not paused: %+v %v %v", m, ok, p.patches())
	}
}
