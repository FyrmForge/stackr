package imagewatch

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/credential"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/image"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/org"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/stack"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
)

var ctx = context.Background()

type vipStub struct{}

func (vipStub) Set(context.Context, string, []string, []string, []string) error {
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

// fakeRegistry answers digests per ref and tags per repo, and counts calls.
type fakeRegistry struct {
	digests map[string]string
	tags    map[string][]string
	fail    map[string]bool
	labels  map[string]string
	reads   []string // refs whose label was read
	calls   []string
}

func (r *fakeRegistry) Digest(_ context.Context, ref, _, _ string) (string, error) {
	r.calls = append(r.calls, "digest "+ref)
	if r.fail[ref] {
		return "", errors.New("503 from registry")
	}
	return r.digests[ref], nil
}

// Label answers the version label per ref ("" = none).
func (r *fakeRegistry) Label(_ context.Context, ref, _, _ string) (string, error) {
	r.reads = append(r.reads, ref)
	ref, _, _ = strings.Cut(ref, "@") // read by digest, answered per tag here
	if r.fail["label "+ref] {
		return "", errors.New("blob 500")
	}
	return r.labels[ref], nil
}

func (r *fakeRegistry) Tags(_ context.Context, ref, _, _ string) ([]string, error) {
	r.calls = append(r.calls, "tags "+ref)
	return r.tags[ref], nil
}

func TestCheck(t *testing.T) {
	s := storetest.Store(t)
	fake := dockerfake.New()
	reg := &fakeRegistry{
		digests: map[string]string{"nginx:1": "sha256:n1", "redis:7.2.0": "sha256:r72"},
		tags:    map[string][]string{"redis": {"7.0.1", "7.2.0", "8.0.0", "7.3.0-rc1", "6.9"}},
		labels:  map[string]string{"nginx:1": "1.27.1"},
		fail:    map[string]bool{"label redis:7.2.0": true},
	}
	f := &Flow{
		Orgs:     org.New(s.Orgs, s.OrgMembers, s.Invites),
		Stacks:   stack.New(s.Stacks),
		Envs:     environment.New(s.Environments, fake),
		Tiles:    tile.New(s.Tiles, fake, vipStub{}),
		Images:   image.New(s.Images, fake),
		Releases: release.New(s.Releases, s.ReleaseTiles),
		Cred:     credential.New(s.Credentials).For,
		Settings: settings.New(s.Settings, nil),
		Digest:   reg.Digest,
		Tags:     reg.Tags,
		Label:    reg.Label,
	}

	now := time.Now()
	o, stID := uuid.NewString(), uuid.NewString()
	must(t, s.Orgs.Create(ctx, store.Org{
		ID:        o,
		Name:      "o",
		Slug:      "o",
		EnvColors: "{}",
		Settings:  "{}",
		CreatedAt: now,
	}))
	must(t, s.Stacks.Create(ctx, store.Stack{
		ID:        stID,
		OrgID:     o,
		Name:      "s",
		Slug:      "s",
		Settings:  "{}",
		CreatedAt: now,
	}))
	dev := store.Environment{
		ID:         uuid.NewString(),
		StackID:    stID,
		Name:       "dev",
		Slug:       "dev",
		Type:       "static",
		Settings:   "{}",
		Network:    "n",
		FromKind:   "branch",
		FromBranch: "main",
		CreatedAt:  now,
	}
	prd := store.Environment{
		ID:        uuid.NewString(),
		StackID:   stID,
		Name:      "prd",
		Slug:      "prd",
		Type:      "static",
		Settings:  "{}",
		Network:   "n",
		Position:  1,
		FromKind:  "promote",
		CreatedAt: now,
	}
	must(t, s.Environments.Create(ctx, dev))
	must(t, s.Environments.Create(ctx, prd))
	mk := func(env, name, ref, update, tag string) {
		_, err := f.Tiles.Create(ctx, store.Tile{
			StackID:       stID,
			EnvironmentID: env,
			Name:          name,
			Kind:          tile.Image,
			ImageRef:      ref,
			UpdatePolicy:  update,
			TagPolicy:     tag,
		})
		must(t, err)
	}
	mk(dev.ID, "api", "nginx:1", "auto", "")
	mk(dev.ID, "web", "nginx:1", "auto", "")               // same image: no second call
	mk(dev.ID, "cache", "redis:7.0.1", "manual", "semver") // mode 2, bare = ^7.0.1
	mk(prd.ID, "api", "nginx:1", "auto", "")               // promote rung: no direct release

	// Round 1: every image moved; one release for dev, none for prd.
	var log strings.Builder
	ups, err := f.Check(ctx, Scope{}, &log)
	must(t, err)
	want := []string{"digest nginx:1", "tags redis", "digest redis:7.2.0"}
	if !slices.Equal(reg.calls, want) {
		t.Errorf("calls = %v, want %v", reg.calls, want)
	}
	if len(ups) != 1 || ups[0].EnvID != dev.ID || ups[0].Auto {
		t.Fatalf("updates = %+v, want one manual update for dev", ups)
	}
	if !strings.Contains(log.String(), "dev: wrote release #1\n") {
		t.Errorf("log = %q, want dev: wrote release #1", log.String())
	}
	pins, err := f.Releases.Pins(ctx, ups[0].ReleaseID)
	must(t, err)
	if pins["api"].Digest != "sha256:n1" || pins["web"].Repo != "nginx:1" || pins["cache"].Digest != "sha256:r72" {
		t.Errorf("pins = %+v", pins)
	}
	if img, _ := f.Images.GetByRef(ctx, "redis:7.0.1"); img.LastTag != "7.2.0" {
		t.Errorf("cached tag = %q", img.LastTag)
	}
	// The version label is read once per image and digest; a failed read is
	// logged and leaves no label.
	if pins["api"].Version != "1.27.1" || pins["cache"].Version != "" {
		t.Errorf("versions = %q, %q", pins["api"].Version, pins["cache"].Version)
	}
	if pins["cache"].VersionErr == "" || pins["api"].VersionErr != "" {
		t.Errorf("pin read outcome kept: cache %q, api %q", pins["cache"].VersionErr, pins["api"].VersionErr)
	}
	if !slices.Equal(reg.reads, []string{"nginx:1@sha256:n1", "redis:7.2.0@sha256:r72"}) || !strings.Contains(log.String(), "version label could not be read") {
		t.Errorf("reads = %v, log = %q", reg.reads, log.String())
	}
	if img, _ := f.Images.GetByRef(ctx, "nginx:1"); img.LastVersion != "1.27.1" {
		t.Errorf("cached version = %q", img.LastVersion)
	}
	// A failed read is kept on the row, a good one leaves none.
	if img, _ := f.Images.GetByRef(ctx, "redis:7.0.1"); img.VersionErr == "" {
		t.Error("failed label read left no version_err")
	}
	if img, _ := f.Images.GetByRef(ctx, "nginx:1"); img.VersionErr != "" {
		t.Errorf("good read has version_err %q", img.VersionErr)
	}

	// Round 2: nothing moved, nothing written.
	if ups, err = f.Check(ctx, Scope{}, io.Discard); err != nil || len(ups) != 0 {
		t.Errorf("unchanged round: %v %+v", err, ups)
	}
	// only the failed read of redis comes round again; nginx's label is cached
	if len(reg.reads) != 3 || reg.reads[2] != "redis:7.2.0@sha256:r72" {
		t.Errorf("reads after round 2 = %v, want only the failed one read again", reg.reads)
	}

	// Round 3: a registry error is never an update and keeps the last answer.
	reg.fail = map[string]bool{"nginx:1": true}
	reg.digests["redis:7.2.0"] = "sha256:r72" // unchanged
	if ups, err = f.Check(ctx, Scope{}, io.Discard); err != nil || len(ups) != 0 {
		t.Errorf("error round: %v %+v", err, ups)
	}
	if img, _ := f.Images.GetByRef(ctx, "nginx:1"); img.LastDigest != "sha256:n1" || img.LastError == "" {
		t.Errorf("after error: %+v", img)
	}

	// the blip is over: the failed label is read again and its error cleared
	if len(reg.reads) != 4 {
		t.Errorf("reads after round 3 = %v, want the failed one read a third time", reg.reads)
	}
	if img, _ := f.Images.GetByRef(ctx, "redis:7.0.1"); img.VersionErr != "" {
		t.Errorf("version_err stuck after a good read: %q", img.VersionErr)
	}

	// Round 4: nginx moves to what dev already runs: no release.
	reg.fail = nil
	reg.digests["nginx:1"] = "sha256:n2"
	cur, err := f.Releases.Create(ctx, stID, "test", []release.Pin{
		{Slug: "api", Repo: "nginx", Digest: "sha256:n2"},
		{Slug: "web", Repo: "nginx", Digest: "sha256:n2"},
	})
	must(t, err)
	dev.ReleaseID = &cur.ID
	must(t, s.Environments.Update(ctx, dev))
	if ups, err = f.Check(ctx, Scope{}, io.Discard); err != nil || len(ups) != 0 {
		t.Errorf("caught-up round: %v %+v", err, ups)
	}
	if img, _ := f.Images.GetByRef(ctx, "nginx:1"); !Chip(img, release.Pin{Digest: "sha256:n1"}) ||
		Chip(img, release.Pin{Digest: "sha256:n2"}) {
		t.Errorf("chip wrong for %+v", img)
	}

	// Round 5: a push release waits (built on what dev runs, line branch:main)
	// and the registry moves: the watch builds on the waiting release, so the
	// new release keeps its config pin and swaps in the new digest.
	waiting, err := f.Releases.Derive(ctx, stID, cur.ID, "push", release.BranchLine("main"),
		release.Pin{Slug: release.ConfigSlug, CommitSHA: "c2"})
	must(t, err)
	reg.digests["nginx:1"] = "sha256:n3"
	if ups, err = f.Check(ctx, Scope{}, io.Discard); err != nil || len(ups) != 1 {
		t.Fatalf("round with a waiting release: %v %+v", err, ups)
	}
	pins, err = f.Releases.Pins(ctx, ups[0].ReleaseID)
	must(t, err)
	if pins[release.ConfigSlug].CommitSHA != "c2" || pins["api"].Digest != "sha256:n3" {
		t.Errorf("pins = %+v, want the waiting config pin and the new digest", pins)
	}
	if got, _ := f.Releases.Get(ctx, ups[0].ReleaseID); got.BuiltOn == nil || *got.BuiltOn != waiting.ID ||
		got.Line == nil || *got.Line != release.EnvLine(dev.ID) {
		t.Errorf("stored base and line = %v %v", got.BuiltOn, got.Line)
	}

	// Timed sweep: the interval gates it.
	if due, _ := f.Due(ctx, now); !due {
		t.Error("first sweep not due")
	}
	if due, _ := f.Due(ctx, now.Add(time.Minute)); due {
		t.Error("due again inside the interval")
	}
}

func TestPick(t *testing.T) {
	tags := []string{"1.2.0", "1.2.5", "1.3.0", "v1.4.0-rc1", "2.0.0", "latest", "1.2"}
	for policy, want := range map[string]string{
		"semver ^1.2": "1.3.0",
		"semver ~1.2": "1.2.5",
		"semver 1":    "1.3.0",
		"semver *":    "2.0.0",
		"~1.2.1":      "1.2.5",
	} {
		if got, err := Pick(policy, "", tags); err != nil || got != want {
			t.Errorf("%s = %q %v, want %q", policy, got, err, want)
		}
	}
	if got, _ := Pick("semver", "1.2.0", tags); got != "1.3.0" {
		t.Errorf("bare semver = %q", got)
	}
	if _, err := Pick("semver ^9", "", tags); err == nil {
		t.Error("no match did not fail")
	}
}

// A cut built on a release the env does not run (a waiting push or watch, or
// one a rollback left ahead) is never auto.
func TestAutoBehindAWaitingRelease(t *testing.T) {
	cases := []struct {
		name    string
		envAuto bool
		waiting string // created_by of the release in between; "" = none
		want    bool
	}{
		{"nothing waits", false, "", true},
		{"push waits, env not auto", false, "push", false},
		{"push waits, env auto", true, "push", false},
		{"watch waits, env auto", true, "image-watch", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := storetest.Store(t)
			fake := dockerfake.New()
			reg := &fakeRegistry{digests: map[string]string{"nginx:1": "sha256:n2"}}
			f := &Flow{
				Orgs:     org.New(s.Orgs, s.OrgMembers, s.Invites),
				Stacks:   stack.New(s.Stacks),
				Envs:     environment.New(s.Environments, fake),
				Tiles:    tile.New(s.Tiles, fake, vipStub{}),
				Images:   image.New(s.Images, fake),
				Releases: release.New(s.Releases, s.ReleaseTiles),
				Cred:     credential.New(s.Credentials).For,
				Settings: settings.New(s.Settings, nil),
				Digest:   reg.Digest,
				Tags:     reg.Tags,
			}
			now := time.Now()
			o, stID := uuid.NewString(), uuid.NewString()
			must(t, s.Orgs.Create(ctx, store.Org{ID: o, Name: "o", Slug: "o", EnvColors: "{}", Settings: "{}", CreatedAt: now}))
			must(t, s.Stacks.Create(ctx, store.Stack{ID: stID, OrgID: o, Name: "s", Slug: "s", Settings: "{}", CreatedAt: now}))
			dev := store.Environment{
				ID: uuid.NewString(), StackID: stID, Name: "dev", Slug: "dev", Type: "static", Settings: "{}",
				Network: "n", FromKind: "branch", FromBranch: "main", Auto: c.envAuto, CreatedAt: now,
			}
			must(t, s.Environments.Create(ctx, dev))
			_, err := f.Tiles.Create(ctx, store.Tile{
				StackID: stID, EnvironmentID: dev.ID, Name: "api", Kind: tile.Image, ImageRef: "nginx:1", UpdatePolicy: "auto",
			})
			must(t, err)
			cur, err := f.Releases.Create(ctx, stID, "test", []release.Pin{{Slug: "api", Repo: "nginx", Digest: "sha256:n1"}})
			must(t, err)
			dev.ReleaseID = &cur.ID
			must(t, s.Environments.Update(ctx, dev))
			if c.waiting != "" {
				_, err = f.Releases.Derive(ctx, stID, cur.ID, c.waiting, release.BranchLine("main"),
					release.Pin{Slug: release.ConfigSlug, CommitSHA: "c2"})
				must(t, err)
			}
			var log strings.Builder
			ups, err := f.Check(ctx, Scope{}, &log)
			must(t, err)
			if len(ups) != 1 || ups[0].Auto != c.want {
				t.Fatalf("updates = %+v, want Auto %v", ups, c.want)
			}
			if held := strings.Contains(log.String(), "does not run; not promoted automatically"); held == c.want {
				t.Errorf("log = %q", log.String())
			}
		})
	}
}

