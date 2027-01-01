package operated_test

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	mflow "github.com/FyrmForge/stackr/internal/service/internal/flow/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

type kvWorld struct {
	*world
	kv      *servicetest.KV
	running map[string]bool // exec ids docker says still run
	rev     mflow.Outside
}

// kvSetup is setup with "db" made of the imported test engine.
func kvSetup(t *testing.T) *kvWorld {
	w := setup(t, "s3")
	rev := servicetest.SeedKV(t, w.st)
	must(t, w.f.Instances.Delete(ctx, w.instance.ID))
	m, err := w.f.Instances.CreateFromRevision(ctx, w.db.ID, rev.File.Name, "stackr", "", rev.RevisionID)
	must(t, err)
	w.instance = m
	w.f.RetryWaits = []time.Duration{time.Millisecond, time.Millisecond}
	k := &kvWorld{world: w, kv: servicetest.NewKV(), running: map[string]bool{}, rev: rev}
	w.fake.OnAction = k.kv.Action
	w.fake.OnActionRunning = func(id string) (bool, error) { return k.running[id], nil }
	k.start("t1")
	return k
}

// start is the instance container coming up at when.
func (k *kvWorld) start(when string) {
	k.fake.Details["c1"] = docker.Detail{Running: true, State: "running", Started: when}
}

// restart is a new start of the container: the engine forgot its logins.
func (k *kvWorld) restart(when string) {
	k.kv.Restart()
	k.start(when)
}

// tick is one pass of the loop by a panel that just started: the same
// database, nothing remembered.
func (k *kvWorld) tick() {
	f := &mflow.Flow{
		Tiles: k.f.Tiles, Instances: k.f.Instances, Volumes: k.f.Volumes, Envs: k.f.Envs,
		Stacks: k.f.Stacks, Members: k.f.Members, RetryWaits: k.f.RetryWaits,
	}
	var wg sync.WaitGroup
	f.Tick(ctx, &wg)
	wg.Wait()
}

func (k *kvWorld) row(t *testing.T) store.OperatedInstance {
	t.Helper()
	m, err := k.f.Instances.Get(ctx, k.instance.ID)
	must(t, err)
	return m
}

func (k *kvWorld) slots(t *testing.T) []store.OperatedSlot {
	t.Helper()
	s, err := k.f.Instances.Slots(ctx, k.instance.ID)
	must(t, err)
	return s
}

func (k *kvWorld) provisions(t *testing.T) []store.Provision {
	t.Helper()
	ps, err := k.f.Instances.ByInstance(ctx, k.instance.ID)
	must(t, err)
	return ps
}

func (k *kvWorld) bindings(t *testing.T, p store.Provision) []store.Binding {
	t.Helper()
	bs, err := k.f.Instances.Bindings(ctx, p.ID)
	must(t, err)
	return bs
}

// bound provisions orders and binds api to it.
func (k *kvWorld) bound(t *testing.T) (store.Provision, store.Binding) {
	t.Helper()
	p, err := k.f.Provision(ctx, k.db, k.orders)
	must(t, err)
	b, err := k.f.Bind(ctx, p, k.api, "write")
	must(t, err)
	return p, b
}

