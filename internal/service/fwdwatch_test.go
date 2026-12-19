package service

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func (w *world) view(t *testing.T, tl Tile) []DomainView {
	t.Helper()
	vs, err := w.orch.DomainViews(context.Background(), tl.ID)
	must(t, err)
	return vs
}

func (w *world) routeProblem(tl Tile) bool {
	return w.orch.hasProblem(context.Background(), routeAlertKey(tl.ID))
}

// A build that also returns another error (a bad proxy_custom) still opens a
// problem on the tile it left out and clears the one that now builds; the row
// reads failed with the reason, then ok.
func TestLeftOutTrackedWhenBuildAlsoFails(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	dns.set("auth.lan", "192.168.1.103")
	w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
	must(t, w.st.Settings.Set(ctx, "proxy_custom", "not json"))
	if _, err := w.orch.proxyConfigs(ctx); err == nil {
		t.Fatal("the bad proxy_custom did not fail the build")
	}
	if !w.routeProblem(mon) {
		t.Fatal("no problem on the tile the build left out")
	}
	if v, _, _ := w.st.Settings.Get(ctx, problemKey(routeAlertKey(mon.ID))); !strings.Contains(v, "mon in dev: Forward auth") || strings.Contains(w.view(t, mon)[0].Reason, "mon in dev") {
		t.Fatalf("problem text %s", v)
	}
	vs := w.view(t, mon)
	if len(vs) != 1 || vs[0].Status != DomainFailed || !strings.Contains(vs[0].Reason, "needs a server admin's approval. A deploy asks for it.") || !strings.HasSuffix(vs[0].Reason, ".") {
		t.Fatalf("row = %+v", vs)
	}
	// a build that fails before judging anything changes nothing
	f := func() error { return errors.New("late failure") }
	w.orch.buildErr.Store(&f)
	dns.set("auth.lan", "8.8.8.8")
	if _, err := w.orch.proxyConfigs(ctx); err == nil || !w.routeProblem(mon) || w.view(t, mon)[0].Status != DomainFailed {
		t.Fatalf("an early failure changed the state: %v", err)
	}
	w.orch.buildErr.Store(nil)
	if _, err := w.orch.proxyConfigs(ctx); err == nil {
		t.Fatal("the bad proxy_custom did not fail the build")
	}
	if w.routeProblem(mon) || w.view(t, mon)[0].Status != DomainOK {
		t.Fatalf("a fixed tile kept its problem: %+v", w.view(t, mon))
	}
}

// A held row does not stop the others, not even its own tile's: only it reads
// failed, and a removed tile leaves no trace.
func TestLeftOutRowsAndRemovedTile(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	dns.set("auth.lan", "192.168.1.103")
	web := w.tile(t, "web", false)
	d := w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
	_, err := w.orch.AttachDomain(ctx, mon.ID, DomainSpec{Host: "other.acme.dev", Path: "/x"})
	must(t, err)
	_, err = w.orch.AttachDomain(ctx, web.ID, DomainSpec{Host: "web.acme.dev"})
	must(t, err)
	for _, v := range w.view(t, mon) {
		if want := map[string]string{"mon.acme.dev": DomainFailed, "other.acme.dev": DomainOK}[v.Host]; v.Status != want {
			t.Errorf("%s reads %s, want %s", v.Host, v.Status, want)
		}
	}
	if v := w.view(t, web); v[0].Status != DomainOK || !strings.Contains(w.proxyHosts2(t), "web.acme.dev") {
		t.Fatalf("a healthy tile was dragged down: %+v", v)
	}
	// its own save still running reads applying first
	w.orch.domApply.set(d.ID, applyState{tile: mon.ID})
	if got := w.view(t, mon); got[0].Status != DomainApplying && got[1].Status != DomainApplying {
		t.Fatalf("rows = %+v, want one applying", got)
	}
	w.orch.domApply.clear(d.ID)
	dj, err := w.orch.DeleteTile(ctx, mon.ID)
	must(t, err)
	w.wait(t, dj.ID)
	if _, err := w.orch.proxyConfigs(ctx); err != nil {
		t.Fatal(err)
	}
	if len(w.orch.domApply.leftHeld(mon.ID)) != 0 || w.routeProblem(mon) {
		t.Fatal("a removed tile stayed in the record")
	}
}

