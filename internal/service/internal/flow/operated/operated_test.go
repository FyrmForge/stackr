package operated_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	mflow "github.com/FyrmForge/stackr/internal/service/internal/flow/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/opmember"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/stack"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/s3"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

var ctx = context.Background()

type vipStub struct{}

func (vipStub) Set(context.Context, string, []string, []string) error {
	return nil
}

func (vipStub) Remove(context.Context, string) error {
	return nil
}

type s3Fake struct {
	made, dropped, users, removed []string
	grants                        map[string]string // user -> bucket:read|write
	protect                       []s3.Protect      // each Protect call, in order
	restored                      string            // "<prefix>|<exact>|<at>" of the last restore
	res                           *s3.RestoreResult // when set, what Restore answers, with resErr
	resErr                        error
}

func (s *s3Fake) Protect(_ context.Context, _ string, p s3.Protect) error {
	s.protect = append(s.protect, p)
	return nil
}

func (s *s3Fake) Restore(_ context.Context, _, prefix string, exact bool, at time.Time, _ func(s3.RestoreResult), note func(string)) (s3.RestoreResult, error) {
	s.restored = fmt.Sprintf("%s|%t|%d", prefix, exact, at.Unix())
	if s.res != nil {
		note("the server is down, waiting for it")
		return *s.res, s.resErr
	}
	return s3.RestoreResult{Restored: 1}, nil
}

func (s *s3Fake) Sizes(context.Context, string) (int64, int64, error) { return 10, 4, nil }

func (s *s3Fake) Ping(context.Context) error { return nil }

func (s *s3Fake) AddUser(_ context.Context, key, _ string) error {
	s.users = append(s.users, key)
	return nil
}

func (s *s3Fake) GrantUser(_ context.Context, user, bucket string, write bool) error {
	if s.grants == nil {
		s.grants = map[string]string{}
	}
	access := "read"
	if write {
		access = "write"
	}
	s.grants[user] = bucket + ":" + access
	return nil
}

func (s *s3Fake) RemoveUser(_ context.Context, user string) error {
	s.removed = append(s.removed, user)
	delete(s.grants, user)
	return nil
}

func (s *s3Fake) CreateBucket(_ context.Context, n string) error {
	s.made = append(s.made, n)
	return nil
}

func (s *s3Fake) DropBucket(_ context.Context, n string) error {
	s.dropped = append(s.dropped, n)
	return nil
}

func (s *s3Fake) SetPublic(context.Context, string, bool) error { return nil }

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type world struct {
	st       *store.Store
	f        *mflow.Flow
	fake     *dockerfake.Fake
	s3       *s3Fake
	db       store.Tile // the instance tile
	orders   store.Tile // a slice tile on it
	api, rep store.Tile // consumers
	instance store.OperatedInstance
}

// setup: an env with a running operated tile "db" of engine, a slice tile
// "orders" and consumers "api" and "reporter".
func setup(t *testing.T, engine string) *world {
	st := servicetest.Store(t)
	fake := dockerfake.New()
	s3 := &s3Fake{}
	tiles := tile.New(st.Tiles, fake, vipStub{})
	f := &mflow.Flow{
		Tiles:     tiles,
		Instances: operated.New(st.OperatedInstances, st.Provisions, st.Bindings, st.KeptSlices, st.OperatedSlots),
		Volumes:   volume.New(st.Volumes, fake),
		Envs:      environment.New(st.Environments, fake),
		Stacks:    stack.New(st.Stacks),
		Members:   opmember.New(st.OperatedMembers),
		S3: func(store.Tile, string, string, string) mflow.S3Admin {
			return s3
		},
		ReadyWait: 20 * time.Millisecond,
		ReadyPoll: time.Millisecond,
	}
	orgID := uuid.NewString()
	stackID := uuid.NewString()
	envID := uuid.NewString()
	now := time.Now()
	must(t, st.Orgs.Create(ctx, store.Org{
		ID:        orgID,
		Name:      "o",
		Slug:      "o",
		EnvColors: "{}",
		Settings:  "{}",
		CreatedAt: now,
	}))
	must(t, st.Stacks.Create(ctx, store.Stack{
		ID:        stackID,
		OrgID:     orgID,
		Name:      "s",
		Slug:      "s",
		Settings:  "{}",
		CreatedAt: now,
	}))
	must(t, st.Environments.Create(ctx, store.Environment{
		ID:         envID,
		StackID:    stackID,
		Name:       "dev",
		Slug:       "dev",
		Type:       "static",
		Settings:   "{}",
		Network:    "n",
		FromKind:   "branch",
		FromBranch: "main",
		CreatedAt:  now,
	}))
	mk := func(name, kind string) store.Tile {
		row := store.Tile{
			StackID:       stackID,
			EnvironmentID: envID,
			Name:          name,
			Kind:          kind,
		}
		switch kind {
		case tile.Image:
			row.ImageRef = name + ":1"
		case tile.Slice:
			from := "s:dev:db"
			row.ProvisionFrom = &from
		}
		out, err := tiles.Create(ctx, row)
		must(t, err)
		return out
	}
	w := &world{
		st:     st,
		f:      f,
		fake:   fake,
		s3:     s3,
		db:     mk("db", tile.Operated),
		orders: mk("orders", tile.Slice),
		api:    mk("api", tile.Image),
		rep:    mk("reporter", tile.Image),
	}
	m, err := f.Instances.Create(ctx, w.db.ID, engine, "stackr", "")
	must(t, err)
	if engine == "postgres" {
		m, err = f.Instances.SetMajor(ctx, m, 17)
		must(t, err)
	}
	w.instance = m
	// a slice makes the instance's pooler: it can be pulled and started, and
	// its auth lookup proves itself; every other exec answers ExecOut
	fake.RunID = "pool1"
	fake.Details = map[string]docker.Detail{"pool1": {Running: true, State: "running"}}
	tiles.Gate = tile.Gate{Poll: time.Millisecond, Grace: time.Millisecond, Deadline: time.Second}
	f.Pull = func(context.Context, string) error { return nil }
	fake.ExecFn = func(cmd []string) string {
		if strings.Contains(strings.Join(cmd, " "), "get_auth(") {
			return "1,0,0"
		}
		return fake.ExecOut
	}
	fake.Containers = []docker.Container{
		{
			ID:    "c1",
			State: "running",
			Labels: map[string]string{
				tile.LabelTile: w.db.ID,
				tile.LabelRole: "replica",
			},
		},
	}
	return w
}

