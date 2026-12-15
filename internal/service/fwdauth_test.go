package service

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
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
		!strings.Contains(ps[i].Message, "Domain mon.acme.dev is left out") || !strings.Contains(ps[i].Link, "drawer="+mon.ID) {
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
