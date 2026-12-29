// Package servicetest is the test harness: a real SQLite database in
// t.TempDir() with migrations applied, the Docker fake wired in, and one
// *service.Orchestrator per test. Seed helpers write rows straight through
// the store so a test states its world in a few lines.
package servicetest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/hostdisk"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/user"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
	"github.com/FyrmForge/stackr/internal/worker"
)

// The fake stands in for the daemon everywhere.
var _ service.Docker = (*dockerfake.Fake)(nil)

// Key is the master key every harness uses.
var Key = storetest.Key

// WaitMail returns once the panel's background mail sends have ended, and
// fails the test when they do not in 5s.
func (e *Env) WaitMail(t testing.TB) {
	t.Helper()
	done := make(chan struct{})
	go func() { e.Orch.WaitMail(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("background mail did not end in 5s")
	}
}

type Env struct {
	Orch   *service.Orchestrator
	Docker *dockerfake.Fake
	Store  *store.Store // for seeding and for asserting rows
	Config service.Config
	DNS    *DNS // the fake DNS accounts
	Disk   *DiskRig
}

// DiskRig is the host the disk commands run on: a temp dir as its root and a
// mount table the test writes. Nothing is mounted until Mount says so.
type DiskRig struct {
	Root, Mountinfo string
	mounts          []string
}

const rootMount = "25 1 4094:1 / / rw - ext4 /dev/sda1 rw\n"

func newDiskRig(t *testing.T) *DiskRig {
	t.Helper()
	r := &DiskRig{Root: t.TempDir(), Mountinfo: filepath.Join(t.TempDir(), "mountinfo")}
	r.write(t)
	return r
}

func (r *DiskRig) write(t *testing.T) {
	t.Helper()
	tbl := rootMount
	for i, p := range r.mounts {
		dev, err := hostdisk.DevString(filepath.Join(r.Root, p)) // the opened root must be this device
		must(t, err)
		tbl += fmt.Sprintf("%d 25 %s / %s rw - ext4 /dev/sd%c rw\n", 36+i, dev, p, 'b'+i)
	}
	must(t, os.WriteFile(r.Mountinfo, []byte(tbl), 0o644))
}

// Mount makes path an empty mount point.
func (r *DiskRig) Mount(t *testing.T, path string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Join(r.Root, path), 0o755))
	r.mounts = append(r.mounts, path)
	r.write(t)
}

// Unmount takes path out of the mount table; its files stay, as under a real unmount.
func (r *DiskRig) Unmount(t *testing.T, path string) {
	t.Helper()
	r.mounts = slices.DeleteFunc(r.mounts, func(p string) bool { return p == path })
	r.write(t)
}

// Dir is where path really is, for a test that reads or writes the disk.
func (r *DiskRig) Dir(path string) string { return filepath.Join(r.Root, path) }

// New builds a fresh orchestrator. edit, if given, adjusts the config.
func New(t *testing.T, edit ...func(*service.Config)) *Env {
	t.Helper()
	return NewWith(t, nil, edit...)
}

// NewWith is New with extra options (WithBuild) after the harness's own.
func NewWith(t *testing.T, opts []service.Option, edit ...func(*service.Config)) *Env {
	t.Helper()
	dir := t.TempDir()
	// No conntrack table: the 5 s traffic tick bails before any Docker call,
	// so the fake's call log stays the test's own.
	cfg := service.Config{
		DataDir:    dir,
		DBPath:     filepath.Join(dir, "stackr.db"),
		SecretsKey: Key,
		Conntrack:  filepath.Join(dir, "nf_conntrack"),
	}
	for _, f := range edit {
		f(&cfg)
	}
	if _, err := os.Stat(cfg.DBPath); errors.Is(err, os.ErrNotExist) {
		// The schema, migrated once per binary: the boot's migrate has nothing to run.
		if err := os.WriteFile(cfg.DBPath, storetest.Schema(t), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fake := dockerfake.New()
	dns := &DNS{}
	rig := newDiskRig(t)
	orch, err := service.New(cfg, append([]service.Option{
		service.WithDocker(fake),
		service.WithDiskHost(service.InProcessDisk(hostdisk.Env{Root: rig.Root, Mountinfo: rig.Mountinfo, TempMounts: true})),
		service.WithDNS(dns.open),
		// no mesh, no probe and no real lookup: a test's panel name is nobody's
		service.WithPanelSeams(nil, nil, func(context.Context, string) ([]string, error) { return nil, errors.New("no network in tests") }),
		service.WithVIP(noVIP{}),
		service.WithRegistry(emptyRegistry(t)),
		service.WithHostInterfaces(func() []worker.Iface { return nil }),
		service.WithProxy(func(context.Context, json.RawMessage) error { return nil }),
		service.WithInlineDomainApply(true),
	}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = orch.Close() })
	if len(opts) == 0 {
		// The boot chores: their replan must not land in the middle of a test.
		// Not with options: a test that passes an empty Docker router fills it
		// after New, and the boot upgrade watch runs until it does.
		orch.WaitMail()
	}

	// A second pool on the same file: the orchestrator keeps its store to
	// itself, the harness gets its own.
	return &Env{
		Orch:   orch,
		Docker: fake,
		Store:  open(t, cfg.DBPath),
		Config: cfg,
		DNS:    dns,
		Disk:   rig,
	}
}

// emptyRegistryURL is the address of a registry with no repositories. It
// starts at package init, outside any synctest bubble: a listener made inside
// one is never durably blocked, so fake time would stand still.
var emptyRegistryURL = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte(`{"repositories":[]}`))
})).URL