// execs is every Exec from call n on, one per line.
func execs(f *dockerfake.Fake, n int) string {
	var b strings.Builder
	for _, c := range f.Calls()[n:] {
		// the pooler's own work (its role, its lookup proof, the live
		// max_connections, its reload) is tested in pooler_flow_test.go
		if p := strings.Join(c.Args, " ") + c.Stdin; strings.Contains(p, "stackr_pooler") || strings.Contains(p, "kill -HUP") ||
			strings.Contains(p, "'max_connections'") || strings.Contains(p, "bool_or(pending_restart)") {
			continue
		}
		if c.Method == "Exec" || c.Method == "ExecStream" {
			b.WriteString(strings.Join(c.Args, " ") + "\n" + c.Stdin)
		}
	}
	return b.String()
}

func contains(t *testing.T, what, got string, want ...string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(got, s) {
			t.Errorf("%s: no %q in\n%s", what, s, got)
		}
	}
}

// url: pooled is for postgres only: a bucket slice refuses it at provision.
func TestPooledRefusedOnBucket(t *testing.T) {
	w := setup(t, "s3")
	cur, err := w.f.Tiles.Get(ctx, w.orders.ID)
	must(t, err)
	next, pooled := cur, "pooled"
	next.SliceURL = &pooled
	next, _, err = w.f.Tiles.Update(ctx, cur, next)
	must(t, err)
	if _, err := w.f.Provision(ctx, w.db, next); err == nil || !strings.Contains(err.Error(), "applies to postgres slices only") {
		t.Errorf("provision = %v, want the postgres-only refusal", err)
	}
}

// A slice's url setting decides what url, host and port point at: Republish
// moves the stored outputs, and a same-access Bind reads the setting too.
func TestSliceURLSetting(t *testing.T) {
	w := setup(t, "postgres")
	w.fake.ExecOut = "0,0"
	p, err := w.f.Provision(ctx, w.db, w.orders)
	must(t, err)
	w.fake.ExecOut = "0"
	b, err := w.f.Bind(ctx, p, w.api, "write")
	must(t, err)
	host := "db-" + w.instance.ID[:8]
	read := func(b store.Binding) map[string]string {
		out, err := operated.Outputs(b)
		must(t, err)
		return out
	}
	if out := read(b); out["host"] != host || out["url"] != out["url_direct"] || out["host_read"] != host+"-read" {
		t.Fatalf("default outputs %v, want direct", out)
	}
	set := func(u string) {
		cur, err := w.f.Tiles.Get(ctx, w.orders.ID)
		must(t, err)
		next := cur
		next.SliceURL = &u
		_, _, err = w.f.Tiles.Update(ctx, cur, next)
		must(t, err)
	}
	set("pooled")
	moved, err := w.f.Republish(ctx, w.db)
	must(t, err)
	if len(moved) != 1 || moved[0] != w.api.ID {
		t.Fatalf("moved = %v, want the api consumer", moved)
	}
	bs, err := w.f.Instances.Bindings(ctx, p.ID)
	must(t, err)
	out := read(bs[0])
	if out["host"] != host+"-pooler" || out["url"] != out["url_pooled"] || out["host_direct"] != host {
		t.Errorf("pooled outputs %v", out)
	}
	set("direct")
	b, err = w.f.Bind(ctx, p, w.api, "write")
	must(t, err)
	if out := read(b); out["host"] != host || out["url"] != out["url_direct"] {
		t.Errorf("after switching back %v, want direct", out)
	}
}