func (w *world) proxyHosts2(t *testing.T) string {
	t.Helper()
	cfgs, _ := w.orch.proxyConfigs(context.Background())
	var all strings.Builder
	for _, c := range cfgs {
		all.Write(c)
	}
	return all.String()
}

// A row whose proxy_json cannot be read leaves its tile out with a plain
// sentence; the healthy second tile is still served.
func TestBrokenProxyJSONLeavesOnlyItsTile(t *testing.T) {
	t.Parallel()
	w, _, mon, ctx := dnsRig(t)
	web := w.tile(t, "web", false)
	d, err := w.orch.AttachDomain(ctx, mon.ID, DomainSpec{Host: "mon.acme.dev"})
	must(t, err)
	_, err = w.orch.AttachDomain(ctx, web.ID, DomainSpec{Host: "web.acme.dev"})
	must(t, err)
	row, err := w.st.Domains.Get(ctx, d.ID)
	must(t, err)
	row.ProxyJSON = "{broken"
	must(t, w.st.Domains.Update(ctx, row))
	if w.answers(t, "mon.acme.dev") != "503" || w.answers(t, "web.acme.dev") != "app" {
		t.Fatalf("config = %s", w.proxyHosts2(t))
	}
	v := w.view(t, mon)[0]
	if v.Status != DomainFailed || v.Reason != "The proxy settings of mon.acme.dev cannot be read." {
		t.Fatalf("row = %+v", v)
	}
}

// A deploy whose tile the proxy left out still ends done (the container
// runs) but says which domain is not served, in its log and on its status
// line; the note is gone once a later run serves it.
func TestDeployNotesLeftOutDomain(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	dns.set("auth.lan", "8.8.8.8")
	w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
	dns.set("auth.lan") // now it does not resolve: nothing to approve, the tile is left out
	j, err := w.orch.Deploy(ctx, mon.ID)
	must(t, err)
	if j = w.wait(t, j.ID); j.State != job.Done {
		t.Fatalf("deploy = %s %q", j.State, j.Error)
	}
	note := LeftOutNote(j)
	if !strings.Contains(note, "mon.acme.dev is not served.") || !strings.Contains(note, "does not resolve") {
		t.Fatalf("note = %q", note)
	}
	if _, lg, err := w.orch.PollJob(ctx, j.ID, 0); err != nil || !strings.Contains(string(lg.Chunk), "warning: mon.acme.dev is not served.") {
		t.Errorf("log = %q %v", lg.Chunk, err)
	}
	dns.set("auth.lan", "8.8.8.8")
	j, err = w.orch.Deploy(ctx, mon.ID)
	must(t, err)
	if j = w.wait(t, j.ID); j.State != job.Done || LeftOutNote(j) != "" {
		t.Fatalf("second deploy = %s note %q", j.State, LeftOutNote(j))
	}
}

func (w *world) addrProblem(t *testing.T, tl Tile) string {
	t.Helper()
	v, ok, err := w.st.Settings.Get(context.Background(), problemKey(fwdAddrKey(tl.ID)))
	must(t, err)
	if !ok {
		return ""
	}
	return v
}

