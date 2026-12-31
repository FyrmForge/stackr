package promote

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	mflow "github.com/FyrmForge/stackr/internal/service/internal/flow/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/credential"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domainres"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/image"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/opmember"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/org"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/params"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/stack"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tier"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
)

var ctx = context.Background()

type vipStub struct{}

func (vipStub) Set(context.Context, string, []string, []string) error {
	return nil
}

func (vipStub) Remove(context.Context, string) error {
	return nil
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type world struct {
	f        *Flow
	s        *store.Store
	fake     *dockerfake.Fake
	st       store.Stack
	dev, prd store.Environment
	files    map[string]string // commit -> stack file
}

// setup: stack "shop" with a two-rung ladder, dev (branch main) under prd
// (from promote). Config reads files[commit].
func setup(t *testing.T) *world {
	s := storetest.Store(t)
	fake := dockerfake.New()
	fake.RunID = "new"
	fake.Details = map[string]docker.Detail{
		"new": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}},
	}
	tiles := tile.New(s.Tiles, fake, vipStub{})
	tiles.Gate = tile.Gate{Poll: time.Millisecond, Grace: 2 * time.Millisecond, Deadline: 30 * time.Millisecond}
	d := &deploy.Flow{
		Tiles:    tiles,
		Envs:     environment.New(s.Environments, fake),
		Stacks:   stack.New(s.Stacks),
		Orgs:     org.New(s.Orgs, s.OrgMembers, s.Invites),
		Volumes:  volume.New(s.Volumes, fake),
		Images:   image.New(s.Images, fake),
		Releases: release.New(s.Releases, s.ReleaseTiles),
		Params:   params.New(s.Params),
		Operated: operated.New(s.OperatedInstances, s.Provisions, s.Bindings, s.KeptSlices, s.OperatedSlots),
		Domains:  domain.New(s.Domains, fake, "proxy"),
		Cred:     credential.New(s.Credentials).For,
		Settings: settings.New(s.Settings, nil),
		Jobs:     job.New(s.Jobs),
		Tiers:    tier.New(s.Tiers),
	}
	d.Engines = &mflow.Flow{
		Tiles:     tiles,
		Instances: d.Operated,
		Volumes:   d.Volumes,
		Envs:      d.Envs,
		Stacks:    d.Stacks,
		Pull:      func(context.Context, string) error { return nil },
		ReadyWait: time.Millisecond,
		ReadyPoll: time.Millisecond,
	}
	w := &world{s: s, fake: fake, files: map[string]string{}}
	w.f = &Flow{
		D:         d,
		Tx:        s.Tx,
		Members:   opmember.New(s.OperatedMembers),
		Resources: domainres.New(s.DomainResources),
		Config: func(_ context.Context, _ store.Stack, commit string, _ io.Writer) ([]byte, Fetcher, error) {
			f, ok := w.files[commit]
			if !ok {
				return nil, nil, errors.New("no such commit")
			}
			return []byte(f), nil, nil
		},
	}
	now := time.Now()
	o := uuid.NewString()
	w.st = store.Stack{
		ID:           uuid.NewString(),
		OrgID:        o,
		Name:         "shop",
		Slug:         "shop",
		Settings:     "{}",
		ConfigRepo:   "https://github.com/acme/shop",
		ConfigBranch: "main",
		CreatedAt:    now,
	}
	must(t, s.Orgs.Create(ctx, store.Org{
		ID:        o,
		Name:      "acme",
		Slug:      "acme",
		EnvColors: "{}",
		Settings:  "{}",
		CreatedAt: now,
	}))
	must(t, s.Stacks.Create(ctx, w.st))
	w.dev = store.Environment{
		ID:         uuid.NewString(),
		StackID:    w.st.ID,
		Name:       "dev",
		Slug:       "dev",
		Type:       "static",
		Settings:   "{}",
		Network:    "n",
		FromKind:   "branch",
		FromBranch: "main",
		Auto:       true,
		CreatedAt:  now,
	}
	w.prd = store.Environment{
		ID:        uuid.NewString(),
		StackID:   w.st.ID,
		Name:      "prd",
		Slug:      "prd",
		Type:      "static",
		Settings:  "{}",
		Network:   "n",
		Position:  1,
		FromKind:  "promote",
		CreatedAt: now,
	}
	must(t, s.Environments.Create(ctx, w.dev))
	must(t, s.Environments.Create(ctx, w.prd))
	return w
}

const shopFile = `
version: 1
stack: shop
ladder: [dev, prd]
head: main
params:
  app:
    dev|prd:
      mode: fast
      key: {type: secret}
volumes:
  data: {}
base:
  tiles:
    api:
      image: nginx:1
      port: 80
      volumes: ["data:/srv"]
      env: {MODE: "${{ params.app.mode }}"}
      domains:
        - host: api.example.com
environments:
  dev:
    color: blue
    tiles:
      api:
        image: nginx:2
  prd: {}
`

func (w *world) release(t *testing.T, commit string, pins ...release.Pin) store.Release {
	if commit != "" {
		pins = append(pins, release.Pin{Slug: release.ConfigSlug, Repo: w.st.ConfigRepo, CommitSHA: commit})
	}
	r, err := w.f.D.Releases.Create(ctx, w.st.ID, "test", pins)
	must(t, err)
	return r
}

func kinds(p *Plan) string {
	var b []string
	for _, c := range p.Changes {
		b = append(b, c.Kind+":"+c.Tile+c.Field+c.New+c.Old)
	}
	return strings.Join(b, " ")
}

