package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// tsUpgrade is an installed contract 1 Tailscale and the reviewed request that
// moves it to the lifecycle image (digest b).
// mangle, when given, is old and new text pairs for the target manifest.
func tsUpgrade(t *testing.T, connected bool, mangle ...string) (*tsWorld, ConnectorUpdateIn) {
	t.Helper()
	w := newConnWorld(t)
	x := xsetup(t, w)
	ctx := t.Context()
	target := tailscaleLifecycleManifest(t, w)
	legacy, _, _ := strings.Cut(target.Raw, "\nlifecycle:")
	legacy = strings.Replace(legacy, "contract: 2", "contract: 1", 1)
	legacy = strings.Replace(legacy, "\nrun:", "\nnetwork:\n  - stackr_proxy: true\n    reason: Private ingress.\nrun:", 1)
	const from, to = "ghcr.io/fyrmforge/stackr-tailscale:old", "ghcr.io/fyrmforge/stackr-tailscale:new"
	x.release(from, dg("a"), []byte(legacy))
	target, err := extmanifest.ParseWithLifecycle([]byte(strings.NewReplacer(mangle...).Replace(target.Raw)), w.orch.builtinKind)
	must(t, err)
	x.release(to, dg("b"), []byte(target.Raw))
	old, err := extmanifest.Parse([]byte(legacy), w.orch.builtinKind)
	must(t, err)
	approvals := func(m *extmanifest.Manifest) (out []string) {
		for _, p := range permissionsOf(m) {
			out = append(out, p.Name)
		}
		return out
	}
	v, err := w.orch.InstallConnector(ctx, adminP(), ConnectorInstallIn{Image: from, Digest: dg("a"), Approved: approvals(old)})
	must(t, err)
	in, err := w.orch.extconn.Get(ctx, v.ID)
	must(t, err)
	ts := &tsWorld{connWorld: w, in: in}
	if connected {
		ts.cn = "tailnet-account"
		kind := connectorKindPrefix + in.ID
		must(t, w.st.Connectors.Create(ctx, store.Connector{
			ID: ts.cn, Kind: kind, Name: "Tailscale", Host: kind,
			Settings: `{"name":"Tailscale","settings":{"mode":"tailscale","oauth_client_id":"id","oauth_secret":"s"}}`,
		}))
		must(t, w.orch.tsBindAdded(ctx, kind, ts.cn))
		_, err = w.orch.tsStateKey(ctx, in.ID)
		must(t, err)
	} else {
		must(t, w.orch.tsGuardAdd(ctx, connectorKindPrefix+in.ID))
		must(t, w.orch.saveTSBinding(ctx, tsBinding{InstallID: in.ID, State: tsActive}))
	}
	plan, err := w.orch.PlanConnectorUpdate(ctx, adminP(), nil, in.ID, ConnectorPlanIn{Image: to, SupportsLifecycle: true})
	must(t, err)
	return ts, ConnectorUpdateIn{
		Image: to + "@" + dg("b"), Digest: dg("b"), SettingsRevision: plan.SettingsRevision,
		SupportsLifecycle: true, Approved: approvals(target),
	}
}

func tsState(t *testing.T, w *tsWorld) TailscaleUpdateState {
	t.Helper()
	st, err := w.orch.TailscaleUpdateState(t.Context())
	must(t, err)
	return st
}

// The persisted upgrade run says Updating, so a panel restart keeps it, and the
// rejoin hold starts only when a connected install's run ended well.
func TestTailscaleUpdateFollowsTheRun(t *testing.T) {
	t.Parallel()
	for name, connected := range map[string]bool{"connected": true, "unconnected": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w, req := tsUpgrade(t, connected)
			ctx := t.Context()
			w.orch.upgrading.Store(true)
			view, err := w.orch.UpdateConnectorInstall(ctx, adminP(), nil, w.in.ID, req)
			must(t, err)
			w.orch.ts.forget(w.in.ID) // a panel restart: nothing held in memory
			if st := tsState(t, w); !st.Updating || !st.Blocked || st.Available || st.Err != "" {
				t.Fatalf("queued run after a restart: %+v", st)
			}
			if connected {
				if got := w.orch.TailscaleBusyChip(ctx, w.cn); got != "Updating" {
					t.Fatalf("chip = %q", got)
				}
				if got := w.orch.TailscaleRowSub(ctx, w.cn); got != tsRejoining {
					t.Fatalf("device line = %q", got)
				}
			}
			if _, err := w.orch.UpdateConnectorInstall(ctx, adminP(), nil, w.in.ID, req); !isConflict(err) {
				t.Fatalf("second update: %v", err)
			}
			if st := tsState(t, w); st.Err != "" {
				t.Fatalf("the refused second update left %q", st.Err)
			}
			w.orch.upgrading.Store(false)
			w.orch.jobs.Wake()
			waitConnectorLifecycle(t, w.connWorld, view.Lifecycle.RunID, connectorlifecycle.Done)
			if st := tsState(t, w); st.Updating != connected || st.Err != "" {
				t.Fatalf("after the run: %+v, want updating %v", st, connected)
			}
			if connected {
				time.Sleep(2 * time.Millisecond)
				w.status(t, `{"phase":"joined","tailnet_ip":"100.64.0.7","listener_ok":true,"device_name":"stackr"}`)
				if st := tsState(t, w); st.Updating {
					t.Fatalf("after the new device reported: %+v", st)
				}
			}
		})
	}
}

