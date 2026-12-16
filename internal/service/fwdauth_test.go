package service

import (
	"context"
	"io"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

const fwdLine = "mon fwdauth:192.168.1.103@192.168.1.103:9091"

// fwdRig is a tile "mon" whose domain forward-auths to a private address and
// a quiet tile "web" with a domain of its own.
func fwdRig(t *testing.T) (*world, Tile, Tile) {
	t.Helper()
	w, mon := widenRig(t)
	ctx := context.Background()
	web := w.tile(t, "web", true)
	_, err := w.orch.AttachDomain(ctx, mon.ID, DomainSpec{Host: "mon.acme.dev", Extras: DomainExtras{
		ForwardAuth: &ForwardAuth{URL: "http://192.168.1.103:9091/verify"}}})
	must(t, err)
	_, err = w.orch.AttachDomain(ctx, web.ID, DomainSpec{Host: "web.acme.dev"})
	must(t, err)
	return w, mon, web
}

func (w *world) proxyHosts(t *testing.T) string {
	t.Helper()
	cfgs, err := w.orch.proxyConfigs(context.Background())
	if err != nil {
		t.Fatalf("an unapproved tile fails the proxy build: %v", err)
	}
	var all strings.Builder
	for _, c := range cfgs {
		all.Write(c)
	}
	return all.String()
}

// An unapproved private forward auth leaves only its own tile out: the build
// and the deploy of another tile succeed, a problem sits on the bad tile, its
// own deploy parks on the pinned line, and the approval builds the route and
// clears the problem.
func TestForwardAuthPrivateHostParksAndIsolates(t *testing.T) {
	t.Parallel()
	w, mon, web := fwdRig(t)
	ctx := context.Background()

	cfg := w.proxyHosts(t)
	if strings.Contains(cfg, "mon.acme.dev") || !strings.Contains(cfg, "web.acme.dev") {
		t.Fatalf("unapproved route served or the other tile lost: %s", cfg)
	}
	if !w.orch.hasProblem(ctx, routeAlertKey(mon.ID)) || w.orch.hasProblem(ctx, routeAlertKey(web.ID)) {
		t.Fatal("the problem is not on the bad tile only")
	}
	ps, err := w.orch.Problems(ctx)
	must(t, err)
	if i := slices.IndexFunc(ps, func(p Problem) bool { return p.Key == "route."+mon.ID }); i < 0 ||
		!strings.Contains(ps[i].Message, "needs a server admin's approval") || !strings.Contains(ps[i].Link, "drawer="+mon.ID) {
		t.Fatalf("problems = %+v", ps)
	}

	jw, err := w.orch.Deploy(ctx, web.ID)
	must(t, err)
	if j := w.wait(t, jw.ID); j.State != job.Done {
		t.Fatalf("deploy of the other tile = %s %q", j.State, j.Error)
	}
	j, err := w.orch.Deploy(ctx, mon.ID)
	must(t, err)
	if j = w.waiting(t, j.ID); j.State != job.Waiting || j.WaitingParam == nil || *j.WaitingParam != "elevated access: "+fwdLine {
		t.Fatalf("deploy = %s %v %q", j.State, j.WaitingParam, j.Error)
	}

	g, err := w.orch.HostGrant(ctx, w.stack)
	must(t, err)
	if _, err = w.orch.ApproveHostGrant(ctx, w.stack, "adm", g.Pending, nil); err != nil {
		t.Fatal(err)
	}
	if j = w.wait(t, j.ID); j.State != job.Done {
		t.Fatalf("approved deploy = %s %q", j.State, j.Error)
	}
	cfg = w.proxyHosts(t)
	if !strings.Contains(cfg, "mon.acme.dev") || !strings.Contains(cfg, "192.168.1.103:9091") {
		t.Fatalf("approved route is not built at its pinned address: %s", cfg)
	}
	if w.orch.hasProblem(ctx, routeAlertKey(mon.ID)) {
		t.Fatal("the problem stays after the route builds")
	}
}

// A live tile with no job of its own is approved by a server admin deploying
// it from its drawer: the ask is granted on the spot and the route builds.
func TestForwardAuthLiveTileApprovedByAdminDeploy(t *testing.T) {
	t.Parallel()
	w, mon, _ := fwdRig(t)
	if strings.Contains(w.proxyHosts(t), "mon.acme.dev") {
		t.Fatal("route served before approval")
	}
	j, err := w.orch.Deploy(WithActor(context.Background(), "adm", ""), mon.ID)
	must(t, err)
	if j = w.wait(t, j.ID); j.State != job.Done {
		t.Fatalf("admin deploy = %s %q", j.State, j.Error)
	}
	if g, _ := w.orch.HostGrant(context.Background(), w.stack); !slices.Equal(g.Lines, []string{fwdLine}) || g.ApprovedBy != "adm" {
		t.Fatalf("grant = %+v", g)
	}
	if !strings.Contains(w.proxyHosts(t), "mon.acme.dev") {
		t.Fatal("route not built after the admin's deploy")
	}
}

// fwdDNS is one world's resolver for forward auth hosts, handed to the deploy
// flow (Flow.FwdLookup) so parallel tests share no global. It counts lookups.
type fwdDNS struct {
	mu    sync.Mutex
	ans   map[string][]netip.Addr
	calls map[string]int
}

func (d *fwdDNS) set(host string, ips ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ans == nil {
		d.ans, d.calls = map[string][]netip.Addr{}, map[string]int{}
	}
	d.ans[host] = nil
	for _, ip := range ips {
		d.ans[host] = append(d.ans[host], netip.MustParseAddr(ip))
	}
}

func (d *fwdDNS) lookup(_ context.Context, host string) []netip.Addr {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls[host]++
	return slices.Clone(d.ans[host])
}

func (d *fwdDNS) n(host string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls[host]
}

// dnsRig is widenRig with a fake resolver, and a ctx that carries it for the
// calls the test makes itself (a domain attach checks its URL under that ctx).
func dnsRig(t *testing.T) (*world, *fwdDNS, Tile, context.Context) {
	t.Helper()
	dns := &fwdDNS{}
	dns.set("auth.lan")
	w := newWorld(t, withSetup(func(o *Orchestrator) { o.deploy.FwdLookup = dns.lookup }))
	ctx := domain.WithFwdLookup(context.Background(), dns.lookup)
	now := time.Now()
	must(t, w.st.Users.Create(ctx, store.User{ID: "adm", Email: "a@b.c", Name: "A", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}))
	w.fake.RunID = "c1"
	w.fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}}}
	return w, dns, w.tile(t, "mon", false), ctx
}

