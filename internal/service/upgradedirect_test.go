package service

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// parkedAsk stores a parked job as a boot finds it. The job runner is stopped:
// its next tick would put a job it did not park itself back in the queue.
func (w *world) parkedAsk(t *testing.T, id, what string, ask bool) {
	t.Helper()
	w.orch.jobs.Close()
	payload := "{}"
	if ask {
		b, _ := json.Marshal(map[string]any{"host_access": hostAccess{Stack: w.stack, What: what}})
		payload = string(b)
	}
	must(t, w.st.Jobs.Create(context.Background(), store.Job{
		ID: id, Kind: "upgrade-direct-test", State: job.Waiting, LockSet: []string{id}, Payload: payload,
		WaitingParam: &what, LogPath: t.TempDir() + "/x.log", CreatedAt: time.Now().UTC(),
	}))
}

func TestBootDirectRetired(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.users(t)
	ctx := context.Background()
	must(t, w.orch.SetSettings(ctx, map[string]string{"sites_through": "proxy", "trusted_proxies": "10.0.0.0/8"}))
	api := w.tile(t, "api", false)
	pr := w.newEnv(t, "pr-1", "ephemeral")
	prTile, err := w.orch.CreateTile(ctx, Tile{StackID: w.stack, EnvironmentID: pr, Name: "web", Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80})
	must(t, err)
	direct := DomainExtras{Through: "direct"}
	for _, a := range []struct {
		tile Tile
		host string
	}{{api, "held.example.com"}, {api, "approved.example.com"}, {prTile, "pr.example.com"}} {
		_, err := w.orch.AttachDomain(ctx, a.tile.ID, DomainSpec{Host: a.host, Port: 80, Extras: direct})
		must(t, err)
	}
	// the old flow's grant for one of them: a stored direct: line
	must(t, w.st.HostGrants.Create(ctx, store.HostGrant{
		ID: "g1", StackID: w.stack, Lines: "api direct:approved.example.com\napi fwdauth:auth.vulpe.dev@192.168.1.103:443", ApprovedBy: "adm", CreatedAt: time.Now().UTC(),
	}))
	// the retired line is skipped on read, a forward auth line of the same row is not
	if g, _ := w.orch.HostGrant(ctx, w.stack); !slices.Equal(g.Lines, []string{"api fwdauth:auth.vulpe.dev@192.168.1.103:443"}) {
		t.Fatalf("grant lines = %v", g.Lines)
	}
	w.parkedAsk(t, "direct-only", "elevated access: api direct:held.example.com", true)
	w.parkedAsk(t, "mixed", "elevated access: api direct:held.example.com, api internet:open", true)
	const fwd = "api fwdauth:auth.vulpe.dev@192.168.1.103:443"
	w.parkedAsk(t, "fwd-mixed", "elevated access: api direct:held.example.com, "+fwd, true)
	w.parkedAsk(t, "fwd-only", "elevated access: "+fwd, true)
	w.parkedAsk(t, "internet", "elevated access: api internet:open", true)
	must(t, w.st.Settings.Set(ctx, directRetiredKey, "1"))

	w.orch.bootDirectRetired(ctx)

	if _, ok, _ := w.st.Settings.Get(ctx, directRetiredKey); ok {
		t.Error("marker kept")
	}
	ps, err := w.orch.Problems(ctx)
	must(t, err)
	var msg string
	for _, p := range ps {
		if p.Key == "upgrade.direct_open" {
			msg = p.Message
			if p.Link != "/-/admin/domains" {
				t.Errorf("link = %q", p.Link)
			}
		}
	}
	if !strings.HasPrefix(msg, "2 addresses") || !strings.Contains(msg, "held.example.com") || !strings.Contains(msg, "pr.example.com") || strings.Contains(msg, "approved.example.com") {
		t.Errorf("problem = %q", msg)
	}

	if j, _ := w.orch.GetJob(ctx, "direct-only"); strings.Contains(j.Payload, "host_access") || j.WaitingParam != nil {
		t.Errorf("direct-only job kept its ask: %q %v", j.Payload, j.WaitingParam)
	}
	j, _ := w.orch.GetJob(ctx, "mixed")
	if j.State != job.Waiting || j.WaitingParam == nil || *j.WaitingParam != "elevated access: api internet:open" || !strings.Contains(j.Payload, `"what":"elevated access: api internet:open"`) {
		t.Errorf("mixed job = %s %v %q", j.State, j.WaitingParam, j.Payload)
	}
	// only direct: lines go; a forward auth ask stays whole
	for id, want := range map[string]string{"fwd-mixed": "elevated access: " + fwd, "fwd-only": "elevated access: " + fwd} {
		j, _ := w.orch.GetJob(ctx, id)
		if j.State != job.Waiting || j.WaitingParam == nil || *j.WaitingParam != want || !strings.Contains(j.Payload, `"what":"`+want+`"`) {
			t.Errorf("%s = %s %v %q", id, j.State, j.WaitingParam, j.Payload)
		}
	}
	j, _ = w.orch.GetJob(ctx, "internet")
	if j.State != job.Waiting || j.WaitingParam == nil || *j.WaitingParam != "elevated access: api internet:open" {
		t.Errorf("internet job touched: %s %v", j.State, j.WaitingParam)
	}

	// a second boot does nothing
	must(t, w.orch.DismissProblem(ctx, "upgrade.direct_open"))
	w.orch.bootDirectRetired(ctx)
	ps, err = w.orch.Problems(ctx)
	must(t, err)
	if slices.ContainsFunc(ps, func(p Problem) bool { return p.Key == "upgrade.direct_open" }) {
		t.Error("second boot showed the dismissed problem again")
	}
}