// A run that ends before UpdateConnectorInstall returns keeps what it left.
func TestTailscaleUpdateRunEndsFirst(t *testing.T) {
	t.Parallel()
	for name, connected := range map[string]bool{"connected": true, "unconnected": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w, req := tsUpgrade(t, connected)
			view, err := w.orch.UpdateConnectorInstall(t.Context(), adminP(), nil, w.in.ID, req)
			must(t, err)
			if view.Lifecycle != nil {
				waitConnectorLifecycle(t, w.connWorld, view.Lifecycle.RunID, connectorlifecycle.Done)
			}
			if st := tsState(t, w); st.Updating != connected {
				t.Fatalf("after the run: %+v, want updating %v", st, connected)
			}
		})
	}
}

// A rolled back upgrade is not Updating, says the run's words and holds nothing.
func TestTailscaleUpdateRolledBack(t *testing.T) {
	t.Parallel()
	// a target with no outbound access fails for certain, so the run rolls back
	w, req := tsUpgrade(t, true, "permissions: [storage, public_internet, private_listener]", "permissions: [storage, private_listener]")
	w.x.mu.Lock()
	w.x.sick = func(image string) bool { return strings.HasSuffix(image, "@"+dg("b")) }
	w.x.mu.Unlock()
	view, err := w.orch.UpdateConnectorInstall(t.Context(), adminP(), nil, w.in.ID, req)
	must(t, err)
	run := waitConnectorLifecycle(t, w.connWorld, view.Lifecycle.RunID, connectorlifecycle.Abandoned)
	if st := tsState(t, w); st.Updating || st.Blocked || st.Err != run.Error || run.Error == "" {
		t.Fatalf("after rollback (run %q): %+v", run.Error, st)
	}
}

// A run that needs attention is not Updating, says the run's words and offers no
// update; a run resumed to its end starts the hold.
func TestTailscaleUpdateNeedsAttention(t *testing.T) {
	t.Parallel()
	w, req := tsUpgrade(t, true)
	ctx := context.Background()
	w.x.mu.Lock()
	w.x.sick = func(image string) bool { return strings.HasSuffix(image, "@"+dg("b")) }
	w.x.mu.Unlock()
	view, err := w.orch.UpdateConnectorInstall(ctx, adminP(), nil, w.in.ID, req)
	must(t, err)
	run := waitConnectorLifecycle(t, w.connWorld, view.Lifecycle.RunID, connectorlifecycle.Attention)
	w.wait(t, Job{ID: run.Attempts[len(run.Attempts)-1].JobID})
	st := tsState(t, w)
	if st.Updating || !st.Blocked || st.Available || st.Err != run.Error || run.Error == "" {
		t.Fatalf("attention (run %q): %+v", run.Error, st)
	}
	if _, err := w.orch.UpdateConnectorInstall(ctx, adminP(), nil, w.in.ID, req); !isConflict(err) {
		t.Fatalf("second update: %v", err)
	}
	if got := tsState(t, w).Err; got != run.Error {
		t.Fatalf("the refused update changed the words to %q", got)
	}
	w.x.mu.Lock()
	w.x.sick = nil
	w.x.mu.Unlock()
	w.orch.upgrading.Store(true)
	cur, err := w.orch.connectorLifecycle.Get(ctx, run.ID)
	must(t, err)
	_, err = w.orch.ResumeConnectorLifecycle(ctx, adminP(), nil, w.in.ID, ConnectorRecoveryIn{
		RunID: run.ID, JobID: cur.Attempts[len(cur.Attempts)-1].JobID, Generation: cur.Generation, Evidence: "checked the node",
	})
	must(t, err)
	if st := tsState(t, w); !st.Updating || st.Err != "" {
		t.Fatalf("resume queued: %+v", st)
	}
	w.orch.upgrading.Store(false)
	w.orch.jobs.Wake()
	waitConnectorLifecycle(t, w.connWorld, run.ID, connectorlifecycle.Done)
	if st := tsState(t, w); !st.Updating || st.Err != "" {
		t.Fatalf("resumed run ended, new device not yet heard: %+v", st)
	}
}

