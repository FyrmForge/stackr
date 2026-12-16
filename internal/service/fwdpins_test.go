package service

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
)

const (
	pin103 = "mon fwdauth:auth.lan@192.168.1.103:9091"
	pin104 = "mon fwdauth:auth.lan@192.168.1.104:9091"
)

// twoPins is a tile "mon" approved for auth.lan at 103, with old data's
// second approval for 104 added to the row.
func twoPins(t *testing.T) (*world, *fwdDNS, Tile, context.Context) {
	t.Helper()
	w, dns, mon, ctx := dnsRig(t)
	dns.set("auth.lan", "192.168.1.103")
	w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
	w.deployApprove(t, mon, pin103)
	row, err := w.st.HostGrants.GetByStack(ctx, w.stack)
	must(t, err)
	row.Lines += "\n" + pin104
	must(t, w.st.HostGrants.Update(ctx, row))
	if got := w.fwdLines(t); !slices.Equal(got, []string{pin103, pin104}) {
		t.Fatalf("setup lines = %v", got)
	}
	return w, dns, mon, ctx
}

func ticks(w *world, ctx context.Context, n int) {
	for range n {
		w.orch.fwdWatch(ctx, true)
	}
}

// The other approval goes only after the same single address was named on
// fwdCutTicks ticks in a row; the cut is in the audit log, with no actor, and pushes
// once, which does not start another round.
func TestFwdPinsCutAfterTheTicks(t *testing.T) {
	t.Parallel()
	w, dns, _, ctx := twoPins(t)
	runs := w.orch.sync.Runs()
	ticks(w, ctx, fwdCutTicks-1)
	if len(w.fwdLines(t)) != 2 || w.orch.sync.Runs() != runs {
		t.Fatalf("before the fifth tick: %v, %d pushes", w.fwdLines(t), w.orch.sync.Runs()-runs)
	}
	ticks(w, ctx, 1)
	if got := w.fwdLines(t); !slices.Equal(got, []string{pin103}) {
		t.Fatalf("after the fifth tick: %v", got)
	}
	w.orch.trustAsync.Wait()
	if got := w.orch.sync.Runs(); got != runs+1 {
		t.Fatalf("the cut pushed %d times, want 1", got-runs)
	}
	es := auditActions(t, w.orch, securitylog.GrantFwdCut)
	if len(es) != 1 || es[0].ActorID != "" || es[0].TargetID != w.stack ||
		!strings.Contains(es[0].Detail, "kept "+pin103) || !strings.Contains(es[0].Detail, "cut "+pin104) {
		t.Fatalf("audit = %+v", es)
	}
	ticks(w, ctx, 3)
	if got := w.orch.sync.Runs(); got != runs+1 || len(auditActions(t, w.orch, securitylog.GrantFwdCut)) != 1 {
		t.Fatalf("a settled tile pushed or cut again (%d pushes)", got-runs)
	}
	_ = dns
}

// One odd answer is DNS trouble, never a reason to cut: it starts the count
// again, so four more good ticks still cut nothing, and a fifth does.
func TestFwdPinsOddAnswerStartsTheCountAgain(t *testing.T) {
	t.Parallel()
	for name, odd := range map[string][]string{
		"the other approved address": {"192.168.1.104"},
		"a failed lookup":            nil,
		"an unknown third address":   {"192.168.1.105"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w, dns, _, ctx := twoPins(t)
			ticks(w, ctx, fwdCutTicks-1)
			dns.set("auth.lan", odd...)
			ticks(w, ctx, 1)
			dns.set("auth.lan", "192.168.1.103")
			ticks(w, ctx, fwdCutTicks-1)
			if len(w.fwdLines(t)) != 2 {
				t.Fatalf("cut after an odd answer: %v", w.fwdLines(t))
			}
			ticks(w, ctx, 1)
			if got := w.fwdLines(t); !slices.Equal(got, []string{pin103}) {
				t.Fatalf("no cut after enough good ticks in a row: %v", got)
			}
		})
	}
}

// An answer naming both approved addresses never counts.
func TestFwdPinsBothNamedCutsNothing(t *testing.T) {
	t.Parallel()
	w, dns, _, ctx := twoPins(t)
	dns.set("auth.lan", "192.168.1.103", "192.168.1.104")
	ticks(w, ctx, 3*fwdCutTicks)
	if len(w.fwdLines(t)) != 2 {
		t.Fatalf("cut while both were named: %v", w.fwdLines(t))
	}
}

