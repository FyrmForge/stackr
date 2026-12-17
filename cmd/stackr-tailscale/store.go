package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"tailscale.com/ipn"
)

const (
	statePrefix = "state/"
	// activeKey names the live generation. Values sit under state/<gen>/ and
	// this pointer is written last, so a half-written set is never read.
	activeKey   = "state-active"
	maxStateVal = 900 << 10
)

var genRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

func newGen() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ErrState marks state that cannot be read or trusted: a fault, never a first join.
var ErrState = errors.New("the device state cannot be read")

// Box is the storage box the store sits on.
type Box interface {
	Get(ctx context.Context, key string) ([]byte, error)
	Put(ctx context.Context, key string, v []byte) error
	Delete(ctx context.Context, key string) error
	Keys(ctx context.Context, prefix string) ([]string, error)
}

// SealedStore is the tsnet state store: memory first, AES-GCM sealed in the box
// once it has a key. Before the key arrives (setup) nothing leaves memory.
type SealedStore struct {
	box      Box
	debounce time.Duration

	mu    sync.Mutex
	mem   map[string][]byte
	dirty map[string]bool
	gcm   cipher.AEAD
	aad   string
	gen   string // live generation, "" while memory-only
	live  bool   // the pointer for gen is in the box
	timer *time.Timer
	err   error
}

func NewSealedStore(box Box, debounce time.Duration) *SealedStore {
	return &SealedStore{box: box, debounce: debounce, mem: map[string][]byte{}, dirty: map[string]bool{}}
}

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, errors.New("the state key must be 32 bytes")
	}
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

// aadFor binds state to the provider, control URL and OAuth client (never the
// secret: a rotated secret keeps the device). State sealed for one client then
// cannot open under another client's credentials, which would rejoin the old
// tailnet while writing into the new one.
func aadFor(s Settings) string { return s.Mode + "|" + s.ControlURL + "|" + s.OAuthClientID }

func (s *SealedStore) seal(id string, v []byte) []byte {
	n := make([]byte, s.gcm.NonceSize())
	_, _ = rand.Read(n)
	return s.gcm.Seal(n, n, v, []byte(s.aad+"|"+id))
}

func (s *SealedStore) open(id string, b []byte) ([]byte, error) {
	ns := s.gcm.NonceSize()
	if len(b) < ns {
		return nil, ErrState
	}
	v, err := s.gcm.Open(nil, b[:ns], b[ns:], []byte(s.aad+"|"+id))
	if err != nil {
		return nil, fmt.Errorf("%w: it does not match this key, provider or control URL", ErrState)
	}
	return v, nil
}

func (s *SealedStore) ReadState(id ipn.StateKey) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.mem[string(id)]
	if !ok {
		return nil, ipn.ErrStateNotExist
	}
	return append([]byte(nil), v...), nil
}

func (s *SealedStore) WriteState(id ipn.StateKey, bs []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(bs) > maxStateVal {
		return errors.New("state value too large")
	}
	if bs == nil {
		delete(s.mem, string(id))
	} else {
		s.mem[string(id)] = append([]byte(nil), bs...)
	}
	s.dirty[string(id)] = true
	s.schedule()
	return nil
}

func (s *SealedStore) prefix() string { return statePrefix + s.gen + "/" }

func (s *SealedStore) schedule() {
	if s.gcm == nil || s.gen == "" || s.timer != nil {
		return
	}
	s.timer = time.AfterFunc(s.debounce, func() {
		s.mu.Lock()
		s.timer = nil
		s.mu.Unlock()
		_ = s.Flush(context.Background())
	})
}

// Flush writes the dirty values to the box; a failure keeps them dirty and retries later.
func (s *SealedStore) Flush(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gcm == nil || s.gen == "" {
		return nil
	}
	var first error
	for id := range s.dirty {
		var err error
		if v, ok := s.mem[id]; ok {
			err = s.box.Put(ctx, s.prefix()+id, s.seal(id, v))
		} else {
			err = s.box.Delete(ctx, s.prefix()+id)
		}
		if err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		delete(s.dirty, id)
	}
	if first == nil && !s.live && len(s.mem) > 0 {
		first = s.box.Put(ctx, activeKey, []byte(s.gen))
		s.live = first == nil
	}
	s.err = first
	if first != nil {
		s.schedule()
	}
	return first
}

