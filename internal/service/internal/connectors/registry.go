package connectors

import (
	"errors"
	"slices"
	"sync"
)

// Scope says who a registered kind belongs to.
type Scope string

const (
	// Builtin is a kind compiled into stackr. It is never removed.
	Builtin Scope = "builtin"
	// OrgScope is a kind an org installed: Owner.Org is that org's id.
	OrgScope Scope = "org"
	// ServerScope is a kind the server admin installed.
	ServerScope Scope = "server"
)

// Owner is who a registered kind belongs to.
type Owner struct {
	Scope Scope
	Org   string // the org's id when Scope is OrgScope
}

// Entry is a registered kind and its owner.
type Entry struct {
	Kind  Kind
	Owner Owner
}

// ErrKindTaken is Add of a name already registered.
var ErrKindTaken = errors.New("a connector kind of that name exists")

// Registry is the kinds stackr knows, in the add dialog's order. Kinds come
// and go while it runs: it is safe for concurrent use, and a read returns
// a copy.
type Registry struct {
	mu      sync.RWMutex
	entries []Entry
}

// NewRegistry is a registry holding built in kinds.
func NewRegistry(builtin ...Kind) *Registry {
	r := &Registry{}
	for _, k := range builtin {
		r.entries = append(r.entries, Entry{k, Owner{Scope: Builtin}})
	}
	return r
}

// Add registers k last. A name already there is ErrKindTaken.
func (r *Registry) Add(k Kind, o Owner) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if slices.ContainsFunc(r.entries, func(e Entry) bool { return e.Kind.Name() == k.Name() }) {
		return ErrKindTaken
	}
	r.entries = append(r.entries, Entry{k, o})
	return nil
}

// Replace swaps the kind of k's name for k, in place and in one step, so a
// reader never finds the name missing; with none there it registers k last.
// A built in kind is never replaced (ErrKindTaken).
func (r *Registry) Replace(k Kind, o Owner) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	i := slices.IndexFunc(r.entries, func(e Entry) bool { return e.Kind.Name() == k.Name() })
	switch {
	case i < 0:
		r.entries = append(slices.Clone(r.entries), Entry{k, o})
	case r.entries[i].Owner.Scope == Builtin:
		return ErrKindTaken
	default:
		r.entries = slices.Clone(r.entries)
		r.entries[i] = Entry{k, o}
	}
	return nil
}

// Remove drops the kind called name, never a built in one; false when
// there was nothing to drop.
func (r *Registry) Remove(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	i := slices.IndexFunc(r.entries, func(e Entry) bool { return e.Kind.Name() == name && e.Owner.Scope != Builtin })
	if i < 0 {
		return false
	}
	r.entries = slices.Delete(slices.Clone(r.entries), i, i+1)
	return true
}

// Get is the kind called name.
func (r *Registry) Get(name string) (Kind, bool) {
	e, ok := r.Entry(name)
	return e.Kind, ok
}

// Entry is the registered entry called name.
func (r *Registry) Entry(name string) (Entry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	i := slices.IndexFunc(r.entries, func(e Entry) bool { return e.Kind.Name() == name })
	if i < 0 {
		return Entry{}, false
	}
	return r.entries[i], true
}

// Entries is every registered kind with its owner, in order.
func (r *Registry) Entries() []Entry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Clone(r.entries)
}

// Kinds is every registered kind, in order.
func (r *Registry) Kinds() []Kind {
	es := r.Entries()
	out := make([]Kind, len(es))
	for i, e := range es {
		out[i] = e.Kind
	}
	return out
}
