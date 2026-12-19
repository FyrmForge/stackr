package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/adapter"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/example"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	"github.com/FyrmForge/stackr/internal/service/internal/imgcopy"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/extconn"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	lregistry "github.com/FyrmForge/stackr/internal/service/internal/registry"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

func dg(c string) string { return "sha256:" + strings.Repeat(c, 64) }

// xManifest is the example connector's manifest at a version, asking for
// exactly these permissions.
func xManifest(version string, perms ...string) []byte {
	s := string(example.Manifest)
	s = strings.Replace(s, "version: 1.0.0", "version: "+version, 1)
	i, j := strings.Index(s, "permissions:\n"), strings.Index(s, "network:\n")
	var b strings.Builder
	b.WriteString("permissions:\n")
	for _, p := range perms {
		fmt.Fprintf(&b, "  - name: %s\n    reason: Because of %s.\n", p, p)
	}
	return []byte(s[:i] + b.String() + s[j:])
}

// xNamed is a manifest under another connector name.
func xNamed(m []byte, name string) []byte {
	return []byte(strings.Replace(string(m), "name: example-dns", "name: "+name, 1))
}

// xOrgManifest is xManifest with no dns job, which an org level install needs.
func xOrgManifest(version string, perms ...string) []byte {
	s := string(xManifest(version, perms...))
	i, j := strings.Index(s, "jobs:\n"), strings.Index(s, "permissions:\n")
	return []byte(s[:i] + "jobs:\n  - panel_ui\n" + s[j:])
}

// xfake is the outside registry and the connector's container, as the
// install verbs see them.
type xfake struct {
	mu        sync.Mutex
	manifests map[string][]byte // digest -> manifest text
	tags      map[string]string // image name with tag -> digest
	copies    []copyCall
	onCopy    func()   // called as a copy starts
	guarded   []bool   // per copy: the source was reached through the guarded transport
	logins    []string // user:password of every read and copy, to see none leaks
	sick      func(image string) bool
	copyAs    map[string]string // digest asked -> digest the copy reports
	byArch    map[string][]byte // "arch|digest" -> the manifest text on that CPU type
	// beforeRead runs as a manifest read starts, outside the lock; a test sets
	// it before any install runs.
	beforeRead func(ref string)
}

func newXfake() *xfake {
	return &xfake{manifests: map[string][]byte{}, tags: map[string]string{}, copyAs: map[string]string{}}
}

func (x *xfake) resolve(_ context.Context, ref, user, pass string) (string, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.logins = append(x.logins, user+":"+pass)
	d, ok := x.tags[ref]
	if !ok {
		return "", lregistry.ErrNotFound
	}
	return d, nil
}

func (x *xfake) read(_ context.Context, ref, user, pass, arch string, builtin func(string) bool) (*extmanifest.Manifest, error) {
	if x.beforeRead != nil {
		x.beforeRead(ref)
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.logins = append(x.logins, user+":"+pass)
	_, d, _ := strings.Cut(ref, "@")
	b, ok := x.manifests[d]
	if !ok {
		return nil, lregistry.ErrNotFound
	}
	if o, ok := x.byArch[arch+"|"+d]; ok {
		b = o
	}
	return extmanifest.ParseWithLifecycle(b, builtin)
}

// xsetup points a connWorld at the fake registry, the fake daemon and the
// example connector's own handler. The seams are wired in newConnWorld (the
// Orchestrator is not touched after New); this switches them on.
func xsetup(t *testing.T, w *connWorld) *xfake {
	t.Helper()
	x := w.x
	w.orch.regs.WithBase("http://127.0.0.1:1").WithCopier(func(cctx context.Context, src, dst string, auth authn.Authenticator, _ http.RoundTripper, p []string) (imgcopy.Result, error) {
		if x.onCopy != nil {
			x.onCopy()
		}
		x.mu.Lock()
		defer x.mu.Unlock()
		x.guarded = append(x.guarded, imgcopy.SourceTransport(cctx) == lregistry.HTTP.Transport)
		x.copies = append(x.copies, copyCall{src, dst, auth, p})
		_, d, _ := strings.Cut(src, "@")
		if r, ok := x.copyAs[d]; ok {
			d = r
		}
		return imgcopy.Result{Digest: d, Platforms: p, Size: 5}, nil
	})
	for _, f := range []*dockerfake.Fake{w.ctlFake, w.wFake} {
		f.NetAddrs = true
	}
	w.xOn.Store(true)
	return x
}

// release makes name:tag a published image with this manifest.
func (x *xfake) release(name string, digest string, manifest []byte) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.tags[name] = digest
	x.manifests[digest] = manifest
}

func (x *xfake) copiesLen() int {
	x.mu.Lock()
	defer x.mu.Unlock()
	return len(x.copies)
}

var allPerms = []string{"addresses.read", "nodes.read", "warnings.write"}

func installIn(org *string, name, digest string) ConnectorInstallIn {
	return ConnectorInstallIn{OrgID: org, Image: name, Digest: digest, Approved: allPerms}
}

func orgB(t *testing.T, w *connWorld) string {
	t.Helper()
	id := uuid.NewString()
	must(t, w.st.Orgs.Create(context.Background(), store.Org{ID: id, Name: "other", Slug: "other", EnvColors: "{}", Settings: "{}", CreatedAt: time.Now()}))
	return id
}

func kindNames(ks []ConnectorKind) []string {
	var out []string
	for _, k := range ks {
		out = append(out, k.Name)
	}
	return out
}

