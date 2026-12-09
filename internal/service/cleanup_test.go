package service

import (
	"bytes"
	"context"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/image"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
)

// builtImage is a stackr build on the box, old enough for cleanup to take.
func (w *world) builtImage(t *testing.T, ref string) string {
	t.Helper()
	ctx := context.Background()
	im, err := w.orch.images.Built(ctx, ref, "sha256:"+ref)
	must(t, err)
	aged := time.Now().Add(-2 * image.Grace)
	im.BuiltAt = &aged
	must(t, w.st.Images.Update(ctx, im))
	w.fake.Images = append(w.fake.Images, docker.Image{
		ID: "sha256:" + ref, Tags: []string{ref}, Size: 100,
		Labels: map[string]string{image.LabelBuilt: "true"},
	})
	return im.ID
}

func (w *world) release(t *testing.T, imageID string) string {
	t.Helper()
	r, err := w.orch.releases.Create(context.Background(), w.stack, "test",
		[]release.Pin{{Slug: "web", Repo: "r", ImageID: &imageID}})
	must(t, err)
	return r.ID
}

func (w *world) cleanup(t *testing.T) string {
	t.Helper()
	var log bytes.Buffer
	must(t, w.orch.runCleanup(context.Background(), &jobs.Run{Log: &log}))
	return log.String()
}

func (w *world) refs() []string {
	var out []string
	for _, im := range w.fake.Images {
		out = append(out, im.Tags...)
	}
	return out
}

// job writes a promote job row: the history cleanup reads rollback depth from.
func (w *world) job(t *testing.T, env, rel, state string, age time.Duration) {
	t.Helper()
	must(t, w.st.Jobs.Create(context.Background(), store.Job{
		ID:        uuid.NewString(),
		Kind:      string(kindPromote),
		State:     state,
		ReleaseID: &rel,
		Payload:   `{"env_id":"` + env + `","release_id":"` + rel + `"}`,
		CreatedAt: time.Now().Add(-age),
	}))
}

// The sweep keeps what runs, an env's current release and the newest release
// of a stack; it drops the rest, never an image stackr did not build.
func TestCleanupKeepSet(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	must(t, w.orch.SetSetting(ctx, "cleanup_enabled", "true"))

	w.builtImage(t, "stkr/run:1")
	w.fake.Containers = append(w.fake.Containers, docker.Container{ID: "c1", Image: "stkr/run:1", State: "running"})
	current := w.builtImage(t, "stkr/cur:1") // the env's release, far back in history
	curRel := w.release(t, current)
	e, err := w.st.Environments.Get(ctx, w.env)
	must(t, err)
	e.ReleaseID = &curRel
	must(t, w.st.Environments.Update(ctx, e))
	w.builtImage(t, "stkr/gone:1") // unreferenced
	w.release(t, w.builtImage(t, "stkr/old:1"))
	w.release(t, w.builtImage(t, "stkr/newest:1"))
	w.fake.Images = append(w.fake.Images, docker.Image{ID: "sha256:foreign", Tags: []string{"redis:7"}, Size: 50})

	log := w.cleanup(t)
	have := strings.Join(w.refs(), " ")
	for _, keep := range []string{"stkr/run:1", "stkr/cur:1", "stkr/newest:1", "redis:7"} {
		if !strings.Contains(have, keep) {
			t.Errorf("%s was removed; left: %s", keep, have)
		}
	}
	for _, gone := range []string{"stkr/gone:1", "stkr/old:1"} {
		if strings.Contains(have, gone) {
			t.Errorf("%s kept: %s", gone, have)
		}
	}
	for _, want := range []string{"dangling images on controller: ", "built images: 2 removed, up to 200 B", "build cache on controller: "} {
		if !strings.Contains(log, want) {
			t.Errorf("log misses %q:\n%s", want, log)
		}
	}
}

// A promote parked on host access, or queued behind a lock, targets a release
// that may be far back; its image must survive or the release never deploys.
func TestCleanupKeepsLiveJobRelease(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	must(t, w.orch.SetSetting(context.Background(), "cleanup_enabled", "true"))
	parked := w.release(t, w.builtImage(t, "stkr/parked:1"))
	for i := range rollbackDepth + 1 {
		w.release(t, w.builtImage(t, "stkr/n:"+string(rune('a'+i))))
	}
	w.job(t, w.env, parked, "waiting", time.Hour)
	w.cleanup(t)
	if have := strings.Join(w.refs(), " "); !strings.Contains(have, "stkr/parked:1") {
		t.Errorf("a parked promote's image was removed; left: %s", have)
	}
}