func (w *world) fwdDomain(t *testing.T, ctx context.Context, tl Tile, host, url string) Domain {
	t.Helper()
	d, err := w.orch.AttachDomain(ctx, tl.ID, DomainSpec{Host: host, Extras: DomainExtras{ForwardAuth: &ForwardAuth{URL: url}}})
	must(t, err)
	return d
}

// deployApprove deploys tl, expects it to park on ask, approves and waits.
func (w *world) deployApprove(t *testing.T, tl Tile, ask string) {
	t.Helper()
	ctx := context.Background()
	j, err := w.orch.Deploy(ctx, tl.ID)
	must(t, err)
	if j = w.waiting(t, j.ID); j.State != job.Waiting || j.WaitingParam == nil || *j.WaitingParam != "elevated access: "+ask {
		t.Fatalf("deploy = %s %v %q, want parked on %s", j.State, j.WaitingParam, j.Error, ask)
	}
	g, err := w.orch.HostGrant(ctx, w.stack)
	must(t, err)
	if _, err = w.orch.ApproveHostGrant(ctx, w.stack, "adm", g.Pending, nil); err != nil {
		t.Fatal(err)
	}
	if j = w.wait(t, j.ID); j.State != job.Done {
		t.Fatalf("approved deploy = %s %q", j.State, j.Error)
	}
}

func (w *world) fwdLines(t *testing.T) []string {
	t.Helper()
	g, err := w.orch.HostGrant(context.Background(), w.stack)
	must(t, err)
	return slices.DeleteFunc(g.Lines, func(l string) bool { return !strings.Contains(l, "fwdauth:") })
}