func TestGrammar(t *testing.T) {
	r, err := Load([]byte(shopFile), nil, "acme")
	must(t, err)
	dev, prd := r.Envs["dev"], r.Envs["prd"]
	if dev.Tiles["api"].Image != "nginx:2" || prd.Tiles["api"].Image != "nginx:1" || dev.Tiles["api"].Port != 80 {
		t.Errorf("overlay: dev %+v prd %+v", dev.Tiles["api"], prd.Tiles["api"])
	}
	if dev.FromKind != "branch" || dev.FromBranch != "main" || !dev.Auto || prd.FromKind != "promote" {
		t.Errorf("ladder knobs: dev %+v prd %+v", dev, prd)
	}
	if dev.Tiles["api"].Type != tile.Image {
		t.Errorf("type inference: %q", dev.Tiles["api"].Type)
	}

	inc := "version: 1\nbase:\n  tiles:\n    db: {engine: postgres}\n"
	r, err = Load([]byte("version: 1\nstack: s\ninclude: [more.yml]\n"),
		func(string) ([]byte, error) { return []byte(inc), nil }, "acme")
	must(t, err)
	if r.Envs["production"].Tiles["db"].Type != tile.Operated {
		t.Errorf("include: %+v", r.Envs["production"].Tiles)
	}

	for name, bad := range map[string]string{
		"unknown key":    "version: 1\nstack: s\nbase:\n  tiles:\n    a: {image: x, colour: red}\n",
		"secret value":   "version: 1\nstack: s\nparams:\n  a:\n    production:\n      b: {type: secret, value: x}\n",
		"cycle":          "version: 1\nstack: s\nbase:\n  tiles:\n    a: {image: x, depends_on: [b]}\n    b: {image: x, depends_on: [a]}\n",
		"shared":         "version: 1\nstack: s\nshared:\n  db: {engine: postgres}\n",
		"bottom promote": "version: 1\nstack: s\nenvironments:\n  dev: {from: promote}\n",
	} {
		if _, err := Load([]byte(bad), nil, "acme"); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
}

// Dry run and real run agree; after applying, a re-plan is empty.
func TestPlanThenApply(t *testing.T) {
	w := setup(t)
	w.files["c1"] = shopFile
	w.fake.Digests = map[string]string{"nginx:2": "sha256:two"}
	r := w.release(t, "c1")
	p, err := w.f.Plan(ctx, w.dev.ID, r.ID, io.Discard)
	must(t, err)
	if p.Blocked() {
		t.Fatalf("blocked: %v", p.Blockers)
	}
	want := "env:color env:defaults param:app.mode volume:data create:api domain:apiapi.example.com"
	if got := kinds(p); !strings.Contains(got, "create:api") || !strings.Contains(got, "volume:data") ||
		!strings.Contains(got, "param:app.mode") || !strings.Contains(got, "domain:api") {
		t.Errorf("plan = %s\nwant roughly %s", got, want)
	}
	if len(p.Warnings) != 0 || len(p.Gaps) != 1 || p.Gaps[0].Key != "app.key" {
		t.Errorf("warnings = %v, gaps = %+v", p.Warnings, p.Gaps)
	}
	applied, err := w.f.Apply(ctx, w.dev.ID, r.ID, io.Discard, nil)
	must(t, err)
	if kinds(applied) != kinds(p) {
		t.Errorf("apply planned %s, dry run %s", kinds(applied), kinds(p))
	}

	e, err := w.f.D.Envs.Get(ctx, w.dev.ID)
	must(t, err)
	pins, err := w.f.D.Releases.Pins(ctx, *e.ReleaseID)
	must(t, err)
	if pins["api"].Digest != "sha256:two" || pins[release.ConfigSlug].CommitSHA != "c1" {
		t.Errorf("pins after apply = %+v", pins)
	}
	if e.Color != "blue" {
		t.Errorf("color = %q", e.Color)
	}
	// The fake does not keep what apply runs; the tile is up.
	w.running(w.tileIn(t, w.dev, "api"))
	again, err := w.f.Plan(ctx, w.dev.ID, *e.ReleaseID, io.Discard)
	must(t, err)
	if len(again.Changes) != 0 || again.Blocked() {
		t.Errorf("re-plan = %s %v", kinds(again), again.Blockers)
	}

	// Dropping the tile orphans nothing it did not own and removes it.
	w.files["c2"] = strings.Replace(shopFile, "    api:\n      image: nginx:1", "    web:\n      image: nginx:1", 1)
	w.files["c2"] = strings.Replace(
		w.files["c2"],
		"      api:\n        image: nginx:2",
		"      web:\n        image: nginx:2",
		1,
	)
	w.files["c2"] = strings.Replace(w.files["c2"], "api.example.com", "web.example.com", 1)
	r2 := w.release(t, "c2")
	p2, err := w.f.Apply(ctx, w.dev.ID, r2.ID, io.Discard, nil)
	must(t, err)
	if got := kinds(p2); !strings.Contains(got, "delete:api") || !strings.Contains(got, "create:web") {
		t.Errorf("rename plan = %s", got)
	}
}

// B20 + B2: one rule, the same words from the dry run and the refusal;
// an older release may still land (rollback).
func TestLadderRule(t *testing.T) {
	w := setup(t)
	_, err := w.f.D.Tiles.Create(ctx, store.Tile{
		StackID:       w.st.ID,
		EnvironmentID: w.prd.ID,
		Name:          "api",
		Kind:          tile.Image,
		ImageRef:      "nginx:1",
		ContainerPort: 80,
	})
	must(t, err)
	r1 := w.release(t, "", release.Pin{Slug: "api", Repo: "nginx", Digest: "sha256:one"})
	r2 := w.release(t, "", release.Pin{Slug: "api", Repo: "nginx", Digest: "sha256:two"})

	p, err := w.f.Plan(ctx, w.prd.ID, r1.ID, io.Discard)
	must(t, err)
	if !p.Blocked() || !strings.Contains(p.Blockers[0], "runs nothing") {
		t.Errorf("empty dev: %v", p.Blockers)
	}
	_, err = w.f.D.Envs.SetRelease(ctx, w.dev, r1.ID)
	must(t, err)

	p, err = w.f.Plan(ctx, w.prd.ID, r2.ID, io.Discard)
	must(t, err)
	_, applyErr := w.f.Apply(ctx, w.prd.ID, r2.ID, io.Discard, nil)
	if _, ok := errs.IsConflict(applyErr); !ok || !p.Blocked() || applyErr.Error() != strings.Join(p.Blockers, "; ") &&
		!strings.Contains(applyErr.Error(), p.Blockers[0]) {
		t.Errorf("ahead of dev: plan %v, apply %v", p.Blockers, applyErr)
	}

	_, err = w.f.Apply(ctx, w.prd.ID, r1.ID, io.Discard, nil)
	must(t, err)
	_, err = w.f.D.Envs.SetRelease(ctx, w.dev, r2.ID)
	must(t, err)
	_, err = w.f.Apply(ctx, w.prd.ID, r2.ID, io.Discard, nil)
	must(t, err)
	// Rollback: prd back to #1, which dev has long passed.
	p, err = w.f.Apply(ctx, w.prd.ID, r1.ID, io.Discard, nil)
	must(t, err)
	if len(p.Changes) != 1 || p.Changes[0].Kind != "image" {
		t.Errorf("rollback plan = %s", kinds(p))
	}
	got := ""
	for _, sp := range w.fake.Specs {
		if sp.Image != tile.PauseImage {
			got = sp.Image
		}
	}
	if got != "nginx@sha256:one" {
		t.Errorf("rollback ran %q", got)
	}
}

// A release with no stack file lands only on tiles the env has: into an env
// with none of them it is refused, and the env stays on no release.
func TestPromoteIntoEmptyEnvRefused(t *testing.T) {
	w := setup(t)
	r := w.release(t, "", release.Pin{Slug: "api", Repo: "nginx", Digest: "sha256:one"})
	_, err := w.f.D.Envs.SetRelease(ctx, w.dev, r.ID)
	must(t, err)
	p, err := w.f.Plan(ctx, w.prd.ID, r.ID, io.Discard)
	must(t, err)
	want := "prd has none of release #1's tiles; add them first"
	if len(p.Blockers) != 1 || p.Blockers[0] != want {
		t.Errorf("blockers = %v", p.Blockers)
	}
	if _, err := w.f.Apply(ctx, w.prd.ID, r.ID, io.Discard, nil); err == nil {
		t.Error("an empty promote applied")
	}
	got, err := w.f.D.Envs.Get(ctx, w.prd.ID)
	must(t, err)
	if got.ReleaseID != nil {
		t.Errorf("prd marked on release %s", *got.ReleaseID)
	}
}

// DECIDE 140: a rollback of a tile whose tag was edited outside the stack
// file puts the pinned tag back on the row.
func TestRollbackRestoresTheTag(t *testing.T) {
	w := setup(t)
	api, err := w.f.D.Tiles.Create(ctx, store.Tile{
		StackID:       w.st.ID,
		EnvironmentID: w.prd.ID,
		Name:          "api",
		Kind:          tile.Image,
		ImageRef:      "nginx:2",
		ContainerPort: 80,
	})
	must(t, err)
	r1 := w.release(t, "", release.Pin{Slug: "api", Repo: "nginx:1", Digest: "sha256:one"})
	_, err = w.f.D.Envs.SetRelease(ctx, w.dev, r1.ID)
	must(t, err)
	_, err = w.f.Apply(ctx, w.prd.ID, r1.ID, io.Discard, nil)
	must(t, err)
	got, err := w.f.D.Tiles.Get(ctx, api.ID)
	must(t, err)
	if got.ImageRef != "nginx:1" {
		t.Errorf("tile ref = %q, want the pinned nginx:1", got.ImageRef)
	}
}

func TestFileBlockers(t *testing.T) {
	w := setup(t)
	w.files["c1"] = strings.Replace(shopFile, "api.example.com", "${{ params.web.host }}", 1)
	r := w.release(t, "c1")
	p, err := w.f.Plan(ctx, w.dev.ID, r.ID, io.Discard)
	must(t, err)
	if !p.Blocked() || !strings.Contains(strings.Join(p.Blockers, "|"), "params.web.host") {
		t.Errorf("blockers = %v", p.Blockers)
	}
	if _, err := w.f.Apply(ctx, w.dev.ID, r.ID, io.Discard, nil); err == nil {
		t.Error("a blocked promote applied")
	}
	r2 := w.release(t, "nope")
	if p, _ := w.f.Plan(ctx, w.dev.ID, r2.ID, io.Discard); !p.Blocked() {
		t.Error("an unreadable stack file did not block")
	}
}

func TestPushHelpers(t *testing.T) {
	for _, s := range []string{"https://github.com/Acme/Shop.git", "git@github.com:acme/shop.git", "github.com/acme/shop/"} {
		if got := NormalizeRepo(s); got != "github.com/acme/shop" {
			t.Errorf("NormalizeRepo(%q) = %q", s, got)
		}
	}
	cases := []struct {
		watch, changed []string
		want           bool
	}{
		{nil, []string{"x"}, true},
		{[]string{"^api/"}, nil, true},
		{[]string{"^api/"}, []string{"web/a.go"}, false},
		{[]string{"^api/", "!_test\\.go$"}, []string{"api/a_test.go"}, false},
		{[]string{"^api/", "!_test\\.go$"}, []string{"api/a_test.go", "api/a.go"}, true},
		{[]string{"!^docs/"}, []string{"main.go"}, true},
	}
	for _, c := range cases {
		if got := watchMatch(c.watch, c.changed); got != c.want {
			t.Errorf("watchMatch(%v, %v) = %v", c.watch, c.changed, got)
		}
	}
	if !configOnly([]string{DefaultPath}, "") || configOnly(nil, "") || configOnly([]string{DefaultPath, "a"}, "") {
		t.Error("configOnly")
	}
}

func TestPushBuildsAndReleases(t *testing.T) {
	w := setup(t)
	w.files["c9"] = "version: 1\nstack: shop\nladder: [dev, prd]\nhead: main\nbase:\n  tiles:\n    api: {port: 80, watch_paths: [\"^api/\"]}\n"
	var built []string
	w.f.Build = func(ctx context.Context, _ store.Stack, t store.Tile, commit string, _ io.Writer) (string, error) {
		built = append(built, t.Slug+"@"+commit)
		im, err := w.f.D.Images.Built(ctx, "stackr/api:"+commit, "")
		return im.ID, err
	}
	r, auto, err := w.f.Push(
		ctx,
		w.st.ID,
		Event{
			Repo:       "git@github.com:acme/shop.git",
			Branch:     "main",
			Commit:     "c9",
			Message:    "ship api\n\nbody",
			AuthorName: "Ada L", AuthorLogin: "ada",
			// only the stack file: api has no build yet, so it builds anyway
			Changed: []string{DefaultPath},
		},
		io.Discard,
	)
	must(t, err)
	if got, _ := w.f.D.Releases.Get(ctx, r.ID); got.Message != "ship api" {
		t.Errorf("stored message = %q", got.Message)
	}
	if got, _ := w.f.D.Releases.Get(ctx, r.ID); got.AuthorName != "Ada L" || got.AuthorLogin != "ada" {
		t.Errorf("stored author = %q %q", got.AuthorName, got.AuthorLogin)
	}
	if len(built) != 1 || built[0] != "api@c9" || len(auto) != 1 || auto[0].Slug != "dev" {
		t.Fatalf("built %v auto %v", built, auto)
	}
	pins, err := w.f.D.Releases.Pins(ctx, r.ID)
	must(t, err)
	if pins["api"].ImageID == nil || pins[release.ConfigSlug].CommitSHA != "c9" {
		t.Errorf("pins = %+v", pins)
	}
	_, err = w.f.Apply(ctx, w.dev.ID, r.ID, io.Discard, nil)
	must(t, err)
	// dev runs a build of api now: neither a push outside its watch paths
	// nor a stack-file-only one rebuilds it
	for _, changed := range []string{"docs/x", DefaultPath} {
		built = nil
		_, _, err = w.f.Push(
			ctx,
			w.st.ID,
			Event{Repo: "acme/shop", Branch: "main", Commit: "c9", Changed: []string{changed}},
			io.Discard,
		)
		must(t, err)
		if len(built) != 0 {
			t.Errorf("%s: built %v", changed, built)
		}
	}
}

// Step 3b grammar: kind: cron + schedule:, kind: function + trigger:; the
// plan diff names what moved.
func TestNormalizeRepoPort(t *testing.T) {
	a := NormalizeRepo("https://github.stackr.test:8443/Acme/App.git")
	if a != NormalizeRepo("https://github.stackr.test:8443/acme/app") || a == NormalizeRepo("https://github.stackr.test/acme/app") {
		t.Errorf("port spelling: %q", a)
	}
}

func TestPlanShowsRunKinds(t *testing.T) {
	w := setup(t)
	file := func(sched, trigger string) string {
		return "version: 1\nstack: shop\nladder: [dev, prd]\nhead: main\nbase:\n  tiles:\n" +
			"    nightly:\n      kind: cron\n      image: busybox:1\n      schedule: \"" + sched + "\"\n      command: \"true\"\n" +
			"    migrate:\n      kind: function\n      image: busybox:1\n      trigger: " + trigger + "\n"
	}
	w.files["c1"] = file("0 3 * * *", "manual")
	w.fake.Digests = map[string]string{"busybox:1": "sha256:b1"}
	p, err := w.f.Apply(ctx, w.dev.ID, w.release(t, "c1").ID, io.Discard, nil)
	must(t, err)
	if got := kinds(p); !strings.Contains(got, "create:nightly") || !strings.Contains(got, "create:migrate") {
		t.Fatalf("first plan = %s", got)
	}
	n, err := w.f.D.Tiles.GetBySlug(ctx, w.dev.ID, "nightly")
	must(t, err)
	if n.Kind != tile.Cron || n.Schedule != "0 3 * * *" || n.TimeoutMinutes != tile.DefaultTimeout {
		t.Fatalf("cron row = %+v", n)
	}
	w.files["c2"] = file("0 4 * * *", "on_deploy")
	p, err = w.f.Plan(ctx, w.dev.ID, w.release(t, "c2").ID, io.Discard)
	must(t, err)
	got := kinds(p)
	if !strings.Contains(got, "update:nightlyschedule0 4 * * *0 3 * * *") ||
		!strings.Contains(got, "update:migratetriggeron_deploymanual") {
		t.Fatalf("plan = %s, want the schedule and trigger moves", got)
	}
	w.files["c3"] = "version: 1\nstack: shop\nladder: [dev, prd]\nhead: main\nbase:\n  tiles:\n" +
		"    nightly:\n      kind: cron\n      type: service\n      image: busybox:1\n"
	p, err = w.f.Plan(ctx, w.dev.ID, w.release(t, "c3").ID, io.Discard)
	must(t, err)
	if !strings.Contains(strings.Join(p.Blockers, ";"), "kind: cron and type: service disagree") {
		t.Fatalf("kind and type disagreeing = %v", p.Blockers)
	}
}

// A setting change prints old and new; env still prints keys only.
func TestPlanShowsSettingValues(t *testing.T) {
	w := syncWorld(t)
	d := imgTile("nginx:1", 80)
	d.MemLimitMB, d.CPULimit, d.Replicas = 512, 0.5, 2
	d.EnvJSON = `{"A":"topsecret"}`
	w.mk(t, w.dev, "api", d)
	p := imgTile("nginx:1", 80)
	p.MemLimitMB, p.Replicas = 256, 1
	p.EnvJSON = `{"A":"oldsecret"}`
	w.mk(t, w.prd, "api", p)
	got := map[string]Change{}
	for _, c := range w.syncPlan(t).Changes {
		got[c.Field] = c
	}
	if l := got["limits"]; l.Old != "256 MB" || l.New != "512 MB, 0.5 cpus" {
		t.Errorf("limits = %+v", l)
	}
	if r := got["replicas"]; r.Old != "1" || r.New != "2" {
		t.Errorf("replicas = %+v", r)
	}
	if e := got["env"]; e.Old != "" || e.New != "" {
		t.Errorf("env shows values: %+v", e)
	}
}

// autoFile has one tile whose domain is domain (a YAML block under
// "- "), and the stack's domains: when reserve is set.
func autoFile(domain, reserve string) string {
	f := `
version: 1
stack: shop
ladder:
  - dev
  - prd
head: main
base:
  tiles:
    api:
      image: nginx:1
      port: 80
      domains:
        - ` + domain + `
`
	if reserve != "" {
		f += "domains:\n  - " + reserve + "\n"
	}
	return f
}

// resource makes a declared row at level for owner (the stack's org at org
// level) through the leaf.
func (w *world) resource(t *testing.T, level, owner, host string) store.DomainResource {
	t.Helper()
	r, err := w.f.Resources.Create(ctx, domainres.Spec{Level: level, OwnerID: owner, Host: host}, owner, nil)
	must(t, err)
	return r
}

// domainsOf is the plan's domain lines, "tile new" each.
func domainsOf(p *Plan) []string {
	var out []string
	for _, c := range p.Changes {
		if c.Kind == "domain" {
			out = append(out, c.Tile+" "+c.New)
		}
	}
	return out
}

func planOK(t *testing.T, w *world, env store.Environment, rel store.Release) *Plan {
	t.Helper()
	p, err := w.f.Plan(ctx, env.ID, rel.ID, io.Discard)
	must(t, err)
	if p.Blocked() {
		t.Fatalf("blocked: %v", p.Blockers)
	}
	return p
}

// auto: the nearest resource names the tile. Under an org row the name is
// tile.env.stack.<org host>; the default env (the top rung, DECIDE 192)
// drops the env label. The row remembers the resource.
func TestAutoUnderOrgRow(t *testing.T) {
	w := setup(t)
	w.fake.Digests = map[string]string{"nginx:1": "sha256:one"}
	w.resource(t, domainres.Instance, "", "example.com")
	res := w.resource(t, domainres.Org, w.st.OrgID, "acme.io")
	w.files["c1"] = autoFile("auto: true", "")
	r := w.release(t, "c1")

	p := planOK(t, w, w.dev, r)
	if got := domainsOf(p); len(got) != 1 || got[0] != "api api.dev.shop.acme.io" {
		t.Fatalf("dev domains = %v", got)
	}
	_, err := w.f.Apply(ctx, w.dev.ID, r.ID, io.Discard, nil)
	must(t, err)
	api, err := w.f.D.Tiles.GetBySlug(ctx, w.dev.ID, "api")
	must(t, err)
	ds, err := w.f.D.Domains.ListByTile(ctx, api.ID)
	must(t, err)
	if len(ds) != 1 || !ds[0].Auto || ds[0].ResourceID == nil || *ds[0].ResourceID != res.ID {
		t.Errorf("rows = %+v, want one auto row named by %s", ds, res.ID)
	}

	p = planOK(t, w, w.prd, r)
	if got := domainsOf(p); len(got) != 1 || got[0] != "api api.shop.acme.io" {
		t.Errorf("prd domains = %v", got)
	}
}

func TestAutoUnderInstanceRow(t *testing.T) {
	w := setup(t)
	w.resource(t, domainres.Instance, "", "example.com")
	w.files["c1"] = autoFile("auto: true", "")
	p := planOK(t, w, w.dev, w.release(t, "c1"))
	if got := domainsOf(p); len(got) != 1 || got[0] != "api api.dev.shop.acme.example.com" {
		t.Errorf("domains = %v", got)
	}
}

// apex: the tile takes a visible resource's own host; another org's is not
// visible.
func TestApex(t *testing.T) {
	w := setup(t)
	res := w.resource(t, domainres.Org, w.st.OrgID, "acme.io")
	w.files["c1"] = autoFile("apex: acme.io", "")
	r := w.release(t, "c1")
	p := planOK(t, w, w.dev, r)
	if got := domainsOf(p); len(got) != 1 || got[0] != "api acme.io" {
		t.Fatalf("domains = %v", got)
	}
	_, err := w.f.Apply(ctx, w.dev.ID, r.ID, io.Discard, nil)
	must(t, err)
	all, err := w.f.D.Domains.List(ctx)
	must(t, err)
	if len(all) != 1 || all[0].Auto || all[0].ResourceID == nil || *all[0].ResourceID != res.ID {
		t.Errorf("rows = %+v", all)
	}

	must(t, w.s.Orgs.Create(ctx, store.Org{
		ID:        "o2",
		Name:      "globex",
		Slug:      "globex",
		EnvColors: "{}",
		Settings:  "{}",
		CreatedAt: time.Now(),
	}))
	w.resource(t, domainres.Org, "o2", "globex.io")
	w.files["c2"] = autoFile("apex: globex.io", "")
	p, err = w.f.Plan(ctx, w.dev.ID, w.release(t, "c2").ID, io.Discard)
	must(t, err)
	if !strings.Contains(strings.Join(p.Blockers, "|"), `apex "globex.io" is not a domain resource visible to this stack`) {
		t.Errorf("blockers = %v", p.Blockers)
	}
}

// No resource anywhere: auto blocks, with v0's hint. A literal host leading
// with another org's slug blocks too (TestAutoTileNamedLikeAnotherOrg is the
// other side).
func TestDomainBlockers(t *testing.T) {
	w := setup(t)
	w.files["c1"] = autoFile("auto: true", "")
	p, err := w.f.Plan(ctx, w.dev.ID, w.release(t, "c1").ID, io.Discard)
	must(t, err)
	if !strings.Contains(strings.Join(p.Blockers, "|"), "no domain resource is visible to this stack") {
		t.Errorf("blockers = %v", p.Blockers)
	}

	must(t, w.s.Orgs.Create(ctx, store.Org{
		ID:        "o2",
		Name:      "globex",
		Slug:      "globex",
		EnvColors: "{}",
		Settings:  "{}",
		CreatedAt: time.Now(),
	}))
	w.files["c2"] = autoFile("host: globex.example.com", "")
	p, err = w.f.Plan(ctx, w.dev.ID, w.release(t, "c2").ID, io.Discard)
	must(t, err)
	if !strings.Contains(strings.Join(p.Blockers, "|"), "starts with another organization's slug") {
		t.Errorf("blockers = %v", p.Blockers)
	}
}

// A stack file domain on a host an external route holds is a blocker.
func TestDomainOnRouteHostBlocked(t *testing.T) {
	w := setup(t)
	w.f.RouteHeld = func(_ context.Context, h string) (bool, error) { return h == "legacy.example.com", nil }
	w.files["c1"] = autoFile("host: legacy.example.com", "")
	p, err := w.f.Plan(ctx, w.dev.ID, w.release(t, "c1").ID, io.Discard)
	must(t, err)
	if !strings.Contains(strings.Join(p.Blockers, "|"), "legacy.example.com is an external route. Remove it in Server settings, Traffic") {
		t.Errorf("blockers = %v", p.Blockers)
	}
}

// A stack file's own domains: row on an external route's host is a blocker
// too: the tiles named under it would take the route's names.
func TestResourceOnRouteHostBlocked(t *testing.T) {
	w := setup(t)
	w.f.RouteHeld = func(_ context.Context, h string) (bool, error) { return h == "legacy.example.com", nil }
	w.files["c1"] = autoFile("host: shop.io", "host: legacy.example.com")
	p, err := w.f.Plan(ctx, w.dev.ID, w.release(t, "c1").ID, io.Discard)
	must(t, err)
	if !strings.Contains(strings.Join(p.Blockers, "|"), "legacy.example.com is an external route. Remove it in Server settings, Traffic") {
		t.Errorf("blockers = %v", p.Blockers)
	}
}

// An auto host leads with the tile's slug, not a squat: a tile named like
// another org plans clean (its resource already passed the check).
func TestAutoTileNamedLikeAnotherOrg(t *testing.T) {
	w := setup(t)
	w.resource(t, domainres.Instance, "", "example.com")
	must(t, w.s.Orgs.Create(ctx, store.Org{
		ID:        "o2",
		Name:      "api",
		Slug:      "api",
		EnvColors: "{}",
		Settings:  "{}",
		CreatedAt: time.Now(),
	}))
	w.files["c1"] = autoFile("auto: true", "")
	p := planOK(t, w, w.dev, w.release(t, "c1"))
	if got := domainsOf(p); len(got) != 1 || got[0] != "api api.dev.shop.acme.example.com" {
		t.Errorf("domains = %v", got)
	}
}

// The stack's domains: are stack rows: created with the bottom rung (and
// named under in the same promote), updated when the env flag or ACME email
// moves, never deleted by the file.
func TestReservationRows(t *testing.T) {
	w := setup(t)
	w.fake.Digests = map[string]string{"nginx:1": "sha256:one"}
	w.resource(t, domainres.Instance, "", "example.com")
	w.files["c1"] = autoFile("auto: true", "host: shop.io\n    acme_email: ops@shop.io")
	r := w.release(t, "c1")
	p := planOK(t, w, w.dev, r)
	if got := kinds(p); !strings.Contains(got, "stack:domainsshop.io") {
		t.Errorf("plan = %s", got)
	}
	if got := domainsOf(p); len(got) != 1 || got[0] != "api api.dev.shop.io" {
		t.Errorf("domains = %v, want the name under the new row", got)
	}
	applied, err := w.f.Apply(ctx, w.dev.ID, r.ID, io.Discard, nil)
	must(t, err)
	if kinds(applied) != kinds(p) {
		t.Errorf("apply planned %s, dry run %s", kinds(applied), kinds(p))
	}
	row := w.stackRow(t, "shop.io")
	if !row.Declared || row.ACMEEmail != "ops@shop.io" || row.IncludeEnvOnDefault {
		t.Errorf("row = %+v", row)
	}
	all, err := w.f.D.Domains.List(ctx)
	must(t, err)
	if len(all) != 1 || all[0].ResourceID == nil || *all[0].ResourceID != row.ID {
		t.Errorf("domain rows = %+v, want one named by %s", all, row.ID)
	}
	e, err := w.f.D.Envs.Get(ctx, w.dev.ID)
	must(t, err)
	w.running(w.tileIn(t, w.dev, "api"))
	if again := planOK(t, w, e, store.Release{ID: *e.ReleaseID}); len(again.Changes) != 0 {
		t.Errorf("re-plan = %s", kinds(again))
	}

	w.files["c2"] = autoFile("auto: true", "host: shop.io\n    include_env_on_default: true")
	r2 := w.release(t, "c2")
	p = planOK(t, w, w.dev, r2)
	if got := kinds(p); !strings.Contains(got, "stack:domainsshop.io") {
		t.Errorf("plan = %s", got)
	}
	_, err = w.f.Apply(ctx, w.dev.ID, r2.ID, io.Discard, nil)
	must(t, err)
	if row := w.stackRow(t, "shop.io"); row.ACMEEmail != "" || !row.IncludeEnvOnDefault {
		t.Errorf("updated row = %+v", row)
	}

	w.files["c3"] = autoFile("auto: true", "")
	p = planOK(t, w, w.dev, w.release(t, "c3"))
	if strings.Contains(kinds(p), "stack:") {
		t.Errorf("a dropped reservation planned %s", kinds(p))
	}
	w.stackRow(t, "shop.io")
}

func (w *world) stackRow(t *testing.T, host string) store.DomainResource {
	t.Helper()
	all, err := w.f.Resources.ListAll(ctx)
	must(t, err)
	for _, r := range all {
		if r.Host == host && r.StackID != nil && *r.StackID == w.st.ID {
			return r
		}
	}
	t.Fatalf("no stack row %s in %+v", host, all)
	return store.DomainResource{}
}

// v0's grammar: exactly one of host, apex or auto; apex and auto take no
// path or redirect.
func TestDomainGrammar(t *testing.T) {
	r, err := Load([]byte(autoFile("auto: true", "")), nil, "acme")
	must(t, err)
	if d := r.Envs["dev"].Tiles["api"].Domains[0]; !d.Auto || d.Host != "" {
		t.Errorf("auto = %+v", d)
	}
	r, err = Load([]byte(autoFile("apex: shop.io", "")), nil, "acme")
	must(t, err)
	if d := r.Envs["dev"].Tiles["api"].Domains[0]; d.Apex != "shop.io" {
		t.Errorf("apex = %+v", d)
	}
	for domain, want := range map[string]string{
		"path: /x":                                   "exactly one of host, apex or auto",
		"host: a.io\n          auto: true":           "exactly one of host, apex or auto",
		"host: a.io\n          apex: shop.io":        "exactly one of host, apex or auto",
		"apex: shop.io\n          auto: true":        "exactly one of host, apex or auto",
		"auto: true\n          path: /x":             "take no path or redirect",
		"apex: shop.io\n          redirect_to: b.io": "take no path or redirect",
	} {
		_, err := Load([]byte(autoFile(domain, "")), nil, "acme")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", domain, err, want)
		}
	}
}

