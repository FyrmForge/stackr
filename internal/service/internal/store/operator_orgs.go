package store

import "context"

// OperatorOrgStore is the orgs an operator is shared with (operator_orgs).
type OperatorOrgStore interface {
	// Add shares the operator with the org; a share it has is left as is.
	Add(ctx context.Context, operatorID, orgID string) error
	// DeleteByOperator drops every share of the operator.
	DeleteByOperator(ctx context.Context, operatorID string) error
	ListByOperator(ctx context.Context, operatorID string) ([]string, error)
	// ListByOrg lists the operator ids shared with the org.
	ListByOrg(ctx context.Context, orgID string) ([]string, error)
}

type operatorOrgs struct{ q querier }

func (s operatorOrgs) Add(ctx context.Context, operatorID, orgID string) error {
	_, err := s.q.ExecContext(ctx, "INSERT INTO operator_orgs (operator_id, org_id) VALUES (?, ?) ON CONFLICT DO NOTHING", operatorID, orgID)
	return mapErr(err)
}

func (s operatorOrgs) DeleteByOperator(ctx context.Context, operatorID string) error {
	_, err := s.q.ExecContext(ctx, "DELETE FROM operator_orgs WHERE operator_id = ?", operatorID)
	return mapErr(err)
}

func (s operatorOrgs) ListByOperator(ctx context.Context, operatorID string) ([]string, error) {
	var ids []string
	err := s.q.SelectContext(ctx, &ids, "SELECT org_id FROM operator_orgs WHERE operator_id = ? ORDER BY org_id", operatorID)
	return ids, mapErr(err)
}

func (s operatorOrgs) ListByOrg(ctx context.Context, orgID string) ([]string, error) {
	var ids []string
	err := s.q.SelectContext(ctx, &ids, "SELECT operator_id FROM operator_orgs WHERE org_id = ? ORDER BY operator_id", orgID)
	return ids, mapErr(err)
}