// A changed private answer of an approved host is never followed: the proxy
// keeps the approved address, the deploy parks asking for the new one, and
// approving swaps the pin so only the new line is left.
func TestForwardAuthChangedAnswerAsksAndKeepsOld(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	dns.set("auth.lan", "192.168.1.103")
	w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
	w.deployApprove(t, mon, "mon fwdauth:auth.lan@192.168.1.103:9091")

	dns.set("auth.lan", "192.168.1.104")
	if cfg := w.proxyHosts(t); !strings.Contains(cfg, "192.168.1.103:9091") || strings.Contains(cfg, "192.168.1.104") {
		t.Fatalf("the proxy did not keep the approved address: %s", cfg)
	}
	w.deployApprove(t, mon, "mon fwdauth:auth.lan@192.168.1.104:9091")
	if got := w.fwdLines(t); !slices.Equal(got, []string{"mon fwdauth:auth.lan@192.168.1.104:9091"}) {
		t.Fatalf("grant after the swap = %v", got)
	}
	if cfg := w.proxyHosts(t); !strings.Contains(cfg, "192.168.1.104:9091") || strings.Contains(cfg, "192.168.1.103") {
		t.Fatalf("the proxy did not move to the new approval: %s", cfg)
	}
}

// A public answer asks for nothing, and an approved address wins over a later
// public answer with no lookup of the build deciding otherwise.
func TestForwardAuthPublicAndApprovedWin(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	dns.set("auth.lan", "8.8.8.8")
	w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
	j, err := w.orch.Deploy(ctx, mon.ID)
	must(t, err)
	if j = w.wait(t, j.ID); j.State != job.Done {
		t.Fatalf("deploy to a public host = %s %q", j.State, j.Error)
	}
	if len(w.fwdLines(t)) != 0 || !strings.Contains(w.proxyHosts(t), "8.8.8.8:9091") {
		t.Fatal("a public host must ask for nothing and be served")
	}

	dns.set("auth.lan", "192.168.1.103")
	w.deployApprove(t, mon, "mon fwdauth:auth.lan@192.168.1.103:9091")
	dns.set("auth.lan", "8.8.8.8")
	j, err = w.orch.Deploy(ctx, mon.ID)
	must(t, err)
	if j = w.wait(t, j.ID); j.State != job.Done {
		t.Fatalf("deploy after the host went public = %s %q", j.State, j.Error)
	}
	if cfg := w.proxyHosts(t); !strings.Contains(cfg, "192.168.1.103:9091") || strings.Contains(cfg, "8.8.8.8") {
		t.Fatalf("approved address not kept: %s", cfg)
	}
}

// Revoking the approval drops the route at once.
func TestForwardAuthRevokeDropsRoute(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	dns.set("auth.lan", "192.168.1.103")
	w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
	w.deployApprove(t, mon, "mon fwdauth:auth.lan@192.168.1.103:9091")
	if !strings.Contains(w.proxyHosts(t), "mon.acme.dev") {
		t.Fatal("route missing after approval")
	}
	must(t, w.orch.RevokeHostGrant(ctx, w.stack, "mon", "adm"))
	if strings.Contains(w.proxyHosts(t), "mon.acme.dev") {
		t.Fatal("route still served after the revoke")
	}
}

// Granting and cutting a grant never look the host up, so a domain edit or a
// promote while DNS is down keeps the line; a changed port still cuts it.
func TestForwardAuthLineSurvivesDNSTrouble(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	dns.set("auth.lan", "192.168.1.103")
	d := w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
	w.deployApprove(t, mon, "mon fwdauth:auth.lan@192.168.1.103:9091")

	dns.set("auth.lan")
	before := dns.n("auth.lan")
	must(t, w.orch.retainGrant(ctx, mon, true))
	if dns.n("auth.lan") != before || len(w.fwdLines(t)) != 1 {
		t.Fatalf("retainGrant looked up %d times or cut the line: %v", dns.n("auth.lan")-before, w.fwdLines(t))
	}
	_, err := w.orch.UpdateDomain(ctx, d.ID, DomainSpec{Host: "mon.acme.dev", Extras: DomainExtras{
		ForwardAuth: &ForwardAuth{URL: "http://auth.lan:9091/verify", CopyHeaders: []string{"X-User"}}}})
	must(t, err)
	if len(w.fwdLines(t)) != 1 {
		t.Fatalf("a domain edit with DNS down cut the line: %v", w.fwdLines(t))
	}

	dns.set("auth.lan", "192.168.1.103")
	_, err = w.orch.UpdateDomain(ctx, d.ID, DomainSpec{Host: "mon.acme.dev", Extras: DomainExtras{
		ForwardAuth: &ForwardAuth{URL: "http://auth.lan:9092/verify"}}})
	must(t, err)
	if len(w.fwdLines(t)) != 0 {
		t.Fatalf("a changed port kept the old line: %v", w.fwdLines(t))
	}
}

