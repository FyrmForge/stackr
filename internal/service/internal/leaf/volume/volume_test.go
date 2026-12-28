package volume_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

var (
	ctx = context.Background()
	env = volume.Scope{Kind: "env", ID: "e1"}
)

// Orphaning keeps row and data; declaring the same slug re-adopts the same
// volume; another scope gets its own.
func TestOrphanReadopt(t *testing.T) {
	st := servicetest.Store(t)
	l := volume.New(st.Volumes, dockerfake.New())

	v, adopted, err := l.Declare(ctx, env, "pgdata", nil)
	if err != nil || adopted {
		t.Fatalf("declare = %+v, %v, %v", v, adopted, err)
	}
	if _, _, err := l.Declare(ctx, env, "Bad Name", nil); !isInvalid(err) {
		t.Errorf("bad slug = %v", err)
	}
	o, err := l.Orphan(ctx, v)
	if err != nil || o.OrphanedAt == nil {
		t.Fatalf("orphan = %+v, %v", o, err)
	}
	first := *o.OrphanedAt
	if o, _ = l.Orphan(ctx, o); !o.OrphanedAt.Equal(first) {
		t.Error("orphaning twice moved the retention clock")
	}

	if exp, _ := l.Expired(ctx, 30*24*time.Hour, time.Now()); len(exp) != 0 {
		t.Errorf("fresh orphan expired: %v", exp)
	}
	if exp, _ := l.Expired(ctx, 30*24*time.Hour, time.Now().Add(31*24*time.Hour)); len(exp) != 1 {
		t.Errorf("old orphan not expired: %v", exp)
	}

	back, adopted, err := l.Declare(ctx, env, "pgdata", nil)
	if err != nil || !adopted || back.ID != v.ID || back.Name != v.Name || back.OrphanedAt != nil {
		t.Fatalf("re-adopt = %+v, %v, %v", back, adopted, err)
	}
	other, _, _ := l.Declare(ctx, volume.Scope{Kind: "env", ID: "e2"}, "pgdata", nil)
	if other.ID == v.ID {
		t.Error("another env adopted this env's volume")
	}
}

func TestDeleteAndHoldsData(t *testing.T) {
	st := servicetest.Store(t)
	fake := dockerfake.New()
	l := volume.New(st.Volumes, fake)
	v, _, _ := l.Declare(ctx, env, "data", nil)
	if name, err := l.Ensure(ctx, v); err != nil || name != v.Name {
		t.Fatalf("ensure = %s, %v", name, err)
	}

	for _, c := range []struct {
		size int64
		err  error
		want bool
	}{
		{0, nil, false},
		{10, nil, true},
		{-1, nil, true},
		{0, errors.New("daemon down"), true},
		{0, docker.ErrNotFound, false},
	} {
		fake.Volumes = []docker.VolumeInfo{{Name: v.Name, SizeBytes: c.size}}
		fake.Err = map[string]error{"InspectVolume": c.err}
		if got := l.HoldsData(ctx, v); got != c.want {
			t.Errorf("size %d err %v: HoldsData = %v", c.size, c.err, got)
		}
	}

	if err := l.Delete(ctx, v, []string{"db"}); !isConflict(err) {
		t.Errorf("delete while mounted = %v", err)
	}
	fake.Err = map[string]error{"RemoveVolume": errors.New("in use")}
	if err := l.Delete(ctx, v, nil); err == nil {
		t.Error("docker refusal ignored")
	}
	if _, err := l.Get(ctx, v.ID); err != nil {
		t.Error("row gone although docker kept the volume")
	}
	fake.Err = nil
	if err := l.Delete(ctx, v, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Get(ctx, v.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("row after delete: %v", err)
	}
}

func isInvalid(err error) bool {
	_, ok := errs.IsInvalid(err)
	return ok
}

func isConflict(err error) bool {
	_, ok := errs.IsConflict(err)
	return ok
}

// Wipe sends an empty tar through the restore container and keeps the row;
// Restore un-orphans.
func TestWipeAndRestore(t *testing.T) {
	st := servicetest.Store(t)
	fake := dockerfake.New()
	l := volume.New(st.Volumes, fake)
	v, _, _ := l.Declare(ctx, env, "data", nil)
	if err := l.Wipe(ctx, v); err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(fake.Untarred))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(zr)
	if len(b) != 1024 || len(bytes.Trim(b, "\x00")) != 0 {
		t.Errorf("wipe archive = %d bytes, want 1024 zero bytes", len(b))
	}
	if _, err := l.Get(ctx, v.ID); err != nil {
		t.Errorf("row after wipe = %v", err)
	}

	o, _ := l.Orphan(ctx, v)
	back, err := l.Restore(ctx, o)
	if err != nil || back.OrphanedAt != nil {
		t.Fatalf("restore = %+v, %v", back, err)
	}
	if got, _ := l.Get(ctx, v.ID); got.OrphanedAt != nil {
		t.Error("restore did not reach the row")
	}
	if err := volume.CheckDetached([]string{"api"}); err == nil {
		t.Error("a mounted volume passed CheckDetached")
	}
}