// A name that moved off its approved address opens a problem saying so; a
// matching answer, or one that holds the approved address among others,
// clears it; a failed lookup changes nothing; a public answer is a move too.
func TestFwdWatchMovedMatchingFailedPublic(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	dns.set("auth.lan", "192.168.1.103")
	w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
	w.deployApprove(t, mon, "mon fwdauth:auth.lan@192.168.1.103:9091")

	w.orch.fwdWatch(ctx, false)
	if w.addrProblem(t, mon) != "" {
		t.Fatal("a matching answer opened a problem")
	}
	dns.set("auth.lan", "192.168.1.104")
	w.orch.fwdWatch(ctx, false)
	p := w.addrProblem(t, mon)
	for _, want := range []string{"mon in dev: ", "auth.lan moved from 192.168.1.103 to 192.168.1.104", "still uses 192.168.1.103. Visitors' login cookies go to that address.", "To follow it, deploy the tile and approve the new address."} {
		if !strings.Contains(p, want) {
			t.Errorf("problem lacks %q: %s", want, p)
		}
	}
	if strings.Contains(p, "revoke") {
		t.Errorf("a private move advises a revoke: %s", p)
	}
	if ps, err := w.orch.Problems(ctx); err != nil || !slices.ContainsFunc(ps, func(x Problem) bool { return x.Key == "fwdaddr."+mon.ID && x.Link != "" }) {
		t.Fatalf("the problem is not listed with a link: %v %v", ps, err)
	}
	dns.set("auth.lan")
	w.orch.fwdWatch(ctx, false)
	if w.addrProblem(t, mon) == "" {
		t.Fatal("a failed lookup cleared the problem")
	}
	dns.set("auth.lan", "8.8.8.8")
	w.orch.fwdWatch(ctx, false)
	if p := w.addrProblem(t, mon); !strings.Contains(p, "to 8.8.8.8") || !strings.Contains(p, "To follow it, revoke the approval.") || strings.Contains(p, "deploy the tile") {
		t.Fatalf("a public answer is not a move or has the wrong advice: %s", p)
	}
	dns.set("auth.lan", "192.168.1.104", "192.168.1.103")
	w.orch.fwdWatch(ctx, false)
	if w.addrProblem(t, mon) != "" {
		t.Fatal("an answer holding the approved address kept the problem")
	}
}

// The problem ends straight after the new address is approved (the build the
// approval triggers runs the watch), and one whose pin is gone is swept.
func TestFwdWatchClearsOnApprovalAndSweeps(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	dns.set("auth.lan", "192.168.1.103")
	w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
	w.deployApprove(t, mon, "mon fwdauth:auth.lan@192.168.1.103:9091")
	dns.set("auth.lan", "192.168.1.104")
	w.orch.fwdWatch(ctx, false)
	if w.addrProblem(t, mon) == "" {
		t.Fatal("no problem for the moved name")
	}
	w.deployApprove(t, mon, "mon fwdauth:auth.lan@192.168.1.104:9091")
	w.orch.trustAsync.Wait() // the kick the approval's build made
	if w.addrProblem(t, mon) != "" {
		t.Fatal("the problem outlived the approval")
	}
	dns.set("auth.lan", "192.168.1.105")
	w.orch.fwdWatch(ctx, false)
	if w.addrProblem(t, mon) == "" {
		t.Fatal("no problem for the second move")
	}
	must(t, w.orch.RevokeHostGrant(ctx, w.stack, "mon", "adm"))
	w.orch.fwdWatch(ctx, false)
	if w.addrProblem(t, mon) != "" {
		t.Fatal("the problem of a revoked pin was not swept")
	}
}

// A tile left out on a dead auth host is pushed once when the host answers
// again, never while it stays dead.
func TestFwdWatchRecoversDeadHostOnce(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	dns.set("auth.lan", "8.8.8.8")
	w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
	dns.set("auth.lan")
	must(t, w.orch.SyncProxy(ctx))
	if len(w.orch.domApply.leftHeld(mon.ID)) == 0 {
		t.Fatal("the tile is not left out")
	}
	runs := w.orch.sync.Runs()
	w.orch.fwdWatch(ctx, true)
	w.orch.fwdWatch(ctx, true)
	if got := w.orch.sync.Runs(); got != runs {
		t.Fatalf("a dead host pushed %d times", got-runs)
	}
	dns.set("auth.lan", "8.8.8.8")
	w.orch.fwdWatch(ctx, true)
	if got := w.orch.sync.Runs(); got != runs+1 {
		t.Fatalf("the recovery pushed %d times, want 1", got-runs)
	}
	if len(w.orch.domApply.leftHeld(mon.ID)) != 0 || w.routeProblem(mon) {
		t.Fatal("the tile is still left out after the push")
	}
	w.orch.fwdWatch(ctx, true)
	if got := w.orch.sync.Runs(); got != runs+1 {
		t.Fatalf("pushed again with nothing left out: %d", got-runs)
	}
}