// Many domains and tiles on one forward auth URL cost one lookup per build.
func TestForwardAuthOneLookupPerBuild(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	dns.set("auth.lan", "8.8.8.8")
	web := w.tile(t, "web", true)
	for i, tl := range []Tile{mon, mon, web, web} {
		w.fwdDomain(t, ctx, tl, []string{"a", "b", "c", "d"}[i]+".acme.dev", "http://auth.lan:9091/verify")
	}
	before := dns.n("auth.lan")
	w.proxyHosts(t)
	if got := dns.n("auth.lan") - before; got != 1 {
		t.Fatalf("one build looked auth.lan up %d times", got)
	}
}

// A PR env never gets LAN access: its private forward auth route is left out
// and the problem says why.
func TestForwardAuthPREnvLeftOut(t *testing.T) {
	t.Parallel()
	w, dns, _, ctx := dnsRig(t)
	dns.set("auth.lan", "192.168.1.103")
	pr := w.newEnv(t, "pr1", environment.Ephemeral)
	tl, err := w.orch.CreateTile(ctx, Tile{StackID: w.stack, EnvironmentID: pr, Name: "mon", Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80})
	must(t, err)
	w.fwdDomain(t, ctx, tl, "pr.acme.dev", "http://auth.lan:9091/verify")
	if strings.Contains(w.proxyHosts(t), "pr.acme.dev") {
		t.Fatal("a PR env served a private forward auth host")
	}
	ps, err := w.orch.Problems(ctx)
	must(t, err)
	if i := slices.IndexFunc(ps, func(p Problem) bool { return p.Key == "route."+tl.ID }); i < 0 || !strings.Contains(ps[i].Message, "preview environment") {
		t.Fatalf("problems = %+v", ps)
	}
}

// planFile plans a stack file (tiles yaml under base) into env.
func (w *world) planFile(t *testing.T, env, tiles string) *promote.Plan {
	t.Helper()
	ctx := context.Background()
	st, err := w.st.Stacks.Get(ctx, w.stack)
	must(t, err)
	st.ConfigRepo, st.ConfigBranch = "https://github.com/acme/shop", "main"
	must(t, w.st.Stacks.Update(ctx, st))
	w.setPromoteConfig(func(context.Context, store.Stack, string, io.Writer) ([]byte, promote.Fetcher, error) {
		return []byte("version: 1\nstack: shop\nladder: [dev, pr2]\nhead: main\nbase:\n  tiles:\n" + tiles), nil, nil
	})
	rel, err := w.orch.releases.Create(ctx, w.stack, "test", []release.Pin{{Slug: release.ConfigSlug, Repo: st.ConfigRepo, CommitSHA: "c1"}})
	must(t, err)
	p, err := w.orch.PlanPromote(ctx, nil, env, rel.ID)
	must(t, err)
	return p.Plan
}

func fwdTile(url string) string {
	return "    mon:\n      type: image\n      image: nginx:1\n      port: 80\n      domains:\n        - host: mon.acme.dev\n          proxy:\n            forward_auth:\n              url: " + url + "\n"
}