// A change line never has a double space or a dangling colon, whichever of
// old, new and field is empty.
func TestChangeLine(t *testing.T) {
	for want, c := range map[string]Change{
		"create c -> image":           {Kind: "create", Tile: "c", New: "image"},
		"param app.mode":              {Kind: "param", Field: "app.mode"},
		"volume data":                 {Kind: "volume", New: "data"},
		"orphan old (note)":           {Kind: "orphan", Old: "old", Note: "note"},
		"operated db allow -> +x":     {Kind: "operated", Tile: "db", Field: "allow", New: "+x"},
		"update api env (+A -B)":      {Kind: "update", Tile: "api", Field: "env", Note: "+A -B"},
		"update api port: 80 -> 8080": {Kind: "update", Tile: "api", Field: "port", Old: "80", New: "8080"},
		"delete api":                  {Kind: "delete", Tile: "api"},
	} {
		if got := c.Line(); got != want {
			t.Errorf("Line() = %q, want %q", got, want)
		}
	}
}

// Re-promoting the release an env already runs deploys a tile added since
// that never ran; a stopped tile keeps its containers and is left alone.
func TestRepromoteDeploysNeverRunTile(t *testing.T) {
	w := syncWorld(t)
	api := w.mk(t, w.prd, "api", imgTile("nginx:1", 80))
	w.mk(t, w.prd, "worker", imgTile("nginx:1", 80))
	stopped := w.mk(t, w.prd, "cache", imgTile("nginx:1", 80))
	w.running(api)
	w.fake.Containers = append(w.fake.Containers, docker.Container{
		ID:     "stopped-" + stopped.ID,
		State:  "exited",
		Labels: map[string]string{tile.LabelTile: stopped.ID, tile.LabelRole: "replica"},
	})
	r := w.release(t, "",
		release.Pin{Slug: "api", Repo: "nginx", Digest: "sha256:one"},
		release.Pin{Slug: "worker", Repo: "nginx", Digest: "sha256:one"},
		release.Pin{Slug: "cache", Repo: "nginx", Digest: "sha256:one"})
	_, err := w.f.D.Envs.SetRelease(ctx, w.dev, r.ID)
	must(t, err)
	_, err = w.f.D.Envs.SetRelease(ctx, w.prd, r.ID)
	must(t, err)
	p := planOK(t, w, w.prd, r)
	if got := kinds(p); got != "image:worker" || p.Changes[0].Note != "not deployed yet" {
		t.Errorf("plan = %q %+v, want only the never-run worker", got, p.Changes)
	}
}