func TestPostgresSliceAndBindings(t *testing.T) {
	w := setup(t, "postgres")
	w.fake.ExecOut = "0,0"
	p, err := w.f.Provision(ctx, w.db, w.orders)
	must(t, err)
	contains(t, "provision", execs(w.fake, 0),
		`CREATE ROLE "s__dev__orders"`,
		`CREATE DATABASE "s__dev__orders" OWNER "s__dev__orders"`,
		"SET log_min_error_statement = PANIC",
		"SET synchronous_commit = local",
		"SET pg_stat_statements.track_utility = off",
		"SET log_statement = none",
		"SET log_min_duration_statement = -1",
		"SET log_min_duration_sample = -1",
		"SET log_transaction_sample_rate = 0",
		"psql -h /var/run/postgresql -q ",
	)
	if p.DBName != "s__dev__orders" || p.DBUser != "s__dev__orders" {
		t.Errorf("provision = %+v", p)
	}

	// A second Provision only verifies: ALTER the owner, no CREATE.
	w.fake.ExecOut = "1,1"
	n := len(w.fake.Calls())
	again, err := w.f.Provision(ctx, w.db, w.orders)
	must(t, err)
	if ex := execs(w.fake, n); again.ID != p.ID || !strings.Contains(ex, `ALTER ROLE "s__dev__orders"`) || strings.Contains(ex, "CREATE ROLE") || strings.Contains(ex, "CREATE DATABASE") {
		t.Errorf("re-provision %s:\n%s", again.ID, ex)
	}

	// api writes, reporter reads; each its own user, in the slice's db.
	w.fake.ExecOut = "0"
	n = len(w.fake.Calls())
	api, err := w.f.Bind(ctx, p, w.api, "write")
	must(t, err)
	contains(t, "bind api", execs(w.fake, n),
		"-d s__dev__orders",
		`CREATE ROLE "s__dev__orders__api" LOGIN PASSWORD`,
		`GRANT ALL ON DATABASE "s__dev__orders" TO "s__dev__orders__api"`,
	)
	out, err := operated.Outputs(api)
	must(t, err)
	host := "db-" + w.instance.ID[:8]
	if api.DBUser != "s__dev__orders__api" || out["host"] != host || out["user"] != "s__dev__orders__api" || out["database"] != "s__dev__orders" ||
		out["url"] != "postgres://s__dev__orders__api:"+api.DBPassword+"@"+host+":5432/s__dev__orders" {
		t.Errorf("api binding %+v, outputs %v", api, out)
	}
	n = len(w.fake.Calls())
	rep, err := w.f.Bind(ctx, p, w.rep, "read")
	must(t, err)
	contains(t, "bind reporter", execs(w.fake, n),
		`CREATE ROLE "s__dev__orders__reporter"`,
		`GRANT SELECT ON ALL TABLES IN SCHEMA public TO "s__dev__orders__reporter"`,
		`ALTER DEFAULT PRIVILEGES FOR ROLE "s__dev__orders__api" IN SCHEMA public GRANT SELECT ON TABLES TO "s__dev__orders__reporter"`,
	)

	// The same access again is nothing.
	n = len(w.fake.Calls())
	_, err = w.f.Bind(ctx, p, w.api, "write")
	must(t, err)
	if ex := execs(w.fake, n); ex != "" {
		t.Errorf("same access ran:\n%s", ex)
	}

	// Another access re-grants in place: user and password stay.
	n = len(w.fake.Calls())
	moved, err := w.f.Bind(ctx, p, w.rep, "write")
	must(t, err)
	ex := execs(w.fake, n)
	contains(t, "re-grant", ex,
		`REVOKE ALL ON DATABASE "s__dev__orders" FROM "s__dev__orders__reporter"`,
		`GRANT ALL ON DATABASE "s__dev__orders" TO "s__dev__orders__reporter"`,
	)
	if strings.Contains(ex, "ROLE \"s__dev__orders__reporter\" LOGIN") || moved.DBUser != rep.DBUser ||
		moved.DBPassword != rep.DBPassword || moved.Access != "write" {
		t.Errorf("re-grant %+v:\n%s", moved, ex)
	}

	// Unbind: the user's tables pass to the owner, then the user goes.
	n = len(w.fake.Calls())
	must(t, w.f.Unbind(ctx, moved))
	contains(t, "unbind", execs(w.fake, n),
		`REASSIGN OWNED BY "s__dev__orders__reporter" TO "s__dev__orders"`,
		`DROP OWNED BY "s__dev__orders__reporter"`,
		`DROP ROLE IF EXISTS "s__dev__orders__reporter"`,
	)
	if bs, err := w.f.Instances.Bindings(ctx, p.ID); err != nil || len(bs) != 1 {
		t.Errorf("bindings after unbind = %v, %v", bs, err)
	}

	// on_remove drop: every binding, then the database, then the row.
	n = len(w.fake.Calls())
	must(t, w.f.Drop(ctx, p, true, io.Discard))
	contains(t, "drop", execs(w.fake, n),
		`DROP ROLE IF EXISTS "s__dev__orders__api"`,
		`DROP DATABASE IF EXISTS "s__dev__orders" WITH (FORCE)`,
	)
	if _, ok, err := w.f.Instances.ProvisionOf(ctx, w.orders.ID); err != nil || ok {
		t.Errorf("provision after drop: %v %v", ok, err)
	}
}

// slice makes slice tile name in a new env of stack stackSlug, in org orgID
// ("" = a new org).
func (w *world) slice(t *testing.T, orgID, stackSlug, envSlug, name string) store.Tile {
	t.Helper()
	now := time.Now()
	if orgID == "" {
		orgID = uuid.NewString()
		must(t, w.st.Orgs.Create(ctx, store.Org{ID: orgID, Name: orgID, Slug: orgID[:8], EnvColors: "{}", Settings: "{}", CreatedAt: now}))
	}
	sts, err := w.st.Stacks.ListByOrg(ctx, orgID)
	must(t, err)
	st := store.Stack{ID: uuid.NewString(), OrgID: orgID, Name: stackSlug, Slug: stackSlug, Settings: "{}", CreatedAt: now}
	if i := slices.IndexFunc(sts, func(s store.Stack) bool { return s.Slug == stackSlug }); i >= 0 {
		st = sts[i]
	} else {
		must(t, w.st.Stacks.Create(ctx, st))
	}
	env := store.Environment{
		ID: uuid.NewString(), StackID: st.ID, Name: envSlug, Slug: envSlug, Type: "static",
		Settings: "{}", Network: uuid.NewString(), FromKind: "branch", FromBranch: "main", CreatedAt: now,
	}
	must(t, w.st.Environments.Create(ctx, env))
	from := "s:dev:db"
	out, err := w.f.Tiles.Create(ctx, store.Tile{
		StackID: st.ID, EnvironmentID: env.ID, Name: name, Kind: tile.Slice, ProvisionFrom: &from,
	})
	must(t, err)
	return out
}

func (w *world) orgID(t *testing.T) string {
	t.Helper()
	st, err := w.st.Stacks.Get(ctx, w.orders.StackID)
	must(t, err)
	return st.OrgID
}

// keptOldStyle gives orders a provision under the name the last release made, and
// drops it keeping the data.
func (w *world) keptOldStyle(t *testing.T) {
	t.Helper()
	p, err := w.f.Instances.CreateProvision(ctx, w.instance, w.orders.ID, operated.Slice{
		DBName: "s_dev_orders", DBUser: "s_dev_orders", DBPassword: "pw",
	})
	must(t, err)
	must(t, w.f.Drop(ctx, p, false, io.Discard))
}

func (w *world) keptRows(t *testing.T) int {
	t.Helper()
	ks, err := w.st.KeptSlices.ListByInstance(ctx, w.instance.ID)
	must(t, err)
	return len(ks)
}