func TestOutsideLifecycle(t *testing.T) {
	k := kvSetup(t)
	// the row and the slot are there before the action runs
	k.kv.On = func(c servicetest.KVCall) {
		switch c.Action {
		case "slice_ensure":
			ps, ss := k.provisions(t), k.slots(t)
			if len(ps) != 1 || ps[0].State != "pending" || len(ss) != 1 || c.Env["STACKR_SLICE_ID"] != ss[0].ID {
				t.Errorf("at slice_ensure: rows %+v, slots %+v, env %v", ps, ss, c.Env)
			}
		case "grant_ensure":
			bs := k.bindings(t, k.provisions(t)[0])
			if len(bs) != 1 || bs[0].State != "pending" || c.Env["STACKR_GRANT_ID"] != bs[0].ID {
				t.Errorf("at grant_ensure: bindings %+v, env %v", bs, c.Env)
			}
		}
	}
	p, b := k.bound(t)
	k.kv.On = nil
	slot := k.slots(t)[0]
	if p.DBName != "s--dev--orders" || b.DBUser != "s--dev--orders--api" || slot.Slot != 1 {
		t.Fatalf("slice %s, login %s, slot %d", p.DBName, b.DBUser, slot.Slot)
	}
	login := k.kv.Logins[b.DBUser]
	if login.Password != b.DBPassword || login.Access != "write" || login.SliceID != slot.ID {
		t.Fatalf("login %+v", login)
	}
	out, err := operated.Outputs(k.bindings(t, p)[0])
	must(t, err)
	want := fmt.Sprintf("kv://%s:%s@db-%s:7000/1", b.DBUser, b.DBPassword, k.instance.ID[:8])
	if out["url"] != want || out["slot"] != "1" {
		t.Errorf("outputs %v, want url %s", out, want)
	}
	// nothing secret on a command line
	for _, c := range k.kv.Calls {
		if strings.Contains(strings.Join(c.Cmd, " "), b.DBPassword) {
			t.Errorf("%s: the password is in argv", c.Action)
		}
	}
	// the same access again runs nothing
	n := len(k.kv.Calls)
	_, err = k.f.Bind(ctx, p, k.api, "write")
	must(t, err)
	if len(k.kv.Calls) != n {
		t.Errorf("a settled binding ran %v", k.kv.Actions()[n:])
	}
	b, err = k.f.Bind(ctx, p, k.api, "read")
	must(t, err)
	last := k.kv.Calls[len(k.kv.Calls)-1]
	if b.Access != "read" || b.State != "" || last.Env["STACKR_PREVIOUS_ACCESS"] != "write" || k.kv.Logins[b.DBUser].Access != "read" {
		t.Errorf("binding %+v, env %v", b, last.Env)
	}
	must(t, k.f.Unbind(ctx, b))
	if len(k.kv.Users()) != 0 || len(k.bindings(t, p)) != 0 {
		t.Errorf("after unbind: logins %v", k.kv.Users())
	}

	// keep, add again: the same slot and the same id
	var log bytes.Buffer
	_, err = k.f.Bind(ctx, p, k.api, "write")
	must(t, err)
	must(t, k.f.Drop(ctx, p, false, &log))
	if len(k.kv.Users()) != 0 || len(k.kv.Slices) != 1 || len(k.slots(t)) != 1 || len(k.provisions(t)) != 0 {
		t.Fatalf("after keep: logins %v, data %v, slots %v", k.kv.Users(), k.kv.Slices, k.slots(t))
	}
	k.tick()
	if len(k.slots(t)) != 1 || len(k.kv.Slices) != 1 {
		t.Fatal("a kept slice lost its slot or data")
	}
	p, err = k.f.Provision(ctx, k.db, k.orders)
	must(t, err)
	if got := k.slots(t); len(got) != 1 || got[0].ID != slot.ID || got[0].Slot != 1 {
		t.Fatalf("added again: slots %+v, want %+v", got, slot)
	}

	// drop frees the slot only once the data is gone; the next one is new
	k.kv.Answer("slice_drop", servicetest.KVAnswer{Code: 1, Stderr: "disk busy"})
	if err := k.f.Drop(ctx, p, true, &log); err == nil || !strings.Contains(err.Error(), "disk busy") {
		t.Fatalf("drop = %v", err)
	}
	if ps := k.provisions(t); len(k.slots(t)) != 1 || len(ps) != 1 || ps[0].State != "deleting" {
		t.Fatalf("a failed drop: rows %+v, slots %v", ps, k.slots(t))
	}
	must(t, k.f.Drop(ctx, p, true, &log))
	if len(k.slots(t)) != 0 || len(k.provisions(t)) != 0 || len(k.kv.Slices) != 0 {
		t.Fatalf("after drop: slots %v", k.slots(t))
	}
	_, err = k.f.Provision(ctx, k.db, k.orders)
	must(t, err)
	if got := k.slots(t); got[0].ID == slot.ID || got[0].Slot != 1 {
		t.Errorf("after drop the slot id is %s, want a new one", got[0].ID)
	}
}