// A promote that deploys a tile the proxy left out ends done and says so.
func TestPromoteNotesLeftOutDomain(t *testing.T) {
	t.Parallel()
	dns := &fwdDNS{}
	dns.set("auth.lan", "8.8.8.8")
	w := newWorld(t, withSetup(func(o *Orchestrator) {
		o.deploy.FwdLookup = dns.lookup
		o.promote.Config = func(_ context.Context, _ store.Stack, sha string, _ io.Writer) ([]byte, promote.Fetcher, error) {
			img := "nginx:2"
			return []byte("version: 1\nstack: shop\nladder: [dev]\nhead: main\nbase:\n  tiles:\n    mon:\n      image: " + img +
				"\n      port: 80\n      domains:\n        - host: mon.acme.dev\n          proxy:\n            forward_auth:\n              url: http://auth.lan:9091/verify\n"), nil, nil
		}
	}))
	ctx := domain.WithFwdLookup(context.Background(), dns.lookup)
	w.fake.RunID = "c1"
	w.fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}}}
	w.fake.Digests = map[string]string{"nginx:1": "sha256:n1", "nginx:2": "sha256:n2"}
	st, err := w.st.Stacks.Get(ctx, w.stack)
	must(t, err)
	st.ConfigRepo, st.ConfigBranch = "https://github.com/acme/shop", "main"
	must(t, w.st.Stacks.Update(ctx, st))
	mon := w.tile(t, "mon", false) // nginx:1, the file says nginx:2: the promote deploys it
	w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
	dns.set("auth.lan") // the auth host died since
	rel, err := w.orch.releases.Create(ctx, w.stack, "test",
		[]release.Pin{{Slug: release.ConfigSlug, Repo: st.ConfigRepo, CommitSHA: "c1"}})
	must(t, err)
	j, err := w.orch.Promote(ctx, nil, w.env, rel.ID)
	must(t, err)
	if j = w.wait(t, j.ID); j.State != job.Done {
		t.Fatalf("promote = %s %q", j.State, j.Error)
	}
	if note := LeftOutNote(j); !strings.Contains(note, "mon.acme.dev is not served.") {
		t.Fatalf("note = %q (%s)", note, j.Payload)
	}
}

// One bad domain is held alone: its own row fails with the reason, the tile's
// other rows (even on the same host) stay ok.
func TestLeftOutReasonNamesTheBadDomain(t *testing.T) {
	t.Parallel()
	w, _, mon, ctx := dnsRig(t)
	bad, err := w.orch.AttachDomain(ctx, mon.ID, DomainSpec{Host: "mon.acme.dev", Path: "/admin"})
	must(t, err)
	_, err = w.orch.AttachDomain(ctx, mon.ID, DomainSpec{Host: "mon.acme.dev"})
	must(t, err)
	_, err = w.orch.AttachDomain(ctx, mon.ID, DomainSpec{Host: "other.acme.dev"})
	must(t, err)
	row, err := w.st.Domains.Get(ctx, bad.ID)
	must(t, err)
	row.ProxyJSON = "{broken"
	must(t, w.st.Domains.Update(ctx, row))
	w.proxyHosts2(t)
	own := "The proxy settings of mon.acme.dev/admin cannot be read."
	for _, v := range w.view(t, mon) {
		if v.ID == bad.ID && (v.Status != DomainFailed || v.Reason != own) {
			t.Errorf("held row: %s %q, want failed %q", v.Status, v.Reason, own)
		}
		if v.ID != bad.ID && (v.Status != DomainOK || v.Reason != "") {
			t.Errorf("%s%s: %s %q, want ok", v.Host, v.Path, v.Status, v.Reason)
		}
	}
	p, _, _ := w.st.Settings.Get(ctx, problemKey(routeAlertKey(mon.ID)))
	if !strings.Contains(p, "mon in dev: Domain mon.acme.dev/admin: ") {
		t.Errorf("problem = %s", p)
	}
}