func TestKeptDataComesBackUnderItsName(t *testing.T) {
	w := setup(t, "postgres")
	pgFake(w, "")
	w.keptOldStyle(t)
	p, err := w.f.Provision(ctx, w.db, w.orders)
	must(t, err)
	if p.DBName != "s_dev_orders" || w.keptRows(t) != 0 {
		t.Errorf("name %s, %d kept rows", p.DBName, w.keptRows(t))
	}
	// its login is new-style and does not trip over the owner role
	b, err := w.f.Bind(ctx, p, w.api, "write")
	must(t, err)
	if b.DBUser != "s_dev_orders__api" {
		t.Errorf("login %s", b.DBUser)
	}
}

func TestKeptDataSurvivesARecreatedEnv(t *testing.T) {
	w := setup(t, "postgres")
	pgFake(w, "")
	w.keptOldStyle(t)
	must(t, w.st.Tiles.Delete(ctx, w.orders.ID))
	for _, id := range []string{w.api.ID, w.rep.ID} {
		must(t, w.st.Tiles.Delete(ctx, id))
	}
	// the env goes (the instance tile's own env here, so a second one stands in)
	first := w.slice(t, w.orgID(t), "shop", "dev", "orders")
	p, err := w.f.Provision(ctx, w.db, first)
	must(t, err)
	must(t, w.f.Drop(ctx, p, false, io.Discard))
	must(t, w.st.Tiles.Delete(ctx, first.ID))
	must(t, w.st.Environments.Delete(ctx, first.EnvironmentID))
	again := w.slice(t, w.orgID(t), "shop", "dev", "orders")
	back, err := w.f.Provision(ctx, w.db, again)
	must(t, err)
	if again.EnvironmentID == first.EnvironmentID || back.DBName != p.DBName {
		t.Errorf("recreated env got %s, want %s", back.DBName, p.DBName)
	}
}

func TestKeptDataIsNeverAnotherOrgs(t *testing.T) {
	w := setup(t, "postgres")
	pgFake(w, "")
	// old-style kept name: another org with the same slugs gets its own
	w.keptOldStyle(t)
	other := w.slice(t, "", "s", "dev", "orders")
	p, err := w.f.Provision(ctx, w.db, other)
	must(t, err)
	if p.DBName != "s__dev__orders" || w.keptRows(t) != 1 {
		t.Errorf("other org got %s, %d kept rows", p.DBName, w.keptRows(t))
	}
	// new-style kept name: the same name is refused, not handed over
	must(t, w.f.Drop(ctx, p, false, io.Discard))
	third := w.slice(t, "", "s", "dev", "orders")
	if _, err := w.f.Provision(ctx, w.db, third); !isConflict(err) {
		t.Errorf("third org = %v, want a conflict", err)
	}
}

func TestDroppedDataLeavesNoRecord(t *testing.T) {
	w := setup(t, "postgres")
	pgFake(w, "")
	w.keptOldStyle(t)
	p, err := w.f.Provision(ctx, w.db, w.orders)
	must(t, err)
	// a record left over for the same name goes with the data
	must(t, w.f.Instances.Keep(ctx, w.instance.ID, operated.Address{}, p.DBName))
	must(t, w.f.Drop(ctx, p, true, io.Discard))
	if n := w.keptRows(t); n != 0 {
		t.Fatalf("%d kept rows after a drop", n)
	}
	p, err = w.f.Provision(ctx, w.db, w.orders)
	must(t, err)
	if p.DBName != "s__dev__orders" {
		t.Errorf("name %s", p.DBName)
	}
}

// A crash between the new provision row and forgetting the kept record leaves
// both; the next deploy heals it.
func TestRedeployForgetsALeftoverRecord(t *testing.T) {
	w := setup(t, "postgres")
	pgFake(w, "")
	p, err := w.f.Provision(ctx, w.db, w.orders)
	must(t, err)
	must(t, w.f.Instances.Keep(ctx, w.instance.ID, operated.Address{}, p.DBName))
	_, err = w.f.Provision(ctx, w.db, w.orders)
	must(t, err)
	if n := w.keptRows(t); n != 0 {
		t.Errorf("%d kept rows beside a live slice", n)
	}
}

// A redeploy of a slice that is being dropped with keep must not take the
// record the drop writes.
func TestRedeployDuringADropKeepsTheRecord(t *testing.T) {
	w := setup(t, "postgres")
	pgFake(w, "")
	p, err := w.f.Provision(ctx, w.db, w.orders)
	must(t, err)

	seen := &signal{ch: make(chan struct{})}
	errA, errB := atOnce(t, w, "datname = 's__dev__orders'", seen,
		func() error {
			_, err := w.f.Provision(ctx, w.db, w.orders)
			return err
		},
		func() error {
			defer seen.fire()
			return w.f.Drop(ctx, p, false, io.Discard)
		})
	must(t, errA)
	must(t, errB)
	if n := w.keptRows(t); n != 1 {
		t.Errorf("%d kept rows, want 1", n)
	}
}

type failCreate struct{ store.ProvisionStore }

func (failCreate) Create(context.Context, store.Provision) error { return errors.New("disk full") }

func TestFailedReAddKeepsTheRecord(t *testing.T) {
	w := setup(t, "postgres")
	pgFake(w, "")
	w.keptOldStyle(t)

	ok := w.f.Instances
	w.f.Instances = operated.New(w.st.OperatedInstances, failCreate{w.st.Provisions}, w.st.Bindings, w.st.KeptSlices, w.st.OperatedSlots)
	if _, err := w.f.Provision(ctx, w.db, w.orders); err == nil || w.keptRows(t) != 1 {
		t.Errorf("failed CreateProvision: %v, %d kept rows", err, w.keptRows(t))
	}
	w.f.Instances = ok

	w.fake.Err = map[string]error{"Exec": errors.New("server down"), "ExecStream": errors.New("server down")}
	if _, err := w.f.Provision(ctx, w.db, w.orders); err == nil || w.keptRows(t) != 1 {
		t.Errorf("failed engine provision: %v, %d kept rows", err, w.keptRows(t))
	}
}

