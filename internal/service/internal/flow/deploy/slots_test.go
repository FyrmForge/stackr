package deploy_test

import (
	"context"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

type oneProvision struct{ store.ProvisionStore }

func (oneProvision) ListByInstance(context.Context, string) ([]store.Provision, error) {
	return []store.Provision{{ID: "p", DBName: "a", DBUser: "a"}}, nil
}

// goingLogins has its logins on the first read and none after.
type goingLogins struct {
	store.BindingStore
	reads *int
}

func (g goingLogins) ListByProvision(context.Context, string) ([]store.Binding, error) {
	if *g.reads++; *g.reads > 1 {
		return nil, nil
	}
	return []store.Binding{{DBUser: "a--x"}, {DBUser: "a--y"}}, nil
}

type oneSlot struct{ store.OperatedSlotStore }

func (oneSlot) ListByInstance(context.Context, string) ([]store.OperatedSlot, error) {
	return []store.OperatedSlot{{DBName: "a", Slot: 1}}, nil
}

// A login removed while the slots are counted does not panic it.
func TestSlotRoomSurvivesALoginGoingAway(t *testing.T) {
	w := setup(t)
	st := w.st
	rev := servicetest.SeedKV(t, st)
	w.f.Operated = operated.New(st.OperatedInstances, oneProvision{st.Provisions},
		goingLogins{st.Bindings, new(int)}, st.KeptSlices, oneSlot{st.OperatedSlots})
	m := store.OperatedInstance{ID: "i", Engine: rev.File.Name, OperatorRevisionID: &rev.RevisionID}
	if err := w.f.SlotRoom(ctx, m, "store", nil, nil, 1); err != nil {
		t.Fatal(err)
	}
}