// The whole life at server level, on the controller and then on a worker: a
// plan stores nothing, the install is imported under the system name, runs,
// shows its kind, takes a connection, an update that asks for more keeps the
// connection, a move to the worker works, remove is refused until the
// connection goes.
func TestConnectorInstallLife(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	x := xsetup(t, w)
	ctx := context.Background()
	adm := adminP()
	x.release("ghcr.io/acme/dns:1", dg("a"), xManifest("1.0.0", "addresses.read"))

	plan, err := w.orch.PlanConnectorInstall(ctx, adm, ConnectorPlanIn{Image: "ghcr.io/acme/dns:1", User: "me", Password: "hunter2"})
	must(t, err)
	if plan.Level != "server" || plan.Label != "Example DNS" || plan.Version != "1.0.0" || plan.Digest != dg("a") ||
		plan.Image != "ghcr.io/acme/dns@"+dg("a") || !plan.SeesProviderLogins || plan.HostsEnforced {
		t.Fatalf("plan = %+v", plan)
	}
	if len(plan.Jobs) != 3 || plan.Jobs[0].Words == "" || len(plan.Permissions) != 1 || plan.Permissions[0].Words == "" ||
		plan.Permissions[0].Reason == "" || len(plan.Hosts) != 1 || plan.Hosts[0].Host != "api.example.com" ||
		plan.MemoryMB != 64 || plan.CPU != 0.25 || plan.Port != 8080 {
		t.Fatalf("plan parts = %+v", plan)
	}
	if len(plan.Nodes) != 2 || !plan.Nodes[0].Default || !plan.Nodes[0].Controller || plan.Nodes[0].ID != w.ctl.ID || plan.Nodes[1].ID != "w1" {
		t.Fatalf("nodes = %+v", plan.Nodes)
	}
	if rows, _ := w.orch.extconn.ListAll(ctx); len(rows) != 0 || x.copiesLen() != 0 || len(w.ctlFake.Specs) != 0 {
		t.Fatal("a plan stored or ran something")
	}

	in := installIn(nil, "ghcr.io/acme/dns:1", plan.Digest)
	in.Approved = []string{"addresses.read"}
	in.User, in.Password = "me", "hunter2"
	v, err := w.orch.InstallConnector(ctx, adm, in)
	must(t, err)
	if !v.Running || v.Level != "server" || v.NodeID != w.ctl.ID || v.Kind != "x-"+v.ID || v.Version != "1.0.0" ||
		v.MemoryMB != 64 || v.CPU != 0.25 || len(v.Permissions) != 1 || v.Permissions[0].Reason == "" || v.Connections != 0 || !v.ManifestOK {
		t.Fatalf("install = %+v", v)
	}
	if len(x.copies) != 1 || !strings.HasPrefix(x.copies[0].dst, "127.0.0.1:1/stackr.connectors/ghcr.io/acme/dns:") || x.copies[0].auth == nil {
		t.Fatalf("copy = %+v", x.copies)
	}
	row, err := w.orch.extconn.Get(ctx, v.ID)
	must(t, err)
	if row.OrgID != nil || !strings.HasPrefix(row.Image, "localhost:5000/stackr.connectors/ghcr.io/acme/dns:") || row.Digest != dg("a") || row.Token == "" || row.Manifest == "" {
		t.Fatalf("row = %+v", row)
	}
	if got := kindNames(w.orch.ConnectorKindsFor(t.Context(), nil, "")); !slices.Contains(got, v.Kind) {
		t.Fatalf("server picker lacks the kind: %v", got)
	}
	oa := acmeID(t, w.twoNodes)
	if got := kindNames(w.orch.ConnectorKindsFor(t.Context(), &oa, "")); slices.Contains(got, v.Kind) {
		t.Fatalf("an org is offered a server level kind: %v", got)
	}
	if w.orch.hasProblem(ctx, connectorWarnKey(v.ID)) {
		t.Error("a healthy install has a warning")
	}

	added, err := w.orch.AddConnector(ctx, ConnectorAdd{Kind: v.Kind, Values: map[string]string{"token": "t0k", "account": "acme"}})
	must(t, err)
	if len(added.Domains) == 0 {
		t.Fatalf("no zones through the connector: %+v", added)
	}
	if err := w.orch.RemoveConnectorInstall(ctx, adm, nil, v.ID); err == nil || err.Error() != "Remove its 1 connection first." {
		t.Fatalf("remove with a connection: %v", err)
	}
	if got, _ := w.orch.ConnectorInstallOf(ctx, adm, nil, v.ID); got.Connections != 1 {
		t.Fatalf("connections = %d", got.Connections)
	}
	if _, ok := w.orch.kinds.Get(v.Kind); !ok {
		t.Fatal("a refused remove left the kind gone")
	}

	// an update that asks for more
	x.release("ghcr.io/acme/dns:2", dg("b"), xManifest("2.0.0", allPerms...))
	up, err := w.orch.PlanConnectorUpdate(ctx, adm, nil, v.ID, ConnectorPlanIn{Image: "ghcr.io/acme/dns:2"})
	must(t, err)
	if up.InstallID != v.ID || up.Change == nil || up.Change.VersionFrom != "1.0.0" || up.Change.VersionTo != "2.0.0" ||
		len(up.Change.PermissionsAdded) != 2 || len(up.Change.PermissionsRemoved) != 0 || len(up.Change.HostsAdded) != 0 || up.Change.LimitsChanged {
		t.Fatalf("update plan = %+v", up.Change)
	}
	if _, err := w.orch.UpdateConnectorInstall(ctx, adm, nil, v.ID, ConnectorUpdateIn{Image: "ghcr.io/acme/dns:2", Digest: up.Digest, Approved: []string{"addresses.read"}}); err == nil ||
		!strings.Contains(err.Error(), "nodes.read") {
		t.Fatalf("update with too few approved: %v", err)
	}
	if cur, _ := w.orch.extconn.Get(ctx, v.ID); cur.Digest != dg("a") || cur.Token != row.Token || len(w.ctlFake.Specs) != 1 {
		t.Fatal("a refused update touched the running install")
	}
	v2, err := w.orch.UpdateConnectorInstall(ctx, adm, nil, v.ID, ConnectorUpdateIn{Image: "ghcr.io/acme/dns:2", Digest: up.Digest, Approved: allPerms})
	must(t, err)
	cur, _ := w.orch.extconn.Get(ctx, v.ID)
	if v2.Version != "2.0.0" || cur.Digest != dg("b") || cur.Token == row.Token || len(v2.Permissions) != 3 || len(w.ctlFake.Specs) != 2 ||
		!strings.HasSuffix(w.ctlFake.Specs[1].Image, "@"+dg("b")) {
		t.Fatalf("after update: %+v %+v", v2, cur)
	}
	if k, ok := w.orch.kinds.Get(v.Kind); !ok || k.Label() != "Example DNS" {
		t.Fatal("the kind is gone after the update")
	}
	if st, _, err := w.orch.CallInstall(ctx, v.ID, "GET", "/healthz", nil); err != nil || st != 200 {
		t.Fatalf("call after update: %d %v", st, err)
	}

	// a move to the worker
	mv, err := w.orch.MoveConnector(ctx, adm, nil, v.ID, "w1")
	must(t, err)
	if mv.NodeID != "w1" || mv.NodeName != "w1" || len(w.wFake.Specs) != 1 {
		t.Fatalf("move: %+v, worker specs %d", mv, len(w.wFake.Specs))
	}
	if _, err := w.orch.MoveConnector(ctx, adm, nil, v.ID, "w1"); !errors.As(err, new(errs.Invalid)) {
		t.Fatalf("move to where it is: %v", err)
	}

	// limits
	lim, err := w.orch.SetConnectorLimits(ctx, adm, nil, v.ID, 128, 0.5)
	must(t, err)
	if lim.MemoryMB != 128 || lim.CPU != 0.5 || w.wFake.Specs[len(w.wFake.Specs)-1].MemLimitMB != 128 {
		t.Fatalf("limits: %+v", lim)
	}
	if _, err := w.orch.SetConnectorLimits(ctx, adm, nil, v.ID, 4, 0.5); !errors.As(err, new(errs.Invalid)) {
		t.Fatalf("a limit of nothing: %v", err)
	}

	// remove
	must(t, w.orch.conns.DeleteServer(ctx, added.Connector.ID))
	must(t, w.orch.RemoveConnectorInstall(ctx, adm, nil, v.ID))
	if _, err := w.orch.extconn.Get(ctx, v.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("row after remove: %v", err)
	}
	if _, ok := w.orch.kinds.Get(v.Kind); ok {
		t.Error("the kind survived the remove")
	}
	if !sawCall(w.wFake, "StopRemove(") || !sawCall(w.wFake, "RemoveNetwork("+"stackr-xconn-"+v.ID) {
		t.Errorf("runtime left on the worker: %v", callNames(w.wFake))
	}
	for _, a := range []string{"connector.install", "connector.update", "connector.move", "connector.limits", "connector.remove"} {
		es, err := w.orch.SecurityLog(ctx, SecurityFilter{Action: a})
		must(t, err)
		if len(es) != 1 || es[0].TargetID != v.ID || es[0].ActorID != "u-admin" {
			t.Errorf("security log %s = %+v", a, es)
			continue
		}
		if !strings.Contains(es[0].Detail, "image=") || !strings.Contains(es[0].Detail, "digest=sha256:") {
			t.Errorf("security log %s lacks the image or digest: %q", a, es[0].Detail)
		}
		for _, bad := range []string{row.Token, cur.Token, "hunter2"} {
			if strings.Contains(es[0].Detail, bad) {
				t.Errorf("security log %s shows a secret", a)
			}
		}
	}
	for _, l := range x.logins {
		if l != "me:hunter2" && l != ":" {
			t.Errorf("unexpected login %q", l)
		}
	}
}