func emptyRegistry(*testing.T) string { return emptyRegistryURL }

// Store is a fresh migrated store with no orchestrator (storetest.Store).
func Store(t *testing.T) *store.Store {
	return storetest.Store(t)
}

func open(t *testing.T, path string) *store.Store {
	return storetest.Open(t, path)
}

var now = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// User seeds an active user and returns its id.
func (e *Env) User(t *testing.T, email string, admin bool) string {
	t.Helper()
	role := "user"
	if admin {
		role = "admin"
	}
	id := uuid.NewString()
	must(t, e.Store.Users.Create(context.Background(), store.User{
		ID:           id,
		Email:        email,
		PasswordHash: "x",
		Name:         email,
		Role:         role,
		Active:       true,
		Theme:        "system",
		CreatedAt:    now,
		UpdatedAt:    now,
	}))
	return id
}

// Worker seeds an online worker node and a live cert of it signed by the
// root with fingerprint issuer; returns the node id.
func (e *Env) Worker(t *testing.T, name, issuer string) string {
	t.Helper()
	ctx := context.Background()
	id := uuid.NewString()
	must(t, e.Store.Nodes.Create(ctx, store.Node{
		ID: id, Name: name, Slug: name, Role: node.Worker, Tags: "[]", RangeCIDR: "10.209.0.0/16", WGAddress: "10.207.255.2",
		WGPublicKey: "wg-" + name, Status: node.StatusOnline, CreatedAt: now,
	}))
	must(t, e.Store.NodeCerts.Create(ctx, store.NodeCert{
		Serial: hex.EncodeToString([]byte(id))[:16], NodeID: id, Role: "worker", NotAfter: time.Now().Add(90 * 24 * time.Hour),
		Issuer: issuer, CreatedAt: now,
	}))
	return id
}

// Org seeds an org and returns its id.
func (e *Env) Org(t *testing.T, slug string) string {
	t.Helper()
	id, done := uuid.NewString(), now
	must(t, e.Store.Orgs.Create(context.Background(), store.Org{
		ID:          id,
		Name:        slug,
		Slug:        slug,
		EnvColors:   "{}",
		Settings:    "{}",
		SetupDoneAt: &done, // past the setup wizard; a draft comes from CreateOrg
		CreatedAt:   now,
	}))
	return id
}

// Member seeds a membership.
func (e *Env) Member(t *testing.T, orgID, userID, role string) {
	t.Helper()
	must(t, e.Store.OrgMembers.Create(context.Background(), store.OrgMember{
		ID:        uuid.NewString(),
		OrgID:     orgID,
		UserID:    userID,
		Role:      role,
		CreatedAt: now,
	}))
}

// APIKey seeds a key (orgID "" = unbound) and returns its bearer token.
func (e *Env) APIKey(t *testing.T, userID, orgID string) string {
	t.Helper()
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	token := hex.EncodeToString(b)
	var org *string
	if orgID != "" {
		org = &orgID
	}
	must(t, e.Store.APIKeys.Create(context.Background(), store.APIKey{
		ID:        uuid.NewString(),
		UserID:    userID,
		OrgID:     org,
		Name:      "test",
		TokenHash: user.HashToken(token),
		CreatedAt: now,
	}))
	return token
}

// Session opens a browser session for the user and returns its cookie token.
func (e *Env) Session(t *testing.T, userID string) string {
	t.Helper()
	s, err := e.Orch.Sessions().CreateSession(context.Background(), userID, nil)
	must(t, err)
	return s.Token
}

