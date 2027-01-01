package operated_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// readd removes the instance and makes it again on the same tile, as a
// release that drops it and a later one that adds it back would.
func (k *kvWorld) readd(t *testing.T) {
	t.Helper()
	k.remove(t)
	old := k.instance
	m, err := k.f.Instances.CreateFromRevision(ctx, k.db.ID, old.Engine, "stackr", "", *old.OperatorRevisionID)
	must(t, err)
	k.instance = m
}

// remove is what promote does: the volumes are orphaned, then the teardown.
func (k *kvWorld) remove(t *testing.T) {
	t.Helper()
	vs, err := k.f.Volumes.List(ctx, volume.Scope{Kind: "env", ID: k.db.EnvironmentID})
	must(t, err)
	for _, v := range vs {
		_, err := k.f.Volumes.Orphan(ctx, v)
		must(t, err)
	}
	must(t, k.f.Teardown(ctx, k.db, false, &bytes.Buffer{}))
}

func TestKeptSlicesComeBackWithTheVolume(t *testing.T) {
	k := kvSetup(t)
	_, err := k.f.Container(ctx, k.db)
	must(t, err)
	p, _ := k.bound(t)
	slot := k.slots(t)[0]
	must(t, k.f.Drop(ctx, p, false, &bytes.Buffer{}))

	k.readd(t)
	_, err = k.f.Container(ctx, k.db)
	must(t, err)
	if got := k.slots(t); len(got) != 1 || got[0].ID != slot.ID || got[0].Slot != slot.Slot || got[0].DBName != slot.DBName {
		t.Fatalf("slots after adding back %+v, want %+v", got, slot)
	}
	back, err := k.f.Provision(ctx, k.db, k.orders)
	must(t, err)
	if got := k.slots(t); back.DBName != p.DBName || len(got) != 1 || got[0].ID != slot.ID {
		t.Fatalf("slice %s, slots %+v", back.DBName, got)
	}
	from := "s:dev:db"
	billing, err := k.f.Tiles.Create(ctx, store.Tile{
		StackID: k.db.StackID, EnvironmentID: k.db.EnvironmentID, Name: "billing", Kind: tile.Slice, ProvisionFrom: &from,
	})
	must(t, err)
	_, err = k.f.Provision(ctx, k.db, billing)
	must(t, err)
	if got := k.slots(t); len(got) != 2 || got[0].Slot == got[1].Slot {
		t.Fatalf("a new slice: slots %+v", got)
	}
}

// keptOne is an instance whose orders slice was removed with its data kept.
func keptOne(t *testing.T) *kvWorld {
	t.Helper()
	k := kvSetup(t)
	_, err := k.f.Container(ctx, k.db)
	must(t, err)
	p, _ := k.bound(t)
	must(t, k.f.Drop(ctx, p, false, &bytes.Buffer{}))
	return k
}

func (k *kvWorld) data(t *testing.T) store.Volume {
	t.Helper()
	v, err := k.f.Volumes.BySlug(ctx, volume.Scope{Kind: "env", ID: k.db.EnvironmentID}, "db-data")
	must(t, err)
	return v
}

type noDelete struct{ store.OperatedInstanceStore }

func (noDelete) Delete(context.Context, string) error { return errors.New("the panel died") }

func TestKeptSlicesSurviveACrashBeforeTheDelete(t *testing.T) {
	k := keptOne(t)
	slot := k.slots(t)[0]
	real := k.f.Instances
	k.f.Instances = operated.New(noDelete{k.st.OperatedInstances}, k.st.Provisions, k.st.Bindings, k.st.KeptSlices, k.st.OperatedSlots)
	if err := k.f.Teardown(ctx, k.db, false, &bytes.Buffer{}); err == nil {
		t.Fatal("teardown answered")
	}
	k.f.Instances = real
	if k.data(t).KeptSlots == "" || len(k.slots(t)) != 1 {
		t.Fatalf("volume %q, slots %+v", k.data(t).KeptSlots, k.slots(t))
	}
	k.readd(t)
	_, err := k.f.Container(ctx, k.db)
	must(t, err)
	if got := k.slots(t); len(got) != 1 || got[0].ID != slot.ID {
		t.Fatalf("slots %+v, want %+v", got, slot)
	}
	// cleared: another deploy changes nothing, even with the slot gone since
	must(t, k.f.Instances.ReleaseSlot(ctx, k.instance.ID, slot.DBName))
	_, err = k.f.Container(ctx, k.db)
	must(t, err)
	if k.data(t).KeptSlots != "" || len(k.slots(t)) != 0 {
		t.Fatalf("second call: volume %q, slots %+v", k.data(t).KeptSlots, k.slots(t))
	}
}

func TestKeptSlicesRefuseAnotherOperator(t *testing.T) {
	k := keptOne(t)
	k.readd(t)
	other := strings.Replace(k.data(t).KeptSlots, `"Operator":"`+k.instance.Engine+`"`, `"Operator":"other"`, 1)
	must(t, k.f.Volumes.SetKeptSlots(ctx, k.data(t), other))
	if _, err := k.f.Container(ctx, k.db); !isConflict(err) {
		t.Fatalf("another operator = %v", err)
	}
	// a whole-row write of the volume leaves the record alone
	v := k.data(t)
	v.KeptSlots = ""
	must(t, k.st.Volumes.Update(ctx, v))
	kept, err := k.f.Instances.KeptNames(ctx, k.instance.ID)
	must(t, err)
	if k.data(t).KeptSlots != other || len(k.slots(t)) != 0 || len(kept) != 0 {
		t.Fatalf("volume %q, slots %+v, kept %v", k.data(t).KeptSlots, k.slots(t), kept)
	}
}

