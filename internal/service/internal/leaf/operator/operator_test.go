package operator_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/operator"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

var ctx = context.Background()

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func draft(yaml string) operator.Draft {
	return operator.Draft{Contract: 1, Hash: "h", Version: "9.2.2", ImageDigest: "valkey@sha256:x", Source: "paste", YAML: yaml, ApprovedBy: "me"}
}

// newOrg adds an org the operator can be shared with.
func newOrg(t *testing.T, st *store.Store, slug string) string {
	t.Helper()
	id := uuid.NewString()
	must(t, st.Orgs.Create(ctx, store.Org{ID: id, Name: slug, Slug: slug, EnvColors: "{}", Settings: "{}", CreatedAt: time.Now()}))
	return id
}

// The leaf writes two tables per call, so it runs on a transaction's tables.
func TestCreateRevisionsAndShares(t *testing.T) {
	st := servicetest.Store(t)
	orgA, orgB := newOrg(t, st, "a"), newOrg(t, st, "b")

	var op store.Operator
	var first store.OperatorRevision
	must(t, st.Tx(ctx, func(tx store.Tx) error {
		l := operator.New(tx.Operators, tx.OperatorRevisions, tx.OperatorOrgs)
		var err error
		op, first, err = l.Create(ctx, "valkey", "Valkey", draft("v1"))
		return err
	}))
	if op.CurrentRevisionID == nil || *op.CurrentRevisionID != first.ID || first.Number != 1 {
		t.Fatalf("create: op %+v first %+v", op, first)
	}

	must(t, st.Tx(ctx, func(tx store.Tx) error {
		l := operator.New(tx.Operators, tx.OperatorRevisions, tx.OperatorOrgs)
		r, err := l.AddRevision(ctx, op.ID, op.Label, draft("v2"))
		if err != nil || r.Number != 2 {
			t.Fatalf("second revision = %+v %v", r, err)
		}
		return l.SetShared(ctx, op.ID, false, []string{orgA})
	}))

	l := operator.New(st.Operators, st.OperatorRevisions, st.OperatorOrgs)
	revs, err := l.Revisions(ctx, op.ID)
	must(t, err)
	if len(revs) != 2 || revs[0].YAML != "v1" || revs[1].YAML != "v2" {
		t.Fatalf("revisions = %+v", revs)
	}
	got, err := l.GetByName(ctx, "valkey")
	must(t, err)
	if got.ID != op.ID || *got.CurrentRevisionID == first.ID {
		t.Fatalf("current revision did not move: %+v", got)
	}

	if seen, err := l.SharedWith(ctx, orgA); err != nil || len(seen) != 1 {
		t.Fatalf("shared with a = %+v %v", seen, err)
	}
	if seen, err := l.SharedWith(ctx, orgB); err != nil || len(seen) != 0 {
		t.Fatalf("shared with b = %+v %v", seen, err)
	}
	must(t, st.Tx(ctx, func(tx store.Tx) error {
		return operator.New(tx.Operators, tx.OperatorRevisions, tx.OperatorOrgs).SetShared(ctx, op.ID, true, nil)
	}))
	if seen, err := l.SharedWith(ctx, orgB); err != nil || len(seen) != 1 {
		t.Fatalf("all orgs, b = %+v %v", seen, err)
	}
}

func TestNameRuleAndDelete(t *testing.T) {
	st := servicetest.Store(t)
	l := operator.New(st.Operators, st.OperatorRevisions, st.OperatorOrgs)

	if _, _, err := l.Create(ctx, "Valkey", "", draft("x")); err == nil {
		t.Fatal("upper-case name accepted")
	}
	op, _, err := l.Create(ctx, "valkey", "Valkey", draft("x"))
	must(t, err)
	if _, _, err := l.Create(ctx, "valkey", "again", draft("x")); err == nil {
		t.Fatal("duplicate name accepted")
	}

	err = l.Delete(ctx, op.ID, 2)
	if c, ok := errs.IsConflict(err); !ok || c.Msg == "" {
		t.Fatalf("delete in use = %v", err)
	}
	if _, err := l.Get(ctx, op.ID); err != nil {
		t.Fatalf("refused delete removed it: %v", err)
	}
	must(t, l.Delete(ctx, op.ID, 0))
	if revs, _ := st.OperatorRevisions.ListByOperator(ctx, op.ID); len(revs) != 0 {
		t.Fatalf("revisions outlived the operator: %+v", revs)
	}
}