// An install that never gets healthy is undone: no row, no kind, no
// container, no network, no warning left.
func TestConnectorInstallRollback(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	x := xsetup(t, w)
	ctx := context.Background()
	x.release("ghcr.io/acme/dns:1", dg("a"), xManifest("1.0.0", allPerms...))
	x.sick = func(string) bool { return true }

	_, err := w.orch.InstallConnector(ctx, adminP(), installIn(nil, "ghcr.io/acme/dns:1", dg("a")))
	var c errs.Conflict
	if !errors.As(err, &c) || !strings.Contains(err.Error(), "waiting for it to answer") {
		t.Fatalf("install: %v", err)
	}
	if rows, _ := w.orch.extconn.ListAll(ctx); len(rows) != 0 {
		t.Fatalf("rows left: %d", len(rows))
	}
	if got := kindNames(w.orch.ConnectorKindsFor(t.Context(), nil, "")); slices.ContainsFunc(got, func(n string) bool { return strings.HasPrefix(n, "x-") }) {
		t.Fatalf("kind left: %v", got)
	}
	if !sawCall(w.ctlFake, "StopRemove(") || !sawCall(w.ctlFake, "RemoveNetwork(") {
		t.Fatalf("container or network left: %v", callNames(w.ctlFake))
	}
	if rows, _ := w.orch.store.Settings.ListPrefix(ctx, "problem.xconn."); len(rows) != 0 {
		t.Fatalf("problems left: %v", rows)
	}
}

// The digest the person reviewed is the digest that runs: a registry that has
// nothing at it, or a copy that comes out as another image, stores nothing.
func TestConnectorInstallDigestMismatch(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	x := xsetup(t, w)
	ctx := context.Background()
	x.release("ghcr.io/acme/dns:1", dg("a"), xManifest("1.0.0", allPerms...))

	if _, err := w.orch.InstallConnector(ctx, adminP(), installIn(nil, "ghcr.io/acme/dns:1", dg("c"))); !errors.As(err, new(errs.Invalid)) {
		t.Fatalf("a digest the registry does not hold: %v", err)
	}
	if _, err := w.orch.InstallConnector(ctx, adminP(), installIn(nil, "ghcr.io/acme/dns:1@"+dg("b"), dg("a"))); !errors.As(err, new(errs.Invalid)) {
		t.Fatalf("a reference that names another digest: %v", err)
	}
	if _, err := w.orch.InstallConnector(ctx, adminP(), installIn(nil, "ghcr.io/acme/dns:1", "")); !errors.As(err, new(errs.Invalid)) {
		t.Fatalf("no digest: %v", err)
	}
	x.copyAs[dg("a")] = dg("d")
	if _, err := w.orch.InstallConnector(ctx, adminP(), installIn(nil, "ghcr.io/acme/dns:1", dg("a"))); !errors.As(err, new(errs.Conflict)) {
		t.Fatalf("a copy of another image: %v", err)
	}
	if rows, _ := w.orch.extconn.ListAll(ctx); len(rows) != 0 || len(w.ctlFake.Specs) != 0 {
		t.Fatal("something was stored or run")
	}
}

// The approved list must cover what the manifest at the digest asks, and
// nothing is imported before that is checked.
func TestConnectorInstallApprovedTooSmall(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	x := xsetup(t, w)
	x.release("ghcr.io/acme/dns:1", dg("a"), xManifest("1.0.0", allPerms...))
	in := installIn(nil, "ghcr.io/acme/dns:1", dg("a"))
	in.Approved = []string{"addresses.read", "nodes.read"}
	_, err := w.orch.InstallConnector(context.Background(), adminP(), in)
	var inv errs.Invalid
	if !errors.As(err, &inv) || inv.Field != "approved" || !strings.Contains(err.Error(), "warnings.write") {
		t.Fatalf("install: %v", err)
	}
	if x.copiesLen() != 0 {
		t.Fatal("imported before the approval was checked")
	}
}

// A permission the manifest never asked for is refused too: a changed
// review, not a bigger grant.
func TestConnectorInstallApprovedTooBig(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	x := xsetup(t, w)
	x.release("ghcr.io/acme/dns:1", dg("a"), xManifest("1.0.0", "addresses.read"))
	in := installIn(nil, "ghcr.io/acme/dns:1", dg("a"))
	in.Approved = []string{"addresses.read", "nodes.read"}
	_, err := w.orch.InstallConnector(context.Background(), adminP(), in)
	var inv errs.Invalid
	if !errors.As(err, &inv) || inv.Field != "approved" || !strings.Contains(err.Error(), "nodes.read") {
		t.Fatalf("install: %v", err)
	}
	if x.copiesLen() != 0 {
		t.Fatal("imported before the approval was checked")
	}
}

// A permission only the server may grant is refused at org level, and the
// review never offers it.
func TestConnectorServerOnlyPermission(t *testing.T) {
	w := newConnWorld(t) // not parallel: it adds a permission to the global list
	x := xsetup(t, w)
	old := extmanifest.Permissions
	extmanifest.Permissions = append(slices.Clone(old), extmanifest.Permission{Name: "logins.read", Words: "Sees logins", Dangerous: true, ServerOnly: true})
	t.Cleanup(func() { extmanifest.Permissions = old })
	m := strings.Replace(string(xManifest("1.0.0", "addresses.read")), "permissions:\n", "permissions:\n  - name: logins.read\n    reason: To check them.\n", 1)
	x.release("ghcr.io/acme/dns:1", dg("a"), []byte(m))
	oa := acmeID(t, w.twoNodes)
	if _, err := w.orch.PlanConnectorInstall(context.Background(), ownerP(oa), ConnectorPlanIn{OrgID: &oa, Image: "ghcr.io/acme/dns:1"}); !errors.As(err, new(errs.Refused)) {
		t.Fatalf("org level plan: %v", err)
	}
	p, err := w.orch.PlanConnectorInstall(context.Background(), adminP(), ConnectorPlanIn{Image: "ghcr.io/acme/dns:1"})
	must(t, err)
	if !p.Permissions[0].ServerOnly || !p.Permissions[0].Dangerous {
		t.Fatalf("server plan = %+v", p.Permissions)
	}
}

