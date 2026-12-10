package domain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// Syncer runs build-then-push one at a time. Callers that arrive while a run
// is in flight collapse into exactly one follow-up run, which rebuilds from
// the database, so a save made mid-run always reaches the proxy. Every caller
// gets the error of the run that covered it: boot reports it, a handler logs.
type Syncer struct {
	Build func(context.Context) (json.RawMessage, error) // the flow: rows + facts -> Build
	Push  func(context.Context, json.RawMessage) error   // proxy.Client.Push

	// BuildAll and PushNode, when both are set, replace Build and Push: one
	// config per ingress node, each pushed to that node's Caddy.
	BuildAll func(context.Context) (map[string]json.RawMessage, error)
	PushNode func(ctx context.Context, node string, cfg json.RawMessage) error
	// Soft names nodes whose failed push is logged and retried (Retry)
	// instead of failing the run: one ingress worker down must not fail a
	// deploy or rollback it does not serve.
	Soft func(node string) bool
	// After runs at the end of a run whose pushes all landed (a tile left
	// out of the build does not stop it): the DNS records follow what was
	// just pushed. It must not block; the run's lock is still held.
	After func()
	// Done runs at the end of every run with the run's number (Runs counts
	// them) and whether it was clean: built and pushed to every node, a Soft
	// node's failed push included. The run's lock is still held, so it must
	// not block.
	Done func(run uint64, clean bool)

	run   sync.Mutex      // held for a whole run
	mu    sync.Mutex      // guards the counters
	want  uint64          // requests so far
	done  uint64          // requests covered by a finished run
	err   error           // that run's error
	soft  map[string]bool // Soft nodes whose last push failed
	hard  bool            // the last run's push failed hard (the controller's own Caddy)
	runs  uint64          // runs started
	dirty bool            // this run's build or a push failed, a Soft node's too
	last  bool            // the last finished run was not clean
}

// Timeout caps one run; the run never uses the caller's context, so a
// client hanging up cannot cancel a reconfigure half way.
const Timeout = 2 * time.Minute

func (s *Syncer) Sync(ctx context.Context) error {
	s.mu.Lock()
	s.want++
	mine := s.want
	s.mu.Unlock()

	s.run.Lock()
	defer s.run.Unlock()
	s.mu.Lock()
	if s.done >= mine {
		err := s.err
		s.mu.Unlock()
		return err
	}
	covers := s.want
	s.runs++
	run := s.runs
	s.dirty = false
	s.mu.Unlock()

	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), Timeout)
	defer cancel()
	pushed, err := s.once(rctx)
	if s.After != nil && pushed {
		s.After()
	}
	s.mu.Lock()
	s.done, s.err, s.hard = covers, err, !pushed
	clean := err == nil && !s.dirty
	s.last = !clean
	s.mu.Unlock()
	if s.Done != nil {
		s.Done(run, clean)
	}
	return err
}

// once is one build and push. A partial build (a tile left out, a node
// whose config failed) still pushes what built; its error still returns.
// pushed is false when a push failed hard (a Soft node's retried failure
// does not count: one worker down must not hold every other record).
func (s *Syncer) once(ctx context.Context) (pushed bool, err error) {
	if s.BuildAll == nil || s.PushNode == nil {
		cfg, err := s.Build(ctx)
		if cfg != nil {
			if perr := s.Push(ctx, cfg); perr != nil {
				return false, perr
			}
		}
		return true, err
	}
	cfgs, err := s.BuildAll(ctx)
	errs, pushed := []error{err}, true
	for node, cfg := range cfgs { // one node down must not hold back the others
		perr := s.PushNode(ctx, node, cfg)
		soft := s.Soft != nil && s.Soft(node)
		s.mu.Lock()
		if s.soft == nil {
			s.soft = map[string]bool{}
		}
		s.soft[node] = perr != nil && soft
		s.dirty = s.dirty || perr != nil
		s.mu.Unlock()
		pushed = pushed && (perr == nil || soft)
		switch {
		case perr != nil && soft:
			// ponytail: a deploy served by this node still succeeds; Retry
			// repairs it within a tick. Per-tile strictness if that matters.
			slog.Warn("proxy: push failed, will retry", "node", node, "err", perr)
		case perr != nil:
			errs = append(errs, &NodePushError{Node: node, Err: perr})
		}
	}
	return pushed, errors.Join(errs...)
}

// NodePushError is a hard push failure to one node.
type NodePushError struct {
	Node string
	Err  error
}

func (e *NodePushError) Error() string { return fmt.Sprintf("push to node %q: %v", e.Node, e.Err) }
func (e *NodePushError) Unwrap() error { return e.Err }

// Runs is how many runs have started; a run numbered above it began later.
func (s *Syncer) Runs() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runs
}

// Clean is whether the last finished run built and pushed to every node: a
// nil error from Sync does not say so when a Soft node's push failed.
func (s *Syncer) Clean() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.last
}

// Retry runs a sync when a Soft node's last push failed, or the last run's
// push failed hard (a boot push to a Caddy not up yet, a deploy's lost push).
func (s *Syncer) Retry(ctx context.Context) error {
	s.mu.Lock()
	failed := s.hard
	for _, f := range s.soft {
		failed = failed || f
	}
	s.mu.Unlock()
	if !failed {
		return nil
	}
	return s.Sync(ctx)
}