// An image on the panel's own registry is answered from the local hook (no
// HTTP, no credential); any other host still goes over HTTP.
func TestAskOwnRegistry(t *testing.T) {
	s := storetest.Store(t)
	reg := &fakeRegistry{digests: map[string]string{"nginx:1": "sha256:n1"}}
	f := &Flow{
		Images:   image.New(s.Images, dockerfake.New()),
		Settings: settings.New(s.Settings, nil),
		Cred: func(context.Context, string, string) (store.Credential, bool, error) {
			t.Error("credential looked up for the own registry")
			return store.Credential{}, false, nil
		},
		Digest: reg.Digest,
		Tags:   reg.Tags,
		Label:  reg.Label,
		OwnDigest: func(_ context.Context, repo, tag string) (string, error) {
			return "sha256:" + repo + "@" + tag, nil
		},
		OwnTags: func(context.Context, string) ([]string, error) { return []string{"1.0.0", "1.2.0"}, nil },
	}
	must(t, f.Settings.Set(ctx, "panel_domain", "panel.example.com"))

	w := func(ref, policy string) watched {
		return watched{t: store.Tile{ImageRef: ref, TagPolicy: policy}, org: "o"}
	}
	a := f.ask(ctx, w("registry.panel.example.com/acme/shop/api:1.0.0", ""), io.Discard)
	if a.err != nil || a.digest != "sha256:acme/shop/api@1.0.0" {
		t.Errorf("own digest = %+v", a)
	}
	a = f.ask(ctx, w("registry.panel.example.com/acme/shop/api:1.0.0", "semver"), io.Discard)
	if a.err != nil || a.tag != "1.2.0" || a.digest != "sha256:acme/shop/api@1.2.0" {
		t.Errorf("own semver = %+v", a)
	}
	if len(reg.calls) != 0 {
		t.Fatalf("HTTP calls for the own registry: %v", reg.calls)
	}

	f.Cred = func(context.Context, string, string) (store.Credential, bool, error) {
		return store.Credential{}, false, nil
	}
	if a = f.ask(ctx, w("nginx:1", ""), io.Discard); a.err != nil || a.digest != "sha256:n1" || len(reg.calls) != 1 {
		t.Errorf("other host: %+v calls %v", a, reg.calls)
	}
}

