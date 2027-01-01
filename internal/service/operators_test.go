package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/service/errs"
	lregistry "github.com/FyrmForge/stackr/internal/service/internal/registry"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// opReg is the outside registry the operator verbs read: tag to digest, or
// unreachable when down is set.
type opReg struct {
	mu   sync.Mutex
	tags map[string]string
	down bool
}

func (g *opReg) resolve(_ context.Context, ref, _, _ string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.down {
		return "", errors.New("dial tcp: connection refused")
	}
	d, ok := g.tags[ref]
	if !ok {
		return "", lregistry.ErrNotFound
	}
	return d, nil
}

func (g *opReg) set(ref, digest string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.tags[ref] = digest
}

func opRegWorld(t *testing.T, opts ...Option) (*world, *opReg) {
	t.Helper()
	g := &opReg{tags: map[string]string{}}
	w := newWorld(t, append([]Option{withSetup(func(o *Orchestrator) { o.xinst.resolve = g.resolve })}, opts...)...)
	return w, g
}

func opAdmin() *Principal {
	return &Principal{User: User{ID: "root"}, Access: authz.User{ID: "root", Active: true, Admin: true}}
}

// opTinyYAML is a contract 1 file for the made-up engine tinykv at version.
func opTinyYAML(version string) string {
	return fmt.Sprintf(`contract: 1
name: tinykv
label: TinyKV
description: A small key value store.
version: "%[1]s"
image: docker.io/example/tinykv:%[1]s
port: 6390
env:
  TZ: UTC
volumes:
  - /data
restart: unless-stopped
slices:
  noun: database
  first: 1
  max: 63
actions:
  ready:
    script: |
      exec tinykv-ping
  slice_ensure:
    command:
      - tinykv-op
      - slice-ensure
  slice_drop:
    command:
      - tinykv-op
      - slice-drop
  grant_ensure:
    command:
      - tinykv-op
      - grant-ensure
    secrets: stdin
  grant_drop:
    command:
      - tinykv-op
      - grant-drop
outputs:
  url:
    value: tinykv://{user}:{password}@{host}:{port}/{slot}
`, version)
}

func opCount(t *testing.T, w *world) int {
	t.Helper()
	ops, err := w.st.Operators.List(context.Background())
	must(t, err)
	return len(ops)
}

// opImport reviews and imports the text, with the registry answering digest for
// the tag of version.
func opImport(t *testing.T, w *world, g *opReg, version, digest string) OperatorView {
	t.Helper()
	g.set("docker.io/example/tinykv:"+version, digest)
	rv, err := w.orch.ReviewOperator(context.Background(), OperatorInput{Source: "cli", YAML: opTinyYAML(version)})
	must(t, err)
	v, err := w.orch.ImportOperator(context.Background(), opAdmin(), OperatorImport{
		YAML: rv.YAML, Hash: rv.Hash, Digest: rv.Digest, Source: rv.Source,
	})
	must(t, err)
	return v
}

func TestOperatorReviewThenImport(t *testing.T) {
	t.Parallel()
	w, g := opRegWorld(t)
	ctx := context.Background()
	d := dg("a")
	g.set("docker.io/example/tinykv:1.0.0", d)

	rv, err := w.orch.ReviewOperator(ctx, OperatorInput{Source: "cli", YAML: opTinyYAML("1.0.0")})
	must(t, err)
	if rv.Digest != d || rv.Pinned != "docker.io/example/tinykv@"+d || rv.CurrentRevision != 0 {
		t.Fatalf("review = %+v", rv)
	}
	if rv.Start != nil || rv.Slices.First != 1 || rv.Slices.Last != 63 || rv.Slices.Noun != "database" {
		t.Fatalf("review shape = %+v", rv)
	}
	var grant OperatorRun
	for _, a := range rv.Actions {
		if a.Name == "grant_ensure" {
			grant = a
		}
	}
	if grant.Password != "stdin" || grant.Command == nil {
		t.Fatalf("grant_ensure = %+v", grant)
	}
	if len(rv.Outputs) != 1 || !rv.Outputs[0].Secret {
		t.Fatalf("outputs = %+v", rv.Outputs)
	}
	if n := opCount(t, w); n != 0 {
		t.Fatalf("review stored %d operators", n)
	}

	v, err := w.orch.ImportOperator(ctx, opAdmin(), OperatorImport{YAML: rv.YAML, Hash: rv.Hash, Digest: rv.Digest, Source: rv.Source})
	must(t, err)
	if v.Name != "tinykv" || v.Revision != 1 || v.Version != "1.0.0" {
		t.Fatalf("import = %+v", v)
	}
	det, err := w.orch.Operator(ctx, "tinykv", 0)
	must(t, err)
	if len(det.Revisions) != 1 || det.Revisions[0].Uses != 0 || !det.Revisions[0].Current {
		t.Fatalf("detail = %+v", det)
	}
}

