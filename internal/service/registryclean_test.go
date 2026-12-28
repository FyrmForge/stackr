package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/image"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/registry"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// fakeRegistry answers the slice of the registry API the sweep uses: catalog,
// tags, manifest HEAD by tag and manifest DELETE by digest. onDelete sees
// every delete.
type fakeRegistry struct {
	mu       sync.Mutex
	tags     map[string]map[string]string // repo -> tag -> digest
	onDelete func()
}

func (f *fakeRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := strings.TrimPrefix(r.URL.Path, "/v2/")
	switch {
	case p == "_catalog":
		var repos []string
		for repo := range f.tags {
			repos = append(repos, repo)
		}
		sort.Strings(repos)
		_ = json.NewEncoder(w).Encode(map[string]any{"repositories": repos})
	case strings.HasSuffix(p, "/tags/list"):
		repo := strings.TrimSuffix(p, "/tags/list")
		var tags []string
		for tag := range f.tags[repo] {
			tags = append(tags, tag)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"tags": tags})
	case strings.Contains(p, "/manifests/"):
		repo, ref, _ := strings.Cut(p, "/manifests/")
		switch r.Method {
		case http.MethodDelete:
			if f.onDelete != nil {
				f.onDelete()
			}
			for tag, d := range f.tags[repo] {
				if d == ref {
					delete(f.tags[repo], tag)
				}
			}
			w.WriteHeader(http.StatusAccepted)
		default:
			d, ok := f.tags[repo][ref]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Docker-Content-Digest", d)
		}
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeRegistry) has(repo, tag string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.tags[repo][tag]
	return ok
}

