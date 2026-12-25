package domain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Syncer runs build-then-push one at a time. Callers that arrive while a run
// is in flight collapse into exactly one follow-up run, which rebuilds from
// the database, so a save made mid-run always reaches the proxy. Every caller
// gets the error of the run that covered it: boot reports it, a handler logs.
//
// Soft nodes (ingress workers) are not pushed inside the run: each has a lane
// that holds the newest config and pushes it on its own, so a slow worker
// never delays the controller or another worker.
type Syncer struct {
	Build func(context.Context) (json.RawMessage, error) // the flow: rows + facts -> Build
	Push  func(context.Context, json.RawMessage) error   // proxy.Client.Push

	// BuildAll and PushNode, when both are set, replace Build and Push: one
	// config per ingress node, each pushed to that node's Caddy.
	BuildAll func(context.Context) (map[string]json.RawMessage, error)
	// A lane caps each push at Timeout; an inline push is inside the run's.
	PushNode func(ctx context.Context, node string, cfg json.RawMessage) error
	// Soft names nodes that get a lane instead of an inline push: one
	// ingress worker down must not fail or delay a deploy it does not serve.
	Soft func(node string) bool
	// After runs when pushes landed (the run's inline ones, or a lane's):
	// the DNS records follow what was just pushed. It must not block.
	After func()
	// Landed: a node applied the config built by run gen. Inline pushes call
	// it inside the run, lanes when they land. It must not block.
	Landed func(node string, gen uint64)
	// Changed: some NodeState changed (offered, landed, failed). It must not
	// block.
	Changed func()

	run  sync.Mutex // held for a whole run
	mu   sync.Mutex // guards everything below
	want uint64     // requests so far
	done uint64     // requests covered by a finished run
	err  error      // that run's error
	hard bool       // Retry is due: an inline push failed, nothing built, or a build used memory
	runs uint64     // runs started

	nodes  map[string]*lane // every node of the last run
	locks  map[string]*pushLock
	ctx    context.Context // owns lane pushes; created lazily
	cancel context.CancelFunc
	wg     sync.WaitGroup // lane goroutines
}

// NodeState is what the Syncer knows about one node's config.
type NodeState struct {
	Node    string
	Wanted  uint64    // newest gen handed to the node
	Applied uint64    // newest gen it applied
	Since   time.Time // when it fell behind (Wanted > Applied), zero when caught up
	Err     error     // last push error, nil after a clean push
}

type lane struct {
	NodeState
	cfg     json.RawMessage // pending config, valid when has
	gen     uint64
	has     bool
	running bool // a goroutine owns the lane
	dropped bool
	backoff time.Duration
	wake    chan struct{}
}

// pushLock orders one node's pushes across lanes. It is kept while any lane
// goroutine of the node lives, also one the node no longer lists.
type pushLock struct {
	sync.Mutex
	lanes int // guarded by Syncer.mu
}

const (
	backoffMin = 2 * time.Second
	backoffMax = 60 * time.Second
)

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
	s.mu.Unlock()

	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), Timeout)
	defer cancel()
	pushed, stale, err := s.once(rctx, run)
	if s.After != nil && pushed {
		s.After()
	}
	s.mu.Lock()
	s.done, s.err, s.hard = covers, err, !pushed || stale
	s.mu.Unlock()
	return err
}