func TestOperatorReviewWarnsOnPasswordInArgv(t *testing.T) {
	t.Parallel()
	w, g := opRegWorld(t)
	g.set("docker.io/example/tinykv:1.0.0", dg("a"))
	text := strings.Replace(opTinyYAML("1.0.0"), "  grant_drop:\n", "  restored:\n    script: tinykv-cli --password \"$PASSWORD\" restore\n  grant_drop:\n", 1)
	rv, err := w.orch.ReviewOperator(context.Background(), OperatorInput{Source: "cli", YAML: text})
	must(t, err)
	if len(rv.Warnings) != 1 || !strings.Contains(rv.Warnings[0], "The action restored puts the password on a command line") {
		t.Fatalf("warnings = %q", rv.Warnings)
	}
}

func TestOperatorReviewLink(t *testing.T) {
	t.Parallel()
	w, g := opRegWorld(t)
	g.set("docker.io/example/tinykv:1.0.0", dg("a"))
	text := opTinyYAML("1.0.0")
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tinykv.yml":
			rw.Header().Set("Content-Type", "text/plain")
			_, _ = rw.Write([]byte(text))
		case "/missing.yml":
			http.NotFound(rw, r)
		case "/page":
			rw.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = rw.Write([]byte("<html><body>Hello</body></html>"))
		case "/guess":
			_, _ = rw.Write([]byte("<!DOCTYPE html><html></html>"))
		default:
			_, _ = rw.Write([]byte(strings.Repeat("a", 64<<10+1)))
		}
	}))
	t.Cleanup(srv.Close)
	ctx := context.Background()

	rv, err := w.orch.ReviewOperator(ctx, OperatorInput{Link: srv.URL + "/tinykv.yml"})
	must(t, err)
	if rv.Source != srv.URL+"/tinykv.yml" || rv.Name != "tinykv" {
		t.Fatalf("review by link = %+v", rv)
	}
	for _, link := range []string{srv.URL + "/missing.yml", srv.URL + "/page", srv.URL + "/guess", srv.URL + "/big", "ftp://example.com/x.yml"} {
		if _, err := w.orch.ReviewOperator(ctx, OperatorInput{Link: link}); err == nil {
			t.Errorf("review of %s took it", link)
		}
	}
	if _, err := w.orch.ReviewOperator(ctx, OperatorInput{Link: srv.URL + "/missing.yml"}); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("404 error = %v", err)
	}
	if _, err := w.orch.ReviewOperator(ctx, OperatorInput{Source: "cli", YAML: text, Link: srv.URL + "/tinykv.yml"}); err == nil {
		t.Errorf("text and link together took it")
	}
}

func TestOperatorBrokenFileStoresNothing(t *testing.T) {
	t.Parallel()
	w, g := opRegWorld(t)
	ctx := context.Background()
	g.set("docker.io/example/tinykv:1.0.0", dg("a"))
	broken := strings.Replace(opTinyYAML("1.0.0"), "contract: 1", "contract: 2", 1)
	if _, err := w.orch.ReviewOperator(ctx, OperatorInput{Source: "cli", YAML: broken}); err == nil {
		t.Fatal("broken file reviewed")
	}
	if _, err := w.orch.ImportOperator(ctx, opAdmin(), OperatorImport{YAML: broken, Hash: "x", Digest: dg("a"), Source: "cli"}); err == nil {
		t.Fatal("broken file imported")
	}
	g.down = true
	if _, err := w.orch.ReviewOperator(ctx, OperatorInput{Source: "cli", YAML: opTinyYAML("1.0.0")}); err == nil {
		t.Fatal("review with the registry down took it")
	}
	if n := opCount(t, w); n != 0 {
		t.Fatalf("stored %d operators", n)
	}
}

func TestOperatorImportRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("hash", func(t *testing.T) {
		w, g := opRegWorld(t)
		g.set("docker.io/example/tinykv:1.0.0", dg("a"))
		rv, err := w.orch.ReviewOperator(ctx, OperatorInput{Source: "cli", YAML: opTinyYAML("1.0.0")})
		must(t, err)
		if _, err := w.orch.ImportOperator(ctx, opAdmin(), OperatorImport{YAML: rv.YAML + "\n", Hash: rv.Hash, Digest: rv.Digest, Source: "cli"}); err == nil {
			t.Fatal("changed text imported")
		}
		if n := opCount(t, w); n != 0 {
			t.Fatalf("stored %d operators", n)
		}
	})

	t.Run("moved tag", func(t *testing.T) {
		w, g := opRegWorld(t)
		g.set("docker.io/example/tinykv:1.0.0", dg("a"))
		rv, err := w.orch.ReviewOperator(ctx, OperatorInput{Source: "cli", YAML: opTinyYAML("1.0.0")})
		must(t, err)
		g.set("docker.io/example/tinykv:1.0.0", dg("b"))
		_, err = w.orch.ImportOperator(ctx, opAdmin(), OperatorImport{YAML: rv.YAML, Hash: rv.Hash, Digest: rv.Digest, Source: rv.Source})
		if _, ok := errs.IsConflict(err); !ok {
			t.Fatalf("moved tag = %v, want a conflict", err)
		}
		if n := opCount(t, w); n != 0 {
			t.Fatalf("stored %d operators", n)
		}
	})

	t.Run("built-in name", func(t *testing.T) {
		w, g := opRegWorld(t)
		g.set("docker.io/example/tinykv:1.0.0", dg("a"))
		text := strings.Replace(opTinyYAML("1.0.0"), "name: tinykv", "name: postgres", 1)
		if _, err := w.orch.ReviewOperator(ctx, OperatorInput{Source: "cli", YAML: text}); err == nil {
			t.Fatal("built-in name reviewed")
		}
	})

	t.Run("same file and update flag", func(t *testing.T) {
		w, g := opRegWorld(t)
		opImport(t, w, g, "1.0.0", dg("a"))
		_, err := w.orch.ReviewOperator(ctx, OperatorInput{Source: "cli", YAML: opTinyYAML("1.0.0")})
		if err == nil || !strings.Contains(err.Error(), "This is the file tinykv already runs.") {
			t.Fatalf("same file review = %v", err)
		}
		text := opTinyYAML("1.0.0")
		_, err = w.orch.ImportOperator(ctx, opAdmin(), OperatorImport{YAML: text, Hash: opHash(text), Digest: dg("a"), Source: "cli", Update: true})
		if err == nil {
			t.Fatal("same file imported as an update")
		}
	})

	t.Run("update of nothing", func(t *testing.T) {
		w, g := opRegWorld(t)
		g.set("docker.io/example/tinykv:1.0.0", dg("a"))
		text := opTinyYAML("1.0.0")
		_, err := w.orch.ImportOperator(ctx, opAdmin(), OperatorImport{YAML: text, Hash: opHash(text), Digest: dg("a"), Source: "cli", Update: true})
		if _, ok := errs.IsConflict(err); !ok || opCount(t, w) != 0 {
			t.Fatalf("update of an unknown operator = %v, want a conflict and nothing stored", err)
		}
	})

	t.Run("update flag", func(t *testing.T) {
		w, g := opRegWorld(t)
		opImport(t, w, g, "1.0.0", dg("a"))
		g.set("docker.io/example/tinykv:1.1.0", dg("b"))
		rv, err := w.orch.ReviewOperator(ctx, OperatorInput{Source: "cli", YAML: strings.Replace(opTinyYAML("1.1.0"), "label: ", "label: New ", 1)})
		must(t, err)
		if rv.CurrentRevision != 1 || !slices.Contains(rv.Changes, "The version changes from 1.0.0 to 1.1.0.") {
			t.Fatalf("review of an update = %+v", rv)
		}
		_, err = w.orch.ImportOperator(ctx, opAdmin(), OperatorImport{YAML: rv.YAML, Hash: rv.Hash, Digest: rv.Digest, Source: rv.Source})
		if _, ok := errs.IsConflict(err); !ok {
			t.Fatalf("import without update = %v, want a conflict", err)
		}
		v, err := w.orch.ImportOperator(ctx, opAdmin(), OperatorImport{YAML: rv.YAML, Hash: rv.Hash, Digest: rv.Digest, Source: rv.Source, Update: true, Current: rv.CurrentRevision})
		must(t, err)
		if v.Revision != 2 || v.Version != "1.1.0" || !strings.HasPrefix(v.Label, "New ") {
			t.Fatalf("update = %+v", v)
		}
		det, err := w.orch.Operator(ctx, "tinykv", 0)
		must(t, err)
		if len(det.Revisions) != 2 || det.Revisions[0].Current || !det.Revisions[1].Current {
			t.Fatalf("revisions = %+v", det.Revisions)
		}
	})
}