// The kick after a proxy build is not a tick: it never advances the count.
func TestFwdPinsKickNeverCounts(t *testing.T) {
	t.Parallel()
	w, _, _, ctx := twoPins(t)
	ticks(w, ctx, fwdCutTicks-1)
	for range 3 * fwdCutTicks {
		w.orch.fwdWatch(ctx, false)
	}
	if len(w.fwdLines(t)) != 2 {
		t.Fatalf("kicks cut: %v", w.fwdLines(t))
	}
	ticks(w, ctx, 1)
	if len(w.fwdLines(t)) != 1 {
		t.Fatalf("the fifth tick did not cut: %v", w.fwdLines(t))
	}
}

// When the single approved address the answer names changes, or is named again
// after a tick that named none, the proxy is pushed once, so a build that ran
// while DNS was down is corrected. Nothing changed, no push.
func TestFwdPinsPushWhenTheNamedOneChanges(t *testing.T) {
	t.Parallel()
	w, dns, _, ctx := twoPins(t)
	pushes := func(f func()) uint64 {
		before := w.orch.sync.Runs()
		f()
		w.orch.trustAsync.Wait()
		return w.orch.sync.Runs() - before
	}
	if n := pushes(func() { ticks(w, ctx, 1) }); n != 0 {
		t.Fatalf("the first tick pushed %d times", n)
	}
	dns.set("auth.lan", "192.168.1.104")
	if n := pushes(func() { ticks(w, ctx, 1) }); n != 1 {
		t.Fatalf("a changed pick pushed %d times, want 1", n)
	}
	if n := pushes(func() { ticks(w, ctx, 1) }); n != 0 {
		t.Fatalf("an unchanged pick pushed %d times", n)
	}
	dns.set("auth.lan")
	if n := pushes(func() { ticks(w, ctx, 1) }); n != 0 {
		t.Fatalf("a failed lookup pushed %d times", n)
	}
	dns.set("auth.lan", "192.168.1.104")
	if n := pushes(func() { ticks(w, ctx, 1) }); n != 1 {
		t.Fatalf("named again after a failure pushed %d times, want 1", n)
	}
}

// With two approvals the moved problem says which one the site still uses,
// and only that one.
func TestFwdMovedNamesTheDialledAddress(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := twoPins(t)
	dns.set("auth.lan", "192.168.1.105")
	w.orch.fwdWatch(ctx, false)
	p := w.addrProblem(t, mon)
	if !strings.Contains(p, "moved from 192.168.1.103, 192.168.1.104 to 192.168.1.105") || !strings.Contains(p, "still uses 192.168.1.103.") {
		t.Fatalf("problem = %s", p)
	}
}

// A tile left out on a private, never allowed or preview-refused host comes
// back by itself once the host is public, and a host that stays as it was
// never pushes.
func TestFwdRecoverRetriesRefusedHosts(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		first string
		pr    bool
	}{
		"private":     {first: "192.168.1.103"},
		"never":       {first: "127.0.0.1"},
		"preview env": {first: "192.168.1.103", pr: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w, dns, mon, ctx := dnsRig(t)
			if c.pr {
				id := w.newEnv(t, "pr1", environment.Ephemeral)
				var err error
				mon, err = w.orch.CreateTile(ctx, Tile{StackID: w.stack, EnvironmentID: id, Name: "pr", Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80})
				must(t, err)
			}
			dns.set("auth.lan", "8.8.8.8")
			w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
			dns.set("auth.lan", c.first)
			must(t, w.orch.SyncProxy(ctx))
			if _, ok := w.orch.domApply.leftWhy(mon.ID); !ok {
				t.Fatal("the tile is not left out")
			}
			runs := w.orch.sync.Runs()
			w.orch.fwdWatch(ctx, true)
			w.orch.fwdWatch(ctx, true)
			if got := w.orch.sync.Runs(); got != runs {
				t.Fatalf("a host that stays refused pushed %d times", got-runs)
			}
			dns.set("auth.lan", "8.8.8.8", c.first)
			w.orch.fwdWatch(ctx, true)
			if got := w.orch.sync.Runs(); got != runs {
				t.Fatalf("a half public answer pushed %d times", got-runs)
			}
			dns.set("auth.lan", "8.8.8.8")
			w.orch.fwdWatch(ctx, true)
			if got := w.orch.sync.Runs(); got != runs+1 {
				t.Fatalf("the public answer pushed %d times, want 1", got-runs)
			}
			if _, ok := w.orch.domApply.leftWhy(mon.ID); ok {
				t.Fatal("the tile is still left out")
			}
		})
	}
}