// An org's installed kind is offered to that org alone and only that org can
// make a connection of it; another org cannot see it, add it, or manage the
// install. A server level kind is not an org's.
func TestConnectorKindScoping(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	x := xsetup(t, w)
	ctx := context.Background()
	oa, ob := acmeID(t, w.twoNodes), orgB(t, w)
	x.release("ghcr.io/acme/dns:1", dg("a"), xOrgManifest("1.0.0", allPerms...))
	x.release("ghcr.io/acme/two:1", dg("e"), xNamed(xOrgManifest("1.0.0", allPerms...), "example-two"))

	v, err := w.orch.InstallConnector(ctx, ownerP(oa), installIn(&oa, "ghcr.io/acme/dns:1", dg("a")))
	must(t, err)
	if v.Level != "org" || v.OrgID == nil || *v.OrgID != oa {
		t.Fatalf("install = %+v", v)
	}
	if row, _ := w.orch.extconn.Get(ctx, v.ID); !strings.HasPrefix(row.Image, "localhost:5000/acme/ghcr.io/acme/dns:") {
		t.Fatalf("org import ref = %s", row.Image)
	}
	if !slices.Contains(kindNames(w.orch.ConnectorKindsFor(t.Context(), &oa, "")), v.Kind) {
		t.Fatal("the owning org is not offered its kind")
	}
	for _, other := range []*string{&ob, nil} {
		if slices.Contains(kindNames(w.orch.ConnectorKindsFor(t.Context(), other, "")), v.Kind) {
			t.Fatalf("level %v is offered it", other)
		}
		if _, err := w.orch.ConnectorKindFor(other, v.Kind); !errors.Is(err, errs.ErrNotFound) {
			t.Fatalf("kind for %v: %v", other, err)
		}
		if _, err := w.orch.AddConnector(ctx, ConnectorAdd{OrgID: other, Kind: v.Kind, Values: map[string]string{"token": "t"}}); !errors.Is(err, errs.ErrNotFound) {
			t.Fatalf("add for %v: %v", other, err)
		}
	}
	if _, err := w.orch.AddConnector(ctx, ConnectorAdd{OrgID: &oa, Kind: v.Kind, Values: map[string]string{"token": "t"}}); err != nil {
		t.Fatalf("the owning org adds it: %v", err)
	}
	// the other org's owner cannot see, change or remove the install
	by := ownerP(ob)
	for name, f := range map[string]func() error{
		"show":   func() error { _, err := w.orch.ConnectorInstallOf(ctx, by, &oa, v.ID); return err },
		"remove": func() error { return w.orch.RemoveConnectorInstall(ctx, by, &oa, v.ID) },
		"limits": func() error { _, err := w.orch.SetConnectorLimits(ctx, by, &oa, v.ID, 100, 1); return err },
		"move":   func() error { _, err := w.orch.MoveConnector(ctx, by, &oa, v.ID, "w1"); return err },
		"list":   func() error { _, err := w.orch.ConnectorInstalls(ctx, by, &oa); return err },
		"plan": func() error {
			_, err := w.orch.PlanConnectorUpdate(ctx, by, &oa, v.ID, ConnectorPlanIn{Image: "ghcr.io/acme/dns:1"})
			return err
		},
		"install": func() error {
			_, err := w.orch.InstallConnector(ctx, by, installIn(&oa, "ghcr.io/acme/dns:1", dg("a")))
			return err
		},
	} {
		if err := f(); !errors.Is(err, errs.ErrNotFound) {
			t.Errorf("%s by another org: %v", name, err)
		}
	}
	for _, other := range []*string{&ob, nil} { // the install is not at that level
		if _, err := w.orch.ConnectorInstallOf(ctx, adminP(), other, v.ID); !errors.Is(err, errs.ErrNotFound) {
			t.Errorf("show at level %v: %v", other, err)
		}
	}
	// a member is below owner, a non admin has no server level
	member := &Principal{User: User{ID: "u-m"}, Access: authz.User{ID: "u-m", Active: true, Roles: map[string]string{oa: "member"}}}
	if _, err := w.orch.ConnectorInstalls(ctx, member, &oa); !errors.As(err, new(errs.Refused)) {
		t.Errorf("member: %v", err)
	}
	if _, err := w.orch.ConnectorInstalls(ctx, ownerP(oa), nil); !errors.As(err, new(errs.Refused)) {
		t.Errorf("owner at server level: %v", err)
	}
	if _, err := w.orch.ConnectorInstalls(ctx, nil, &oa); err == nil {
		t.Error("no principal")
	}
	list, err := w.orch.ConnectorInstalls(ctx, ownerP(oa), &oa)
	must(t, err)
	if len(list) != 1 || list[0].Connections != 1 {
		t.Fatalf("list = %+v", list)
	}
	// a node no placement opens to the org is refused
	if _, err := w.orch.MoveConnector(ctx, ownerP(oa), &oa, v.ID, "w1"); !errors.As(err, new(errs.Invalid)) {
		t.Errorf("move to a node closed to the org: %v", err)
	}
	if _, err := w.orch.InstallConnector(ctx, ownerP(oa), ConnectorInstallIn{OrgID: &oa, Image: "ghcr.io/acme/two:1", Digest: dg("e"), Approved: allPerms, NodeID: "w1"}); !errors.As(err, new(errs.Invalid)) {
		t.Errorf("install on a node closed to the org: %v", err)
	}
	pl, err := w.orch.PlanConnectorInstall(ctx, ownerP(oa), ConnectorPlanIn{OrgID: &oa, Image: "ghcr.io/acme/two:1"})
	must(t, err)
	if pl.SeesProviderLogins || len(pl.Nodes) != 1 || pl.Nodes[0].ID != w.ctl.ID {
		t.Fatalf("org plan = %+v", pl)
	}
}

// Every stored install gets its kind at start; one whose manifest no longer
// parses opens a problem and is skipped, the other still works.
func TestConnectorKindsAtStart(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	good, err := w.orch.extconn.Create(ctx, store.ConnectorInstall{Name: "example-dns", Label: "Example DNS", Image: "localhost:5000/stackr.system/x:1", Digest: dg("a"), Manifest: string(example.Manifest), NodeID: w.ctl.ID, Port: 8080, MemoryMB: 64, CPULimit: 0.25})
	must(t, err)
	bad, err := w.orch.extconn.Create(ctx, store.ConnectorInstall{Name: "old", Label: "Old one", Image: "localhost:5000/stackr.system/y:1", Digest: dg("b"), Manifest: "contract: 9\nname: old\n", NodeID: w.ctl.ID, Port: 8080, MemoryMB: 64, CPULimit: 0.25})
	must(t, err)

	w.orch.registerInstalledKinds(ctx)
	names := kindNames(w.orch.ConnectorKindsFor(t.Context(), nil, ""))
	if !slices.Contains(names, "x-"+good.ID) || slices.Contains(names, "x-"+bad.ID) {
		t.Fatalf("kinds = %v", names)
	}
	if !w.orch.hasProblem(ctx, "alert.xconn."+bad.ID+".manifest") || w.orch.hasProblem(ctx, "alert.xconn."+good.ID+".manifest") {
		t.Fatal("problems are wrong")
	}
	// the container is down: the kind exists, its calls say try again later
	_, err = w.orch.AddConnector(ctx, ConnectorAdd{Kind: "x-" + good.ID, Values: map[string]string{"token": "t"}})
	if err == nil || !adapter.IsRetry(err) && !errors.As(err, new(errs.Conflict)) {
		t.Fatalf("a call to a down connector: %v", err)
	}
	v := w.orch.installView(ctx, bad)
	if v.ManifestOK || len(v.Problems) != 1 || v.Problems[0].Name != "manifest" {
		t.Fatalf("broken view = %+v", v)
	}
	// removing the install clears its problem
	must(t, w.orch.RemoveConnectorInstall(ctx, adminP(), nil, bad.ID))
	if w.orch.hasProblem(ctx, "alert.xconn."+bad.ID+".manifest") {
		t.Fatal("problem survived the remove")
	}
}

// An update whose new version does not get healthy puts the old digest,
// manifest, permissions and kind back, and says so.
func TestConnectorUpdateRollback(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	x := xsetup(t, w)
	ctx := context.Background()
	adm := adminP()
	x.release("ghcr.io/acme/dns:1", dg("a"), xManifest("1.0.0", "addresses.read"))
	x.release("ghcr.io/acme/dns:2", dg("b"), xManifest("2.0.0", allPerms...))
	in := installIn(nil, "ghcr.io/acme/dns:1", dg("a"))
	in.Approved = []string{"addresses.read"}
	in.Source = "ghcr.io/acme/dns:1"
	v, err := w.orch.InstallConnector(ctx, adm, in)
	must(t, err)
	before, _ := w.orch.extconn.Get(ctx, v.ID)
	if before.Source != "ghcr.io/acme/dns:1" {
		t.Fatalf("source = %q", before.Source)
	}

	x.sick = func(image string) bool { return strings.HasSuffix(image, "@"+dg("b")) }
	_, err = w.orch.UpdateConnectorInstall(ctx, adm, nil, v.ID, ConnectorUpdateIn{Image: "ghcr.io/acme/dns:2", Source: "ghcr.io/acme/dns:2", Digest: dg("b"), Approved: allPerms})
	if err == nil || !strings.Contains(err.Error(), "waiting for it to answer") || !strings.Contains(err.Error(), "The old version is running again") {
		t.Fatalf("update: %v", err)
	}
	after, _ := w.orch.extconn.Get(ctx, v.ID)
	if after.Digest != dg("a") || after.Manifest != before.Manifest || after.Image != before.Image || after.Port != before.Port || after.Source != before.Source {
		t.Fatalf("row not restored: %+v", after)
	}
	gs, _ := w.orch.extconn.Grants(ctx, v.ID)
	if len(gs) != 1 || gs[0].Permission != "addresses.read" {
		t.Fatalf("grants = %+v", gs)
	}
	last := w.ctlFake.Specs[len(w.ctlFake.Specs)-1]
	if !strings.HasSuffix(last.Image, "@"+dg("a")) {
		t.Fatalf("running image = %s", last.Image)
	}
	if k, ok := w.orch.kinds.Get(v.Kind); !ok || k.Label() != "Example DNS" {
		t.Fatal("the kind is gone")
	}
	if got, _ := w.orch.ConnectorInstallOf(ctx, adm, nil, v.ID); got.Version != "1.0.0" || !got.Running {
		t.Fatalf("view after rollback = %+v", got)
	}
}