// A file that omits the protect pair leaves the live one alone; an explicit
// empty pair clears it; a different value diffs.
func TestPlanProtectPair(t *testing.T) {
	const base = "version: 1\nstack: shop\nladder: [dev, prd]\nhead: main\n"
	const tiles = "base:\n  tiles:\n    api: {image: nginx:1, port: 80}\n"
	w := setup(t)
	w.fake.Digests = map[string]string{"nginx:1": "sha256:one"}
	_, err := w.f.D.Envs.SetSettings(ctx, w.dev, `{"protect":true,"protect_user":"bob","protect_password":"hunter2"}`)
	must(t, err)
	has := func(file string) bool {
		w.files["cp"] = file
		for _, c := range planOK(t, w, w.dev, w.release(t, "cp")).Changes {
			if c.Kind == "env" && c.Field == "defaults" {
				return true
			}
		}
		return false
	}
	keep := "environments:\n  dev:\n    defaults: {protect: true}\n  prd: {from: promote}\n"
	if has(base + tiles + keep) {
		t.Error("omitted pair read as a change")
	}
	if !has(base + tiles + "environments:\n  dev:\n    defaults: {protect: true, protect_user: '', protect_password: ''}\n  prd: {from: promote}\n") {
		t.Error("explicit empty pair did not clear")
	}
	if !has(base + tiles + "environments:\n  dev:\n    defaults: {protect: true, protect_user: bob, protect_password: \"${{ params.a.b }}\"}\n  prd: {from: promote}\n") {
		t.Error("new password did not diff")
	}
}