func TestDismissProblemHidesOnlyThatOne(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.users(t)
	ctx := context.Background()
	w.orch.OpenProblemForTest(ctx, "alert.upgrade.direct_open")
	w.orch.OpenProblemForTest(ctx, "alert.mail.failed")
	must(t, w.orch.DismissProblem(ctx, "upgrade.direct_open"))
	ps, err := w.orch.Problems(ctx)
	must(t, err)
	var keys []string
	for _, p := range ps {
		keys = append(keys, p.Key)
	}
	if slices.Contains(keys, "upgrade.direct_open") || !slices.Contains(keys, "mail.failed") {
		t.Errorf("problems = %v", keys)
	}
}

// A problem that could not be saved keeps the marker, so the next boot warns again.
func TestBootDirectRetiredKeepsMarkerWhenProblemUnsaved(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.users(t)
	ctx := context.Background()
	must(t, w.orch.SetSettings(ctx, map[string]string{"sites_through": "proxy", "trusted_proxies": "10.0.0.0/8"}))
	api := w.tile(t, "api", false)
	_, err := w.orch.AttachDomain(ctx, api.ID, DomainSpec{Host: "held.example.com", Port: 80, Extras: DomainExtras{Through: "direct"}})
	must(t, err)
	must(t, w.st.Settings.Set(ctx, directRetiredKey, "1"))
	_, err = w.st.DB().ExecContext(ctx, `CREATE TRIGGER no_problem BEFORE INSERT ON settings WHEN NEW.key LIKE 'problem.%' BEGIN SELECT RAISE(ABORT, 'no'); END`)
	must(t, err)

	w.orch.bootDirectRetired(ctx)
	if _, ok, _ := w.st.Settings.Get(ctx, directRetiredKey); !ok {
		t.Fatal("marker cleared with the warning unsaved")
	}
}

// A parked job is rewritten and requeued together: when the requeue fails, its
// ask is still there for the next boot to strip.
func TestStripDirectAsksIsAtomic(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.users(t)
	ctx := context.Background()
	w.parkedAsk(t, "direct-only", "elevated access: api direct:held.example.com", true)
	_, err := w.st.DB().ExecContext(ctx, `CREATE TRIGGER no_requeue BEFORE UPDATE ON jobs WHEN NEW.state = 'queued' BEGIN SELECT RAISE(ABORT, 'no'); END`)
	must(t, err)

	if err := w.orch.stripDirectAsks(ctx); err == nil {
		t.Fatal("the failed requeue was not reported")
	}
	j, _ := w.orch.GetJob(ctx, "direct-only")
	if !strings.Contains(j.Payload, "host_access") || j.WaitingParam == nil {
		t.Fatalf("job half rewritten: %q %v", j.Payload, j.WaitingParam)
	}
}

// One held address reads in the singular.
func TestBootDirectRetiredOneAddress(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.users(t)
	ctx := context.Background()
	must(t, w.orch.SetSettings(ctx, map[string]string{"sites_through": "proxy", "trusted_proxies": "10.0.0.0/8"}))
	api := w.tile(t, "api", false)
	_, err := w.orch.AttachDomain(ctx, api.ID, DomainSpec{Host: "held.example.com", Port: 80, Extras: DomainExtras{Through: "direct"}})
	must(t, err)
	must(t, w.st.Settings.Set(ctx, directRetiredKey, "1"))
	w.orch.bootDirectRetired(ctx)
	ps, err := w.orch.Problems(ctx)
	must(t, err)
	for _, p := range ps {
		if p.Key == "upgrade.direct_open" {
			if want := "1 address that said direct now answers direct visits: held.example.com."; p.Message != want {
				t.Fatalf("problem = %q, want %q", p.Message, want)
			}
			return
		}
	}
	t.Fatal("no problem")
}