func TestOperatorRemoveAndImportAgain(t *testing.T) {
	t.Parallel()
	w, g := opRegWorld(t)
	ctx := context.Background()
	opImport(t, w, g, "1.0.0", dg("a"))
	must(t, w.orch.RemoveOperator(ctx, opAdmin(), "tinykv"))
	if n := opCount(t, w); n != 0 {
		t.Fatalf("remove left %d operators", n)
	}
	v := opImport(t, w, g, "1.0.0", dg("a"))
	if v.Revision != 1 {
		t.Fatalf("import after remove = %+v", v)
	}
}

func TestOperatorRemoveRefusedWhileRun(t *testing.T) {
	t.Parallel()
	g := &opReg{tags: map[string]string{}}
	r := newBranchRig(t, withSetup(func(o *Orchestrator) { o.xinst.resolve = g.resolve }))
	ctx := context.Background()
	opImport(t, r.world, g, "1.0.0", dg("a"))
	det, err := r.orch.Operator(ctx, "tinykv", 0)
	must(t, err)
	revID := det.Revisions[0].ID

	m, err := r.st.OperatedInstances.Get(ctx, r.inst.ID)
	must(t, err)
	m.OperatorRevisionID = &revID
	must(t, r.st.OperatedInstances.Update(ctx, m))
	path, err := tilePath(ctx, r.st.Tables, r.pg.ID)
	must(t, err)

	err = r.orch.RemoveOperator(ctx, opAdmin(), "tinykv")
	if err == nil || !strings.Contains(err.Error(), "tinykv is still run by "+path) {
		t.Fatalf("remove while run = %v, want the instance %s", err, path)
	}
	det, err = r.orch.Operator(ctx, "tinykv", 0)
	must(t, err)
	if det.Revisions[0].Uses != 1 || len(det.Users) != 1 || det.Users[0].Path != path {
		t.Fatalf("detail while run = %+v", det)
	}

	m.OperatorRevisionID = nil
	must(t, r.st.OperatedInstances.Update(ctx, m))
	must(t, r.orch.RemoveOperator(ctx, opAdmin(), "tinykv"))
}