// env on 5; 6 and 7 wait (7 built on 6); promoting 6 with a repin cuts 8 on
// it, and 9 keeps 7's digest with the repin.
func TestRepinKeepsAWaitingReleaseInFront(t *testing.T) {
	w := setup(t)
	w.fake.Digests = map[string]string{"nginx:1": "sha256:fresh"}
	_, err := w.f.D.Tiles.Create(ctx, store.Tile{
		StackID: w.st.ID, EnvironmentID: w.dev.ID, Name: "api", Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80,
	})
	must(t, err)
	r5 := w.release(t, "")
	_, err = w.f.D.Envs.SetRelease(ctx, w.dev, r5.ID)
	must(t, err)
	line := release.EnvLine(w.dev.ID)
	r6, err := w.f.D.Releases.Derive(ctx, w.st.ID, r5.ID, "push", line, release.Pin{Slug: "api", Repo: "nginx:1"})
	must(t, err)
	r7, err := w.f.D.Releases.Derive(ctx, w.st.ID, r6.ID, "image-watch", line, release.Pin{Slug: "db", Repo: "pg:16", Digest: "sha256:d7"})
	must(t, err)
	_, err = w.f.Apply(ctx, w.dev.ID, r6.ID, io.Discard, nil)
	must(t, err)
	e, err := w.f.D.Envs.Get(ctx, w.dev.ID)
	must(t, err)
	runs, err := w.f.D.Releases.Get(ctx, *e.ReleaseID)
	must(t, err)
	if runs.Number != r7.Number+1 {
		t.Fatalf("env runs #%d, want #%d", runs.Number, r7.Number+1)
	}
	top, err := w.f.D.Releases.Newest(ctx, w.st.ID, runs.ID, line)
	must(t, err)
	pins, err := w.f.D.Releases.Pins(ctx, top)
	must(t, err)
	if top == runs.ID || pins["db"].Digest != "sha256:d7" || pins["api"].Digest != "sha256:fresh" {
		t.Errorf("top %s pins %+v, want 7's digest and the repin", top, pins)
	}
}