type noEnv struct{ store.EnvironmentStore }

func (noEnv) Get(context.Context, string) (store.Environment, error) {
	return store.Environment{}, errors.New("read failed")
}

// Data kept without its address would never be found again.
func TestKeepWithoutAnAddressDeletesNothing(t *testing.T) {
	w := setup(t, "postgres")
	pgFake(w, "")
	p, err := w.f.Provision(ctx, w.db, w.orders)
	must(t, err)
	_, err = w.f.Bind(ctx, p, w.api, "write")
	must(t, err)
	w.f.Envs = environment.New(noEnv{w.st.Environments}, w.fake)
	if err := w.f.Drop(ctx, p, false, io.Discard); err == nil {
		t.Fatal("drop passed")
	}
	bs, err := w.f.Instances.Bindings(ctx, p.ID)
	must(t, err)
	if _, ok, _ := w.f.Instances.ProvisionOf(ctx, w.orders.ID); !ok || len(bs) != 1 {
		t.Errorf("provision %t, %d bindings", ok, len(bs))
	}
}

// Slugs hold no "__", so neither logins nor databases of different slices can
// spell the same name.
func TestNamesOfDifferentSlicesNeverMeet(t *testing.T) {
	w := setup(t, "postgres")
	pgFake(w, "")
	from := "s:dev:db"
	add := func(row store.Tile) store.Tile {
		row.StackID, row.EnvironmentID = w.api.StackID, w.api.EnvironmentID
		out, err := w.f.Tiles.Create(ctx, row)
		must(t, err)
		return out
	}
	mk := func(name string) store.Tile { return add(store.Tile{Name: name, Kind: tile.Image, ImageRef: "a:1"}) }
	ordersAPI := add(store.Tile{Name: "orders-api", Kind: tile.Slice, ProvisionFrom: &from})
	p1, err := w.f.Provision(ctx, w.db, w.orders)
	must(t, err)
	p2, err := w.f.Provision(ctx, w.db, ordersAPI)
	must(t, err)
	b1, err := w.f.Bind(ctx, p1, mk("api-worker"), "write")
	must(t, err)
	b2, err := w.f.Bind(ctx, p2, mk("worker"), "write")
	must(t, err)
	if b1.DBUser != "s__dev__orders__api_worker" || b2.DBUser != "s__dev__orders_api__worker" {
		t.Errorf("logins %s and %s", b1.DBUser, b2.DBUser)
	}
	a, err := w.f.Provision(ctx, w.db, w.slice(t, w.orgID(t), "my-shop", "dev", "orders"))
	must(t, err)
	b, err := w.f.Provision(ctx, w.db, w.slice(t, w.orgID(t), "my", "shop-dev", "orders"))
	must(t, err)
	if a.DBName != "my_shop__dev__orders" || b.DBName != "my__shop_dev__orders" {
		t.Errorf("databases %s and %s", a.DBName, b.DBName)
	}
}

// signal closes ch the first time fire is called once armed.
type signal struct {
	armed atomic.Bool
	once  sync.Once
	ch    chan struct{}
}

func (s *signal) fire() {
	if s.armed.Load() {
		s.once.Do(func() { close(s.ch) })
	}
}

// readSpy says when the provision rows of an instance were read.
type readSpy struct {
	store.ProvisionStore
	read func()
}

func (s readSpy) ListByInstance(ctx context.Context, id string) ([]store.Provision, error) {
	ps, err := s.ProvisionStore.ListByInstance(ctx, id)
	s.read()
	return ps, err
}

// tileSpy says when a slice tile's own provision row was read.
type tileSpy struct {
	store.ProvisionStore
	read func()
}

func (s tileSpy) GetByTile(ctx context.Context, id string) (store.Provision, error) {
	p, err := s.ProvisionStore.GetByTile(ctx, id)
	s.read()
	return p, err
}

// bindingSpy says when the binding rows of one provision were read.
type bindingSpy struct {
	store.BindingStore
	of   string
	read func()
}

func (s bindingSpy) ListByProvision(ctx context.Context, id string) ([]store.Binding, error) {
	bs, err := s.BindingStore.ListByProvision(ctx, id)
	if id == s.of {
		s.read()
	}
	return bs, err
}

// atOnce runs first and holds it inside the engine, at the exec naming hold,
// then starts second and releases first once second fires seen. A second that
// waits for the instance lock may never fire it, so a short wait ends that.
func atOnce(t *testing.T, w *world, hold string, seen *signal, first, second func() error) (error, error) {
	t.Helper()
	held, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	base := w.fake.ExecFn
	w.fake.ExecFn = func(cmd []string) string {
		if strings.Contains(strings.Join(cmd, " "), hold) {
			once.Do(func() {
				close(held)
				<-release
			})
		}
		return base(cmd)
	}
	errA, errB := make(chan error, 1), make(chan error, 1)
	go func() { errA <- first() }()
	select {
	case <-held:
	case err := <-errA:
		t.Fatalf("first ended early: %v", err)
	}
	seen.armed.Store(true)
	go func() { errB <- second() }()
	select {
	case <-seen.ch:
	case <-time.After(250 * time.Millisecond):
	}
	close(release)
	return <-errA, <-errB
}

