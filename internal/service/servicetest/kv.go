package servicetest

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/opfile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

//go:embed testdata/tinykv.yml
var kvYAML []byte

// KVImage is the pinned image the test operator's revision holds.
const KVImage = "docker.io/example/tinykv@sha256:0000000000000000000000000000000000000000000000000000000000000000"

// SeedKV stores the test operator and its one revision, shared with every
// org, and registers it. The registry is one per process, so no test that seeds
// it may run in parallel.
func SeedKV(t *testing.T, st *store.Store) operated.Outside {
	t.Helper()
	return SeedKVMax(t, st, 3)
}

// SeedKVMax is SeedKV with max slots.
func SeedKVMax(t *testing.T, st *store.Store, max int) operated.Outside {
	t.Helper()
	return seedKV(t, st, bytes.Replace(kvYAML, []byte("max: 3"), fmt.Appendf(nil, "max: %d", max), 1))
}

// KVNote is SeedKVStats' slice note.
const KVNote = "Channels are shared by every database."

// SeedKVStats is SeedKV whose file has a slice note and an observe action,
// which answers KV.Stats.
func SeedKVStats(t *testing.T, st *store.Store) operated.Outside {
	t.Helper()
	y := bytes.Replace(kvYAML, []byte("max: 3"), []byte("max: 3\n  note: "+KVNote), 1)
	y = bytes.Replace(y, []byte("  grant_drop:\n"),
		[]byte("  observe:\n    command:\n      - tinykv-op\n      - observe\n  grant_drop:\n"), 1)
	return seedKV(t, st, y)
}

func seedKV(t *testing.T, st *store.Store, yaml []byte) operated.Outside {
	t.Helper()
	f, err := opfile.Parse(yaml, nil)
	must(t, err)
	now := time.Now().UTC()
	op := store.Operator{ID: uuid.NewString(), Name: f.Name, Label: f.Label, AllOrgs: true, CreatedAt: now, UpdatedAt: now}
	must(t, st.Operators.Create(context.Background(), op))
	rev := store.OperatorRevision{
		ID: uuid.NewString(), OperatorID: op.ID, Number: 1, Contract: 1, Hash: f.Hash, Version: f.Version,
		ImageDigest: KVImage[strings.Index(KVImage, "@")+1:], YAML: f.Raw, CreatedAt: now,
	}
	must(t, st.OperatorRevisions.Create(context.Background(), rev))
	must(t, st.Operators.SetCurrent(context.Background(), op.ID, rev.ID, now))
	out := operated.Outside{Operator: f.Name, RevisionID: rev.ID, Number: 1, Image: KVImage, File: f, Current: true}
	operated.SetOutside([]operated.Outside{out})
	return out
}

// KVCall is one action as the container saw it.
type KVCall struct {
	Action string
	Env    map[string]string // the exec's env
	Cmd    []string
	Stdin  string
}

// KVAnswer is what one call answers instead of succeeding. Ran applies the
// call all the same; Lost says the outcome never came back.
type KVAnswer struct {
	Code   int
	Stderr string
	Ran    bool
	Lost   bool
}

// KVLogin is a login the engine holds.
type KVLogin struct{ Password, Access, SliceID string }

// KV stands in for the container: what it holds is what is really usable.
type KV struct {
	mu     sync.Mutex
	Slices map[string]string // slice id -> "name slot"
	Logins map[string]KVLogin
	Calls  []KVCall
	// Next answers the next calls of an action, one each.
	Next map[string][]KVAnswer
	// Stats is what observe prints.
	Stats string
	// On, if set, runs before a call takes effect, without the lock.
	On func(KVCall)
}

func NewKV() *KV {
	return &KV{Slices: map[string]string{}, Logins: map[string]KVLogin{}, Next: map[string][]KVAnswer{}}
}

// Answer queues an answer for action's next call.
func (k *KV) Answer(action string, a ...KVAnswer) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.Next[action] = append(k.Next[action], a...)
}

// Locked reads or changes the engine's state while nothing else does.
func (k *KV) Locked(f func()) {
	k.mu.Lock()
	defer k.mu.Unlock()
	f()
}

// Reset forgets every queued answer.
func (k *KV) Reset() {
	k.mu.Lock()
	defer k.mu.Unlock()
	clear(k.Next)
}

// Restart is a new start of the container: the data stays, the logins go.
func (k *KV) Restart() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.Logins = map[string]KVLogin{}
}

// Users are the logins the engine holds, sorted.
func (k *KV) Users() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Sorted(maps.Keys(k.Logins))
}

// Actions are the calls so far by name.
func (k *KV) Actions() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []string
	for _, c := range k.Calls {
		out = append(out, c.Action)
	}
	return out
}

// Action is dockerfake's OnAction.
func (k *KV) Action(_ string, s docker.ActionSpec) (docker.ActionResult, error) {
	c := KVCall{Env: map[string]string{}, Cmd: s.Cmd, Stdin: s.Stdin}
	for _, e := range s.Env {
		n, v, _ := strings.Cut(e, "=")
		c.Env[n] = v
	}
	c.Action = c.Env["STACKR_ACTION"]
	if k.On != nil {
		k.On(c)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.Calls = append(k.Calls, c)
	if q := k.Next[c.Action]; len(q) > 0 {
		a := q[0]
		k.Next[c.Action] = q[1:]
		if a.Ran {
			_ = k.apply(c)
		}
		if a.Lost {
			return docker.ActionResult{}, fmt.Errorf("%w: connection gone", docker.ErrOutcomeUnknown)
		}
		return docker.ActionResult{Code: a.Code, Stderr: a.Stderr}, nil
	}
	if err := k.apply(c); err != nil {
		return docker.ActionResult{Code: 1, Stderr: err.Error()}, nil
	}
	if c.Action == "observe" {
		return docker.ActionResult{Stdout: k.Stats}, nil
	}
	return docker.ActionResult{}, nil
}

func (k *KV) apply(c KVCall) error {
	id := c.Env["STACKR_SLICE_ID"]
	switch c.Action {
	case "slice_ensure":
		k.Slices[id] = c.Env["STACKR_SLICE"] + " " + c.Env["STACKR_SLOT"]
	case "slice_drop":
		delete(k.Slices, id)
	case "grant_ensure":
		if _, ok := k.Slices[id]; !ok {
			return fmt.Errorf("no such slice")
		}
		pw := c.Env["PASSWORD"]
		if pw == "" {
			pw = strings.TrimSuffix(strings.TrimPrefix(c.Stdin, "PASSWORD="), "\n")
		}
		k.Logins[c.Env["STACKR_USER"]] = KVLogin{Password: pw, Access: c.Env["STACKR_ACCESS"], SliceID: id}
	case "grant_drop":
		delete(k.Logins, c.Env["STACKR_USER"])
	}
	return nil
}