// diedAtDelete is a removal that wrote the volume and never deleted the rows.
func (k *kvWorld) diedAtDelete(t *testing.T) {
	t.Helper()
	real := k.f.Instances
	k.f.Instances = operated.New(noDelete{k.st.OperatedInstances}, k.st.Provisions, k.st.Bindings, k.st.KeptSlices, k.st.OperatedSlots)
	if err := k.f.Teardown(ctx, k.db, false, &bytes.Buffer{}); err == nil {
		t.Fatal("teardown answered")
	}
	k.f.Instances = real
}

// dropAll adds orders back and drops it with its data: nothing is kept.
func (k *kvWorld) dropAll(t *testing.T) {
	t.Helper()
	p, err := k.f.Provision(ctx, k.db, k.orders)
	must(t, err)
	must(t, k.f.Drop(ctx, p, true, &bytes.Buffer{}))
}

// The instance that wrote the record still has its rows: they are the truth.
func TestKeptRecordIsNotReplayedOnItsWriter(t *testing.T) {
	k := keptOne(t)
	k.diedAtDelete(t)
	k.dropAll(t)
	from := "s:dev:db"
	billing, err := k.f.Tiles.Create(ctx, store.Tile{
		StackID: k.db.StackID, EnvironmentID: k.db.EnvironmentID, Name: "billing", Kind: tile.Slice, ProvisionFrom: &from,
	})
	must(t, err)
	p, err := k.f.Provision(ctx, k.db, billing)
	must(t, err)
	_, err = k.f.Container(ctx, k.db)
	must(t, err)
	if got := k.slots(t); len(got) != 1 || got[0].DBName != p.DBName || k.data(t).KeptSlots != "" {
		t.Fatalf("slots %+v, volume %q", got, k.data(t).KeptSlots)
	}
}

func TestKeptRecordGoesWhenNothingIsKept(t *testing.T) {
	k := keptOne(t)
	k.diedAtDelete(t)
	k.dropAll(t)
	k.readd(t)
	_, err := k.f.Container(ctx, k.db)
	must(t, err)
	if len(k.slots(t)) != 0 || k.data(t).KeptSlots != "" {
		t.Fatalf("slots %+v, volume %q", k.slots(t), k.data(t).KeptSlots)
	}
}

type onePut struct {
	store.KeptSliceStore
	left int
}

func (s *onePut) Put(ctx context.Context, k store.KeptSlice) error {
	if s.left--; s.left < 0 {
		return errors.New("the panel died")
	}
	return s.KeptSliceStore.Put(ctx, k)
}

// A take that stopped halfway leaves fewer rows than the volume's record: the
// next removal must not write those over it.
func TestKeptRecordSurvivesAHalfTake(t *testing.T) {
	k := keptOne(t)
	from := "s:dev:db"
	billing, err := k.f.Tiles.Create(ctx, store.Tile{
		StackID: k.db.StackID, EnvironmentID: k.db.EnvironmentID, Name: "billing", Kind: tile.Slice, ProvisionFrom: &from,
	})
	must(t, err)
	p, err := k.f.Provision(ctx, k.db, billing)
	must(t, err)
	must(t, k.f.Drop(ctx, p, false, &bytes.Buffer{}))
	want := k.slots(t)

	k.readd(t)
	real := k.f.Instances
	k.f.Instances = operated.New(k.st.OperatedInstances, k.st.Provisions, k.st.Bindings, &onePut{k.st.KeptSlices, 1}, k.st.OperatedSlots)
	if _, err := k.f.Container(ctx, k.db); err == nil {
		t.Fatal("deploy answered")
	}
	k.f.Instances = real
	k.readd(t)
	_, err = k.f.Container(ctx, k.db)
	must(t, err)
	kept, err := k.f.Instances.KeptNames(ctx, k.instance.ID)
	must(t, err)
	got := k.slots(t)
	if len(kept) != 2 || len(got) != 2 || got[0].ID != want[0].ID || got[1].ID != want[1].ID {
		t.Fatalf("kept %v, slots %+v, want %+v", kept, got, want)
	}
}

// Another operator's record on a volume neither blocks the removal nor goes.
func TestKeptRecordOfAnotherOperatorStaysOnRemoval(t *testing.T) {
	k := keptOne(t)
	k.readd(t)
	other := strings.Replace(k.data(t).KeptSlots, `"Operator":"`+k.instance.Engine+`"`, `"Operator":"other"`, 1)
	must(t, k.f.Volumes.SetKeptSlots(ctx, k.data(t), other))
	if _, err := k.f.Container(ctx, k.db); !isConflict(err) { // the volume is its own now
		t.Fatalf("another operator = %v", err)
	}
	p, err := k.f.Provision(ctx, k.db, k.orders) // something of its own to write
	must(t, err)
	must(t, k.f.Drop(ctx, p, false, &bytes.Buffer{}))
	k.remove(t)
	if k.data(t).KeptSlots != other {
		t.Fatalf("volume %q", k.data(t).KeptSlots)
	}
}
