package dnscap

import (
	"context"
	"sync"
)

// Gate is a mutex whose wait can be given up with a context: a plain mutex
// ignores deadlines, so one slow holder would stall every caller behind it
// past its own limit. The zero value is an open gate.
type Gate struct {
	once sync.Once
	ch   chan struct{}
}

func (g *Gate) slot() chan struct{} {
	g.once.Do(func() { g.ch = make(chan struct{}, 1) })
	return g.ch
}

// LockCtx takes the gate, or gives up with ctx's error. A context without
// a deadline waits as long as it takes.
func (g *Gate) LockCtx(ctx context.Context) error {
	select {
	case g.slot() <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *Gate) Lock() { g.slot() <- struct{}{} }

func (g *Gate) Unlock() { <-g.slot() }
