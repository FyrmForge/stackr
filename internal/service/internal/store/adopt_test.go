package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
)

// Envs made before nodes existed (node_id ”) are placed on the given node;
// placed ones stay where they are.
func TestAdoptUnplaced(t *testing.T) {
	st := storetest.Store(t)
	now := time.Now()
	for _, q := range []string{
		`INSERT INTO orgs VALUES ('o1','Acme','acme','','','{}',NULL,'',?,'','','','',0,NULL,'')`,
		`INSERT INTO stacks VALUES ('s1','o1','Shop','shop','','{}','','','','',?,NULL)`,
		`INSERT INTO environments VALUES ('e1','s1','Dev','dev','static',NULL,'{}','',0,'net',NULL,'branch','main',1,?,1,'','','',NULL)`,
		`INSERT INTO environments VALUES ('e2','s1','Prod','prod','static',NULL,'{}','',1,'net2',NULL,'branch','main',1,?,1,'w1','','',NULL)`,
	} {
		if _, err := st.DB().Exec(q, now); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	n, err := st.Environments.AdoptUnplaced(ctx, "ctl")
	if err != nil || n != 1 {
		t.Fatalf("adopted %d, %v; want 1", n, err)
	}
	e1, _ := st.Environments.Get(ctx, "e1")
	e2, _ := st.Environments.Get(ctx, "e2")
	if e1.NodeID != "ctl" || e2.NodeID != "w1" {
		t.Errorf("e1 %q e2 %q", e1.NodeID, e2.NodeID)
	}
}

func TestIngressCutoverStore(t *testing.T) {
	st := storetest.Store(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	c := store.IngressCutover{Host: "a.example.com", Direction: "to_private", Step: "routes", Acks: "[]", StartedAt: now, UpdatedAt: now}
	if err := st.IngressCutovers.Upsert(ctx, c); err != nil {
		t.Fatal(err)
	}
	c.Step, c.Acks = "records", `["n1"]`
	if err := st.IngressCutovers.Upsert(ctx, c); err != nil {
		t.Fatal(err)
	}
	got, err := st.IngressCutovers.Get(ctx, c.Host)
	if err != nil || got.Step != "records" || got.Acks != `["n1"]` {
		t.Fatalf("got %+v, %v", got, err)
	}
	if l, _ := st.IngressCutovers.List(ctx); len(l) != 1 {
		t.Fatalf("list = %d", len(l))
	}
	if err := st.IngressCutovers.Delete(ctx, c.Host); err != nil {
		t.Fatal(err)
	}
	if _, err := st.IngressCutovers.Get(ctx, c.Host); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
}