// Every mutating action that ran and whose outcome never came back is finished
// by a restarted panel: nothing twice, no login left, no slot freed early.
func TestOutsideLostOutcome(t *testing.T) {
	lost := servicetest.KVAnswer{Ran: true, Lost: true}
	k := kvSetup(t)

	k.kv.Answer("slice_ensure", lost)
	if _, err := k.f.Provision(ctx, k.db, k.orders); err == nil {
		t.Fatal("provision answered")
	}
	if ps := k.provisions(t); len(ps) != 1 || ps[0].State != "pending" || ps[0].StateReason == "" || k.row(t).ActionExec == "" {
		t.Fatalf("rows %+v, exec %q", ps, k.row(t).ActionExec)
	}
	k.tick()
	p := k.provisions(t)[0]
	if p.State != "" || p.StateReason != "" || len(k.slots(t)) != 1 || len(k.kv.Slices) != 1 || k.row(t).ActionExec != "" {
		t.Fatalf("reconciled: row %+v, data %v", p, k.kv.Slices)
	}

	k.kv.Answer("grant_ensure", lost)
	if _, err := k.f.Bind(ctx, p, k.api, "write"); err == nil {
		t.Fatal("bind answered")
	}
	k.tick()
	bs := k.bindings(t, p)
	if len(bs) != 1 || bs[0].State != "" || len(k.kv.Users()) != 1 {
		t.Fatalf("reconciled: bindings %+v, logins %v", bs, k.kv.Users())
	}

	k.kv.Answer("grant_ensure", lost)
	if _, err := k.f.Bind(ctx, p, k.api, "read"); err == nil {
		t.Fatal("access change answered")
	}
	k.tick()
	if b := k.bindings(t, p)[0]; b.State != "" || b.Access != "read" || b.WantAccess != "" {
		t.Fatalf("reconciled access change: %+v", b)
	}

	k.kv.Answer("grant_drop", lost)
	if err := k.f.Unbind(ctx, bs[0]); err == nil {
		t.Fatal("unbind answered")
	}
	if b := k.bindings(t, p); len(b) != 1 || b[0].State != "deleting" {
		t.Fatalf("bindings %+v", b)
	}
	k.tick()
	if len(k.bindings(t, p)) != 0 || len(k.kv.Users()) != 0 {
		t.Fatalf("reconciled unbind: logins %v", k.kv.Users())
	}

	_, err := k.f.Bind(ctx, p, k.api, "write")
	must(t, err)
	k.kv.Answer("slice_drop", lost)
	k.onRemove(t, "drop")
	if err := k.f.Drop(ctx, p, true, &bytes.Buffer{}); err == nil {
		t.Fatal("drop answered")
	}
	if len(k.slots(t)) != 1 || len(k.provisions(t)) != 1 || len(k.kv.Users()) != 0 {
		t.Fatalf("an unknown drop: slots %v, logins %v", k.slots(t), k.kv.Users())
	}
	k.tick()
	if len(k.slots(t)) != 0 || len(k.provisions(t)) != 0 || len(k.kv.Slices) != 0 {
		t.Fatalf("reconciled drop: slots %v", k.slots(t))
	}
}

// A panel that dies between taking a slot and writing the row leaves no slot
// held for good.
func TestOutsideOrphanSlot(t *testing.T) {
	k := kvSetup(t)
	_, err := k.f.Instances.AllocateSlot(ctx, k.instance.ID, "s--dev--orders", 1, 3)
	must(t, err)
	k.tick()
	if s := k.slots(t); len(s) != 0 {
		t.Errorf("slots %v", s)
	}
}

func TestOutsideStillRunning(t *testing.T) {
	k := kvSetup(t)
	p, b := k.bound(t)
	k.kv.Answer("grant_drop", servicetest.KVAnswer{Lost: true})
	if err := k.f.Unbind(ctx, b); err == nil {
		t.Fatal("unbind answered")
	}
	exec := k.row(t).ActionExec
	id, _, _ := strings.Cut(exec, " ")
	k.running[id] = true
	n := len(k.kv.Calls)
	err := k.f.Unbind(ctx, b)
	if _, ok := errs.IsConflict(err); !ok || !strings.Contains(err.Error(), "still finishing its last action") {
		t.Fatalf("unbind while the last one runs = %v", err)
	}
	k.tick()
	if len(k.kv.Calls) != n || k.row(t).ActionExec != exec {
		t.Fatalf("ran %v beside the running one", k.kv.Actions()[n:])
	}
	k.running[id] = false
	must(t, k.f.Unbind(ctx, b))
	if len(k.bindings(t, p)) != 0 {
		t.Error("the binding stayed")
	}
}