// Tile is a seeded stack "shop", env "dev" and image tile "api" in an org.
type Tile struct{ Stack, Env, ID string }

// Tile seeds shop/dev/api in the org through the verbs.
func (e *Env) Tile(t *testing.T, orgID string) Tile {
	t.Helper()
	ctx := context.Background()
	st, err := e.Orch.CreateStack(ctx, orgID, "shop", "")
	must(t, err)
	en, err := e.Orch.CreateEnv(
		ctx,
		st.ID,
		"dev",
		service.EnvSpec{Type: "static", FromKind: "branch", FromBranch: "main"},
	)
	must(t, err)
	tl, err := e.Orch.CreateTile(ctx, service.Tile{
		StackID:       st.ID,
		EnvironmentID: en.ID,
		Name:          "api",
		Kind:          "image",
		ImageRef:      "nginx:1",
		ContainerPort: 80,
	})
	must(t, err)
	return Tile{Stack: st.ID, Env: en.ID, ID: tl.ID}
}

// Image seeds an image row and returns its id.
func (e *Env) Image(t *testing.T, ref string) string {
	t.Helper()
	id := uuid.NewString()
	must(t, e.Store.Images.Create(context.Background(), store.Image{
		ID:        id,
		Ref:       ref,
		BuiltAt:   &now,
		CreatedAt: now,
	}))
	return id
}

// Connector seeds a connected git connector whose webhook secret is
// secret and returns its id.
func (e *Env) Connector(t *testing.T, orgID, secret string) string {
	t.Helper()
	id := uuid.NewString()
	cfg, err := json.Marshal(map[string]any{
		"id": 1, "slug": "stackr-test", "webhook_secret": secret,
	})
	must(t, err)
	must(t, e.Store.Connectors.Create(context.Background(), store.Connector{
		ID:           id,
		OrgID:        &orgID,
		Kind:         "github",
		Capabilities: store.StringList{"git"},
		Name:         "github",
		Host:         "github.com",
		Settings:     string(cfg),
		CreatedAt:    now,
	}))
	return id
}

// OrgConnector is Connector, set as the connector the org's stacks and tiles
// inherit when they name none.
func (e *Env) OrgConnector(t *testing.T, orgID, secret string) string {
	t.Helper()
	id := e.Connector(t, orgID, secret)
	og, err := e.Store.Orgs.Get(context.Background(), orgID)
	must(t, err)
	og.ConfigConnectorID = id
	must(t, e.Store.Orgs.Update(context.Background(), og))
	return id
}

// ServerConnector seeds a connected server connector (no org, shared with
// none) named name, whose webhook secret is secret, and returns its id.
func (e *Env) ServerConnector(t *testing.T, name, secret string) string {
	t.Helper()
	id := uuid.NewString()
	cfg, err := json.Marshal(map[string]any{
		"id": 2, "slug": "stackr-" + name, "webhook_secret": secret,
	})
	must(t, err)
	must(t, e.Store.Connectors.Create(context.Background(), store.Connector{
		ID:           id,
		Kind:         "github",
		Capabilities: store.StringList{"git"},
		Name:         name,
		Host:         "github.com",
		Settings:     string(cfg),
		CreatedAt:    now,
	}))
	return id
}

// Healthy makes every container the fake runs come up running and
// healthy on the env's network, so a deploy into envID succeeds.
func (e *Env) Healthy(envID string) {
	e.Docker.RunID = "c-healthy"
	e.Docker.Details = map[string]docker.Detail{
		"c-healthy": {
			Running:  true,
			Health:   "healthy",
			Networks: map[string]string{"stackr-env-" + envID: "10.0.0.5"},
		},
	}
}

// FailedJob records a finished, failed deploy of the tile: its status
// word reads "error" until it runs.
func (e *Env) FailedJob(t *testing.T, tileID string) {
	t.Helper()
	fin := time.Now()
	must(t, e.Store.Jobs.Create(context.Background(), store.Job{
		ID:         uuid.NewString(),
		Kind:       "deploy",
		State:      "failed",
		LockSet:    store.StringList{tileID},
		Payload:    "{}",
		CreatedAt:  fin,
		FinishedAt: &fin,
	}))
}