func TestOperatorSharing(t *testing.T) {
	t.Parallel()
	w, g := opRegWorld(t)
	ctx := context.Background()
	opImport(t, w, g, "1.0.0", dg("a"))
	other := uuid.NewString()
	must(t, w.st.Orgs.Create(ctx, store.Org{ID: other, Name: "other", Slug: "other", EnvColors: "{}", Settings: "{}", CreatedAt: time.Now()}))

	has := func(org, name string) bool {
		infos, err := w.orch.EnginesFor(ctx, org)
		must(t, err)
		for _, i := range infos {
			if i.Name == name {
				return true
			}
		}
		return false
	}
	if has(w.org, "tinykv") || !has(w.org, "postgres") {
		t.Fatal("an unshared operator is offered, or a built-in is missing")
	}

	v, err := w.orch.ShareOperator(ctx, opAdmin(), "tinykv", false, []string{w.org})
	must(t, err)
	if len(v.OrgIDs) != 1 || v.OrgIDs[0] != w.org {
		t.Fatalf("share = %+v", v)
	}
	if !has(w.org, "tinykv") || has(other, "tinykv") {
		t.Fatal("share with one org leaked to another, or did not reach it")
	}
	if _, err := w.orch.operatorFor(ctx, other, "tinykv"); err == nil || err.Error() != "tinykv is not shared with this organization." {
		t.Fatalf("operatorFor other org = %v", err)
	}
	if _, err := w.orch.operatorFor(ctx, w.org, "tinykv"); err != nil {
		t.Fatalf("operatorFor shared org = %v", err)
	}

	if _, err := w.orch.ShareOperator(ctx, opAdmin(), "tinykv", true, nil); err != nil {
		t.Fatal(err)
	}
	if !has(other, "tinykv") {
		t.Fatal("share with every org did not reach another org")
	}

	if _, err := w.orch.ShareOperator(ctx, opAdmin(), "tinykv", false, []string{"no-such-org"}); err == nil {
		t.Fatal("unknown org shared")
	}
	if _, err := w.orch.ShareOperator(ctx, opAdmin(), "tinykv", false, nil); err != nil {
		t.Fatal(err)
	}
	if has(w.org, "tinykv") || has(other, "tinykv") {
		t.Fatal("stopping a share left it on")
	}
}

func TestOperatorStoredBrokenRevisionSkipped(t *testing.T) {
	t.Parallel()
	w, g := opRegWorld(t)
	ctx := context.Background()
	opImport(t, w, g, "1.0.0", dg("a"))
	op, err := w.st.Operators.GetByName(ctx, "tinykv")
	must(t, err)
	must(t, w.st.OperatorRevisions.Create(ctx, store.OperatorRevision{
		ID: uuid.NewString(), OperatorID: op.ID, Number: 2, Contract: 1, Hash: "x", Version: "x",
		ImageDigest: dg("a"), Source: "", YAML: "name: [", ApprovedBy: "", CreatedAt: time.Now(),
	}))
	revs, err := w.orch.outsideRevisions(ctx)
	if err != nil {
		t.Fatalf("a broken revision failed the registry: %v", err)
	}
	if len(revs) != 1 || revs[0].Number != 1 || !revs[0].Current {
		t.Fatalf("registry = %+v", revs)
	}
}

func opHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// opTinyPinned is opTinyYAML with its image pinned to digest as well as tagged.
func opTinyPinned(version, digest string) string {
	return strings.Replace(opTinyYAML(version), "image: docker.io/example/tinykv:"+version, "image: docker.io/example/tinykv:"+version+"@"+digest, 1)
}

// A file that pins a digest keeps running it after the tag moves, and the
// digest must still be in the registry.
func TestOperatorPinnedDigestSurvivesTagMove(t *testing.T) {
	t.Parallel()
	w, g := opRegWorld(t)
	ctx := context.Background()
	d := dg("a")
	g.set("docker.io/example/tinykv@"+d, d)
	g.set("docker.io/example/tinykv:1.0.0", dg("b"))
	rv, err := w.orch.ReviewOperator(ctx, OperatorInput{Source: "cli", YAML: opTinyPinned("1.0.0", d)})
	must(t, err)
	if rv.Digest != d {
		t.Fatalf("pinned review digest = %s, want %s", rv.Digest, d)
	}
	v, err := w.orch.ImportOperator(ctx, opAdmin(), OperatorImport{YAML: rv.YAML, Hash: rv.Hash, Digest: rv.Digest, Source: rv.Source})
	must(t, err)
	if v.Revision != 1 {
		t.Fatalf("import of a pinned file = %+v", v)
	}
}

func TestOperatorPinnedDigestMissingFromRegistry(t *testing.T) {
	t.Parallel()
	w, g := opRegWorld(t)
	g.set("docker.io/example/tinykv:1.0.0", dg("b"))
	if _, err := w.orch.ReviewOperator(context.Background(), OperatorInput{Source: "cli", YAML: opTinyPinned("1.0.0", dg("a"))}); err == nil {
		t.Fatal("a digest the registry does not hold was reviewed")
	}
}