func TestOldCopy(t *testing.T) {
	past, hold := time.Now().Add(-time.Hour), time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	id := "abcd1234-0000-0000-0000-000000000000"
	for name, c := range map[string]struct {
		v    store.Volume
		want bool
	}{
		"not orphaned":  {store.Volume{ID: id, Slug: "data-abcd1234"}, false},
		"held":          {store.Volume{ID: id, Slug: "data", OrphanedAt: &hold}, true},
		"released":      {store.Volume{ID: id, Slug: "data-abcd1234", OrphanedAt: &past}, true},
		"stack removal": {store.Volume{ID: id, Slug: "data", OrphanedAt: &past}, false},
		"short id":      {store.Volume{ID: "x", Slug: "data-x", OrphanedAt: &past}, false},
	} {
		if got := volume.OldCopy(c.v); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// nodeRecorder notes which node each volume removal was sent to.
type nodeRecorder struct {
	*dockerfake.Fake
	removedOn []string
}

func (r *nodeRecorder) RemoveVolume(ctx context.Context, name string) error {
	node, _ := docker.NodeFrom(ctx)
	r.removedOn = append(r.removedOn, node)
	return r.Fake.RemoveVolume(ctx, name)
}

// A kept volume is only taken back on the server that holds it.
func TestKeptVolumeOnAnotherServerIsRefused(t *testing.T) {
	st := servicetest.Store(t)
	here := "a"
	l := volume.New(st.Volumes, dockerfake.New()).
		WithNode(func(context.Context, string, string) (string, error) { return here, nil })
	v, _, err := l.Declare(ctx, env, "data", nil)
	if err != nil {
		t.Fatal(err)
	}
	o, err := l.Orphan(ctx, v)
	if err != nil {
		t.Fatal(err)
	}
	o.NodeID = "b"
	if err := st.Volumes.Update(ctx, o); err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.Declare(ctx, env, "data", nil); !isConflict(err) {
		t.Errorf("declare = %v", err)
	}
	if _, err := l.Restore(ctx, o); !isConflict(err) {
		t.Errorf("restore = %v", err)
	}
	here = "b"
	if _, err := l.Restore(ctx, o); err != nil {
		t.Fatal(err)
	}
	if got, _ := l.Get(ctx, v.ID); got.OrphanedAt != nil || got.NodeID != "" {
		t.Errorf("taken back = %+v", got)
	}
}

// DeleteOrphan removes on the server the row names now, not the one it named
// when the caller read it.
func TestDeleteOrphanUsesTheServerReadUnderTheLock(t *testing.T) {
	st := servicetest.Store(t)
	fake := &nodeRecorder{Fake: dockerfake.New()}
	l := volume.New(st.Volumes, fake).
		WithNode(func(context.Context, string, string) (string, error) { return "a", nil })
	v, _, err := l.Declare(ctx, env, "data", nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := l.Orphan(ctx, v)
	if err != nil {
		t.Fatal(err)
	}
	moved := snap
	moved.NodeID = "b"
	if err := st.Volumes.Update(ctx, moved); err != nil {
		t.Fatal(err)
	}
	if _, err := l.DeleteOrphan(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(fake.removedOn, []string{"b"}) {
		t.Errorf("removed on %v, want b", fake.removedOn)
	}
}

// Unknown is a read that failed or a size Docker cannot tell: it is neither
// empty nor data, and HoldsData counts it as data.
func TestReadContentsThreeWay(t *testing.T) {
	st := servicetest.Store(t)
	fake := dockerfake.New()
	l := volume.New(st.Volumes, fake)
	v, _, _ := l.Declare(ctx, env, "data", nil)
	if _, err := l.Ensure(ctx, v); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		size int64
		err  error
		want volume.Contents
	}{
		{0, nil, volume.ContentsEmpty},
		{10, nil, volume.ContentsData},
		{-1, nil, volume.ContentsUnknown},
		{0, errors.New("daemon down"), volume.ContentsUnknown},
		{0, docker.ErrNotFound, volume.ContentsEmpty},
	} {
		fake.Volumes = []docker.VolumeInfo{{Name: v.Name, SizeBytes: c.size}}
		fake.Err = map[string]error{"InspectVolume": c.err}
		got, err := l.ReadContents(ctx, v)
		if got != c.want || l.HoldsData(ctx, v) != (c.want != volume.ContentsEmpty) || (got == volume.ContentsUnknown) != (err != nil) {
			t.Errorf("size %d err %v: ReadContents = %v, %v", c.size, c.err, got, err)
		}
	}
}

// The env changes server between the check and the write of a take back: the
// write is refused, or the volume would follow the env and come back empty.
func TestTakeBackRefusedWhenTheNodeChangedMeanwhile(t *testing.T) {
	for name, pinned := range map[string]bool{"not yet pinned": false, "pinned to the old server": true} {
		t.Run(name, func(t *testing.T) {
			st := servicetest.Store(t)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now().UTC()
			must(st.Orgs.Create(ctx, store.Org{ID: "o1", Name: "o", Slug: "o", EnvColors: "{}", Settings: "{}", CreatedAt: now}))
			must(st.Stacks.Create(ctx, store.Stack{ID: "s1", OrgID: "o1", Name: "s", Slug: "s", Settings: "{}", CreatedAt: now}))
			must(st.Environments.Create(ctx, store.Environment{
				ID: env.ID, StackID: "s1", NodeID: "a", Name: "e", Slug: "e", Type: "static",
				Settings: "{}", Network: "n", FromKind: "branch", FromBranch: "main", CreatedAt: now,
			}))
			race := false
			rebuild := func() {
				if race {
					race = false
					must(st.Volumes.PinKept(ctx, env.ID, "a"))
					must(st.Environments.SetNode(ctx, env.ID, "b"))
				}
			}
			l := volume.New(st.Volumes, dockerfake.New()).
				WithNode(func(context.Context, string, string) (string, error) {
					if pinned {
						defer rebuild() // after the answer: the check still sees "a"
					}
					return "a", nil
				}).
				WithMoving(func(context.Context, string) (bool, error) {
					if !pinned {
						rebuild()
					}
					return false, nil
				})
			v, _, err := l.Declare(ctx, env, "data", nil)
			must(err)
			o, err := l.Orphan(ctx, v)
			must(err)
			if pinned {
				o.NodeID = "a"
				must(st.Volumes.Update(ctx, o))
			}
			race = true
			if _, _, err := l.Declare(ctx, env, "data", nil); !isConflict(err) {
				t.Errorf("declare = %v, want a conflict", err)
			}
			if got, err := l.Get(ctx, v.ID); err != nil || got.OrphanedAt == nil || got.NodeID != "a" {
				t.Errorf("row = %+v, %v; want still kept on a", got, err)
			}
		})
	}
}