func TestOutsideOutcomes(t *testing.T) {
	k := kvSetup(t)
	busy := servicetest.KVAnswer{Code: 10}
	no := servicetest.KVAnswer{Code: 20, Stderr: "no more databases\nsecond line"}

	// retry, then through
	k.kv.Answer("slice_ensure", busy, busy)
	p, err := k.f.Provision(ctx, k.db, k.orders)
	must(t, err)

	// refused on a row this call made: the row and login go
	k.kv.Answer("grant_ensure", no)
	_, err = k.f.Bind(ctx, p, k.api, "write")
	if err == nil || !strings.Contains(err.Error(), "no more databases") || strings.Contains(err.Error(), "second line") {
		t.Fatalf("refused bind = %v", err)
	}
	if len(k.bindings(t, p)) != 0 {
		t.Fatalf("a refused new binding stayed")
	}

	// refused on an older row: it stays as it was, with the reason
	_, err = k.f.Bind(ctx, p, k.api, "write")
	must(t, err)
	k.kv.Answer("grant_ensure", no)
	if _, err := k.f.Bind(ctx, p, k.api, "read"); err == nil {
		t.Fatal("refused access change answered")
	}
	if got := k.bindings(t, p)[0]; got.Access != "write" || got.WantAccess != "" || got.StateReason != "no more databases" {
		t.Errorf("after a refused change: %+v", got)
	}
	k.tick()
	if got := k.bindings(t, p)[0]; got.State != "" || got.Access != "write" || got.StateReason != "" {
		t.Errorf("after the next pass: %+v", got)
	}

	// refused slice: the new row and its slot go
	k.kv.Answer("slice_drop", servicetest.KVAnswer{})
	must(t, k.f.Drop(ctx, p, true, &bytes.Buffer{}))
	k.kv.Answer("slice_ensure", no)
	if _, err := k.f.Provision(ctx, k.db, k.orders); err == nil {
		t.Fatal("refused provision answered")
	}
	if len(k.provisions(t)) != 0 || len(k.slots(t)) != 0 {
		t.Fatalf("a refused slice left %v %v", k.provisions(t), k.slots(t))
	}

	// failed and killed keep the row, and a retry reuses the ids
	for name, a := range map[string]servicetest.KVAnswer{
		"failed": {Code: 1, Stderr: "broken"},
		"killed": {Code: 137},
	} {
		k.kv.Answer("slice_ensure", a)
		if _, err := k.f.Provision(ctx, k.db, k.orders); err == nil {
			t.Fatalf("%s: provision answered", name)
		}
		ps, ss := k.provisions(t), k.slots(t)
		if len(ps) != 1 || ps[0].State != "pending" || ps[0].StateReason == "" {
			t.Fatalf("%s: rows %+v", name, ps)
		}
		if got := k.row(t).ActionExec != ""; got != (name == "killed") {
			t.Errorf("%s: exec kept = %v", name, got)
		}
		p, err = k.f.Provision(ctx, k.db, k.orders)
		must(t, err)
		if p.ID != ps[0].ID || k.slots(t)[0].ID != ss[0].ID {
			t.Errorf("%s: a retry made new ids", name)
		}
		must(t, k.f.Drop(ctx, p, true, &bytes.Buffer{}))
	}

	// retry that never ends is a plain error and the row stays
	k.kv.Answer("slice_ensure", busy, busy, busy, busy, busy, busy)
	if _, err := k.f.Provision(ctx, k.db, k.orders); err == nil || !strings.Contains(err.Error(), "try again") {
		t.Errorf("busy = %v", err)
	}
	if ps := k.provisions(t); len(ps) != 1 || ps[0].State != "pending" {
		t.Errorf("rows %+v", ps)
	}
}

// A new start gets every live login back and no revoked one, and until then
// the instance is "starting".
func TestOutsideReplay(t *testing.T) {
	k := kvSetup(t)
	p, b := k.bound(t)
	gone, err := k.f.Bind(ctx, p, k.rep, "read")
	must(t, err)
	k.kv.Answer("grant_drop", servicetest.KVAnswer{Code: 1})
	if err := k.f.Unbind(ctx, gone); err == nil {
		t.Fatal("unbind answered")
	}
	word := func() string {
		t.Helper()
		w, err := k.f.SliceWord(ctx, k.orders)
		must(t, err)
		return w
	}
	must(t, k.f.Ready(ctx, k.db))
	if w := word(); w != "running" {
		t.Fatalf("word %q, want running", w)
	}

	k.restart("t2")
	if w := word(); w != "starting" {
		t.Fatalf("word %q before the replay, want starting", w)
	}
	k.kv.Answer("ready", servicetest.KVAnswer{Code: 10})
	k.tick()
	if w := word(); w != "starting" || len(k.kv.Users()) != 0 {
		t.Fatalf("word %q, logins %v: not ready yet", w, k.kv.Users())
	}
	k.tick()
	if w := word(); w != "running" {
		t.Fatalf("word %q after the replay", w)
	}
	if got := k.kv.Users(); !slices.Equal(got, []string{b.DBUser}) {
		t.Fatalf("logins %v, want only %s", got, b.DBUser)
	}
	k.restart("t3")
	must(t, k.f.Ready(ctx, k.db))
	if got := k.kv.Users(); !slices.Equal(got, []string{b.DBUser}) {
		t.Fatalf("logins %v after another start", got)
	}

	// a login that will not come back keeps the instance starting
	k.restart("t4")
	k.kv.Answer("grant_ensure", servicetest.KVAnswer{Code: 1, Stderr: "no"})
	k.tick()
	if w := word(); w != "starting" {
		t.Errorf("word %q with a login not replayed", w)
	}
}