// A current revision that no longer parses must not block the update that
// repairs it: the review says so and compares nothing.
func TestOperatorStaleCurrentRevisionCanBeUpdated(t *testing.T) {
	t.Parallel()
	w, g := opRegWorld(t)
	ctx := context.Background()
	opImport(t, w, g, "1.0.0", dg("a"))
	op, err := w.st.Operators.GetByName(ctx, "tinykv")
	must(t, err)
	broken := store.OperatorRevision{
		ID: uuid.NewString(), OperatorID: op.ID, Number: 2, Contract: 1, Hash: "x", Version: "x",
		ImageDigest: dg("a"), YAML: "name: [", CreatedAt: time.Now(),
	}
	must(t, w.st.OperatorRevisions.Create(ctx, broken))
	must(t, w.st.Operators.SetCurrent(ctx, op.ID, broken.ID, time.Now()))

	g.set("docker.io/example/tinykv:1.1.0", dg("c"))
	rv, err := w.orch.ReviewOperator(ctx, OperatorInput{Source: "cli", YAML: opTinyYAML("1.1.0")})
	must(t, err)
	if rv.CurrentRevision != 2 || !slices.Equal(rv.Changes, []string{staleRevisionChange}) {
		t.Fatalf("review over a stale current revision = %+v", rv)
	}
	v, err := w.orch.ImportOperator(ctx, opAdmin(), OperatorImport{YAML: rv.YAML, Hash: rv.Hash, Digest: rv.Digest, Source: rv.Source, Update: true, Current: rv.CurrentRevision})
	must(t, err)
	if v.Revision != 3 || v.Version != "1.1.0" {
		t.Fatalf("repair = %+v", v)
	}
}

// Two admins review revision 1. The first approves revision 2; the second
// must not supersede it with a review of revision 1.
func TestOperatorUpdateNeedsCurrentReview(t *testing.T) {
	t.Parallel()
	w, g := opRegWorld(t)
	ctx := context.Background()
	opImport(t, w, g, "1.0.0", dg("a"))
	g.set("docker.io/example/tinykv:1.1.0", dg("b"))
	g.set("docker.io/example/tinykv:1.2.0", dg("c"))
	revA, err := w.orch.ReviewOperator(ctx, OperatorInput{Source: "cli", YAML: opTinyYAML("1.1.0")})
	must(t, err)
	revB, err := w.orch.ReviewOperator(ctx, OperatorInput{Source: "cli", YAML: opTinyYAML("1.2.0")})
	must(t, err)
	imp := func(rv OperatorReview, current int) error {
		_, err := w.orch.ImportOperator(ctx, opAdmin(), OperatorImport{
			YAML: rv.YAML, Hash: rv.Hash, Digest: rv.Digest, Source: rv.Source, Update: true, Current: current,
		})
		return err
	}
	if err := imp(revA, revA.CurrentRevision); err != nil {
		t.Fatalf("first approval = %v", err)
	}
	for _, cur := range []int{0, revB.CurrentRevision} {
		err := imp(revB, cur)
		if _, ok := errs.IsConflict(err); !ok {
			t.Fatalf("update with current %d after another update = %v, want a conflict", cur, err)
		}
	}
	revB, err = w.orch.ReviewOperator(ctx, OperatorInput{Source: "cli", YAML: opTinyYAML("1.2.0")})
	must(t, err)
	if revB.CurrentRevision != 2 {
		t.Fatalf("second review current = %d, want 2", revB.CurrentRevision)
	}
	v, err := w.orch.ImportOperator(ctx, opAdmin(), OperatorImport{
		YAML: revB.YAML, Hash: revB.Hash, Digest: revB.Digest, Source: revB.Source, Update: true, Current: revB.CurrentRevision,
	})
	must(t, err)
	if v.Revision != 3 || v.Version != "1.2.0" {
		t.Fatalf("second approval = %+v, want revision 3", v)
	}
}