// once is one build and push. A partial build (a row held, a node
// whose config failed) still pushes what built; its error still returns.
// pushed is false when nothing built or an inline push failed (lanes retry
// themselves and do not count: one worker down must not hold every other
// record). stale says the build used memory for a node it could not ask: not
// a failure of this run, but it is built again.
func (s *Syncer) once(ctx context.Context, run uint64) (pushed, stale bool, err error) {
	mark := new(atomic.Bool)
	ctx = context.WithValue(ctx, staleKey{}, mark)
	if s.BuildAll == nil || s.PushNode == nil {
		cfg, err := s.Build(ctx)
		if cfg == nil && err != nil {
			return false, mark.Load(), errors.Join(err, ErrNothingBuilt)
		}
		if cfg != nil {
			if perr := s.Push(ctx, cfg); perr != nil {
				return false, mark.Load(), perr
			}
		}
		return true, mark.Load(), err
	}
	cfgs, err := s.BuildAll(ctx)
	if len(cfgs) == 0 && err != nil { // the lanes keep what they have
		return false, mark.Load(), errors.Join(err, ErrNothingBuilt)
	}
	s.keep(cfgs)
	errs, pushed := []error{err}, true
	for node, cfg := range cfgs {
		if s.Soft != nil && s.Soft(node) {
			s.offer(node, run, cfg)
			continue
		}
		s.offerInline(node, run)
		perr := s.PushNode(ctx, node, cfg) // one node down must not hold back the others
		s.settle(node, run, perr)
		if perr != nil {
			pushed = false
			errs = append(errs, &NodePushError{Node: node, Err: perr})
		}
	}
	return pushed, mark.Load(), errors.Join(errs...)
}

type staleKey struct{}

// MarkStale says the build running under ctx used memory for a node it could
// not ask, so the Syncer builds again. Outside a run it does nothing.
func MarkStale(ctx context.Context) {
	if m, ok := ctx.Value(staleKey{}).(*atomic.Bool); ok {
		m.Store(true)
	}
}

// Drop throws a node's lane away with the config it holds, so a node that was
// away never gets an old one. The next run makes a new lane.
func (s *Syncer) Drop(node string) {
	s.mu.Lock()
	l := s.nodes[node]
	if l != nil {
		l.dropped, l.has = true, false
		l.signal()
		// A new lane in its place: the node stays in Nodes until the next run.
		s.nodes[node] = &lane{NodeState: l.NodeState, wake: make(chan struct{}, 1)}
	}
	s.mu.Unlock()
	if l != nil {
		s.changed()
	}
}

// keep drops the lanes of nodes the build no longer returns.
func (s *Syncer) keep(cfgs map[string]json.RawMessage) {
	s.mu.Lock()
	changed := false
	for n, l := range s.nodes {
		if _, ok := cfgs[n]; !ok {
			l.dropped, l.has = true, false
			l.signal()
			delete(s.nodes, n)
			changed = true
		}
	}
	s.mu.Unlock()
	if changed {
		s.changed()
	}
}

// laneFor returns the node's state, adding it. Caller holds mu.
func (s *Syncer) laneFor(node string) *lane {
	if s.nodes == nil {
		s.nodes = map[string]*lane{}
	}
	l := s.nodes[node]
	if l == nil {
		l = &lane{wake: make(chan struct{}, 1)}
		l.Node = node
		s.nodes[node] = l
	}
	return l
}

// want marks gen as wanted by the node. Caller holds mu.
func (l *lane) want(gen uint64) {
	if l.Applied < gen && l.Since.IsZero() {
		l.Since = time.Now()
	}
	l.Wanted = gen
}

func (l *lane) signal() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

func (s *Syncer) changed() {
	if s.Changed != nil {
		s.Changed()
	}
}

func (s *Syncer) offerInline(node string, gen uint64) {
	s.mu.Lock()
	s.laneFor(node).want(gen)
	s.mu.Unlock()
	s.changed()
}

// settle records an inline push's result.
func (s *Syncer) settle(node string, gen uint64, err error) {
	s.mu.Lock()
	l := s.laneFor(node)
	l.Err = err
	if err == nil {
		l.Applied = gen
		if l.Applied >= l.Wanted {
			l.Since = time.Time{}
		}
	}
	s.mu.Unlock()
	if err == nil && s.Landed != nil {
		s.Landed(node, gen)
	}
	s.changed()
}

// offer hands a lane its newest config; a pending older one is replaced.
func (s *Syncer) offer(node string, gen uint64, cfg json.RawMessage) {
	s.mu.Lock()
	l := s.laneFor(node)
	l.cfg, l.gen, l.has = cfg, gen, true
	l.want(gen)
	l.backoff = 0
	l.signal()
	if !l.running {
		l.running = true
		if s.ctx == nil {
			s.ctx, s.cancel = context.WithCancel(context.Background())
		}
		if s.locks == nil {
			s.locks = map[string]*pushLock{}
		}
		push := s.locks[node]
		if push == nil {
			push = new(pushLock)
			s.locks[node] = push
		}
		push.lanes++
		s.wg.Add(1)
		go s.runLane(s.ctx, l, push)
	}
	s.mu.Unlock()
	s.changed()
}