// A different connector under the same name is not an update.
func TestConnectorUpdateOtherConnector(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	x := xsetup(t, w)
	ctx := context.Background()
	x.release("ghcr.io/acme/dns:1", dg("a"), xManifest("1.0.0", allPerms...))
	v, err := w.orch.InstallConnector(ctx, adminP(), installIn(nil, "ghcr.io/acme/dns:1", dg("a")))
	must(t, err)
	other := strings.Replace(string(xManifest("1.0.0", allPerms...)), "name: example-dns", "name: another", 1)
	x.release("ghcr.io/acme/other:1", dg("e"), []byte(other))
	if _, err := w.orch.PlanConnectorUpdate(ctx, adminP(), nil, v.ID, ConnectorPlanIn{Image: "ghcr.io/acme/other:1"}); !errors.As(err, new(errs.Conflict)) {
		t.Fatalf("plan: %v", err)
	}
	if _, err := w.orch.UpdateConnectorInstall(ctx, adminP(), nil, v.ID, ConnectorUpdateIn{Image: "ghcr.io/acme/dns:1", Digest: dg("a"), Approved: allPerms}); !errors.As(err, new(errs.Conflict)) {
		t.Fatalf("same version: %v", err)
	}
}

// A move to a node that cannot take it, and limits the node cannot give,
// change nothing.
func TestConnectorMoveAndLimitsRefused(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	x := xsetup(t, w)
	ctx := context.Background()
	x.release("ghcr.io/acme/dns:1", dg("a"), xManifest("1.0.0", allPerms...))
	v, err := w.orch.InstallConnector(ctx, adminP(), installIn(nil, "ghcr.io/acme/dns:1", dg("a")))
	must(t, err)

	w.node.err = errors.New("node says no")
	if _, err := w.orch.MoveConnector(ctx, adminP(), nil, v.ID, "w1"); err == nil {
		t.Fatal("move to a broken node")
	}
	w.node.err = nil
	if cur, _ := w.orch.extconn.Get(ctx, v.ID); cur.NodeID != w.ctl.ID {
		t.Fatalf("node = %s", cur.NodeID)
	}
	w.ctlFake.Host = docker.HostInfo{CPUs: 2, MemBytes: 512 << 20}
	if _, err := w.orch.SetConnectorLimits(ctx, adminP(), nil, v.ID, 1024, 1); !errors.As(err, new(errs.Invalid)) {
		t.Fatalf("limits above the host: %v", err)
	}
	if cur, _ := w.orch.extconn.Get(ctx, v.ID); cur.MemoryMB != 64 {
		t.Fatalf("memory = %d", cur.MemoryMB)
	}
	if _, err := w.orch.MoveConnector(ctx, adminP(), nil, v.ID, "nowhere"); !errors.As(err, new(errs.Invalid)) {
		t.Fatalf("unknown node: %v", err)
	}
}

// A client that hangs up in the middle of the wait does not roll back an
// install that was going well.
func TestConnectorInstallSurvivesHangUp(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	x := xsetup(t, w)
	x.release("ghcr.io/acme/dns:1", dg("a"), xManifest("1.0.0", allPerms...))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	calls := 0
	x.sick = func(string) bool {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 2 {
			cancel() // the client gives up while the connector is still starting
		}
		return calls < 4
	}
	v, err := w.orch.InstallConnector(ctx, adminP(), installIn(nil, "ghcr.io/acme/dns:1", dg("a")))
	if err != nil || !v.Running {
		t.Fatalf("install after a hang up: %+v %v", v, err)
	}
	if _, ok := w.orch.kinds.Get(v.Kind); !ok {
		t.Fatal("the kind was not added")
	}
}

// An org level install may have the dns job: plan, install and update take it,
// and at start an org row with it gets a kind owned by its org, whose domains
// are proven before they are managed.
func TestConnectorOrgInstallMayHaveDNS(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	x := xsetup(t, w)
	ctx := context.Background()
	oa := acmeID(t, w.twoNodes)
	x.release("ghcr.io/acme/dns:1", dg("a"), xManifest("1.0.0", allPerms...))
	x.release("ghcr.io/acme/ui:1", dg("b"), xNamed(xOrgManifest("1.0.0", allPerms...), "example-ui"))
	x.release("ghcr.io/acme/ui:2", dg("c"), xNamed(xManifest("1.1.0", allPerms...), "example-ui"))

	pl, err := w.orch.PlanConnectorInstall(ctx, ownerP(oa), ConnectorPlanIn{OrgID: &oa, Image: "ghcr.io/acme/dns:1"})
	must(t, err)
	if !slices.ContainsFunc(pl.Jobs, func(j ConnectorJob) bool { return j.Name == "dns" }) {
		t.Fatalf("plan jobs = %+v", pl.Jobs)
	}
	v, err := w.orch.InstallConnector(ctx, ownerP(oa), installIn(&oa, "ghcr.io/acme/dns:1", dg("a")))
	must(t, err)
	e, ok := w.orch.kinds.Entry(v.Kind)
	if !ok || e.Owner.Scope != connectors.OrgScope || !slices.Contains(connectors.Caps(e.Kind), connectors.CapDNS) || !w.orch.needsProof(v.Kind) {
		t.Fatalf("kind entry = %+v %v", e, ok)
	}
	u, err := w.orch.InstallConnector(ctx, ownerP(oa), installIn(&oa, "ghcr.io/acme/ui:1", dg("b")))
	must(t, err)
	if _, err = w.orch.PlanConnectorUpdate(ctx, ownerP(oa), &oa, u.ID, ConnectorPlanIn{Image: "ghcr.io/acme/ui:2"}); err != nil {
		t.Fatalf("update plan: %v", err)
	}
	_, err = w.orch.UpdateConnectorInstall(ctx, ownerP(oa), &oa, u.ID, ConnectorUpdateIn{Image: "ghcr.io/acme/ui:2", Digest: dg("c"), Approved: allPerms})
	must(t, err)
	// start up: an org row whose manifest has dns
	row, err := w.orch.extconn.Create(ctx, store.ConnectorInstall{OrgID: &oa, Name: "example-dns", Label: "Example DNS", Image: "localhost:5000/acme/x:1", Digest: dg("d"), Manifest: string(example.Manifest), NodeID: w.ctl.ID, Port: 8080, MemoryMB: 64, CPULimit: 0.25})
	must(t, err)
	w.orch.registerInstalledKinds(ctx)
	if e, ok := w.orch.kinds.Entry("x-" + row.ID); !ok || e.Owner.Scope != connectors.OrgScope || w.orch.hasProblem(ctx, "alert.xconn."+row.ID+".manifest") {
		t.Fatal("the org row with dns got no kind or a problem")
	}
}

