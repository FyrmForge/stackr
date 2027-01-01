package store

import (
	"context"
	"time"
)

// Operator is a row of operators: an engine a file defines, by name. Its
// revisions are the files; CurrentRevisionID is the one it runs now. AllOrgs
// shares it with every org; otherwise operator_orgs lists the ones it is
// shared with.
type Operator struct {
	ID                string    `db:"id" json:"id"`
	Name              string    `db:"name" json:"name"`
	Label             string    `db:"label" json:"label"`
	CurrentRevisionID *string   `db:"current_revision_id" json:"current_revision_id"`
	AllOrgs           bool      `db:"all_orgs" json:"all_orgs"`
	CreatedAt         time.Time `db:"created_at" json:"created_at"`
	UpdatedAt         time.Time `db:"updated_at" json:"updated_at"`
}

type OperatorStore interface {
	Create(ctx context.Context, o Operator) error
	Get(ctx context.Context, id string) (Operator, error)
	GetByName(ctx context.Context, name string) (Operator, error)
	List(ctx context.Context) ([]Operator, error)
	Update(ctx context.Context, o Operator) error
	// SetCurrent and SetAllOrgs write their own columns and no other.
	SetCurrent(ctx context.Context, id, revisionID string, at time.Time) error
	SetAllOrgs(ctx context.Context, id string, all bool, at time.Time) error
	Delete(ctx context.Context, id string) error
}

var operatorsT = newTable[Operator]("operators", nil)

type operators struct{ crud[Operator] }

func (s operators) GetByName(ctx context.Context, name string) (Operator, error) {
	return s.one(ctx, "name = ?", name)
}

func (s operators) List(ctx context.Context) ([]Operator, error) {
	return s.many(ctx, "1 = 1")
}

func (s operators) SetCurrent(ctx context.Context, id, revisionID string, at time.Time) error {
	res, err := s.q.ExecContext(ctx, "UPDATE operators SET current_revision_id = ?, updated_at = ? WHERE id = ?", revisionID, at, id)
	return affected(res, err)
}

func (s operators) SetAllOrgs(ctx context.Context, id string, all bool, at time.Time) error {
	res, err := s.q.ExecContext(ctx, "UPDATE operators SET all_orgs = ?, updated_at = ? WHERE id = ?", all, at, id)
	return affected(res, err)
}