// A pending row is never "nothing to do", at the same access or another.
func TestOutsidePendingAccess(t *testing.T) {
	k := kvSetup(t)
	p, b := k.bound(t)
	k.kv.Answer("grant_ensure", servicetest.KVAnswer{Code: 1})
	if _, err := k.f.Bind(ctx, p, k.api, "read"); err == nil {
		t.Fatal("failed change answered")
	}
	// back to the access it had, while pending: it still has to run
	n := len(k.kv.Calls)
	got, err := k.f.Bind(ctx, p, k.api, "write")
	must(t, err)
	if got.State != "" || got.Access != "write" || k.kv.Logins[b.DBUser].Access != "write" || len(k.kv.Calls) == n {
		t.Errorf("binding %+v, engine %+v", got, k.kv.Logins[b.DBUser])
	}
}

func TestOutsideReplayAgainstUnbind(t *testing.T) {
	k := kvSetup(t)
	p, b := k.bound(t)
	_, err := k.f.Bind(ctx, p, k.rep, "read")
	must(t, err)
	must(t, k.f.Ready(ctx, k.db))
	k.restart("t2")
	var wg, loop sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); k.f.Tick(ctx, &loop) }()
	go func() {
		defer wg.Done()
		if err := k.f.Unbind(ctx, b); err != nil {
			t.Error(err)
		}
	}()
	wg.Wait()
	loop.Wait()
	k.tick()
	if _, live := k.kv.Logins[b.DBUser]; live || len(k.kv.Users()) != 1 {
		t.Errorf("logins %v, want the revoked one gone", k.kv.Users())
	}
}

func TestOutsideSecretsStayOut(t *testing.T) {
	k := kvSetup(t)
	p, err := k.f.Provision(ctx, k.db, k.orders)
	must(t, err)
	var pw string
	echo := servicetest.KVAnswer{Code: 1}
	k.kv.On = func(c servicetest.KVCall) {
		if c.Action == "grant_ensure" {
			pw = strings.TrimSpace(strings.TrimPrefix(c.Stdin, "PASSWORD="))
			k.kv.Next[c.Action] = []servicetest.KVAnswer{{Code: echo.Code, Stderr: "bad password " + pw}}
		}
	}
	_, err = k.f.Bind(ctx, p, k.api, "write")
	if err == nil || pw == "" {
		t.Fatalf("bind = %v", err)
	}
	b := k.bindings(t, p)[0]
	for what, s := range map[string]string{"error": err.Error(), "reason": b.StateReason} {
		if strings.Contains(s, pw) || !strings.Contains(s, "bad password ****") {
			t.Errorf("%s: %q", what, s)
		}
	}
	for _, c := range k.fake.ActionSpecs {
		if strings.Contains(strings.Join(c.Cmd, " ")+c.String(), pw) {
			t.Error("the password is in argv or the spec's text")
		}
	}
}

func TestOutsideOverrides(t *testing.T) {
	k := kvSetup(t)
	for field, set := range map[string]func(*store.Tile){
		"image_ref":    func(t *store.Tile) { t.ImageRef = "evil:1" },
		"command":      func(t *store.Tile) { t.Command = "sh" },
		"entrypoint":   func(t *store.Tile) { t.Entrypoint = "sh" },
		"env":          func(t *store.Tile) { t.EnvJSON = `{"A":"b"}` },
		"files":        func(t *store.Tile) { t.Files = "a:/a" },
		"volumes":      func(t *store.Tile) { t.Volumes = "v:/v" },
		"health.exec":  func(t *store.Tile) { t.HealthExecCmd = "curl evil" },
		"user":         func(t *store.Tile) { t.User = "0" },
		"devices":      func(t *store.Tile) { t.Devices = "/dev/sda" },
		"privileged":   func(t *store.Tile) { t.Privileged = true },
		"host_network": func(t *store.Tile) { t.HostNetwork = true },
	} {
		row := k.db
		set(&row)
		_, err := k.f.Container(ctx, row)
		if got, ok := errs.IsInvalid(err); !ok || !strings.Contains(fmt.Sprint(got), field) {
			t.Errorf("%s: %v", field, err)
		}
	}
	c, err := k.f.Container(ctx, k.db)
	must(t, err)
	if c.Image != servicetest.KVImage || c.Cmd != nil || c.Restart != "unless-stopped" || !slices.Equal(c.Env, []string{"TZ=UTC"}) ||
		len(c.Entrypoint) != 4 || c.Entrypoint[0] != "sh" || len(c.Binds) != 1 || !strings.HasSuffix(c.Binds[0], ":/data") {
		t.Errorf("container %+v", c)
	}
}