// One install per connector name per level: a second is refused at the plan
// and at the install with a sentence that says to update, an update of the
// install itself is not a second one, and the same name at the server, in an
// org and in another org is allowed.
func TestConnectorOneInstallPerNamePerLevel(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	x := xsetup(t, w)
	ctx := context.Background()
	oa, ob := acmeID(t, w.twoNodes), orgB(t, w)
	x.release("ghcr.io/acme/dns:1", dg("a"), xOrgManifest("1.0.0", allPerms...))
	x.release("ghcr.io/acme/dns:2", dg("b"), xOrgManifest("1.1.0", allPerms...))
	x.release("ghcr.io/acme/dns:3", dg("c"), xManifest("1.0.0", allPerms...))

	v, err := w.orch.InstallConnector(ctx, ownerP(oa), installIn(&oa, "ghcr.io/acme/dns:1", dg("a")))
	must(t, err)
	const want = "Example DNS is already installed here. Update it instead."
	if _, err := w.orch.PlanConnectorInstall(ctx, ownerP(oa), ConnectorPlanIn{OrgID: &oa, Image: "ghcr.io/acme/dns:2"}); err == nil || err.Error() != want {
		t.Fatalf("plan of a second install: %v", err)
	}
	if _, err := w.orch.InstallConnector(ctx, ownerP(oa), installIn(&oa, "ghcr.io/acme/dns:2", dg("b"))); err == nil || err.Error() != want {
		t.Fatalf("second install: %v", err)
	}
	if rows, _ := w.orch.extconn.ListByOrg(ctx, oa); len(rows) != 1 {
		t.Fatalf("installs of the org = %d", len(rows))
	}
	// its own update is not a second install
	if _, err := w.orch.PlanConnectorUpdate(ctx, ownerP(oa), &oa, v.ID, ConnectorPlanIn{Image: "ghcr.io/acme/dns:2"}); err != nil {
		t.Fatalf("update plan: %v", err)
	}
	_, err = w.orch.UpdateConnectorInstall(ctx, ownerP(oa), &oa, v.ID, ConnectorUpdateIn{Image: "ghcr.io/acme/dns:2", Digest: dg("b"), Approved: allPerms})
	must(t, err)
	// another org and the server may have their own
	if _, err := w.orch.InstallConnector(ctx, ownerP(ob), installIn(&ob, "ghcr.io/acme/dns:2", dg("b"))); err != nil {
		t.Fatalf("other org: %v", err)
	}
	if _, err := w.orch.InstallConnector(ctx, adminP(), installIn(nil, "ghcr.io/acme/dns:3", dg("c"))); err != nil {
		t.Fatalf("server: %v", err)
	}
	if _, err := w.orch.PlanConnectorInstall(ctx, adminP(), ConnectorPlanIn{Image: "ghcr.io/acme/dns:3"}); err == nil || err.Error() != want {
		t.Fatalf("second at the server: %v", err)
	}
}

// An install held up at one org does not block an install at another org or
// at the server.
func TestConnectorInstallLockIsPerLevel(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	x := xsetup(t, w)
	ctx := context.Background()
	oa, ob := acmeID(t, w.twoNodes), orgB(t, w)
	x.release("ghcr.io/acme/slow:1", dg("a"), xOrgManifest("1.0.0", allPerms...))
	x.release("ghcr.io/acme/fast:1", dg("b"), xOrgManifest("1.0.0", allPerms...))
	x.release("ghcr.io/acme/dns:1", dg("c"), xManifest("1.0.0", allPerms...))
	inside, release := make(chan struct{}), make(chan struct{})
	x.beforeRead = func(ref string) {
		if strings.Contains(ref, "/slow") {
			close(inside)
			<-release
		}
	}
	held := make(chan error, 1)
	go func() {
		_, err := w.orch.InstallConnector(ctx, ownerP(oa), installIn(&oa, "ghcr.io/acme/slow:1", dg("a")))
		held <- err
	}()
	<-inside
	done := make(chan error, 2)
	go func() {
		_, err := w.orch.InstallConnector(ctx, ownerP(ob), installIn(&ob, "ghcr.io/acme/fast:1", dg("b")))
		done <- err
	}()
	go func() {
		_, err := w.orch.InstallConnector(ctx, adminP(), installIn(nil, "ghcr.io/acme/dns:1", dg("c")))
		done <- err
	}()
	for range 2 {
		select {
		case err := <-done:
			must(t, err)
		case <-time.After(10 * time.Second):
			t.Fatal("an install at another level waited for the held one")
		}
	}
	// the same level waits for the held one
	same := make(chan struct{})
	go func() {
		_, _ = w.orch.InstallConnector(ctx, ownerP(oa), installIn(&oa, "ghcr.io/acme/fast:1", dg("b"))) // its end is not the point, its order is
		close(same)
	}()
	select {
	case <-same:
		t.Fatal("an install at the same level did not wait for the held one")
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	must(t, <-held)
	<-same
}

// A server level connector's image is nobody's tile image: an org cannot
// deploy it or have a node load it for them.
func TestConnectorServerImageIsNoOrgs(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	oa := acmeID(t, w.twoNodes)
	ref := "localhost:5000/stackr.connectors/ghcr.io/acme/dns:sha256-aaaa"
	if err := w.orch.ownClusterRef(ctx, oa, ref); !errors.As(err, new(errs.Refused)) {
		t.Errorf("deploying it: %v", err)
	}
	if _, err := w.orch.clusterImage(docker.WithPullOrg(ctx, "acme"), "stackr.connectors/ghcr.io/acme/dns", "sha256-aaaa", "amd64"); !errors.As(err, new(errs.Refused)) {
		t.Errorf("loading it for the org: %v", err)
	}
}

// A connection of a kind an org installed cannot become a server connection.
func TestMakeServerRefusesOrgKind(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	x := xsetup(t, w)
	ctx := context.Background()
	oa := acmeID(t, w.twoNodes)
	x.release("ghcr.io/acme/ui:1", dg("a"), xOrgManifest("1.0.0", allPerms...))
	v, err := w.orch.InstallConnector(ctx, ownerP(oa), installIn(&oa, "ghcr.io/acme/ui:1", dg("a")))
	must(t, err)
	c, err := w.orch.AddConnector(ctx, ConnectorAdd{OrgID: &oa, Kind: v.Kind, Values: map[string]string{"token": "t"}})
	must(t, err)
	if _, err := w.orch.MakeServerConnector(ctx, oa, c.Connector.ID); !errors.As(err, new(errs.Refused)) {
		t.Fatalf("move: %v", err)
	}
	if row, _ := w.orch.store.Connectors.Get(ctx, c.Connector.ID); row.OrgID == nil {
		t.Fatal("the connection moved")
	}
}

// An update writes the row, the token and the permissions in one go: a
// failing permission write leaves the old version, token and permissions.
func TestConnectorUpdateSavesInOneTransaction(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	x := xsetup(t, w)
	ctx := context.Background()
	x.release("ghcr.io/acme/dns:1", dg("a"), xManifest("1.0.0", "addresses.read"))
	in := installIn(nil, "ghcr.io/acme/dns:1", dg("a"))
	in.Approved = []string{"addresses.read"}
	v, err := w.orch.InstallConnector(ctx, adminP(), in)
	must(t, err)
	before, _ := w.orch.extconn.Get(ctx, v.ID)
	row := before
	row.Digest = "sha256:" + strings.Repeat("b", 64)
	dup := []store.ConnectorGrant{{Permission: "nodes.read"}, {Permission: "nodes.read"}}
	if err := w.orch.saveVersion(ctx, row, dup); err == nil {
		t.Fatal("a duplicate permission was saved")
	}
	after, _ := w.orch.extconn.Get(ctx, v.ID)
	if after.Digest != before.Digest || after.TokenHash != before.TokenHash {
		t.Fatalf("a half written update: digest %s, token changed %v", after.Digest, after.TokenHash != before.TokenHash)
	}
	gs, _ := w.orch.extconn.Grants(ctx, v.ID)
	if len(gs) != 1 || gs[0].Permission != "addresses.read" {
		t.Fatalf("grants changed: %v", gs)
	}
	ok := []store.ConnectorGrant{{Permission: "nodes.read"}}
	must(t, w.orch.saveVersion(ctx, row, ok))
	after, _ = w.orch.extconn.Get(ctx, v.ID)
	gs, _ = w.orch.extconn.Grants(ctx, v.ID)
	if after.Digest != row.Digest || after.TokenHash == before.TokenHash || len(gs) != 1 || gs[0].Permission != "nodes.read" {
		t.Fatalf("the update was not written whole: %v", gs)
	}
}

// An installed connector cannot pose as a built in kind by its label.
func TestConnectorRefusesBuiltinLabel(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	x := xsetup(t, w)
	ctx := context.Background()
	m := strings.Replace(string(xManifest("1.0.0", allPerms...)), "label: Example DNS", "label: \"  CLOUDFLARE \"", 1)
	x.release("ghcr.io/acme/dns:1", dg("a"), []byte(m))
	_, err := w.orch.PlanConnectorInstall(ctx, adminP(), ConnectorPlanIn{Image: "ghcr.io/acme/dns:1"})
	var inv errs.Invalid
	if !errors.As(err, &inv) || !strings.Contains(inv.Msg, "label") {
		t.Fatalf("plan: %v", err)
	}
}

// A multi platform image whose manifest differs on the node's CPU type is
// refused at install and at update; the same manifest passes.
func TestConnectorManifestDiffersOnNodePlatform(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	x := xsetup(t, w)
	ctx := context.Background()
	other := "arm64"
	if runtime.GOARCH == "arm64" {
		other = "amd64"
	}
	w.wFake.Host.Arch = other
	x.byArch = map[string][]byte{}
	x.release("ghcr.io/acme/dns:1", dg("a"), xManifest("1.0.0", allPerms...))
	x.release("ghcr.io/acme/dns:2", dg("b"), xManifest("2.0.0", allPerms...))
	x.release("ghcr.io/acme/dns:3", dg("c"), xManifest("3.0.0", allPerms...))
	x.byArch[other+"|"+dg("a")] = xManifest("1.0.0", "addresses.read")
	x.byArch[other+"|"+dg("b")] = x.manifests[dg("b")]
	in := installIn(nil, "ghcr.io/acme/dns:1", dg("a"))
	in.NodeID = "w1"
	_, err := w.orch.InstallConnector(ctx, adminP(), in)
	if err == nil || !strings.Contains(err.Error(), "manifest is different on that node's platform") {
		t.Fatalf("install: %v", err)
	}
	in = installIn(nil, "ghcr.io/acme/dns:2", dg("b"))
	in.NodeID = "w1"
	v, err := w.orch.InstallConnector(ctx, adminP(), in)
	must(t, err)
	x.byArch[other+"|"+dg("c")] = xManifest("3.0.0", "addresses.read")
	_, err = w.orch.UpdateConnectorInstall(ctx, adminP(), nil, v.ID, ConnectorUpdateIn{Image: "ghcr.io/acme/dns:3", Digest: dg("c"), Approved: allPerms})
	if err == nil || !strings.Contains(err.Error(), "manifest is different on that node's platform") {
		t.Fatalf("update: %v", err)
	}
}

// vanishingKind is a kind whose setup removes the kind, as a remove of its
// install does while a connection is being added.
type vanishingKind struct {
	xKindT
	o *Orchestrator
}

func (k vanishingKind) New() connectors.Conn { return vanishingConn{k.o, k.Name()} }

type vanishingConn struct {
	o    *Orchestrator
	name string
}

func (c vanishingConn) Setup(map[string]string) error { c.o.RemoveConnectorKind(c.name); return nil }
func (vanishingConn) Name() string                    { return "x" }

type xKindT struct{ name string }

func (k xKindT) Name() string           { return k.name }
func (xKindT) Label() string            { return "X" }
func (xKindT) Hint() string             { return "" }
func (xKindT) Steps() []connectors.Step { return nil }
func (k xKindT) New() connectors.Conn   { return nil }

// A connection saved after its kind was removed does not stay.
func TestAddConnectorUndoesWhenItsKindWentMeanwhile(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	must(t, w.orch.AddConnectorKind(vanishingKind{xKindT{"x-gone"}, w.orch}, ConnectorOwner{Scope: connectors.ServerScope}))
	if _, err := w.orch.AddConnector(ctx, ConnectorAdd{Kind: "x-gone"}); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("add: %v", err)
	}
	if n, _ := w.orch.connectionsOf(ctx, "x-gone"); n != 0 {
		t.Fatalf("%d connections of a kind that is gone", n)
	}
}