// Two orgs' stack s env dev both spell s__dev__orders: deployed for the first
// time together on one instance, only one of the two gets the database.
func TestProvisionSameNameAtOnce(t *testing.T) {
	w := setup(t, "postgres")
	pgFake(w, "")

	seen := &signal{ch: make(chan struct{})}
	w.f.Instances = operated.New(w.st.OperatedInstances, readSpy{w.st.Provisions, seen.fire}, w.st.Bindings, w.st.KeptSlices, w.st.OperatedSlots)

	a, b := w.orders, w.slice(t, "", "s", "dev", "orders")

	deploy := func(s store.Tile) func() error {
		return func() error {
			_, err := w.f.Provision(ctx, w.db, s)
			return err
		}
	}
	errA, errB := atOnce(t, w, "datname = 's__dev__orders'", seen, deploy(a), deploy(b))

	var ok int
	var refused []string
	for _, err := range []error{errA, errB} {
		switch {
		case err == nil:
			ok++
		case isConflict(err):
			refused = append(refused, err.Error())
		default:
			t.Fatal(err)
		}
	}
	want := "slice orders: s__dev__orders on db is held by another slice, binding or kept data; rename the slice tile"
	if ok != 1 || len(refused) != 1 || !strings.Contains(refused[0], want) {
		t.Errorf("%d deploys succeeded, refused: %q", ok, refused)
	}
	ps, err := w.f.Instances.ByInstance(ctx, w.instance.ID)
	must(t, err)
	if len(ps) != 1 {
		t.Errorf("%d provision rows, want 1", len(ps))
	}
}

// Two consumers called api, in different envs, bound to one slice together:
// each still gets its own login.
func TestBindSameLoginAtOnce(t *testing.T) {
	w := setup(t, "postgres")
	pgFake(w, "")
	seen := &signal{ch: make(chan struct{})}

	other := w.slice(t, w.orgID(t), "s", "other", "cache")
	api2, err := w.f.Tiles.Create(ctx, store.Tile{
		StackID: other.StackID, EnvironmentID: other.EnvironmentID, Name: "api", Kind: tile.Image, ImageRef: "a:1",
	})
	must(t, err)
	p, err := w.f.Provision(ctx, w.db, w.orders)
	must(t, err)

	// armed once the first is inside the engine: only the second's look fires
	w.f.Instances = operated.New(w.st.OperatedInstances, w.st.Provisions, bindingSpy{w.st.Bindings, p.ID, seen.fire}, w.st.KeptSlices, w.st.OperatedSlots)

	var b1, b2 store.Binding
	errA, errB := atOnce(t, w, "rolname = 's__dev__orders__api'", seen,
		func() (err error) {
			b1, err = w.f.Bind(ctx, p, w.api, "write")
			return err
		},
		func() (err error) {
			b2, err = w.f.Bind(ctx, p, api2, "write")
			return err
		})
	must(t, errA)
	must(t, errB)
	if b1.DBUser == b2.DBUser {
		t.Errorf("both consumers got login %s", b1.DBUser)
	}
}

// Two consumers of one slice not yet provisioned deploy together: one engine
// Provision, and both get its row.
func TestProvisionSameSliceAtOnce(t *testing.T) {
	w := setup(t, "postgres")
	pgFake(w, "")
	seen := &signal{ch: make(chan struct{})}
	w.f.Instances = operated.New(w.st.OperatedInstances, tileSpy{w.st.Provisions, seen.fire}, w.st.Bindings, w.st.KeptSlices, w.st.OperatedSlots)

	var p1, p2 store.Provision
	errA, errB := atOnce(t, w, "datname = 's__dev__orders'", seen,
		func() (err error) {
			p1, err = w.f.Provision(ctx, w.db, w.orders)
			return err
		},
		func() (err error) {
			p2, err = w.f.Provision(ctx, w.db, w.orders)
			return err
		})
	must(t, errA)
	must(t, errB)
	if p1.ID != p2.ID || p1.DBUser != p2.DBUser || p1.DBPassword != p2.DBPassword {
		t.Errorf("first got row %s user %s, second row %s user %s", p1.ID, p1.DBUser, p2.ID, p2.DBUser)
	}
	ps, err := w.f.Instances.ByInstance(ctx, w.instance.ID)
	must(t, err)
	if len(ps) != 1 {
		t.Errorf("%d provision rows, want 1", len(ps))
	}
	if n := strings.Count(execs(w.fake, 0), `CREATE DATABASE "s__dev__orders"`); n != 1 {
		t.Errorf("database created %d times, want 1", n)
	}
}

// A slice dropped, data kept, while a consumer connects: the drop takes the
// new login with it.
func TestBindAndDropAtOnce(t *testing.T) {
	w := setup(t, "postgres")
	pgFake(w, "")
	p, err := w.f.Provision(ctx, w.db, w.orders)
	must(t, err)

	seen := &signal{ch: make(chan struct{})}
	n := len(w.fake.Calls())
	errA, errB := atOnce(t, w, "rolname = 's__dev__orders__api'", seen,
		func() error {
			_, err := w.f.Bind(ctx, p, w.api, "write")
			return err
		},
		func() error {
			defer seen.fire()
			return w.f.Drop(ctx, p, false, io.Discard)
		})
	must(t, errB)
	ex := execs(w.fake, n)
	if strings.Contains(ex, `CREATE ROLE "s__dev__orders__api"`) && !strings.Contains(ex, `DROP ROLE IF EXISTS "s__dev__orders__api"`) {
		t.Errorf("login left without a row (bind: %v):\n%s", errA, ex)
	}
	must(t, errA)
}

// A consumer that waited out its slice's drop never reaches the engine.
func TestBindDroppedProvision(t *testing.T) {
	w := setup(t, "postgres")
	pgFake(w, "")
	p, err := w.f.Provision(ctx, w.db, w.orders)
	must(t, err)
	must(t, w.f.Drop(ctx, p, false, io.Discard))

	n := len(w.fake.Calls())
	if _, err := w.f.Bind(ctx, p, w.api, "write"); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("bind = %v, want not found", err)
	}
	if ex := execs(w.fake, n); ex != "" {
		t.Errorf("engine was called:\n%s", ex)
	}
}