// Rollback depth is the last releases each env was on, not the last of the
// stack, and a release past it loses its Docker image but keeps its pin.
func TestCleanupDepthIsPerEnv(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	must(t, w.orch.SetSetting(ctx, "cleanup_enabled", "true"))
	prod := uuid.NewString()
	must(t, w.st.Environments.Create(ctx, store.Environment{
		NodeID: storetest.Controller(t, w.st).ID,
		ID:     prod, StackID: w.stack, Name: "prod", Slug: "prod", Type: "static", Settings: "{}",
		Network: "p", FromKind: "branch", FromBranch: "main", CreatedAt: time.Now(),
	}))
	var rels []string
	var imgs []string
	for i := range 2 * rollbackDepth {
		ref := "stkr/r:" + string(rune('a'+i))
		imgs = append(imgs, w.builtImage(t, ref))
		rels = append(rels, w.release(t, imgs[i]))
	}
	// dev walked through every release; prod only ever went a, b.
	for i, r := range rels {
		w.job(t, w.env, r, "done", time.Duration(len(rels)-i)*time.Minute)
	}
	w.job(t, prod, rels[0], "done", 2*time.Hour)
	w.job(t, prod, rels[1], "done", time.Hour)
	for env, rel := range map[string]string{w.env: rels[len(rels)-1], prod: rels[1]} {
		e, err := w.st.Environments.Get(ctx, env)
		must(t, err)
		e.ReleaseID = &rel
		must(t, w.st.Environments.Update(ctx, e))
	}
	w.cleanup(t)
	have := strings.Join(w.refs(), " ")
	for _, keep := range []string{"stkr/r:a", "stkr/r:b", "stkr/r:j", "stkr/r:f"} {
		if !strings.Contains(have, keep) {
			t.Errorf("%s was removed; left: %s", keep, have)
		}
	}
	if strings.Contains(have, "stkr/r:c") {
		t.Errorf("a release beyond every env's depth kept: %s", have)
	}
	pins, err := w.orch.releases.Pins(ctx, rels[2])
	must(t, err)
	if pins["web"].ImageID == nil {
		t.Error("a cleaned release lost its image pin")
	}
}

func TestCleanupOffDoesNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	must(t, w.orch.SetSetting(context.Background(), "cleanup_enabled", "false"))
	w.builtImage(t, "stkr/gone:1")
	before := len(w.fake.Calls())
	if log := w.cleanup(t); log != "" {
		t.Errorf("log: %q", log)
	}
	for _, c := range w.fake.Calls()[before:] {
		if strings.HasPrefix(c.Method, "Prune") || c.Method == "BuildCachePrune" || c.Method == "RemoveImage" {
			t.Errorf("cleanup off called %s", c)
		}
	}
	if len(w.refs()) != 1 {
		t.Errorf("images changed: %v", w.refs())
	}
}

// removedImages is every ref the sweep asked Docker to remove.
func (w *world) removedImages() []string {
	var out []string
	for _, c := range w.fake.Calls() {
		if c.Method == "RemoveImage" {
			out = append(out, c.Args[0])
		}
	}
	return out
}

// Stackr's own images of old builds go, under both names and the digest name
// a worker loads them by; the running build and the one before it stay, as
// does an old one a container was made from (by id) and any foreign image.
func TestCleanupOldStackrImages(t *testing.T) {
	t.Parallel()
	w := newWorld(t, withSetup(func(o *Orchestrator) { o.cfg.Version = "v0.8.2" }))
	ctx := context.Background()
	must(t, w.orch.SetSetting(ctx, "cleanup_enabled", "true"))
	srv := httptest.NewServer(&fakeRegistry{tags: map[string]map[string]string{
		stackrRepo: {"0.8.2": "sha256:cur", "0.8.1": "sha256:prev", "0.8.0": "sha256:old"},
	}})
	defer srv.Close()
	w.orch.regs.WithBase(srv.URL)
	must(t, w.st.Settings.Set(ctx, keyPanelPrevVersion, "v0.8.1"))
	w.fake.Details = map[string]docker.Detail{installspec.ProxyName: {Image: installspec.Repo + ":0.8.2"}}

	ghcr, local := installspec.Repo+":", docker.ClusterPrefix+stackrRepo+":"
	w.fake.Images = append(w.fake.Images,
		docker.Image{ID: "sha256:i2", Tags: []string{ghcr + "0.8.2", local + "0.8.2"}, Size: 10},
		docker.Image{ID: "sha256:i2w", Tags: []string{local + "sha256-cur"}, Size: 10},
		docker.Image{ID: "sha256:i1", Tags: []string{ghcr + "0.8.1"}, Size: 10},
		docker.Image{ID: "sha256:i1w", Tags: []string{local + "sha256-prev"}, Size: 10},
		docker.Image{ID: "sha256:i0", Tags: []string{ghcr + "0.8.0", local + "0.8.0"}, Size: 10},
		docker.Image{ID: "sha256:i0w", Tags: []string{local + "sha256-old"}, Size: 10},
		docker.Image{ID: "sha256:i7", Tags: []string{ghcr + "0.7.0"}, Size: 10},
		docker.Image{ID: "sha256:redis", Tags: []string{"redis:7"}, Size: 10},
	)
	// A helper left from 0.7.0, made by image id.
	w.fake.Containers = append(w.fake.Containers, docker.Container{ID: "h", Image: "sha256:i7", ImageID: "sha256:i7", State: "exited"})

	log := w.cleanup(t)
	got := w.removedImages()
	slices.Sort(got)
	want := []string{ghcr + "0.8.0", local + "0.8.0", local + "sha256-old"}
	if !slices.Equal(got, want) {
		t.Errorf("removed %v, want %v\n%s", got, want, log)
	}
	if !strings.Contains(log, "old stackr images on ") || !strings.Contains(log, ": 2 removed") {
		t.Errorf("log: %q", log)
	}
}

