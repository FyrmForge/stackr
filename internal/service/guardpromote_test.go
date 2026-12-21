package service

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// A stack file row that names a public ingress for a private address is an
// impact line the approver confirms, not a refusal: the plan names the
// address, the promote asks for the code of exactly that list, a push or an
// image watch never opens it, and a list that grew since is asked again.
func TestStackFileOpeningAPrivateSiteIsAConfirmedImpact(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	w.fake.RunID = "c1"
	w.fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}}}
	w.fake.Digests = map[string]string{"nginx:1": "sha256:n1"}
	tl := w.promoteTile(t, "mon", "    mon:\n      image: nginx:1\n      port: 80\n")
	row := func(id, host string) {
		must(t, w.st.Domains.Create(ctx, store.Domain{ID: id, TileID: tl.ID, Host: host, Path: "/" + strings.SplitN(host, ".", 2)[0], HTTPS: true, ProxyJSON: "{}", TileIngress: "tailscale", CreatedAt: time.Now()}))
	}
	row("a", "app.example.org")
	file := func(sha string, hosts ...string) string {
		st, err := w.st.Stacks.Get(ctx, w.stack)
		must(t, err)
		w.setPromoteConfig(func(context.Context, store.Stack, string, io.Writer) ([]byte, promote.Fetcher, error) {
			y := "version: 1\nstack: shop\nladder: [dev]\nhead: main\nbase:\n  tiles:\n    mon:\n      image: nginx:1\n      port: 80\n      domains:\n"
			for _, h := range hosts {
				y += "        - host: " + h + "\n          path: /" + strings.SplitN(h, ".", 2)[0] + "\n          tile_ingress: direct\n"
			}
			return []byte(y), nil, nil
		})
		rel, err := w.orch.releases.Create(ctx, w.stack, "test", []release.Pin{{Slug: release.ConfigSlug, Repo: st.ConfigRepo, CommitSHA: sha}})
		must(t, err)
		return rel.ID
	}
	rel := file("c2", "app.example.org")
	pp, err := w.orch.PlanPromote(ctx, nil, w.env, rel)
	must(t, err)
	if pp.Plan.Blocked() {
		t.Fatalf("an opening is an impact, not a blocker: %v", pp.Plan.Blockers)
	}
	if got := strings.Join(pp.Plan.Opens, ","); got != "app.example.org" || pp.Plan.OpensCode == "" {
		t.Fatalf("opens = %q code %q", got, pp.Plan.OpensCode)
	}
	var impact string
	for _, c := range pp.Plan.Changes {
		impact += c.Impact
	}
	if !strings.Contains(impact, "this private site becomes public: app.example.org") {
		t.Errorf("impact = %q", impact)
	}
	private := func() bool {
		ds, err := w.st.Domains.ListByTile(ctx, tl.ID)
		must(t, err)
		for _, d := range ds {
			if d.Host == "app.example.org" {
				return d.TileIngress == "tailscale"
			}
		}
		t.Fatal("the row is gone")
		return false
	}
	var cn *ConfirmNeeded
	if _, err := w.orch.Promote(ctx, nil, w.env, rel); !errors.As(err, &cn) || len(cn.Flips) != 1 || cn.Flips[0].Host != "app.example.org" {
		t.Fatalf("promote without the code: %v", err)
	}
	if _, err := w.orch.PromoteTicked(ctx, nil, w.env, rel, nil, "00000000"); !errors.As(err, &cn) {
		t.Fatalf("promote with a wrong code: %v", err)
	}
	// a push's or an image watch's promote carries no code and never opens it
	j, err := w.orch.enqueuePromote(ctx, w.env, rel, true, false)
	must(t, err)
	if j = w.wait(t, j.ID); j.State != job.Failed || !strings.Contains(j.Error, "app.example.org would become public") || !private() {
		t.Fatalf("auto promote = %s %q, private %v", j.State, j.Error, private())
	}
	// the set grows after the code was handed out: the job refuses the old code
	rel2 := file("c3", "app.example.org", "api.example.org")
	row("b", "api.example.org")
	if j, err = w.orch.enqueuePromoteJob(ctx, promoteJob{EnvID: w.env, ReleaseID: rel2, MayPlace: true, Opens: pp.Plan.OpensCode}); err != nil {
		t.Fatal(err)
	}
	if j = w.wait(t, j.ID); j.State != job.Failed || !strings.Contains(j.Error, "changed since the plan") || !private() {
		t.Fatalf("stale code = %s %q, private %v", j.State, j.Error, private())
	}
	pp2, err := w.orch.PlanPromote(ctx, nil, w.env, rel2)
	must(t, err)
	if len(pp2.Plan.Opens) != 2 || pp2.Plan.OpensCode == pp.Plan.OpensCode {
		t.Fatalf("grown plan: %v %s", pp2.Plan.Opens, pp2.Plan.OpensCode)
	}
	if j, err = w.orch.PromoteTicked(ctx, nil, w.env, rel2, nil, pp2.Plan.OpensCode); err != nil {
		t.Fatal(err)
	}
	if j = w.wait(t, j.ID); j.State != job.Done || private() {
		t.Fatalf("confirmed promote = %s %q, private %v", j.State, j.Error, private())
	}
}

