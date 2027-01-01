package store

import (
	"context"
	"time"
)

// OperatorRevision is a row of operator_revisions: one reviewed file of an
// operator, numbered from 1 per operator. Never updated.
type OperatorRevision struct {
	ID          string    `db:"id" json:"id"`
	OperatorID  string    `db:"operator_id" json:"operator_id"`
	Number      int       `db:"number" json:"number"`
	Contract    int       `db:"contract" json:"contract"`
	Hash        string    `db:"hash" json:"hash"`
	Version     string    `db:"version" json:"version"`
	ImageDigest string    `db:"image_digest" json:"image_digest"`
	Source      string    `db:"source" json:"source"`
	YAML        string    `db:"yaml" json:"yaml"`
	ApprovedBy  string    `db:"approved_by" json:"approved_by"`
	CreatedAt   time.Time `db:"created_at" json:"created_at"`
}

type OperatorRevisionStore interface {
	Create(ctx context.Context, r OperatorRevision) error
	Get(ctx context.Context, id string) (OperatorRevision, error)
	ListByOperator(ctx context.Context, operatorID string) ([]OperatorRevision, error)
	// Delete fails while an instance runs the revision.
	Delete(ctx context.Context, id string) error
}

var operatorRevisionsT = newTable[OperatorRevision]("operator_revisions", nil)

type operatorRevisions struct{ crud[OperatorRevision] }

func (s operatorRevisions) ListByOperator(ctx context.Context, operatorID string) ([]OperatorRevision, error) {
	return s.many(ctx, "operator_id = ?", operatorID)
}
