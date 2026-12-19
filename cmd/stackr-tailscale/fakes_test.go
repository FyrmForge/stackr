package main

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"

	"tailscale.com/tsnet"
)

// deadTsnet is a node that never reaches a control server and keeps its files
// in the test's folder: a bare tsnet.Server asks Tailscale's real one.
func deadTsnet(t *testing.T) *tsnet.Server {
	quiet := func(string, ...any) {}
	return &tsnet.Server{Dir: t.TempDir(), Hostname: "stackr-test", ControlURL: "http://127.0.0.1:1", Logf: quiet, UserLogf: quiet}
}

// memBox is an in-memory Box and Stackr storage.
type memBox struct {
	mu   sync.Mutex
	m    map[string][]byte
	puts map[string]int
	// failDel makes Delete fail (a refused box)
	failDel bool
}

func newMemBox() *memBox { return &memBox{m: map[string][]byte{}, puts: map[string]int{}} }

func (b *memBox) Get(_ context.Context, k string) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.m[k], nil
}
func (b *memBox) Put(_ context.Context, k string, v []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.m[k] = append([]byte(nil), v...)
	b.puts[k]++
	return nil
}
func (b *memBox) Delete(_ context.Context, k string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failDel {
		return errors.New("stackr: the box answered 429")
	}
	delete(b.m, k)
	return nil
}
func (b *memBox) Keys(_ context.Context, p string) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for k := range b.m {
		if strings.HasPrefix(k, p) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out, nil
}

// fakeSplit is a SplitAPI over a map.
type fakeSplit struct {
	mu      sync.Mutex
	dns     map[string][]string
	getErr  error
	patchFn func() error
	patches int
}

func (f *fakeSplit) GetSplit(context.Context, string) (map[string][]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return nil, f.getErr
	}
	out := map[string][]string{}
	for k, v := range f.dns {
		out[k] = v
	}
	return out, nil
}

func (f *fakeSplit) PatchSplit(_ context.Context, _ string, set map[string][]string, del []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.patches++
	if f.patchFn != nil {
		if err := f.patchFn(); err != nil {
			return err
		}
	}
	for n, v := range set {
		f.dns[n] = v
	}
	for _, n := range del {
		delete(f.dns, n)
	}
	return nil
}

func (b *memBox) putCount(k string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.puts[k]
}