// A link's login and token are used to fetch the file and then dropped: the
// stored and shown source has neither, and an error does not repeat them.
func TestOperatorLinkCredentialsNotKept(t *testing.T) {
	t.Parallel()
	w, g := opRegWorld(t)
	ctx := context.Background()
	g.set("docker.io/example/tinykv:1.0.0", dg("a"))
	text := opTinyYAML("1.0.0")
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		user, pass, _ := r.BasicAuth()
		if user != "robot" || pass != "pw1" || r.URL.Query().Get("token") != "tok9" {
			http.Error(rw, "no", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/tinykv.yml" {
			_, _ = rw.Write([]byte(text))
			return
		}
		http.NotFound(rw, r)
	}))
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	withLogin := "http://robot:pw1@" + host + "/tinykv.yml?token=tok9"

	rv, err := w.orch.ReviewOperator(ctx, OperatorInput{Link: withLogin})
	must(t, err)
	if rv.Source != "http://"+host+"/tinykv.yml" {
		t.Fatalf("source = %q, want the link without login or query", rv.Source)
	}
	_, err = w.orch.ReviewOperator(ctx, OperatorInput{Link: "http://robot:pw1@" + host + "/gone.yml?token=tok9"})
	if err == nil || strings.Contains(err.Error(), "pw1") || strings.Contains(err.Error(), "tok9") || strings.Contains(err.Error(), host) {
		t.Fatalf("error repeats the link: %v", err)
	}
	v, err := w.orch.ImportOperator(ctx, opAdmin(), OperatorImport{YAML: rv.YAML, Hash: rv.Hash, Digest: rv.Digest, Source: withLogin})
	must(t, err)
	det, err := w.orch.Operator(ctx, v.Name, 0)
	must(t, err)
	if det.Revisions[0].Source != "http://"+host+"/tinykv.yml" {
		t.Fatalf("stored source = %q", det.Revisions[0].Source)
	}
}

// Text must say where it came from, and a stored source is one of the three
// text sources or a link.
func TestOperatorSourceRules(t *testing.T) {
	t.Parallel()
	w, g := opRegWorld(t)
	ctx := context.Background()
	g.set("docker.io/example/tinykv:1.0.0", dg("a"))
	if _, err := w.orch.ReviewOperator(ctx, OperatorInput{YAML: opTinyYAML("1.0.0")}); err == nil {
		t.Fatal("text without a source was reviewed")
	}
	if _, err := w.orch.ReviewOperator(ctx, OperatorInput{YAML: opTinyYAML("1.0.0"), Source: "email"}); err == nil {
		t.Fatal("text from an unknown source was reviewed")
	}
	rv, err := w.orch.ReviewOperator(ctx, OperatorInput{YAML: opTinyYAML("1.0.0"), Source: "upload"})
	must(t, err)
	if rv.Source != "upload" {
		t.Fatalf("source = %q", rv.Source)
	}
	for _, src := range []string{"email", "ftp://example.com/x.yml", ""} {
		if _, err := w.orch.ImportOperator(ctx, opAdmin(), OperatorImport{YAML: rv.YAML, Hash: rv.Hash, Digest: rv.Digest, Source: src}); err == nil {
			t.Errorf("import from source %q took it", src)
		}
	}
}

// Operator returns the current file in full, and the revision asked for.
func TestOperatorShowsFiles(t *testing.T) {
	t.Parallel()
	w, g := opRegWorld(t)
	ctx := context.Background()
	opImport(t, w, g, "1.0.0", dg("a"))
	g.set("docker.io/example/tinykv:1.1.0", dg("b"))
	rv, err := w.orch.ReviewOperator(ctx, OperatorInput{Source: "cli", YAML: opTinyYAML("1.1.0")})
	must(t, err)
	_, err = w.orch.ImportOperator(ctx, opAdmin(), OperatorImport{YAML: rv.YAML, Hash: rv.Hash, Digest: rv.Digest, Source: rv.Source, Update: true, Current: rv.CurrentRevision})
	must(t, err)

	det, err := w.orch.Operator(ctx, "tinykv", 0)
	must(t, err)
	if det.Current == nil || det.Current.Version != "1.1.0" || len(det.Current.Actions) != 5 || det.Shown != nil {
		t.Fatalf("current = %+v shown = %v", det.Current, det.Shown)
	}
	old, err := w.orch.Operator(ctx, "tinykv", 1)
	must(t, err)
	if old.Shown == nil || old.Shown.Version != "1.0.0" || old.Current.Version != "1.1.0" {
		t.Fatalf("revision 1 shown = %+v", old.Shown)
	}
	if _, err := w.orch.Operator(ctx, "tinykv", 9); err == nil {
		t.Fatal("a revision that does not exist was shown")
	}
}