// liveTile is a second "mon" in a second env of the stack, deployable by the
// fake Docker.
func (w *world) liveTile(t *testing.T, ctx context.Context) Tile {
	t.Helper()
	live, err := w.orch.CreateTile(ctx, Tile{StackID: w.stack, EnvironmentID: w.newEnv(t, "live", environment.Static), Name: "mon", Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80})
	must(t, err)
	d := w.fake.Details["c1"]
	d.Networks = map[string]string{"n": "10.0.0.5", "n-live": "10.0.1.5"}
	w.fake.Details["c1"] = d
	return live
}

// Two jobs of one tile name parked on different addresses (the DNS answer
// moved between them): the admin is shown only the newest ask and approves
// exactly that. One click requeues both; the older one looks the host up
// again and ends done or waits with a fresh ask that is shown.
func TestHostGrantShowsNewestFwdAskAndRequeuesTheOlder(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		after string // the DNS answer after the click
		done  bool
	}{
		"the host stays where the newest ask said": {after: "192.168.1.104", done: true},
		"the host moves back":                      {after: "192.168.1.103"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w, dns, mon, ctx := dnsRig(t)
			live := w.liveTile(t, ctx)
			dns.set("auth.lan", "192.168.1.103")
			w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
			w.fwdDomain(t, ctx, live, "live.acme.dev", "http://auth.lan:9091/verify")
			j1, err := w.orch.Deploy(ctx, mon.ID)
			must(t, err)
			if j1 = w.waiting(t, j1.ID); j1.State != job.Waiting {
				t.Fatalf("first deploy = %s %q", j1.State, j1.Error)
			}
			dns.set("auth.lan", "192.168.1.104")
			j2, err := w.orch.Deploy(ctx, live.ID)
			must(t, err)
			if j2 = w.waiting(t, j2.ID); j2.State != job.Waiting {
				t.Fatalf("second deploy = %s %q", j2.State, j2.Error)
			}
			g, err := w.orch.HostGrant(ctx, w.stack)
			must(t, err)
			if !slices.Equal(g.Pending, []string{pin104}) {
				t.Fatalf("pending = %v, want only the newest ask", g.Pending)
			}
			// the older job still shows its own ask, and nothing says it is approved
			if got := w.orch.parkedWaits(j1); !strings.Contains(got, "192.168.1.103") || strings.Contains(strings.ToLower(got), "approved") {
				t.Fatalf("older job reads %q", got)
			}
			dns.set("auth.lan", c.after)
			if _, err := w.orch.ApproveHostGrant(ctx, w.stack, "adm", g.Pending, nil); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{j1.ID, j2.ID} {
				j := w.waiting(t, id)
				if c.done && j.State != job.Done {
					t.Fatalf("job %s = %s %q, want done", id, j.State, j.Error)
				}
				if !c.done && j.State != job.Waiting {
					t.Fatalf("job %s = %s %q, want waiting on a fresh ask", id, j.State, j.Error)
				}
			}
			if !c.done {
				g, err = w.orch.HostGrant(ctx, w.stack)
				must(t, err)
				if !slices.Equal(g.Pending, []string{pin103}) {
					t.Fatalf("pending after the move = %v, want the fresh ask shown", g.Pending)
				}
			}
		})
	}
}

// A cancelled newest job brings the older ask back into view.
func TestHostGrantShowsOlderFwdAskWhenNewestIsCancelled(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	live := w.liveTile(t, ctx)
	dns.set("auth.lan", "192.168.1.103")
	w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
	w.fwdDomain(t, ctx, live, "live.acme.dev", "http://auth.lan:9091/verify")
	j1, err := w.orch.Deploy(ctx, mon.ID)
	must(t, err)
	w.waiting(t, j1.ID)
	dns.set("auth.lan", "192.168.1.104")
	j2, err := w.orch.Deploy(ctx, live.ID)
	must(t, err)
	w.waiting(t, j2.ID)
	must(t, w.orch.CancelJob(ctx, j2.ID))
	g, err := w.orch.HostGrant(ctx, w.stack)
	must(t, err)
	if !slices.Equal(g.Pending, []string{pin103}) {
		t.Fatalf("pending = %v, want the older ask", g.Pending)
	}
}

// A preview env's tile never shows a forward auth line, granted or asked.
func TestHostGrantOfHidesFwdAuthInPreview(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	dns.set("auth.lan", "192.168.1.103")
	w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
	w.deployApprove(t, mon, pin103)
	pr, err := w.orch.CreateTile(ctx, Tile{StackID: w.stack, EnvironmentID: w.newEnv(t, "pr1", environment.Ephemeral), Name: "mon", Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80})
	must(t, err)
	if g, err := w.orch.HostGrantOf(ctx, mon); err != nil || !slices.Contains(g.Lines, pin103) {
		t.Fatalf("the live tile lost its line: %v %v", g.Lines, err)
	}
	if g, err := w.orch.HostGrantOf(ctx, pr); err != nil || slices.ContainsFunc(g.Lines, func(l string) bool { return strings.Contains(l, "fwdauth:") }) {
		t.Fatalf("the preview tile shows %v %v", g.Lines, err)
	}
}