// The sweep keeps the newest registry_keep per repo and what an env uses (a
// built image its release pins, an imported one a tile names); of stackr's own
// images, the tags the code runs, the running stackr tag and its 2 newest
// others, deletes the
// rest with its rows while the gate is shut, runs the garbage collect and
// opens the gate; the result is kept and in the security log.
func TestRegistrySweep(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	const web, pg = "acme/shop/web", "acme/docker.io/library/postgres"
	fr := &fakeRegistry{tags: map[string]map[string]string{
		web:                    {"b1": "sha256:b1", "b2": "sha256:b2", "b3": "sha256:b3", "b4": "sha256:b4"},
		"stackr.system/alpine": {"3": "sha256:s3", "2": "sha256:s2"},
		"stackr.system/stackr": {"v1": "sha256:k1", "v2": "sha256:k2", "v3": "sha256:k3", "v4": "sha256:k4", "v5": "sha256:k5"},
		"stackr.system/other":  {"x": "sha256:x"},
		pg:                     {"14": "sha256:p14", "15": "sha256:p15", "16": "sha256:p16", "latest": "sha256:p16"},
	}}
	srv := httptest.NewServer(fr)
	defer srv.Close()
	w.orch.regs.WithBase(srv.URL)
	fr.onDelete = func() {
		if !w.orch.regs.Gate().Closed() {
			t.Error("a version was deleted with the gate open")
		}
	}

	// Rows, oldest first; each version 100 bytes.
	t0 := time.Now().Add(-time.Hour)
	org := w.org
	add := func(repo, tag, digest string, i int) {
		must(t, w.orch.regs.Record(ctx, store.RegistryImage{
			OrgID: &org, Repo: repo, Tag: tag, Digest: digest, Source: registry.SourceBuilt,
			Size: 100, CreatedAt: t0.Add(time.Duration(i) * time.Minute),
		}))
	}
	for i, tag := range []string{"b1", "b2", "b3", "b4"} {
		add(web, tag, "sha256:"+tag, i)
	}
	for i, tag := range []string{"14", "15", "16"} {
		add(pg, tag, "sha256:p"+tag, i)
	}
	// stackr image versions, v5 newest; the controller runs v3 (rolled back).
	for i, tag := range []string{"v1", "v2", "v3", "v4", "v5"} {
		must(t, w.orch.regs.Record(ctx, store.RegistryImage{
			Repo: "stackr.system/stackr", Tag: tag, Digest: "sha256:k" + tag[1:], Source: registry.SourceSystem,
			Size: 100, CreatedAt: t0.Add(time.Duration(i) * time.Minute),
		}))
	}
	w.fake.Details = map[string]docker.Detail{installspec.ProxyName: {Image: "ghcr.io/fyrmforge/stackr:v3"}}
	// b1 is what the env's release pins (its ref in the registry), 15 what a tile names.
	im, err := w.orch.images.Built(ctx, image.ClusterRegistry+web+":b1", "sha256:unrelated")
	must(t, err)
	rel := w.release(t, im.ID)
	e, err := w.st.Environments.Get(ctx, w.env)
	must(t, err)
	e.ReleaseID = &rel
	must(t, w.st.Environments.Update(ctx, e))
	_, err = w.orch.CreateTile(ctx, Tile{
		StackID: w.stack, EnvironmentID: w.env, Name: "db", Kind: "image", ImageRef: "postgres:15", ContainerPort: 5432,
	})
	must(t, err)
	must(t, w.orch.SetSetting(ctx, "registry_keep", "1"))
	w.fake.ExecOut = "512\t/var/lib/registry\n"

	j, err := w.orch.CleanRegistryNow(ctx, "u1")
	must(t, err)
	if done := w.wait(t, j.ID); done.State != job.Done {
		t.Fatalf("job = %s: %s", done.State, done.Error)
	}

	for _, c := range []struct {
		repo, tag string
		want      bool
	}{
		{web, "b1", true}, {web, "b2", false}, {web, "b3", false}, {web, "b4", true},
		{"stackr.system/alpine", "3", true}, {"stackr.system/alpine", "2", false}, {"stackr.system/other", "x", true},
		{"stackr.system/stackr", "v1", false}, {"stackr.system/stackr", "v2", false}, {"stackr.system/stackr", "v3", true},
		{"stackr.system/stackr", "v4", true}, {"stackr.system/stackr", "v5", true}, {pg, "14", false}, {pg, "15", true}, {pg, "16", true}, {pg, "latest", true},
	} {
		if got := fr.has(c.repo, c.tag); got != c.want {
			t.Errorf("%s:%s present = %v, want %v", c.repo, c.tag, got, c.want)
		}
	}
	rows, err := w.st.RegistryImages.ListAll(ctx)
	must(t, err)
	if len(rows) != 7 { // b1, b4, 15, 16, v3, v4, v5
		t.Errorf("rows left = %d: %+v", len(rows), rows)
	}
	if w.orch.regs.Gate().Closed() {
		t.Error("gate still shut after the sweep")
	}
	var gc bool
	for _, c := range w.fake.Calls() {
		gc = gc || (c.Method == "Exec" && strings.Contains(c.String(), "garbage-collect, --delete-untagged"))
	}
	if !gc {
		t.Errorf("no garbage collect run: %v", w.fake.Calls())
	}
	res, ok := storedClean(t, w)
	if !ok || res.Deleted != 6 || !res.Manual || len(res.Errors) != 0 || !res.Measured {
		t.Errorf("result = %+v, %v", res, ok)
	}
	evs, err := w.orch.SecurityLog(ctx, SecurityFilter{Action: securitylog.RegistryClean})
	if err != nil || len(evs) != 1 || evs[0].ActorID != "u1" || !strings.Contains(evs[0].Detail, "6 versions deleted") {
		t.Errorf("security log = %+v, %v", evs, err)
	}
}

// A garbage collect that fails still opens the gate and is reported.
func TestRegistrySweepFailureOpensGate(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	srv := httptest.NewServer(&fakeRegistry{tags: map[string]map[string]string{}})
	defer srv.Close()
	w.orch.regs.WithBase(srv.URL)
	w.fake.Err = map[string]error{"Exec": context.DeadlineExceeded}

	j, err := w.orch.CleanRegistryNow(ctx, "")
	must(t, err)
	if done := w.wait(t, j.ID); done.State != job.Failed {
		t.Fatalf("job = %s", done.State)
	}
	if w.orch.regs.Gate().Closed() {
		t.Error("gate shut after a failed sweep")
	}
	if res, ok := storedClean(t, w); !ok || len(res.Errors) == 0 {
		t.Errorf("result = %+v, %v", res, ok)
	}
}

// storedClean is the sweep's result as the settings row keeps it.
func storedClean(t *testing.T, w *world) (RegistryClean, bool) {
	t.Helper()
	v, ok, err := w.st.Settings.Get(context.Background(), "registry.clean.last")
	must(t, err)
	var res RegistryClean
	if ok {
		must(t, json.Unmarshal([]byte(v), &res))
	}
	return res, ok
}