// A second caller cannot take the mark over from an ended update's hold.
func TestTailscaleStartUpdateRefusesTheHold(t *testing.T) {
	var r tsRuntime
	if !r.startUpdate("a") {
		t.Fatal("first start refused")
	}
	r.endUpdateWell("a")
	held := r.updateOf("a")
	if r.startUpdate("a") || r.updateOf("a") != held {
		t.Fatalf("the hold was overwritten: %+v", r.updateOf("a"))
	}
}

// A run finished by a panel that holds no mark (it restarted) starts the hold.
func TestTailscaleUpdateResumedRunHolds(t *testing.T) {
	t.Parallel()
	w, req := tsUpgrade(t, true)
	run, err := w.orch.startConnectorUpgradeLifecycle(t.Context(), adminP(), nil, w.in.ID, req)
	must(t, err)
	waitConnectorLifecycle(t, w.connWorld, run.ID, connectorlifecycle.Done)
	if st := tsState(t, w); !st.Updating || st.Err != "" {
		t.Fatalf("after the run: %+v", st)
	}
}

// Removing during an upgrade run is refused and leaves the update as it was.
func TestTailscaleUpdateRemovalDuringRun(t *testing.T) {
	t.Parallel()
	w, req := tsUpgrade(t, true)
	ctx := t.Context()
	w.orch.upgrading.Store(true)
	_, err := w.orch.UpdateConnectorInstall(ctx, adminP(), nil, w.in.ID, req)
	must(t, err)
	if _, err := removeLifecycleForTest(ctx, w.connWorld, w.in.ID); !isConflict(err) {
		t.Fatalf("removal during the run: %v", err)
	}
	if st := tsState(t, w); !st.Updating || st.Err != "" {
		t.Fatalf("after the refused removal: %+v", st)
	}
}

// A run whose job was cancelled needs attention; its retry is Updating again.
func TestTailscaleUpdateRetry(t *testing.T) {
	t.Parallel()
	w, req := tsUpgrade(t, true)
	ctx := context.Background()
	w.orch.upgrading.Store(true)
	view, err := w.orch.UpdateConnectorInstall(ctx, adminP(), nil, w.in.ID, req)
	must(t, err)
	must(t, w.orch.CancelJob(ctx, view.Lifecycle.JobID))
	w.orch.reconcileConnectorLifecycle(ctx)
	run := waitConnectorLifecycle(t, w.connWorld, view.Lifecycle.RunID, connectorlifecycle.Attention)
	if st := tsState(t, w); st.Updating || st.Err == "" {
		t.Fatalf("cancelled run: %+v", st)
	}
	_, err = w.orch.RetryConnectorLifecycle(ctx, adminP(), nil, w.in.ID, run.ID, run.Generation)
	must(t, err)
	if st := tsState(t, w); !st.Updating || st.Err != "" {
		t.Fatalf("retry queued: %+v", st)
	}
	w.orch.upgrading.Store(false)
	w.orch.jobs.Wake()
	waitConnectorLifecycle(t, w.connWorld, run.ID, connectorlifecycle.Done)
	if st := tsState(t, w); !st.Updating || st.Err != "" {
		t.Fatalf("retried run ended, new device not yet heard: %+v", st)
	}
}

// Join again during an upgrade run is refused and leaves no join behind.
func TestTailscaleUpdateRefusesJoinAgain(t *testing.T) {
	t.Parallel()
	w, req := tsUpgrade(t, true)
	ctx := t.Context()
	w.orch.upgrading.Store(true)
	_, err := w.orch.UpdateConnectorInstall(ctx, adminP(), nil, w.in.ID, req)
	must(t, err)
	before, err := w.orch.conns.Of(ctx, nil, w.cn)
	must(t, err)
	_, err = w.orch.UpdateConnector(ctx, nil, w.cn, map[string]string{"reenrol": "true", "oauth_client_id": "other"})
	if !isConflict(err) {
		t.Fatalf("join again during the run: %v", err)
	}
	after, err := w.orch.conns.Of(ctx, nil, w.cn)
	must(t, err)
	if j := w.orch.ts.joinOf(w.in.ID); j.Running || after.Settings != before.Settings {
		t.Fatalf("left behind: join %+v", j)
	}
}