// A promote into an env the image is watched for skips the tile this tick:
// no registry ask, nothing recorded. The next tick, with the promote built,
// cuts the release.
func TestCheckWaitsForAPromote(t *testing.T) {
	busy := true
	s := storetest.Store(t)
	fake := dockerfake.New()
	reg := &fakeRegistry{digests: map[string]string{"nginx:1": "sha256:n2"}}
	f := &Flow{
		Orgs:      org.New(s.Orgs, s.OrgMembers, s.Invites),
		Stacks:    stack.New(s.Stacks),
		Envs:      environment.New(s.Environments, fake),
		Tiles:     tile.New(s.Tiles, fake, vipStub{}),
		Images:    image.New(s.Images, fake),
		Releases:  release.New(s.Releases, s.ReleaseTiles),
		Cred:      credential.New(s.Credentials).For,
		Settings:  settings.New(s.Settings, nil),
		Digest:    reg.Digest,
		Tags:      reg.Tags,
		Label:     reg.Label,
		Promoting: func(context.Context, string) (bool, error) { return busy, nil },
	}
	now := time.Now()
	o, stID := uuid.NewString(), uuid.NewString()
	must(t, s.Orgs.Create(ctx, store.Org{ID: o, Name: "o", Slug: "o", EnvColors: "{}", Settings: "{}", CreatedAt: now}))
	must(t, s.Stacks.Create(ctx, store.Stack{ID: stID, OrgID: o, Name: "s", Slug: "s", Settings: "{}", CreatedAt: now}))
	dev := store.Environment{
		ID: uuid.NewString(), StackID: stID, Name: "dev", Slug: "dev", Type: "static", Settings: "{}",
		Network: "n", FromKind: "branch", FromBranch: "main", Auto: true, CreatedAt: now,
	}
	must(t, s.Environments.Create(ctx, dev))
	_, err := f.Tiles.Create(ctx, store.Tile{
		StackID: stID, EnvironmentID: dev.ID, Name: "api", Kind: tile.Image, ImageRef: "nginx:1", UpdatePolicy: "auto",
	})
	must(t, err)
	cur, err := f.Releases.Create(ctx, stID, "test", []release.Pin{{Slug: "api", Repo: "nginx", Digest: "sha256:n1"}})
	must(t, err)
	dev.ReleaseID = &cur.ID
	must(t, s.Environments.Update(ctx, dev))
	var log strings.Builder
	ups, err := f.Check(ctx, Scope{}, &log)
	must(t, err)
	if len(ups) != 0 || !strings.Contains(log.String(), "promote running; image check waits") {
		t.Fatalf("busy: updates %+v log %q", ups, log.String())
	}
	if img, _ := f.Images.GetByRef(ctx, "nginx:1"); img.LastDigest != "" {
		t.Fatalf("the skipped tick recorded %q", img.LastDigest)
	}
	busy = false
	if ups, err = f.Check(ctx, Scope{}, &log); err != nil || len(ups) != 1 {
		t.Fatalf("after the promote landed: updates %+v err %v", ups, err)
	}
}
