package service

import (
	"context"
	"sync/atomic"
	"testing"

	mflow "github.com/FyrmForge/stackr/internal/service/internal/flow/operated"
)

// dyingCtx is a request that goes away at its nth look at Done.
type dyingCtx struct {
	context.Context
	left atomic.Int64
	gone chan struct{}
}

func (c *dyingCtx) Done() <-chan struct{} {
	if c.left.Add(-1) == 0 {
		close(c.gone)
	}
	return c.gone
}

func (c *dyingCtx) Err() error {
	if c.left.Load() <= 0 {
		return context.Canceled
	}
	return nil
}

// Wherever a request dies, an operator that was stored is also loaded. Not
// parallel: the engine registry is one per process.
func TestOperatorImportOutlivesItsRequest(t *testing.T) {
	for n := int64(1); n < 200; n++ {
		w, g := opRegWorld(t)
		g.set("docker.io/example/tinykv:1.0.0", dg("a"))
		rv, err := w.orch.ReviewOperator(context.Background(), OperatorInput{Source: "cli", YAML: opTinyYAML("1.0.0")})
		must(t, err)
		ctx := &dyingCtx{Context: context.Background(), gone: make(chan struct{})}
		ctx.left.Store(n)
		_, err = w.orch.ImportOperator(ctx, opAdmin(), OperatorImport{
			YAML: rv.YAML, Hash: rv.Hash, Digest: rv.Digest, Source: rv.Source,
		})
		if _, loaded := mflow.Describe("tinykv"); !loaded && opCount(t, w) == 1 {
			t.Fatalf("request gone at look %d: stored and not loaded (%v)", n, err)
		}
		if ctx.left.Load() > 0 {
			return // the import finished before the request died
		}
	}
	t.Fatal("the import never finished")
}
