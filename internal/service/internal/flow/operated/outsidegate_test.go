package operated_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// A slice_ensure that ran and was never heard of made a slice: keep keeps it.
func TestOutsideKeepAfterLostEnsure(t *testing.T) {
	for name, again := range map[string]*servicetest.KVAnswer{
		"answers":    nil,
		"lost again": {Lost: true},
		"busy":       {Code: 10},
	} {
		t.Run(name, func(t *testing.T) {
			k := kvSetup(t)
			k.kv.Answer("slice_ensure", servicetest.KVAnswer{Ran: true, Lost: true})
			if _, err := k.f.Provision(ctx, k.db, k.orders); err == nil {
				t.Fatal("provision answered")
			}
			p := k.provisions(t)[0]
			if again != nil {
				k.kv.Answer("slice_ensure", *again)
			}
			must(t, k.f.Drop(ctx, p, false, &bytes.Buffer{}))
			if slices.Contains(k.kv.Actions(), "slice_drop") {
				t.Fatalf("ran %v", k.kv.Actions())
			}
			k.keptWith(t, p.DBName)
		})
	}
}

// stale makes the next destructive call owe step, and step fail.
func (k *kvWorld) stale(t *testing.T, step string) {
	t.Helper()
	fail := servicetest.KVAnswer{Code: 1, Stderr: step + " broke"}
	if step == "ready" {
		k.restart("t2")
	} else {
		k.rev.File.Actions["restored"] = k.rev.File.Actions["ready"]
		must(t, k.f.Instances.SetRestoreOwed(ctx, k.instance.ID, store.RestoreOwed))
	}
	k.kv.Answer(step, fail)
}

// No data is destroyed on an engine that is not ready or not done restoring.
// Logins are held back only by the restore: a ready failing for good must not
// keep them alive.
func TestOutsideNoDropBeforeReady(t *testing.T) {
	for _, step := range []string{"ready", "restored"} {
		for _, verb := range []string{"unbind", "keep", "drop", "abandon", "forsake"} {
			t.Run(step+" "+verb, func(t *testing.T) {
				k := kvSetup(t)
				p, b := k.bound(t)
				if verb != "keep" {
					k.onRemove(t, "drop")
				}
				k.stale(t, step)
				var log bytes.Buffer
				var err error
				switch verb {
				case "unbind":
					err = k.f.Unbind(ctx, b)
				case "keep":
					err = k.f.Drop(ctx, p, false, &log)
				case "drop":
					err = k.f.Drop(ctx, p, true, &log)
				case "abandon":
					err = k.f.Abandon(ctx, p, true, &log)
				case "forsake":
					err = k.f.Forsake(ctx, b, &log)
				}
				revoked := step == "ready" && verb != "drop"
				if got := k.kv.Actions(); slices.Contains(got, "grant_drop") != revoked || slices.Contains(got, "slice_drop") {
					t.Errorf("ran %v", got)
				}
				switch verb {
				case "unbind":
					bs := k.bindings(t, p)
					if revoked && (err != nil || len(bs) != 0) || !revoked && (err == nil || len(bs) != 1 || bs[0].State != "deleting") {
						t.Errorf("err %v, bindings %+v", err, bs)
					}
				case "keep":
					if ps := k.provisions(t); revoked && (err != nil || len(ps) != 0) || !revoked && (err == nil || len(ps) != 1) {
						t.Errorf("err %v, rows %+v", err, ps)
					}
				case "drop":
					if ps := k.provisions(t); err == nil || len(ps) != 1 || ps[0].State != "deleting" {
						t.Errorf("err %v, rows %+v", err, ps)
					}
				case "abandon":
					must(t, err)
					kept, err := k.f.Instances.KeptNames(ctx, k.instance.ID)
					must(t, err)
					if len(k.provisions(t)) != 0 || len(kept) != 1 || len(k.slots(t)) != 1 || log.Len() == 0 {
						t.Errorf("rows %v, kept %v, log %q", k.provisions(t), kept, log.String())
					}
				case "forsake":
					must(t, err)
					if len(k.bindings(t, p)) != 0 || (log.Len() == 0) != revoked {
						t.Errorf("bindings %v, log %q", k.bindings(t, p), log.String())
					}
				}
			})
		}
	}
}

// On remove switched to keep while a removal is under way keeps the data: in
// Abandon's wait, and as late as between the logins and the data.
func TestOutsideKeepLate(t *testing.T) {
	for _, c := range []struct{ verb, at string }{
		{"abandon", "ready"}, {"abandon", "grant_drop"}, {"drop", "grant_drop"}, {"tick", "grant_drop"},
	} {
		t.Run(c.verb+" at "+c.at, func(t *testing.T) {
			k := kvSetup(t)
			p, _ := k.bound(t)
			k.onRemove(t, "drop")
			if c.verb == "tick" {
				k.kv.Answer("grant_drop", servicetest.KVAnswer{Code: 1})
				if err := k.f.Drop(ctx, p, true, &bytes.Buffer{}); err == nil {
					t.Fatal("drop answered")
				}
			}
			if c.at == "ready" {
				k.restart("t2")
			}
			k.kv.On = func(call servicetest.KVCall) {
				if call.Action == c.at {
					k.onRemove(t, "keep")
				}
			}
			switch c.verb {
			case "abandon":
				must(t, k.f.Abandon(ctx, p, true, &bytes.Buffer{}))
			case "drop":
				must(t, k.f.Drop(ctx, p, true, &bytes.Buffer{}))
			case "tick":
				k.tick()
			}
			k.kv.On = nil
			if len(k.kv.Users()) != 0 {
				t.Errorf("logins %v", k.kv.Users())
			}
			k.keptWith(t, p.DBName)
		})
	}
}