// A connection whose kind is not loaded is not "direct": zoneIngress says so,
// while a connection that is really gone still reads as none.
func TestZoneIngressKindGoneIsNotDirect(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	must(t, w.orch.store.Connectors.Create(ctx, store.Connector{
		ID: "c-gone", Kind: "x-gone", Name: "x", Host: "x", Settings: "{}", Capabilities: store.StringList{"dns"}, CreatedAt: time.Now(),
	}))
	v, err := w.orch.zoneIngress(ctx, store.DNSDomain{ConnectorID: "c-gone", Name: "a.dev"}, ingressMemo{})
	if err != nil || !v.kindGone || v.offered() != nil {
		t.Fatalf("kind gone: %+v %v", v, err)
	}
	v, err = w.orch.zoneIngress(ctx, store.DNSDomain{ConnectorID: "no-such", Name: "a.dev"}, ingressMemo{})
	if err != nil || v.kindGone {
		t.Fatalf("connection deleted: %+v %v", v, err)
	}
}

// A move to a node of a CPU type the manifest was not checked for is refused;
// a node of the install's own type is fine.
func TestConnectorMoveNeedsACheckedPlatform(t *testing.T) {
	t.Parallel()
	other := "arm64"
	if runtime.GOARCH == "arm64" {
		other = "amd64"
	}
	for arch, want := range map[string]bool{other: false, runtime.GOARCH: true} {
		w := newConnWorld(t)
		x := xsetup(t, w)
		ctx := context.Background()
		x.release("ghcr.io/acme/dns:1", dg("a"), xManifest("1.0.0", allPerms...))
		v, err := w.orch.InstallConnector(ctx, adminP(), installIn(nil, "ghcr.io/acme/dns:1", dg("a")))
		must(t, err)
		w.wFake.Host.Arch = arch
		_, err = w.orch.MoveConnector(ctx, adminP(), nil, v.ID, "w1")
		if want && err != nil {
			t.Fatalf("move to %s: %v", arch, err)
		}
		if !want && (err == nil || !strings.Contains(err.Error(), "another CPU type")) {
			t.Fatalf("move to %s: %v", arch, err)
		}
	}
}

// delSpy watches the install store: Get can cancel the request, Delete
// records whether its context was alive and can fail.
type delSpy struct {
	store.ConnectorInstallStore
	on        atomic.Bool // pass through until the test arms the spy
	gets      int
	onGet     func(n int)
	delErr    error
	delCtxErr error
}

func (d *delSpy) Get(ctx context.Context, id string) (store.ConnectorInstall, error) {
	if d.on.Load() {
		d.gets++
		if d.onGet != nil {
			d.onGet(d.gets)
		}
	}
	return d.ConnectorInstallStore.Get(ctx, id)
}

func (d *delSpy) Delete(ctx context.Context, id string) error {
	if !d.on.Load() {
		return d.ConnectorInstallStore.Delete(ctx, id)
	}
	d.delCtxErr = ctx.Err()
	if d.delErr != nil {
		return d.delErr
	}
	return d.ConnectorInstallStore.Delete(ctx, id)
}

// spyInstalls puts spy in front of the install store when the Orchestrator is
// built.
func spyInstalls(spy *delSpy) Option {
	return withSetup(func(o *Orchestrator) {
		spy.ConnectorInstallStore = o.store.ConnectorInstalls
		o.extconn = extconn.New(spy, o.store.ConnectorGrants, o.store.ConnectorKV)
	})
}

func installOn(t *testing.T, w *connWorld, nodeID string) ConnectorInstallView {
	t.Helper()
	x := xsetup(t, w)
	x.release("ghcr.io/acme/dns:1", dg("a"), xManifest("1.0.0", allPerms...))
	in := installIn(nil, "ghcr.io/acme/dns:1", dg("a"))
	in.NodeID = nodeID
	v, err := w.orch.InstallConnector(context.Background(), adminP(), in)
	must(t, err)
	return v
}