// With the running build unknown, no stackr image goes.
func TestCleanupStackrImagesFailClosed(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	must(t, w.orch.SetSetting(ctx, "cleanup_enabled", "true"))
	w.fake.Images = append(w.fake.Images, docker.Image{ID: "sha256:i0", Tags: []string{installspec.Repo + ":0.8.0"}})
	w.fake.Details = map[string]docker.Detail{installspec.ProxyName: {Image: "caddy:2"}}
	w.cleanup(t)
	if got := w.removedImages(); len(got) != 0 {
		t.Errorf("unknown build: removed %v", got)
	}
}

// With a panel upgrade in flight, no stackr image goes.
func TestCleanupStackrImagesUpgradeRunning(t *testing.T) {
	t.Parallel()
	w := newWorld(t, withSetup(func(o *Orchestrator) { o.cfg.Version = "0.8.2" }))
	ctx := context.Background()
	must(t, w.orch.SetSetting(ctx, "cleanup_enabled", "true"))
	w.fake.Images = append(w.fake.Images, docker.Image{ID: "sha256:i0", Tags: []string{installspec.Repo + ":0.8.0"}})
	w.fake.Details = map[string]docker.Detail{installspec.ProxyName: {Image: "caddy:2"}}
	must(t, w.st.Jobs.Create(ctx, store.Job{
		ID: uuid.NewString(), Kind: string(kindUpgrade), State: job.Running, Payload: "{}", CreatedAt: time.Now(),
	}))
	w.cleanup(t)
	if got := w.removedImages(); len(got) != 0 {
		t.Errorf("upgrade running: removed %v", got)
	}
}

// A controller with no proxy container leaves the running build unknown: the
// job still succeeds and no stackr release image goes.
func TestCleanupStackrImagesNoProxyContainer(t *testing.T) {
	t.Parallel()
	w := newWorld(t, withSetup(func(o *Orchestrator) { o.cfg.Version = "0.8.2" }))
	ctx := context.Background()
	must(t, w.orch.SetSetting(ctx, "cleanup_enabled", "true"))
	w.fake.Images = append(w.fake.Images, docker.Image{ID: "sha256:i0", Tags: []string{installspec.Repo + ":0.8.0"}})
	w.fake.Details = map[string]docker.Detail{}
	w.cleanup(t)
	if got := w.removedImages(); len(got) != 0 {
		t.Errorf("no proxy container: removed %v", got)
	}
}

// The nightly build-cache prune names the system builder and one per org from
// the store, never what buildx lists.
func TestCleanupPrunesEveryBuilder(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	want := []string{image.BuilderFor(image.System)}
	orgs, err := w.st.Orgs.List(ctx)
	must(t, err)
	for i, slug := range []string{"pa", "pb"} {
		id := uuid.NewString()
		must(t, w.st.Orgs.Create(ctx, store.Org{
			ID: id, Name: slug, Slug: slug, EnvColors: "{}", Settings: "{}", CreatedAt: time.Now().Add(time.Duration(i)),
		}))
		orgs = append(orgs, store.Org{ID: id})
	}
	for _, o := range orgs {
		want = append(want, image.BuilderFor(o.ID))
	}
	w.cleanup(t)
	var got []string
	for _, c := range w.fake.Calls() {
		if c.Method == "BuildCachePrune" {
			got = append(got, c.Args[0])
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("pruned %v, want %v", got, want)
	}
}