// Bound seeds what a consumer's deploy leaves behind: slice tile
// sliceTileID provisioned on operated tile instanceTileID (once), and
// consumer consumerTileID holding a cred on it at access. The cred's user
// is "<consumer id>_user".
func (e *Env) Bound(t *testing.T, sliceTileID, instanceTileID, consumerTileID, access string) {
	t.Helper()
	ctx := context.Background()
	m, err := e.Store.OperatedInstances.GetByTile(ctx, instanceTileID)
	must(t, err)
	p, err := e.Store.Provisions.GetByTile(ctx, sliceTileID)
	if errors.Is(err, errs.ErrNotFound) {
		p = store.Provision{
			ID:         uuid.NewString(),
			TileID:     sliceTileID,
			InstanceID: m.ID,
			DBName:     "slice_db",
			DBUser:     "slice_owner",
			CreatedAt:  now,
		}
		err = e.Store.Provisions.Create(ctx, p)
	}
	must(t, err)
	must(t, e.Store.Bindings.Create(ctx, store.Binding{
		ID:             uuid.NewString(),
		ProvisionID:    p.ID,
		ConsumerTileID: consumerTileID,
		Access:         access,
		DBUser:         consumerTileID + "_user",
		Outputs:        "{}",
		CreatedAt:      now,
	}))
}

// noVIP stands in for the iptables VIP table, which needs root.
type noVIP struct{}

func (noVIP) Set(context.Context, string, []string, []string) error {
	return nil
}

func (noVIP) Remove(context.Context, string) error {
	return nil
}

// QueuedJob records a queued deploy of the tile that nothing picks up, and
// returns its id.
func (e *Env) QueuedJob(t *testing.T, orgID, tileID string) string {
	t.Helper()
	id := uuid.NewString()
	must(t, e.Store.Jobs.Create(context.Background(), store.Job{
		ID:        id,
		Kind:      "deploy",
		State:     "queued",
		LockSet:   store.StringList{tileID},
		Payload:   `{"org_id":"` + orgID + `"}`,
		CreatedAt: time.Now(),
	}))
	return id
}

// PushJob records a push job of the stack in state at at (errMsg is its
// error), the way a push webhook leaves one, and returns its id.
func (e *Env) PushJob(t *testing.T, stackID, state, errMsg string, at time.Time) string {
	t.Helper()
	id := uuid.NewString()
	must(t, e.Store.Jobs.Create(context.Background(), store.Job{
		ID: id, Kind: "push", State: state, Error: errMsg, LockSet: store.StringList{"push:" + stackID, "push:" + stackID + ":acme/shop@main"}, // the stack, then its repo@branch, as enqueuePush locks
		Payload: "{}", CreatedAt: at, FinishedAt: &at,
	}))
	return id
}

// LivePushJob records a push job of the stack in state (queued, running...)
// with payload (JSON), locked as enqueuePush locks it, and returns its id.
func (e *Env) LivePushJob(t *testing.T, stackID, state, payload string) string {
	t.Helper()
	id := uuid.NewString()
	now := time.Now()
	j := store.Job{ID: id, Kind: "push", State: state, LockSet: store.StringList{"push:" + stackID, "push:" + stackID + ":acme/shop@main"}, Payload: payload, CreatedAt: now}
	if state == "running" {
		j.StartedAt = &now
	}
	must(t, e.Store.Jobs.Create(context.Background(), j))
	return id
}

// EndJob moves a job to a finished state with an error and a payload (JSON,
// "" = keep it).
func (e *Env) EndJob(t *testing.T, id, state, errMsg, payload string) {
	t.Helper()
	ctx := context.Background()
	j, err := e.Store.Jobs.Get(ctx, id)
	must(t, err)
	now := time.Now()
	j.State, j.Error, j.FinishedAt = state, errMsg, &now
	if payload != "" {
		j.Payload = payload
	}
	must(t, e.Store.Jobs.Update(ctx, j))
}

// PromoteJob records a promote job of env in state at at (errMsg is its
// error, payload its JSON, releaseID the release it takes), the way the
// runner leaves one, and returns its id.
func (e *Env) PromoteJob(t *testing.T, envID, state, errMsg, payload, releaseID string, at time.Time) string {
	t.Helper()
	id := uuid.NewString()
	lock := store.StringList{"env:" + envID} // like enqueuePromote: the env and every tile in it
	ts, err := e.Store.Tiles.ListByEnv(context.Background(), envID)
	must(t, err)
	for _, tl := range ts {
		lock = append(lock, tl.ID)
	}
	must(t, e.Store.Jobs.Create(context.Background(), store.Job{
		ID: id, Kind: "promote", State: state, Error: errMsg, LockSet: lock,
		Payload: payload, ReleaseID: &releaseID, CreatedAt: at, FinishedAt: &at,
	}))
	return id
}