// reopenPanel restarts the panel on the same data dir, as a reboot does.
func reopenPanel(t *testing.T, w *world) *Orchestrator {
	t.Helper()
	must(t, w.orch.Close())
	dir := w.orch.cfg.DataDir
	o, err := New(Config{DataDir: dir, SecretsKey: testKey, Conntrack: dir + "/nf_conntrack"},
		WithDocker(w.fake), WithVIP(vipStub{}),
		WithProxy(func(context.Context, json.RawMessage) error { return nil }))
	must(t, err)
	t.Cleanup(func() { _ = o.Close() })
	return o
}

// The newest result, good or failed, shows on the registry page after a panel
// restart.
func TestRegistryCleanStatusSurvivesRestart(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		execErr error
	}{
		{"ok", nil},
		{"failed", context.DeadlineExceeded},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			ctx := context.Background()
			srv := httptest.NewServer(&fakeRegistry{tags: map[string]map[string]string{}})
			defer srv.Close()
			w.orch.regs.WithBase(srv.URL)
			w.fake.ExecOut = "512\t/var/lib/registry\n"
			if c.execErr != nil {
				w.fake.Err = map[string]error{"Exec": c.execErr}
			}
			j, err := w.orch.CleanRegistryNow(ctx, "u1")
			must(t, err)
			w.wait(t, j.ID)

			o := reopenPanel(t, w)
			o.regs.WithBase(srv.URL)
			v, err := o.RegistryOverview(ctx)
			must(t, err)
			if v.Last == nil {
				t.Fatal("last clean not shown after restart")
			}
			if failed := c.execErr != nil; failed != (len(v.Last.Errors) > 0) {
				t.Errorf("last clean = %+v, want failed %v", v.Last, failed)
			}
		})
	}
}

// A row that cannot be parsed shows as not known; the overview still loads.
func TestRegistryCleanBrokenRowKeepsOverview(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	must(t, w.st.Settings.Set(ctx, "registry.clean.last", "{not json"))
	v, err := w.orch.RegistryOverview(ctx)
	if err != nil {
		t.Fatalf("overview failed: %v", err)
	}
	if v.Last != nil {
		t.Errorf("last clean = %+v, want not known", v.Last)
	}
}

// Roll back must find its image in the registry: the sweep keeps the env's
// current release and the one it ran before, even when no promote job names
// that one (a redeploy's or a re-pin's release), and deletes older ones.
func TestRegistrySweepKeepsPreviousRelease(t *testing.T) {
	t.Parallel()
	const web = "acme/shop/web"
	for _, c := range []struct {
		name     string
		promoted int // 1-based release a done promote job targeted, 0 none
		keep     []string
	}{
		{"redeploys only", 0, []string{"b4", "b5"}},
		{"promoted then redeployed", 3, []string{"b3", "b4", "b5"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			ctx := context.Background()
			fr := &fakeRegistry{tags: map[string]map[string]string{web: {}}}
			srv := httptest.NewServer(fr)
			defer srv.Close()
			w.orch.regs.WithBase(srv.URL)
			var rels []string
			for i, tag := range []string{"b1", "b2", "b3", "b4", "b5"} {
				fr.tags[web][tag] = "sha256:" + tag
				must(t, w.orch.regs.Record(ctx, store.RegistryImage{
					OrgID: &w.org, Repo: web, Tag: tag, Digest: "sha256:" + tag, Source: registry.SourceBuilt,
					Size: 100, CreatedAt: time.Now().Add(time.Duration(i-10) * time.Minute),
				}))
				im, err := w.orch.images.Built(ctx, image.ClusterRegistry+web+":"+tag, "sha256:local-"+tag)
				must(t, err)
				rels = append(rels, w.release(t, im.ID))
			}
			if c.promoted > 0 {
				w.job(t, w.env, rels[c.promoted-1], "done", time.Hour)
			}
			e, err := w.st.Environments.Get(ctx, w.env)
			must(t, err)
			e.ReleaseID = &rels[4]
			must(t, w.st.Environments.Update(ctx, e))
			must(t, w.orch.SetSetting(ctx, "registry_keep", "1"))

			j, err := w.orch.CleanRegistryNow(ctx, "u1")
			must(t, err)
			if done := w.wait(t, j.ID); done.State != job.Done {
				t.Fatalf("job = %s: %s", done.State, done.Error)
			}
			for _, tag := range []string{"b1", "b2", "b3", "b4", "b5"} {
				if want := slices.Contains(c.keep, tag); fr.has(web, tag) != want {
					t.Errorf("%s present = %v, want %v", tag, !want, want)
				}
			}
		})
	}
}