// A stack file that changes a row's host is one row out and one in, but the
// site is the same: a private name that leaves for a public one is an opening
// the plan names, as a hand edit of the host would be. A new path beside the
// old one is a new site, not a move.
func TestStackFileHostChangeOpeningAPrivateSiteIsNamed(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	w.fake.RunID = "c1"
	w.fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}}}
	w.fake.Digests = map[string]string{"nginx:1": "sha256:n1"}
	tl := w.promoteTile(t, "mon", "    mon:\n      image: nginx:1\n      port: 80\n")
	must(t, w.st.Domains.Create(ctx, store.Domain{ID: "a", TileID: tl.ID, Host: "app.example.org", Path: "/app", HTTPS: true, ProxyJSON: "{}", TileIngress: "tailscale", CreatedAt: time.Now()}))
	plan := func(sha string, rows ...[2]string) *Plan {
		st, err := w.st.Stacks.Get(ctx, w.stack)
		must(t, err)
		w.setPromoteConfig(func(context.Context, store.Stack, string, io.Writer) ([]byte, promote.Fetcher, error) {
			y := "version: 1\nstack: shop\nladder: [dev]\nhead: main\nbase:\n  tiles:\n    mon:\n      image: nginx:1\n      port: 80\n      domains:\n"
			for _, r := range rows {
				y += "        - host: " + r[0] + "\n          path: " + r[1] + "\n"
				if r[0] == "app.example.org" {
					y += "          tile_ingress: tailscale\n"
				}
			}
			return []byte(y), nil, nil
		})
		rel, err := w.orch.releases.Create(ctx, w.stack, "test", []release.Pin{{Slug: release.ConfigSlug, Repo: st.ConfigRepo, CommitSHA: sha}})
		must(t, err)
		pp, err := w.orch.PlanPromote(ctx, nil, w.env, rel.ID)
		must(t, err)
		return pp.Plan
	}
	moved := plan("c2", [2]string{"new.example.org", "/app"})
	if got := strings.Join(moved.Opens, ","); got != "new.example.org" || moved.OpensCode == "" {
		t.Errorf("a host change: opens = %q code %q, want new.example.org named", got, moved.OpensCode)
	}
	beside := plan("c3", [2]string{"app.example.org", "/app"}, [2]string{"new.example.org", "/other"})
	if len(beside.Opens) != 0 {
		t.Errorf("a new site beside the old one: opens = %v, want none", beside.Opens)
	}
}

// A stack file host written with a trailing dot is the same host: it cannot
// take a path on a host another org holds.
func TestStackFileHostWithATrailingDotIsNotAnotherOrgsToTake(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	w.fake.RunID = "c1"
	w.fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}}}
	w.fake.Digests = map[string]string{"nginx:1": "sha256:n1"}
	w.promoteTile(t, "mon", "    mon:\n      image: nginx:1\n      port: 80\n")
	og := uuid.NewString()
	must(t, w.st.Orgs.Create(ctx, store.Org{ID: og, Name: "beta", Slug: "beta", EnvColors: "{}", Settings: "{}", CreatedAt: time.Now()}))
	st, err := w.orch.CreateStack(ctx, og, "theirs", "")
	must(t, err)
	en, err := w.orch.CreateEnv(ctx, st.ID, "dev", EnvSpec{Type: "static", FromKind: "branch", FromBranch: "main"})
	must(t, err)
	ot, err := w.orch.CreateTile(ctx, Tile{StackID: st.ID, EnvironmentID: en.ID, Name: "web", Kind: "image", ImageRef: "nginx:1", ContainerPort: 80})
	must(t, err)
	must(t, w.st.Domains.Create(ctx, store.Domain{ID: "theirs", TileID: ot.ID, Host: "docs.example.org", Path: "/", HTTPS: true, ProxyJSON: "{}", CreatedAt: time.Now()}))
	mine, err := w.st.Stacks.Get(ctx, w.stack)
	must(t, err)
	w.setPromoteConfig(func(context.Context, store.Stack, string, io.Writer) ([]byte, promote.Fetcher, error) {
		return []byte("version: 1\nstack: shop\nladder: [dev]\nhead: main\nbase:\n  tiles:\n    mon:\n      image: nginx:1\n      port: 80\n      domains:\n        - host: docs.example.org.\n          path: /login\n"), nil, nil
	})
	rel, err := w.orch.releases.Create(ctx, w.stack, "test", []release.Pin{{Slug: release.ConfigSlug, Repo: mine.ConfigRepo, CommitSHA: "c9"}})
	must(t, err)
	pp, err := w.orch.PlanPromote(ctx, nil, w.env, rel.ID)
	must(t, err)
	if !pp.Plan.Blocked() || !strings.Contains(strings.Join(pp.Plan.Blockers, "\n"), "another organization") {
		t.Errorf("blockers = %v, want the other org's host named", pp.Plan.Blockers)
	}
}
