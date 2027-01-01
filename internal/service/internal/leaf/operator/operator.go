// Package operator owns operators imported from a YAML file: one row per
// operator, its immutable numbered revisions (the reviewed files) and the
// orgs it is shared with. Build the leaf on a store.Tx's tables: Create,
// AddRevision and SetShared write two tables each and must land together.
package operator

import (
	"context"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type Leaf struct {
	ops  store.OperatorStore
	revs store.OperatorRevisionStore
	orgs store.OperatorOrgStore
}

func New(ops store.OperatorStore, revs store.OperatorRevisionStore, orgs store.OperatorOrgStore) *Leaf {
	return &Leaf{ops: ops, revs: revs, orgs: orgs}
}

// nameRE is the contract's name rule.
var nameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)

// Draft is one reviewed file, as a revision keeps it.
type Draft struct {
	Contract    int
	Hash        string
	Version     string
	ImageDigest string
	Source      string
	YAML        string
	ApprovedBy  string
}

func revision(operatorID string, number int, d Draft, now time.Time) store.OperatorRevision {
	return store.OperatorRevision{
		ID:          uuid.NewString(),
		OperatorID:  operatorID,
		Number:      number,
		Contract:    d.Contract,
		Hash:        d.Hash,
		Version:     d.Version,
		ImageDigest: d.ImageDigest,
		Source:      d.Source,
		YAML:        d.YAML,
		ApprovedBy:  d.ApprovedBy,
		CreatedAt:   now,
	}
}

// Create makes the operator with its first revision, which it runs.
func (l *Leaf) Create(ctx context.Context, name, label string, d Draft) (store.Operator, store.OperatorRevision, error) {
	if !nameRE.MatchString(name) {
		return store.Operator{}, store.OperatorRevision{}, errs.Invalidf("name", "use 2 to 32 lower-case letters, digits and hyphens, starting with a letter")
	}
	now := time.Now().UTC()
	op := store.Operator{ID: uuid.NewString(), Name: name, Label: label, CreatedAt: now, UpdatedAt: now}
	if err := l.ops.Create(ctx, op); err != nil {
		return op, store.OperatorRevision{}, err
	}
	rev := revision(op.ID, 1, d, now)
	if err := l.revs.Create(ctx, rev); err != nil {
		return op, rev, err
	}
	op.CurrentRevisionID = &rev.ID
	return op, rev, l.ops.SetCurrent(ctx, op.ID, rev.ID, now)
}

// AddRevision stores a new revision of the operator and makes it the one it
// runs, under the new file's label. The numbers go on from the last one; no
// older revision is edited. Build the leaf on a store.Tx's tables.
func (l *Leaf) AddRevision(ctx context.Context, operatorID, label string, d Draft) (store.OperatorRevision, error) {
	op, err := l.ops.Get(ctx, operatorID)
	if err != nil {
		return store.OperatorRevision{}, err
	}
	revs, err := l.revs.ListByOperator(ctx, operatorID)
	if err != nil {
		return store.OperatorRevision{}, err
	}
	last := 0
	for _, r := range revs {
		last = max(last, r.Number)
	}
	now := time.Now().UTC()
	rev := revision(operatorID, last+1, d, now)
	if err := l.revs.Create(ctx, rev); err != nil {
		return rev, err
	}
	op.Label, op.CurrentRevisionID, op.UpdatedAt = label, &rev.ID, now
	return rev, l.ops.Update(ctx, op)
}

func (l *Leaf) Get(ctx context.Context, id string) (store.Operator, error) {
	return l.ops.Get(ctx, id)
}

func (l *Leaf) GetByName(ctx context.Context, name string) (store.Operator, error) {
	return l.ops.GetByName(ctx, name)
}

func (l *Leaf) List(ctx context.Context) ([]store.Operator, error) {
	return l.ops.List(ctx)
}

// Revision is one revision by id.
func (l *Leaf) Revision(ctx context.Context, id string) (store.OperatorRevision, error) {
	return l.revs.Get(ctx, id)
}

// Revisions are the operator's revisions, oldest first.
func (l *Leaf) Revisions(ctx context.Context, operatorID string) ([]store.OperatorRevision, error) {
	revs, err := l.revs.ListByOperator(ctx, operatorID)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(revs, func(a, b store.OperatorRevision) int { return a.Number - b.Number })
	return revs, nil
}

// SetShared shares the operator with every org when all is set, else with
// exactly orgIDs. Build the leaf on a store.Tx's tables: the flag and the
// list land together.
func (l *Leaf) SetShared(ctx context.Context, operatorID string, all bool, orgIDs []string) error {
	if err := l.ops.SetAllOrgs(ctx, operatorID, all, time.Now().UTC()); err != nil {
		return err
	}
	if err := l.orgs.DeleteByOperator(ctx, operatorID); err != nil {
		return err
	}
	for _, o := range orgIDs {
		if err := l.orgs.Add(ctx, operatorID, o); err != nil {
			return err
		}
	}
	return nil
}

// SharedWith are the operators an org may use: those shared with every org
// and those shared with it.
func (l *Leaf) SharedWith(ctx context.Context, orgID string) ([]store.Operator, error) {
	ids, err := l.orgs.ListByOrg(ctx, orgID)
	if err != nil {
		return nil, err
	}
	all, err := l.ops.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []store.Operator
	for _, o := range all {
		if o.AllOrgs || slices.Contains(ids, o.ID) {
			out = append(out, o)
		}
	}
	return out, nil
}

// Delete removes the operator and its revisions and shares. uses counts the
// instances that run one of its revisions; the caller counts them.
func (l *Leaf) Delete(ctx context.Context, id string, uses int) error {
	if uses == 1 {
		return errs.Conflictf("1 tile still runs this operator. Remove it first.")
	}
	if uses > 0 {
		return errs.Conflictf("%d tiles still run this operator. Remove them first.", uses)
	}
	return l.ops.Delete(ctx, id)
}