func TestKeepAndTeardownNeedsForce(t *testing.T) {
	w := setup(t, "postgres")
	w.fake.ExecOut = "0,0"
	p, err := w.f.Provision(ctx, w.db, w.orders)
	must(t, err)
	_, err = w.f.Bind(ctx, p, w.api, "write")
	must(t, err)
	n := len(w.fake.Calls())
	must(t, w.f.Drop(ctx, p, false, io.Discard))
	if ex := execs(w.fake, n); strings.Contains(ex, "DROP DATABASE") || !strings.Contains(ex, `DROP ROLE IF EXISTS "s__dev__orders__api"`) {
		t.Errorf("keep:\n%s", ex)
	}
	if _, ok, _ := w.f.Instances.ProvisionOf(ctx, w.orders.ID); ok {
		t.Error("a kept slice kept its row")
	}

	// Added back, it finds its kept database by name: no CREATE, the owner
	// takes a fresh password.
	w.fake.ExecOut = "1,1"
	n = len(w.fake.Calls())
	back, err := w.f.Provision(ctx, w.db, w.orders)
	must(t, err)
	ex := execs(w.fake, n)
	if back.DBName != "s__dev__orders" || back.ID == p.ID || strings.Contains(ex, "CREATE ROLE") || strings.Contains(ex, "CREATE DATABASE") ||
		!strings.Contains(ex, `ALTER ROLE "s__dev__orders"`) {
		t.Errorf("re-added %+v:\n%s", back, ex)
	}
	if err := w.f.Teardown(ctx, w.db, false, io.Discard); !isConflict(err) {
		t.Errorf("teardown with a held slice = %v, want a conflict", err)
	}
	n = len(w.fake.Calls())
	must(t, w.f.Teardown(ctx, w.db, true, io.Discard))
	contains(t, "forced teardown", execs(w.fake, n), `DROP DATABASE IF EXISTS "s__dev__orders"`)
	if _, err := w.f.Instances.GetByTile(ctx, w.db.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("instance after teardown: %v", err)
	}
}

func isConflict(err error) bool {
	_, ok := errs.IsConflict(err)
	return ok
}

// s3: a bucket per slice whose own cred is the root one; every consumer gets
// a user with a bucket-scoped policy at its access, rewritten on re-grant
// and removed with the binding.
func TestS3BucketPerSlice(t *testing.T) {
	w := setup(t, "s3")
	p, err := w.f.Provision(ctx, w.db, w.orders)
	must(t, err)
	if !slices.Equal(w.s3.made, []string{"s--dev--orders"}) || p.DBUser != "stackr" {
		t.Errorf("made %v, user %q", w.s3.made, p.DBUser)
	}
	b, err := w.f.Bind(ctx, p, w.rep, "read")
	must(t, err)
	out, err := operated.Outputs(b)
	must(t, err)
	user := "s--dev--orders--reporter"
	if b.DBUser != user || b.Access != "read" || out["bucket"] != "s--dev--orders" ||
		out["access_key"] != user || out["secret_key"] != b.DBPassword ||
		out["endpoint"] != "http://db-"+w.instance.ID[:8]+":9000" {
		t.Errorf("binding %+v, outputs %v", b, out)
	}
	if !slices.Equal(w.s3.users, []string{user}) || w.s3.grants[user] != "s--dev--orders:read" {
		t.Errorf("users %v, grants %v", w.s3.users, w.s3.grants)
	}
	b, err = w.f.Bind(ctx, p, w.rep, "write")
	must(t, err)
	if b.DBUser != user || len(w.s3.users) != 1 || w.s3.grants[user] != "s--dev--orders:write" {
		t.Errorf("re-grant: binding %+v, users %v, grants %v", b, w.s3.users, w.s3.grants)
	}
	must(t, w.f.Drop(ctx, p, true, io.Discard))
	if !slices.Equal(w.s3.dropped, []string{"s--dev--orders"}) || !slices.Equal(w.s3.removed, []string{user}) {
		t.Errorf("dropped %v, removed %v", w.s3.dropped, w.s3.removed)
	}
}

// Every bucket is versioned for 7 days unless its slice says otherwise; an
// edit, a replay and a restore all go through the same settings.
func TestS3Protection(t *testing.T) {
	w := setup(t, "s3")
	p, err := w.f.Provision(ctx, w.db, w.orders)
	must(t, err)
	if got := w.s3.protect; len(got) != 1 || got[0].VersionDays != 7 || got[0].QuotaBytes != 0 || len(got[0].CORS) != 0 {
		t.Fatalf("default protection %+v", got)
	}

	cur := w.orders
	days, gb := 30, 2
	cur.VersionDays, cur.QuotaGB, cur.CORSOrigins = &days, &gb, []string{"https://app.example.com"}
	orders, _, err := w.f.Tiles.Update(ctx, w.orders, cur)
	must(t, err)
	must(t, w.f.Resync(ctx, orders))
	want := s3.Protect{VersionDays: 30, QuotaBytes: 2 << 30, CORS: []string{"https://app.example.com"}}
	if got := w.s3.protect[len(w.s3.protect)-1]; got.VersionDays != want.VersionDays || got.QuotaBytes != want.QuotaBytes || !slices.Equal(got.CORS, want.CORS) {
		t.Fatalf("resync wrote %+v, want %+v", got, want)
	}

	// A replay after a restored volume writes the slice's settings, not the defaults.
	must(t, w.f.Replay(ctx, w.db, io.Discard))
	if got := w.s3.protect[len(w.s3.protect)-1]; got.VersionDays != 30 {
		t.Fatalf("replay wrote %+v", got)
	}

	// Versioning off is 0 days, not "unset".
	zero := 0
	cur = orders
	cur.VersionDays = &zero
	orders, _, err = w.f.Tiles.Update(ctx, orders, cur)
	must(t, err)
	must(t, w.f.Resync(ctx, orders))
	if got := w.s3.protect[len(w.s3.protect)-1]; got.VersionDays != 0 {
		t.Fatalf("off wrote %+v", got)
	}

	// A caller holding an older copy of the slice tile still writes the latest settings.
	if _, err := w.f.Provision(ctx, w.db, w.orders); err != nil {
		t.Fatal(err)
	}
	if got := w.s3.protect[len(w.s3.protect)-1]; got.VersionDays != 0 {
		t.Fatalf("stale tile wrote %+v, want the latest row (versioning off)", got)
	}

	at := time.Unix(1700000000, 0)
	must(t, w.f.RestoreBucket(ctx, p, "photos/", false, at, io.Discard))
	if w.s3.restored != "photos/|false|1700000000" {
		t.Fatalf("restore asked %q", w.s3.restored)
	}
	now, old, err := w.f.Sizes(ctx, p)
	if err != nil || now != 10 || old != 4 {
		t.Fatalf("sizes %d %d %v", now, old, err)
	}
}