// At plan time a private forward auth host asks for a pinned line, a name of
// the same org asks for nothing, a URL the build would refuse blocks the plan,
// and a PR env warns that the domain will not be served.
func TestForwardAuthPlan(t *testing.T) {
	t.Parallel()
	w, dns, _, _ := dnsRig(t)
	dns.set("other.lan", "192.168.1.103")
	dns.set("c-auth", "10.0.0.7")
	w.tile(t, "auth", true) // its container is named c-auth, a tile of the same org

	p := w.planFile(t, w.env, fwdTile("http://other.lan:9091/verify"))
	if !strings.Contains(strings.Join(p.Blockers, "\n"), "mon fwdauth:other.lan@192.168.1.103:9091") {
		t.Fatalf("blockers = %v", p.Blockers)
	}
	p = w.planFile(t, w.env, fwdTile("http://c-auth:9091/verify"))
	if strings.Contains(strings.Join(p.Blockers, "\n"), "fwdauth") {
		t.Fatalf("a same-org name asked for approval: %v", p.Blockers)
	}
	p = w.planFile(t, w.env, fwdTile("ftp://other.lan/verify"))
	if j := strings.Join(p.Blockers, "\n"); !strings.Contains(j, "tile mon") || !strings.Contains(j, "mon.acme.dev") {
		t.Fatalf("a bad forward auth URL did not block with tile and host: %v", p.Blockers)
	}
	p = w.planFile(t, w.newEnv(t, "pr2", environment.Ephemeral), fwdTile("http://other.lan:9091/verify"))
	if j := strings.Join(p.Warnings, "\n"); !strings.Contains(j, "tile mon") || !strings.Contains(j, "mon.acme.dev") || !strings.Contains(j, "preview") {
		t.Fatalf("warnings = %v blockers = %v", p.Warnings, p.Blockers)
	}
	if strings.Contains(strings.Join(p.Blockers, "\n"), "fwdauth") {
		t.Fatalf("a PR env asked for approval: %v", p.Blockers)
	}
}

// An old approval of a same-org container name (the plan once asked for it)
// never wins over the name: the proxy dials by name and nothing is watched.
func TestForwardAuthSameOrgNameBeatsApproval(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	w.tile(t, "auth", true) // container c-auth
	dns.set("c-auth", "10.0.0.7")
	w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://c-auth:9091/verify")
	g := hostgrant.Set{Lines: []string{"mon fwdauth:c-auth@10.0.0.7:9091"}}
	if _, err := w.orch.hostgrant.Approve(ctx, w.stack, "adm", g); err != nil {
		t.Fatal(err)
	}
	if cfg := w.proxyHosts(t); !strings.Contains(cfg, "c-auth:9091") || strings.Contains(cfg, "10.0.0.7") {
		t.Fatalf("the proxy did not dial by name: %s", cfg)
	}
	cs, err := w.orch.deploy.FwdChecks(ctx)
	must(t, err)
	if len(cs) != 0 {
		t.Fatalf("same-org host is watched: %+v", cs)
	}
}

// A renamed tile loses its approval in the proxy at once, also when a tile of
// the old slug in another env still holds the line.
func TestForwardAuthRenameDropsRouteWhenLineStays(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	dns.set("auth.lan", "192.168.1.103")
	w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
	w.deployApprove(t, mon, "mon fwdauth:auth.lan@192.168.1.103:9091")
	live, err := w.orch.CreateTile(ctx, Tile{StackID: w.stack, EnvironmentID: w.newEnv(t, "live", environment.Static), Name: "mon", Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80})
	must(t, err)
	w.fwdDomain(t, ctx, live, "live.acme.dev", "http://auth.lan:9091/verify")
	_, _, err = w.orch.RenameTile(ctx, mon.ID, "other")
	must(t, err)
	if len(w.fwdLines(t)) != 1 {
		t.Fatalf("the other env's line was cut: %v", w.fwdLines(t))
	}
	// the record is written by a proxy build: no build after the rename, no reason
	if why, ok := w.orch.domApply.leftWhy(mon.ID); !ok || !strings.Contains(why, "needs a server admin's approval") {
		t.Fatalf("the renamed tile is still served: %q %v", why, ok)
	}
	if _, ok := w.orch.domApply.leftWhy(live.ID); ok {
		t.Fatal("the other env's tile was left out")
	}
}
