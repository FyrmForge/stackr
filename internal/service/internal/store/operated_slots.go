package store

import (
	"context"
	"time"
)

// OperatedSlot is a row of operated_slots: the number a slice's database
// holds on an instance. The row goes only when it is released.
type OperatedSlot struct {
	ID         string    `db:"id" json:"id"`
	InstanceID string    `db:"instance_id" json:"instance_id"`
	Slot       int       `db:"slot" json:"slot"`
	DBName     string    `db:"db_name" json:"db_name"`
	CreatedAt  time.Time `db:"created_at" json:"created_at"`
}

type OperatedSlotStore interface {
	Create(ctx context.Context, s OperatedSlot) error
	ListByInstance(ctx context.Context, instanceID string) ([]OperatedSlot, error)
	// GetByName is the slot holding the db name; ErrNotFound when none does.
	GetByName(ctx context.Context, instanceID, dbName string) (OperatedSlot, error)
	// DeleteByName releases the slot holding the name; none is not an error.
	DeleteByName(ctx context.Context, instanceID, dbName string) error
}

var operatedSlotsT = newTable[OperatedSlot]("operated_slots", nil)

type operatedSlots struct{ crud[OperatedSlot] }

func (s operatedSlots) ListByInstance(ctx context.Context, instanceID string) ([]OperatedSlot, error) {
	return s.many(ctx, "instance_id = ?", instanceID)
}

func (s operatedSlots) GetByName(ctx context.Context, instanceID, dbName string) (OperatedSlot, error) {
	return s.one(ctx, "instance_id = ? AND db_name = ?", instanceID, dbName)
}

func (s operatedSlots) DeleteByName(ctx context.Context, instanceID, dbName string) error {
	_, err := s.q.ExecContext(ctx, "DELETE FROM operated_slots WHERE instance_id = ? AND db_name = ?", instanceID, dbName)
	return mapErr(err)
}