// The org's tile names: a store error is returned and not read as "no names";
// a tile whose containers cannot be listed (an offline node) still lets a host
// that names one of its containers pass a save, by the fixed replica prefix.
func TestOrgNamesStoreErrorAndUnlistableTile(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	if _, err := w.orch.deploy.OrgReplicaNames(ctx, "no-such-tile"); err == nil {
		t.Fatal("a missing tile gave names, not an error")
	}
	auth := w.tile(t, "auth", false)
	host := "stackr-auth-" + auth.ID[:8] + "-0a1b2c"
	w.fake.Edit(func() { w.fake.Err = map[string]error{"List": errors.New("node offline")} })
	names, err := w.orch.deploy.OrgReplicaNames(ctx, mon.ID)
	if err != nil {
		t.Fatalf("an unlistable tile failed the names: %v", err)
	}
	if !domain.OrgHas(names, host) {
		t.Fatalf("a container of an unlistable tile is not accepted: %v", names)
	}
	if domain.OrgHas(names, "stackr-auth-"+strings.Repeat("0", 8)+"-0a1b2c") { // another tile's name
		t.Fatal("a name that is nobody's passed")
	}
	_ = dns
}

// One build looks its hosts up together: the lookups of three tiles wait for
// each other, which only happens when they run side by side.
func TestBuildLooksUpHostsTogether(t *testing.T) {
	t.Parallel()
	hosts := []string{"a.example.com", "b.example.com", "c.example.com"}
	var mu sync.Mutex
	armed, arrived, all := false, 0, make(chan struct{})
	w := newWorld(t, withSetup(func(o *Orchestrator) {
		o.deploy.FwdLookup = func(ctx context.Context, host string) []netip.Addr {
			mu.Lock()
			if !armed {
				mu.Unlock()
				return []netip.Addr{netip.MustParseAddr("8.8.8.8")}
			}
			if arrived++; arrived == len(hosts) {
				close(all)
			}
			mu.Unlock()
			select {
			case <-all:
				return []netip.Addr{netip.MustParseAddr("8.8.8.8")}
			case <-ctx.Done():
				return nil
			}
		}
	}))
	w.fake.RunID = "c1"
	w.fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}}}
	// saving checks each URL once under the test's own resolver
	dns := &fwdDNS{}
	ctx := domain.WithFwdLookup(context.Background(), dns.lookup)
	for _, h := range hosts {
		dns.set(h, "8.8.8.8")
		w.fwdDomain(t, ctx, w.tile(t, h[:1], false), h[:1]+".acme.dev", "https://"+h+"/v")
	}
	mu.Lock()
	armed = true
	mu.Unlock()
	cfg := w.proxyHosts(t)
	for _, h := range hosts {
		if !strings.Contains(cfg, h[:1]+".acme.dev") {
			t.Errorf("%s was left out", h)
		}
	}
}