// A rollout that fails names the tile and the ones after it, and keeps the
// park errors readable through the wrapper.
func TestPartlyStopped(t *testing.T) {
	err := partly("bazarr", []string{"radarr", "sonarr"}, errors.New("port taken"))
	var st *Stopped
	if !errors.As(err, &st) || st.Tile != "bazarr" || len(st.Pending) != 2 || st.Pending[0] != "radarr" {
		t.Fatalf("err = %#v", err)
	}
	if !strings.Contains(err.Error(), "partly rolled out") || !strings.HasSuffix(err.Error(), "\ndeploy bazarr: port taken") {
		t.Errorf("text = %q", err)
	}
	if _, ok := errs.IsUnset(partly("a", nil, errs.Unset{Param: "x"})); !ok {
		t.Error("a park is lost behind the wrapper")
	}
}

// A clean-only promote is checked on the plan the worker makes right before
// applying: a gap that appears after the click is refused, and nothing is
// applied.
func TestApplyGuardedRefusesLatePlan(t *testing.T) {
	w := setup(t)
	w.files["c1"] = shopFile // plan has a gap (app.key), as when inputs changed since the click
	w.fake.Digests = map[string]string{"nginx:2": "sha256:two"}
	r := w.release(t, "c1")
	refuse := errors.New("needs full review")
	guard := func(p *Plan) error {
		if len(p.Gaps) > 0 {
			return refuse
		}
		return nil
	}
	_, err := w.f.ApplyGuarded(ctx, w.dev.ID, r.ID, nil, guard, io.Discard, nil)
	if !errors.Is(err, refuse) {
		t.Fatalf("err = %v", err)
	}
	e, err := w.f.D.Envs.Get(ctx, w.dev.ID)
	must(t, err)
	if e.ReleaseID != nil {
		t.Errorf("applied despite the guard: %v", *e.ReleaseID)
	}
}