// A forced teardown says when a drop failed, and the instance stays: its rows
// are all that knows about the data.
func TestOutsideTeardown(t *testing.T) {
	k := kvSetup(t)
	k.bound(t)
	k.kv.Answer("slice_drop", servicetest.KVAnswer{Code: 1})
	if err := k.f.Teardown(ctx, k.db, true, &bytes.Buffer{}); err == nil {
		t.Fatal("teardown answered")
	}
	k.row(t)
	must(t, k.f.Teardown(ctx, k.db, true, &bytes.Buffer{}))
	if len(k.kv.Slices) != 0 || len(k.kv.Users()) != 0 {
		t.Errorf("left %v %v", k.kv.Slices, k.kv.Users())
	}
}

// keptWith fails unless the slice's data is still there, recorded and holding
// its slot, and no pass drops it.
func (k *kvWorld) keptWith(t *testing.T, name string) {
	t.Helper()
	n := len(k.kv.Calls)
	k.tick()
	kept, err := k.f.Instances.KeptNames(ctx, k.instance.ID)
	must(t, err)
	if !slices.Equal(kept, []string{name}) || len(k.slots(t)) != 1 || len(k.provisions(t)) != 0 || len(k.kv.Slices) != 1 {
		t.Fatalf("kept %v, slots %+v, rows %d, engine %v", kept, k.slots(t), len(k.provisions(t)), k.kv.Slices)
	}
	if slices.Contains(k.kv.Actions()[n:], "slice_drop") {
		t.Error("a later pass dropped kept data")
	}
}

// gone fails unless nothing is left of the slice and its slot is free.
func (k *kvWorld) gone(t *testing.T) {
	t.Helper()
	kept, err := k.f.Instances.KeptNames(ctx, k.instance.ID)
	must(t, err)
	if len(kept) != 0 || len(k.slots(t)) != 0 || len(k.provisions(t)) != 0 {
		t.Fatalf("kept %v, slots %+v, rows %d", kept, k.slots(t), len(k.provisions(t)))
	}
}

// A drop that keeps failing is called off by keeping the slice.
func TestOutsideKeepWhileDropping(t *testing.T) {
	k := kvSetup(t)
	p, _ := k.bound(t)
	k.onRemove(t, "drop")
	for _, code := range []int{1, 20} { // failed, refused
		k.kv.Answer("slice_drop", servicetest.KVAnswer{Code: code})
		err := k.f.Drop(ctx, p, true, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "On remove: keep") {
			t.Fatalf("drop, exit %d = %v", code, err)
		}
	}
	// the setting alone stops the retry, before the next removal
	k.onRemove(t, "keep")
	n := len(k.kv.Calls)
	k.tick()
	if slices.Contains(k.kv.Actions()[n:], "slice_drop") || len(k.kv.Slices) != 1 {
		t.Fatal("the loop dropped data set to keep")
	}
	must(t, k.f.Drop(ctx, p, false, &bytes.Buffer{}))
	k.keptWith(t, p.DBName)
}

// onRemove sets what removing the orders slice does.
func (k *kvWorld) onRemove(t *testing.T, to string) {
	t.Helper()
	s, err := k.st.Tiles.Get(ctx, k.orders.ID)
	must(t, err)
	s.OnRemove = &to
	must(t, k.st.Tiles.Update(ctx, s))
}