// A tile that holds the approval saves more rows behind the same host and port
// with the resolver down; another port, another tile or a PR env still asks DNS.
func TestApprovedForwardAuthNeedsNoLookupToSave(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	dns.set("auth.lan", "192.168.1.103")
	w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
	w.deployApprove(t, mon, "mon fwdauth:auth.lan@192.168.1.103:9091")
	dns.set("auth.lan") // the resolver is down
	before := dns.n("auth.lan")
	w.fwdDomain(t, ctx, mon, "second.acme.dev", "http://auth.lan:9091/other")
	if dns.n("auth.lan") != before {
		t.Fatalf("the save looked the host up %d times", dns.n("auth.lan")-before)
	}
	refused := func(tl Tile, host, url string) {
		t.Helper()
		_, err := w.orch.AttachDomain(ctx, tl.ID, DomainSpec{Host: host, Extras: DomainExtras{ForwardAuth: &ForwardAuth{URL: url}}})
		if err == nil {
			t.Errorf("%s was saved with DNS down", host)
		}
	}
	refused(mon, "port.acme.dev", "http://auth.lan:9092/verify")
	web := w.tile(t, "web", false)
	refused(web, "web.acme.dev", "http://auth.lan:9091/verify")
	pr := w.newEnv(t, "pr1", environment.Ephemeral)
	prTile, err := w.orch.CreateTile(ctx, Tile{StackID: w.stack, EnvironmentID: pr, Name: "mon", Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80})
	must(t, err)
	refused(prTile, "pr.acme.dev", "http://auth.lan:9091/verify")
}

// A promote that brings a new row behind the approved host works while DNS is
// down, and the approval stays.
func TestPromoteNewDomainBehindApprovedHostWithDNSDown(t *testing.T) {
	t.Parallel()
	dns := &fwdDNS{}
	dns.set("auth.lan", "192.168.1.103")
	w := newWorld(t, withSetup(func(o *Orchestrator) {
		o.deploy.FwdLookup = dns.lookup
		o.promote.Config = func(context.Context, store.Stack, string, io.Writer) ([]byte, promote.Fetcher, error) {
			row := func(h string) string {
				return "        - host: " + h + "\n          proxy:\n            forward_auth:\n              url: http://auth.lan:9091/verify\n"
			}
			return []byte("version: 1\nstack: shop\nladder: [dev]\nhead: main\nbase:\n  tiles:\n    mon:\n      image: nginx:1\n      port: 80\n      domains:\n" +
				row("mon.acme.dev") + row("new.acme.dev")), nil, nil
		}
	}))
	ctx := domain.WithFwdLookup(context.Background(), dns.lookup)
	now := time.Now()
	must(t, w.st.Users.Create(ctx, store.User{ID: "adm", Email: "a@b.c", Name: "A", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}))
	w.fake.RunID = "c1"
	w.fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}}}
	w.fake.Digests = map[string]string{"nginx:1": "sha256:n1"}
	st, err := w.st.Stacks.Get(ctx, w.stack)
	must(t, err)
	st.ConfigRepo, st.ConfigBranch = "https://github.com/acme/shop", "main"
	must(t, w.st.Stacks.Update(ctx, st))
	mon := w.tile(t, "mon", false)
	w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
	w.deployApprove(t, mon, "mon fwdauth:auth.lan@192.168.1.103:9091")
	dns.set("auth.lan")
	rel, err := w.orch.releases.Create(ctx, w.stack, "test", []release.Pin{{Slug: release.ConfigSlug, Repo: st.ConfigRepo, CommitSHA: "c1"}})
	must(t, err)
	j, err := w.orch.Promote(ctx, nil, w.env, rel.ID)
	must(t, err)
	if j = w.wait(t, j.ID); j.State != job.Done {
		t.Fatalf("promote = %s %q", j.State, j.Error)
	}
	ds, err := w.orch.Domains(ctx, mon.ID)
	must(t, err)
	if len(ds) != 2 || len(w.fwdLines(t)) != 1 {
		t.Fatalf("domains = %d, grant = %v", len(ds), w.fwdLines(t))
	}
}

// Over https the certificate refuses whoever took the old address, so the
// problem does not warn about cookies.
func TestFwdMovedTextWarnsOnlyOverHTTP(t *testing.T) {
	old, now := netip.MustParseAddr("192.168.1.103"), []netip.Addr{netip.MustParseAddr("192.168.1.104")}
	c := deploy.FwdCheck{Host: "auth.lan", Approved: []netip.Addr{old}}
	if p := fwdMovedText(c, now); strings.Contains(p, "cookies") {
		t.Errorf("https warns: %s", p)
	}
	c.Plain = true
	if p := fwdMovedText(c, now); !strings.Contains(p, "cookies") {
		t.Errorf("http does not warn: %s", p)
	}
}