func TestContainer(t *testing.T) {
	w := setup(t, "postgres")
	c, err := w.f.Container(ctx, w.db)
	must(t, err)
	net := operated.Network(w.instance.ID)
	want := []docker.NetAttach{
		{
			Name:    net,
			Aliases: []string{"db-" + w.instance.ID[:8], "db-" + w.instance.ID[:8] + "-read"},
		},
	}
	if c.Image != "postgres:17" || len(c.Binds) != 1 || !strings.HasSuffix(c.Binds[0], ":/var/lib/postgresql/data") ||
		!slices.Contains(c.Env, "POSTGRES_USER=stackr") || !slices.EqualFunc(c.Networks, want, sameNet) {
		t.Errorf("container = %+v", c)
	}
	if !slices.ContainsFunc(w.fake.Calls(), func(c dockerfake.Call) bool {
		return c.Method == "EnsureNetwork" && c.Args[0] == net
	}) {
		t.Errorf("no EnsureNetwork(%s)", net)
	}
	must(t, w.f.Ready(ctx, w.db))
	w.fake.Err = map[string]error{"Exec": errors.New("no response")}
	if err := w.f.Ready(ctx, w.db); err == nil {
		t.Error("ready passed while pg_isready fails")
	}
}

// A postgres container keeps the tile's restart policy until it has a
// standby, then never restarts itself: the panel starts it. A fenced primary
// is refused a container at all, and an instance with a standby cannot be
// torn down before the standby goes.
func TestContainerRestartFenceAndStandbys(t *testing.T) {
	w := setup(t, "postgres")
	c, err := w.f.Container(ctx, w.db)
	must(t, err)
	if c.Restart != "" {
		t.Errorf("a postgres without a standby has restart %q, want the tile's", c.Restart)
	}
	if s := setup(t, "s3"); func() string { c, _ := s.f.Container(ctx, s.db); return c.Restart }() != "" {
		t.Error("s3 keeps the tile's restart policy")
	}

	p, err := w.f.Members.CreatePrimary(ctx, w.instance.ID)
	must(t, err)
	if _, err := w.f.Members.SetFenced(ctx, p, true); err != nil {
		t.Fatal(err)
	}
	if _, err := w.f.Container(ctx, w.db); !isConflict(err) {
		t.Errorf("fenced primary: %v, want a conflict", err)
	}
	if _, err := w.f.Members.SetFenced(ctx, p, false); err != nil {
		t.Fatal(err)
	}
	must(t, func() error { _, err := w.f.Container(ctx, w.db); return err }())

	if _, err := w.f.Members.AddReplica(ctx, w.instance.ID, "a", "b"); err != nil {
		t.Fatal(err)
	}
	if c, err := w.f.Container(ctx, w.db); err != nil || c.Restart != "no" {
		t.Errorf("with a standby: restart %q, %v, want no", c.Restart, err)
	}
	if err := w.f.Teardown(ctx, w.db, true, io.Discard); !isConflict(err) {
		t.Errorf("teardown with a standby: %v, want a conflict", err)
	}
}

func sameNet(a, b docker.NetAttach) bool {
	return a.Name == b.Name && slices.Equal(a.Aliases, b.Aliases)
}

// The job log gets the total in every case, naming only what is not zero, and
// the error says failed only for keys that failed, not for those never tried.
func TestRestoreBucketSummary(t *testing.T) {
	for _, tc := range []struct {
		name    string
		res     s3.RestoreResult
		err     error
		wantLog []string
		noLog   []string
		wantErr string
	}{
		{"done", s3.RestoreResult{Restored: 3, Skipped: 1}, nil, []string{"restored 3, left 1 alone"}, []string{"failed", "not tried", "changed"}, ""},
		{"stopped", s3.RestoreResult{Restored: 2, Failed: 1, NotTried: 4, Err: errors.New("boom")}, nil,
			[]string{"restored 2", "1 failed", "4 not tried"}, []string{"changed"}, "1 files failed, 4 not tried, the first: boom"},
		{"changed", s3.RestoreResult{Restored: 2, Changed: 1}, nil, []string{"1 changed during the restore, left alone"}, []string{"failed"}, ""},
		{"cancelled", s3.RestoreResult{Restored: 2, Skipped: 1}, context.Canceled, []string{"restored 2, left 1 alone"}, nil, "context canceled"},
		{"cancelled at once", s3.RestoreResult{}, context.Canceled, []string{"restored 0"}, nil, "context canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := setup(t, "s3")
			p, err := w.f.Provision(ctx, w.db, w.orders)
			must(t, err)
			res := tc.res
			w.s3.res, w.s3.resErr = &res, tc.err
			var log bytes.Buffer
			err = w.f.RestoreBucket(ctx, p, "", false, time.Unix(1700000000, 0), &log)
			if (err == nil) != (tc.wantErr == "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			for _, s := range tc.wantLog {
				if !strings.Contains(log.String(), s) {
					t.Errorf("log lacks %q:\n%s", s, log.String())
				}
			}
			for _, s := range tc.noLog {
				if strings.Contains(log.String(), s) {
					t.Errorf("log has %q:\n%s", s, log.String())
				}
			}
			if !strings.Contains(log.String(), "waiting for it") {
				t.Errorf("the note did not reach the log:\n%s", log.String())
			}
		})
	}
}