// WaitingJob records a deploy parked on param (payload is its JSON) that
// nothing picks up, and returns its id.
func (e *Env) WaitingJob(t *testing.T, param, payload string) string {
	t.Helper()
	id := uuid.NewString()
	must(t, e.Store.Jobs.Create(context.Background(), store.Job{
		ID: id, Kind: "deploy", State: "waiting", WaitingParam: &param, LockSet: store.StringList{},
		Payload: payload, CreatedAt: time.Now(),
	}))
	return id
}

// JobWith records a job of kind in state holding payload (JSON) that nothing
// picks up, and returns its id.
func (e *Env) JobWith(t *testing.T, kind, state, payload string) string {
	t.Helper()
	id := uuid.NewString()
	must(t, e.Store.Jobs.Create(context.Background(), store.Job{
		ID: id, Kind: kind, State: state, LockSet: store.StringList{}, Payload: payload, CreatedAt: time.Now(),
	}))
	return id
}

// Release seeds a release of the stack and returns its id.
func (e *Env) Release(t *testing.T, stackID string, number int) string {
	t.Helper()
	id := uuid.NewString()
	must(t, e.Store.Releases.Create(context.Background(), store.Release{
		ID: id, StackID: stackID, Number: number, CreatedAt: now,
	}))
	return id
}

// Volume seeds a volume under scope (org, env or stack) and returns its id.
func (e *Env) Volume(t *testing.T, kind, scopeID, slug string) string {
	t.Helper()
	id := uuid.NewString()
	must(t, e.Store.Volumes.Create(context.Background(), store.Volume{
		ID: id, ScopeKind: kind, ScopeID: scopeID, Slug: slug, Name: slug, CreatedAt: now,
	}))
	return id
}

// Domain seeds a domain row on the tile and returns its id.
func (e *Env) Domain(t *testing.T, tileID, host string) string {
	t.Helper()
	id := uuid.NewString()
	must(t, e.Store.Domains.Create(context.Background(), store.Domain{
		ID: id, TileID: tileID, Host: host, HTTPS: true, ProxyJSON: "{}", CreatedAt: now,
	}))
	return id
}

// Stack seeds a second stack in the org with one env "dev" and one tile
// "api", for tests that need a stack the first one's key must not reach.
func (e *Env) Stack(t *testing.T, orgID, slug string) Tile {
	t.Helper()
	ctx := context.Background()
	st, err := e.Orch.CreateStack(ctx, orgID, slug, "")
	must(t, err)
	en, err := e.Orch.CreateEnv(ctx, st.ID, "dev", service.EnvSpec{Type: "static", FromKind: "branch", FromBranch: "main"})
	must(t, err)
	tl, err := e.Orch.CreateTile(ctx, service.Tile{
		StackID: st.ID, EnvironmentID: en.ID, Name: "api", Kind: "image", ImageRef: "nginx:1", ContainerPort: 80,
	})
	must(t, err)
	return Tile{Stack: st.ID, Env: en.ID, ID: tl.ID}
}

// Cutover stores a host's move between the public and the private ingress, at
// step and waiting for why ("" = none), as the cutover driver leaves it.
func (e *Env) Cutover(t *testing.T, host, direction, step, why string) {
	t.Helper()
	now := time.Now()
	if err := e.Store.IngressCutovers.Upsert(context.Background(), store.IngressCutover{
		Host: host, Direction: direction, Step: step, Acks: "[]", Error: why, StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
}

// ConfigRelease seeds a release of the stack that pins the stack file at sha
// of repo's branch, and returns its id.
func (e *Env) ConfigRelease(t *testing.T, stackID, repo, branch, sha string) string {
	t.Helper()
	ctx := context.Background()
	id := e.Release(t, stackID, 1)
	must(t, e.Store.ReleaseTiles.Create(ctx, store.ReleaseTile{
		ID: uuid.NewString(), ReleaseID: id, Slug: "_config", Repo: repo, Branch: branch, CommitSHA: sha,
	}))
	return id
}

// IngressDomain seeds a domain row on the tile naming tileIngress, and
// returns its id.
func (e *Env) IngressDomain(t *testing.T, tileID, host, path, tileIngress string) string {
	t.Helper()
	id := uuid.NewString()
	must(t, e.Store.Domains.Create(context.Background(), store.Domain{
		ID: id, TileID: tileID, Host: host, Path: path, HTTPS: true, ProxyJSON: "{}", TileIngress: tileIngress, CreatedAt: now,
	}))
	return id
}

// DomainIngress is the tile ingress the domain row names now.
func (e *Env) DomainIngress(t *testing.T, id string) string {
	t.Helper()
	d, err := e.Store.Domains.Get(context.Background(), id)
	must(t, err)
	return d.TileIngress
}
