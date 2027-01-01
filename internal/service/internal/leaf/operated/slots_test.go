package operated_test

import (
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func TestAllocateSlotLowestFreeKeepAndRelease(t *testing.T) {
	l, _, _, tiles := setup(t)
	m, _ := l.Create(ctx, tiles["db"], "postgres", "root", "db:5432")

	a, err := l.AllocateSlot(ctx, m.ID, "orders", 1, 3)
	must(t, err)
	b, err := l.AllocateSlot(ctx, m.ID, "billing", 1, 3)
	must(t, err)
	if a.Slot != 1 || b.Slot != 2 {
		t.Fatalf("slots = %d, %d", a.Slot, b.Slot)
	}

	// a name that holds a slot keeps it
	again, err := l.AllocateSlot(ctx, m.ID, "orders", 1, 3)
	must(t, err)
	if again.ID != a.ID || again.Slot != 1 {
		t.Fatalf("keep = %+v, want %+v", again, a)
	}

	// released, the lowest free number is handed out again, with a new row
	must(t, l.ReleaseSlot(ctx, m.ID, "orders"))
	c, err := l.AllocateSlot(ctx, m.ID, "carts", 1, 3)
	must(t, err)
	if c.Slot != 1 || c.ID == a.ID {
		t.Fatalf("reallocate = %+v, released %+v", c, a)
	}

	held, err := l.Slots(ctx, m.ID)
	must(t, err)
	if len(held) != 2 {
		t.Fatalf("held = %+v", held)
	}
}

func TestAllocateSlotFullRange(t *testing.T) {
	l, _, _, tiles := setup(t)
	m, _ := l.Create(ctx, tiles["db"], "postgres", "root", "db:5432")

	// the range starts at first, not at 1
	for _, name := range []string{"a", "b"} {
		_, err := l.AllocateSlot(ctx, m.ID, name, 5, 2)
		must(t, err)
	}
	_, err := l.AllocateSlot(ctx, m.ID, "c", 5, 2)
	if c, ok := errs.IsConflict(err); !ok || c.Msg != "all 2 slots are taken" {
		t.Fatalf("full range = %v", err)
	}
	if _, err := l.AllocateSlot(ctx, m.ID, "a", 5, 2); err != nil {
		t.Fatalf("a held name in a full range = %v", err)
	}
}

// Deleting the slice's row does not free its slot: only ReleaseSlot does.
func TestSlotOnlyFreedByRelease(t *testing.T) {
	l, _, _, tiles := setup(t)
	m, _ := l.Create(ctx, tiles["db"], "postgres", "root", "db:5432")
	p, err := l.CreateProvision(ctx, m, tiles["orders"], operated.Slice{DBName: "orders", DBUser: "orders", DBPassword: "x"})
	must(t, err)
	_, err = l.AllocateSlot(ctx, m.ID, "orders", 1, 1)
	must(t, err)
	must(t, l.DeleteProvision(ctx, p.ID))
	if _, err := l.AllocateSlot(ctx, m.ID, "other", 1, 1); err == nil {
		t.Fatal("slot freed without a release")
	}
}

func TestPendingAndStateWrites(t *testing.T) {
	l, _, _, tiles := setup(t)
	m, _ := l.Create(ctx, tiles["db"], "postgres", "root", "db:5432")
	p, err := l.CreatePendingProvision(ctx, m, tiles["orders"], operated.Slice{DBName: "orders", DBUser: "orders", DBPassword: "x"})
	must(t, err)
	if p.State != "pending" {
		t.Fatalf("state = %q", p.State)
	}

	p, err = l.SetProvisionState(ctx, p, "deleting", "drop asked")
	must(t, err)
	// an update of another column from a stale row does not revert the state
	p.Public = true
	_, err = l.SetPublic(ctx, p, false, "")
	must(t, err)
	got, err := l.GetProvision(ctx, p.ID)
	must(t, err)
	if got.State != "deleting" || got.StateReason != "drop asked" {
		t.Fatalf("state after update = %q %q", got.State, got.StateReason)
	}
	if _, err := l.SetProvisionState(ctx, p, "bogus", ""); err == nil {
		t.Error("unknown provision state accepted")
	}

	cred := operated.Cred{Access: "read", User: "u", Password: "p"}
	b, err := l.BindPending(ctx, got, tiles["api"], cred)
	must(t, err)
	if b.State != "pending" {
		t.Fatalf("binding state = %q", b.State)
	}
	b, err = l.SetBindingState(ctx, b, "", "", "write")
	must(t, err)
	stored, err := l.Bindings(ctx, got.ID)
	must(t, err)
	if len(stored) != 1 || stored[0].State != "" || stored[0].WantAccess != "write" {
		t.Fatalf("binding = %+v", stored)
	}
	if _, err := l.SetBindingState(ctx, b, "", "", "admin"); err == nil {
		t.Error("unknown access accepted")
	}
}

// UpdateCore and Update from a row read before the write must not revert
// the revision, the replay marker or the action exec.
func TestStaleRowKeepsNewInstanceColumns(t *testing.T) {
	l, st, _, tiles := setup(t)
	now := time.Now().UTC()
	must(t, st.Operators.Create(ctx, store.Operator{ID: "op1", Name: "valkey", Label: "Valkey", CreatedAt: now, UpdatedAt: now}))
	must(t, st.OperatorRevisions.Create(ctx, store.OperatorRevision{
		ID: "rev1", OperatorID: "op1", Number: 1, Hash: "h", Version: "9", ImageDigest: "d", Source: "paste", YAML: "y", ApprovedBy: "me", CreatedAt: now,
	}))
	m, err := l.CreateFromRevision(ctx, tiles["db"], "valkey", "root", "db:6379", "rev1")
	must(t, err)
	if m.OperatorRevisionID == nil || *m.OperatorRevisionID != "rev1" {
		t.Fatalf("revision = %v", m.OperatorRevisionID)
	}
	stale := m // read before the writes below

	must(t, st.OperatedInstances.SetReplayed(ctx, m.ID, "cid:2026"))
	must(t, st.OperatedInstances.SetActionExec(ctx, m.ID, "exec-1"))

	stale.OperatorRevisionID = nil
	must(t, st.OperatedInstances.UpdateCore(ctx, stale))
	got, err := st.OperatedInstances.Get(ctx, m.ID)
	must(t, err)
	if got.OperatorRevisionID == nil || *got.OperatorRevisionID != "rev1" || got.ReplayedStart != "cid:2026" || got.ActionExec != "exec-1" {
		t.Fatalf("after UpdateCore = %+v", got)
	}

	// Update writes the revision, but still not the two markers
	rev := "rev1"
	stale.OperatorRevisionID = &rev
	stale.AdminUser = "other"
	must(t, st.OperatedInstances.Update(ctx, stale))
	got, err = st.OperatedInstances.Get(ctx, m.ID)
	must(t, err)
	if got.AdminUser != "other" || got.ReplayedStart != "cid:2026" || got.ActionExec != "exec-1" {
		t.Fatalf("after Update = %+v", got)
	}
}

// A revision an instance runs cannot be deleted; its database refuses it.
func TestRevisionInUseCannotBeDeleted(t *testing.T) {
	l, st, _, tiles := setup(t)
	now := time.Now().UTC()
	must(t, st.Operators.Create(ctx, store.Operator{ID: "op1", Name: "valkey", Label: "Valkey", CreatedAt: now, UpdatedAt: now}))
	must(t, st.OperatorRevisions.Create(ctx, store.OperatorRevision{
		ID: "rev1", OperatorID: "op1", Number: 1, Hash: "h", Version: "9", ImageDigest: "d", Source: "paste", YAML: "y", ApprovedBy: "me", CreatedAt: now,
	}))
	_, err := l.CreateFromRevision(ctx, tiles["db"], "valkey", "root", "db:6379", "rev1")
	must(t, err)
	if err := st.OperatorRevisions.Delete(ctx, "rev1"); err == nil {
		t.Fatal("a used revision was deleted")
	}
	if _, err := st.OperatorRevisions.Get(ctx, "rev1"); err != nil {
		t.Fatalf("revision gone: %v", err)
	}
}