// Wake resets a node's backoff and has its lane push now, for a node that
// just came back. No lane, no effect.
func (s *Syncer) Wake(node string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l := s.nodes[node]; l != nil && l.running {
		l.backoff = 0
		l.signal()
	}
}

func (s *Syncer) runLane(ctx context.Context, l *lane, push *pushLock) {
	defer s.wg.Done()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if push.lanes--; push.lanes == 0 {
			delete(s.locks, l.Node)
		}
	}()
	var (
		cfg   json.RawMessage
		gen   uint64
		retry bool // the last push failed and nothing newer arrived
	)
	for {
		// The node's push lock is taken before the dropped check, so a lane
		// replaced while it waited for the lock sees it and pushes nothing.
		push.Lock()
		s.mu.Lock()
		switch {
		case l.dropped:
			l.running = false
			s.mu.Unlock()
			push.Unlock()
			return
		case l.has:
			cfg, gen, l.has = l.cfg, l.gen, false
		case !retry:
			l.running = false
			s.mu.Unlock()
			push.Unlock()
			return
		}
		s.mu.Unlock()

		// Capped: a hung push must not hold the node's lock for ever.
		pctx, cancel := context.WithTimeout(ctx, Timeout)
		err := s.PushNode(pctx, l.Node, cfg)
		cancel()
		push.Unlock()

		s.mu.Lock()
		if l.dropped || ctx.Err() != nil {
			l.running = false
			s.mu.Unlock()
			return
		}
		l.Err = err
		if err == nil {
			if gen > l.Applied {
				l.Applied = gen
			}
			if l.Applied >= l.Wanted {
				l.Since = time.Time{}
			}
			l.backoff, retry = 0, false
			s.mu.Unlock()
			if s.Landed != nil {
				s.Landed(l.Node, gen)
			}
			if s.After != nil {
				s.After()
			}
			s.changed()
			continue
		}
		retry = true
		if l.has { // newer config arrived mid-push: no wait
			s.mu.Unlock()
			s.changed()
			continue
		}
		l.backoff = min(max(l.backoff*2, backoffMin), backoffMax)
		wait := l.backoff
		select { // a stale wake would cut the backoff short
		case <-l.wake:
		default:
		}
		s.mu.Unlock()
		s.changed()
		slog.Warn("proxy: push failed, will retry", "node", l.Node, "err", err, "in", wait)
		t := time.NewTimer(wait)
		select {
		case <-t.C:
		case <-l.wake:
			t.Stop()
		case <-ctx.Done():
			t.Stop()
			s.mu.Lock()
			l.running = false
			s.mu.Unlock()
			return
		}
	}
}

// Nodes is every node of the last run, inline ones too, sorted by name.
func (s *Syncer) Nodes() []NodeState {
	s.mu.Lock()
	out := make([]NodeState, 0, len(s.nodes))
	for _, l := range s.nodes {
		out = append(out, l.NodeState)
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Node < out[j].Node })
	return out
}

// Close stops the lanes and waits for their goroutines.
func (s *Syncer) Close() {
	s.mu.Lock()
	cancel := s.cancel
	s.ctx, s.cancel = nil, nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
}

// ErrNothingBuilt is in the error of a run whose build failed outright: no
// config was made, so nothing was pushed.
var ErrNothingBuilt = errors.New("no proxy config could be built")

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

// Retry runs a sync when the last run's inline push failed (a boot push to a
// Caddy not up yet, a deploy's lost push). Lanes retry themselves.
func (s *Syncer) Retry(ctx context.Context) error {
	s.mu.Lock()
	failed := s.hard
	s.mu.Unlock()
	if !failed {
		return nil
	}
	return s.Sync(ctx)
}