// A drop nobody heard the end of is settled before it is called off.
func TestOutsideKeepAfterLostDrop(t *testing.T) {
	for _, c := range []struct {
		name  string
		other bool // the exec on record is another slice's drop
		code  int
		kept  bool
	}{{"finished", false, 0, false}, {"failed", false, 1, true}, {"another slice's", true, 0, true}} {
		t.Run(c.name, func(t *testing.T) {
			k := kvSetup(t)
			p, _ := k.bound(t)
			engine := k.kv.Slices[k.slots(t)[0].ID]
			slot := k.slots(t)[0].ID
			k.kv.Answer("slice_drop", servicetest.KVAnswer{Lost: true})
			if err := k.f.Drop(ctx, p, true, &bytes.Buffer{}); err == nil {
				t.Fatal("drop answered")
			}
			exec := k.row(t).ActionExec
			id, _, _ := strings.Cut(exec, " ")
			k.running[id] = true
			err := k.f.Drop(ctx, p, false, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), "still finishing") || k.provisions(t)[0].State != "deleting" {
				t.Fatalf("keep while it runs = %v, rows %+v", err, k.provisions(t)[0].State)
			}
			k.running[id] = false
			if c.other {
				must(t, k.f.Instances.SetActionExec(ctx, k.instance.ID, id+" slice_drop another"))
			}
			k.fake.OnActionExit = func(string) (int, bool) { return c.code, true }
			if c.kept {
				k.kv.Locked(func() { k.kv.Slices[slot] = engine }) // the data is still there
			}
			must(t, k.f.Drop(ctx, p, false, &bytes.Buffer{}))
			if c.kept {
				k.keptWith(t, p.DBName)
			} else {
				k.gone(t)
			}
		})
	}
}

// A slice that was never made leaves no record, and holds its slot only until
// the drop is confirmed.
func TestOutsideKeepNeverMade(t *testing.T) {
	k := kvSetup(t)
	no := servicetest.KVAnswer{Code: 1}
	k.kv.Answer("slice_ensure", no, no) // the provision, and the removal asking again
	if _, err := k.f.Provision(ctx, k.db, k.orders); err == nil {
		t.Fatal("provision answered")
	}
	// the slot is not free while the drop fails
	k.kv.Answer("slice_drop", servicetest.KVAnswer{Code: 1})
	err := k.f.Drop(ctx, k.provisions(t)[0], false, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "Remove it again") || len(k.slots(t)) != 1 {
		t.Fatalf("drop = %v, slots %+v", err, k.slots(t))
	}
	k = kvSetup(t)
	k.kv.Answer("slice_ensure", no, no)
	if _, err := k.f.Provision(ctx, k.db, k.orders); err == nil {
		t.Fatal("provision answered")
	}
	n := len(k.kv.Calls)
	must(t, k.f.Drop(ctx, k.provisions(t)[0], false, &bytes.Buffer{}))
	if !slices.Contains(k.kv.Actions()[n:], "slice_drop") {
		t.Errorf("ran %v, want slice_drop", k.kv.Actions()[n:])
	}
	k.gone(t)
}

// A kept slice added back is pending too, and its slot holds real data.
func TestOutsideKeepReadded(t *testing.T) {
	for _, restore := range []bool{false, true} {
		k := kvSetup(t)
		p, _ := k.bound(t)
		must(t, k.f.Drop(ctx, p, false, &bytes.Buffer{}))
		k.kv.Answer("slice_ensure", servicetest.KVAnswer{Code: 1}, servicetest.KVAnswer{Code: 1})
		if _, err := k.f.Provision(ctx, k.db, k.orders); err == nil {
			t.Fatal("provision answered")
		}
		// the record is found by name, whatever the tile is called by now
		s, err := k.st.Tiles.Get(ctx, k.orders.ID)
		must(t, err)
		s.Slug = "renamed"
		must(t, k.st.Tiles.Update(ctx, s))
		if restore { // the same slice, with the record gone: a restore brought it
			must(t, k.f.Instances.Forget(ctx, k.instance.ID, p.DBName))
			must(t, k.f.Instances.SetRestoreOwed(ctx, k.instance.ID, store.RestoreOwed))
			k.tick()
		}
		n := len(k.kv.Calls)
		must(t, k.f.Drop(ctx, k.provisions(t)[0], false, &bytes.Buffer{}))
		if slices.Contains(k.kv.Actions()[n:], "slice_drop") {
			t.Errorf("restore %v: dropped data that was kept", restore)
		}
		k.keptWith(t, p.DBName)
	}
}