// Discard makes the store quiet for good: nothing more is written to the box.
func (s *SealedStore) Discard() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gcm, s.dirty = nil, map[string]bool{}
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
}

// Err is the last flush failure, nil when the box is up to date.
func (s *SealedStore) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *SealedStore) setKey(key []byte, aad string) error {
	g, err := newGCM(key)
	if err != nil {
		return err
	}
	s.gcm, s.aad = g, aad
	return nil
}

// Load reads and authenticates every sealed value of the active generation.
// Any failure is ErrState. With no pointer yet the store starts a fresh generation.
func (s *SealedStore) Load(ctx context.Context, key []byte, aad string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.setKey(key, aad); err != nil {
		return 0, err
	}
	fail := func(err error) (int, error) {
		s.gcm, s.gen, s.live = nil, "", false
		return 0, err
	}
	ptr, err := s.box.Get(ctx, activeKey)
	if err != nil {
		return fail(err)
	}
	if ptr == nil {
		s.gen, s.live, s.mem = newGen(), false, map[string][]byte{}
		return 0, nil
	}
	if !genRe.Match(ptr) {
		return fail(fmt.Errorf("%w: the active pointer is damaged", ErrState))
	}
	s.gen, s.live = string(ptr), true
	keys, err := s.box.Keys(ctx, s.prefix())
	if err != nil {
		return fail(err)
	}
	mem := map[string][]byte{}
	for _, k := range keys {
		raw, err := s.box.Get(ctx, k)
		if err != nil {
			return fail(err)
		}
		if raw == nil {
			return fail(fmt.Errorf("%w: %s vanished", ErrState, k))
		}
		id := strings.TrimPrefix(k, s.prefix())
		v, err := s.open(id, raw)
		if err != nil {
			return fail(err)
		}
		mem[id] = v
	}
	if len(mem) == 0 {
		return fail(fmt.Errorf("%w: the active generation is empty", ErrState))
	}
	s.mem = mem
	return len(mem), nil
}

// Adopt gives a memory-only store (setup) its key and moves its values into the
// box as a new generation. The pointer switches last, so a crash or a late
// flush from an older node never leaves a mixed set.
func (s *SealedStore) Adopt(ctx context.Context, key []byte, aad string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.setKey(key, aad); err != nil {
		return err
	}
	old := s.gen
	s.gen = newGen()
	built := s.gen
	fail := func(err error) error {
		s.gcm, s.gen, s.live = nil, old, false
		s.drop(ctx, func(k string) bool { return strings.HasPrefix(k, statePrefix+built+"/") })
		return err
	}
	for id, v := range s.mem {
		if err := s.box.Put(ctx, s.prefix()+id, s.seal(id, v)); err != nil {
			return fail(err)
		}
	}
	if err := s.box.Put(ctx, activeKey, []byte(s.gen)); err != nil {
		// the write may have landed with only the reply lost: never drop a generation the pointer names
		got, gerr := s.box.Get(ctx, activeKey)
		switch {
		case gerr == nil && string(got) == built:
		case gerr != nil:
			s.gcm, s.gen, s.live = nil, old, false
			return err
		default:
			return fail(err)
		}
	}
	s.live, s.dirty, s.err = true, map[string]bool{}, nil
	// best effort: older generations are unreachable once the pointer moved
	s.drop(ctx, func(k string) bool { return !strings.HasPrefix(k, s.prefix()) })
	return nil
}

func (s *SealedStore) drop(ctx context.Context, match func(string) bool) {
	keys, _ := s.box.Keys(ctx, statePrefix)
	for _, k := range keys {
		if match(k) {
			_ = s.box.Delete(ctx, k)
		}
	}
}

func (s *SealedStore) Empty() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.mem) == 0
}