// A rename cuts a site only when one of the tile's own domains has a forward
// auth host and port that the tile's approval covers now.
func TestRenameCutsSite(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	cuts := func(tl Tile) bool {
		t.Helper()
		got, err := w.orch.RenameCutsSite(ctx, tl)
		must(t, err)
		return got
	}
	if cuts(mon) {
		t.Fatal("a tile with no domain cuts")
	}
	dns.set("auth.lan", "192.168.1.103")
	w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
	if cuts(mon) {
		t.Fatal("a private host nobody approved yet cuts")
	}
	w.deployApprove(t, mon, pin103)
	if !cuts(mon) {
		t.Fatal("an approved private host does not cut")
	}
	// the live pick: the line goes, the hint goes with it
	must(t, w.orch.RevokeHostGrant(ctx, w.stack, "mon", "adm"))
	if cuts(mon) {
		t.Fatal("a revoked approval still cuts")
	}

	// other grants and a public host never cut
	web := w.tile(t, "web", false)
	dns.set("pub.lan", "8.8.8.8")
	w.fwdDomain(t, ctx, web, "web.acme.dev", "http://pub.lan:9091/verify")
	g := hostgrant.Set{Lines: []string{"web host:/a:/b", "web internet:open"}}
	_, err := w.orch.hostgrant.Approve(ctx, w.stack, "adm", g)
	must(t, err)
	if cuts(web) {
		t.Fatal("a public host or another kind of grant cuts")
	}

	// a same-org container name is never asked for, so it holds no approval
	// (the hint skips the same-org check: it runs on every poll of the tab)
	w.tile(t, "auth", true) // container c-auth
	same := w.tile(t, "same", false)
	dns.set("c-auth", "10.0.0.7")
	w.fwdDomain(t, ctx, same, "same.acme.dev", "http://c-auth:9091/verify")
	if cuts(same) {
		t.Fatal("a same-org name cuts")
	}

	// a preview env holds no grants
	pr, err := w.orch.CreateTile(ctx, Tile{StackID: w.stack, EnvironmentID: w.newEnv(t, "pr1", environment.Ephemeral), Name: "mon", Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80})
	must(t, err)
	w.fwdDomain(t, ctx, pr, "pr.acme.dev", "http://auth.lan:9091/verify")
	_, err = w.orch.hostgrant.Approve(ctx, w.stack, "adm", hostgrant.Set{Lines: []string{pin103}})
	must(t, err)
	if !cuts(mon) || cuts(pr) {
		t.Fatalf("with the line back: live %v, preview %v", cuts(mon), cuts(pr))
	}
}

// An old approved line at a loopback address is never dialled: it is not one
// of "two or more", and an answer naming it cuts nothing.
func TestFwdPinsIgnoreNeverAllowedLines(t *testing.T) {
	t.Parallel()
	w, dns, _, ctx := dnsRig(t)
	dns.set("auth.lan", "192.168.1.103")
	w.fwdDomain(t, ctx, w.tile(t, "mon2", false), "mon2.acme.dev", "http://auth.lan:9091/verify")
	_, err := w.orch.hostgrant.Approve(ctx, w.stack, "adm", hostgrant.Set{Lines: []string{"mon2 fwdauth:auth.lan@192.168.1.103:9091"}})
	must(t, err)
	row, err := w.st.HostGrants.GetByStack(ctx, w.stack)
	must(t, err)
	row.Lines += "\nmon2 fwdauth:auth.lan@127.0.0.1:9091"
	must(t, w.st.HostGrants.Update(ctx, row))
	dns.set("auth.lan", "127.0.0.1")
	ticks(w, ctx, 2*fwdCutTicks)
	if got := w.fwdLines(t); len(got) != 2 {
		t.Fatalf("a loopback line was taken as the named one: %v", got)
	}
}

// With two approvals, a build dials the one DNS names, else the one in use,
// else the first. B in use: dead DNS, an answer naming a third address, or an
// unrelated rebuild never moves the live login server to A, and the moved
// problem names the address the proxy dials. A B that is no longer approved
// is never dialled again.
func TestFwdDialledAddressStaysWhileTwoApproved(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := twoPins(t) // approved 103 (A) and 104 (B)
	dials := func(want, not string) {
		t.Helper()
		if cfg := w.proxyHosts(t); !strings.Contains(cfg, want+":9091") || strings.Contains(cfg, not+":9091") {
			t.Fatalf("the proxy does not dial %s only: %s", want, cfg)
		}
	}
	dns.set("auth.lan", "192.168.1.104")
	dials("192.168.1.104", "192.168.1.103")
	dns.set("auth.lan") // DNS dead, and any unrelated rebuild
	dials("192.168.1.104", "192.168.1.103")
	dns.set("auth.lan", "192.168.1.105") // a third address names neither
	dials("192.168.1.104", "192.168.1.103")
	w.orch.fwdWatch(ctx, false)
	if p := w.addrProblem(t, mon); !strings.Contains(p, "still uses 192.168.1.104.") {
		t.Fatalf("problem = %s", p)
	}
	dns.set("auth.lan", "192.168.1.103") // DNS naming A moves it
	dials("192.168.1.103", "192.168.1.104")
	dns.set("auth.lan", "192.168.1.104")
	dials("192.168.1.104", "192.168.1.103")

	// B is no longer approved: the memory goes and B is never dialled again
	row, err := w.st.HostGrants.GetByStack(ctx, w.stack)
	must(t, err)
	row.Lines = pin103
	must(t, w.st.HostGrants.Update(ctx, row))
	dns.set("auth.lan", "192.168.1.104")
	dials("192.168.1.103", "192.168.1.104")
	if got := w.orch.deploy.FwdLast(w.stack, "mon", "auth.lan", "9091"); got.IsValid() {
		t.Fatalf("a single approval kept a memory: %v", got)
	}
}