// A refusal never turns a login that may not exist into a settled one.
func TestOutsideRefusedRetry(t *testing.T) {
	no := servicetest.KVAnswer{Code: 20, Stderr: "no"}
	k := kvSetup(t)
	p, err := k.f.Provision(ctx, k.db, k.orders)
	must(t, err)
	// a first bind that failed, then a refused retry
	k.kv.Answer("grant_ensure", servicetest.KVAnswer{Code: 1}, no)
	_, err = k.f.Bind(ctx, p, k.api, "write")
	if err == nil {
		t.Fatal("bind answered")
	}
	if _, err := k.f.Bind(ctx, p, k.api, "write"); err == nil {
		t.Fatal("refused bind answered")
	}
	if b := k.bindings(t, p)[0]; b.State != "pending" || len(k.kv.Users()) != 0 {
		t.Fatalf("binding %+v, logins %v", b, k.kv.Users())
	}

	// a pending access change, a new start, and a refusal: the old login is
	// made again
	b, err := k.f.Bind(ctx, p, k.api, "write")
	must(t, err)
	k.kv.Answer("grant_ensure", servicetest.KVAnswer{Code: 1})
	if _, err := k.f.Bind(ctx, p, k.api, "read"); err == nil {
		t.Fatal("failed change answered")
	}
	k.restart("t2")
	k.kv.Answer("grant_ensure", no)
	if _, err := k.f.Bind(ctx, p, k.api, "read"); err == nil {
		t.Fatal("refused change answered")
	}
	k.tick()
	if got := k.bindings(t, p)[0]; got.State != "" || got.Access != "write" || k.kv.Logins[b.DBUser].Access != "write" {
		t.Errorf("binding %+v, logins %v", got, k.kv.Users())
	}
}

// A slice whose instance is going is dropped with one try each, and its rows
// go whatever the engine says. A failed drop stays on record as kept data.
func TestOutsideAbandon(t *testing.T) {
	k := kvSetup(t)
	p, b := k.bound(t)
	fail := servicetest.KVAnswer{Code: 10}
	k.kv.Answer("grant_drop", fail)
	n := len(k.kv.Calls)
	var log bytes.Buffer
	must(t, k.f.Forsake(ctx, b, &log))
	if len(k.bindings(t, p)) != 0 || len(k.kv.Calls) != n+1 || !strings.Contains(log.String(), "warning") {
		t.Fatalf("after forsake: %v, log %q", k.kv.Actions()[n:], log.String())
	}
	_, err := k.f.Bind(ctx, p, k.api, "write")
	must(t, err)
	k.kv.Answer("grant_drop", fail)
	n = len(k.kv.Calls)
	must(t, k.f.Abandon(ctx, p, true, &log))
	if len(k.kv.Calls) != n+1 || len(k.provisions(t)) != 0 || len(k.slots(t)) != 1 {
		t.Errorf("after abandon: %v, rows %v, slots %v", k.kv.Actions()[n:], k.provisions(t), k.slots(t))
	}
}

// A change that never reached its row, the panel dying while it waited, is
// read off the consumer: the replay does not hand write back.
func TestOutsideOwedDowngrade(t *testing.T) {
	k := kvSetup(t)
	p, b := k.bound(t)
	must(t, k.f.Ready(ctx, k.db))
	row := k.api
	row.SliceAccess = []store.SliceAccess{{From: k.orders.Slug, Access: "read"}}
	must(t, k.st.Tiles.Update(ctx, row))
	k.restart("t2")
	k.tick()
	if got := k.bindings(t, p)[0]; got.Access != "read" || got.State != "" || k.kv.Logins[b.DBUser].Access != "read" {
		t.Errorf("binding %+v, logins %+v", got, k.kv.Logins)
	}
}

// One slice or login the engine says no to does not lock the others out.
func TestOutsideOneRefusedSlice(t *testing.T) {
	for _, action := range []string{"slice_ensure", "grant_ensure"} {
		k := kvSetup(t)
		k.bound(t)
		for _, name := range []string{"carts", "mail"} {
			s := k.orders
			s.ID, s.Name, s.Slug = uuid.NewString(), name, name
			must(t, k.st.Tiles.Create(ctx, s))
			p, err := k.f.Provision(ctx, k.db, s)
			must(t, err)
			_, err = k.f.Bind(ctx, p, k.api, "write")
			must(t, err)
		}
		must(t, k.f.Ready(ctx, k.db))
		k.restart("t2")
		k.kv.Answer(action, servicetest.KVAnswer{Code: 20, Stderr: "no"})
		k.tick()
		if got := k.kv.Users(); len(got) != 2 {
			t.Errorf("%s refused once: logins %v, want the other two", action, got)
		}
		w, err := k.f.SliceWord(ctx, k.orders)
		must(t, err)
		if w != "starting" {
			t.Errorf("%s: word %q with a login missing", action, w)
		}
		k.tick()
		if got := k.kv.Users(); len(got) != 3 {
			t.Errorf("%s: logins %v after the next pass", action, got)
		}
	}
}