// An install whose node is offline or forgotten can still be removed; the
// container it left behind goes, with its network, when the node is back.
func TestConnectorRemoveWithTheNodeGone(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"offline", "forgotten"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			w := newConnWorld(t)
			ctx := context.Background()
			v := installOn(t, w, "w1")
			n, err := w.st.Nodes.Get(ctx, "w1")
			must(t, err)
			if how == "offline" {
				n.Status = node.StatusOffline
				must(t, w.st.Nodes.Update(ctx, n))
			} else {
				must(t, w.st.Nodes.Delete(ctx, "w1"))
			}
			before := len(w.wFake.Calls())
			must(t, w.orch.RemoveConnectorInstall(ctx, adminP(), nil, v.ID))
			if _, err := w.orch.extconn.Get(ctx, v.ID); !errors.Is(err, errs.ErrNotFound) {
				t.Fatalf("row after remove: %v", err)
			}
			if len(w.wFake.Calls()) != before {
				t.Fatalf("the gone node was asked: %v", callNames(w.wFake)[before:])
			}
			if how == "forgotten" {
				return
			}
			w.wFake.Locked(func() { w.wFake.Networks = append(w.wFake.Networks, worker.ConnectorNetwork(v.ID)) })
			n.Status = node.StatusOnline
			must(t, w.st.Nodes.Update(ctx, n))
			w.orch.reconcileConnectors(ctx)
			if !sawCall(w.wFake, "StopRemove(") || !sawCall(w.wFake, "RemoveNetwork("+worker.ConnectorNetwork(v.ID)) {
				t.Fatalf("the node that came back kept the container or network: %v", callNames(w.wFake))
			}
		})
	}
}

// A row that cannot be deleted leaves the install whole: its kind is back.
func TestConnectorRemoveDeleteFailsKeepsTheKind(t *testing.T) {
	t.Parallel()
	spy := &delSpy{delErr: errors.New("disk full")}
	w := newConnWorld(t, spyInstalls(spy))
	ctx := context.Background()
	v := installOn(t, w, "")
	spy.on.Store(true)
	if err := w.orch.RemoveConnectorInstall(ctx, adminP(), nil, v.ID); err == nil {
		t.Fatal("the delete failed and the remove did not")
	}
	if _, ok := w.orch.kinds.Get(v.Kind); !ok {
		t.Fatal("the kind stayed gone while the install lives")
	}
}

// A request that ends part way does not stop the remove before the row goes.
func TestConnectorRemoveSurvivesACutRequest(t *testing.T) {
	t.Parallel()
	spy := &delSpy{}
	w := newConnWorld(t, spyInstalls(spy))
	v := installOn(t, w, "")
	ctx, cut := context.WithCancel(context.Background())
	defer cut()
	spy.onGet = func(n int) {
		if n == 2 { // the read under the level lock, after the auth read
			cut()
		}
	}
	spy.on.Store(true)
	must(t, w.orch.RemoveConnectorInstall(ctx, adminP(), nil, v.ID))
	if spy.delCtxErr != nil {
		t.Fatalf("the row was deleted on the request's context: %v", spy.delCtxErr)
	}
}

// The image of an install or an update is copied through the guarded client
// of the registry reads, so its registry cannot send a blob fetch to an
// internal address.
func TestConnectorImportUsesTheGuardedTransport(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	x := xsetup(t, w)
	ctx := context.Background()
	x.release("ghcr.io/acme/dns:1", dg("a"), xManifest("1.0.0", allPerms...))
	x.release("ghcr.io/acme/dns:2", dg("b"), xManifest("2.0.0", allPerms...))
	v, err := w.orch.InstallConnector(ctx, adminP(), installIn(nil, "ghcr.io/acme/dns:1", dg("a")))
	must(t, err)
	_, err = w.orch.UpdateConnectorInstall(ctx, adminP(), nil, v.ID, ConnectorUpdateIn{Image: "ghcr.io/acme/dns:2", Digest: dg("b"), Approved: allPerms})
	must(t, err)
	if len(x.guarded) != 2 || !x.guarded[0] || !x.guarded[1] {
		t.Fatalf("copies through the guarded transport: %v", x.guarded)
	}
}

// While an update runs its old digest is held for the registry sweep (the
// row holds the new one by then), and not after.
func TestConnectorUpdateHoldsTheOldDigest(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	x := xsetup(t, w)
	ctx := context.Background()
	x.release("ghcr.io/acme/dns:1", dg("a"), xManifest("1.0.0", allPerms...))
	x.release("ghcr.io/acme/dns:2", dg("b"), xManifest("2.0.0", allPerms...))
	v, err := w.orch.InstallConnector(ctx, adminP(), installIn(nil, "ghcr.io/acme/dns:1", dg("a")))
	must(t, err)
	var during []string
	x.onCopy = func() { during = w.orch.xinst.heldDigests() }
	_, err = w.orch.UpdateConnectorInstall(ctx, adminP(), nil, v.ID, ConnectorUpdateIn{Image: "ghcr.io/acme/dns:2", Digest: dg("b"), Approved: allPerms})
	must(t, err)
	if len(during) != 1 || during[0] != dg("a") {
		t.Fatalf("held during the update: %v", during)
	}
	if left := w.orch.xinst.heldDigests(); len(left) != 0 {
		t.Fatalf("held after the update: %v", left)
	}
}

// whenKind has a mode choice, a field for each mode and a required one that
// only shows in headscale mode; it keeps what its setup was given.
type whenKind struct {
	xKindT
	got *map[string]string
}

func (whenKind) Steps() []connectors.Step {
	hs := &connectors.When{Field: "mode", Equals: "headscale"}
	return []connectors.Step{{Title: "Connect", Fields: []connectors.Field{
		{Name: "mode", Label: "Mode", Type: connectors.FieldChoice, Choices: []string{"tailscale", "headscale"}},
		{Name: "client", Label: "Client", Type: connectors.FieldText, Optional: true, When: &connectors.When{Field: "mode", Equals: "tailscale"}},
		{Name: "address", Label: "Address", Type: connectors.FieldText, When: hs},
	}}}
}
func (k whenKind) New() connectors.Conn { return whenConn{k.got} }

type whenConn struct{ got *map[string]string }

func (c whenConn) Setup(v map[string]string) error { *c.got = v; return nil }
func (c whenConn) Name() string                    { return "x-" + (*c.got)["mode"] + (*c.got)["address"] }

// A field whose condition is false is neither required nor kept.
func TestAddConnectorDropsHiddenFields(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	var got map[string]string
	must(t, w.orch.AddConnectorKind(whenKind{xKindT{"x-when"}, &got}, ConnectorOwner{Scope: connectors.ServerScope}))
	if _, err := w.orch.AddConnector(ctx, ConnectorAdd{Kind: "x-when", Values: map[string]string{"mode": "tailscale", "client": "id1", "address": "stale.example"}}); err != nil {
		t.Fatalf("hidden required field was demanded: %v", err)
	}
	if got["address"] != "" || got["client"] != "id1" {
		t.Fatalf("saved %v", got)
	}
	if _, err := w.orch.AddConnector(ctx, ConnectorAdd{Kind: "x-when", Values: map[string]string{"mode": "headscale", "client": "id1"}}); err == nil || !strings.Contains(err.Error(), "Enter the address.") {
		t.Fatalf("shown required field not demanded: %v", err)
	}
	if _, err := w.orch.AddConnector(ctx, ConnectorAdd{Kind: "x-when", Values: map[string]string{"mode": "headscale", "client": "id1", "address": "hs.example.org"}}); err != nil {
		t.Fatal(err)
	}
	if got["client"] != "" || got["address"] != "hs.example.org" {
		t.Fatalf("saved %v", got)
	}
}