// Sharing takes an org's slug or its id, and the view names both.
func TestOperatorShareBySlug(t *testing.T) {
	t.Parallel()
	w, g := opRegWorld(t)
	ctx := context.Background()
	opImport(t, w, g, "1.0.0", dg("a"))
	og, err := w.st.Orgs.Get(ctx, w.org)
	must(t, err)
	v, err := w.orch.ShareOperator(ctx, opAdmin(), "tinykv", false, []string{og.Slug})
	must(t, err)
	if len(v.OrgIDs) != 1 || v.OrgIDs[0] != w.org || len(v.OrgSlugs) != 1 || v.OrgSlugs[0] != og.Slug {
		t.Fatalf("share by slug = %+v", v)
	}
	if _, err := w.orch.ShareOperator(ctx, opAdmin(), "tinykv", false, []string{"nobody"}); err == nil {
		t.Fatal("an unknown org was shared with")
	}
}

// The registry snapshot is read and published under one lock: a refresh cannot
// finish while another holds it, so an older snapshot is never published last.
func TestOperatorRefreshIsSerialized(t *testing.T) {
	w, _ := opRegWorld(t)
	ctx := context.Background()
	outsideMu.Lock()
	done := make(chan error, 1)
	go func() { done <- w.orch.refreshOutside(ctx) }()
	select {
	case err := <-done:
		outsideMu.Unlock()
		t.Fatalf("refresh ran while another held the registry lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	outsideMu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A file whose text did not change still moves to the build its tag now points
// at: the review says the image changes, and only an update takes it.
func TestOperatorMovedTagSameFileUpdates(t *testing.T) {
	t.Parallel()
	w, g := opRegWorld(t)
	ctx := context.Background()
	opImport(t, w, g, "1.0.0", dg("a"))
	g.set("docker.io/example/tinykv:1.0.0", dg("b"))

	rv, err := w.orch.ReviewOperator(ctx, OperatorInput{Source: "cli", YAML: opTinyYAML("1.0.0")})
	must(t, err)
	if !slices.Equal(rv.Changes, []string{imageMovedChange}) || rv.CurrentRevision != 1 {
		t.Fatalf("moved tag review = %+v", rv)
	}
	imp := OperatorImport{YAML: rv.YAML, Hash: rv.Hash, Digest: rv.Digest, Source: rv.Source}
	if _, err := w.orch.ImportOperator(ctx, opAdmin(), imp); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("moved tag without update = %v", err)
	}
	imp.Update, imp.Current = true, rv.CurrentRevision
	if _, err := w.orch.ImportOperator(ctx, opAdmin(), imp); err != nil {
		t.Fatalf("moved tag update = %v", err)
	}
	det, err := w.orch.Operator(ctx, "tinykv", 0)
	must(t, err)
	if len(det.Revisions) != 2 || det.Revisions[1].Digest != dg("b") || !det.Revisions[1].Current {
		t.Fatalf("revisions after the update = %+v", det.Revisions)
	}
}

// Slot 0 is a real slot: a file with first 0 and max 1 is numbered.
func TestOperatorSlotZeroIsNumbered(t *testing.T) {
	t.Parallel()
	w, g := opRegWorld(t)
	g.set("docker.io/example/tinykv:1.0.0", dg("a"))
	text := strings.Replace(opTinyYAML("1.0.0"), "  first: 1\n  max: 63", "  first: 0\n  max: 1", 1)
	rv, err := w.orch.ReviewOperator(context.Background(), OperatorInput{Source: "cli", YAML: text})
	must(t, err)
	if !rv.Slices.Numbered || rv.Slices.First != 0 || rv.Slices.Last != 0 {
		t.Fatalf("slices = %+v", rv.Slices)
	}
	none := strings.Replace(opTinyYAML("1.0.0"), "  first: 1\n  max: 63\n", "", 1)
	none = strings.Replace(none, "/{slot}", "", 1)
	rv, err = w.orch.ReviewOperator(context.Background(), OperatorInput{Source: "cli", YAML: none})
	must(t, err)
	if rv.Slices.Numbered {
		t.Fatalf("an engine without slots is numbered: %+v", rv.Slices)
	}
}