// Keeping a slice with no logins destroys nothing, so a failing ready does not
// hold it.
func TestOutsideKeepNoLoginsNotReady(t *testing.T) {
	k := kvSetup(t)
	p, err := k.f.Provision(ctx, k.db, k.orders)
	must(t, err)
	k.stale(t, "ready")
	must(t, k.f.Drop(ctx, p, false, &bytes.Buffer{}))
	k.keptWith(t, p.DBName)
}

// Another slice's login that will not come back holds up no drop.
func TestOutsideDropBesideFailedReplay(t *testing.T) {
	k := kvSetup(t)
	p, _ := k.bound(t)
	s := k.orders
	s.ID, s.Name, s.Slug = uuid.NewString(), "carts", "carts"
	must(t, k.st.Tiles.Create(ctx, s))
	other, err := k.f.Provision(ctx, k.db, s)
	must(t, err)
	_, err = k.f.Bind(ctx, other, k.api, "write")
	must(t, err)
	k.onRemove(t, "drop")
	k.restart("t2")
	k.kv.Answer("grant_ensure", servicetest.KVAnswer{Code: 1})
	must(t, k.f.Drop(ctx, p, true, &bytes.Buffer{}))
	if len(k.provisions(t)) != 1 || len(k.kv.Slices) != 1 {
		t.Errorf("rows %+v, engine %v", k.provisions(t), k.kv.Slices)
	}
}

// stuckRows fails to delete a provision, as a panel dying there would.
type stuckRows struct {
	store.ProvisionStore
	stuck bool
}

func (s *stuckRows) Delete(ctx context.Context, id string) error {
	if s.stuck {
		return errors.New("panel died")
	}
	return s.ProvisionStore.Delete(ctx, id)
}

// A slice_drop that ended well is remembered until its rows are gone.
func TestOutsideDropRowsLeft(t *testing.T) {
	for _, next := range []string{"keep", "tick", "another slice"} {
		t.Run(next, func(t *testing.T) {
			k := kvSetup(t)
			rows := &stuckRows{ProvisionStore: k.st.Provisions}
			k.f.Instances = operated.New(k.st.OperatedInstances, rows, k.st.Bindings, k.st.KeptSlices, k.st.OperatedSlots)
			p, _ := k.bound(t)
			k.onRemove(t, "drop")
			rows.stuck = true
			if err := k.f.Drop(ctx, p, true, &bytes.Buffer{}); err == nil {
				t.Fatal("drop answered")
			}
			rows.stuck = false
			k.fake.OnActionExit = func(string) (int, bool) { return 0, true }
			switch next {
			case "keep":
				k.onRemove(t, "keep")
				must(t, k.f.Drop(ctx, p, false, &bytes.Buffer{}))
			case "tick":
				k.onRemove(t, "keep")
				k.tick()
			case "another slice":
				k.onRemove(t, "keep")
				s := k.orders
				s.ID, s.Name, s.Slug = uuid.NewString(), "carts", "carts"
				must(t, k.st.Tiles.Create(ctx, s))
				_, err := k.f.Provision(ctx, k.db, s)
				must(t, err)
			}
			kept, err := k.f.Instances.KeptNames(ctx, k.instance.ID)
			must(t, err)
			gone := !slices.ContainsFunc(k.provisions(t), func(r store.Provision) bool { return r.ID == p.ID })
			if len(kept) != 0 || !gone || k.row(t).ActionExec != "" {
				t.Errorf("kept %v, rows %+v, exec %q", kept, k.provisions(t), k.row(t).ActionExec)
			}
		})
	}
}

// On remove set to keep while the drop waits: nothing is dropped.
func TestOutsideKeepBeforeDrop(t *testing.T) {
	k := kvSetup(t)
	p, b := k.bound(t)
	k.onRemove(t, "drop")
	k.restart("t2")
	k.kv.On = func(c servicetest.KVCall) {
		if c.Action == "ready" {
			k.onRemove(t, "keep")
		}
	}
	err := k.f.Drop(ctx, p, true, &bytes.Buffer{})
	k.kv.On = nil
	if !isConflict(err) {
		t.Fatalf("drop = %v", err)
	}
	if slices.Contains(k.kv.Actions(), "slice_drop") || slices.Contains(k.kv.Actions(), "grant_drop") {
		t.Errorf("ran %v", k.kv.Actions())
	}
	if ps, bs := k.provisions(t), k.bindings(t, p); len(ps) != 1 || ps[0].State != "" || len(bs) != 1 || bs[0].ID != b.ID {
		t.Errorf("rows %+v, bindings %+v", ps, bs)
	}
	k.tick() // the new start still owes this slice its logins
	if got := k.kv.Users(); !slices.Equal(got, []string{b.DBUser}) {
		t.Errorf("logins %v, want %s", got, b.DBUser)
	}
}
