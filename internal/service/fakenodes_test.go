package service

import (
	"context"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/clusterca"
)

func TestFakeJoinNode(t *testing.T) {
	t.Parallel()
	w, _, _ := joinWorld(t)
	ctx := context.Background()
	if _, err := w.orch.FakeJoinNode(ctx, "fake-1", nil, "127.0.0.1:7451", csrPEM(t), wgKey, nil); err == nil {
		t.Fatal("a panel off the fake host made a fake node")
	}
	fakeDir := t.TempDir()
	w = newWorld(t, withSetup(func(o *Orchestrator) { o.cfg.FakeHost = fakeDir }))
	ca, err := clusterca.NewCA(time.Now())
	must(t, err)
	must(t, clusterca.SaveCA(w.orch.cfg.DataDir, ca))
	st, err := w.orch.FakeJoinNode(ctx, "fake-1", []string{"builder"}, "127.0.0.1:7451", csrPEM(t), wgKey, nil)
	must(t, err)
	n, err := w.orch.store.Nodes.GetBySlug(ctx, "fake-1")
	must(t, err)
	if st.Status != JoinConfirmed || st.CertPEM == "" || n.Status != "online" || nodeAddr(n) != "127.0.0.1:7451" {
		t.Errorf("st=%+v node=%+v", st, n)
	}
}
