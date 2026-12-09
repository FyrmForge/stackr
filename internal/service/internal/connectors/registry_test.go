package connectors

import (
	"errors"
	"fmt"
	"sync"
	"testing"
)

type nameKind struct {
	Kind
	name string
}

func (k nameKind) Name() string { return k.name }

func TestRegistry(t *testing.T) {
	r := NewRegistry(nameKind{name: "a"})
	if err := r.Add(nameKind{name: "a"}, Owner{Scope: ServerScope}); !errors.Is(err, ErrKindTaken) {
		t.Fatalf("duplicate add: %v", err)
	}
	if err := r.Add(nameKind{name: "b"}, Owner{Scope: OrgScope, Org: "o1"}); err != nil {
		t.Fatal(err)
	}
	if e, ok := r.Entry("b"); !ok || e.Owner.Org != "o1" {
		t.Fatalf("entry b: %v %v", e, ok)
	}
	if r.Remove("a") || r.Remove("zz") {
		t.Fatal("removed a built in or missing kind")
	}
	if !r.Remove("b") {
		t.Fatal("b not removed")
	}
	if _, ok := r.Get("b"); ok || len(r.Kinds()) != 1 {
		t.Fatal("b still there")
	}
}

func TestRegistryConcurrent(t *testing.T) {
	r := NewRegistry(nameKind{name: "a"})
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n := fmt.Sprintf("k%d", i)
			for range 200 {
				_ = r.Add(nameKind{name: n}, Owner{Scope: ServerScope})
				r.Kinds()
				r.Get(n)
				r.Remove(n)
			}
		}()
	}
	wg.Wait()
	if len(r.Kinds()) != 1 {
		t.Fatalf("left %d kinds", len(r.Kinds()))
	}
}

type onlyDNS struct{ DNS }

func (onlyDNS) Has(c string) bool { return c == CapGit }

func TestCapable(t *testing.T) {
	if _, ok := DNSOf(onlyDNS{}); ok {
		t.Fatal("Has said no, helper said yes")
	}
	if _, ok := DNSOf(struct{ DNS }{}); !ok {
		t.Fatal("methods alone should answer yes")
	}
}

// Replace swaps in one step: a reader never finds the name missing, a name
// with no entry is added, and a built in one is refused.
func TestRegistryReplace(t *testing.T) {
	r := NewRegistry(nameKind{name: "a"})
	if err := r.Replace(nameKind{name: "a"}, Owner{Scope: ServerScope}); !errors.Is(err, ErrKindTaken) {
		t.Fatalf("replace a built in: %v", err)
	}
	if err := r.Replace(nameKind{name: "b"}, Owner{Scope: ServerScope}); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	missing := make(chan struct{}, 1)
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, ok := r.Get("b"); !ok {
				missing <- struct{}{}
				return
			}
		}
	}()
	for range 20000 {
		if err := r.Replace(nameKind{name: "b"}, Owner{Scope: OrgScope, Org: "o"}); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	select {
	case <-missing:
		t.Fatal("a reader found the kind missing during Replace")
	default:
	}
	if e, _ := r.Entry("b"); e.Owner.Org != "o" || len(r.Entries()) != 2 {
		t.Fatalf("entries %v", r.Entries())
	}
}
